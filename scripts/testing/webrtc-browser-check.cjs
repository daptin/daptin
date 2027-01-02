// Runs the actual browser examples against normal Daptin resources/actions.
const fs = require('node:fs');
const path = require('node:path');
// Keep the raw candidate type: a TURN allocation can acquire a local prflx
// candidate when the SFU is reachable through the relay's private network.
function relayProfileProof(stats, profile) {
  if (!profile.startsWith('relay-')) return;
  const matches = url => typeof url === 'string' && (profile === 'relay-tls'
    ? url.startsWith('turns:') : url.startsWith('turn:') && url.includes('transport=' + profile.slice(6)));
  if (stats.iceTransportPolicy !== 'relay' || !stats.iceServerURLs?.length || !stats.iceServerURLs.every(matches))
    throw Error('relay profile did not restrict ICE to its TURN transport');
  const local = stats.localCandidate;
  if (local?.url && !matches(local.url)) throw Error('selected TURN transport differs from profile');
  if (local?.candidateType === 'relay') return {selected: local.id, kind: 'relay'};
  const allocation = local?.candidateType === 'prflx' && matches(local.url) &&
    Number.isInteger(local.port) && local.port > 0 && local.usernameFragment &&
    local.protocol === 'udp' && (local.relayProtocol === undefined || ['udp', 'tcp', 'tls'].includes(local.relayProtocol)) &&
    stats.relayCandidates?.find(r => r.candidateType === 'relay' && r.url === local.url &&
      r.port === local.port && r.usernameFragment === local.usernameFragment &&
      r.protocol === local.protocol && r.relayProtocol === local.relayProtocol);
  if (!allocation) throw Error('selected candidate has no proven TURN allocation: ' + local?.candidateType);
  return {selected: local.id, gathered: allocation.id, kind: 'turn-backed-prflx'};
}
// Camera and microphone access is opt-in for one explicit, trusted stage.
// Keep media out of all artifacts, including failure screenshots.
function capturePolicy({deviceOrigin, appURL, baseURL}) {
  const args = ['--autoplay-policy=no-user-gesture-required'];
  if (!deviceOrigin) return {visuals:true, launch:{args:[...args,'--use-fake-device-for-media-stream','--use-fake-ui-for-media-stream']}};
  if (deviceOrigin !== new URL(appURL).origin || deviceOrigin !== new URL(baseURL).origin ||
      new URL(deviceOrigin).protocol !== 'https:') throw Error('device capture requires matching HTTPS origins');
  return {visuals:false, launch:{channel:'chrome', args}};
}
// The matrix subscribes to one audio and one video track. Require progress on
// the same inbound reports, so replacement counters cannot mask a stalled track.
function mediaAdvanced(before, after) {
  return before.session === after.session && after.state === 'connected' &&
    ['audio','video'].every(kind => {
      const a = before.inbound.find(r => r.kind === kind);
      const b = after.inbound.find(r => r.kind === kind && r.id === a?.id);
      return a && b && b.packets > a.packets && b.bytes > a.bytes &&
        (kind === 'audio' || b.framesDecoded > a.framesDecoded);
    });
}
// A test DNS override leaves the trusted hostname, SNI and certificate checks
// intact. Block IPv4 TURN at the firewall to prove there was no fallback.
function ipv6Route(input, address) {
  if (!address) return;
  const url = new URL(input.appURL);
  if (!require('node:net').isIPv6(address) || address.includes('%') ||
      input.engines.length!==1 || input.engines[0]!=='chromium' ||
      input.profiles.length!==1 || input.profiles[0]!=='relay-tls' ||
      input.deviceOrigin || url.protocol!=='https:' ||
      url.origin!==input.baseURL || input.appURL!==input.baseURL)
    throw Error('IPv6 requires a dedicated synthetic Chromium TLS stage and IPv6 literal');
  return '--host-resolver-rules=MAP '+url.hostname+' ['+address+']';
}
function validateNativeRun(input) {
  if (!input.engines.some(name=>['safari','android'].includes(name))) return;
  if (input.engines.length!==1 || input.profiles.length!==1 || input.profiles[0]!=='relay-tls' ||
      input.deviceOrigin || input.soakSeconds || !input.baseURL.startsWith('https://') ||
      input.appURL!==input.baseURL || new URL(input.baseURL).origin!==input.baseURL)
    throw Error('native viewer requires a separate synthetic TURN/TLS run on one HTTPS origin');
}
module.exports = {relayProfileProof, capturePolicy, mediaAdvanced, validateNativeRun, ipv6Route};
if (require.main === module) (async () => {
  const input = JSON.parse(fs.readFileSync(0, 'utf8'));
  validateNativeRun(input);
  const capture = capturePolicy(input);
  const ipv6 = process.env.DAPTIN_RTC_BROWSER_IPV6;
  const route = ipv6Route(input,ipv6);
  if (route) capture.launch.args.push(route);
  const playwright = require(input.playwrightModule);
  fs.mkdirSync(input.output, {recursive: true});
  const results = [], browsers = [];
  const redact = value => String(value).replace(/([?&]token=)[^&\s"']+/g, '$1[redacted]');
  async function launch(engine) {
    const options = {headless: true};
    if (engine === 'chromium') Object.assign(options, capture.launch);
    if (engine === 'firefox' && input.loopback) options.firefoxUserPrefs = {'media.peerconnection.ice.loopback': true};
    const browser = await playwright[engine].launch(options); browsers.push(browser); return browser;
  }
  async function pageFor(browser, user, video) {
    const context = await browser.newContext({viewport: {width: 1280, height: 960}, ...(video && capture.visuals ? {recordVideo: {dir: input.output, size: {width: 1280, height: 960}}} : {})});
    if (input.deviceOrigin && user === input.publisher)
      await context.grantPermissions(['camera','microphone'], {origin:input.deviceOrigin});
    const page = await context.newPage();
    page.setDefaultTimeout(15000);
    page.on('pageerror', error => { results.push({browserError: redact(error.message)}); });
    await page.addInitScript(() => { window.rtcDiagnostics=[]; setInterval(async()=>{if(typeof pc === 'undefined'||!pc||pc.connectionState==='closed')return;try{window.rtcDiagnostics.push({at:Date.now(),state:pc.connectionState,ice:pc.iceConnectionState,stats:[...(await pc.getStats()).values()]});if(window.rtcDiagnostics.length>40)window.rtcDiagnostics.shift()}catch{ }},500) });
    await page.goto(input.appURL + '/index.html');
    await page.locator('#base').fill(input.baseURL);
    await page.locator('#email').fill(user.email); await page.locator('#password').fill(user.password);
    await page.locator('#signin').click();
    await page.waitForFunction(() => document.querySelector('#authstatus').textContent.startsWith('Signed in'));
    await page.locator('#sharing summary').click();await page.locator('#group').fill(input.group);await page.locator('#sharing summary').click();
    return {context, page};
  }
  async function connected(page) {
    await page.waitForFunction(() => document.querySelector('#status').textContent === 'connected', null, {timeout: 20000});
    return page.evaluate(() => session);
  }
  async function stream(page) {
    // Refresh and subscribe both replace the entire list. Wait for each new
    // DOM before clicking again or a detached button can swallow the click.
    const rows = page.locator('#streams p');
    const previous = await rows.first().elementHandle();
    await page.locator('#refresh').click();
    await previous.waitForElementState('hidden', {timeout:15000});
    for (const kind of ['video:', 'audio:']) {
      const row = rows.filter({hasText:kind});
      await row.getByRole('button', {name:'Subscribe', exact:true}).click();
      await row.getByRole('button', {name:'Unsubscribe', exact:true}).waitFor();
      // The remote video is above the buttons and starts hidden. Its first
      // metadata event can move the audio button between pointer down and up.
      if (kind === 'video:') await page.locator('#videos video:not(#local):visible').first().waitFor();
    }
    await page.waitForFunction(() => [...document.querySelectorAll('#videos video:not(#local)')].some(video => video.videoWidth > 0 && video.currentTime > 0), null, {timeout: 20000});
  }
  async function inspect(page) {
    return page.evaluate(async () => {
      const stats = await pc.getStats(); let pair;
      for (const r of stats.values()) if (r.type === 'transport' && r.selectedCandidatePairId) pair = stats.get(r.selectedCandidatePairId);
      if (!pair) for (const r of stats.values()) if (r.type === 'candidate-pair' && r.nominated && r.state === 'succeeded') pair = r;
      const local = pair && stats.get(pair.localCandidateId), remote = pair && stats.get(pair.remoteCandidateId);
      const candidate = r => r && ({id:r.id,candidateType:r.candidateType,port:r.port,protocol:r.protocol,relayProtocol:r.relayProtocol,url:r.url,usernameFragment:r.usernameFragment});
      return {iceTransportPolicy:pc.getConfiguration().iceTransportPolicy,
        iceServerURLs:pc.getConfiguration().iceServers.flatMap(s => Array.isArray(s.urls)?s.urls:[s.urls]),
        localCandidate:candidate(local),relayCandidates:[...stats.values()].filter(r=>r.type==='local-candidate'&&r.candidateType==='relay').map(candidate),
        session, state: pc.connectionState, local: local?.candidateType, remote: remote?.candidateType, protocol: local?.protocol, relayProtocol: local?.relayProtocol,
        rttSeconds: pair?.currentRoundTripTime, inbound: [...stats.values()].filter(r => r.type === 'inbound-rtp').map(r => ({id:r.id, kind: r.kind, bytes: r.bytesReceived, packets: r.packetsReceived, lost: r.packetsLost, jitterSeconds: r.jitter, framesDecoded: r.framesDecoded})),
        video: [...document.querySelectorAll('#videos video:not(#local)')].map(v => ({width: v.videoWidth, height: v.videoHeight, time: v.currentTime})),
        persistentTokens: [localStorage.getItem('token'), sessionStorage.getItem('token')].filter(Boolean).length};
    });
  }
  async function playback(page, profile) {
    let before = await inspect(page);
    const end = Date.now()+5000;
    while (Date.now()<end) {
      await new Promise(resolve=>setTimeout(resolve,250));
      const after = await inspect(page);
      if (mediaAdvanced(before,after)) {
        after.relayProof = relayProfileProof(after,profile);
        if (after.persistentTokens) throw Error('demo persisted an authentication token');
        return {...after,initialInbound:before.inbound};
      }
      if (!before.inbound.some(r=>r.kind==='audio') || !before.inbound.some(r=>r.kind==='video')) before=after;
    }
    throw Error('audio packets, video packets or decoded frames did not advance');
  }
  const publisherBrowser = await launch('chromium');
  const publisher = await pageFor(publisherBrowser, input.publisher, true);
  const sessions = [];
  try {
    await publisher.page.locator('#create').click();
    await publisher.page.waitForFunction(() => document.querySelector('#log').textContent.includes('Room '));
    const room = await publisher.page.locator('#room').inputValue();
    let device;
    const tlsPublisher = input.deviceOrigin || (input.profiles.length===1 && input.profiles[0]==='relay-tls');
    if (tlsPublisher) await publisher.page.locator('#network').selectOption('relay-tls');
    await publisher.page.locator('#camera').check();
    await publisher.page.locator('#start').click();
    try {
      sessions.push(await connected(publisher.page));
    } catch (error) {
      const log = await publisher.page.locator('#log').textContent();
      throw Error(`publisher: ${redact(error.message)}; UI: ${redact(log)}`);
    }
    const publisherStats = await inspect(publisher.page);
    if (tlsPublisher) publisherStats.relayProof = relayProfileProof(publisherStats, 'relay-tls');
    if (input.deviceOrigin) {
      const stats = publisherStats;
      const relayProof = stats.relayProof;
      const settings = await publisher.page.evaluate(() => {
        const [camera] = local.getVideoTracks(), [mic] = local.getAudioTracks();
        if (![camera,mic].every(t => t?.readyState === 'live' && t.enabled && !/fake|virtual/i.test(t.label)))
          throw Error('live device tracks unavailable');
        const {width,height,frameRate} = camera.getSettings();
        return {width,height,frameRate,sampleRate:mic.getSettings().sampleRate};
      });
      device = {session:stats.session, version:publisherBrowser.version(), relayProof, iceServerURLs:stats.iceServerURLs, localCandidate:stats.localCandidate, ...settings};
    }
    for (const engine of input.engines) {
      if (engine==='safari' || engine==='android') {
        const nativeViewer = require('./webrtc-native-viewer.cjs');
        results.push(await nativeViewer(engine,playwright,input,room,playback,sessions));
        continue;
      }
      const browser = engine === 'chromium' ? publisherBrowser : await launch(engine);
      for (const profile of input.profiles) {
        const viewer = await pageFor(browser, input.viewer, engine === 'chromium' && profile === 'auto');
        const samples = [];
        let lastCheck;
        try {
          await viewer.page.locator('#room').fill(room); await viewer.page.locator('#network').selectOption(profile);
          await viewer.page.locator('#start').click(); sessions.push(await connected(viewer.page)); await stream(viewer.page);
          let stats = await playback(viewer.page,profile);
          if (engine === 'chromium' && profile === 'auto') {
            const video = publisher.page.locator('#streams p').filter({hasText: 'video:'});
            await video.getByRole('button', {name: 'Mute', exact: true}).click();
            await video.getByRole('button', {name: 'Unmute', exact: true}).click();
            const old = stats.session;
            // Signaling loss uses the same cleanup path as Leave and revocation.
            await viewer.page.evaluate(() => ws.close());
            await viewer.page.waitForFunction(() => !document.querySelector('#start').disabled);
            await viewer.page.locator('#start').click(); const fresh = await connected(viewer.page);
            if (fresh === old) throw Error('reconnect reused a terminal admission'); sessions.push(fresh);
            await stream(viewer.page);
            const previousSession = stats;
            stats = await playback(viewer.page,profile);
            stats.beforeDisruption = previousSession;
          }
          if (input.soakSeconds && engine === input.engines.at(-1) && profile === input.profiles.at(-1)) {
            await viewer.page.evaluate(() => [...document.querySelectorAll('#videos video:not(#local)')].find(v => v.videoWidth > 0 && v.currentTime > 0)?.scrollIntoView());
            const end = Date.now() + input.soakSeconds * 1000;
            const audioPackets = sample => sample.inbound.filter(r => r.kind === 'audio').reduce((n,r) => n + (r.packets || 0), 0);
            let previousSample = stats;
            let previousAudio = audioPackets(stats);
            let previous = stats.inbound.filter(r => r.kind === 'video').reduce((n,r) => n + (r.packets || 0), 0);
            while (Date.now() < end) {
              await new Promise(resolve => setTimeout(resolve, Math.min(5000, end - Date.now())));
              const sample = await inspect(viewer.page);
              lastCheck = {before:previousSample.inbound, after:sample.inbound};
              sample.relayProof = relayProfileProof(sample, profile);
              const packets = sample.inbound.filter(r => r.kind === 'video').reduce((n,r) => n + (r.packets || 0), 0);
              if (sample.state !== 'connected' || packets <= previous) throw Error('soak media stalled');
              if (device && audioPackets(sample) <= previousAudio) throw Error('device microphone delivery stalled');
              if (!mediaAdvanced(previousSample,sample)) throw Error('soak audio or decoded video stalled');
              previousSample = sample;
              previousAudio = audioPackets(sample);
              previous = packets;
              await viewer.page.evaluate(() => new Promise((resolve,reject) => {
                const video = [...document.querySelectorAll('#videos video:not(#local)')].find(v => v.videoWidth > 0 && v.currentTime > 0);
                if (!video) return reject(Error('no playing video'));
                const timer = setTimeout(() => reject(Error('soak playback frame stalled')),5000);
                video.requestVideoFrameCallback(() => {clearTimeout(timer);resolve()});
              }));
              samples.push({at: new Date().toISOString(), ...sample});
            }
            stats.soakSeconds = input.soakSeconds; stats.soakSamples = samples;
          }
          if (capture.visuals) await viewer.page.screenshot({path: path.join(input.output, `${engine}-${profile}.png`), fullPage: true, mask: [viewer.page.locator('#token:visible'), viewer.page.locator('#password:visible')]});
          results.push({engine, version: browser.version(), profile, ...stats});
          await viewer.page.locator('#stop').click();
          await viewer.page.waitForFunction(() => !document.querySelector('#start').disabled);
        } catch (error) {
          const snapshot = page => page.evaluate(async () => ({history: window.rtcDiagnostics, state: typeof pc !== 'undefined' && pc?.connectionState, stats: typeof pc !== 'undefined' && pc ? [...(await pc.getStats()).values()] : []})).catch(()=>({}));
          const [diagnostics, publisherDiagnostics] = await Promise.all([snapshot(viewer.page), snapshot(publisher.page)]);
          fs.writeFileSync(path.join(input.output, `${engine}-${profile}-failure.json`),JSON.stringify({error:redact(error.message),device,lastCheck,samples,diagnostics,publisherDiagnostics,results},null,2));
          if (capture.visuals) await viewer.page.screenshot({path: path.join(input.output, `${engine}-${profile}-failure.png`), fullPage: true, mask: [viewer.page.locator('#token:visible'), viewer.page.locator('#password:visible')]}).catch(() => {});
          throw Error(`${engine}/${profile}: ${redact(error.message)}; UI: ${redact(await viewer.page.locator('#log').textContent())}`);
        } finally { const video=viewer.page.video(); await viewer.context.close(); if(video){await video.saveAs(path.join(input.output,`${engine}-${profile}.webm`));await video.delete()} }
      }
    }
    if (capture.visuals) await publisher.page.screenshot({path: path.join(input.output, 'presenter.png'), fullPage: true, mask: [publisher.page.locator('#token:visible'), publisher.page.locator('#password:visible')]});
    await publisher.page.locator('#stop').click();
    await publisher.page.waitForFunction(() => !document.querySelector('#start').disabled);
    if (!(await publisher.page.evaluate(() => local.getTracks().every(track => track.readyState === 'ended')))) throw Error('Leave retained capture tracks');
    const report = {room, sessions, ipv6, publisherStats, device, loopbackFixture:!!input.loopback, results}; fs.writeFileSync(path.join(input.output, 'browser-results.json'), JSON.stringify(report, null, 2));
    console.log(JSON.stringify(report));
  } finally { const video=publisher.page.video(); await publisher.context.close(); if(video){await video.saveAs(path.join(input.output,'presenter.webm'));await video.delete()} for (const browser of browsers) await browser.close(); }
})().catch(error => { console.error(String(error)); process.exitCode = 1; });
