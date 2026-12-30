// Exercise the actual viewer event handlers entirely in memory.
import assert from "node:assert/strict"
import test from "node:test"
import { setImmediate as flush } from "node:timers/promises"

const dual = { name: "Studio", control: true, synthetic: true, display: true,
  handle: "synthetic-only", display_handle: "display-only" }

async function viewer(t) {
  const elements = new Map()
  const get = id => {
    if (!elements.has(id)) elements.set(id, Object.assign(new EventTarget(), {
      focus() {}, showModal() { this.open = true }, close() { this.open = false }, play: async () => {},
    }))
    return elements.get(id)
  }
  const opens = [], peers = [], events = []
  const invoke = async (op, args) => {
    if (op === "desktop_open") { opens.push(args); return String(opens.length) }
    if (op === "desktop_receive") return new Promise(() => {})
  }
  class Peer {
    constructor() { peers.push(this) }
    addTransceiver() { return {} }
    createDataChannel() {
      this.dc = { readyState: "open", bufferedAmount: 0, send(data) { events.push(JSON.parse(data)) } }
      return this.dc
    }
    async createOffer() { return { sdp: "offer" } }
    async setLocalDescription() {}
    close() {}
  }
  const globals = {
    window: Object.assign(new EventTarget(), { __TAURI__: { core: { invoke } } }),
    document: Object.assign(new EventTarget(), { getElementById: get }),
    RTCPeerConnection: Peer,
    RTCRtpReceiver: { getCapabilities: () => ({ codecs: [
      { mimeType: "video/H264", sdpFmtpLine: "packetization-mode=1;profile-level-id=42e01f" },
    ] }) },
    MediaStream: class {},
  }
  for (const [name, value] of Object.entries(globals)) {
    const old = Object.getOwnPropertyDescriptor(globalThis, name)
    Object.defineProperty(globalThis, name, { value, configurable: true })
    t.after(() => old ? Object.defineProperty(globalThis, name, old) : delete globalThis[name])
  }
  t.mock.method(globalThis, "setTimeout", () => 0)
  t.mock.method(globalThis, "setInterval", () => 0)
  const { openViewer } = await import("../web/viewer.js?test=" + encodeURIComponent(t.name))
  async function enter(live, mode = "view") {
    openViewer(dual, live)
    await flush()
    const ready = mode => {
      const peer = peers.at(-1)
      peer.ontrack({ track: { kind: "video" } })
      get("video").onplaying()
      peer.dc.onmessage({ data: JSON.stringify({ type: "state", mode, ready: true, epoch: peers.length }) })
    }
    ready("view-only")
    if (mode === "human") {
      get("take").onclick()
      await flush()
      ready("human")
    }
  }
  return { enter, opens, events, get }
}

test("dual source viewer keeps the selected handle through takeover", async t => {
  const { enter, opens, get } = await viewer(t)
  for (const live of [false, true]) {
    await enter(live, "human")
    get("give").onclick()
    await flush()
    get("back").onclick()
    await flush()
  }
  assert.deepEqual(opens, [false, true].flatMap(live => ["view", "human", "ai"].map(intent => ({
    handle: live ? dual.display_handle : dual.handle, intent: live ? "display_" + intent : intent,
  }))))
})

test("forwarded keys get matching ups across modifier changes and focus loss", async t => {
  const { enter, events, get } = await viewer(t)
  await enter(true, "human")
  assert.equal(events.shift().type, "stop") // the previous view-only session
  const key = (type, code, fields = {}) =>
    get("video").dispatchEvent(Object.assign(new Event(type, { cancelable: true }), { code, ...fields }))
  key("keydown", "ShiftLeft")
  key("keydown", "ControlLeft", { ctrlKey: true })
  key("keyup", "ShiftLeft", { ctrlKey: true })
  key("keyup", "ControlLeft")
  key("keydown", "KeyA")
  key("keyup", "KeyA")
  assert.deepEqual(events.map(({ type, code }) => [type, code]), [
    ["keydown", "ShiftLeft"], ["keyup", "ShiftLeft"], ["keydown", "KeyA"], ["keyup", "KeyA"],
  ])
  for (const flag of ["altKey", "metaKey"]) {
    key("keydown", "KeyK")
    key("keyup", "KeyK", { [flag]: true })
    assert.equal(events.at(-1).type, "keyup")
    const n = events.length
    key("keydown", "KeyA", { [flag]: true })
    key("keyup", "KeyA")
    assert.equal(events.length, n)
  }
  key("keydown", "ShiftLeft")
  window.dispatchEvent(new Event("blur"))
  assert.equal(events.at(-1).type, "stop")
  const n = events.length
  key("keyup", "ShiftLeft")
  assert.equal(events.length, n)
  get("back").onclick()
  await enter(true, "human")
  key("keyup", "ShiftLeft")
  assert.equal(events.at(-1).type, "stop")
  key("keydown", "KeyA")
  document.hidden = true
  document.dispatchEvent(new Event("visibilitychange"))
  assert.equal(events.at(-1).type, "stop")
})
