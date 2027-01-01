// Separate, focused runs against an operator-attached browser. Only provisioned
// viewer credentials go to the device. Never enumerate or close unrelated tabs.
async function safari() {
  let path = '/session';
  async function command(endpoint, body) {
    const response = await fetch('http://127.0.0.1:55689' + path + endpoint, {
      method: body ? 'POST' : 'DELETE', headers: {'Content-Type':'application/json'},
      body: JSON.stringify(body), signal: AbortSignal.timeout(30000)
    });
    const {value} = await response.json();
    if (!response.ok) throw Error('SafariDriver: ' + value.error);
    return value;
  }
  const result = await command('', {capabilities:{alwaysMatch:{browserName:'safari'}}});
  path += '/' + result.sessionId;
  return {
    version:result.capabilities.browserVersion,
    goto:url => command('/url',{url}),
    evaluate:async (fn,arg) => {
      // WebDriver converts undefined fields to null. Serialize in Safari so
      // absent optional ICE fields stay absent and explicit nulls stay null.
      const result = await command('/execute/async', {
        script:'const done=arguments[1]; Promise.resolve().then(()=>(' + fn.toString() +
          ')(arguments[0])).then(v=>done(JSON.stringify({v})),()=>done({failed:true}))',
        args:[arg ?? null]
      });
      if (result.failed) throw Error('Safari viewer evaluation failed');
      return JSON.parse(result).v;
    },
    close:() => command('')
  };
}

async function android(playwright) {
  const exec = require('node:util').promisify(require('node:child_process').execFile);
  const adb = (...args) => exec('adb',['-d', ...args],{timeout:10000});
  const {stdout} = await adb('get-serialno');
  const forwards = await adb('forward','--list');
  if (!forwards.stdout.split('\n').includes(stdout.trim()+' tcp:59222 localabstract:chrome_devtools_remote'))
    throw Error('expected a USB Chrome debugging forward on 59222');
  if (process.env.DAPTIN_RTC_ANDROID_HANDOFF==='1') {
    const route = await adb('shell','ip','route','get','1.1.1.1');
    if (!/dev wlan/.test(route.stdout) || (await adb('shell','settings','get','global','mobile_data')).stdout.trim()!=='1')
      throw Error('handoff requires active Wi-Fi and enabled cellular data');
  }
  // Default CDP focus emulation keeps document.visibilityState visible on Home.
  const browser = await playwright.chromium.connectOverCDP('http://127.0.0.1:59222',{timeout:15000,noDefaults:true});
  const context = browser.contexts()[0];
  let page;
  try { page = await context.newPage(); }
  catch (error) { await browser.close(); throw error; }
  return {
    version:browser.version(),
    goto:url => page.goto(url,{timeout:15000}),
    evaluate:(fn,arg) => page.evaluate(fn,arg),
    async switchNetwork(wifi) {
      await adb('shell','svc','wifi',wifi?'enable':'disable');
      const end = Date.now()+20000;
      while (Date.now()<end) {
        const route = await adb('shell','ip','route','get','1.1.1.1').catch(()=>null);
        if (route && (wifi ? /dev wlan/ : /dev rmnet/).test(route.stdout)) return;
        await new Promise(resolve=>setTimeout(resolve,500));
      }
      throw Error('Android network transition failed');
    },
    async background() {
      await page.bringToFront();
      await page.evaluate(()=>{
        window.visibilityHistory=[document.visibilityState];
        document.addEventListener('visibilitychange',()=>window.visibilityHistory.push(document.visibilityState));
      });
      try {
        await adb('shell','input','keyevent','KEYCODE_HOME');
        await new Promise(resolve=>setTimeout(resolve,5000));
      } finally {
        await adb('shell','am','start','-a','android.intent.action.MAIN','-c','android.intent.category.LAUNCHER','-p','com.android.chrome');
        await page.bringToFront();
      }
      await page.waitForFunction(()=>!document.hidden,null,{timeout:5000});
      const history = await page.evaluate(()=>window.visibilityHistory);
      if (history[0]!=='visible' || !history.includes('hidden') || history.at(-1)!=='visible')
        throw Error('Android visibility transition missing');
      return history;
    },
    async close() {
      try { await page.close(); }
      finally { await browser.close(); } // Disconnect the CDP client.
    }
  };
}

module.exports = async function nativeViewer(engine, playwright, input, room, playback, sessions) {
  const page = engine === 'safari' ? await safari() : await android(playwright);
  async function wait(label, fn, arg, timeout=15000) {
    const end = Date.now()+timeout;
    while (Date.now()<end) {
      if (await page.evaluate(fn,arg)) return;
      await new Promise(resolve=>setTimeout(resolve,200));
    }
    const state = await page.evaluate(async()=>({
      visibility:document.visibilityState, connection:pc?.connectionState, subscriptions:subscriptions.size,
      videos:[...document.querySelectorAll('#videos video:not(#local)')].map(v=>({
        width:v.videoWidth,time:v.currentTime,paused:v.paused,hidden:v.hidden,ready:v.readyState
      })),
      inbound:pc ? [...(await pc.getStats()).values()].filter(r=>r.type==='inbound-rtp')
        .map(r=>({kind:r.kind,packets:r.packetsReceived,decoded:r.framesDecoded})) : []
    }));
    throw Error(engine+' timed out at '+label+' '+JSON.stringify(state));
  }
  const profile = 'relay-tls';
  async function join() {
    await page.evaluate(()=>document.getElementById('start').click());
    await wait('connection',()=>document.querySelector('#status').textContent==='connected',null,20000);
    sessions.push(await page.evaluate(()=>session));
    await page.evaluate(()=>document.getElementById('refresh').click());
    for (const kind of ['video:', 'audio:']) {
      await wait(kind,kind=>{
        const row=[...document.querySelectorAll('#streams p')].find(p=>p.textContent.startsWith(kind));
        const button=[...row?.querySelectorAll('button')||[]].find(b=>b.textContent==='Subscribe');
        if (!button) return false;
        button.click();
        return true;
      },kind);
    }
    await wait('render',()=>{
      const video=[...document.querySelectorAll('#videos video:not(#local)')].find(v=>v.videoWidth>0);
      video?.scrollIntoView();
      if (video?.paused && video.muted) video.play().catch(()=>{});
      return video?.videoWidth>0 && video.currentTime>0;
    },null,20000);
    return playback(page,profile);
  }
  try {
    await page.goto(input.appURL+'/index.html');
    const agent = await page.evaluate(()=>navigator.userAgent);
    if (engine==='android' && !agent.includes('Android')) throw Error('expected Chrome on Android');
    await page.evaluate(({viewer,room,profile,origin})=>{
      if (location.origin!==origin) throw Error('unexpected stage origin');
      const field=id=>document.getElementById(id);
      field('base').value=origin;
      field('email').value=viewer.email;
      field('password').value=viewer.password;
      field('room').value=room;
      field('network').value=profile;
      field('signin').click();
    },{viewer:input.viewer,room,profile,origin:input.baseURL});
    await wait('sign in',()=>document.querySelector('#authstatus').textContent.startsWith('Signed in'));
    const beforeDisruption = await join();
    if (page.background) {
      beforeDisruption.visibilityHistory = await page.background();
      beforeDisruption.afterAppRestore = await playback(page,profile);
    }
    await page.evaluate(()=>ws.close());
    await wait('disconnect',()=>!document.querySelector('#start').disabled);
    const current = await join();
    if (current.session===beforeDisruption.session) throw Error('reused admission');
    const handoffs=[];
    if (engine==='android' && process.env.DAPTIN_RTC_ANDROID_HANDOFF==='1') {
      const transition = async (wifi,previous) => {
        await page.switchNetwork(wifi);
        // The old TCP/TLS flow may be lost. Observe the application's actual
        // terminal state and never reuse a closed admission.
        await new Promise(resolve=>setTimeout(resolve,5000));
        const closed = await page.evaluate(()=>!document.querySelector('#start').disabled);
        const next = closed ? await join() : await playback(page,profile);
        if (closed === (next.session===previous.session)) throw Error('invalid handoff admission');
        handoffs.push({network:wifi?'wifi':'cellular',readmitted:closed,...next});
        return next;
      };
      let backOnWifi=false;
      try {
        const cellular=await transition(false,current);
        await transition(true,cellular);
        backOnWifi=true;
      } finally {
        if (!backOnWifi) await page.switchNetwork(true);
      }
    }
    await page.evaluate(()=>document.querySelector('#stop').click());
    await wait('leave',()=>!document.querySelector('#start').disabled);
    return {engine,version:page.version,agent,profile,beforeDisruption,handoffs,...current};
  } finally { await page.close(); }
};
