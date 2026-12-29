// Browser-only stand-in for Tauri invoke. The media peer and DataChannel
// are real. Never include this file in the bundled WebView.
window.__TAURI__ = {
  core: {
    async invoke(name, args) {
      const response = await fetch("/invoke", {
        method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ name, args }),
      })
      const { result, error } = await response.json()
      if (error) throw error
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

const stage = new URLSearchParams(location.search).get("stage")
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
      await ready(() => !$("take").hidden && $("video").videoWidth === 640)
      if (stage === "view") return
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
      await ready(() => !$("give").hidden)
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
      await ready(() => !$("give").hidden)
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
