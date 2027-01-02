import importlib.util
import json
import pathlib
import os
import subprocess
import tempfile
import runpy
import unittest
from types import SimpleNamespace
from unittest.mock import patch

ROOT = pathlib.Path(__file__).resolve().parent

def module(path):
    spec = importlib.util.spec_from_file_location(path.stem, path)
    result = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(result)
    return result

release = module(ROOT / 'check-webrtc-release.py')
harness = module(ROOT.parent.parent / 'examples/webrtc/media_harness.py')

capacity = module(ROOT / 'webrtc-capacity.py')


class CapacityTests(unittest.TestCase):
    def test_per_track_and_per_cycle_evidence(self):
        runtime = dict(cpu_seconds=1, rss_bytes=10, goroutines=3)
        samples = [dict(seconds=i, audio_packets=[i, i], video_packets=[i, i], runtime=runtime,
                        generator_cpu_seconds=i, generator_rss_bytes=50, generator_rx_bytes=i * 1000000,
                        generator_tx_bytes=i * 1000) for i in (1, 2)]
        block = dict(viewers=1, sessions=3, subscriptions=4, selected_relay_ports=3, passed=True,
                     measured_seconds=2, samples=samples, admission_to_media_ms=[10],
                     before=runtime, after_close=runtime)
        report = dict(cycles=1, publishers=2, rooms=1, sample_duration_seconds=2, generator_cpus=4,
                      relay_min_port=49000, relay_max_port=49015, passed=True, relay_only=True,
                      results=[dict(evidence='load.json.01.json')])
        with tempfile.TemporaryDirectory() as root:
            path = pathlib.Path(root) / 'load.json'
            path.write_text(json.dumps(report))
            part = path.with_name('load.json.01.json')
            with self.assertRaises(FileNotFoundError):
                list(capacity.summarize(path))
            part.write_text(json.dumps(block))
            result, = capacity.summarize(path)
            self.assertEqual((result['pool_size'], result['generator_rx_mbps']), (16, 8))
            for change in [dict(selected_relay_ports=2), dict(measured_seconds=1), dict(subscriptions=2),
                           dict(passed=False), dict(samples=[samples[0], dict(samples[1], audio_packets=[2, 1])])]:
                part.write_text(json.dumps(dict(block, **change)))
                with self.assertRaises(ValueError):
                    list(capacity.summarize(path))

    def test_public_relay_evidence(self):
        address = '8.8.8.8'
        pair = dict(type='candidate-pair', state='succeeded', nominated=True, localCandidateId='local')
        local = dict(type='local-candidate', candidateType='relay', protocol='udp', ip=address, port=49160)
        peer = dict(session='a', connection_state='connected', stats=dict(pair=pair, local=local))

        def verify(other):
            capacity.verify_public_relays([peer, other], 2, address, 49160, 49287)

        second = dict(peer, session='b', stats=dict(pair=pair, local=dict(local, port=49287)))
        verify(second)
        for change in [dict(port=49160), dict(port=49288), dict(ip='127.0.0.1'),
                       dict(candidateType='host'), dict(protocol='tcp')]:
            with self.assertRaises(ValueError):
                verify(dict(second, stats=dict(pair=pair, local=dict(second['stats']['local'], **change))))
        for change in [dict(session='a'), dict(connection_state='failed'),
                       dict(stats=dict(pair=dict(pair, nominated=False), local=local))]:
            with self.assertRaises(ValueError):
                verify(dict(second, **change))

    def test_invalid_workload_does_not_start(self):
        for name in ('unknown', 'webinar16'):
            result = subprocess.run(['bash', ROOT / 'test-webrtc-capacity.sh', name],
                                    env=dict(os.environ, DAPTIN_REAL_E2E='1', DAPTIN_RTC_LOAD_URL='http://invalid',
                                             DAPTIN_RTC_LOAD_TOKEN='fixture'), capture_output=True, text=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn('Choose gate' if name == 'unknown' else 'HTTPS', result.stderr)


class NativeTurnTests(unittest.TestCase):
    def test_stage_uses_consistent_relay_and_sfu_address_family(self):
        cases = [('192.0.2.1', '10.0.0.1', ['--turn-max-port', '49287'], '0.0.0.0:5349', ['192.0.2.1/32', '10.0.0.1/32']),
                 ('192.0.2.1', '10.0.0.1', [], '0.0.0.0:5349', ['192.0.2.1/32', '10.0.0.1/32']),
                 ('2001:db8::1', '2001:db8::1', ['--turn-tls-port', '443'], '[2001:db8::1]:443', ['2001:db8::1/128'])]
        for public, private, args, listener, peers in cases:
            with self.subTest(public=public), tempfile.TemporaryDirectory() as root:
                state = pathlib.Path(root) / 'state.json'
                state.write_text(json.dumps({'token': 'fixture', 'turn_credential': 'credential-ref'}))
                argv = ['stage', 'configure', '--state', str(state), '--hostname', 'rtc.example',
                        '--public-ip', public, '--private-ip', private, *args]
                with patch('sys.argv', argv), patch('time.sleep'), patch('builtins.print'), \
                        patch('urllib.request.urlopen') as urlopen:
                    response = urlopen.return_value.__enter__.return_value
                    response.status = 200
                    response.read.return_value = b''
                    runpy.run_path(str(ROOT / 'webrtc-stage.py'))
                requests = [call.args[0] for call in urlopen.call_args_list]
                config, = [json.loads(req.data) for req in requests
                           if getattr(req, 'full_url', '').endswith('/_config/backend/rtc.config')]
                self.assertEqual(config['turn']['min_port'], 49160)
                self.assertEqual(config['turn']['max_port'], 49287 if '--turn-max-port' in args else 49215)
                self.assertEqual(config['turn']['tls_listen'], listener)
                self.assertEqual(config['turn']['peers'], peers)
                self.assertEqual(config['turn']['credential_id'], 'credential-ref')
                self.assertEqual(config['advertised_ips'], [cidr.split('/')[0] for cidr in peers])
                self.assertEqual(config['udp_address'], listener.rsplit(':', 1)[0] + ':7882')

    def test_invalid_stage_range_never_contacts_server(self):
        for port in ('49159', '53256'):
            argv = ['stage', 'configure', '--state', 'unused', '--turn-max-port', port,
                    '--hostname', 'rtc.example', '--public-ip', '192.0.2.1', '--private-ip', '10.0.0.1']
            with patch('sys.argv', argv), patch('sys.stderr'), patch('urllib.request.urlopen') as urlopen:
                with self.assertRaises(SystemExit):
                    runpy.run_path(str(ROOT / 'webrtc-stage.py'))
                urlopen.assert_not_called()

    def test_impairment_checks_match_configured_turn_port(self):
        # Simulate tc output in the shell. Never touch a real interface.
        fixture = """
tc() {
  case "$1 $2" in
    'qdisc show') echo 'qdisc prio 7a01: root bands 4' ;;
    'filter show')
      for port in 3478 3478 443; do
        echo 'dst_ip 192.0.2.7'
        echo "src_port $port"
      done ;;
    '-s qdisc')
      for band in 2 3 4; do
        echo "qdisc netem 7a0$band:"
        echo 'Sent 1024 bytes 10 pkt (dropped 1, overlimits 0 requeues 0)'
      done ;;
    *) exit 9 ;;
  esac
}
source "$0" "$@"
"""
        for client, port, success in [('192.0.2.7', '443', True), ('192.0.2.8', '443', False),
                                      ('192.0.2.7', '5349', False), ('192.0.2.7', '80', False)]:
            with self.subTest(client=client, port=port):
                result = subprocess.run(['bash', '-c', fixture, ROOT / 'webrtc-netem.sh',
                                         'check', 'fixture', client, port], capture_output=True)
                self.assertEqual(result.returncode == 0, success, result.stderr)


class MediaIntelligenceTests(unittest.TestCase):
    def test_transcript_is_read_only_scoped_and_redacted(self):
        evidence = {"document_id": "clip", "source_version": 3}
        result = {"text": "approved phrase", "provider_transcript": {"extra": "other"},
                  "final": True, "model": "speech", "evidence": evidence}
        attrs = {"document_id": "clip", "source_version": 3, "operation": "transcribe",
                 "state": "completed", "result": result}
        job = {"id": "auto", "attributes": attrs}
        with patch.object(harness, "request", side_effect=[{"data": []}, {"data": [job]}]) as request, \
                patch.object(harness.time, "sleep"):
            report = harness.transcript("clip", 2, "approved")
            self.assertEqual(report["reference_id"], "auto")
            self.assertNotIn("approved phrase", json.dumps(report))
            for call in request.call_args_list:
                self.assertEqual(call.args[0], "GET")
                self.assertIn("document_id", call.args[1])
        for changes in ({"document_id": "different"}, {"state": "failed"}, {"source_version": 4},
                        {"result": dict(result, text=" ")}, {"result": dict(result, final=False)}):
            with self.subTest(changes=changes), patch.object(harness, "request", return_value={
                    "data": [dict(job, attributes={**attrs, **changes})]}), self.assertRaises(ValueError):
                harness.transcript("clip", 2, None)
        with patch.object(harness, "request", return_value={"data": [job]}), self.assertRaises(ValueError):
            harness.transcript("clip", 2, "other")
        with patch.object(harness, "request", return_value={"data": [job, job]}), self.assertRaises(ValueError):
            harness.transcript("clip", 2, None)

    def test_caption_gap_is_not_speech_and_short_history_fails(self):
        gap = dict(sequence=0, revision=1, state="gap", final=True, gap="no audio")
        row = dict(operation="captions", state="cancelled", result=dict(segments=[gap]))
        for count, phrase, error in [(1, "audio", "expected-text"), (2, None, "segment count")]:
            args = SimpleNamespace(command="follow", timeout=1, after_sequence=-1, segments=count, contains=phrase)
            with patch.object(harness, "request", return_value={"data": {"attributes": row}}), \
                    patch("builtins.print"), self.assertRaisesRegex(ValueError, error):
                harness.observe("job", args, True)

    def test_caption_cursor_only_advances_on_committed_revisions(self):
        gap = dict(sequence=0, revision=1, state="gap", final=True, gap="no audio")
        final = dict(sequence=1, revision=1, state="final", final=True, text="hello",
                     evidence={"rtc_stream_id": "s"})
        pending = dict(sequence=2, revision=0, state="provisional", final=False)
        row = dict(operation="captions", rtc_stream_id="s", result=dict(segments=[gap, final, pending]))
        self.assertEqual(harness.caption_updates(row, -1), [gap, final])
        self.assertEqual(harness.caption_updates(row, 0), [final])
        self.assertEqual(harness.caption_updates(row, 1), [])
        for bad in ([final], [gap, gap], [dict(gap, text="fake")], [gap, dict(final, revision=0)],
                    [gap, dict(final, evidence={"rtc_stream_id": "other"})], [gap, final, pending, pending]):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                harness.caption_updates(dict(row, result=dict(segments=bad)), -1)


class InspectionTests(unittest.TestCase):
    def test_typed_answers(self):
        for key, limit in (("min_noul", 0.9), ("max_noul", 0)):
            args = SimpleNamespace(choice=None, min_noul=None, max_noul=None)
            setattr(args, key, limit)
            self.assertEqual(harness.assert_decision({"type": "noul", "noul": limit}, args), limit)
            for value in (False, True, "1", -1, 1.1, float("nan"), 0.5):
                with self.subTest(value=value), self.assertRaises(ValueError):
                    harness.assert_decision({"type": "noul", "noul": value}, args)
        args = SimpleNamespace(choice="red")
        self.assertEqual(harness.assert_decision({"type": "choice", "choice": "red"}, args), "red")
        for answer in (None, {}, {"type": "choice"}, {"type": "choice", "choice": "Red"},
                       {"type": "noul", "choice": "red"}):
            with self.assertRaises(ValueError):
                harness.assert_decision(answer, args)

    def test_reject_bad_threshold_before_submission(self):
        for limit in ("nan", "-1", "1.1"):
            argv = ["media_harness.py", "inspect", "00000000-0000-4000-8000-000000000001",
                    "before", "--question", "review", "--min-noul", limit]
            with patch.object(harness, "request") as request, patch.object(harness.sys, "argv", argv), \
                    patch.object(harness.sys, "stderr"), self.assertRaises(SystemExit) as exit:
                harness.main()
            self.assertEqual(exit.exception.code, 2)
            request.assert_not_called()

    def test_same_publication_and_later_observation_across_rtp_wrap(self):
        before = dict(rtc_stream_id="stream", rtc_session_id="session", track_id="track",
                      observed_at="2026-01-01T01:00:00Z", ssrc=22, rtp_start=4294967295)
        after = dict(before, observed_at="2026-01-01T01:00:01Z", rtp_start=0)
        harness.require_later(before, after)
        for key in ("rtc_stream_id", "rtc_session_id", "track_id", "observed_at", "rtp_start"):
            wrong = "different" if key.endswith("_id") else before[key]
            with self.subTest(key=key), self.assertRaises(ValueError):
                harness.require_later(before, {**after, key: wrong})

    def test_private_frame_and_observation_stay_out_of_report(self):
        frame = dict(type="image/jpeg", size=4, file="data:image/jpeg;base64,/9j/2Q==")
        evidence = dict(clock="server_observation", rtc_stream_id="s", rtc_session_id="x", track_id="t")
        result = dict(file=[frame], evidence=evidence, observation="private",
                      decision_model="review", vision_model="vision")
        row = dict(result=result, operation="observe", state="completed", rtc_stream_id="s")
        report = json.dumps(harness.inspection(row, "s"))
        self.assertNotIn("private", report)
        self.assertNotIn("base64", report)
        with self.assertRaises(ValueError):
            harness.inspection(row, "another")
        frame["size"] += 1
        with self.assertRaises(ValueError):
            harness.inspection(row, "s")


class ReleaseEvidenceTests(unittest.TestCase):
    def evidence(self, root):
        for gate, required in release.REQUIRED.items():
            events = [{'Action': 'pass', 'Test': name} for name in required]
            events.append({'Action': 'pass', 'Package': 'daptin'})
            (root / (gate + '.jsonl')).write_text(''.join(json.dumps(e) + '\n' for e in events))

    def test_release_gate_rejects_an_http_control_forward_before_running_tests(self):
        with tempfile.TemporaryDirectory() as directory:
            pg = pathlib.Path(directory) / 'pg_ctl'
            pg.write_text('#!/bin/sh\nexit 0\n')
            pg.chmod(0o700)
            env = dict(os.environ, DAPTIN_REAL_E2E='1', DAPTIN_E2E_MAIL_POSTGRES_BIN=directory,
                       DAPTIN_E2E_PLAYWRIGHT_MODULE='unused', DAPTIN_RTC_BROWSER_URL='http://127.0.0.1:18080',
                       DAPTIN_RTC_BROWSER_APP_URL='https://example.com', DAPTIN_RTC_BROWSER_TOKEN='fixture',
                       DAPTIN_RTC_LOAD_URL='https://example.com', DAPTIN_RTC_LOAD_TOKEN='fixture')
            result = subprocess.run(['bash', str(ROOT / 'test-webrtc-qualification.sh')], env=env,
                                    capture_output=True, text=True, timeout=10)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn('must be a public HTTPS URL', result.stderr)

    def test_complete_release(self):
        with tempfile.TemporaryDirectory() as name:
            root = pathlib.Path(name)
            self.evidence(root)
            self.assertEqual(set(release.verify(root)), {'core', 'browser', 'load'})

    def test_release_requires_bootstrap_first_call_and_recipes(self):
        for test in ('TestRTCPostgresBootstrapRestartRealE2E', 'TestRTCFirstCallAndProvisioningRealE2E',
                     'TestRTCNativeTURNClusterFailuresAndHarnessRealE2E',
                     'TestRTCAnswerAppliedCompatibilityRealE2E',
                     'TestRTCCollaborationRealE2E',
                     'TestRTCMediaIntelligenceRealE2E',
                     'TestRTCMeetingAndWebinarRecipesRealE2E',
                     'TestRTCVisualInspectionAndControlRealE2E'):
            with self.subTest(test=test), tempfile.TemporaryDirectory() as name:
                root = pathlib.Path(name)
                self.evidence(root)
                core = root / 'core.jsonl'
                core.write_text(''.join(line for line in core.read_text().splitlines(True)
                                        if json.loads(line).get('Test') != test))
                with self.assertRaisesRegex(ValueError, test):
                    release.verify(root)

    def test_skip_or_failure_cannot_be_hidden_by_later_pass(self):
        for action in ('skip', 'fail'):
            with self.subTest(action=action), tempfile.TemporaryDirectory() as name:
                root = pathlib.Path(name)
                self.evidence(root)
                with (root / 'browser.jsonl').open('a') as file:
                    file.write(json.dumps({'Action': action, 'Test': 'browser case'}) + '\n')
                with self.assertRaises(ValueError):
                    release.verify(root)

    def test_missing_test_and_truncated_package_fail(self):
        for payload in ('{"Action":"pass","Package":"daptin"}\n',
                        json.dumps({'Action': 'pass', 'Test': next(iter(release.REQUIRED['load']))}) + '\n'):
            with tempfile.TemporaryDirectory() as name:
                root = pathlib.Path(name)
                self.evidence(root)
                (root / 'load.jsonl').write_text(payload)
                with self.assertRaises(ValueError):
                    release.verify(root)

class FirstCallTests(unittest.TestCase):
    def test_preflight_rejects_disabled_runtime(self):
        stats = {"olric": {"member": "a"}, "rtc": {"state": "applied", "ready": True,
                 "enabled": False, "applied_revision": "new", "desired_revision": "new"}}
        with patch.object(harness, "request", return_value=stats) as request, \
                patch.object(harness.sys, "argv", ["media_harness.py", "config", "--check"]):
            with self.assertRaisesRegex(ValueError, "disabled"):
                harness.main()
            self.assertTrue(all(call.args == ("GET", "/statistics") for call in request.call_args_list))

    def test_paging_must_reach_the_reported_total_without_duplicates(self):
        page = {"links": {"total": 2}, "data": [{"id": "first"}]}
        with patch.object(harness, "request", return_value=page):
            with self.assertRaisesRegex(ValueError, "duplicate"):
                list(harness.resources("world"))
        with patch.object(harness, "request", side_effect=[page, {"links": {"total": 2}, "data": []}]):
            with self.assertRaisesRegex(ValueError, "incomplete"):
                list(harness.resources("action"))

    @staticmethod
    def grant_rows(table):
        if table == "world":
            return [{"id": name, "attributes": {"table_name": name}}
                    for name in ("rtc_room", "rtc_session", "rtc_stream", "rtc_sub", "rtc_chan",
                                 "rtc_link", "rtc_file", "rtc_peer", "usergroup")]
        if table == "action":
            return [{"id": name, "attributes": {"world_id": target, "action_name": name}}
                    for target, name in (("rtc_room", "join"), ("rtc_session", "close"),
                                         ("rtc_session", "publish"), ("rtc_session", "subscribe"),
                                         ("rtc_sub", "quality"), ("rtc_sub", "unsubscribe"),
                                         ("rtc_stream", "mute"), ("rtc_stream", "unmute"),
                                         ("rtc_stream", "unpublish"), ("rtc_session", "bind"),
                                         ("rtc_link", "unbind"), ("rtc_session", "send_file"),
                                         ("rtc_file", "cancel"), ("rtc_session", "share"),
                                         ("rtc_session", "connect"), ("rtc_session", "disconnect"))]
        if table == "action/publish/usergroup_id":
            return [{"attributes": {"relation_reference_id": "team", "permission": 0}}]
        return []

    def test_channel_and_direct_profiles_keep_consent_and_destination_separate(self):
        record = {"data": {"attributes": {"name": "Review", "rtc_room_id": "room"}}}
        with patch.object(harness, "resources", side_effect=self.grant_rows), \
                patch.object(harness, "request", return_value=record) as request:
            data = harness.provision("review", "data", False, "room", channels=["files"])["changes"]
            peer = harness.provision("direct", "peer", False, "other")["changes"]
            self.assertIn("rtc_session.send_file", data)
            self.assertIn("channel/files", data)
            self.assertNotIn("document", data)
            self.assertNotIn("rtc_session.connect", data)
            self.assertIn("rtc_session.connect", peer)
            self.assertNotIn("rtc_file", peer)
            self.assertNotIn("rtc_stream", peer)
            with self.assertRaisesRegex(ValueError, "another room"):
                harness.provision("review", "data", True, "other", channels=["files"])
            self.assertTrue(all(call.args[0] == "GET" for call in request.call_args_list))

    def test_participant_controls_do_not_grant_control_of_shared_streams(self):
        record = {"data": {"attributes": {"name": "Participants", "rtc_room_id": "room"}}}
        with patch.object(harness, "resources", side_effect=self.grant_rows), \
                patch.object(harness, "request", return_value=record) as request:
            plan = harness.provision("peers", "participant", False, "room", ["camera"])
            actions = {key for key in plan["changes"] if "." in key}
            self.assertEqual(actions, {"rtc_room.join", "rtc_session.close", "rtc_session.publish",
                                       "rtc_session.subscribe", "rtc_sub.quality", "rtc_sub.unsubscribe",
                                       "rtc_stream.mute", "rtc_stream.unmute", "rtc_stream.unpublish"})
            self.assertEqual(plan["changes"]["stream/camera"], (1 << 14) | (1 << 15) | (1 << 20))
            self.assertTrue(all(call.args[0] == "GET" for call in request.call_args_list))

    def test_conflicting_grants_and_cross_room_sharing_stop_before_writes(self):
        with patch.object(harness, "resources", side_effect=self.grant_rows), patch.object(harness, "request") as request:
            with self.assertRaisesRegex(ValueError, "rtc_session.publish"):
                harness.provision("team", "presenter", True)
            request.return_value = {"data": {"attributes": {"rtc_room_id": "other"}}}
            with self.assertRaisesRegex(ValueError, "another room"):
                harness.provision("team", "viewer", True, "room", ["stream"])
            self.assertTrue(all(call.args[0] == "GET" for call in request.call_args_list))


class ConfigurationReceiptTests(unittest.TestCase):
    def test_stale_applied_receipt_does_not_acknowledge_saved_settings(self):
        stale = {'olric':{'member':'node-a'}, 'rtc': {'state':'applied','desired_revision':'new','applied_revision':'old','ready':True}}
        current = {'olric':{'member':'node-a'}, 'rtc': {'state':'applied','desired_revision':'new','applied_revision':'new','ready':True}}
        with patch.object(harness, 'request', side_effect=[stale, current]) as request, patch.object(harness.time, 'sleep'):
            self.assertEqual(harness.wait_configuration(2,"node-a"), current)
            self.assertEqual(request.call_count, 2)

    def test_another_node_cannot_acknowledge_the_selected_nodes_settings(self):
        wrong = {'olric':{'member':'node-b'}, 'rtc':{'state':'applied','desired_revision':'same','applied_revision':'same','ready':True}}
        with patch.object(harness, 'request', return_value=wrong):
            with self.assertRaisesRegex(RuntimeError, 'direct node URL'):
                harness.wait_configuration(2, 'node-a')

    def test_rollback_readiness_does_not_hide_application_failure(self):
        for state in ('rejected', 'failed', 'unavailable', 'stopping'):
            with self.subTest(state=state), patch.object(harness, 'request', return_value={'olric':{'member':'node-a'}, 'rtc': {'state':state,'ready':True}}):
                with self.assertRaises(RuntimeError):
                    harness.wait_configuration(2,"node-a")

if __name__ == '__main__':
    unittest.main()
