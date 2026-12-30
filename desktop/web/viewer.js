// Only typed signaling crosses the Rust bridge. Media and ordered input use
// the browser's WebRTC implementation. No raw socket, token or plugin path.
const $ = id => document.getElementById(id)
const dialog = $("viewer")
const video = $("video")
const invoke = (name, args) => window.__TAURI__.core.invoke(name, args)
const allowedKey = /^(Key[A-Z]|Digit[0-9]|Arrow(Up|Down|Left|Right)|Enter|Backspace|Space|Delete|Home|End|PageUp|PageDown|ShiftLeft|ShiftRight)$/
let device
let current
let closing = Promise.resolve({ confirmed: true })
let refreshRequired = false

export function viewing() { return dialog.open }

function live(call) { return call === current && dialog.open }

function controls(owner, notice, action) {
  $("owner").textContent = owner
  $("notice").textContent = notice
  for (const id of ["take", "give", "resume"]) $(id).hidden = action !== id
  $("stop").hidden = action === "resume"
}

function message(text) {
  $("message").hidden = !text
  $("message").textContent = text
  video.hidden = Boolean(text)
}

function disconnect() {
  const call = current
  current = null
  if (!call) return closing
  // Fence locally before any await. Old handlers cannot send to the next peer.
  call.armed = false
  call.keys.clear()
  clearTimeout(call.timeout)
  clearInterval(call.watch)
  if (call.dc?.readyState === "open") {
    try { call.dc.send('{"type":"stop"}') } catch { /* Closing also revokes. */ }
  }
  video.srcObject = null
  video.onplaying = null
  video.tabIndex = -1
  if (call.opened) {
    closing = call.opened.then(session => invoke("desktop_close", { session }))
      .then(() => ({ confirmed: true }), error => ({ confirmed: false, error }))
    // Input and display are already detached. Permit the framed stop to
    // arrive before closing DTLS, even during a handoff, with a hard bound.
    const timer = setTimeout(() => call.pc?.close(), 1100)
    closing.then(() => { clearTimeout(timer); call.pc?.close() })
  }
  return closing
}

async function ended(text, cause) {
  const refused = cause === "physical_cooldown" || !current?.id && ["busy", "untrusted", "unsupported"].includes(cause)
  const pending = disconnect()
  controls("正在停止", "本地输入已断开。")
  $("stop").hidden = true
  message("正在确认设备已停止接收输入…")
  const { confirmed, error } = await pending
  if (!viewing() || current || pending !== closing) return
  refreshRequired = cause === "stale" || error === "stale" || cause === "offline"
  $("resume").textContent = refreshRequired ? "刷新设备" : "重新查看"
  if (refreshRequired) {
    const offline = cause === "offline"
    controls(offline ? "无法核对设备" : "设备信息已变更", "刷新设备后重新选择。", "resume")
    message(offline ? "桌面服务已断开。" : "当前设备或授权已变更，无法继续连接。")
  } else if (refused) {
    controls("未能连接", "未获得输入权限。", "resume")
    message(text)
  } else if (!confirmed) {
    controls("停止未确认", "本地输入已断开，请核对设备状态。", "resume")
    message(cause ? text : "未收到设备的停止确认。")
  } else {
    controls("已停止", "再次进入时仅查看。", "resume")
    message(text)
  }
  $("resume").focus({ preventScroll: true })
}

export function stopViewer() {
  if (viewing() && current) ended("已停止输入并断开画面")
}

function fail(call, error) {
  if (!live(call)) return
  ended(error === "physical_cooldown" ? "设备上有人操作，请等两秒再申请控制。" :
    error === "unsupported" ? "当前桌面服务不支持远程桌面。" :
    error === "untrusted" ? "本次请求未获批准。" :
    error === "busy" ? "设备正由其他人控制。" :
    error === "outcome_unknown" ? "连接中断，未自动重试。" : "桌面连接已结束。", error)
}

function update(call) {
  if (!live(call) || !call.playing || !call.state || call.dc.readyState !== "open") return
  const { mode, epoch, ready, reason } = call.state
  const armed = mode === "human" && call.intent === "human" && ready
  if (call.armed && !armed) {
    ended(reason === "physical_input" ? "设备上的人已接管。" : "控制权已收回。")
    return
  }
  message("")
  if (armed && !call.armed) {
    call.armed = true
    call.epoch = epoch
    call.seq = 0
    video.tabIndex = 0
    video.focus({ preventScroll: true })
  }
  clearTimeout(call.timeout)
  if (armed) controls("你在控制", device.live ? "实体操作或 Esc 会立即停止控制。" : "测试输入不会操作真实设备。", "give")
  else if (mode === "human") controls("仅查看", "正在等待新的画面…")
  else if (mode === "ai") controls("AI 在控制", "你的键鼠输入不会发送。", "take")
  else controls("仅查看", "你的键鼠输入不会发送。", device.control ? "take" : null)
}

function onState(call, data) {
  if (!live(call)) return
  try {
    if (typeof data !== "string" || data.length > 1024) throw "invalid"
    const state = JSON.parse(data)
    if (!Number.isSafeInteger(state.epoch) || state.epoch < 0 || typeof state.ready !== "boolean" ||
        !["human", "view-only", "ai"].includes(state.mode) || state.epoch < (call.state?.epoch || 0)) throw "stale"
    if (state.reason === "physical_input") {
      ended("设备上的人已接管，远程输入已停止。", "physical_input")
      return
    }
    if (state.type === "rejected") throw "stale"
    if (state.type === "ack") {
      if (!call.armed || state.epoch !== call.epoch || state.seq !== call.ack + 1 || state.seq > call.seq) throw "stale"
      call.ack = state.seq
    } else if (state.type !== "state") throw "invalid"
    if (state.mode === "human" && (call.intent !== "human" || state.epoch === 0) ||
        call.armed && state.epoch !== call.epoch && state.mode === "human") throw "stale"
    call.state = state
    update(call)
  } catch (error) { fail(call, error) }
}

async function listen(call) {
  let answered = false
  while (live(call)) {
    const s = await invoke("desktop_receive", { session: call.id })
    if (!live(call)) return
    if (s.session !== call.id || s.generation !== 1) throw "stale"
    if (!answered && s.op === "answer") {
      await call.pc.setRemoteDescription({ type: "answer", sdp: s.sdp })
      answered = true
    } else if (answered && s.op === "trickle-ice") {
      await call.pc.addIceCandidate({ candidate: s.candidate, sdpMid: s.sdpMid || null, sdpMLineIndex: s.sdpMLineIndex ?? 0 })
    } else if (answered && s.op === "end") {
      await call.pc.addIceCandidate(null)
      // Keep receiving. Signal loss must tear down the independent media path.
    } else throw "invalid"
  }
}

function sendSignal(call, payload) {
  call.sending = call.sending.then(() => {
    if (!live(call)) return
    const signal = { ...payload, session: call.id, generation: 1 }
    return invoke("desktop_send", { signal })
  }).catch(error => fail(call, error))
}

async function connect(intent) {
  disconnect()
  const call = { intent, keys: new Set(), ack: 0, sending: Promise.resolve(), armed: false, playing: false }
  current = call
  controls("仅查看", intent === "view" ? "正在建立加密连接…" : "正在等待设备批准…")
  message(intent === "view" ? "正在连接桌面…" : intent === "human" ? "正在申请接管…" : "正在申请交回给 AI…")
  call.timeout = setTimeout(() => fail(call, "closed"), 15000)
  try {
    const { confirmed } = await closing
    if (!live(call)) return
    if (!confirmed && intent !== "view") throw "outcome_unknown"
    if (!device.handle) throw "stale"
    call.opened = invoke("desktop_open", { handle: device.handle, intent: device.live ? "display_" + intent : intent })
    call.id = await call.opened
    if (!live(call)) return
    const pc = call.pc = new RTCPeerConnection({ iceServers: [], bundlePolicy: "max-bundle" })
    const videoTrack = pc.addTransceiver("video", { direction: "recvonly" })
    if (device.live) {
      const codecs = RTCRtpReceiver.getCapabilities("video")?.codecs.filter(codec => {
        const params = codec.sdpFmtpLine?.toLowerCase().split(";").map(s => s.trim())
        return codec.mimeType.toLowerCase() === "video/h264" && params?.includes("packetization-mode=1") &&
          params.includes("profile-level-id=42e01f")
      })
      if (!codecs?.length) throw "unsupported"
      videoTrack.setCodecPreferences?.(codecs)
    }
    const dc = call.dc = pc.createDataChannel("input", { ordered: true, protocol: "wanctl.input.v1" })
    dc.onopen = () => update(call)
    dc.onmessage = event => onState(call, event.data)
    dc.onerror = dc.onclose = () => fail(call, "closed")
    pc.onconnectionstatechange = () => {
      if (["closed", "failed", "disconnected"].includes(pc.connectionState)) fail(call, "closed")
    }
    pc.ontrack = event => {
      if (!live(call) || event.track.kind !== "video") return
      event.track.onended = () => fail(call, "closed")
      video.onplaying = () => {
        if (!live(call)) return
        call.playing = true
        update(call)
      }
      video.srcObject = new MediaStream([event.track])
      video.hidden = false
      video.play().catch(() => fail(call, "closed"))
    }
    let offerSent = false
    let iceEnded = false
    const early = []
    pc.onicecandidate = ({ candidate: c }) => {
      if (!live(call) || iceEnded) return
      iceEnded = !c?.candidate
      const value = c?.candidate ? {
        op: "trickle-ice", candidate: c.candidate, sdpMid: c.sdpMid || "", sdpMLineIndex: c.sdpMLineIndex ?? 0,
      } : { op: "end" }
      if (!offerSent) early.push(value)
      else sendSignal(call, value)
    }
    listen(call).catch(error => fail(call, error))
    const offer = await pc.createOffer()
    await pc.setLocalDescription(offer)
    sendSignal(call, { op: "offer", sdp: offer.sdp })
    offerSent = true
    for (const candidate of early) sendSignal(call, candidate)
    // A frozen picture cannot authorize blind input.
    let last = -1
    call.watch = setInterval(() => {
      if (!live(call) || !call.playing) return
      const frames = video.getVideoPlaybackQuality?.().totalVideoFrames ?? video.currentTime
      if (frames === last) fail(call, "closed")
      last = frames
    }, 3000)
  } catch (error) { fail(call, error) }
}

export function openViewer(d, live = false) {
  if (live ? !d.display : !d.synthetic) return
  device = { control: d.control, live, handle: live ? d.display_handle : d.handle }
  refreshRequired = false
  $("viewerName").textContent = d.name
  $("source").textContent = live ? "实时桌面" : "本机合成画面"
  dialog.showModal()
  connect("view")
}

function input(event) {
  const call = current
  if (!call?.armed || call.dc.readyState !== "open") return
  if (call.dc.bufferedAmount > 16384 || call.seq - call.ack >= 128) return fail(call, "closed")
  try {
    call.dc.send(JSON.stringify({ ...event, epoch: call.epoch, seq: ++call.seq }))
    return true
  } catch { fail(call, "closed") }
}

for (const type of ["pointerdown", "pointermove", "pointerup"]) {
  video.addEventListener(type, event => {
    if (!current?.armed || !event.isPrimary || !video.videoWidth) return
    const rect = video.getBoundingClientRect()
    const scale = Math.min(rect.width / video.videoWidth, rect.height / video.videoHeight)
    const width = scale * video.videoWidth
    const height = scale * video.videoHeight
    const x = (event.clientX - rect.left - (rect.width - width) / 2) / width
    const y = (event.clientY - rect.top - (rect.height - height) / 2) / height
    if (x < 0 || x > 1 || y < 0 || y > 1) {
      if (type === "pointerup" && video.hasPointerCapture(event.pointerId)) stopViewer()
      return
    }
    event.preventDefault()
    if (type === "pointerdown") {
      video.setPointerCapture(event.pointerId)
      video.focus({ preventScroll: true })
    }
    input({ type, x, y, button: Math.max(0, event.button) })
  })
}
video.onpointercancel = stopViewer
video.oncontextmenu = event => event.preventDefault()
video.addEventListener("keydown", event => {
  const call = current
  const { code } = event
  if (!call?.armed || event.metaKey || event.ctrlKey || event.altKey || !allowedKey.test(code)) return
  event.preventDefault()
  if (!event.repeat && !call.keys.has(code) && input({ type: "keydown", code })) call.keys.add(code)
})

// A held key still needs its up after modifiers or keyboard focus change.
function releaseKey(event) {
  const call = current
  const { code } = event
  if (!call?.armed || !call.keys.has(code)) return
  event.preventDefault()
  if (input({ type: "keyup", code })) call.keys.delete(code)
}
video.addEventListener("keyup", releaseKey)
document.addEventListener("keyup", event => {
  if (event.target !== video) releaseKey(event)
}, true)

function stopControl() {
  if (current && current.intent !== "view") stopViewer()
}
window.addEventListener("blur", stopControl)
document.addEventListener("visibilitychange", () => {
  if (document.hidden) stopControl()
})
$("back").onclick = () => { disconnect(); dialog.close() }
$("take").onclick = () => { if (device.control && current && !$("take").hidden) connect("human") }
$("give").onclick = () => { if (current?.armed) connect("ai") }
$("stop").onclick = stopViewer
$("resume").onclick = () => {
  if (current || $("resume").hidden) return
  if (refreshRequired) dialog.close()
  else connect("view")
}
dialog.addEventListener("cancel", event => {
  event.preventDefault()
  if (current) stopViewer()
})
document.addEventListener("keydown", event => {
  if (dialog.open && event.key === "Escape") {
    event.preventDefault()
    if (!event.repeat) {
      if (current) stopViewer()
      else dialog.close()
    }
  }
}, true)
