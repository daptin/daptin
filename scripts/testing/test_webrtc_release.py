import importlib.util
import json
import pathlib
import os
import subprocess
import tempfile
import unittest
from unittest.mock import patch

ROOT = pathlib.Path(__file__).resolve().parent

def module(path):
    spec = importlib.util.spec_from_file_location(path.stem, path)
    result = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(result)
    return result

release = module(ROOT / 'check-webrtc-release.py')
harness = module(ROOT.parent.parent / 'examples/webrtc/media_harness.py')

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

    def test_release_requires_postgres_bootstrap_restart_coverage(self):
        with tempfile.TemporaryDirectory() as name:
            root = pathlib.Path(name)
            self.evidence(root)
            path = root / 'core.jsonl'
            bootstrap = 'TestRTCPostgresBootstrapRestartRealE2E'
            path.write_text(''.join(line for line in path.read_text().splitlines(True)
                                    if json.loads(line).get('Test') != bootstrap))
            with self.assertRaisesRegex(ValueError, bootstrap):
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
