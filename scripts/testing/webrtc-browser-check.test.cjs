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
