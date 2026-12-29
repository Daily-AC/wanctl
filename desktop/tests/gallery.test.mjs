// Load the real refresh and retry handlers. Only the Tauri command reply
// and the blank screen's browser primitives are supplied by the test.
import assert from "node:assert/strict"
import test from "node:test"

test("empty gallery and unavailable gallery survive refresh with unknown counters", async t => {
  const elements = new Map()
  const get = id => {
    if (!elements.has(id)) elements.set(id, { addEventListener() {} })
    return elements.get(id)
  }
  let reply = { gallery_available: true, devices: [], pending_approvals: null, active_tunnels: null }
  const calls = []
  const globals = {
    window: {
      addEventListener() {},
      __TAURI__: { core: { async invoke(name) { calls.push(name); return reply } } },
    },
    document: { getElementById: get, addEventListener() {} },
    matchMedia: () => ({ matches: false }),
  }
  for (const [name, value] of Object.entries(globals)) {
    const old = Object.getOwnPropertyDescriptor(globalThis, name)
    Object.defineProperty(globalThis, name, { value, configurable: true })
    t.after(() => {
      if (old) Object.defineProperty(globalThis, name, old)
      else delete globalThis[name]
    })
  }
  t.mock.method(globalThis, "setInterval", () => 0)
  await import("../web/app.js")

  const check = available => {
    assert.equal(get("blank").hidden, false)
    assert.equal(get("gallery").hidden, true)
    assert.equal(get("counts").textContent, "")
    assert.equal(get("retry").hidden, false)
    assert.equal(get("retry").textContent, "刷新设备")
    if (available) {
      assert.equal(get("blankTitle").textContent, "还没有可用设备")
      assert.doesNotMatch(get("hint").textContent, /更新|升级|clientd/)
    } else {
      assert.match(get("hint").textContent, /无法获取设备列表/)
      assert.notEqual(get("blankTitle").textContent, "还没有可用设备")
    }
  }
  check(true)
  for (const available of [false, true]) {
    for (const count of [null, 0, undefined]) {
      reply = { ...reply, gallery_available: available, pending_approvals: count }
      await get("retry").onclick()
      check(available)
    }
  }
  assert.deepEqual(calls, Array(7).fill("gallery"))
})
