"""openshift up's remote model bridge allowlist (#1191) against a mocked cluster and host."""
import errno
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

    def __init__(self, caddy, egress, pending=(), egress_ips=(), namespaces=(), forced=None, settle_polls=0,
                 create_errors=()):
        self.caddy, self.egress, self.pending = caddy, dict(egress), set(pending)
        self.egress_ips, self.forced = list(egress_ips), dict(forced or {})
        self.namespaces = {n['metadata']['name']: n for n in namespaces}
        self.nodes = [{'metadata': {'name': n}, 'spec': {}} for n in self.egress]
        self.pods, self.created, self.deleted, self.calls = {}, [], [], []
        # A fresh namespace gets its SCC UID range and default ServiceAccount
        # after settle_polls reads; create_errors: stderr of refused pod creates.
        self.settle_polls, self.create_errors, self.settling, self.refused = settle_polls, list(create_errors), {}, 0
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
            if resource == 'namespace':
                item = self.namespaces.get(rest[1])
                if item is None:
                    return completed()
                self.settling[rest[1]] = self.settling.get(rest[1], self.settle_polls) - 1
                if self.settling[rest[1]] < 0:
                    item['metadata'].setdefault('annotations', {})[bridge.UID_RANGE_ANNOTATION] = '1000680000/10000'
                return completed(json.dumps(item))
            if resource == 'serviceaccount':
                ready = rest[3] in self.namespaces and self.settling.get(rest[3], 0) < 0
                return completed(json.dumps({'metadata': {'name': rest[1]}}) if ready else '')
            if resource == 'pods':
                return completed(json.dumps({'items': [
                    {'metadata': {'name': n}, 'status': {'phase': 'Pending' if p['spec']['nodeName'] in self.pending
                                                         else 'Succeeded'}} for n, p in self.pods.items()]}))
            raise AssertionError(argv)
        if verb == 'create':
            item = json.loads(input)
            if item['kind'] == 'Pod' and self.create_errors:
                return completed(returncode=1, stderr=self.create_errors.pop(0))
            if item['kind'] == 'Pod' and self.settling.get(item['metadata']['namespace'], self.settle_polls) >= 0:
                # Admission before the controllers set the namespace up.
                self.refused += 1
                return completed(returncode=1, stderr='pods "%s" is forbidden: error looking up service account %s/default: '
                                 'serviceaccount "default" not found' % (item['metadata']['name'], item['metadata']['namespace']))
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

    def clock(self):
        return float(self.slept)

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
        # merge (the default): the entry up did not add is kept.
        self.assertEqual(self.allowlist(), ['198.51.100.7/32', '203.0.113.10/32', '203.0.113.11/32', '203.0.113.99/32'])
        self.assertEqual(report['nodes'], self.NODES)
        self.assertEqual(report['verification'], {n: '401' for n in self.NODES})
        self.assertTrue(report['changed'])
        self.assertEqual(host.restarts, ['ai-sdlc-remote-caddy'])
        self.assertEqual(report['before']['reason'], bridge.DRIFT)
        self.assertEqual(report['before']['missing'], ['203.0.113.10/32', '203.0.113.11/32'])
        self.assertEqual(report['before']['keptForeign'], ['203.0.113.99/32'])
        self.assertNotIn('stale', report['before'])
        self.assertEqual(report['allowlist'], {'mode': 'merge', 'keptForeign': ['203.0.113.99/32'],
                                               'added': ['198.51.100.7/32', '203.0.113.10/32', '203.0.113.11/32']})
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
        # STALE_SECONDS is 6 h: 'recent' (2 h, a long probeSeconds: 900 session) is in use.
        old['metadata']['creationTimestamp'] = '2026-12-12T03:00:00Z'
        recent['metadata']['creationTimestamp'] = '2026-12-12T08:00:00Z'
        foreign['metadata']['creationTimestamp'] = '2026-12-12T03:00:00Z'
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
        self.assertEqual([line for line in lines if not line.startswith(('CLUSTER_EGRESS=', bridge.STATE_PREFIX))],
                         [line for line in ENV.splitlines() if not line.startswith('CLUSTER_EGRESS=')])
        # up's state comment sits just above the value it describes.
        self.assertTrue(lines[2].startswith(bridge.STATE_PREFIX))
        self.assertEqual(lines[3], 'CLUSTER_EGRESS=198.51.100.7/32 203.0.113.10/32 203.0.113.11/32 203.0.113.99/32')
        state = bridge.read_state(self.env.read_text())
        self.assertEqual(state[UID]['entries'], ['198.51.100.7/32', '203.0.113.10/32', '203.0.113.11/32'])
        self.assertEqual(state[UID]['nodes'], {n: a + '/32' for n, a in self.NODES.items()})
        backup = self.dir / ('caddy.env' + bridge.BACKUP_SUFFIX)
        self.assertEqual(backup.read_text(), ENV)
        self.assertEqual(stat.S_IMODE(os.stat(backup).st_mode), 0o640)
        # Only the stable lock file stays beside it (no temporary file).
        self.assertEqual(sorted(p.name for p in self.dir.iterdir() if p.name.startswith('.')),
                         ['.caddy.env' + bridge.LOCK_SUFFIX])

    def test_an_unchanged_set_is_neither_rewritten_nor_restarted(self):
        self.env.write_text(ENV.replace('203.0.113.99/32', '203.0.113.11/32 198.51.100.7/32 203.0.113.10/32'))
        self.caddy.load()
        session, cluster, _, host = self.admit()
        report = session.admit(cluster, UID)
        self.assertFalse(report['changed'])
        self.assertEqual(host.restarts, [])
        self.assertNotIn('reason', report['before'])
        self.assertEqual(report['verification'], {n: '401' for n in self.NODES})
        # The first run records the nodes (a comment, no restart); the next
        # one writes nothing at all.
        inode = os.stat(self.env).st_ino
        session, cluster, _, host = self.admit()
        report = session.admit(cluster, UID)
        self.assertFalse(report['changed'])
        self.assertNotIn('backup', report)
        self.assertEqual(host.restarts, [])
        self.assertEqual(os.stat(self.env).st_ino, inode)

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
        session, cluster, _, _ = self.admit(additionalCIDRs=['192.0.2.0/28'], admitInstallerHost=False, allowlist='exact')
        session.admit(cluster, UID)
        self.assertEqual(self.allowlist(), ['192.0.2.0/28', '203.0.113.10/32', '203.0.113.11/32'])

    def test_equivalent_additional_networks_cause_no_rewrite(self):
        session, cluster, _, host = self.admit(additionalCIDRs=['2001:0DB8::/32'], admitInstallerHost=False, allowlist='exact')
        report = session.admit(cluster, UID)
        self.assertIn('2001:db8::/32', self.allowlist())
        self.assertEqual(report['before']['stale'], ['203.0.113.99/32'])
        session, cluster, _, host = self.admit(additionalCIDRs=['2001:0DB8::/32'], admitInstallerHost=False, allowlist='exact')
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
        self.assertEqual(release['installerHost'], {'address': '198.51.100.7/32', 'released': True, 'entryRemoved': True})
        self.assertEqual(self.allowlist(), ['203.0.113.10/32', '203.0.113.11/32', '203.0.113.99/32'])
        self.assertNotIn('198.51.100.7/32', bridge.read_state(self.env.read_text())[UID]['entries'])
        self.assertEqual(host.restarts, ['ai-sdlc-remote-caddy'] * 2)
        self.assertEqual(release['verification'], {n: '401' for n in self.NODES})
        self.assertEqual(kube.namespaces, {})

    def test_a_host_sharing_a_node_address_is_kept(self):
        session, cluster, _, host = self.admit(host=FakeHost(self.caddy, address='203.0.113.11'))
        session.admit(cluster, UID)
        release = session.release(cluster, UID)
        self.assertFalse(release['installerHost']['released'])
        self.assertIn('a node', release['installerHost']['note'])
        self.assertEqual(self.allowlist(), ['203.0.113.10/32', '203.0.113.11/32', '203.0.113.99/32'])
        self.assertEqual(host.restarts, ['ai-sdlc-remote-caddy'])

    def test_release_measures_again_and_keeps_the_host_a_node_moved_to(self):
        session, cluster, kube, host = self.admit()
        session.admit(cluster, UID)
        kube.egress['worker-1'] = HOST  # the node now leaves through the installer host's address
        release = session.release(cluster, UID)
        self.assertFalse(release['installerHost']['released'])
        self.assertEqual(release['nodes']['worker-1'], HOST)
        self.assertIn('198.51.100.7/32', self.allowlist())
        # worker-1's old address, which up added, is gone with the move.
        self.assertNotIn('203.0.113.11/32', self.allowlist())
        self.assertEqual(host.restarts, ['ai-sdlc-remote-caddy'] * 2)
        self.assertEqual(set(release['verification'].values()), {'401'})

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
    def status(self, nodes, forced=None, **block):
        config = self.config(**block)
        kube = FakeKube(self.caddy, nodes, forced=forced)
        return bridge.status(self.cluster(config, kube), config, UID), kube

    def test_restart_drift_is_reported_with_observed_and_allowed(self):
        self.env.write_text(ENV.replace('203.0.113.99/32', '75.126.251.6/32 203.0.113.10/32'))
        self.caddy.load()
        report, kube = self.status({'worker-0': '169.62.143.19', 'worker-1': '203.0.113.10'}, allowlist='exact')
        self.assertEqual(report['reason'], bridge.DRIFT)
        self.assertEqual(report['observed'], ['169.62.143.19/32', '203.0.113.10/32'])
        self.assertEqual(report['allowed'], ['75.126.251.6/32', '203.0.113.10/32'])
        self.assertEqual(report['missing'], ['169.62.143.19/32'])
        self.assertEqual(report['stale'], ['75.126.251.6/32'])
        # merge: an entry up never added is reported as kept, not stale.
        merged, _ = self.status({'worker-0': '169.62.143.19', 'worker-1': '203.0.113.10'})
        self.assertEqual(merged['keptForeign'], ['75.126.251.6/32'])
        self.assertNotIn('stale', merged)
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


class NamespaceRaceTests(Base):
    def test_pods_wait_for_the_service_account_and_the_uid_range(self):
        config = self.config()
        kube = FakeKube(self.caddy, self.NODES, settle_polls=3)
        with patch.object(bridge.shutil, 'which', lambda name: '/usr/bin/' + name):
            session = bridge.prepare(config, FakeHost(self.caddy))
        report = session.admit(self.cluster(config, kube), UID)
        self.assertEqual(report['nodes'], self.NODES)
        self.assertEqual(kube.refused, 0)  # no pod was created before the namespace was ready
        self.assertGreaterEqual(kube.now, 3 * bridge.NAMESPACE_POLL_SECONDS)

    def test_a_namespace_that_never_settles_stops_with_a_reason_and_is_deleted(self):
        config = self.config()
        kube = FakeKube(self.caddy, self.NODES, settle_polls=10 ** 6)
        with patch.object(bridge.shutil, 'which', lambda name: '/usr/bin/' + name):
            session = bridge.prepare(config, FakeHost(self.caddy))
        with self.assertRaisesRegex(ValueError, bridge.UID_RANGE_ANNOTATION + ' annotation after 60 s'):
            session.admit(self.cluster(config, kube), UID)
        self.assertEqual(kube.namespaces, {})
        self.assertEqual([i for i in kube.created if i['kind'] == 'Pod'], [])
        self.assertEqual(self.env.read_text(), ENV)

    def test_transient_admission_refusals_are_retried_with_backoff(self):
        config = self.config()
        refusals = ['Error from server (Forbidden): pods "egress-probe" is forbidden: error looking up service account '
                    'x/default: serviceaccount "default" not found',
                    'Error from server (Forbidden): pods "egress-probe" is forbidden: unable to validate against any '
                    'security context constraint: []']
        kube = FakeKube(self.caddy, self.NODES, create_errors=refusals)
        with patch.object(bridge.shutil, 'which', lambda name: '/usr/bin/' + name):
            session = bridge.prepare(config, FakeHost(self.caddy))
        report = session.admit(self.cluster(config, kube), UID)
        self.assertEqual(report['nodes'], self.NODES)
        self.assertGreaterEqual(kube.now, bridge.CREATE_BACKOFF_SECONDS * 3)

    def test_a_lasting_or_permanent_refusal_stops(self):
        config = self.config()
        lasting = ['pods is forbidden: unable to validate against any security context constraint'] * bridge.CREATE_ATTEMPTS
        for errors, expected in ((lasting, 'after 5 attempts'), (['admission webhook denied the request'], 'webhook denied')):
            kube = FakeKube(self.caddy, self.NODES, create_errors=errors)
            with self.subTest(expected):
                with patch.object(bridge.shutil, 'which', lambda name: '/usr/bin/' + name):
                    session = bridge.prepare(config, FakeHost(self.caddy))
                with self.assertRaisesRegex(ValueError, 'Cannot create the probe pod .*' + expected):
                    session.admit(self.cluster(config, kube), UID)
                self.assertEqual(kube.namespaces, {})
                self.assertEqual(self.env.read_text(), ENV)


class MultiConsumerTests(Base):
    OTHER = '0f0e0d0c-0000-4000-8000-0000000000b2'

    def test_two_clusters_keep_each_others_entries_and_foreign_ones(self):
        session, cluster, _, _ = self.admit(admitInstallerHost=False)
        session.admit(cluster, UID)
        session, cluster, _, _ = self.admit(nodes={'b-0': '192.0.2.50'}, admitInstallerHost=False)
        session.admit(cluster, self.OTHER)
        self.assertEqual(self.allowlist(), ['192.0.2.50/32', '203.0.113.10/32', '203.0.113.11/32', '203.0.113.99/32'])
        # The first cluster's worker-1 moves: only its own old entry goes.
        moved = dict(self.NODES, **{'worker-1': '203.0.113.12'})
        session, cluster, _, _ = self.admit(nodes=moved, admitInstallerHost=False)
        report = session.admit(cluster, UID)
        self.assertEqual(self.allowlist(), ['192.0.2.50/32', '203.0.113.10/32', '203.0.113.12/32', '203.0.113.99/32'])
        self.assertEqual(report['allowlist']['removed'], ['203.0.113.11/32'])
        self.assertEqual(report['before']['stale'], ['203.0.113.11/32'])
        self.assertEqual(report['before']['keptForeign'], ['192.0.2.50/32', '203.0.113.99/32'])
        state = bridge.read_state(self.env.read_text())
        self.assertEqual(state[self.OTHER]['entries'], ['192.0.2.50/32'])

    def test_exact_mode_refuses_other_owners(self):
        session, cluster, _, _ = self.admit(nodes={'b-0': '192.0.2.50'}, admitInstallerHost=False)
        session.admit(cluster, self.OTHER)
        session, cluster, _, _ = self.admit(admitInstallerHost=False, allowlist='exact')
        before = self.env.read_bytes()
        with self.assertRaisesRegex(ValueError, 'other owners'):
            session.admit(cluster, UID)
        self.assertEqual(self.env.read_bytes(), before)

    def test_release_never_removes_a_host_address_up_did_not_add(self):
        self.env.write_text(ENV.replace('203.0.113.99/32', '203.0.113.99/32 ' + HOST + '/32'))
        self.caddy.load()
        session, cluster, _, host = self.admit()
        session.admit(cluster, UID)
        self.assertNotIn(HOST + '/32', bridge.read_state(self.env.read_text())[UID]['entries'])
        release = session.release(cluster, UID)
        self.assertFalse(release['installerHost']['released'])
        self.assertIn('up did not add it', release['installerHost']['note'])
        self.assertIn(HOST + '/32', self.allowlist())

    def test_an_entry_removed_by_hand_is_not_restored_for_another_cluster(self):
        session, cluster, _, _ = self.admit(nodes={'b-0': '192.0.2.50'}, admitInstallerHost=False)
        session.admit(cluster, self.OTHER)
        text = self.env.read_text()
        self.env.write_text(text.replace(' 192.0.2.50/32', '').replace('192.0.2.50/32 ', ''))
        session, cluster, _, _ = self.admit(admitInstallerHost=False)
        session.admit(cluster, UID)
        self.assertNotIn('192.0.2.50/32', self.allowlist())

    def test_a_damaged_state_line_keeps_every_entry(self):
        self.env.write_text(bridge.STATE_PREFIX + '{not json\n' + ENV)
        self.assertEqual(bridge.read_state(self.env.read_text()), {})
        before = self.env.read_bytes()
        with self.assertRaisesRegex(ValueError, 'unreadable'):
            session, cluster, _, _ = self.admit(admitInstallerHost=False)
            session.admit(cluster, UID)
        self.assertEqual(self.env.read_bytes(), before)

    def test_a_tampered_node_address_is_normalised_or_dropped(self):
        # Only single-host networks survive as a skipped node's kept address;
        # a non-string or a wide network reads as absent (never 0.0.0.0/0).
        state = {'owners': {UID: {'cluster': 'c', 'entries': [], 'nodes': {
            'a': '198.51.100.7', 'b': 5, 'c': '0.0.0.0/0', 'd': '2001:db8::1', 'e': '10.0.0.0/24'}}}}
        owners = bridge.read_state(bridge.STATE_PREFIX + json.dumps(state) + '\n')
        self.assertEqual(owners[UID]['nodes'], {'a': '198.51.100.7/32', 'd': '2001:db8::1/128'})

    def test_transient_api_errors_are_retried(self):
        for message in ('Internal error occurred: failed calling webhook "x"',
                        'the server is currently unable to handle the request',
                        # kubectl's own wording for a refused API connection (#1402).
                        'The connection to the server api.example:6443 was refused - '
                        'did you specify the right host or port?'):
            self.assertTrue(any(t in message.lower() for t in bridge.TRANSIENT_ADMISSION), message)


class SkippedNodeTests(Base):
    def test_a_skipped_node_keeps_its_last_measured_address(self):
        session, cluster, kube, _ = self.admit(admitInstallerHost=False)
        session.admit(cluster, UID)
        config = self.config(admitInstallerHost=False)
        kube = FakeKube(self.caddy, {'worker-0': '203.0.113.20', 'worker-1': '203.0.113.11', 'worker-2': '203.0.113.20',
                                     'worker-3': '203.0.113.30'})
        kube.nodes[1]['spec'] = {'unschedulable': True}
        kube.nodes[3]['spec'] = {'taints': [{'key': 'node.kubernetes.io/not-ready', 'effect': 'NoExecute'}]}
        with patch.object(bridge.shutil, 'which', lambda name: '/usr/bin/' + name):
            session = bridge.prepare(config, FakeHost(self.caddy))
        report = session.admit(self.cluster(config, kube), UID)
        self.assertEqual(sorted(p['spec']['nodeName'] for p in kube.created if p['kind'] == 'Pod'
                                and p['metadata']['name'].endswith(('-0', '-1'))), ['worker-0', 'worker-0', 'worker-2',
                                                                                    'worker-2'])
        self.assertEqual(report['skippedNodes']['worker-1']['kept'], '203.0.113.11/32')
        self.assertIsNone(report['skippedNodes']['worker-3']['kept'])
        self.assertIn('never measured', report['skippedNodes']['worker-3']['note'])
        # The old worker-0 address goes; the cordoned node's stays.
        self.assertEqual(self.allowlist(), ['203.0.113.11/32', '203.0.113.20/32', '203.0.113.99/32'])
        self.assertEqual(bridge.read_state(self.env.read_text())[UID]['nodes'],
                         {'worker-0': '203.0.113.20/32', 'worker-1': '203.0.113.11/32', 'worker-2': '203.0.113.20/32'})
        status = bridge.status(self.cluster(config, kube), config, UID)
        self.assertEqual(status['skippedNodes'], {'worker-1': {'kept': '203.0.113.11/32'}, 'worker-3': {'kept': None}})
        self.assertNotIn('stale', status)


class ReleaseBestEffortTests(Base):
    def test_a_failed_release_check_keeps_the_host_admitted_and_warns(self):
        session, cluster, kube, host = self.admit()
        session.admit(cluster, UID)
        admitted = self.env.read_text()
        kube.forced['worker-1'] = '502'
        release = session.release(cluster, UID)
        self.assertEqual(release['warning'], bridge.RELEASE_INCOMPLETE)
        self.assertIn(bridge.UNAVAILABLE, release['detail'])
        self.assertEqual(release['installerHost'], {'address': HOST + '/32', 'released': False})
        self.assertIn('rerun ./install.sh openshift up', release['remedy'])
        # The previous file is back and active: the host stays admitted.
        self.assertEqual(self.env.read_text(), admitted)
        self.assertIn(HOST + '/32', self.caddy.allowed)
        self.assertEqual(host.restarts, ['ai-sdlc-remote-caddy'] * 3)
        self.assertFalse(Path(str(self.env) + bridge.PENDING_SUFFIX).exists())
        self.assertEqual(kube.namespaces, {})

    def test_a_failed_release_measurement_is_a_warning(self):
        session, cluster, kube, host = self.admit()
        session.admit(cluster, UID)
        kube.egress['worker-1'] = None
        release = session.release(cluster, UID)
        self.assertEqual(release['warning'], bridge.RELEASE_INCOMPLETE)
        self.assertIn(bridge.INCOMPLETE, release['detail'])
        self.assertIn(HOST + '/32', self.allowlist())
        self.assertEqual(host.restarts, ['ai-sdlc-remote-caddy'])


class UpstreamCodeTests(Base):
    def test_a_502_is_upstream_unavailable_not_refused(self):
        config = self.config()
        kube = FakeKube(self.caddy, self.NODES, forced={'worker-0': '502'})
        with patch.object(bridge.shutil, 'which', lambda name: '/usr/bin/' + name):
            session = bridge.prepare(config, FakeHost(self.caddy))
        with self.assertRaisesRegex(ValueError, bridge.UNAVAILABLE + '.*worker-0 502') as caught:
            session.admit(self.cluster(config, kube), UID)
        self.assertNotIn(bridge.REFUSED, str(caught.exception))
        self.env.write_text(ENV.replace('203.0.113.99/32', '203.0.113.10/32 203.0.113.11/32'))
        self.caddy.load()
        report = bridge.status(self.cluster(config, FakeKube(self.caddy, self.NODES, forced={'worker-0': '502'})), config, UID)
        self.assertEqual([p.split(':')[0] for p in report['problems']], [bridge.UNAVAILABLE])

    def test_classify(self):
        self.assertEqual(bridge.classify({'a': '401', 'b': '403', 'c': '000', 'd': '502'}), (['b'], ['c', 'd']))


class FileSafetyTests(Base):
    def test_a_linked_env_file_stays_a_link_and_its_siblings_sit_beside_the_target(self):
        target = self.dir / 'real'
        target.mkdir()
        real = target / 'caddy.env'
        os.replace(self.env, real)
        os.symlink(real, self.env)
        session, cluster, _, _ = self.admit()
        report = session.admit(cluster, UID)
        self.assertTrue(os.path.islink(self.env))
        self.assertEqual(report['backup'], str(real) + bridge.BACKUP_SUFFIX)
        self.assertTrue((target / ('.caddy.env' + bridge.LOCK_SUFFIX)).exists())
        self.assertIn('203.0.113.10/32', bridge.read_env(real)[1])

    def test_concurrent_runs_wait_for_the_lock_and_give_up_after_the_bound(self):
        import fcntl
        lock = self.dir / ('.caddy.env' + bridge.LOCK_SUFFIX)
        fd = os.open(lock, os.O_RDWR | os.O_CREAT, 0o600)
        self.addCleanup(os.close, fd)
        fcntl.flock(fd, fcntl.LOCK_EX)
        now = [0.0]
        with self.assertRaisesRegex(ValueError, 'Another run holds'):
            with bridge.env_lock(str(self.env), clock=lambda: now[0], sleep=lambda s: now.__setitem__(0, now[0] + s),
                                 seconds=5):
                pass
        self.assertGreaterEqual(now[0], 5)
        fcntl.flock(fd, fcntl.LOCK_UN)
        with bridge.env_lock(str(self.env)):
            pass

    def test_a_linked_lock_file_is_refused(self):
        os.symlink(self.dir / 'elsewhere', self.dir / ('.caddy.env' + bridge.LOCK_SUFFIX))
        with self.assertRaisesRegex(ValueError, 'must not be a link'):
            with bridge.env_lock(str(self.env)):
                pass
        self.assertFalse((self.dir / 'elsewhere').exists())

    def test_the_selinux_label_is_copied_best_effort(self):
        labels = []
        with patch.object(bridge.os, 'getxattr', lambda path, name: b'system_u:object_r:etc_t:s0'), \
                patch.object(bridge.os, 'setxattr', lambda fd, name, value: labels.append((name, value))):
            session, cluster, _, _ = self.admit()
            session.admit(cluster, UID)
        self.assertIn(('security.selinux', b'system_u:object_r:etc_t:s0'), labels)

        def unsupported(*a):
            raise OSError(errno.ENOTSUP, 'not supported')

        with patch.object(bridge.os, 'getxattr', unsupported):
            bridge.write_env(str(self.env), self.env.read_text(), self.env.read_text() + '# x\n')
        self.assertTrue(self.env.read_text().endswith('# x\n'))

    def test_the_default_probe_image_is_pinned_by_digest(self):
        self.assertRegex(bridge.DEFAULTS['probeImage'], r'@sha256:[0-9a-f]{64}$')
        session, cluster, kube, _ = self.admit()
        session.admit(cluster, UID)
        self.assertEqual({p['spec']['containers'][0]['image'] for p in kube.created if p['kind'] == 'Pod'},
                         {bridge.PROBE_IMAGE})


class ReviewRobustnessTests(Base):
    """CodeRabbit round on #1212: session bounds, messages and failure paths."""
    OTHER = '0f0e0d0c-0000-4000-8000-0000000000b2'

    def test_stale_cleanup_never_reaches_a_running_session(self):
        self.assertGreater(bridge.STALE_SECONDS, bridge.max_session_seconds())
        self.assertGreater(bridge.max_session_seconds(), 3600)  # probeSeconds 900 sessions outlast an hour

    def test_the_round_window_starts_before_the_first_pod(self):
        config = self.config(probeSeconds=30)
        refused = 'pods "x" is forbidden: serviceaccount "default" not found'
        kube = FakeKube(self.caddy, self.NODES, pending={'worker-2'}, create_errors=[refused, refused])
        with patch.object(bridge.shutil, 'which', lambda name: '/usr/bin/' + name):
            session = bridge.prepare(config, FakeHost(self.caddy))
        with self.assertRaisesRegex(ValueError, bridge.INCOMPLETE + '.*worker-2'):
            session.admit(self.cluster(config, kube), UID)
        # 6 s of create backoff come out of the 30 s window, not on top of it.
        self.assertLess(kube.now, 6 + 30)
        deadlines = [p['spec']['activeDeadlineSeconds'] for p in kube.created if p['kind'] == 'Pod']
        self.assertEqual(deadlines, [30, 24, 24])

    def test_no_http_answer_never_claims_caddy_admitted_the_node(self):
        config = self.config()
        kube = FakeKube(self.caddy, self.NODES, forced={'worker-0': '000'})
        with patch.object(bridge.shutil, 'which', lambda name: '/usr/bin/' + name):
            session = bridge.prepare(config, FakeHost(self.caddy))
        with self.assertRaisesRegex(ValueError, bridge.UNAVAILABLE) as caught:
            session.admit(self.cluster(config, kube), UID)
        self.assertIn('could not be checked', str(caught.exception))
        self.assertNotIn('Caddy admits worker-0', str(caught.exception))
        self.assertNotIn('(no 403)', str(caught.exception))
        report = bridge.status(self.cluster(config, FakeKube(self.caddy, self.NODES,
                                                             forced={'worker-0': '000', 'worker-1': '502'})), config, UID)
        problem = [p for p in report['problems'] if p.startswith(bridge.UNAVAILABLE)][0]
        self.assertIn('no HTTP answer from worker-0', problem)
        self.assertIn('Caddy admits worker-1', problem)

    def test_an_entry_another_cluster_holds_is_not_reported_stale(self):
        session, cluster, _, _ = self.admit(nodes={'b-0': '203.0.113.10'}, admitInstallerHost=False)
        session.admit(cluster, self.OTHER)
        session, cluster, _, _ = self.admit(admitInstallerHost=False)
        session.admit(cluster, UID)
        moved = {'worker-0': '203.0.113.20', 'worker-1': '203.0.113.21', 'worker-2': '203.0.113.20'}
        config = self.config(admitInstallerHost=False)
        report = bridge.status(self.cluster(config, FakeKube(self.caddy, moved)), config, UID)
        # .11 was only this cluster's: stale; .10 the other cluster still holds: kept.
        self.assertEqual(report['stale'], ['203.0.113.11/32'])
        self.assertIn('203.0.113.10/32', report['keptForeign'])
        session, cluster, _, _ = self.admit(nodes=moved, admitInstallerHost=False)
        applied = session.admit(cluster, UID)
        self.assertEqual(applied['before']['stale'], ['203.0.113.11/32'])
        self.assertEqual(applied['allowlist']['removed'], ['203.0.113.11/32'])
        self.assertIn('203.0.113.10/32', self.allowlist())

    def test_a_result_above_the_size_limit_is_refused_before_any_write(self):
        padded = ENV + '#' * (bridge.MAX_ENV_BYTES - len(ENV) - 20) + '\n'
        self.env.write_text(padded)
        self.caddy.load()
        session, cluster, _, host = self.admit()
        with self.assertRaisesRegex(ValueError, 'would exceed 64 KiB'):
            session.admit(cluster, UID)
        self.assertEqual(self.env.read_text(), padded)
        self.assertEqual(host.restarts, [])
        self.assertFalse((self.dir / ('caddy.env' + bridge.BACKUP_SUFFIX)).exists())
        self.assertFalse(Path(str(self.env) + bridge.PENDING_SUFFIX).exists())

    def test_a_failed_sync_after_the_replace_is_restored(self):
        session, cluster, kube, host = self.admit()
        session.admit(cluster, UID)
        admitted = self.env.read_text()
        real_sync, calls = bridge._fsync_directory, []

        def failing(directory):
            calls.append(directory)
            if len(calls) == 3:  # the release's replace of the environment file itself
                raise OSError(errno.EIO, 'I/O error')
            real_sync(directory)

        with patch.object(bridge, '_fsync_directory', failing):
            release = session.release(cluster, UID)
        self.assertEqual(release['warning'], bridge.RELEASE_INCOMPLETE)
        self.assertTrue(release['restored'])
        self.assertEqual(self.env.read_text(), admitted)
        self.assertIn(HOST + '/32', self.caddy.allowed)
        self.assertIn('stays admitted', release['remedy'])

    def test_a_failed_restore_reports_admission_as_unconfirmed(self):
        class FailingRestore(FakeHost):
            def restart(self, service, seconds=bridge.SERVICE_SECONDS):
                if len(self.restarts) == 2:  # admit, release; the restoring restart fails
                    raise ValueError('Unit ' + service + ' is failed after the restart')
                super().restart(service, seconds)

        session, cluster, kube, _ = self.admit(host=FailingRestore(self.caddy))
        session.admit(cluster, UID)
        kube.forced['worker-1'] = '502'
        release = session.release(cluster, UID)
        self.assertFalse(release['restored'])
        self.assertIn('not confirmed', release['remedy'])
        self.assertNotIn('stays admitted', release['remedy'])

    def test_a_failed_namespace_cleanup_keeps_the_release_result(self):
        session, cluster, kube, _ = self.admit()
        session.admit(cluster, UID)
        real_delete = cluster.delete

        def delete(resource, name, namespace=None):
            if resource == 'namespace':
                raise bridge.subprocess.CalledProcessError(1, ['kubectl', 'delete'])
            real_delete(resource, name, namespace)

        cluster.delete = delete
        release = session.release(cluster, UID)
        self.assertTrue(release['installerHost']['released'])
        self.assertEqual(release['warning'], bridge.PROBE_CLEANUP)
        self.assertIn('oc delete namespace ' + bridge.NAMESPACE + '-', release['remedy'])
        # A failed release with a failed cleanup reports the release's own failure.
        session, cluster, kube, _ = self.admit()
        session.admit(cluster, UID)
        kube.forced['worker-1'] = '502'
        cluster.delete = delete
        release = session.release(cluster, UID)
        self.assertEqual(release['warning'], bridge.RELEASE_INCOMPLETE)
        self.assertIn(bridge.UNAVAILABLE, release['detail'])

    def test_a_wider_network_that_still_admits_the_host_is_not_released(self):
        session, cluster, _, _ = self.admit(additionalCIDRs=['198.51.100.0/24'])
        session.admit(cluster, UID)
        release = session.release(cluster, UID)
        self.assertEqual(release['installerHost']['released'], False)
        self.assertTrue(release['installerHost']['entryRemoved'])
        self.assertIn('198.51.100.0/24', release['installerHost']['note'])

    def status_with_changes(self, changes):
        self.env.write_text(ENV.replace('203.0.113.99/32', '203.0.113.10/32 203.0.113.11/32'))
        self.caddy.load()
        config = self.config()
        real_measure, calls = bridge.measure, []

        def measure(*args, **kwargs):
            calls.append(1)
            if len(calls) <= changes:
                self.env.write_text(self.env.read_text() + '# rewritten %d\n' % len(calls))
            return real_measure(*args, **kwargs)

        with patch.object(bridge, 'measure', measure):
            report = bridge.status(self.cluster(config, FakeKube(self.caddy, self.NODES)), config, UID)
        return report, len(calls)

    def test_status_measures_again_when_the_file_changes_meanwhile(self):
        report, rounds = self.status_with_changes(1)
        self.assertEqual(rounds, 2)
        self.assertEqual(report['problems'], [])
        report, rounds = self.status_with_changes(5)
        self.assertEqual(rounds, bridge.STATUS_ATTEMPTS)
        self.assertEqual([p.split(':')[0] for p in report['problems']], [bridge.INCONSISTENT])
        self.assertNotIn('verification', report)

    def test_status_reports_a_pending_activation(self):
        self.env.write_text(ENV.replace('203.0.113.99/32', '203.0.113.10/32 203.0.113.11/32'))
        self.caddy.load()
        Path(str(self.env) + bridge.PENDING_SUFFIX).write_text('')
        config = self.config()
        report = bridge.status(self.cluster(config, FakeKube(self.caddy, self.NODES)), config, UID)
        self.assertEqual([p.split(':')[0] for p in report['problems']], [bridge.INCONSISTENT])
        self.assertIn('rerun up', report['problems'][0])


class DownProbeNamespaceTests(up_tests.Base):
    def probe_namespace(self, fake, name, created):
        item = bridge.namespace_object(name, UID, 'ai-sdlc-beta')
        item['metadata']['creationTimestamp'] = created
        fake.add(item)

    def test_down_never_deletes_a_running_probe_and_removes_stale_ones(self):
        self.record()
        fake = up_tests.installed_cluster()
        now = bridge.datetime.datetime.now(bridge.datetime.timezone.utc)
        stamp = lambda hours: (now - bridge.datetime.timedelta(hours=hours)).strftime('%Y-%m-%dT%H:%M:%SZ')
        self.probe_namespace(fake, bridge.NAMESPACE + '-running', stamp(0))
        self.probe_namespace(fake, bridge.NAMESPACE + '-stale', stamp(12))
        code, out = self.main(['down', '--config', str(self.write()), '--plan', '--remove-operators'], fake)
        plan = json.loads(out)
        self.assertEqual(plan['probeNamespaces'], [bridge.NAMESPACE + '-stale'])
        self.assertFalse([i for i in plan['operators'] if i['name'].startswith(bridge.NAMESPACE)])
        self.main(['down', '--config', str(self.write()), '--yes', '--remove-operators'], fake)
        self.assertIsNotNone(fake.find('namespaces', bridge.NAMESPACE + '-running'))
        self.assertIsNone(fake.find('namespaces', bridge.NAMESPACE + '-stale'))


    def test_down_removes_stale_probes_when_nothing_else_is_installed(self):
        # A failed first up can leave only a probe namespace: down still removes it.
        fake = up_tests.FakeCluster()
        now = bridge.datetime.datetime.now(bridge.datetime.timezone.utc)
        self.probe_namespace(fake, bridge.NAMESPACE + '-stale',
                             (now - bridge.datetime.timedelta(hours=12)).strftime('%Y-%m-%dT%H:%M:%SZ'))
        self.main(['down', '--config', str(self.write()), '--yes'], fake)
        self.assertIsNone(fake.find('namespaces', bridge.NAMESPACE + '-stale'))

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
    owners = {}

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

    def test_a_failed_release_is_a_warning_not_a_failed_up(self):
        class Incomplete(FakeBridge):
            def release(self, cluster, cluster_uid):
                return {'warning': bridge.RELEASE_INCOMPLETE, 'installerHost': {'address': '198.51.100.7/32', 'released': False},
                        'detail': bridge.UNAVAILABLE + ': worker-0 502', 'remedy': 'rerun ./install.sh openshift up'}

        with patch.object(up.bridge_egress, 'prepare', lambda config: Incomplete([])):
            code, out = self.main(['up', '--config', str(self.write(modelBridge={'mode': 'local-caddy'}))], ready_cluster())
        self.assertEqual(code, 0)
        report = json.loads(out)
        self.assertEqual(report['modelBridgeRelease']['warning'], bridge.RELEASE_INCOMPLETE)
        self.assertEqual(len(report['warnings']), 1)
        self.assertTrue(report['warnings'][0].startswith(bridge.RELEASE_INCOMPLETE + ': '))
        self.assertIn('rerun ./install.sh openshift up', report['warnings'][0])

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


class BridgeSyncTests(up_tests.Base):
    """./install.sh openshift bridge-sync (#1264): only the allowlist step."""

    def sync(self, fake=None, **block):
        calls = []

        class Recording(FakeBridge):
            def admit(self, cluster, cluster_uid, with_host=True):
                calls.append((cluster_uid, with_host))
                return {'changed': True}

        installer = up_tests.Installer()

        def prepare(config, with_host=True):
            calls.append(('prepare', with_host))
            return Recording([])

        with patch.object(up.bridge_egress, 'prepare', prepare):
            code, out = self.main(['bridge-sync', '--config', str(self.write(modelBridge=dict({'mode': 'local-caddy'}, **block)))],
                                  fake or up_tests.FakeCluster(), installer)
        return code, out, calls, installer

    def test_sync_admits_without_the_installer_or_any_other_change(self):
        self.record()
        fake = up_tests.FakeCluster()
        code, out, calls, installer = self.sync(fake)
        self.assertEqual(code, 0)
        # The default releases the host after up: neither looked up nor admitted.
        self.assertEqual(calls, [('prepare', False), (UID, False)])
        self.assertEqual(installer.calls, [])
        self.assertEqual(fake.mutations, [])
        self.assertEqual(json.loads(out), {'cluster': 'ai-sdlc-beta', 'clusterUID': UID, 'modelBridge': {'changed': True}})

    def test_sync_keeps_the_host_only_where_up_keeps_it(self):
        self.record()
        self.assertEqual(self.sync(releaseInstallerHost=False)[2], [('prepare', True), (UID, True)])
        self.assertEqual(self.sync(admitInstallerHost=False, releaseInstallerHost=False)[2],
                         [('prepare', False), (UID, False)])

    def test_sync_skips_while_another_session_runs(self):
        self.record()
        with up.session_lock(up.load(self.write(), 'up')) as held:
            self.assertTrue(held)
            code, out, calls, installer = self.sync()
        self.assertEqual(code, 0)
        self.assertEqual(calls, [])
        self.assertIn('skipped', json.loads(out))
        self.assertEqual(self.sync()[2], [('prepare', False), (UID, False)])  # free again

    def test_up_holds_the_session_lock_for_the_whole_run(self):
        held, path = [], self.write(modelBridge={'mode': 'local-caddy'})

        class Probing(FakeBridge):
            def admit(self, cluster, cluster_uid):
                with up.session_lock(up.load(path, 'up'), wait=False) as free:
                    held.append(not free)
                return {'changed': True}

        with patch.object(up.bridge_egress, 'prepare', lambda config: Probing([])):
            code, _ = self.main(['up', '--config', str(path)], ready_cluster())
        self.assertEqual(code, 0)
        self.assertEqual(held, [True])

    def test_down_holds_the_lock_and_its_plan_does_not_wait(self):
        self.record()
        env = self.dir / 'bridge.env'
        env.write_text(ENV)
        path = self.write(modelBridge={'mode': 'local-caddy', 'envFile': str(env)})
        config = up.load(path, 'down')
        held = []

        def probing_down(*args):
            with up.session_lock(config, wait=False) as free:
                held.append(not free)
            return {'deleted': []}

        with up.session_lock(config):
            code, out = self.main(['down', '--config', str(path), '--plan'])  # would block if it waited
        self.assertEqual(code, 0)
        with patch.object(up, 'down', probing_down), patch.object(up, 'down_bootstrap', probing_down), \
                patch.object(up, 'down_installation', lambda *a: []), patch.object(up, 'uses_installer_identity', lambda plan: False):
            self.assertEqual(self.main(['down', '--config', str(path), '--yes'])[0], 0)
        self.assertEqual(held, [True])
        forgotten = []

        def probing_forget(config):
            with up.session_lock(config, wait=False) as free:
                forgotten.append(not free)
            return []

        with patch.object(up, 'forget_state', probing_forget):
            self.assertEqual(self.main(['down', '--config', str(path), '--forget-state', '--yes'])[0], 0)
        self.assertEqual(forgotten, [True])

    def test_sync_refuses_without_a_record_of_this_cluster(self):
        for uid in (None, '0f0e0d0c-0000-4000-8000-0000000000b2'):
            if uid:
                self.record(uid=uid)
            with self.assertRaisesRegex(ValueError, 'no installer record .* Nothing was changed'):
                self.sync()

    def test_sync_refuses_without_the_block_and_with_plan(self):
        self.record()
        with self.assertRaisesRegex(ValueError, 'needs the modelBridge block'):
            self.main(['bridge-sync', '--config', str(self.write())])
        with self.assertRaisesRegex(ValueError, '--plan applies to up and down'):
            self.main(['bridge-sync', '--config', str(self.write(modelBridge={'mode': 'local-caddy'})), '--plan'])
        with self.assertRaisesRegex(ValueError, 'apply to down only'):
            self.main(['bridge-sync', '--config', str(self.write(modelBridge={'mode': 'local-caddy'})), '--yes'])


class BridgeSyncAllowlistTests(Base):
    def test_restart_drift_is_corrected_and_the_host_entry_dropped(self):
        session, cluster, kube, host = self.admit()
        session.admit(cluster, UID)
        session.release(cluster, UID)
        # A cluster restart: every node leaves through new addresses.
        kube.egress.update({'worker-0': '203.0.113.20', 'worker-1': '203.0.113.21', 'worker-2': '203.0.113.20'})
        report = session.admit(cluster, UID, with_host=False)
        self.assertNotIn('installerHost', report)
        self.assertEqual(self.allowlist(), ['203.0.113.20/32', '203.0.113.21/32', '203.0.113.99/32'])
        self.assertEqual(report['verification'], {n: '401' for n in self.NODES})
        self.assertEqual(host.restarts, ['ai-sdlc-remote-caddy'] * 3)
        # Nothing changed since: nothing written, no restart, still checked.
        again = session.admit(cluster, UID, with_host=False)
        self.assertFalse(again['changed'])
        self.assertEqual(len(host.restarts), 3)
        self.assertEqual(again['verification'], {n: '401' for n in self.NODES})

    def test_sync_after_a_failed_release_drops_the_host_like_release(self):
        for allowlist, expected in (('merge', ['203.0.113.10/32', '203.0.113.11/32', '203.0.113.99/32']),
                                    ('exact', ['203.0.113.10/32', '203.0.113.11/32'])):
            with self.subTest(allowlist=allowlist):
                self.env.write_text(ENV)
                session, cluster, _, _ = self.admit(allowlist=allowlist)
                session.admit(cluster, UID)  # up admitted the host; its release never ran
                self.assertIn('198.51.100.7/32', self.allowlist())
                with patch.object(bridge.shutil, 'which', lambda name: '/usr/bin/' + name):
                    looked_up = FakeHost(self.caddy)
                    looked_up.public_address = lambda url: self.fail('bridge-sync without the host never looks it up')
                    sync = bridge.prepare(self.config(allowlist=allowlist), looked_up, with_host=False)
                report = sync.admit(cluster, UID, with_host=False)
                self.assertNotIn('installerHost', report)
                self.assertEqual(self.allowlist(), expected)

    def test_sync_keeps_a_host_entry_that_was_there_before_up(self):
        self.env.write_text(ENV.replace('203.0.113.99/32', '203.0.113.99/32 198.51.100.7/32'))
        session, cluster, _, _ = self.admit()
        session.admit(cluster, UID)
        session.admit(cluster, UID, with_host=False)
        self.assertIn('198.51.100.7/32', self.allowlist())  # the operator's entry, never up's to remove

    def test_the_drift_problem_names_bridge_sync(self):
        session, cluster, kube, _ = self.admit(admitInstallerHost=False)
        session.admit(cluster, UID)
        config = self.config(admitInstallerHost=False)
        kube = FakeKube(self.caddy, {'worker-0': '203.0.113.20', 'worker-1': '203.0.113.11', 'worker-2': '203.0.113.10'})
        report = bridge.status(self.cluster(config, kube), config, UID)
        self.assertTrue(any(p.startswith(bridge.DRIFT) and 'openshift bridge-sync' in p for p in report['problems']))


class AddressTests(unittest.TestCase):
    def test_parse_address(self):
        self.assertEqual(bridge.parse_address(' 203.0.113.10\n'), '203.0.113.10')
        self.assertEqual(bridge.host_network('2001:db8::1'), '2001:db8::1/128')
        for text in ('', 'not an address', '203.0.113.10 203.0.113.11', '203.0.113.256', None):
            self.assertIsNone(bridge.parse_address(text))
        self.assertTrue(bridge.covered('203.0.113.10', ['203.0.113.0/24']))
        self.assertFalse(bridge.covered('203.0.113.10', ['198.51.100.0/24']))
        self.assertIsInstance(ipaddress.ip_network(bridge.host_network('203.0.113.10')), ipaddress.IPv4Network)


class ForgetBridgeTests(up_tests.Base):
    def setUp(self):
        super().setUp()
        self.state = self.record()
        self.env = self.dir / 'bridge.env'
        self.entries = ['192.0.2.1/32', '192.0.2.2/32', '198.51.100.0/24', '203.0.113.99/32']
        self.other = {'cluster': 'other', 'entries': self.entries[1:2], 'nodes': {}}
        self.owners = {UID: {'cluster': self.state.name, 'entries': self.entries[:3], 'nodes': {}}, 'other': self.other}
        self.env.write_text(bridge.render_env(ENV, self.entries, self.owners))
        self.path = self.write(modelBridge={'mode': 'local-caddy', 'envFile': str(self.env),
                                            'additionalCIDRs': [self.entries[2]]})
        self.args = ['down', '--config', str(self.path), '--forget-state']
        self.fake = ready_cluster()
        self.events = []
        for obj, method in [(bridge, '_atomic_write'), (up.shutil, 'rmtree'), (up, 'session_lock'), (bridge, 'env_lock')]:
            original = getattr(obj, method)

            def trace(*args, name=method, run=original, **kwargs):
                self.events.append(name)
                return run(*args, **kwargs)

            self.enterContext(patch.object(obj, method, trace))
        self.restart = self.enterContext(patch.object(bridge.Host, 'restart', side_effect=lambda unit: self.events.append('restart')))

    def test_plan_apply_repeat(self):
        before = self.env.read_bytes()
        _, out = self.main(self.args + ['--plan'], self.fake)
        self.assertEqual(json.loads(out)['modelBridge']['removed'], self.entries[:1])
        self.assertEqual(self.events, [])
        self.assertEqual(self.env.read_bytes(), before)
        self.assertTrue(self.state.exists())
        self.main(self.args + ['--yes'], self.fake)
        self.assertEqual(bridge.read_env(self.env)[1], self.entries[1:])
        self.assertEqual(bridge.read_state(self.env.read_text()), {'other': self.other})
        self.assertFalse(self.state.exists())
        self.assertEqual(self.events, ['session_lock', 'env_lock'] + ['_atomic_write'] * 3 + ['restart', 'rmtree'])
        self.events.clear()
        self.main(self.args + ['--yes'], self.fake)
        self.assertEqual(self.events, ['session_lock'])
        self.assertFalse(self.fake.calls)

    def test_refuse_before_writes(self):
        valid = self.env.read_text()
        marker = self.state / up.openshift_install.MARKER
        recorded = marker.read_bytes()
        bad_last = {**self.owners, 'last': {'cluster': 'last', 'entries': ['bad']}}
        cases = {
            'invalid JSON': bridge.STATE_PREFIX + '{\n' + ENV,
            'invalid owners': bridge.STATE_PREFIX + '{"version":1,"owners":[]}\n' + ENV,
            'duplicate owners': bridge.STATE_PREFIX + '{"version":1,"owners":{},"owners":{}}\n' + ENV,
            'bad last entry': bridge.STATE_PREFIX + json.dumps({'version': 1, 'owners': bad_last}) + '\n' + ENV,
            'missing version': valid.replace(',"version":1', ''),
            'boolean version': valid.replace('"version":1', '"version":true'),
            'float version': valid.replace('"version":1', '"version":1.0'),
            'unsupported version': valid.replace('"version":1', '"version":2'),
            'damaged prefix': valid.replace('CLUSTER_EGRESS entries', 'CLUSTER_EGRESS broken'),
            'tab after marker': valid.replace('CLUSTER_EGRESS entries', 'CLUSTER_EGRESS\tentries'),
            'space removed after marker': valid.replace('CLUSTER_EGRESS entries', 'CLUSTER_EGRESSentries'),
            'doubled space in marker': valid.replace('ai-sdlc-up managed', 'ai-sdlc-up  managed'),
            'lowercased marker': valid.replace('managed CLUSTER_EGRESS', 'managed cluster_egress'),
            'space inside marker token': valid.replace('managed CLUSTER_EGRESS', 'managed CLUSTER_ EGRESS'),
            'separator changed in token': valid.replace('CLUSTER_EGRESS entries', 'CLUSTER-EGRESS entries'),
            'installer name split': valid.replace('ai-sdlc-up managed', 'ai-sdlc - up managed'),
            'installer name dropped': valid.replace('# ai-sdlc-up managed', '# managed'),
            'byte order mark before header': '\ufeff' + bridge.render_env('', self.entries, self.owners),
            'header without comment sign': valid.replace('# ai-sdlc-up managed', 'ai-sdlc-up managed'),
            'header joined to a commented assignment': valid.replace(bridge.STATE_PREFIX, '#OLD_DIR=/var/log' + bridge.STATE_PREFIX),
            'header joined to an assignment': valid.replace(bridge.STATE_PREFIX, 'LOG_DIR=/var/log' + bridge.STATE_PREFIX),
            'reserved phrase in operator prose': '# Ansible manages CLUSTER_EGRESS entries. Do not edit by hand.\n' + valid,
        }
        for name, text in cases.items():
            self.env.write_text(text)
            for flag in ('--plan', '--yes'):
                with self.subTest(case=name, flag=flag):
                    with self.assertRaisesRegex(ValueError, 'unreadable'):
                        self.main(self.args + [flag], self.fake)
                    self.assertEqual(self.events, [])
                    self.assertEqual(self.env.read_text(), text)
                    self.assertEqual(marker.read_bytes(), recorded)
                    self.assertFalse(self.fake.calls)

    def test_operator_comment_naming_cluster_egress_is_not_state(self):
        text = '# CLUSTER_EGRESS lists the cluster node addresses\n' + self.env.read_text()
        self.env.write_text(text)
        self.main(self.args + ['--plan'], self.fake)
        self.assertNotIn('_atomic_write', self.events)
        self.assertEqual(self.env.read_text(), text)

    def test_unrelated_assignments_are_not_state(self):
        lines = ('LOG_DIR=/var/log/ai-sdlc-up', 'export NOTE=do-not-edit', '#OLD_DIR=/var/log/ai-sdlc-up',
                 'MANAGED_CLUSTER_EGRESS_HINT=1', 'AI_SDLC_UP_MODE=managed',
                 '# /etc/ai-sdlc-remote-caddy/caddy.env', '# Do not edit MODEL_HOST by hand',
                 '# Only with acme-email.caddy installed (step 8): the ACME account contact.',
                 '#ACME_EMAIL=you@example.net', '# CLUSTER_EGRESS entries are managed below',
                 '# Ansible manages these entries. Do not edit by hand.')
        for flag in ('--plan', '--yes'):
            with self.subTest(flag=flag):
                self.setUp()
                text = '\n'.join(lines) + '\n' + self.env.read_text()
                self.env.write_text(text)
                self.main(self.args + [flag], self.fake)
                after = self.env.read_text()
                for line in lines:
                    self.assertIn(line + '\n', after)
                if flag == '--plan':
                    self.assertEqual(after, text)

    def test_unknown_uid_preserves_the_entire_file(self):
        self.record(uid='gone')
        before = self.env.read_bytes()
        self.main(self.args + ['--yes'], self.fake)
        self.assertEqual(self.env.read_bytes(), before)
        self.assertEqual(self.events, ['session_lock', 'env_lock', 'rmtree'])
        self.assertFalse(self.fake.calls)

    def test_failed_restart_keeps_record_for_retry(self):
        self.restart.side_effect = ValueError('restart failed')
        with self.assertRaisesRegex(ValueError, 'restart failed'):
            self.main(self.args + ['--yes'], self.fake)
        self.assertTrue(self.state.exists())
        self.restart.side_effect = None
        self.main(self.args + ['--yes'], self.fake)
        self.assertEqual(self.restart.call_count, 2)
        self.assertFalse(self.state.exists())

    def test_down_retires_the_same_owner(self):
        self.main(['down', '--config', str(self.path), '--yes'], up_tests.installed_cluster())
        self.assertEqual(bridge.read_env(self.env)[1], self.entries[1:])
        self.restart.assert_called_once()

    def test_exact_up_refuses_before_cluster_or_bridge_changes(self):
        prepared = FakeBridge([])
        prepared.owners = self.owners
        path = self.write(modelBridge={'mode': 'local-caddy', 'envFile': str(self.env), 'allowlist': 'exact'})
        before = self.env.read_bytes()
        with patch.object(bridge, 'prepare', return_value=prepared), self.assertRaisesRegex(ValueError, 'other owners'):
            self.main(['up', '--config', str(path)], self.fake)
        self.assertIn('model-bridge-stale-owners', self.stderr)
        self.assertEqual(self.fake.mutations, [])
        self.assertEqual(prepared.events, [])
        self.assertEqual(self.events, ['session_lock'])
        self.assertEqual(self.env.read_bytes(), before)

    def test_up_warns_without_pruning(self):
        prepared = FakeBridge([])
        prepared.owners = self.owners.copy()
        for name in ('healthy', 'replacement', 'offline'):
            state = self.state.parent / name
            state.mkdir()
            (state / up.openshift_install.MARKER).write_text(json.dumps({'clusterUID': name, 'context': 'admin'}))
            (state / 'kubeconfig').touch()
            prepared.owners[name] = {'cluster': name, 'entries': [], 'nodes': {}}
        before = self.env.read_bytes()

        class ProbeCluster(up_tests.FakeCluster):
            def __call__(self, argv, **options):
                if '--request-timeout=4s' in argv:
                    name = Path(argv[2]).parent.name
                    return {'healthy': completed('healthy'), 'replacement': completed('new'),
                            'offline': completed(returncode=1)}[name]
                return super().__call__(argv, **options)

        fake = ProbeCluster()
        fake.add({'kind': 'Config', 'metadata': {'name': 'cluster'},
                  'spec': {'managementState': 'Managed', 'storage': {'pvc': {}}}},
                 resource='configs.imageregistry.operator.openshift.io')
        with patch.object(bridge, 'prepare', return_value=prepared):
            _, out = self.main(['up', '--config', str(self.path)], fake)
        warnings = json.loads(out)['model-bridge-stale-owners']
        self.assertEqual({w['cluster']: w['reason'] for w in warnings},
                         {'replacement': 'UID mismatch', 'offline': 'unreachable', 'other': 'unreachable'})
        self.assertTrue(all('down --config FILE --forget-state' in w['command'] for w in warnings))
        self.assertEqual(self.env.read_bytes(), before)
        self.restart.assert_not_called()


if __name__ == '__main__':
    unittest.main()
