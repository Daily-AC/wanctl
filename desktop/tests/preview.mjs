// Local, synthetic-only browser fixture. Nothing in tests/ ships in Tauri.
// Run with Node 22. No WebSocket libraries, accounts, real devices or TURN.
import { createServer } from "node:http"
import { randomBytes } from "node:crypto"
import { spawn, execFileSync } from "node:child_process"
import { mkdtempSync, readFileSync, rmSync } from "node:fs"
import { tmpdir } from "node:os"
import { join } from "node:path"
import { fileURLToPath } from "node:url"
import { once } from "node:events"

const plugin = new URL("../../plugins/remote-desktop/", import.meta.url)
const temp = mkdtempSync(join(tmpdir(), "wanctl-preview-"))
const bin = join(temp, process.platform === "win32" ? "peer.exe" : "peer")
const peers = new Map()
let nextEpoch = 1
process.on("exit", () => {
  for (const peer of peers.values()) peer.kill()
  rmSync(temp, { recursive: true, force: true })
})
// The offscreen binary has no native backend. A browser cannot choose
// build tags, monitor status or the production display adapter.
const offscreen = process.argv.includes("--offscreen")
execFileSync("go", ["build", ...(offscreen ? ["-tags=desktop_offscreen"] : []), "-trimpath", "-o", bin, "."], { cwd: fileURLToPath(plugin) })

function frame(type, bytes) {
  const header = Buffer.alloc(5)
  header[0] = type
  header.writeUInt32BE(bytes.length, 1)
  return Buffer.concat([header, bytes])
}
const json = data => frame(1, Buffer.from(JSON.stringify(data)))
const desktop = "remote-desktop"
const windowSize = 256 * 1024

async function* frames(stream) {
  let buf = Buffer.alloc(0)
  for await (const chunk of stream) {
    buf = Buffer.concat([buf, chunk])
    while (buf.length >= 5) {
      const n = buf.readUInt32BE(1)
      if (n === 0 || n > windowSize) throw Error()
      if (buf.length < n + 5) break
      const packet = { type: buf[0], data: buf.subarray(5, n + 5) }
      buf = buf.subarray(n + 5)
      yield packet
    }
  }
}

const devices = [
  { id: "demo/studio", name: "工作室", platform: "macOS", online: true, view: true, control: true },
  { id: "demo/bench", name: "实验台", platform: "Windows", online: true, view: true, control: false },
  { id: "demo/desk", name: "书房", platform: "", online: false, view: false, control: false },
  { id: "demo/lab", name: "测试机", platform: "Linux", online: true, view: true, control: true },
].map(d => {
  const display = offscreen && d.id === "demo/studio"
  return { ...d, synthetic: true, display, handle: randomBytes(16).toString("hex"),
    display_handle: display ? randomBytes(16).toString("hex") : undefined }
})

class Peer {
  child = spawn(bin, [], { cwd: temp, env: {}, stdio: ["pipe", "pipe", "ignore"] })
  packets = frames(this.child.stdout)
  tx = 0n
  rx = 0n
  buffer = Buffer.alloc(0)
  id = randomBytes(16).toString("hex")

  constructor(target, intent) {
    this.target = target
    this.intent = intent
    this.child.stdin.on("error", () => this.kill())
    this.child.once("exit", () => peers.delete(this.id))
    this.child.once("error", () => peers.delete(this.id))
    peers.set(this.id, this)
  }

  async expect(op) {
    const { value } = await this.packets.next()
    if (value?.type !== 1 || JSON.parse(value.data).op !== op) throw Error()
  }

  async start(intent, display) {
    const view = intent === "view"
    const source = display ? "display" : "synthetic"
    const capabilities = display ? { display: view ? "view" : "control" } : {}
    this.child.stdin.write(json({ op: "ext_hello", sid: 0, versions: [1], ...capabilities, id: desktop, version: "1.0.0", host_api: 1 }))
    await this.expect("ext_ok")
    this.child.stdin.write(json({
      op: "open", v: 1, sid: 1, request_id: this.id, plugin: desktop,
      method: view ? "view" : "control", resource: view ? source : source + "/" + intent + "/" + (nextEpoch += 2),
      deadline_ms: 55000, credit: windowSize,
    }))
    await this.expect("accepted")
    return this.id
  }

  send(signal) {
    const head = Buffer.alloc(12)
    head.writeUInt32BE(1)
    head.writeBigUInt64BE(++this.tx, 4)
    this.child.stdin.write(frame(5, Buffer.concat([head, json(signal)])))
  }

  async receive() {
    for (;;) {
      if (this.buffer.length >= 5) {
        const n = this.buffer.readUInt32BE(1)
        if (this.buffer[0] !== 1 || n > 65536 || !n) throw Error()
        if (this.buffer.length >= n + 5) {
          const result = JSON.parse(this.buffer.subarray(5, n + 5))
          this.buffer = this.buffer.subarray(n + 5)
          return result
        }
      }
      const { value } = await this.packets.next()
      if (value?.type === 1) {
        const notice = JSON.parse(value.data)
        if (notice.v === 1 && notice.sid === 1 && notice.op === "input_stopped") continue
        throw Error()
      }
      if (value?.type !== 5 || value.data.readUInt32BE() !== 1 || value.data.readBigUInt64BE(4) !== ++this.rx) throw Error()
      this.buffer = Buffer.concat([this.buffer, value.data.subarray(12)])
    }
  }

  async close() {
    const done = once(this.child, "exit")
    this.send({ op: "stop", session: this.id, generation: 1 })
    this.child.stdin.end(json({ op: "fin", sid: 1, v: 1 }))
    setTimeout(() => this.kill(), 500).unref()
    const [code] = await done
    if (code !== 0) throw Error()
  }

  kill() {
    if (this.child.exitCode == null) this.child.kill()
  }
}

async function invoke({ name, args }) {
  if (name === "gallery") return { gallery_available: true, devices, pending_approvals: 2, active_tunnels: 1 }
  if (name === "desktop_open") {
    const display = args.intent.startsWith("display_")
    const d = devices.find(v => (display ? v.display_handle : v.handle) === args.handle)
    if (!args.handle || !d || (display && !d.display)) throw "stale"
    if (display) args.intent = args.intent.slice(8)
    if (peers.size >= 8 || !d?.online || !d.view || !["view", "human", "ai"].includes(args.intent) ||
        args.intent !== "view" && !d.control) throw Error()
    if (args.intent !== "view" && [...peers.values()].some(p => p.target === d.id && p.intent !== "view")) throw Error()
    const p = new Peer(d.id, args.intent)
    try { return await p.start(args.intent, display) } catch { p.kill(); throw Error() }
  }
  const peer = peers.get(args?.session || args?.signal?.session)
  if (!peer) throw Error()
  switch (name) {
    case "desktop_send": return peer.send(args.signal)
    case "desktop_receive": return peer.receive()
    case "desktop_close": return peer.close()
    default: throw Error()
  }
}

const web = new URL("../web/", import.meta.url)
const assets = new Map(["index.html", "app.css", "app.js", "viewer.js", "mark.svg"].map(file => ["/" + file, new URL(file, web)]))
assets.set("/fixture.js", new URL("./fixture.js", import.meta.url))
const mime = { html: "text/html", css: "text/css", js: "text/javascript", svg: "image/svg+xml" }
const server = createServer(async (req, res) => {
  res.setHeader("Cache-Control", "no-store")
  res.setHeader("X-Content-Type-Options", "nosniff")
  res.setHeader("Content-Security-Policy", "default-src 'self'; object-src 'none'; frame-ancestors 'none'; base-uri 'none'; media-src blob: 'self'")
  try {
    if (req.headers.host !== origin.slice(7)) throw Error()
    const url = new URL(req.url, origin)
    if (req.method === "POST" && url.pathname === "/invoke" && req.headers.origin === origin &&
        req.headers["content-type"] === "application/json") {
      let body = ""
      for await (const chunk of req) {
        body += chunk
        if (body.length > 70000) throw Error()
      }
      const request = JSON.parse(body)
      if (request.name === "desktop_receive") {
        // A browser killed between samples cannot post desktop_close.
        // Losing the outstanding signaling read cancels that grant now.
        const peer = peers.get(request.args?.session)
        res.once("close", () => { if (!res.writableEnded) peer?.kill() })
      }
      const result = await invoke(request)
      res.setHeader("Content-Type", "application/json")
      return res.end(JSON.stringify({ result }))
    }
    const file = url.pathname === "/" ? "/index.html" : url.pathname
    if (req.method !== "GET" || !assets.has(file)) throw Error()
    res.setHeader("Content-Type", mime[file.split(".").pop()] + "; charset=utf-8")
    let source = readFileSync(assets.get(file))
    if (file === "/index.html" && !url.searchParams.has("offline")) {
      source = source.toString().replace("<head>", '<head><script src="fixture.js"></script>')
    }
    res.end(source)
  } catch (error) {
    res.setHeader("Content-Type", "application/json")
    res.end(error === "stale" ? '{"error":"stale"}' : '{"error":"closed"}')
  }
})
server.listen(0, "127.0.0.1")
await once(server, "listening")
const origin = "http://127.0.0.1:" + server.address().port
console.log(origin)
for (const sig of ["SIGTERM", "SIGINT"]) process.on(sig, () => {
  for (const peer of peers.values()) peer.kill()
  server.close()
  server.closeAllConnections()
  process.exit(0)
})
