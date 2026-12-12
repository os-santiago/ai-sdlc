"""openshift up's remote model bridge allowlist (#1191) against a mocked cluster and host."""
import io
import ipaddress
import json
import os
from contextlib import redirect_stdout
from pathlib import Path
import stat
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import openshift_bridge_egress as bridge
import openshift_up as up
import test_openshift_up_install as up_tests

UID = up_tests.UID
UPSTREAM = {'adapter': 'openai', 'url': 'https://model.example.net/v1/chat/completions', 'model': 'claude-sonnet',
            'cidr': '', 'port': 443, 'seconds': 60, 'directAnswers': False, 'callSeconds': 120,
            'reviewCallSeconds': 120, 'credentialSecret': ''}
MODELS = 'https://model.example.net/v1/models'
HOST = '198.51.100.7'
ENV = ('# Caddy for the model bridge\nMODEL_HOST=model.example.net\nCLUSTER_EGRESS=203.0.113.99/32\n'
       'MODEL_SERVICE_PORT=18091\n#ACME_EMAIL=you@example.net\n')


def completed(stdout='', returncode=0, stderr=''):
    return SimpleNamespace(stdout=stdout, returncode=returncode, stderr=stderr)


class Caddy:
    """What the restarted unit admits: the env file's CLUSTER_EGRESS at the last restart."""

    def __init__(self, env_file):
        self.env_file, self.allowed = env_file, None
        self.load()

    def load(self):
        self.allowed = bridge.read_env(self.env_file)[1] or []

    def code(self, address):
        if address is None:
            return '000'
        return '401' if bridge.covered(address, self.allowed) else '403'


class FakeKube:
    """kubectl for the probe: nodes, the probe namespace, pods that finish at
    once (unless their node is in pending) and print their node's egress
    address (None: the echo endpoint did not answer) and Caddy's answer."""

    def __init__(self, caddy, egress, pending=(), egress_ips=(), namespaces=(), forced=None):
        self.caddy, self.egress, self.pending = caddy, dict(egress), set(pending)
        self.egress_ips, self.forced = list(egress_ips), dict(forced or {})
        self.namespaces = {n['metadata']['name']: n for n in namespaces}
        self.nodes = [{'metadata': {'name': n}, 'spec': {}} for n in self.egress]
        self.pods, self.created, self.deleted, self.calls = {}, [], [], []
        self.now = 0.0

    def clock(self):
        return self.now

    def sleep(self, seconds):
        self.now += seconds

    def __call__(self, command, input=None, capture_output=False, check=True, timeout=None):
        argv = [str(a) for a in command]
        self.calls.append(argv)
        verb, rest = argv[7], argv[8:]
        if verb == 'get':
            resource = rest[0]
            if resource == 'nodes':
                return completed(json.dumps({'items': self.nodes}))
            if resource == bridge.EGRESS_IP:
                return completed(json.dumps({'items': self.egress_ips}))
            if resource == 'namespaces':
                return completed(json.dumps({'items': list(self.namespaces.values())}))
            if resource == 'pods':
                return completed(json.dumps({'items': [
                    {'metadata': {'name': n}, 'status': {'phase': 'Pending' if p['spec']['nodeName'] in self.pending
                                                         else 'Succeeded'}} for n, p in self.pods.items()]}))
            raise AssertionError(argv)
        if verb == 'create':
            item = json.loads(input)
            self.created.append(item)
            if item['kind'] == 'Namespace':
                self.namespaces[item['metadata']['name']] = item
            else:
                self.pods[item['metadata']['name']] = item
            return completed()
        if verb == 'delete':
            self.deleted.append(tuple(rest[:2]))
            if rest[0] == 'namespace':
                self.namespaces.pop(rest[1], None)
            else:
                self.pods.pop(rest[1], None)
            return completed()
        if verb == 'logs':
            node = self.pods[rest[2]]['spec']['nodeName']
            address = self.egress[node]
            code = self.forced.get(node) or self.caddy.code(address)
            return completed((address or '') + '\n' + code + '\n')
        raise AssertionError(argv)


class FakeHost:
    def __init__(self, caddy, address=HOST, loaded=True, restart_fails=False):
        self.caddy, self.address, self._loaded, self.restart_fails = caddy, address, loaded, restart_fails
        self.restarts, self.slept = [], 0

    def public_address(self, url):
        return self.address

    def loaded(self, service):
        return self._loaded

    def restart(self, service, seconds=bridge.SERVICE_SECONDS):
        if self.restart_fails:
            raise ValueError('Unit ' + service + ' is failed after the restart')
        self.restarts.append(service)
        self.caddy.load()

    def sleep(self, seconds):
        self.slept += seconds


class Base(unittest.TestCase):
    NODES = {'worker-0': '203.0.113.10', 'worker-1': '203.0.113.11', 'worker-2': '203.0.113.10'}

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.dir = Path(tmp.name)
        self.env = self.dir / 'caddy.env'
        self.env.write_text(ENV)
        os.chmod(self.env, 0o640)
        (self.dir / 'upstream.json').write_text(json.dumps(UPSTREAM))
        (self.dir / 'kubeconfig').write_text('placeholder\n')
        self.caddy = Caddy(self.env)

    def config(self, **block):
        return {'cluster': 'ai-sdlc-beta', 'kubeconfig': str(self.dir / 'kubeconfig'), 'context': 'admin',
                'install': {'modelUpstream': str(self.dir / 'upstream.json')},
                'modelBridge': dict({'mode': 'local-caddy', 'envFile': str(self.env)}, **block)}

    def cluster(self, config, kube):
        return up.Cluster(config, {'kubectl': 'kubectl', 'helm': 'helm'}, runner=kube, sleep=kube.sleep, clock=kube.clock)

    def admit(self, nodes=None, host=None, **block):
        config = self.config(**block)
        kube = FakeKube(self.caddy, nodes or self.NODES)
        host = host or FakeHost(self.caddy)
        with patch.object(bridge.shutil, 'which', lambda name: '/usr/bin/' + name):
            session = bridge.prepare(config, host)
        return session, self.cluster(config, kube), kube, host

    def allowlist(self):
        return bridge.read_env(self.env)[1]


class MeasureTests(Base):
    def test_a_complete_measurement_becomes_the_allowlist_and_every_node_answers_401(self):
        session, cluster, kube, host = self.admit()
        report = session.admit(cluster, UID)
        self.assertEqual(self.allowlist(), ['198.51.100.7/32', '203.0.113.10/32', '203.0.113.11/32'])
        self.assertEqual(report['nodes'], self.NODES)
        self.assertEqual(report['verification'], {n: '401' for n in self.NODES})
        self.assertTrue(report['changed'])
        self.assertEqual(host.restarts, ['ai-sdlc-remote-caddy'])
        self.assertEqual(report['before']['reason'], bridge.DRIFT)
        self.assertEqual(report['before']['missing'], ['203.0.113.10/32', '203.0.113.11/32'])
        self.assertEqual(report['before']['stale'], ['203.0.113.99/32'])
        self.assertEqual(report['upstream'], MODELS)
        # One probe namespace, owned by up, deleted at the end; no pod left.
        namespaces = [i for i in kube.created if i['kind'] == 'Namespace']
        self.assertEqual(len(namespaces), 1)
        self.assertTrue(up.is_up_owned(namespaces[0], UID, 'ai-sdlc-beta'))
        self.assertTrue(namespaces[0]['metadata']['name'].startswith(bridge.NAMESPACE + '-'))
        self.assertEqual(kube.deleted[-1], ('namespace', namespaces[0]['metadata']['name']))
        # Every pod ran in that namespace.
        self.assertEqual({i['metadata']['namespace'] for i in kube.created if i['kind'] == 'Pod'},
                         {namespaces[0]['metadata']['name']})
        self.assertEqual(kube.namespaces, {})
        self.assertEqual(kube.pods, {})

    def test_probe_pods_are_pinned_and_restricted_v2_compatible(self):
        session, cluster, kube, _ = self.admit()
        session.admit(cluster, UID)
        pods = [i for i in kube.created if i['kind'] == 'Pod']
        self.assertEqual(sorted({p['spec']['nodeName'] for p in pods}), sorted(self.NODES))
        for pod in pods:
            spec = pod['spec']
            container = spec['containers'][0]
            self.assertEqual(spec['securityContext'], {'runAsNonRoot': True, 'seccompProfile': {'type': 'RuntimeDefault'}})
            self.assertEqual(container['securityContext'], {'allowPrivilegeEscalation': False, 'readOnlyRootFilesystem': True,
                                                            'runAsNonRoot': True, 'capabilities': {'drop': ['ALL']}})
            self.assertNotIn('runAsUser', json.dumps(pod))
            self.assertFalse(spec['automountServiceAccountToken'])
            self.assertEqual(spec['restartPolicy'], 'Never')
            self.assertEqual(pod['metadata']['annotations'][bridge.REQUIRED_SCC_ANNOTATION], 'restricted-v2')
            self.assertEqual(spec['activeDeadlineSeconds'], 180)
            # The URLs are arguments, never spliced into the script; no credential.
            self.assertEqual(container['command'][-2:], ['https://api.ipify.org', MODELS])
            self.assertNotIn('Authorization', json.dumps(pod))
            self.assertNotIn('env', container)

    def test_cordoned_tainted_and_not_ready_nodes_are_not_measured(self):
        config = self.config()
        kube = FakeKube(self.caddy, self.NODES)
        kube.nodes[1]['spec'] = {'unschedulable': True}
        kube.nodes[2]['spec'] = {'taints': [{'key': 'node.kubernetes.io/not-ready', 'effect': 'NoSchedule'}]}
        self.assertEqual(bridge.schedulable_nodes(self.cluster(config, kube)), ['worker-0'])

    def test_a_partial_measurement_never_becomes_the_allowlist(self):
        session, cluster, kube, host = self.admit(nodes=dict(self.NODES, **{'worker-1': None}))
        with self.assertRaisesRegex(ValueError, bridge.INCOMPLETE + '.*worker-1'):
            session.admit(cluster, UID)
        self.assertEqual(self.env.read_text(), ENV)
        self.assertEqual(host.restarts, [])
        self.assertFalse((self.dir / ('caddy.env' + bridge.BACKUP_SUFFIX)).exists())
        self.assertEqual(kube.namespaces, {})

    def test_a_pod_that_never_finishes_times_out_as_unanswered(self):
        config = self.config(probeSeconds=30)
        kube = FakeKube(self.caddy, self.NODES, pending={'worker-2'})
        host = FakeHost(self.caddy)
        with patch.object(bridge.shutil, 'which', lambda name: '/usr/bin/' + name):
            session = bridge.prepare(config, host)
        with self.assertRaisesRegex(ValueError, bridge.INCOMPLETE + '.*worker-2 within 30 s'):
            session.admit(self.cluster(config, kube), UID)
        self.assertGreaterEqual(kube.now, 30)
        self.assertEqual(self.env.read_text(), ENV)
        self.assertEqual(kube.pods, {})

    def test_an_egress_ip_is_refused_before_any_probe(self):
        config = self.config()
        kube = FakeKube(self.caddy, self.NODES, egress_ips=[{'metadata': {'name': 'runtime'}}])
        with patch.object(bridge.shutil, 'which', lambda name: '/usr/bin/' + name):
            session = bridge.prepare(config, FakeHost(self.caddy))
        with self.assertRaisesRegex(ValueError, 'EgressIP'):
            session.admit(self.cluster(config, kube), UID)
        self.assertEqual(kube.created, [])

    def test_only_old_owned_probe_namespaces_are_removed(self):
        config = self.config()
        old, recent, foreign = (bridge.namespace_object(bridge.NAMESPACE + '-' + n, UID, 'ai-sdlc-beta')
                                for n in ('old', 'recent', 'foreign'))
        old['metadata']['creationTimestamp'] = '2026-12-12T08:00:00Z'
        recent['metadata']['creationTimestamp'] = '2026-12-12T09:50:00Z'
        foreign['metadata']['creationTimestamp'] = '2026-12-12T08:00:00Z'
        foreign['metadata']['annotations'][up.OWNER_ANNOTATION] = 'another-cluster'
        kube = FakeKube(self.caddy, self.NODES, namespaces=[old, recent, foreign])
        now = bridge.datetime.datetime(2026, 12, 12, 10, 0, tzinfo=bridge.datetime.timezone.utc)
        removed = bridge.remove_stale_namespaces(self.cluster(config, kube), UID, 'ai-sdlc-beta', now)
        self.assertEqual(removed, [bridge.NAMESPACE + '-old'])
        self.assertEqual(sorted(kube.namespaces), [bridge.NAMESPACE + '-foreign', bridge.NAMESPACE + '-recent'])

    def test_concurrent_sessions_use_their_own_namespaces(self):
        config = self.config()
        kube = FakeKube(self.caddy, self.NODES)
        cluster = self.cluster(config, kube)
        with bridge.probe_namespace(cluster, config, UID) as first:
            with bridge.probe_namespace(cluster, config, UID) as second:
                self.assertNotEqual(first.namespace, second.namespace)
            # The second session's cleanup leaves the first one's namespace.
            self.assertEqual(list(kube.namespaces), [first.namespace])
        self.assertEqual(kube.namespaces, {})


class AllowlistTests(Base):
    def test_rewrite_keeps_other_lines_mode_owner_and_a_backup(self):
        session, cluster, _, _ = self.admit()
        before = os.stat(self.env)
        session.admit(cluster, UID)
        after = os.stat(self.env)
        self.assertEqual(stat.S_IMODE(after.st_mode), 0o640)
        self.assertEqual((after.st_uid, after.st_gid), (before.st_uid, before.st_gid))
        lines = self.env.read_text().splitlines()
        self.assertEqual([line for line in lines if not line.startswith('CLUSTER_EGRESS=')],
                         [line for line in ENV.splitlines() if not line.startswith('CLUSTER_EGRESS=')])
        self.assertEqual(lines[2], 'CLUSTER_EGRESS=198.51.100.7/32 203.0.113.10/32 203.0.113.11/32')
        backup = self.dir / ('caddy.env' + bridge.BACKUP_SUFFIX)
        self.assertEqual(backup.read_text(), ENV)
        self.assertEqual(stat.S_IMODE(os.stat(backup).st_mode), 0o640)
        self.assertEqual(sorted(p.name for p in self.dir.iterdir() if p.name.startswith('.')), [])

    def test_an_unchanged_set_is_neither_rewritten_nor_restarted(self):
        self.env.write_text(ENV.replace('203.0.113.99/32', '203.0.113.11/32 198.51.100.7/32 203.0.113.10/32'))
        self.caddy.load()
        inode = os.stat(self.env).st_ino
        session, cluster, _, host = self.admit()
        report = session.admit(cluster, UID)
        self.assertFalse(report['changed'])
        self.assertEqual(host.restarts, [])
        self.assertEqual(os.stat(self.env).st_ino, inode)
        self.assertNotIn('reason', report['before'])
        self.assertEqual(report['verification'], {n: '401' for n in self.NODES})

    def test_render_keeps_quotes_line_endings_and_appends_when_absent(self):
        self.assertEqual(bridge.render_env('A=1\r\nCLUSTER_EGRESS="10.0.0.1/32"\r\n', ['192.0.2.1/32', '192.0.2.2/32']),
                         'A=1\r\nCLUSTER_EGRESS="192.0.2.1/32 192.0.2.2/32"\r\n')
        self.assertEqual(bridge.render_env('A=1', ['192.0.2.1/32']), 'A=1\nCLUSTER_EGRESS=192.0.2.1/32\n')
        self.env.write_text('CLUSTER_EGRESS="192.0.2.1/32  192.0.2.0/24"\n')
        self.assertEqual(bridge.read_env(self.env)[1], ['192.0.2.1/32', '192.0.2.0/24'])
        self.env.write_text('CLUSTER_EGRESS=192.0.2.1/32 nonsense\n')
        with self.assertRaisesRegex(ValueError, 'not a network'):
            bridge.read_env(self.env)
        self.env.write_text('MODEL_HOST=m\n')
        self.assertEqual(bridge.read_env(self.env)[1], None)

    def test_additional_cidrs_are_kept_and_other_entries_replaced(self):
        session, cluster, _, _ = self.admit(additionalCIDRs=['192.0.2.0/28'], admitInstallerHost=False)
        session.admit(cluster, UID)
        self.assertEqual(self.allowlist(), ['192.0.2.0/28', '203.0.113.10/32', '203.0.113.11/32'])

    def test_equivalent_additional_networks_cause_no_rewrite(self):
        session, cluster, _, host = self.admit(additionalCIDRs=['2001:0DB8::/32'], admitInstallerHost=False)
        report = session.admit(cluster, UID)
        self.assertIn('2001:db8::/32', self.allowlist())
        self.assertEqual(report['before']['stale'], ['203.0.113.99/32'])
        session, cluster, _, host = self.admit(additionalCIDRs=['2001:0DB8::/32'], admitInstallerHost=False)
        report = session.admit(cluster, UID)
        self.assertFalse(report['changed'])
        self.assertNotIn('reason', report['before'])
        self.assertEqual(host.restarts, [])

    def test_an_interrupted_activation_is_restarted_by_the_next_run(self):
        session, cluster, _, host = self.admit(host=FakeHost(self.caddy, restart_fails=True))
        with self.assertRaises(ValueError):
            session.admit(cluster, UID)
        marker = Path(str(self.env) + bridge.PENDING_SUFFIX)
        self.assertTrue(marker.exists())
        # The file holds the set, but Caddy never loaded it.
        session, cluster, _, host = self.admit()
        report = session.admit(cluster, UID)
        self.assertFalse(report['changed'])
        self.assertEqual(host.restarts, ['ai-sdlc-remote-caddy'])
        self.assertIn('pendingActivation', report)
        self.assertFalse(marker.exists())
        self.assertEqual(set(report['verification'].values()), {'401'})

    def test_a_failed_restart_names_the_unit_and_keeps_the_backup(self):
        session, cluster, _, _ = self.admit(host=FakeHost(self.caddy, restart_fails=True))
        with self.assertRaisesRegex(ValueError, 'ai-sdlc-remote-caddy is failed'):
            session.admit(cluster, UID)
        self.assertEqual((self.dir / ('caddy.env' + bridge.BACKUP_SUFFIX)).read_text(), ENV)


class VerificationTests(Base):
    def test_403_from_a_node_is_refused_after_the_retries(self):
        config = self.config()
        kube = FakeKube(self.caddy, self.NODES, forced={'worker-1': '403'})
        host = FakeHost(self.caddy)
        with patch.object(bridge.shutil, 'which', lambda name: '/usr/bin/' + name):
            session = bridge.prepare(config, host)
        with self.assertRaisesRegex(ValueError, bridge.REFUSED + '.*worker-1 403.*Caddy still refuses'):
            session.admit(self.cluster(config, kube), UID)
        rounds = len([i for i in kube.created if i['kind'] == 'Pod']) // len(self.NODES)
        self.assertEqual(rounds, 1 + bridge.VERIFY_ATTEMPTS)
        self.assertEqual(kube.namespaces, {})

    def test_a_late_restart_is_absorbed_by_a_second_round(self):
        config = self.config()
        kube = FakeKube(self.caddy, self.NODES, forced={'worker-0': '403'})
        host = FakeHost(self.caddy)
        sleep = host.sleep

        def recovered(seconds):
            sleep(seconds)
            kube.forced.clear()

        host.sleep = recovered
        with patch.object(bridge.shutil, 'which', lambda name: '/usr/bin/' + name):
            session = bridge.prepare(config, host)
        report = session.admit(self.cluster(config, kube), UID)
        self.assertEqual(set(report['verification'].values()), {'401'})

    def test_the_probe_reads_no_credential(self):
        (self.dir / 'model-token.txt').write_text('placeholder\n')
        config = self.config()
        config['install']['modelCredentialFile'] = str(self.dir / 'model-token.txt')
        opened = []
        real_open = open

        def spy(path, *args, **kwargs):
            opened.append(str(path))
            return real_open(path, *args, **kwargs)

        kube = FakeKube(self.caddy, self.NODES)
        with patch('builtins.open', spy), patch.object(bridge.shutil, 'which', lambda name: '/usr/bin/' + name):
            session = bridge.prepare(config, FakeHost(self.caddy))
            session.admit(self.cluster(config, kube), UID)
        self.assertFalse([p for p in opened if 'token' in p])
        self.assertNotIn('model-token', json.dumps(kube.calls))


class InstallerHostTests(Base):
    def test_the_host_is_admitted_for_the_install_then_released(self):
        session, cluster, kube, host = self.admit()
        report = session.admit(cluster, UID)
        self.assertEqual(report['installerHost'], {'address': '198.51.100.7/32', 'admitted': True})
        self.assertIn('198.51.100.7/32', self.allowlist())
        release = session.release(cluster, UID)
        self.assertEqual(release['installerHost'], {'address': '198.51.100.7/32', 'released': True})
        self.assertEqual(self.allowlist(), ['203.0.113.10/32', '203.0.113.11/32'])
        self.assertEqual(host.restarts, ['ai-sdlc-remote-caddy'] * 2)
        self.assertEqual(release['verification'], {n: '401' for n in self.NODES})
        self.assertEqual(kube.namespaces, {})

    def test_a_host_sharing_a_node_address_is_kept(self):
        session, cluster, _, host = self.admit(host=FakeHost(self.caddy, address='203.0.113.11'))
        session.admit(cluster, UID)
        release = session.release(cluster, UID)
        self.assertFalse(release['installerHost']['released'])
        self.assertEqual(self.allowlist(), ['203.0.113.10/32', '203.0.113.11/32'])
        self.assertEqual(host.restarts, ['ai-sdlc-remote-caddy'])

    def test_release_measures_again_and_keeps_the_host_a_node_moved_to(self):
        session, cluster, kube, host = self.admit()
        session.admit(cluster, UID)
        kube.egress['worker-1'] = HOST  # the node now leaves through the installer host's address
        release = session.release(cluster, UID)
        self.assertFalse(release['installerHost']['released'])
        self.assertEqual(release['nodes']['worker-1'], HOST)
        self.assertIn('198.51.100.7/32', self.allowlist())
        self.assertEqual(host.restarts, ['ai-sdlc-remote-caddy'])

    def test_release_and_admission_are_configurable(self):
        session, cluster, _, _ = self.admit(releaseInstallerHost=False)
        session.admit(cluster, UID)
        self.assertIsNone(session.release(cluster, UID))
        self.assertIn('198.51.100.7/32', self.allowlist())
        session, cluster, _, _ = self.admit(admitInstallerHost=False)
        report = session.admit(cluster, UID)
        self.assertNotIn('installerHost', report)
        self.assertNotIn('198.51.100.7/32', self.allowlist())
        self.assertIsNone(session.release(cluster, UID))

    def test_the_echo_answer_must_be_one_address(self):
        class Response(io.BytesIO):
            def __enter__(self):
                return self

            def __exit__(self, *a):
                return False

        for body, valid in ((b'198.51.100.7\n', True), (b'<html>', False), (b'', False)):
            opener = SimpleNamespace(open=lambda url, timeout, body=body: Response(body))
            with self.subTest(body):
                if valid:
                    self.assertEqual(bridge.Host(opener=opener).public_address('https://api.ipify.org'), HOST)
                else:
                    with self.assertRaisesRegex(ValueError, 'one IP address'):
                        bridge.Host(opener=opener).public_address('https://api.ipify.org')

    def test_restart_waits_until_active(self):
        states = iter(['activating', 'active'])
        calls = []

        def run(argv, **kwargs):
            calls.append(argv)
            return completed(next(states) + '\n' if argv[1] == 'is-active' else '')

        bridge.Host(run=run, sleep=lambda s: None).restart('ai-sdlc-remote-caddy')
        self.assertEqual(calls[0], ['systemctl', 'restart', 'ai-sdlc-remote-caddy'])
        self.assertEqual(len(calls), 3)


class PreflightTests(Base):
    def prepare(self, config, host=None):
        with patch.object(bridge.shutil, 'which', lambda name: '/usr/bin/' + name):
            return bridge.prepare(config, host or FakeHost(self.caddy))

    def test_not_configured_is_a_no_op(self):
        config = self.config()
        del config['modelBridge']
        self.assertIsNone(bridge.prepare(config, FakeHost(self.caddy)))
        self.assertEqual(bridge.plan_steps(config, 'before'), [])
        self.assertIsNone(bridge.status(None, config, UID))

    def test_every_precondition_is_checked_before_any_change(self):
        with self.assertRaisesRegex(ValueError, 'does not exist'):
            self.prepare(self.config(envFile=str(self.dir / 'absent.env')))
        with patch.object(bridge.os, 'access', lambda *a: False), self.assertRaisesRegex(ValueError, 'run up as root'):
            self.prepare(self.config())
        with self.assertRaisesRegex(ValueError, 'not a loaded systemd unit'):
            self.prepare(self.config(), FakeHost(self.caddy, loaded=False))
        (self.dir / 'upstream.json').write_text(json.dumps(dict(UPSTREAM, url='http://10.89.0.1:18091/v1/chat/completions',
                                                                cidr='10.89.0.1/32', port=18091)))
        with self.assertRaisesRegex(ValueError, 'HTTPS model upstream'):
            self.prepare(self.config())


class DriftTests(Base):
    def status(self, nodes, forced=None):
        config = self.config()
        kube = FakeKube(self.caddy, nodes, forced=forced)
        return bridge.status(self.cluster(config, kube), config, UID), kube

    def test_restart_drift_is_reported_with_observed_and_allowed(self):
        self.env.write_text(ENV.replace('203.0.113.99/32', '75.126.251.6/32 203.0.113.10/32'))
        self.caddy.load()
        report, kube = self.status({'worker-0': '169.62.143.19', 'worker-1': '203.0.113.10'})
        self.assertEqual(report['reason'], bridge.DRIFT)
        self.assertEqual(report['observed'], ['169.62.143.19/32', '203.0.113.10/32'])
        self.assertEqual(report['allowed'], ['75.126.251.6/32', '203.0.113.10/32'])
        self.assertEqual(report['missing'], ['169.62.143.19/32'])
        self.assertEqual(report['stale'], ['75.126.251.6/32'])
        self.assertEqual(report['verification'], {'worker-0': '403', 'worker-1': '401'})
        self.assertTrue(any(p.startswith(bridge.DRIFT) for p in report['problems']))
        self.assertTrue(any(p.startswith(bridge.REFUSED) for p in report['problems']))
        # status only reads the file.
        self.assertEqual(self.env.read_text(), ENV.replace('203.0.113.99/32', '75.126.251.6/32 203.0.113.10/32'))
        self.assertEqual(kube.namespaces, {})

    def test_a_failed_kubectl_write_is_a_problem_not_a_lost_report(self):
        config = self.config()
        kube = FakeKube(self.caddy, self.NODES)
        cluster = self.cluster(config, kube)

        def refuse(item):
            raise bridge.subprocess.CalledProcessError(1, ['kubectl', 'create'])

        cluster.create = refuse
        report = bridge.status(cluster, config, UID)
        self.assertEqual(len(report['problems']), 1)

    def test_no_drift_no_problem(self):
        self.env.write_text(ENV.replace('203.0.113.99/32', '203.0.113.10/32 203.0.113.11/32'))
        self.caddy.load()
        report, _ = self.status(self.NODES)
        self.assertNotIn('reason', report)
        self.assertEqual(report['problems'], [])

    def test_a_wide_allowlist_covers_without_drift_but_reports_stale(self):
        found = bridge.drift(['203.0.113.10'], ['0.0.0.0/0'])
        self.assertNotIn('missing', found)
        self.assertEqual(found['stale'], ['0.0.0.0/0'])

    def test_an_incomplete_status_measurement_is_a_problem_not_a_crash(self):
        self.env.write_text(ENV.replace('203.0.113.99/32', '203.0.113.10/32'))
        self.caddy.load()
        report, _ = self.status({'worker-0': '203.0.113.10', 'worker-1': None})
        self.assertTrue(any(p.startswith(bridge.INCOMPLETE) for p in report['problems']))


class ConfigTests(up_tests.Base):
    BLOCK = {'mode': 'local-caddy', 'envFile': '/etc/ai-sdlc-remote-caddy/caddy.env', 'service': 'ai-sdlc-remote-caddy',
             'admitInstallerHost': True, 'releaseInstallerHost': True, 'additionalCIDRs': ['192.0.2.0/28'],
             'egressEchoURL': 'https://api.ipify.org', 'probeImage': 'registry.access.redhat.com/ubi9/ubi-minimal',
             'probeSeconds': 180}

    def test_schema_and_loader_agree(self):
        import jsonschema
        schema = json.loads(up.SCHEMA.read_text())
        self.assertEqual(set(schema['properties']['modelBridge']['properties']), set(bridge.FIELDS))
        self.assertEqual({k: v['default'] for k, v in schema['properties']['modelBridge']['properties'].items()
                          if 'default' in v}, bridge.DEFAULTS)
        base = json.loads(up_tests.EXAMPLE.read_text())
        for block in (self.BLOCK, {'mode': 'local-caddy'}):
            config = dict(base, modelBridge=block)
            jsonschema.validate(config, schema)
            up.validate(config)
        cases = {'mode': {'mode': 'remote'}, 'no mode': {'envFile': '/etc/x'}, 'relative': {'envFile': 'caddy.env'},
                 'unknown': {'token': 'x'}, 'cidr': {'additionalCIDRs': ['nonsense']},
                 'repeated': {'additionalCIDRs': ['192.0.2.0/28', '192.0.2.0/28']},
                 'seconds': {'probeSeconds': 5}, 'echo': {'egressEchoURL': 'http://api.ipify.org'},
                 'unit': {'service': '-x'}, 'bool': {'admitInstallerHost': 'yes'}}
        for name, change in cases.items():
            block = dict({'mode': 'local-caddy'}, **change)
            if name == 'no mode':
                block.pop('mode')
            config = dict(base, modelBridge=block)
            with self.subTest(name):
                with self.assertRaises(jsonschema.ValidationError):
                    jsonschema.validate(config, schema)
                with self.assertRaises(ValueError):
                    up.validate(config)
        # A host bit set is a schema-valid string the loader refuses.
        with self.assertRaisesRegex(ValueError, 'additionalCIDRs'):
            up.validate(dict(base, modelBridge={'mode': 'local-caddy', 'additionalCIDRs': ['192.0.2.1/28']}))
        without = dict(base, modelBridge={'mode': 'local-caddy'}, install=dict(base['install']))
        del without['install']['modelUpstream'], without['install']['modelCredentialFile']
        with self.assertRaisesRegex(ValueError, 'requires install.modelUpstream'):
            up.validate(without)

    def test_the_example_leaves_it_off(self):
        self.assertNotIn('modelBridge', json.loads(up_tests.EXAMPLE.read_text()))

    def test_plan_lists_the_bridge_steps_offline(self):
        def refuse(*a, **k):
            raise AssertionError('plan must not run anything')

        out = io.StringIO()
        with redirect_stdout(out), patch.object(up, 'cluster_tools', refuse):
            self.assertEqual(up.main(['up', '--config', str(self.write(modelBridge={'mode': 'local-caddy'})), '--plan'],
                                     runner=refuse, installer=refuse), 0)
        plan = json.loads(out.getvalue())
        steps = [s['step'] for s in plan['steps']]
        # After the operators and the registry check, before the installer
        # (other admin-tier steps may sit between); the release last.
        self.assertEqual(steps[:5], ['openshift-pipelines', 'sandboxed-containers', 'kataconfig', 'image-registry',
                                     'model-bridge-egress'])
        self.assertEqual(steps[-2:], ['installer', 'model-bridge-release-host'])
        egress = plan['steps'][4]
        self.assertEqual(egress['identity'], 'admin')
        self.assertEqual(egress['measure']['namespace'], bridge.NAMESPACE + '-RUN_ID')
        self.assertEqual(egress['allowlist']['file'], '/etc/ai-sdlc-remote-caddy/caddy.env')
        self.assertIn('401', egress['verify'])
        out = io.StringIO()
        with redirect_stdout(out):
            up.main(['up', '--config', str(self.write(modelBridge={'mode': 'local-caddy', 'releaseInstallerHost': False})),
                     '--plan'], runner=refuse, installer=refuse)
        self.assertNotIn('model-bridge-release-host', out.getvalue())


class FakeBridge:
    def __init__(self, events):
        self.events = events

    def admit(self, cluster, cluster_uid):
        self.events.append('admit')
        return {'changed': True}

    def release(self, cluster, cluster_uid):
        self.events.append('release')
        return {'installerHost': {'released': True}}


def ready_cluster():
    fake = up_tests.FakeCluster()
    fake.add({'kind': 'Config', 'metadata': {'name': 'cluster'}, 'spec': {'managementState': 'Managed', 'storage': {'pvc': {}}}},
             resource='configs.imageregistry.operator.openshift.io')
    return fake


class UpHookTests(up_tests.Base):
    def test_up_admits_after_the_operators_before_the_installer_and_releases_after(self):
        events = []
        fake, installer = ready_cluster(), up_tests.Installer()

        def recording(argv, capture=False):
            events.append('installer-' + argv[0])
            return installer(argv, capture)

        prepared = []

        def prepare(config):
            prepared.append(len(fake.mutations))
            events.append('prepare')
            return FakeBridge(events)

        with patch.object(up.bridge_egress, 'prepare', prepare):
            code, out = self.main(['up', '--config', str(self.write(modelBridge={'mode': 'local-caddy'}))], fake, recording)
        self.assertEqual(code, 0)
        self.assertEqual(prepared, [0])  # before any change
        self.assertEqual(events, ['installer-plan', 'prepare', 'admit', 'installer-local', 'release'])
        report = json.loads(out)
        self.assertEqual(report['modelBridge'], {'changed': True})
        self.assertEqual(report['modelBridgeRelease'], {'installerHost': {'released': True}})

    def test_a_failed_admission_stops_before_the_installer(self):
        installer = up_tests.Installer()

        class Refusing(FakeBridge):
            def admit(self, cluster, cluster_uid):
                raise ValueError(bridge.INCOMPLETE + ': no egress address measured from worker-1')

        with patch.object(up.bridge_egress, 'prepare', lambda config: Refusing([])):
            with self.assertRaisesRegex(ValueError, bridge.INCOMPLETE):
                self.main(['up', '--config', str(self.write(modelBridge={'mode': 'local-caddy'}))], ready_cluster(), installer)
        self.assertEqual([c[0] for c in installer.calls], ['plan'])

    def test_without_the_block_nothing_runs(self):
        def refuse(*a, **k):
            raise AssertionError('modelBridge is opt-in')

        with patch.object(up.bridge_egress.Bridge, 'preflight', refuse), \
                patch.object(up.bridge_egress, 'status', wraps=up.bridge_egress.status) as status:
            code, out = self.main(['up', '--config', str(self.write())], ready_cluster())
        self.assertEqual(code, 0)
        self.assertNotIn('modelBridge', json.loads(out))
        status.assert_not_called()

    def test_status_reports_drift_and_is_not_ready(self):
        self.record()
        drift = {'reason': bridge.DRIFT, 'observed': ['169.62.143.19/32'], 'allowed': ['75.126.251.6/32'],
                 'missing': ['169.62.143.19/32'], 'problems': [bridge.DRIFT + ': the allowlist does not admit 169.62.143.19/32']}
        fake = up_tests.FakeCluster()
        config_path = self.write(modelBridge={'mode': 'local-caddy'})
        with patch.object(up.bridge_egress, 'status', lambda cluster, config, uid: drift):
            code, out = self.main(['status', '--config', str(config_path)], fake)
        report = json.loads(out)
        self.assertEqual(report['modelBridge']['reason'], bridge.DRIFT)
        self.assertFalse(report['ready'])
        self.assertEqual(code, 1)


class AddressTests(unittest.TestCase):
    def test_parse_address(self):
        self.assertEqual(bridge.parse_address(' 203.0.113.10\n'), '203.0.113.10')
        self.assertEqual(bridge.host_network('2001:db8::1'), '2001:db8::1/128')
        for text in ('', 'not an address', '203.0.113.10 203.0.113.11', '203.0.113.256', None):
            self.assertIsNone(bridge.parse_address(text))
        self.assertTrue(bridge.covered('203.0.113.10', ['203.0.113.0/24']))
        self.assertFalse(bridge.covered('203.0.113.10', ['198.51.100.0/24']))
        self.assertIsInstance(ipaddress.ip_network(bridge.host_network('203.0.113.10')), ipaddress.IPv4Network)


if __name__ == '__main__':
    unittest.main()
