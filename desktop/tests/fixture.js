// Browser-only stand-in for Tauri invoke. The media peer and DataChannel
// are real. Never include this file in the bundled WebView.
const params = new URLSearchParams(location.search)
const stage = params.get("stage")
const gallery = params.get("gallery")
window.__TAURI__ = {
  core: {
    async invoke(name, args) {
      if (name === "gallery" && (gallery === "empty" || gallery === "unavailable")) {
        return { gallery_available: gallery === "empty", devices: [], pending_approvals: null, active_tunnels: null }
      }
      if (name === "desktop_open") {
        if (stage === "cooldown" && args.intent === "display_human") throw "physical_cooldown"
        if (!args.handle || "target" in args) throw Error("expected a rendered handle")
        if (stage === "stale") args = { ...args, handle: "superseded" }
      }
      const response = await fetch("/invoke", {
        method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ name, args }),
      })
      const { result, error } = await response.json()
      if (error) throw error
      if (stage === "lost-close" && name === "desktop_close") {
        report.pending = document.getElementById("owner").textContent === "正在停止" &&
          document.getElementById("resume").hidden
        throw "outcome_unknown"
      }
      return result
    },
  },
}

const report = window.previewReport = { offers: 0, acks: 0, rejected: 0, opened: 0, closed: 0, epoch: 0 }
const create = RTCPeerConnection.prototype.createDataChannel
RTCPeerConnection.prototype.createDataChannel = function (...args) {
  const channel = create.apply(this, args)
  report.offers++
  channel.addEventListener("open", () => report.opened++)
  channel.addEventListener("close", () => report.closed++)
  channel.addEventListener("message", event => {
    const result = JSON.parse(event.data)
    if (result.type === "ack") report.acks++
    if (result.type === "rejected") report.rejected++
    if (result.ready) report.epoch = Math.max(report.epoch, result.epoch)
  })
  return channel
}

if (stage) {
  const $ = id => document.getElementById(id)
  const ready = (predicate, expectingStop = false) => new Promise((resolve, reject) => {
    const deadline = performance.now() + 10000
    function check() {
      if (predicate()) resolve()
      else if (!expectingStop && !$("resume").hidden) reject(Error("unexpected stop"))
      else if (performance.now() > deadline) reject(Error("stage timed out"))
      else requestAnimationFrame(check)
    }
    check()
  })
  window.addEventListener("load", async () => {
    try {
      await ready(() => !$("gallery").hidden)
      $("enter").click()
      if (stage === "stale") {
        await ready(() => !$("resume").hidden, true)
        report.verified = !report.offers && $("resume").textContent === "刷新设备"
        if (!report.verified) throw Error("stale target reused")
        return
      }
      await ready(() => !$("take").hidden && $("video").videoWidth === 640)
      if (stage === "view") return
      if (stage === "lost-close") {
        $("stop").click()
        await ready(() => report.closed === 1 && !$("resume").hidden, true)
        report.verified = report.pending && !$("video").srcObject && $("owner").textContent === "停止未确认"
        if (!report.verified) throw Error("cleanup reported without confirmation")
        return
      }
      const sendKey = () => {
        for (const type of ["keydown", "keyup"]) {
          $("video").dispatchEvent(new KeyboardEvent(type, { code: "KeyK", bubbles: true }))
        }
      }
      if (stage === "verify") {
        await ready(() => $("video").getVideoPlaybackQuality().totalVideoFrames >= 3)
        sendKey()
      }
      $("take").click()
      if (stage === "cooldown") {
        await ready(() => !$("resume").hidden, true)
        return
      }
      await ready(() => !$("give").hidden)
      if (stage === "physical") {
        $("video").dispatchEvent(new KeyboardEvent("keydown", { code: "KeyB", bubbles: true }))
        await ready(() => !$("resume").hidden, true)
        return
      }
      if (stage === "human") return
      const epoch = report.epoch
      if (stage === "verify") {
        sendKey()
        await ready(() => report.acks === 2)
      }
      $("give").click()
      await ready(() => $("owner").textContent === "AI 在控制")
      if (stage !== "verify") return
      await ready(() => report.epoch > epoch)
      sendKey()
      $("take").click()
      if (stage === "cooldown") {
        await ready(() => !$("resume").hidden, true)
        return
      }
      await ready(() => !$("give").hidden)
      if (stage === "physical") {
        $("video").dispatchEvent(new KeyboardEvent("keydown", { code: "KeyB", bubbles: true }))
        await ready(() => !$("resume").hidden, true)
        return
      }
      document.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", cancelable: true }))
      await ready(() => report.closed === 4 && !$("resume").hidden && !$("video").srcObject, true)
      sendKey()
      $("resume").click()
      await ready(() => !$("take").hidden && $("owner").textContent === "仅查看")
      $("stop").click()
      await ready(() => report.closed === 5, true)
      report.verified = report.acks === 2 && !report.rejected && report.opened === 5 && !$("video").srcObject
      if (!report.verified) throw Error("input verification failed")
    } catch {
      report.failed = true
      console.error("The requested synthetic WebRTC stage was not reached.")
    }
  })
}
