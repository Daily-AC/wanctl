// Run with node tools/portalpreview/sweep.mjs --gallery-only --base <preview URL>.
// Input is dispatched through the browser, not through the app's private state.
import assert from 'node:assert/strict';
import { join } from 'node:path';
import { setTimeout as wait } from 'node:timers/promises';

export async function checkGallery(cdp, base, out) {
  const { send } = cdp;
  const read = expr => cdp.eval('return ' + expr);
  const until = async expr => {
    for (let i = 0; i < 160; i++) {
      if (await read(expr)) return;
      await wait(25);
    }
    throw Error('Gallery not ready: ' + expr);
  };
  const navigate = async (params, hash = '') => {
    await send('Page.navigate', { url: 'about:blank' });
    await send('Page.navigate', { url: base + '/?avatar=off&' + params + hash });
    await until("document.querySelector('#grid [aria-current=true]') && window.previewRequests");
    await cdp.eval('await document.fonts.ready');
  };
  const key = async (key, modifiers = 0) => {
    const code = key === 'k' ? 'KeyK' : key;
    const windowsVirtualKeyCode = key === 'Tab' ? 9 : undefined;
    for (const type of ['rawKeyDown', 'keyUp']) await send('Input.dispatchKeyEvent', { type, key, code, modifiers, windowsVirtualKeyCode });
  };
  const point = async selector => {
    const result = await cdp.eval(`
      const el=document.querySelector(${JSON.stringify(selector)});
      el.scrollIntoView({block:'nearest',inline:'nearest'});
      const r=el.getBoundingClientRect(), x=r.x+r.width/2, y=r.y+r.height/2;
      const hit=document.elementFromPoint(x,y);
      return {x, y, hit:el.contains(hit), target:hit?.id || hit?.className};
    `);
    assert.ok(result.hit, 'Occluded target ' + selector + ': ' + JSON.stringify(result));
    return { x: result.x, y: result.y };
  };
  const click = async selector => {
    const p = await point(selector);
    for (const type of ['mousePressed', 'mouseReleased']) {
      await send('Input.dispatchMouseEvent', { type, ...p, button: 'left', clickCount: 1 });
    }
  };
  const settled = async () => {
    await cdp.eval('await Promise.all(document.getAnimations().map(a => a.finished.catch(()=>{})))');
    await until("!document.querySelector('.slide[aria-hidden=true]')");
    // Wait for the final transform to reach hit testing on the compositor.
    await cdp.eval('await new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(resolve)))');
  };
  const current = async (device, type) => {
    await until(`document.querySelector('#grid [aria-current=true]')?.dataset.dev===${JSON.stringify(device)}
      && document.querySelector('#stage')?.dataset.type===${JSON.stringify(type)}`);
    await settled();
    const shape = await cdp.eval(`
      const r=document.querySelector('#stage').getBoundingClientRect();
      return {ratio:r.width/r.height,count:document.querySelectorAll('#grid [aria-current=true]').length,
        primary:document.querySelectorAll('#dActions .primary:not([hidden])').length};
    `);
    assert.ok(Math.abs(shape.ratio - 1.6) < .001, 'stage ratio for ' + device);
    assert.equal(shape.count, 1);
    assert.equal(shape.primary, 1);
    // After closing a sheet and swiping, the new slide must still accept input.
    await point('#dActions .primary');
  };
  const windows = 'DESKTOP-RQFV0SH-workstation-long';
  for (const [width, height, lang] of [[1440,900,'en'], [390,844,'zh']]) {
    const mobile = width < 500;
    await send('Emulation.setDeviceMetricsOverride', { width, height, deviceScaleFactor: 2, mobile });
    await send('Emulation.setTouchEmulationEnabled', { enabled: mobile, maxTouchPoints: mobile ? 5 : 1 });
    await send('Emulation.setFocusEmulationEnabled', { enabled: true });
    await navigate('scene=many&adb=connected&lang=' + lang);
    await current('bench-02', 'phone');
    await cdp.shot(join(out, 'phone-' + width + '.png'));
    await until("document.querySelectorAll('#asks .ask').length === 3");
    assert.equal(await read("document.querySelectorAll('#grid .dev').length"), 48);
    assert.equal(await read("window.previewRequests.filter(r=>r.path.endsWith('/console')).length"), 1);
    await key('ArrowLeft');
    await current('bench-02', 'phone');
    await key('ArrowRight');
    await current(windows, 'desktop');
    await cdp.shot(join(out, 'windows-' + width + '.png'));
    await click('.stage-review');
    await settled();
    await key('ArrowRight');
    assert.equal(await read("document.querySelector('#grid [aria-current=true]').dataset.dev"), windows);
    assert.ok(await read("document.querySelector('#dAsks .cmd').innerText.includes('--resume')"));
    await key('Escape');
    await click('#grid [data-dev=atlas]');
    await current('atlas', 'server');
    assert.ok(await read("document.querySelector('.terminal-body').innerText.includes('nvidia-smi')"));
    const { x, y } = await point('#stage');
    const checkPreview = async () => {
      await until("document.querySelector('.neighbor h1')?.textContent==='kestrel'");
      assert.equal(await read("window.previewRequests.some(r=>r.device==='kestrel')"), false, 'dragging cannot open a console');
    };
    if (mobile) {
      await send('Input.dispatchTouchEvent', { type:'touchStart', touchPoints:[{ x, y }] });
      for (const delta of [10,45,80,120]) {
        await send('Input.dispatchTouchEvent', { type:'touchMove', touchPoints:[{ x:x-delta, y }] });
      }
      await checkPreview();
      await send('Input.dispatchTouchEvent', { type:'touchEnd', touchPoints:[] });
    } else {
      await send('Input.dispatchMouseEvent', { type:'mousePressed', x, y, button:'left', buttons:1, clickCount:1 });
      for (const delta of [20,60,110,170]) {
        await send('Input.dispatchMouseEvent', { type:'mouseMoved', x:x-delta, y, button:'left', buttons:1 });
      }
      await checkPreview();
      await send('Input.dispatchMouseEvent', { type:'mouseReleased', x:x-170, y, button:'left', clickCount:1 });
    }
    await current('kestrel', 'desktop');
    assert.ok(await read("document.querySelector('.taskbar').textContent.includes('macOS')"));
    for (let i=0; i<6; i++) {
      await send('Input.dispatchMouseEvent', { type:'mouseWheel', x, y, deltaX:16, deltaY:0 });
    }
    await current('mill-01', 'sleep');
    await cdp.shot(join(out, 'offline-' + width + '.png'));
    assert.equal(await read("document.querySelectorAll('#dActions button:disabled:not([hidden])').length"), 0);
    await key('k', mobile ? 2 : 4);
    await until("document.activeElement.id==='jumpInput'");
    await send('Input.insertText', { text:'worker-2' });
    await key('ArrowDown');
    await key('Enter');
    await current('worker-20', 'server');
    await until(`(()=>{const b=document.querySelector('#grid [aria-current=true]').getBoundingClientRect();
      return Math.abs(b.left+b.width/2-innerWidth/2)<1.1})()`);
    await cdp.shot(join(out, 'many-' + width + '.png'));

    await send('Emulation.setEmulatedMedia', {features:[{name:'prefers-reduced-motion',value:'reduce'}]});
    await key('ArrowRight');
    assert.equal(await read("document.querySelectorAll('#track .slide').length"), 1);
    await current('worker-21', 'server');
    await click('#jump');
    await send('Input.insertText', {text:'rowan'});
    await key('Enter');
    await current('slate', 'server');
    await key('ArrowRight');
    await current('quarry', 'server');
    assert.equal(await read("document.querySelectorAll('#asks .ask[data-dev=quarry]').length"), 0);
    await click('[data-tab=trust]');
    await click('#dMode');
    await key('ArrowDown');
    await key('Enter');
    await until("!!document.querySelector('#ask.show')");
    await key('Escape');
    assert.equal(await read("document.activeElement.id"), 'dMode');
    assert.equal(await read("window.previewRequests.some(r=>r.path.endsWith('/mode'))"),false);
    await key('Escape');
    await click('#allWaiting');
    await settled();
    for (let i=3; i>0; i--) {
      await click('#asks .ask :is([data-v=n],[data-pv=n])');
      await until("document.querySelectorAll('#asks .ask').length===" + (i-1));
    }
    assert.ok(await read("document.querySelector('#allWaiting').hidden && !document.querySelector('#deviceSheet.show')"));
    await send('Emulation.setEmulatedMedia', { features:[] });

    // Open every section from the gear. A working hash alone is insufficient
    // on mobile, where returning to the section list is a separate route.
    await click('#ver');
    await until("!!document.querySelector('#clSheet.show details')");
    await key('Escape');
    await click('#gear');
    await until("document.querySelector('.settings').dataset.level==='list'");
    await point('#webfetchConnect');
    await point('#docsLink');
    for (const section of ['tokens','email','notify','telemetry','invites','friends','acl','downloads','audit']) {
      await click('.sgroup [data-s=' + section + ']');
      await until(`location.hash==='#settings/${section}' && !!document.querySelector('.sview.show[data-s=${section}]').getClientRects().length`);
      if (mobile) await click('#sBack');
    }
    await click('#sClose');
    await current('quarry', 'server');
    assert.deepEqual(cdp.takeErrors(), []);
    console.log('PASS ' + width + 'px: stages, keyboard, drag/swipe, wheel burst, dock, search, reduced motion, nested Escape, owner aggregate, release notes and settings.');
  }

  // Deliver stale snapshots deliberately, even if the browser aborted a fetch.
  await navigate('lang=en&scene=noask', '#device/kestrel');
  await current('kestrel', 'desktop');
  await cdp.eval(`
    const original=window.fetch;
    window.fetch=async (url,opts)=>{
      const r=await original(url,opts);
      if(url.endsWith('console?device=bench-02'))await new Promise(resolve=>window.releaseConsole=resolve);
      if(url.endsWith('logs?device=slate'))await new Promise(resolve=>window.releaseLog=resolve);
      return r;
    };
    document.querySelector('#grid [data-dev=bench-02]').click();
  `);
  await until("typeof window.releaseConsole==='function'");
  await cdp.eval("document.querySelector('#grid [data-dev=slate]').click()");
  await until("typeof window.releaseLog==='function'");
  await cdp.eval("document.querySelector('#grid [data-dev=kestrel]').click()");
  await current('kestrel', 'desktop');
  await cdp.eval('window.releaseConsole();window.releaseLog();await new Promise(requestAnimationFrame)');
  assert.equal(await read("document.querySelector('#stage').dataset.type"),'desktop');
  assert.equal(await read("document.querySelector('#devlog').children.length"),0);
  assert.equal(await read("document.querySelector('#dMode').classList.contains('bypass')"),true);

  const fp = 'SHA256:Lq7WdEr2ZmXc4Nv8TbKiA1YpHs6UoJf3RgQeSxCwPaB=';
  const pair = '#pair?device=quarry&fp=' + encodeURIComponent(fp);
  await send('Page.navigate', {url:base + '/login.html' + pair});
  // The link is parsed before auth.js appends the fragment to its next URL.
  await until("document.readyState==='complete' && !!document.querySelector('a.btn.go')");
  assert.equal(await read("new URL(document.querySelector('a.btn.go').href).searchParams.get('next')"), '/' + pair);
  await navigate('lang=en&slow=200', pair);
  await until("!!document.querySelector('#pair.show #pairYes:not(:disabled):not([hidden])')");
  assert.ok(await read("document.querySelector('#pairKV').innerText.includes('rowan')"));
  await key('Escape');
  assert.equal(await read('location.hash'), '#devices');
  await navigate('lang=en', pair.replace('quarry','slate'));
  await until("!!document.querySelector('#pair.show #pairYes[hidden]')");
  assert.equal(await read("window.previewRequests.some(r=>r.device==='slate' && r.path.endsWith('/console'))"),false);
  assert.deepEqual(cdp.takeErrors(), []);
  console.log('PASS: late console and log responses, login hash preservation, managed and use-only pairing gates.');

  await send('Emulation.setDeviceMetricsOverride', { width: 1200, height: 900, deviceScaleFactor: 1, mobile: false });
  await send('Emulation.setTouchEmulationEnabled', { enabled: false });

  // Switching to a share hides owner actions. Stepping to the last device
  // disables the arrow. Both transitions must keep keyboard focus in the gallery.
  await navigate('lang=en', '#device/orchard');
  await current('orchard', 'sleep');
  const focus = async id => {
    await cdp.eval(`document.getElementById('${id}').focus()`);
    assert.equal(await read('document.activeElement.id'), id);
  };
  const focusedDevice = () => read("document.activeElement.matches('#grid [aria-current=true]') && document.activeElement.dataset.dev");
  await focus('dGear');
  await key('ArrowRight');
  await current('slate', 'server');
  assert.equal(await focusedDevice(), 'slate', 'focus after hiding device settings');
  await focus('nextDevice');
  await key('ArrowRight');
  await current('quarry', 'server');
  assert.equal(await focusedDevice(), 'quarry', 'focus after disabling the next arrow');
  await click('[data-tab=trust]');
  await settled();
  await click('#dMode');
  await key('Tab');
  assert.equal(await read('document.activeElement.id'), 'rAdd', 'Tab from the open mode menu');
  await click('#dMode');
  await key('Tab', 8);
  assert.equal(await read('document.activeElement.id'), 'dsClose', 'Shift+Tab from the open mode menu');
  assert.ok(await read("document.querySelector('#dModeList').hidden && !!document.querySelector('#deviceSheet.show')"));
  assert.equal(await read("window.previewRequests.some(r=>r.path.endsWith('/mode'))"), false);

  // Capture the OFF snapshot before releasing the first read. A second open
  // and a successful POST to the same device must supersede it.
  await navigate('lang=en', '#device/kestrel');
  await current('kestrel', 'desktop');
  await cdp.eval(`
    const original = window.fetch;
    window.fetch = async (url, opts) => {
      const reply = await original(url, opts);
      if (url.endsWith('/notify?device=kestrel') && !window.releaseNotify) {
        await new Promise(resolve => window.releaseNotify = resolve);
      }
      return reply;
    };
  `);
  await click('#dGear');
  await until("typeof window.releaseNotify === 'function'");
  await key('Escape');
  await click('#dGear');
  await until("!!document.querySelector('#dsNotifySw').getClientRects().length");
  await settled();
  await click('#dsNotifySw');
  await until("document.querySelector('#dsNotifySw').getAttribute('aria-checked') === 'true'");
  await cdp.eval('window.releaseNotify()');
  await settled();
  assert.ok(await read("!!document.querySelector('#dsNotify:not([hidden]) #dsNotifySw.on[aria-checked=true]')"),
    'stale notification GET overwrote the saved setting');

  // The reverse ordering matters too. Reopening while the write is in
  // flight must not start another GET until the server has saved the change.
  await cdp.eval(`
    const original = window.fetch;
    window.fetch = async (url, opts) => {
      if (url === '/api/devices/notify' && opts?.method === 'POST') {
        await new Promise(resolve => window.commitNotify = resolve);
      }
      return original(url, opts);
    };
  `);
  await click('#dsNotifySw');
  await until("typeof window.commitNotify === 'function'");
  await key('Escape');
  await click('#dGear');
  await settled();
  assert.equal(await read("window.previewRequests.filter(r=>r.path==='/api/devices/notify' && r.method==='GET').length"), 2,
    'a reopened sheet must wait for its pending save');
  await cdp.eval('window.commitNotify()');
  await until("!!document.querySelector('#dsNotify:not([hidden]) #dsNotifySw[aria-checked=false]')");

  // Keep the requested route until the user's permissions can be resolved.
  const failIdentity = async (params, hash) => {
    await send('Page.navigate', { url: 'about:blank' });
    await send('Page.navigate', { url: base + '/?avatar=off&scene=me-retry&' + params + hash });
    await until("window.previewRequests?.some(r=>r.path==='/api/me') && document.querySelector('#obGo, #grid [aria-current=true]')");
  };
  await failIdentity('lang=en', '#device/bench-02/settings');
  assert.equal(await read("document.querySelector('#dShared').getClientRects().length"), 0);
  assert.equal(await read("window.previewRequests.some(r=>r.path.startsWith('/api/devices/'))"), false);
  await cdp.eval("document.dispatchEvent(new Event('visibilitychange')); window.dispatchEvent(new Event('online'))");
  await until("!!document.querySelector('#deviceSheet.show [data-pane=settings].show') && !!document.querySelector('.phone-screen')");
  await settled();
  const account = await cdp.eval(`
    return {
      identityReads: window.previewRequests.filter(r=>r.path==='/api/me').length,
      owner: !document.querySelector('#dGear').hidden && document.querySelector('#dShared').hidden,
      originalRoute: location.hash === '#device/bench-02/settings',
      privileges: !document.querySelector('#sInvites').hidden && !document.querySelector('#sEmail').hidden
    };
  `);
  assert.deepEqual(account, { identityReads: 2, owner: true, originalRoute: true, privileges: true });

  await failIdentity('lang=zh&role=user', '#device/slate/settings');
  assert.equal(await read("document.querySelector('#obGo').textContent"), '重试');
  await click('#obGo');
  await current('slate', 'server');
  assert.equal(await read('location.hash'), '#device/slate');
  assert.ok(await read("['dGear','dPackages','sInvites'].every(id=>document.getElementById(id).hidden)"));
  assert.ok(await read("!document.querySelector('#dShared').hidden && document.querySelector('#dMode').disabled"));
  assert.equal(await read("window.previewRequests.some(r=>r.device==='slate' && r.path!=='/api/devices/logs')"), false);
  assert.deepEqual(cdp.takeErrors(), []);
  console.log('PASS: focus after device changes, mode menu Tab order, stale notification read, identity retry and owner settings recovery.');
}
