"""The local model bridge (#1125): bridge-down detection before the probe,
the node admission check and the opt-in allowlist update before the chart
(tools/install_model_bridge.py)."""
import io
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import install_model_bridge as bridge

URL = 'http://10.89.0.1:18090/v1/chat/completions'
TOKEN = 'fixture-not-a-real-token-0123456789'
PODMAN_KIND = [{'name': 'kind', 'driver': 'bridge', 'network_interface': 'podman1',
                'subnets': [{'subnet': '10.89.0.0/24', 'gateway': '10.89.0.1'},
                            {'subnet': 'fc00:f853:ccd:e793::/64', 'gateway': 'fc00:f853:ccd:e793::1'}]}]
DOCKER_KIND = [{'Name': 'kind', 'IPAM': {'Config': [{'Subnet': '172.18.0.0/16', 'Gateway': '172.18.0.1'}]}}]


def network_run(document=None, returncode=0, stderr=''):
    calls = []

    def run(argv, **kwargs):
        calls.append(list(argv))
        return subprocess.CompletedProcess(argv, returncode, json.dumps(document) if document is not None else '',
                                           stderr)
    run.calls = calls
    return run


class BridgeDownTests(unittest.TestCase):
    def test_upstream_address_only_for_plain_http_literals(self):
        self.assertEqual(str(bridge.upstream_address(URL)), '10.89.0.1')
        for url in ('https://api.anthropic.com/v1/chat/completions', 'http://name.example/v1/chat/completions', None):
            self.assertIsNone(bridge.upstream_address(url))

    def test_address_present_uses_the_host_interfaces(self):
        self.assertTrue(bridge.address_present('127.0.0.1'))
        # TEST-NET-1 (RFC 5737) is never assigned to a host interface.
        self.assertFalse(bridge.address_present('192.0.2.77'))

    def test_kind_network_reads_podman_and_docker_shapes(self):
        state, network = bridge.kind_network(network_run(PODMAN_KIND), 'podman')
        self.assertEqual(state, 'present')
        self.assertIn('10.89.0.1', network['gateways'])
        state, network = bridge.kind_network(network_run(DOCKER_KIND), 'docker')
        self.assertEqual((state, network['gateways']), ('present', ['172.18.0.1']))
        self.assertEqual(bridge.kind_network(network_run(returncode=125, stderr='Error: unable to find network '
                                                                                  'with name or ID kind: network not found'),
                                             'podman')[0], 'absent')
        self.assertEqual(bridge.kind_network(network_run(returncode=125, stderr='cannot connect'), 'podman')[0], 'unknown')

    def test_a_kind_gateway_without_its_interface_is_named_with_the_remedy(self):
        run = network_run(PODMAN_KIND)
        report = bridge.bridge_down(URL, 'podman', run, present=lambda address: False)
        self.assertEqual(report['reason'], 'model-bridge-network-down')
        self.assertTrue(report['networkExists'])
        self.assertEqual(run.calls, [['podman', 'network', 'inspect', 'kind']])
        remedy = ' '.join(report['remedy'])
        self.assertIn('podman run -d --name ai-sdlc-bridge-keeper --network kind', remedy)
        self.assertIn('restart the local model service', remedy)
        self.assertNotIn('network create', remedy)
        with self.assertRaisesRegex(ValueError, r'Model upstream unavailable \(model-bridge-network-down\): .*'
                                                r'1\. podman run -d'):
            bridge.require_bridge(URL, 'podman', run, present=lambda address: False)

    def test_a_missing_kind_network_is_created_first(self):
        run = network_run(returncode=125, stderr='Error: network not found')
        report = bridge.bridge_down(URL, 'podman', run, present=lambda address: False)
        self.assertFalse(report['networkExists'])
        self.assertTrue(report['remedy'][0].startswith('podman network create kind --subnet 10.89.0.0/24'))

    def test_anything_else_is_left_to_the_probe(self):
        absent = lambda address: False
        # Address up: nothing is inspected.
        run = network_run(PODMAN_KIND)
        self.assertIsNone(bridge.bridge_down(URL, 'podman', run, present=lambda address: True))
        self.assertEqual(run.calls, [])
        # A remote private service, an HTTPS name, an unknown network state, no provider.
        self.assertIsNone(bridge.bridge_down('http://10.0.0.9:8000/v1/chat/completions', 'podman',
                                             network_run(PODMAN_KIND), present=absent))
        self.assertIsNone(bridge.bridge_down('https://api.anthropic.com/v1/chat/completions', 'podman',
                                             network_run(PODMAN_KIND), present=absent))
        self.assertIsNone(bridge.bridge_down(URL, 'podman', network_run(returncode=125, stderr='daemon down'),
                                             present=absent))
        self.assertIsNone(bridge.bridge_down(URL, None, network_run(PODMAN_KIND), present=absent))
        # Without a kind network, only podman's default kind subnet is the bridge.
        self.assertIsNone(bridge.bridge_down('http://10.1.0.1:18090/v1/chat/completions', 'podman',
                                             network_run(returncode=125, stderr='network not found'), present=absent))


class Clock:
    def __init__(self):
        self.now = 0.0

    def __call__(self):
        return self.now

    def sleep(self, seconds):
        self.now += seconds


class AdmissionTests(unittest.TestCase):
    ADDRESSES = {'trial-control-plane': '10.89.0.126'}

    def test_the_check_runs_in_the_node_and_the_token_goes_on_standard_input(self):
        calls = []

        def run(argv, **kwargs):
            calls.append((argv, kwargs))
            return subprocess.CompletedProcess(argv, 0, '200', '')
        self.assertEqual(bridge.node_status(run, 'podman', 'trial-control-plane', URL, TOKEN), 200)
        argv, kwargs = calls[0]
        self.assertEqual(argv[:4], ['podman', 'exec', '-i', 'trial-control-plane'])
        self.assertEqual(argv[-1], 'http://10.89.0.1:18090/v1/models')
        self.assertIn('@-', argv)
        self.assertNotIn(TOKEN, ' '.join(argv))
        self.assertEqual(kwargs['input'], 'Authorization: Bearer ' + TOKEN + '\n')
        calls.clear()
        bridge.node_status(run, 'podman', 'trial-control-plane', URL)
        self.assertNotIn('-i', calls[0][0])
        self.assertIsNone(calls[0][1]['input'])

    def test_a_node_without_curl_cannot_be_checked(self):
        run = lambda argv, **kwargs: subprocess.CompletedProcess(argv, 127, '', 'curl: not found')
        self.assertIsNone(bridge.node_status(run, 'podman', 'n', URL))
        run = lambda argv, **kwargs: subprocess.CompletedProcess(argv, 7, '000', '')
        self.assertEqual(bridge.node_status(run, 'podman', 'n', URL), 0)

    def scripted(self, *codes):
        sequence = list(codes)

        def run(argv, **kwargs):
            code = sequence.pop(0) if len(sequence) > 1 else sequence[0]
            return subprocess.CompletedProcess(argv, 0, '%03d' % code, '')
        return run

    def test_a_denied_node_blocks_until_it_is_admitted(self):
        clock, stream = Clock(), io.StringIO()
        report = bridge.wait_for_admission(self.scripted(401, 401, 200), 'podman', self.ADDRESSES, URL,
                                           sleep=clock.sleep, clock=clock, stream=stream, config='/x/config.json')
        self.assertEqual(report['result'], 'admitted')
        self.assertEqual(report['statuses'], {'trial-control-plane': 200})
        text = stream.getvalue()
        self.assertEqual(text.count('ACTION REQUIRED before the rollout'), 1)
        self.assertIn('10.89.0.126 (trial-control-plane)', text)
        self.assertIn('allowedClients" in /x/config.json', text)
        self.assertEqual(clock.now, 2 * bridge.CLIENT_POLL_SECONDS)

    def test_a_denied_node_with_changed_config_fails_immediately_after_grace(self):
        clock, stream = Clock(), io.StringIO()
        with self.assertRaisesRegex(ValueError, r'model-bridge-client-denied\).*predates hot reload.*ai-sdlc-local-maas.*credential'):
            bridge.wait_for_admission(self.scripted(401), 'podman', self.ADDRESSES, URL,
                                      sleep=clock.sleep, clock=clock, stream=stream, config='/x/config.json',
                                      config_changed=True)
        self.assertIn('waiting up to %d s' % bridge.RELOAD_GRACE_SECONDS, stream.getvalue())
        # It stops at the reload grace, not at the full window.
        self.assertEqual(clock.now, bridge.RELOAD_GRACE_SECONDS)

    def test_a_denied_node_with_unchanged_config_still_waits_full_time(self):
        clock = Clock()
        with self.assertRaisesRegex(ValueError, r'model-bridge-client-denied'):
            bridge.wait_for_admission(self.scripted(401), 'podman', self.ADDRESSES, URL,
                                      sleep=clock.sleep, clock=clock, config='/x/config.json', config_changed=False,
                                      seconds=20)
        # Without a configuration change the full window still applies.
        self.assertEqual(clock.now, 20)

    def test_a_denied_node_with_changed_config_gets_admitted_within_grace(self):
        clock, stream = Clock(), io.StringIO()
        report = bridge.wait_for_admission(self.scripted(401, 200), 'podman', self.ADDRESSES, URL,
                                           sleep=clock.sleep, clock=clock, stream=stream, config='/x/config.json',
                                           config_changed=True)
        self.assertEqual(report['result'], 'admitted')
        self.assertEqual(report['statuses'], {'trial-control-plane': 200})
        # Admitted on the second check: one poll, well inside the grace period.
        self.assertEqual(clock.now, bridge.CLIENT_POLL_SECONDS)

    def test_a_node_still_denied_at_the_deadline_stops_before_the_rollout(self):
        clock = Clock()
        with self.assertRaisesRegex(ValueError, r'model-bridge-client-denied\).*HTTP 401 to 10\.89\.0\.126 '
                                                r'\(trial-control-plane\).*--bridge-config'):
            bridge.wait_for_admission(self.scripted(401), 'podman', self.ADDRESSES, URL, seconds=20,
                                      sleep=clock.sleep, clock=clock, stream=io.StringIO())
        self.assertGreaterEqual(clock.now, 20)

    def test_other_answers_never_block(self):
        for code, result in ((200, 'admitted'), (0, 'unverified'), (404, 'unverified')):
            with self.subTest(code=code):
                report = bridge.wait_for_admission(self.scripted(code), 'podman', self.ADDRESSES, URL,
                                                   sleep=lambda s: self.fail('waited'), stream=io.StringIO())
                self.assertEqual(report['result'], result)


class AllowlistUpdateTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.config = self.root / 'config.json'
        self.document = {'address': '10.89.0.1', 'port': 18090, 'allowedClients': ['10.89.0.1', '10.89.0.5'],
                         'tokenFile': '/somewhere/token', 'models': {'claude-sonnet': 'sonnet'}}
        self.config.write_text(json.dumps(self.document))
        self.config.chmod(0o600)

    def test_new_node_addresses_are_appended_atomically_and_idempotently(self):
        report = bridge.update_allowed_clients(self.config, ['10.89.0.126', '10.89.0.5'], URL)
        self.assertEqual((report['changed'], report['added'], report['mode']), (True, ['10.89.0.126'], 'allowlist'))
        document = json.loads(self.config.read_text())
        self.assertEqual(document['allowedClients'], ['10.89.0.1', '10.89.0.5', '10.89.0.126'])
        self.assertEqual({k: v for k, v in document.items() if k != 'allowedClients'},
                         {k: v for k, v in self.document.items() if k != 'allowedClients'})
        self.assertEqual(self.config.stat().st_mode & 0o777, 0o600)
        # Only the configuration and its stable lock file remain (no temporary file).
        self.assertEqual(sorted(p.name for p in self.root.iterdir()), ['.config.json.lock', 'config.json'])
        again = bridge.update_allowed_clients(self.config, ['10.89.0.126'], URL)
        self.assertEqual((again['changed'], again['added']), (False, []))

    def test_a_token_only_service_is_left_unchanged(self):
        # An absent key and an empty list both mean "no allowlist" to the service.
        for document in ({k: v for k, v in self.document.items() if k != 'allowedClients'},
                         dict(self.document, allowedClients=[])):
            with self.subTest(document=document.get('allowedClients')):
                self.config.write_text(json.dumps(document))
                before = self.config.read_text()
                self.assertEqual(bridge.update_allowed_clients(self.config, ['10.89.0.126'], URL)['mode'], 'token')
                self.assertEqual(self.config.read_text(), before)

    def test_concurrent_updates_never_lose_an_address(self):
        import threading
        addresses = ['10.89.0.%d' % n for n in range(100, 116)]
        threads = [threading.Thread(target=bridge.update_allowed_clients, args=(self.config, [a], URL))
                   for a in addresses]
        for thread in threads:
            thread.start()
        for thread in threads:
            thread.join()
        allowed = json.loads(self.config.read_text())['allowedClients']
        self.assertEqual(sorted(allowed), sorted(['10.89.0.1', '10.89.0.5'] + addresses))

    def test_refusals(self):
        link = self.root / 'link.json'
        link.symlink_to(self.config)
        with self.assertRaisesRegex(ValueError, 'regular file'):
            bridge.update_allowed_clients(link, ['10.89.0.126'], URL)
        with self.assertRaisesRegex(ValueError, 'does not configure the model upstream'):
            bridge.update_allowed_clients(self.config, ['10.89.0.126'], 'http://10.89.0.1:18091/v1/chat/completions')
        with patch.object(bridge.os, 'geteuid', return_value=os.geteuid() + 1), \
                self.assertRaisesRegex(ValueError, 'owned by another user'):
            bridge.update_allowed_clients(self.config, ['10.89.0.126'], URL)
        with self.assertRaisesRegex(ValueError, 'not readable'):
            bridge.update_allowed_clients(self.root / 'absent.json', ['10.89.0.126'], URL)
        self.config.write_text(json.dumps(dict(self.document, port='18090')))
        with self.assertRaisesRegex(ValueError, 'port must be an integer'):
            bridge.update_allowed_clients(self.config, ['10.89.0.126'], URL)
        # Swapped for another file between the check and the read.
        other = self.root / 'other.json'
        other.write_text('{}')
        with patch.object(bridge.os, 'lstat', return_value=os.lstat(other)), \
                self.assertRaisesRegex(ValueError, 'changed while it was read'):
            bridge.update_allowed_clients(self.config, ['10.89.0.126'], URL)
        self.config.write_text('{"tokenFile": ')
        with self.assertRaisesRegex(ValueError, r'as JSON \(JSONDecodeError\)'):
            bridge.update_allowed_clients(self.config, ['10.89.0.126'], URL)

    def test_reconcile_updates_then_checks_and_skips_what_does_not_apply(self):
        waited = []

        def wait(run, provider, addresses, url, credential, stream=None, config=None, config_changed=False):
            waited.append((addresses, credential, config, config_changed))
            return {'result': 'admitted'}
        stream = io.StringIO()
        addresses = {'trial-control-plane': '10.89.0.126'}
        report = bridge.reconcile_clients(None, 'podman', addresses, URL, config=self.config, wait=wait,
                                          present=lambda address: True, stream=stream)
        self.assertEqual(report['result'], 'admitted')
        self.assertEqual(report['config']['added'], ['10.89.0.126'])
        self.assertIn('Added the kind node addresses 10.89.0.126 to allowedClients', stream.getvalue())
        self.assertEqual(waited, [(addresses, None, self.config, True)])
        # Addresses already listed: nothing changed, so the full window applies.
        bridge.reconcile_clients(None, 'podman', addresses, URL, config=self.config, wait=wait,
                                 present=lambda address: True, stream=io.StringIO())
        self.assertEqual(waited[-1], (addresses, None, self.config, False))
        del waited[-1]
        # Not the local bridge: nothing at all.
        self.assertIsNone(bridge.reconcile_clients(None, 'podman', addresses, URL, wait=wait,
                                                   present=lambda address: False))
        # A credential that exists only in the cluster: not checked from the nodes.
        report = bridge.reconcile_clients(None, 'podman', addresses, URL, needs_credential=True, wait=wait,
                                          present=lambda address: True)
        self.assertEqual((report['result'], report['reason']),
                         ('unverified', 'model-upstream-credential-unavailable'))
        self.assertEqual(len(waited), 1)


if __name__ == '__main__':
    unittest.main()
