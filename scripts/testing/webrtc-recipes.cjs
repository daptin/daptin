// Driven by the disposable Go fixture. Only this process and the existing
// provisioning CLI receive the administrator token, never a browser context.
const assert = require('node:assert/strict');
const {execFileSync} = require('node:child_process');
const {capturePolicy} = require('./webrtc-browser-check.cjs');
const input = JSON.parse(require('node:fs').readFileSync(0, 'utf8'));
const {appURL, baseURL, users} = input;
const sessions = {host: [], peer: [], speaker: [], audience: []};
const errors = [];
const samples = [];

function grant(name, profile, room, streams = []) {
  const result = execFileSync('python3', ['examples/webrtc/media_harness.py', 'provision',
    profile, users[name].group, '--room', room, ...streams.flatMap(id => ['--stream', id]), '--apply'],
    {env: {...process.env, DAPTIN_URL:baseURL, DAPTIN_TOKEN:input.admin}, timeout:15000});
  assert.ok(JSON.parse(result).applied);
}
async function open(browser, name, url) {
  const page = await browser.newPage();
  page.setDefaultTimeout(15000);
  page.on('response', r => {
    if (r.status() >= 400) console.error(name, r.request().method(), new URL(r.url()).pathname, r.status());
  });
  page.on('pageerror', e => errors.push(e.name));
  await page.goto(url);
  await page.locator('#base, #url').fill(baseURL);
  await page.fill('#email', users[name].email);
  await page.fill('#password', users[name].password);
  await page.click('#signin');
  await page.waitForFunction(() => el('authstatus').textContent.startsWith('Signed in'));
  return page;
}
async function create(page) {
  await page.click('#create');
  await page.waitForFunction(() => el('room').value);
  return page.inputValue('#room');
}
async function join(page, name) {
  await page.click('#start');
  await page.waitForFunction(() => pc?.connectionState === 'connected');
  sessions[name].push(await page.evaluate(() => session));
}
async function publications(page, count) {
  await page.waitForFunction(n => localPublications.size === n, count);
  return page.evaluate(() => [...localPublications.keys()]);
}
async function playback(page, audio) {
  const deadline = Date.now() + 15000;
  let first, current;
  while (Date.now() < deadline) {
    current = await page.evaluate(async () => {
      if (pc?.connectionState !== 'connected') return {};
      const inbound = [...(await pc.getStats()).values()].filter(s => s.type === 'inbound-rtp');
      return {
        frames:inbound.find(s => s.kind === 'video')?.framesDecoded,
        packets:inbound.find(s => s.kind === 'audio')?.packetsReceived,
        rendered:[...document.querySelectorAll('video:not(#local)')].some(v => v.videoWidth && v.currentTime > 0)
      };
    });
    if (current.rendered && current.frames > 2 && (!audio || current.packets > 2)) {
      if (first && current.frames > first.frames && (!audio || current.packets > first.packets)) {
        samples.push({session:await page.evaluate(() => session), ...current});
        return;
      }
      first ??= current;
    }
    await new Promise(resolve => setTimeout(resolve,100));
  }
  throw Error('No playback progress: '+JSON.stringify({first,current}));
}
async function subscribe(page, ids) {
  await page.click('#refresh');
  for (const id of ids) {
    await page.locator('#streams p').filter({hasText:id}).getByRole('button', {name:'Subscribe',exact:true}).click();
    await page.waitForFunction(ref => subscriptions.has(ref), id);
  }
  await playback(page, ids.length === 2);
}
async function meeting(browser) {
  const host = await open(browser, 'host', appURL+'/?private=discard#fragment');
  const room = await create(host);
  await host.evaluate(() => {navigator.clipboard.writeText = async value => {window.invitation=value;};});
  await host.click('#invite');
  const link = await host.evaluate(() => window.invitation);
  assert.equal(link, appURL+'/?room='+room);
  await host.check('#camera');
  await join(host, 'host');
  const av = await publications(host, 2);
  grant('peer', 'participant', room, av);
  const peer = await open(browser, 'peer', link);
  assert.equal(await peer.inputValue('#room'), room);
  await join(peer, 'peer');
  await subscribe(peer, av);
  // Both participants may run mute, but only the publisher controls this row.
  const camera = await host.evaluate(() => [...localPublications].find(([,t]) => t.kind === 'video')[0]);
  const deniedMute = peer.waitForResponse(r => r.request().method()==='POST' && r.url().endsWith('/rtc_stream/mute'));
  await peer.evaluate(id => action('rtc_stream','mute',id).catch(() => {}),camera);
  assert.equal((await deniedMute).status(),403);
  const own = host.locator('#streams p').filter({hasText:camera});
  await own.getByRole('button',{name:'Mute',exact:true}).click();
  await own.getByRole('button',{name:'Unmute',exact:true}).click();
  await own.getByRole('button',{name:'Mute',exact:true}).waitFor();
  await playback(peer,true);
  // Switch live sources in place without renegotiating the published streams.
  await host.evaluate(async () => {
    const replacements = await navigator.mediaDevices.getUserMedia({audio:true, video:true});
    for (const [id, old] of localPublications) {
      const next = replacements.getTracks().find(track => track.kind === old.kind);
      if (!next || next.id === old.id) throw Error('missing replacement source');
      await pc.getSenders().find(sender => sender.track === old).replaceTrack(next);
      next.onended = old.onended;
      local.removeTrack(old);
      old.stop();
      local.addTrack(next);
      localPublications.set(id,next);
    }
  });
  assert.deepEqual(await publications(host,2),av);
  await playback(peer,true);
  // Model a dismissed picker without opening an OS dialog or sharing the desktop.
  await peer.evaluate(() => {
    navigator.mediaDevices.getDisplayMedia = async () => {
      throw new DOMException('Picker cancelled','NotAllowedError');
    };
  });
  await peer.click('#addscreen');
  await peer.waitForFunction(() => document.querySelector('#log').textContent.includes('Picker cancelled'));
  assert.equal(await peer.evaluate(() => localPublications.size),0);
  assert.equal(await peer.evaluate(() => session),sessions.peer.at(-1));
  await playback(peer,true);
  // Synthetic display input exercises the screen path without capturing a desktop.
  await peer.evaluate(() => {
    navigator.mediaDevices.getDisplayMedia = async () => {
      const canvas = document.createElement('canvas');
      const ctx = canvas.getContext('2d');
      let frame = 0;
      const timer = setInterval(() => {
        ctx.fillStyle = ++frame % 2 ? 'blue' : 'green';
        ctx.fillRect(0,0,canvas.width,canvas.height);
      }, 100);
      const media = canvas.captureStream(10);
      media.oninactive = () => clearInterval(timer);
      return media;
    };
  });
  await peer.click('#addscreen');
  const screen = await publications(peer, 1);
  grant('host', 'participant', room, screen);
  await subscribe(host, screen);
  await playback(peer, true);
  const screenTrack = await peer.evaluateHandle(() => [...localPublications.values()][0]);
  await peer.evaluate(() => ws.close());
  await peer.waitForFunction(() => !el('start').disabled && !session);
  assert.equal(await screenTrack.evaluate(t => t.readyState), 'ended');
  await join(peer, 'peer');
  assert.notEqual(sessions.peer[0], sessions.peer[1]);
  await subscribe(peer, av);
  const removed = await fetch(baseURL+'/api/rtc_room/'+room+'/relationships/usergroup_id', {
    method:'DELETE', headers:{Authorization:'Bearer '+input.admin,'Content-Type':'application/json'},
    body:JSON.stringify({data:[{type:'usergroup',id:users.peer.group}]})
  });
  assert.equal(removed.status, 204);
  await peer.waitForFunction(() => !session && !el('start').disabled);
  assert.equal(await host.evaluate(() => pc.connectionState), 'connected');
  const denied = peer.waitForResponse(r => r.request().method() === 'POST' && r.url().endsWith('/rtc_room/join'));
  await peer.click('#start');
  const rejection = await denied;
  assert.equal(rejection.status(), 400);
  assert.match((await rejection.json())[0].Attributes.message, /\(403\)/);
  await peer.waitForFunction(() => !el('start').disabled && !session);
  await host.click('#stop');
  await host.waitForFunction(() => !session);
  await peer.close();
  await host.close();
}
async function webinar(browser) {
  const speaker = await open(browser, 'speaker', appURL+'/broadcast.html?private=discard#fragment');
  const room = await create(speaker);
  await speaker.click('#publish');
  await speaker.waitForFunction(() => !el('publication').hidden && pc.connectionState === 'connected');
  sessions.speaker.push(await speaker.evaluate(() => session));
  const stream = await speaker.inputValue('#stream');
  const link = await speaker.locator('#watchlink').getAttribute('href');
  assert.equal(link,appURL+'/broadcast.html?stream='+stream);
  grant('audience','viewer',room);
  const audience = await open(browser,'audience',link);
  assert.equal(await audience.inputValue('#stream'),stream);
  const denied = audience.waitForResponse(r => r.request().method()==='POST' && r.url().endsWith('/whep'));
  await audience.click('#watch');
  assert.equal((await denied).status(),403);
  await audience.waitForFunction(() => !el('watch').disabled && !session);
  grant('audience','viewer',room,[stream]);
  await audience.click('#watch');
  await playback(audience,false);
  sessions.audience.push(await audience.evaluate(() => session));
  for (const page of [audience,speaker]) {
    const deleted = page.waitForResponse(r => r.request().method()==='DELETE');
    await page.click('#close');
    assert.equal((await deleted).status(),200);
    await page.waitForFunction(() => !session && !pc);
    await page.close();
  }
}
async function inspection(browser) {
  const page = await open(browser,'inspector',appURL+'/');
  await create(page);
  // Render the real application in this origin. Only its canvas is published.
  await page.evaluate(() => {
    const panel = document.createElement('iframe');
    panel.src = '/inspection.html';
    document.body.append(panel);
    navigator.mediaDevices.getDisplayMedia = async () => panel.contentDocument.querySelector('canvas').captureStream(10);
  });
  const panel = page.frameLocator('iframe');
  await panel.locator('#base').fill(baseURL);
  await panel.locator('#email').fill(users.inspector.email);
  await panel.locator('#password').fill(users.inspector.password);
  await panel.locator('#signin').click();
  await panel.getByText('Signed in. Choose your room or workflow below.').waitFor({state:'attached'});
  await panel.locator('#panel').fill(input.panel);
  await panel.locator('#show').click();
  const display = text => panel.locator('#status').filter({hasText:text}).waitFor();
  await display('Review required');
  await page.check('#screen');
  await join(page,'host');
  const [stream] = await publications(page,1);
  const token = await page.inputValue('#token');
  function inspect(key, ...flags) {
    const data = execFileSync('python3', ['examples/webrtc/media_harness.py','inspect',stream,key,
      '--question','review',...flags],{env:{...process.env,DAPTIN_URL:baseURL,DAPTIN_TOKEN:token},timeout:95000,stdio:"pipe"});
    const result = JSON.parse(data);
    assert.equal(result.evidence.rtc_session_id,sessions.host[0]);
    return result;
  }
  const before = inspect('before','--min-noul','0.9');
  assert.deepEqual(inspect('before','--min-noul','0.9'),before);
  assert.throws(() => inspect('before','--max-noul','0.1'),
    error => error.stderr.toString().includes('decision probability assertion failed'));
  assert.throws(() => inspect('before','--min-noul','0.9','--after',before.reference_id),
    error => error.stderr.toString().includes('expected a later frame'));
  // Review the committed image through the ordinary browser client, without another job.
  const review = await open(browser,'inspector',appURL+'/evidence.html');
  await review.fill('#job',before.reference_id);
  await review.click('#follow');
  await review.waitForFunction(() => document.querySelector('#preview img')?.naturalWidth > 0);
  const evidence = JSON.parse(await review.textContent('#result'));
  assert.equal(evidence.result.answers.review.noul,before.value);
  assert.equal(evidence.result.evidence.rtc_stream_id,stream);
  await review.close();
  const acknowledge = actor => fetch(baseURL+'/action/inspection_panel/acknowledge',{
    method:'POST',headers:{Authorization:'Bearer '+actor,'Content-Type':'application/json'},
    body:JSON.stringify({attributes:{inspection_panel_id:input.panel}})
  });
  assert.equal((await acknowledge(token)).status,403);
  const unchanged = await fetch(baseURL+'/api/inspection_panel/'+input.panel,{headers:{Authorization:'Bearer '+token}});
  assert.equal((await unchanged.json()).data.attributes.indicator,'pending');
  assert.equal((await acknowledge(input.operator)).status,200);
  await display('Acknowledged');
  const after = inspect('after','--max-noul','0.1','--after',before.reference_id);
  assert.notEqual(before.jpeg_sha256,after.jpeg_sha256);
  // Revoking inference must stop observation before vision or billing.
  const revoke = await fetch(baseURL+'/api/llm_model/'+input.reviewModel+'/relationships/usergroup_id',{
    method:'DELETE',headers:{Authorization:'Bearer '+input.admin,'Content-Type':'application/json'},
    body:JSON.stringify({data:[{type:'usergroup',id:users.inspector.group}]})
  });
  assert.equal(revoke.status,204);
  const denied = await fetch(baseURL+'/action/rtc_stream/observe',{
    method:'POST',headers:{Authorization:'Bearer '+token,'Content-Type':'application/json'},
    body:JSON.stringify({attributes:{rtc_stream_id:stream,request_id:'revoked'}})
  });
  assert.equal(denied.status,403);
  const still = JSON.parse(execFileSync('python3', ['examples/webrtc/media_harness.py','run',
    'rtc_stream','snapshot',stream,'still'],{env:{...process.env,DAPTIN_URL:baseURL,DAPTIN_TOKEN:token},
    timeout:95000,maxBuffer:6*1024*1024}));
  assert.equal(still.result.evidence.rtc_stream_id,stream);
  assert.equal(still.result.file[0].type,'image/jpeg');
  await page.click('#stop');
  await page.waitForFunction(() => !session);
  return {session:sessions.host[0],snapshot:still.reference_id,before,after};
}
async function mediaIntelligence(browser) {
  const review = await open(browser,'speaker',appURL+'/evidence.html');
  const token = await review.inputValue('#token');
  function harness(...args) {
    return JSON.parse(execFileSync('python3',['examples/webrtc/media_harness.py',...args],
      {env:{...process.env,DAPTIN_URL:baseURL,DAPTIN_TOKEN:token},timeout:95000}));
  }
  await review.setInputFiles('#clip',{name:'briefing.webm',mimeType:'video/webm',buffer:Buffer.from(input.clip,'base64')});
  await review.click('#upload');
  try {
    await review.locator('#transcript').filter({hasText:'uploaded briefing'}).waitFor();
  } catch (error) {
    console.error('upload:',await review.textContent('#state'));
    throw error;
  }
  const document = await review.inputValue('#document');
  const transcript = await review.inputValue('#job');
  await review.fill('#job','');
  await review.click('#lookup');
  await review.locator('#transcript').filter({hasText:'uploaded briefing'}).waitFor();
  assert.equal(await review.inputValue('#job'),transcript);
  await review.close();
  const saved = harness('transcript',document,'--contains','uploaded briefing');
  assert.equal(saved.reference_id,transcript);
  const page = await open(browser,'speaker',appURL+'/');
  await create(page);
  await page.check('#camera');
  await join(page,'host');
  await publications(page,2);
  // Keep the publication and connection open but withhold audio for a full interval.
  const stream = await page.evaluate(async () => {
    const [id,track] = [...localPublications].find(([,t])=>t.kind==='audio');
    window.pausedSender = pc.getSenders().find(s=>s.track===track);
    await window.pausedSender.replaceTrack(null);
    return id;
  });
  await page.click('#refresh');
  await page.getByText('Start captions',{exact:true}).click();
  await page.waitForFunction(id=>captionJobs.has(id),stream);
  const caption = await page.evaluate(id=>captionJobs.get(id),stream);
  const gap = harness('follow',caption,'--segments','1').result;
  assert.equal(gap.cursor,0);
  assert.match(gap.segments[0].gap,/no audio/);
  await page.evaluate(id=>window.pausedSender.replaceTrack(localPublications.get(id)),stream);
  const next = harness('follow',caption,'--after-sequence','0','--segments','1','--contains','live briefing').result;
  assert.equal(next.cursor,1);
  assert.equal(next.segments[0].evidence.rtc_session_id,sessions.host[0]);
  await page.locator('#captions').filter({hasText:'live briefing'}).waitFor();
  await page.getByText('Stop captions',{exact:true}).click();
  await page.waitForFunction(()=>!captionJobs.size);
  const history = harness('follow',caption,'--segments','2');
  assert.equal(history.state,'cancelled');
  assert.deepEqual(history.result.segments.slice(0,2),[gap.segments[0],next.segments[0]]);
  await page.click('#stop');
  await page.waitForFunction(()=>!session);
  return {document,transcript,caption,session:sessions.host[0],stream,gap:gap.cursor,resumed:next.cursor};
}
async function collaboration(browser) {
  const {document:doc,room,files,command,direct,group}=input;
  const bytes=Buffer.from('shared review attachment\n'.repeat(2400));
  const digest=require('node:crypto').createHash('sha256').update(bytes).digest('hex');
  const file={name:'review.txt',mimeType:'text/plain',buffer:bytes};
  const connect=async(name,channel,kind)=>{
    const page=await open(browser,name,appURL+'/data.html');
    await page.fill('#room',room);
    await page.fill('#channel',channel);
    await page.click('#connect');
    await page.locator('#status').filter({hasText:'Connected: '+kind}).waitFor();
    return page;
  };
  const close=async page=>{
    const done=page.waitForResponse(r=>r.request().method()==='POST'&&r.url().endsWith('/rtc_session/close'));
    await page.click('#disconnect');
    assert.equal((await done).status(),200);
    await page.waitForFunction(()=>!session);
    await page.close();
  };
  const sender=await connect('author',files,'file');
  await sender.setInputFiles('#file',file);
  await sender.click('#transfer');
  await sender.locator('#status').filter({hasText:'Verified transfer'}).waitFor();
  const receipt=JSON.parse((await sender.textContent('#log')).trim().split('\n')[0]);
  assert.equal(receipt.sha256,digest);
  assert.equal(receipt.size,bytes.length);
  const transfer=receipt.transfer_id;
  await close(sender);
  const editor=await connect('reviewer',command,'action');
  const headers={Authorization:'Bearer '+await editor.inputValue('#token')};
  await editor.click('#review summary');
  await editor.fill('#document',doc);
  const note=async()=>{
    await editor.click('#read');
    await editor.waitForFunction(()=>!el('read').disabled);
    return editor.textContent('#note');
  };
  const asset=await fetch(baseURL+'/asset/document/'+doc+'/document_content?file='+transfer+'-review.txt',{headers});
  assert.equal(asset.status,200);
  assert.ok(Buffer.from(await asset.arrayBuffer()).equals(bytes));
  const send=async(page,attributes,kind)=>{
    await page.fill('#attributes',JSON.stringify(attributes));
    await page.click('#send');
    await page.locator('#log').filter({hasText:'"type":"'+kind+'"'}).waitFor();
  };
  const writer=await connect('author',command,'action');
  await send(writer,{note:'Not permitted'},'error');
  assert.equal(await note(),'Pending');
  await close(writer);
  await send(editor,{document_id:doc,note:'Override'},'error');
  assert.equal(await note(),'Pending');
  await send(editor,{note:'Reviewed'},'result');
  assert.equal(await note(),'Reviewed');
  await close(editor);
  const joinPeer=async name=>{
    const page=await open(browser,name,appURL+'/peer.html');
    await page.fill('#room',direct);
    await page.fill('#group',group);
    await page.click('#join');
    await page.waitForFunction(()=>!el('consent').disabled);
    return page;
  };
  const first=await joinPeer('author'), second=await joinPeer('reviewer');
  const consent=async(page,peer)=>{
    await page.fill('#target',await peer.textContent('#session'));
    await page.click('#consent');
    await page.locator('#log').filter({hasText:'Consent saved'}).waitFor();
  };
  await consent(first,second);
  assert.ok(await first.isDisabled('#send') && await second.isDisabled('#send'));
  await consent(second,first);
  await first.setInputFiles('#file',file);
  await first.click('#send');
  await first.locator('#log').filter({hasText:'Peer verified '+bytes.length+' bytes, SHA-256 '+digest}).waitFor();
  const received=await second.locator('#download a').evaluate(async a=>hash(await (await fetch(a.href)).arrayBuffer()));
  assert.equal(received,digest);
  // A second acknowledgement without an outstanding send must not verify anything.
  await second.evaluate(()=>dc.send(JSON.stringify({type:'received',size:1,sha256:'0'.repeat(64)})));
  await first.locator('#log').filter({hasText:'Peer acknowledgement mismatch'}).waitFor();
  await first.waitForFunction(()=>el('send').disabled);
  for(const page of [first,second]){
    await page.click('#leave');
    await page.waitForFunction(()=>!session);
    assert.equal(await page.locator('#download a').count(),0);
    assert.equal(await page.inputValue('#target'),'');
  }
  return {document:doc,transfer,digest,size:bytes.length,peerDigest:received};
}
(async () => {
  const browser = await require(input.playwrightModule).chromium.launch(capturePolicy({}).launch);
  try {
    if (input.panel || input.clip || input.direct) {
      const recipe = input.direct ? collaboration : input.panel ? inspection : mediaIntelligence;
      const report = await recipe(browser);
      assert.deepEqual(errors, []);
      console.log(JSON.stringify(report));
      return;
    }
    await meeting(browser);
    await webinar(browser);
    assert.deepEqual(errors,[]);
    console.log(JSON.stringify({sessions,samples,screen:'synthetic',whepDeniedBeforeGrant:true}));
  } finally {await browser.close();}
})().catch(error => {console.error(error);process.exitCode=1;});
