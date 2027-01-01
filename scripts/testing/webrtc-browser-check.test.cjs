const {test} = require('node:test');
const assert = require('node:assert/strict');
const {relayProfileProof} = require('./webrtc-browser-check.cjs');
const fixture = () => {
  const relay = {id:'relay',candidateType:'relay',port:49208,protocol:'udp',relayProtocol:'tcp',url:'turn:203.0.113.1:3478?transport=tcp',usernameFragment:'ice'};
  return {iceTransportPolicy:'relay',iceServerURLs:[relay.url],localCandidate:{...relay,id:'selected',candidateType:'prflx'},relayCandidates:[relay]};
};
test('selected TURN-backed prflx retains allocation evidence',()=>{
  const stats=fixture();
  assert.deepEqual(relayProfileProof(stats,'relay-tcp'),{selected:'selected',gathered:'relay',kind:'turn-backed-prflx'});
  assert.equal(stats.localCandidate.candidateType,'prflx');
});
test('ordinary relay and privacy-limited relay stats retain relay-only policy',()=>{
  const stats=fixture();stats.localCandidate={id:'webkit',candidateType:'relay'};
  assert.equal(relayProfileProof(stats,'relay-tcp').kind,'relay');
});
test('WebKit TURN-backed prflx matches the same URL and allocation without optional relayProtocol',()=>{
  const stats=fixture();delete stats.localCandidate.relayProtocol;delete stats.relayCandidates[0].relayProtocol;
  assert.equal(relayProfileProof(stats,'relay-tcp').kind,'turn-backed-prflx');
  stats.localCandidate.url='turn:203.0.113.2:3478?transport=tcp';
  assert.throws(()=>relayProfileProof(stats,'relay-tcp'));
});
test('Safari candidate proof distinguishes absent relayProtocol from an invalid value',()=>{
  const stats=fixture();
  stats.localCandidate.relayProtocol=null;
  stats.relayCandidates[0].relayProtocol=null;
  assert.throws(()=>relayProfileProof(stats,'relay-tcp'));
});

test('direct or unmatched candidate cannot qualify as relay',()=>{
  for(const key of ['candidateType','port','usernameFragment','protocol','relayProtocol','url']) {
    const stats=fixture();stats.localCandidate[key]=key==='port'?1234:'different';
    assert.throws(()=>relayProfileProof(stats,'relay-tcp'),undefined,key);
  }
  const stats=fixture();stats.relayCandidates=[];
  assert.throws(()=>relayProfileProof(stats,'relay-tcp'));
});
test('missing evidence, permissive policy and wrong TURN profiles fail',()=>{
  for(const key of ['port','usernameFragment','relayProtocol','url']) {
    const stats=fixture();delete stats.localCandidate[key];
    assert.throws(()=>relayProfileProof(stats,'relay-tcp'),undefined,key);
  }
  for(const mutate of [s=>s.iceTransportPolicy='all',s=>s.iceServerURLs=[],s=>s.iceServerURLs.push('stun:203.0.113.1:3478')]) {
    const stats=fixture();mutate(stats);assert.throws(()=>relayProfileProof(stats,'relay-tcp'));
  }
  assert.throws(()=>relayProfileProof(fixture(),'relay-udp'));
  assert.throws(()=>relayProfileProof(fixture(),'relay-tls'));
  assert.equal(relayProfileProof({},'auto'),undefined);
});
test('device capture is opt-in, origin-bound and has no visual artifacts',()=>{
  const {capturePolicy}=require('./webrtc-browser-check.cjs');
  const origin='https://stage.example:6338';
  const input={deviceOrigin:origin,appURL:origin,baseURL:origin};
  const device=capturePolicy(input);
  assert.equal(device.visuals,false);
  assert.equal(device.launch.channel,'chrome');
  assert.ok(!device.launch.args.some(a=>a.includes('fake')));
  for(const key of Object.keys(input)) assert.throws(()=>capturePolicy({...input,[key]:origin+'.invalid'}));
  assert.throws(()=>capturePolicy({deviceOrigin:'http://stage.example',appURL:'http://stage.example',baseURL:'http://stage.example'}));
  assert.ok(capturePolicy({}).launch.args.includes('--use-fake-device-for-media-stream'));
});
test('playback requires the same session and advancing audio, video and decoded frames',()=>{
  const {mediaAdvanced}=require('./webrtc-browser-check.cjs');
  const sample=n=>({session:'viewer',state:'connected',inbound:[
    {id:'a',kind:'audio',packets:n,bytes:n*80},
    {id:'v',kind:'video',packets:n,bytes:n*900,framesDecoded:n}
  ]});
  assert.ok(mediaAdvanced(sample(1),sample(2)));
  for(const mutate of [s=>s.state='disconnected',s=>s.session='new',s=>s.inbound.shift(),
    s=>s.inbound[0].packets=1,s=>s.inbound[1].packets=1,s=>s.inbound[1].bytes=900,
    s=>s.inbound[1].framesDecoded=1,s=>s.inbound[1].id='new']){
    const after=sample(2); mutate(after);
    assert.equal(mediaAdvanced(sample(1),after),false);
  }
});

test('native viewer only receives a dedicated synthetic TLS stage', () => {
  const {validateNativeRun} = require('./webrtc-browser-check.cjs');
  const origin='https://stage.example:6338';
  const input={engines:['safari'],profiles:['relay-tls'],appURL:origin,baseURL:origin};
  for (const engine of ['safari','android']) {
    const run={...input,engines:[engine]};
    assert.doesNotThrow(()=>validateNativeRun(run));
    for (const invalid of [{profiles:['auto']},{engines:[engine,'webkit']},{deviceOrigin:origin},
      {soakSeconds:300},{appURL:'https://other.example'},{appURL:'http://test',baseURL:'http://test'}])
      assert.throws(()=>validateNativeRun({...run,...invalid}),/native viewer/);
  }
});

test('IPv6 DNS override is restricted to a synthetic Chromium TLS viewer and publisher',()=>{
  const {ipv6Route}=require('./webrtc-browser-check.cjs');
  const origin='https://stage.example:6338';
  const input={engines:['chromium'],profiles:['relay-tls'],appURL:origin,baseURL:origin};
  assert.equal(ipv6Route(input,'2001:db8::1'),'--host-resolver-rules=MAP stage.example [2001:db8::1]');
  for (const address of ['127.0.0.1','::1%lo0','::1, MAP * evil.example'])
    assert.throws(()=>ipv6Route(input,address));
  for (const invalid of [{profiles:['auto']},{engines:['firefox']},{deviceOrigin:origin}])
    assert.throws(()=>ipv6Route({...input,...invalid},'2001:db8::1'));
});
