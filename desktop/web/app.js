import { openViewer, stopViewer, viewing } from "./viewer.js"

const $ = id => document.getElementById(id)
const reduceMotion = matchMedia("(prefers-reduced-motion: reduce)")
let devices = []
let selected = 0
let loading = false
let drag = null
let lastSnapshot = ""

function showBlank(title, notice, action) {
  $("gallery").hidden = true
  $("blank").hidden = false
  $("blankTitle").textContent = title
  $("hint").textContent = notice
  $("retry").hidden = !action
  $("retry").textContent = action || ""
  $("refresh").hidden = true
  $("counts").textContent = ""
}

function makeDock() {
  $("dock").replaceChildren(...devices.map((device, index) => {
    const button = document.createElement("button")
    button.title = device.id
    button.setAttribute("aria-label", `${device.name}，${device.id}${device.online ? "" : "，离线"}`)
    const thumb = document.createElement("span")
    thumb.className = device.online ? "thumb" : "thumb offline"
    thumb.setAttribute("aria-hidden", "true")
    const label = document.createElement("span")
    label.className = "label"
    label.textContent = device.name
    button.append(thumb, label)
    button.onclick = () => select(index)
    return button
  }))
  $("track").toggleAttribute("data-swipe", devices.length > 1)
  for (const id of ["dock", "prev", "next"]) $(id).hidden = devices.length < 2
}

function animateSlide(x) {
  for (const animation of $("slide").getAnimations()) animation.cancel()
  if (!reduceMotion.matches && x) {
    $("slide").animate([{ transform: `translateX(${x}px)`, opacity: 0.7 }, { transform: "translateX(0)", opacity: 1 }],
      { duration: 220, easing: "cubic-bezier(.22,.61,.36,1)" })
  }
}

function select(index, direction = Math.sign(index - selected)) {
  if (!devices.length || viewing()) return
  selected = (index + devices.length) % devices.length
  const d = devices[selected]
  $("name").textContent = d.name
  $("identity").textContent = d.id
  $("stage").classList.toggle("offline", !d.online)
  document.querySelector(".sleep").hidden = d.online
  $("platform").textContent = d.platform || "设备"
  $("health").textContent = "在线"
  $("access").textContent = d.display ? "实时桌面" : d.synthetic ? "本机回环" : d.view ? "远程桌面" : "暂不可用"
  $("details").textContent = d.synthetic && !d.display ? "合成画面" : d.control ? "可申请接管" : d.view ? "仅查看" : "未开放查看"
  $("enter").hidden = !d.online || !d.view || !(d.synthetic || d.display)
  $("enter").textContent = d.display ? "查看实时桌面" : "进入桌面"
  $("demo").hidden = !d.online || !d.view || !d.synthetic || !d.display
  $("policy").textContent = !d.online ? "设备已离线，重新上线后再连接。" :
    !d.view ? "这台设备尚未开放远程桌面。" :
    d.control ? "进入后仅查看，接管需要单独批准。" : "你只能查看这台设备的画面。"
  for (const [i, button] of [...$("dock").children].entries()) {
    button.setAttribute("aria-current", String(i === selected))
    if (i === selected) {
      const dock = $("dock")
      dock.scrollTo({
        left: dock.scrollLeft + button.getBoundingClientRect().left - dock.getBoundingClientRect().left + (button.offsetWidth - dock.clientWidth) / 2,
        behavior: direction && !reduceMotion.matches ? "smooth" : "instant",
      })
    }
  }
  animateSlide(direction * Math.min(108, $("track").clientWidth / 4))
}

async function refresh(manual = false) {
  if (loading || drag || viewing()) return
  loading = true
  if (manual) {
    $("refresh").textContent = "刷新中…"
    $("retry").textContent = "连接中…"
  }
  try {
    const invoke = window.__TAURI__?.core?.invoke
    if (!invoke) throw "offline"
    const data = await invoke("gallery")
    if (viewing() || drag) return
    const signature = JSON.stringify(data)
    if (signature === lastSnapshot) return
    lastSnapshot = signature
    const id = devices[selected]?.id
    devices = data.devices
    if (!devices.length) {
      if (data.gallery_available) {
        showBlank("还没有可用设备", "已配对的设备上线后会在这里显示。", "刷新设备")
      } else {
        showBlank("桌面服务已连接", "暂时无法获取设备列表，请稍后刷新。", "刷新设备")
      }
      return
    }
    $("counts").textContent = [
      data.pending_approvals > 0 && `待审批 ${data.pending_approvals}`,
      data.active_tunnels > 0 && `活动隧道 ${data.active_tunnels}`,
    ].filter(Boolean).join(" · ")
    $("blank").hidden = true
    $("refresh").hidden = false
    $("gallery").hidden = false
    makeDock()
    select(Math.max(0, devices.findIndex(d => d.id === id)), 0)
  } catch (error) {
    if (viewing()) return
    lastSnapshot = ""
    devices = []
    const hint = error === "untrusted" ? "身份校验失败。检查当前用户和配置后重试。" :
      error === "unsupported" ? "桌面服务版本或配置不匹配。更新 clientd 后重试。" :
      "在本机启动 wanctl clientd，再重新连接。"
    showBlank("未连接桌面服务", hint, "重新连接")
  } finally {
    loading = false
    $("refresh").textContent = "刷新"
    if ($("retry").textContent === "连接中…") $("retry").textContent = "刷新设备"
  }
}

function step(n) {
  if (!viewing() && devices.length > 1) select(selected + n, n)
}

$("prev").onclick = () => step(-1)
$("next").onclick = () => step(1)
$("retry").onclick = $("refresh").onclick = () => refresh(true)
$("viewer").addEventListener("close", () => refresh(true))
$("enter").onclick = () => {
  const d = devices[selected]
  if (d?.online && d.view && !viewing()) openViewer(d, Boolean(d.display))
}
$("demo").onclick = () => {
  const d = devices[selected]
  if (d?.online && d.view && d.synthetic && !viewing()) openViewer(d, false)
}
document.addEventListener("keydown", event => {
  if (viewing() || event.defaultPrevented || event.altKey || event.ctrlKey || event.metaKey) return
  if (event.key === "ArrowLeft" || event.key === "ArrowRight") {
    event.preventDefault()
    step(event.key === "ArrowRight" ? 1 : -1)
    if ($("dock").contains(document.activeElement)) $("dock").children[selected]?.focus({ preventScroll: true })
  }
})

const track = $("track")
track.addEventListener("pointerdown", event => {
  if (!event.isPrimary || event.button !== 0 || devices.length < 2 || event.target.closest("button")) return
  drag = { start: event.clientX, pointer: event.pointerId, offset: 0 }
  track.setPointerCapture(event.pointerId)
  track.classList.add("dragging")
})
track.addEventListener("pointermove", event => {
  if (event.pointerId !== drag?.pointer) return
  drag.offset = event.clientX - drag.start
  const x = Math.sign(drag.offset) * Math.min(120, Math.abs(drag.offset) * .7)
  if (!reduceMotion.matches) $("slide").style.transform = `translateX(${x}px)`
})
function endDrag(event) {
  if (event.pointerId !== drag?.pointer) return
  const { offset } = drag
  drag = null
  track.classList.remove("dragging")
  $("slide").style.removeProperty("transform")
  if (event.type === "pointerup" && Math.abs(offset) > Math.min(56, track.clientWidth / 6)) step(-Math.sign(offset))
  else animateSlide(offset * .7)
}
for (const event of ["pointerup", "pointercancel", "lostpointercapture"]) track.addEventListener(event, endDrag)
let scroll = 0
let reset
track.addEventListener("wheel", event => {
  if (Math.abs(event.deltaX) <= Math.abs(event.deltaY) || event.ctrlKey || devices.length < 2) return
  event.preventDefault()
  clearTimeout(reset)
  reset = setTimeout(() => { scroll = 0 }, 180)
  if (scroll === null) return
  scroll += event.deltaX
  if (Math.abs(scroll) >= 55) {
    step(Math.sign(scroll))
    scroll = null
  }
}, { passive: false })
window.addEventListener("pagehide", stopViewer)
document.addEventListener("visibilitychange", () => {
  if (document.hidden) stopViewer()
  else refresh()
})
setInterval(() => { if (!document.hidden) refresh() }, 5000)
refresh()
