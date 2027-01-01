"""Read-only installation doctor (tools/install_doctor.py, docs/operations/doctor.md)."""
import copy
import contextlib
import hashlib
import io
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import install
import install_doctor
import kind_nodes

REPOSITORY = 'quay.io/os-santiago/ai-sdlc'
CLUSTER = 'fixture'
MIB = 1024 ** 2


def digest_of(key):
    return 'sha256:' + hashlib.sha256(key.encode()).hexdigest()


IMAGES = {'image': {'repository': REPOSITORY, 'tag': 'a' * 40},
          'components': {k: {'digest': digest_of(k)} for k in install.COMPONENTS},
          'migrator': {'digest': digest_of('migrator')}}


def deployment(name, images, replicas=1, ready=None, env=None, namespace=install.NAMESPACE):
    ready = replicas if ready is None else ready
    return {'kind': 'Deployment', 'metadata': {'name': name, 'namespace': namespace, 'generation': 2},
            'spec': {'replicas': replicas, 'template': {'spec': {'containers': [
                dict({'name': 'main', 'image': image}, **({'env': env} if env else {})) for image in images]}}},
            'status': {'observedGeneration': 2, 'readyReplicas': ready, 'availableReplicas': ready,
                       'updatedReplicas': ready}}


def healthy_cluster():
    """Objects the fake API serves: a verification installation with the flow
    console, delivery, Tekton CI, an in-cluster Nexus and a sealed cache."""
    runtime = [deployment('ai-sdlc-' + name, [REPOSITORY + '@' + IMAGES['components'][key]['digest']])
               for key, name in install.COMPONENT_NAMES.items()]
    runtime.append(deployment(install.CONSOLE_SERVICE, [REPOSITORY + '@' + digest_of('console')],
                              env=[{'name': install_doctor.PRODUCTION_URL_ENV, 'value': 'http://10.89.0.2:30084/'}]))
    runtime.append(dict(deployment('ai-sdlc-postgres', ['postgres@' + digest_of('pg')]), kind='StatefulSet'))
    return {
        'nodes': [{'metadata': {'name': CLUSTER + '-control-plane'},
                   'status': {'conditions': [{'type': 'Ready', 'status': 'True'}],
                              'addresses': [{'type': 'InternalIP', 'address': '10.89.0.2'}]}}],
        install.NAMESPACE: runtime,
        'ai-sdlc-production': [deployment('rest-villains', ['registry/rest-villains@' + digest_of('v')],
                                          namespace='ai-sdlc-production')],
        'repository-manager': deployment('repository-manager', ['nexus@' + digest_of('nexus')],
                                         namespace='ai-sdlc-dependencies'),
        'settings': True,
        'endpoints': 1,
        'pvcs': [{'metadata': {'name': 'deps-' + 'b' * 64, 'labels': {'ai-sdlc.io/dependency-state': 'sealed'}},
                  'status': {'phase': 'Bound'}},
                 {'metadata': {'name': 'deps-fill-abc-def-p', 'labels': {}}, 'status': {'phase': 'Bound'}}],
        'uid': 'uid-1',
        'clusters': [CLUSTER],
        # The node containers' addresses on kind's network now (podman inspect).
        'nodeAddresses': {CLUSTER + '-control-plane': '10.89.0.2'},
    }


def completed(args, stdout='', returncode=0):
    return subprocess.CompletedProcess(args, returncode, stdout, '')


class FakeRun:
    """A container runtime, kind and Kubernetes API that answer only reads,
    recording every command it was given."""
    def __init__(self, cluster):
        self.cluster = cluster
        self.calls = []

    def __call__(self, args, **kwargs):
        args = [str(a) for a in args]
        self.calls.append(args)
        tool = Path(args[0]).name
        if tool == 'podman':
            if args[1] == 'exec':
                node = args[2]
                if args[3] == 'getent':
                    dns = self.cluster.get('egress', {}).get(node, 'ok') != 'dns'
                    return completed(args, '140.82.112.6    api.github.com\n' if dns else '', 0 if dns else 2)
                blocked = self.cluster.get('egress', {}).get(node, 'ok') == 'blocked'
                return completed(args, '000' if blocked else '200', 28 if blocked else 0)
            if args[1] == 'inspect':
                address = self.cluster['nodeAddresses'].get(args[-1])
                return completed(args, json.dumps({'kind': {'IPAddress': address}} if address else {}))
            if args[1] == 'info':
                return completed(args, '/var/lib/containers/storage\n' if '--format' in args else '')
            return completed(args, '2GiB / 8GiB\n')
        if tool.startswith('kind'):
            if args[2] == 'clusters':
                return completed(args, '\n'.join(self.cluster['clusters']) + '\n')
            return completed(args, ''.join(n + '\n' for n in self.cluster['nodeAddresses']))
        assert tool.startswith('kubectl'), args
        if 'logs' in args and '-c' in args:
            return completed(args, self.cluster.get('gatewayLog', ''))
        if 'logs' in args:
            key = 'workerLog' if args[-1] == 'deployment/' + install_doctor.WORKER_DEPLOYMENT else 'intakeLog'
            log = self.cluster.get(key, '')
            return completed(args, '', 1) if log is None else completed(args, log)
        verb = args[args.index('get'):]
        if verb[1:3] == ['namespace', 'kube-system']:
            return completed(args, self.cluster['uid'])
        if verb[1] == 'nodes':
            return completed(args, json.dumps({'items': self.cluster['nodes']}))
        if verb[1] == 'node':
            return completed(args, ' '.join(a['address'] for a in self.cluster['nodes'][0]['status']['addresses']))
        if verb[1] == 'deployments,statefulsets':
            namespace = verb[verb.index('-n') + 1]
            return completed(args, json.dumps({'items': self.cluster.get(namespace, [])}))
        if verb[1] == 'endpointslices':
            return completed(args, json.dumps({'items': [{'endpoints': [{'conditions': {'ready': True}}]
                                                          * self.cluster['endpoints']}]}))
        if verb[1] == 'deployment':
            item = self.cluster['repository-manager']
            return completed(args, json.dumps(item) if item else '')
        if verb[1] == 'configmap':
            return completed(args, 'configmap/ai-sdlc-maven-settings\n' if self.cluster['settings'] else '')
        if verb[1] == 'pvc':
            return completed(args, json.dumps({'items': self.cluster['pvcs']}))
        if verb[1] == 'pods':
            return completed(args, json.dumps({'items': self.cluster.get('pods', [])}))
        raise AssertionError('unexpected read: ' + ' '.join(verb))


def tekton_ready(run, kubectl):
    return {'release': 'v1.15.5', 'deployments': {'tekton-pipelines/tekton-pipelines-controller': True},
            'hardenedConfiguration': True, 'pipelines': ['p'], 'tasks': ['t'], 'ready': True}


def host(available_gib=40, cpus=16, free_gib=500):
    def observe(paths):
        return {'cpus': cpus, 'memTotalMiB': 64 * 1024, 'memAvailableMiB': available_gib * 1024,
                'disk': {n: {'path': str(p), 'freeGiB': free_gib, 'device': 1}
                         for n, p in paths.items() if p is not None}}
    return observe


class DoctorTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        root = Path(directory.name)
        self.state, self.cache = root / 'state', root / 'cache'
        self.state.mkdir()
        self.cache.mkdir()
        lock = {}
        for name in install.CLUSTER_TOOLS:
            data = ('fake ' + name).encode()
            (self.cache / (name + '-1.0.0')).write_bytes(data)
            lock[name] = {'version': '1.0.0', 'binarySha256': hashlib.sha256(data).hexdigest()}
        self.lock = root / 'tools.lock.json'
        self.lock.write_text(json.dumps(lock))
        self.record = {'cluster': CLUSTER, 'platform': 'kind', 'provider': 'podman', 'mode': 'verification',
                       'repository': 'example/app', 'environment': 'ai-sdlc-production',
                       'flowConsoleEnabled': True, 'deliveryStation': {'namespace': 'ai-sdlc-production', 'enabled': True},
                       'tektonCI': {'ready': True}, 'repositoryManager': {'mode': 'nexus'},
                       'dependencyCacheAuto': {'enabled': True},
                       'nodeResources': {'nodeAddresses': {CLUSTER + '-control-plane': '10.89.0.2'}},
                       'hostResources': {'estimate': {'memoryMiB': 24768, 'cpus': 7, 'peakStation': 'ci'}},
                       'images': IMAGES}
        (self.state / 'ownership.json').write_text(json.dumps({'cluster': CLUSTER, 'provider': 'podman',
                                                               'clusterUID': 'uid-1'}))
        (self.state / 'kubeconfig').write_text('fixture: not a credential\n')
        self.cluster = healthy_cluster()
        which = patch.object(install_doctor.shutil, 'which', side_effect=lambda name: '/usr/bin/' + name)
        which.start()
        self.addCleanup(which.stop)
        tekton = patch.object(install_doctor.tekton_ci_install, 'observe', side_effect=tekton_ready)
        self.tekton = tekton.start()
        self.addCleanup(tekton.stop)

    def diagnose(self, observe=None, manifest=None, model_probe=None):
        (self.state / 'installation.json').write_text(json.dumps(self.record))
        self.run = FakeRun(self.cluster)
        report = install_doctor.diagnose(CLUSTER, self.state, self.cache, run=self.run, manifest=manifest,
                                         observe=observe or host(), tools_lock=self.lock, model_probe=model_probe)
        return report, {c['id']: c for c in report['checks']}

    def assertReadOnly(self):
        for args in self.run.calls:
            tool = Path(args[0]).name
            if tool.startswith('kubectl'):
                rest = args[args.index('--request-timeout') + 2:]
                if rest[0] == 'logs':
                    self.assertIn(tuple(rest), (install_doctor.INTAKE_LOG_READ, install_doctor.WORKER_LOG_READ,
                                                install_doctor.gateway_log_read(rest[3][4:])))
                else:
                    self.assertEqual(rest[0], 'get', args)
                self.assertNotIn('secret', ' '.join(args).lower())
            elif tool.startswith('kind'):
                self.assertEqual(args[1], 'get', args)
            elif args[1] == 'exec':
                self.assertTrue(install_doctor.node_container(CLUSTER, args[2]), args)
                self.assertIn(tuple(args[3:]), (install_doctor.EGRESS_DNS, install_doctor.EGRESS_HTTPS))
            elif args[1] == 'inspect':
                self.assertTrue(install_doctor.node_container(CLUSTER, args[4]), args)
                self.assertEqual(args, install_doctor.node_networks_read('podman', args[4]))
            else:
                self.assertIn(args[1], ('info', 'stats'), args)

    def test_healthy_installation_reports_every_check_ok_with_stable_shape(self):
        report, checks = self.diagnose()
        self.assertEqual(report['version'], 'ai-sdlc.doctor/v1')
        self.assertTrue(report['inspected'])
        self.assertEqual(report['cluster'], CLUSTER)
        self.assertTrue(report['healthy'])
        self.assertEqual(list(checks), ['installation-record', 'host-tools', 'container-runtime', 'host-resources',
                                        'kind-cluster', 'nodes', 'node-addresses', 'cluster-egress', 'runtime-workloads', 'runtime-images',
                                        'model-upstream', 'flow-console', 'tekton-ci', 'repository-manager', 'dependency-caches',
                                        'delivery', 'production-url', 'intake-cursor',
                                        'repository-readiness'])
        for item in report['checks']:
            self.assertEqual(set(item), {'id', 'status', 'reason', 'detail', 'remedy'})
            self.assertEqual(item['status'], 'ok', item)
            self.assertIsNone(item['remedy'])
        self.assertEqual(checks['production-url']['detail'], {'url': 'http://10.89.0.2:30084/'})
        self.assertEqual(checks['node-addresses']['detail'], {'nodes': {CLUSTER + '-control-plane': '10.89.0.2'}})
        self.assertEqual(checks['dependency-caches']['detail']['sealed'], 1)
        self.assertEqual(checks['model-upstream']['reason'], 'model-gateway-not-installed')
        self.assertEqual(checks['host-resources']['detail']['availableForClusterMiB'], 40 * 1024 + 2048)
        self.assertReadOnly()
        # Tekton readiness comes from the shared observer, through the guard.
        self.assertTrue(self.tekton.called)
        with self.assertRaises(install_doctor.NotReadOnly):
            self.tekton.call_args[0][0](self.tekton.call_args[0][1] + ['apply', '-f', '-'])

    def test_guard_refuses_writes_and_secrets_before_running_them(self):
        ran = []
        kubectl = ['kubectl', '--kubeconfig', 'k', '--context', 'kind-x']
        guarded = install_doctor.readonly(lambda args, **kw: ran.append(args), kubectl, 'kind', 'podman')
        for args in (kubectl + ['apply', '-f', '-'], kubectl + ['delete', 'pod', 'x'], kubectl + ['patch', 'x'],
                     kubectl + ['exec', 'pod', '--', 'sh'], kubectl + ['get', 'secret', 'x'],
                     kubectl + ['get', 'secrets', '-A'], kubectl + ['get', 'deployments,secrets'],
                     kubectl + ['get', 'Secret/x'], ['kind', 'delete', 'cluster'], ['kind', 'export', 'kubeconfig'],
                     ['podman', 'rm', 'x'], ['podman', 'exec', 'x'], ['helm', 'upgrade'], ['sh', '-c', 'true'],
                     ['kind', 'get', 'kubeconfig', '--name', 'x'], ['kind', 'get', 'clusters', '--extra'],
                     kubectl + ['get', '--raw', '/api/v1/namespaces/x/secrets'],
                     kubectl + ['get', '--raw=/api/v1/namespaces/x/secrets/y'],
                     kubectl + ['get', '--raw', '/api/v1/namespaces/x/pods'], kubectl + ['get', '--raw=/healthz'],
                     kubectl + ['get', 'sealedSecrets.bitnami.com'], kubectl + ['get', 'pods', '-l', 'SECRET=1'],
                     kubectl + ['get', 'pods', '--kubeconfig', 'other'], kubectl + ['get', 'pods', '--context=other'],
                     kubectl + ['get', 'pods', '--server', 'https://elsewhere'], kubectl + ['get', 'pods', '--token=t'],
                     kubectl + ['get', 'pods', '--as', 'admin'], kubectl + ['get', 'pods', '--user=other']):
            with self.subTest(args=args), self.assertRaises(install_doctor.NotReadOnly):
                guarded(args)
        self.assertEqual(ran, [])
        guarded(kubectl + ['get', 'pvc', '-n', 'x', '-o', 'json'])
        guarded(['kind', 'get', 'clusters'])
        guarded(['kind', 'get', 'nodes', '--name', 'x'])
        self.assertEqual(len(ran), 3)
        # A runtime name other than docker or podman never runs.
        with self.assertRaises(install_doctor.NotReadOnly):
            install_doctor.readonly(lambda args, **kw: ran.append(args), kubectl, 'kind', 'sh')(['sh', 'info'])
        self.assertEqual(len(ran), 3)

    def test_guard_admits_only_the_pinned_intake_log_and_egress_probes(self):
        ran = []
        kubectl = ['kubectl', '--kubeconfig', 'k', '--context', 'kind-x']
        guarded = install_doctor.readonly(lambda args, **kw: ran.append(args), kubectl, 'kind', 'podman', CLUSTER)
        node = CLUSTER + '-worker2'
        log = list(install_doctor.INTAKE_LOG_READ)
        for args in (kubectl + ['logs', '-n', install.NAMESPACE, 'deployment/ai-sdlc-intake'],
                     kubectl + log + ['-f'], kubectl + log[:-1] + ['deployment/ai-sdlc-worker'],
                     kubectl + ['logs', '-n', 'kube-system', '--tail=300', '--timestamps', 'deployment/ai-sdlc-intake'],
                     kubectl + ['logs', '-n', install.NAMESPACE, '--tail=100000', '--timestamps', 'deployment/ai-sdlc-intake'],
                     kubectl + ['logs', '-n', install.NAMESPACE, '--tail=300', '--timestamps', 'secret/ai-sdlc-intake'],
                     ['kubectl', '--kubeconfig', 'other'] + log,
                     ['podman', 'exec', node, 'sh', '-c', 'getent hosts api.github.com'],
                     ['podman', 'exec', node, 'getent', 'hosts', 'example.com'],
                     ['podman', 'exec', node, 'curl', '-sS', 'https://example.com/'],
                     ['podman', 'exec', node, *install_doctor.EGRESS_HTTPS, '-d', '@/etc/kubernetes/admin.conf'],
                     ['podman', 'exec', '-it', node, *install_doctor.EGRESS_DNS],
                     ['podman', 'exec', 'other-control-plane', *install_doctor.EGRESS_DNS],
                     ['podman', 'exec', CLUSTER + '-control-plane-x', *install_doctor.EGRESS_DNS],
                     ['podman', 'exec', 'ai-sdlc-postgres', *install_doctor.EGRESS_DNS],
                     ['docker', 'exec', node, *install_doctor.EGRESS_DNS],
                     ['podman', 'run', node, *install_doctor.EGRESS_DNS],
                     # The node address read: only its pinned format, for this cluster's node containers.
                     ['podman', 'inspect', node],
                     ['podman', 'inspect', '--format', '{{json .Config.Env}}', node],
                     ['podman', 'inspect', '--format', kind_nodes.NETWORKS_FORMAT, 'ai-sdlc-postgres'],
                     ['podman', 'inspect', '--format', kind_nodes.NETWORKS_FORMAT, node, 'other'],
                     ['docker', 'inspect', '--format', kind_nodes.NETWORKS_FORMAT, node],
                     # The gateway log read: only its pinned shape, for a runtime pod's model-gateway.
                     kubectl + list(install_doctor.gateway_log_read('ai-sdlc-worker-1'))[:-1] + ['--limit-bytes=99999999'],
                     kubectl + ['logs', '-n', install.NAMESPACE, 'pod/ai-sdlc-worker-1', '-c', 'worker',
                                '--limit-bytes=65536'],
                     kubectl + ['logs', '-n', 'kube-system', 'pod/ai-sdlc-worker-1', '-c', 'model-gateway',
                                '--limit-bytes=65536'],
                     kubectl + list(install_doctor.gateway_log_read('kube-apiserver')),
                     kubectl + list(install_doctor.gateway_log_read('ai-sdlc-worker-1')) + ['-f']):
            with self.subTest(args=args), self.assertRaises(install_doctor.NotReadOnly):
                guarded(args)
        self.assertEqual(ran, [])
        guarded(kubectl + log)
        guarded(['podman', 'exec', node, *install_doctor.EGRESS_DNS])
        guarded(['podman', 'exec', CLUSTER + '-control-plane', *install_doctor.EGRESS_HTTPS])
        guarded(kubectl + list(install_doctor.gateway_log_read('ai-sdlc-worker-7c9d-x2')))
        guarded(install_doctor.node_networks_read('podman', node))
        self.assertEqual(len(ran), 5)
        # Without the cluster, the runtime's exec and inspect never run.
        unbound = install_doctor.readonly(lambda args, **kw: ran.append(args), kubectl, 'kind', 'podman')
        for args in (['podman', 'exec', node, *install_doctor.EGRESS_DNS], install_doctor.node_networks_read('podman', node)):
            with self.assertRaises(install_doctor.NotReadOnly):
                unbound(args)
        self.assertEqual(len(ran), 5)

    def test_cluster_egress_names_dns_and_blocked_nodes_with_the_reload_remedy(self):
        _, checks = self.diagnose()
        self.assertEqual(checks['cluster-egress']['reason'], 'egress-ok')
        self.assertEqual(checks['cluster-egress']['detail'], {'host': 'api.github.com', 'nodes': [CLUSTER + '-control-plane']})
        for state, reason in (('dns', 'egress-dns-failed'), ('blocked', 'egress-blocked')):
            with self.subTest(state=state):
                self.cluster['egress'] = {CLUSTER + '-control-plane': state}
                report, checks = self.diagnose()
                egress = checks['cluster-egress']
                self.assertEqual((egress['status'], egress['reason']), ('fail', reason))
                self.assertIn('podman network reload ' + CLUSTER + '-control-plane', egress['remedy'])
                self.assertIn('firewall-cmd', egress['remedy'])
                self.assertFalse(report['healthy'])
                self.assertReadOnly()
                # A node that cannot resolve is not sent the HTTPS request.
                https = [c for c in self.run.calls if c[1:2] == ['exec'] and c[3] == 'curl']
                self.assertEqual(len(https), 0 if state == 'dns' else 1)
        self.assertIn('Docker daemon', install_doctor.egress_remedy('docker', ['n']))

    def test_node_address_drift_names_the_changed_nodes_and_what_depends_on_them(self):
        control, worker = CLUSTER + '-control-plane', CLUSTER + '-worker'
        self.record['nodeResources']['nodeAddresses'] = {control: '10.89.0.2', worker: '10.89.0.3'}
        self.cluster['nodeAddresses'] = {control: '10.89.0.2', worker: '10.89.0.3'}
        _, checks = self.diagnose()
        self.assertEqual(checks['node-addresses']['reason'], 'node-addresses-match')
        # The worker restarted with a new address: nothing depends on it here.
        self.cluster['nodeAddresses'][worker] = '10.89.0.9'
        report, checks = self.diagnose()
        drift = checks['node-addresses']
        self.assertEqual((drift['status'], drift['reason']), ('warn', 'node-addresses-changed'))
        self.assertEqual(drift['detail']['changed'], {worker: {'recorded': '10.89.0.3', 'current': '10.89.0.9'}})
        self.assertEqual(drift['detail']['affected'], [])
        for text in ('./install.sh local', 'quickstart --config', 'allowedClients'):
            self.assertIn(text, drift['remedy'])
        self.assertTrue(report['healthy'])
        self.assertReadOnly()
        # The local model service allowlist was configured for the old addresses.
        self.record['modelBridge'] = {'allowedClients': {'added': ['10.89.0.3']}}
        report, checks = self.diagnose()
        self.assertEqual((checks['node-addresses']['status'], checks['node-addresses']['detail']['affected']),
                         ('fail', ['model-bridge-allowlist']))
        self.assertFalse(report['healthy'])
        # The control plane moved: the console's production link is stale.
        del self.record['modelBridge']
        self.cluster['nodeAddresses'] = {control: '10.89.0.7', worker: '10.89.0.3'}
        _, checks = self.diagnose()
        self.assertEqual((checks['node-addresses']['status'], checks['node-addresses']['detail']['affected']),
                         ('fail', ['production-url']))
        # A node gone (stopped, off the network) or added since install has changed too.
        self.cluster['nodeAddresses'] = {control: '10.89.0.2', CLUSTER + '-worker2': '10.89.0.4'}
        _, checks = self.diagnose()
        self.assertEqual(checks['node-addresses']['detail']['changed'],
                         {worker: {'recorded': '10.89.0.3', 'current': None},
                          CLUSTER + '-worker2': {'recorded': None, 'current': '10.89.0.4'}})

    def test_node_addresses_not_recorded_or_unreadable(self):
        # An older installation, or a single node recorded off kind's network.
        del self.record['nodeResources']
        _, checks = self.diagnose()
        self.assertEqual((checks['node-addresses']['status'], checks['node-addresses']['reason']),
                         ('warn', 'node-addresses-not-recorded'))
        self.assertFalse(any(c[1:2] == ['inspect'] for c in self.run.calls))
        self.record['nodeResources'] = {'nodeAddresses': {CLUSTER + '-control-plane': None}}
        _, checks = self.diagnose()
        self.assertEqual(checks['node-addresses']['reason'], 'node-addresses-match')
        original = FakeRun.__call__

        def broken(fake, args, **kwargs):
            if [str(a) for a in args][1:3] == ['get', 'nodes']:
                return completed(args, '', 1)
            return original(fake, args, **kwargs)
        self.record['nodeResources'] = {'nodeAddresses': {CLUSTER + '-control-plane': '10.89.0.2'}}
        with patch.object(FakeRun, '__call__', broken):
            _, checks = self.diagnose()
        self.assertEqual(checks['node-addresses']['reason'], 'check-error')

    def test_intake_cursor_reads_the_backoff_from_the_intake_log(self):
        _, checks = self.diagnose()
        self.assertEqual((checks['intake-cursor']['status'], checks['intake-cursor']['reason']), ('ok', 'intake-scanning'))
        prefix = '2026-12-09T01:%02d:00.000000000Z 2026/12/09 01:%02d:00 '
        backing_off = (prefix % (8, 8) + 'intake scan incomplete at list-dns; cursor retained (failures 5, next scan in 16m0s)\n'
                       + prefix % (24, 24) + 'intake scan incomplete at list-dns; cursor retained (failures 6, next scan in 32m0s)\n')
        self.cluster['intakeLog'] = backing_off
        _, checks = self.diagnose()
        cursor = checks['intake-cursor']
        self.assertEqual((cursor['status'], cursor['reason']), ('warn', 'intake-backing-off'))
        self.assertEqual(cursor['detail'], {'step': 'list-dns', 'lastIncompleteScanAt': '2026-12-09T01:24:00.000000000Z',
                                            'failures': 6, 'nextScanIn': '32m0s'})
        self.assertIn('cluster-egress', cursor['remedy'])
        self.assertIn('/component reset-backoff --actor', cursor['remedy'])
        # The reset targets this installation, never the default context.
        self.assertIn('kubectl --kubeconfig ' + str(self.state / 'kubeconfig') + ' --context kind-' + CLUSTER + ' -n ',
                      cursor['remedy'])
        self.assertReadOnly()
        # A complete scan after the failures ends the backoff.
        self.cluster['intakeLog'] = backing_off + prefix % (57, 57) + 'intake scan complete; backoff cleared\n'
        _, checks = self.diagnose()
        self.assertEqual(checks['intake-cursor']['reason'], 'intake-scanning')
        # An intake that predates the backoff detail still names its step.
        self.cluster['intakeLog'] = prefix % (8, 8) + 'intake scan incomplete at list-status-5xx; cursor retained\n'
        _, checks = self.diagnose()
        self.assertEqual(checks['intake-cursor']['detail'], {'step': 'list-status-5xx',
                                                             'lastIncompleteScanAt': '2026-12-09T01:08:00.000000000Z'})
        self.assertNotIn('cluster-egress', checks['intake-cursor']['remedy'])
        self.cluster['intakeLog'] = None
        _, checks = self.diagnose()
        self.assertEqual((checks['intake-cursor']['status'], checks['intake-cursor']['reason']), ('warn', 'intake-log-unavailable'))
        # A scaled-to-zero intake is not read.
        self.cluster[install.NAMESPACE][0]['spec']['replicas'] = 0
        _, checks = self.diagnose()
        self.assertEqual(checks['intake-cursor']['reason'], 'intake-inactive')
        self.assertFalse(any('logs' in c and c[-1] == 'deployment/ai-sdlc-intake' for c in self.run.calls))

    def readiness(self, log):
        self.cluster['workerLog'] = log
        _, checks = self.diagnose()
        self.assertReadOnly()
        return checks['repository-readiness']

    READINESS_PREFIX = '2026-12-16T01:%02d:00.000000000Z 2026/12/16 01:%02d:00 '
    REVISION = 'c' * 40

    def readiness_line(self, minute, rest):
        return (self.READINESS_PREFIX % (minute, minute) + 'repository readiness example/app ' + self.REVISION
                + ': ' + rest + '\n')

    def test_repository_readiness_is_unknown_without_an_attempt_in_the_worker_log(self):
        result = self.readiness('2026-12-16T01:00:00Z 2026/12/16 01:00:00 work item 7 started\n'
                                + self.READINESS_PREFIX % (1, 1) + 'intake repository readiness of base revision '
                                + self.REVISION + ': pending\n')
        self.assertEqual((result['status'], result['reason']), ('ok', 'repository-readiness-unknown'))
        self.assertIn('last %d worker log lines' % install_doctor.WORKER_LOG_TAIL, result['detail'])
        self.assertIn('maven-build-test', result['detail'])

    def test_repository_readiness_reports_the_newest_ready_result(self):
        result = self.readiness(self.readiness_line(1, 'repository-not-ready attempt=1/3 cause=baseline-red failingTests=2')
                                + self.readiness_line(9, 'ready attempt=1/3'))
        self.assertEqual((result['status'], result['reason']), ('ok', 'repository-ready'))
        self.assertEqual(result['detail'], {'repository': 'example/app', 'baseRevision': self.REVISION,
                                            'attempt': 1, 'attempts': 3,
                                            'checkedAt': '2026-12-16T01:09:00.000000000Z'})
        self.assertIsNone(result['remedy'])

    def test_repository_not_ready_fails_with_a_remedy_per_cause(self):
        expected = {'baseline-red': 'fix the failing build, build check or tests on the base branch',
                    'cache-incomplete': 'refill the CI dependency cache (docs/operations/dependency-cache.md',
                    'verification-unrunnable': 'make the build run offline in the sandbox'}
        for cause, remedy in expected.items():
            with self.subTest(cause=cause):
                result = self.readiness(self.readiness_line(3, 'repository-not-ready attempt=1/3 cause=' + cause))
                self.assertEqual((result['status'], result['reason']), ('fail', 'repository-not-ready'))
                self.assertEqual(result['detail']['cause'], cause)
                self.assertEqual(result['detail']['failingTests'], 0)
                self.assertTrue(result['remedy'].startswith(remedy), result['remedy'])
                self.assertIn('kubectl --kubeconfig ' + str(self.state / 'kubeconfig') + ' --context kind-' + CLUSTER
                              + ' -n ' + install.NAMESPACE + ' exec deploy/ai-sdlc-intake -- /component '
                              'recheck-readiness --actor <you> --note', result['remedy'])
                self.assertTrue(result['remedy'].endswith('(docs/operations/repository-readiness.md)'))
        result = self.readiness(self.readiness_line(
            4, 'repository-not-ready attempt=2/3 cause=baseline-red failingTests=1 flakyTests=3 '
               'flaky=com.example.FooTest#bar,Baz$Inner.qux'))
        self.assertEqual(result['detail']['flakyTests'], ['com.example.FooTest#bar', 'Baz$Inner.qux'])
        self.assertEqual((result['detail']['flakyTestCount'], result['detail']['failingTests']), (3, 1))
        self.assertEqual(result['detail']['attempt'], 2)

    def test_repository_ready_with_flaky_tests_warns_without_holding(self):
        result = self.readiness(self.readiness_line(
            4, 'ready attempt=1/3 failingTests=1 flakyTests=3 flaky=com.example.FooTest#bar,Baz$Inner.qux'))
        self.assertEqual((result['status'], result['reason']), ('warn', 'repository-ready-flaky-tests'))
        self.assertEqual(result['detail']['flakyTests'], ['com.example.FooTest#bar', 'Baz$Inner.qux'])
        self.assertEqual(result['detail']['flakyTestCount'], 3)
        self.assertIn('fix or quarantine the named flaky tests', result['remedy'])
        self.assertNotIn('recheck-readiness', result['remedy'])

    def test_repository_readiness_counts_inherited_issues_from_the_intake_log(self):
        prefix = '2026-12-16T01:%02d:00.000000000Z 2026/12/16 01:%02d:00 '
        line = 'intake recorded issue #%d: readiness-inherited from base revision ' + 'a' * 40 + ' (base revision ' + 'b' * 40 + ' is still checked)\n'
        self.cluster['intakeLog'] = prefix % (1, 1) + line % 7 + prefix % (2, 2) + line % 8 + prefix % (3, 3) + 'intake scan complete\n'
        result = self.readiness(self.readiness_line(9, 'ready attempt=1/3'))
        self.assertEqual((result['status'], result['reason']), ('ok', 'repository-ready'))
        self.assertEqual(result['detail']['inheritedIssues'], 2)
        self.assertEqual(result['detail']['inheritedWindow'], 'last %d intake log lines' % install_doctor.INTAKE_LOG_TAIL)

    def test_readiness_inherited_count_failure_never_hides_the_result(self):
        for error in (OSError('kubectl missing'), subprocess.TimeoutExpired(['kubectl'], 60)):
            def run(*args, **kwargs):
                raise error
            self.assertIsNone(install_doctor.readiness_inherited_count(run, ['kubectl']))

    def test_repository_readiness_retrying_and_error_warn(self):
        result = self.readiness(self.readiness_line(5, 'retrying attempt=2/3 cause=infrastructure'))
        self.assertEqual((result['status'], result['reason']), ('warn', 'repository-readiness-retrying'))
        self.assertEqual(result['detail']['cause'], 'infrastructure')
        self.assertIn('recheck-readiness', result['remedy'])
        result = self.readiness(self.readiness_line(5, 'retrying attempt=2/3 cause=infrastructure')
                                + self.readiness_line(7, 'error attempt=3/3 cause=infrastructure'))
        self.assertEqual((result['status'], result['reason']), ('warn', 'repository-readiness-error'))
        self.assertIn('issues proceed with a warning', result['remedy'])
        self.assertIn('Tekton CI', result['remedy'])

    def test_repository_readiness_error_that_kept_a_not_ready_cause_says_issues_stay_held(self):
        result = self.readiness(self.readiness_line(5, 'retrying attempt=2/3 cause=infrastructure effective=baseline-red'))
        self.assertEqual((result['status'], result['reason']), ('warn', 'repository-readiness-retrying'))
        self.assertEqual(result['detail']['heldUnder'], 'baseline-red')
        self.assertIn('held under the previous cause baseline-red', result['remedy'])
        result = self.readiness(self.readiness_line(7, 'error attempt=3/3 cause=infrastructure effective=cache-incomplete'))
        self.assertEqual((result['status'], result['reason']), ('fail', 'repository-readiness-error-held'))
        self.assertEqual((result['detail']['cause'], result['detail']['heldUnder']), ('infrastructure', 'cache-incomplete'))
        self.assertIn('held under the previous cause cache-incomplete', result['remedy'])
        self.assertIn('re-checked automatically', result['remedy'])
        self.assertNotIn('proceed', result['remedy'])

    def test_repository_readiness_ignores_a_malformed_line(self):
        result = self.readiness(self.readiness_line(5, 'ready attempt=1/3 note=https://example.com/token')
                                + self.READINESS_PREFIX % (6, 6) + 'repository readiness example/app abc: ready '
                                'attempt=1/3\n')
        self.assertEqual(result['reason'], 'repository-readiness-unknown')

    def test_repository_readiness_worker_absent_inactive_or_unreadable(self):
        self.assertEqual(self.readiness(None)['reason'], 'worker-log-unavailable')
        self.assertEqual(self.readiness(None)['status'], 'warn')
        worker = next(d for d in self.cluster[install.NAMESPACE] if d['metadata']['name'] == 'ai-sdlc-worker')
        worker['spec']['replicas'] = 0
        result = self.readiness(self.readiness_line(1, 'ready attempt=1/3'))
        self.assertEqual((result['status'], result['reason']), ('ok', 'worker-inactive'))
        self.assertFalse(any('logs' in c and c[-1] == 'deployment/ai-sdlc-worker' for c in self.run.calls))
        self.cluster[install.NAMESPACE].remove(worker)
        result = self.readiness('')
        self.assertEqual((result['status'], result['reason']), ('warn', 'worker-not-installed'))

    def test_guard_admits_the_pinned_worker_log_read_only(self):
        ran = []
        kubectl = ['kubectl', '--kubeconfig', 'k', '--context', 'kind-x']
        guarded = install_doctor.readonly(lambda args, **kw: ran.append(args), kubectl, 'kind', 'podman', CLUSTER)
        guarded(kubectl + list(install_doctor.WORKER_LOG_READ))
        self.assertEqual(len(ran), 1)
        log = list(install_doctor.WORKER_LOG_READ)
        for args in (kubectl + log + ['-f'], kubectl + log[:-1] + ['deployment/ai-sdlc-orchestrator'],
                     kubectl + ['logs', '-n', 'kube-system'] + log[3:],
                     kubectl + log[:3] + ['--tail=100000'] + log[4:], kubectl + log[:-1] + ['secret/ai-sdlc-worker']):
            with self.subTest(args=args), self.assertRaises(install_doctor.NotReadOnly):
                guarded(args)
        self.assertEqual(len(ran), 1)

    def test_installer_reports_readiness_through_the_guard_without_failing(self):
        kubectl = ['/usr/bin/kubectl', '--kubeconfig', self.state / 'kubeconfig', '--context', 'kind-' + CLUSTER]
        self.cluster['workerLog'] = self.readiness_line(2, 'repository-not-ready attempt=1/3 cause=cache-incomplete')
        fake = FakeRun(self.cluster)
        result = install.repository_readiness_report(kubectl, self.state / 'kubeconfig', 'kind-' + CLUSTER, runner=fake)
        self.assertEqual((result['status'], result['reason']), ('fail', 'repository-not-ready'))
        self.assertEqual(set(result), {'status', 'reason', 'detail', 'remedy'})
        self.assertIn('Repository readiness: fail (repository-not-ready): refill the CI dependency cache',
                      install.repository_readiness_line(result))
        self.assertTrue(all(c[5] in ('get', 'logs') for c in fake.calls), fake.calls)
        # No attempt yet: the operator is told when it runs and to rerun the doctor.
        self.cluster['workerLog'] = ''
        result = install.repository_readiness_report(kubectl, self.state / 'kubeconfig', 'kind-' + CLUSTER,
                                                     runner=FakeRun(self.cluster))
        self.assertEqual((result['status'], result['reason']), ('ok', 'repository-readiness-unknown'))
        self.assertIn('first eligible issue or within 30 minutes; run ./install.sh doctor later',
                      install.repository_readiness_line(result))
        # An unreadable API is a warning, never an exception that fails the install.
        result = install.repository_readiness_report(kubectl, self.state / 'kubeconfig', 'kind-' + CLUSTER,
                                                     runner=lambda args, **kw: completed(args, '', 1))
        self.assertEqual((result['status'], result['reason']), ('warn', 'check-error'))
        result = install.repository_readiness_report(
            kubectl, self.state / 'kubeconfig', 'kind-' + CLUSTER,
            runner=lambda args, **kw: (_ for _ in ()).throw(subprocess.TimeoutExpired(args, 60)))
        self.assertEqual((result['status'], result['detail']), ('warn', 'a read-only command timed out'))

    def test_local_reports_readiness_only_with_tekton_ci_after_the_warm_fill(self):
        import inspect
        source = inspect.getsource(install._main)
        self.assertEqual(source.count('repository_readiness_report('), 1)
        self.assertIn('repository_readiness_report(kubectl, kubeconfig, kube_context) if tekton_ci else None', source)
        self.assertLess(source.index('verifier_mcs_then_warm('), source.index('repository_readiness_report('))
        self.assertLess(source.index('repository_readiness_report('), source.index("'repositoryReadiness'"))
        self.assertLess(source.index("'repositoryReadiness'"), source.index('installation.json'))

    def test_unrecognized_recorded_container_runtime_fails_without_running_it(self):
        self.record['provider'] = 'sh'
        report, checks = self.diagnose()
        self.assertEqual(checks['container-runtime']['reason'], 'container-runtime-unrecognized')
        self.assertEqual(checks['kind-cluster']['reason'], 'cluster-not-inspectable')
        self.assertFalse(any(Path(c[0]).name == 'sh' for c in self.run.calls))
        self.assertFalse(report['healthy'])

    def test_a_report_of_another_cluster_is_not_used(self):
        self.record['cluster'] = 'other'
        report, checks = self.diagnose()
        self.assertEqual(checks['installation-record']['reason'], 'installation-record-invalid')
        self.assertEqual(checks['flow-console']['reason'], 'console-not-enabled')
        self.assertEqual(checks['runtime-images']['reason'], 'image-lock-not-recorded')
        self.assertFalse(report['healthy'])

    def test_delivery_without_a_valid_namespace_fails_without_a_read(self):
        self.record['deliveryStation'] = {'enabled': True}
        self.record.pop('environment')
        _, checks = self.diagnose()
        self.assertEqual(checks['delivery']['reason'], 'delivery-namespace-unknown')
        self.assertFalse(any('None' in c for c in self.run.calls))

    def test_missing_installation_record_and_cluster_fail_without_inspecting_further(self):
        self.cluster['clusters'] = []
        report = install_doctor.diagnose(CLUSTER, self.state, self.cache, run=FakeRun(self.cluster),
                                         observe=host(), tools_lock=self.lock)
        checks = {c['id']: c for c in report['checks']}
        self.assertFalse(report['healthy'])
        self.assertEqual(checks['installation-record']['reason'], 'installation-record-missing')
        self.assertEqual(checks['kind-cluster']['reason'], 'cluster-missing')
        self.assertIn('./install.sh local --cluster ' + CLUSTER, checks['kind-cluster']['remedy'])
        self.assertEqual(checks['host-resources']['reason'], 'host-resources-no-estimate')
        for name in install_doctor.CLUSTER_CHECKS:
            self.assertEqual((checks[name]['status'], checks[name]['reason']), ('warn', 'not-checked'))

    def test_missing_or_altered_pinned_tool_fails_and_is_never_downloaded(self):
        (self.cache / 'kubectl-1.0.0').unlink()
        with patch.object(install, 'tools', side_effect=AssertionError('download')):
            report, checks = self.diagnose()
        self.assertEqual(checks['host-tools']['reason'], 'tool-missing')
        self.assertIn('./install.sh tools', checks['host-tools']['remedy'])
        self.assertEqual(checks['kind-cluster']['reason'], 'cluster-not-inspectable')
        self.assertFalse(report['healthy'])
        (self.cache / 'kubectl-1.0.0').write_bytes(b'tampered')
        _, checks = self.diagnose()
        self.assertEqual(checks['host-tools']['reason'], 'tool-digest-mismatch')

    def test_container_runtime_problems_fail(self):
        with patch.object(install_doctor.shutil, 'which', return_value=None):
            _, checks = self.diagnose()
        self.assertEqual(checks['container-runtime']['reason'], 'container-runtime-missing')
        original = FakeRun.__call__

        def down(fake, args, **kwargs):
            if Path(str(args[0])).name == 'podman':
                return completed(args, '', 125)
            return original(fake, args, **kwargs)
        with patch.object(FakeRun, '__call__', down):
            _, checks = self.diagnose()
        self.assertEqual(checks['container-runtime']['reason'], 'container-runtime-unavailable')

    def test_host_shortfalls_warn_against_the_recorded_planning_peak(self):
        _, checks = self.diagnose(observe=host(available_gib=10))
        self.assertEqual((checks['host-resources']['status'], checks['host-resources']['reason']),
                         ('warn', 'host-memory-short'))
        _, checks = self.diagnose(observe=host(free_gib=1))
        self.assertEqual(checks['host-resources']['reason'], 'host-disk-low')
        _, checks = self.diagnose(observe=host(cpus=4))
        self.assertEqual(checks['host-resources']['reason'], 'host-cpus-short')

    def test_foreign_cluster_identity_fails(self):
        self.cluster['uid'] = 'uid-other'
        _, checks = self.diagnose()
        self.assertEqual(checks['kind-cluster']['reason'], 'cluster-ownership-mismatch')
        self.assertEqual(checks['nodes']['reason'], 'not-checked')
        self.cluster['uid'] = ''
        _, checks = self.diagnose()
        self.assertEqual(checks['kind-cluster']['reason'], 'cluster-unreachable')

    def test_unready_nodes_and_workloads_and_image_drift_fail(self):
        self.cluster['nodes'][0]['status']['conditions'] = [{'type': 'Ready', 'status': 'False'}]
        runtime = self.cluster[install.NAMESPACE]
        runtime[0] = deployment(runtime[0]['metadata']['name'], [REPOSITORY + '@' + digest_of('other')], ready=0)
        report, checks = self.diagnose()
        self.assertEqual(checks['nodes']['reason'], 'nodes-not-ready')
        self.assertEqual(checks['runtime-workloads']['reason'], 'runtime-workloads-unavailable')
        self.assertEqual(checks['runtime-workloads']['detail']['unavailable'], ['ai-sdlc-intake'])
        self.assertEqual(checks['runtime-images']['reason'], 'image-digest-drift')
        self.assertEqual(checks['runtime-images']['detail']['drift'], {'intake': 'runs another image'})
        self.assertFalse(report['healthy'])

    def test_scaled_to_zero_maintenance_workloads_are_available(self):
        runtime = self.cluster[install.NAMESPACE]
        relay = runtime[5]
        runtime[5] = deployment(relay['metadata']['name'],
                                [relay['spec']['template']['spec']['containers'][0]['image']], replicas=0)
        _, checks = self.diagnose()
        self.assertEqual(checks['runtime-workloads']['reason'], 'runtime-workloads-available')
        self.assertEqual(checks['runtime-workloads']['detail']['scaledToZero'], ['ai-sdlc-relay'])

    def test_empty_runtime_namespace_fails(self):
        self.cluster[install.NAMESPACE] = []
        _, checks = self.diagnose()
        self.assertEqual(checks['runtime-workloads']['reason'], 'runtime-not-installed')
        self.assertEqual(checks['runtime-images']['detail']['drift']['intake'], 'absent')

    def test_console_without_endpoints_or_deployment_fails(self):
        self.cluster['endpoints'] = 0
        _, checks = self.diagnose()
        self.assertEqual(checks['flow-console']['reason'], 'console-no-endpoints')
        self.cluster[install.NAMESPACE] = [d for d in self.cluster[install.NAMESPACE]
                                           if d['metadata']['name'] != install.CONSOLE_SERVICE]
        _, checks = self.diagnose()
        self.assertEqual(checks['flow-console']['reason'], 'console-missing')

    def test_disabled_options_are_ok_and_not_read(self):
        for key in ('flowConsoleEnabled', 'deliveryStation', 'tektonCI', 'repositoryManager', 'dependencyCacheAuto'):
            self.record.pop(key)
        self.cluster['pvcs'] = []
        report, checks = self.diagnose()
        self.assertTrue(report['healthy'])
        self.assertEqual([checks[i]['reason'] for i in ('flow-console', 'tekton-ci', 'repository-manager',
                                                        'dependency-caches', 'delivery', 'production-url')],
                         ['console-not-enabled', 'tekton-not-enabled', 'repository-manager-not-enabled',
                          'dependency-cache-not-enabled', 'delivery-not-enabled', 'production-url-not-applicable'])
        self.assertFalse(self.tekton.called)

    def test_tekton_and_repository_manager_not_ready_fail(self):
        self.tekton.side_effect = lambda run, kubectl: dict(tekton_ready(run, kubectl), ready=False, pipelines=[],
                                                            deployments={'tekton-pipelines/tekton-pipelines-webhook': False})
        self.cluster['repository-manager'] = deployment('repository-manager', ['nexus@x'], ready=0)
        _, checks = self.diagnose()
        self.assertEqual(checks['tekton-ci']['reason'], 'tekton-not-ready')
        self.assertEqual(checks['tekton-ci']['detail']['unavailable'], ['tekton-pipelines/tekton-pipelines-webhook'])
        self.assertEqual(checks['repository-manager']['reason'], 'repository-manager-not-ready')
        self.cluster['repository-manager'] = None
        _, checks = self.diagnose()
        self.assertEqual(checks['repository-manager']['reason'], 'repository-manager-missing')
        self.record['repositoryManager'] = {'mode': 'external'}
        self.cluster['settings'] = False
        _, checks = self.diagnose()
        self.assertEqual(checks['repository-manager']['reason'], 'repository-manager-contract-missing')

    def test_unsealed_or_absent_dependency_caches_warn_by_name_only(self):
        self.cluster['pvcs'].append({'metadata': {'name': 'deps-' + 'c' * 64, 'labels': {}}, 'status': {'phase': 'Bound'}})
        report, checks = self.diagnose()
        self.assertEqual(checks['dependency-caches']['reason'], 'dependency-cache-unsealed')
        self.assertEqual(checks['dependency-caches']['detail']['unsealed'], ['deps-' + 'c' * 64])
        self.assertTrue(report['healthy'])
        self.cluster['pvcs'] = []
        _, checks = self.diagnose()
        self.assertEqual(checks['dependency-caches']['reason'], 'dependency-cache-none-sealed')

    def test_production_workloads(self):
        self.cluster['ai-sdlc-production'][0]['status']['readyReplicas'] = 0
        _, checks = self.diagnose()
        self.assertEqual(checks['delivery']['reason'], 'production-workloads-unavailable')
        self.cluster['ai-sdlc-production'] = []
        _, checks = self.diagnose()
        self.assertEqual((checks['delivery']['status'], checks['delivery']['reason']), ('warn', 'production-not-deployed'))

    def test_a_manifest_without_a_junit_report_warns_that_verification_repair_is_disabled(self):
        _, checks = self.diagnose()
        self.assertNotIn('verification-repair', checks)
        manifest = {'verification': {'result': {'exitCode': True}}}
        self.record['verificationRepairEnabled'] = True
        report, checks = self.diagnose(manifest=manifest)
        found = checks['verification-repair']
        self.assertEqual((found['status'], found['reason']), ('warn', 'verification-repair-no-test-report'))
        self.assertTrue(found['detail']['verificationRepairEnabled'])
        self.assertIn('no-test-report', found['detail']['reason'])
        self.assertIn('junitPath', found['remedy'])
        self.assertTrue(report['healthy'])
        manifest['verification']['result']['junitPath'] = 'ai-sdlc-junit.xml'
        _, checks = self.diagnose(manifest=manifest)
        self.assertEqual((checks['verification-repair']['status'], checks['verification-repair']['reason'],
                          checks['verification-repair']['detail']['junitPath']),
                         ('ok', 'verification-repair-test-report', 'ai-sdlc-junit.xml'))
        self.assertReadOnly()

    def test_the_manifest_check_runs_on_platforms_the_doctor_does_not_inspect(self):
        self.record['platform'] = 'openshift'
        _, checks = self.diagnose(manifest={'verification': {'result': {'exitCode': True}}})
        self.assertEqual(checks['verification-repair']['reason'], 'verification-repair-no-test-report')
        self.assertFalse(checks['verification-repair']['detail']['verificationRepairEnabled'])

    def test_production_url_unset_is_classified_with_the_installer_rule(self):
        console = next(d for d in self.cluster[install.NAMESPACE] if d['metadata']['name'] == install.CONSOLE_SERVICE)
        console['spec']['template']['spec']['containers'][0].pop('env')
        _, checks = self.diagnose()
        self.assertEqual((checks['production-url']['status'], checks['production-url']['reason']),
                         ('warn', 'production-url-unset'))
        manifest = {'delivery': {'modules': [{'name': 'rest-villains'}]}}
        _, checks = self.diagnose(manifest=manifest)
        self.assertEqual(checks['production-url']['reason'], 'production-url-no-node-port')
        manifest['delivery']['modules'][0]['nodePort'] = 30084
        _, checks = self.diagnose(manifest=manifest)
        self.assertEqual(checks['production-url']['reason'], 'production-url-derivable')
        self.assertEqual(checks['production-url']['detail'],
                         {'module': 'rest-villains', 'nodePort': 30084, 'url': 'http://10.89.0.2:30084/'})
        self.assertReadOnly()

    def test_api_errors_fail_the_check_without_printing_command_lines(self):
        original = FakeRun.__call__

        def broken(fake, args, **kwargs):
            if 'pvc' in [str(a) for a in args]:
                raise subprocess.CalledProcessError(1, [str(a) for a in args])
            return original(fake, args, **kwargs)
        with patch.object(FakeRun, '__call__', broken):
            report, checks = self.diagnose()
        self.assertEqual(checks['dependency-caches']['reason'], 'check-error')
        self.assertNotIn('kubeconfig', json.dumps(checks['dependency-caches']))
        self.assertFalse(report['healthy'])

    def test_other_platforms_are_reported_not_inspected(self):
        self.record['platform'] = 'openshift'
        report, checks = self.diagnose()
        # Nothing inspected is never healthy, so the exit status is 1.
        self.assertEqual((report['inspected'], report['healthy']), (False, False))
        self.assertEqual(report['summary']['fail'], 0)
        self.assertEqual(checks['kind-cluster']['reason'], 'platform-not-supported')
        self.assertEqual(checks['delivery']['reason'], 'not-checked')

    def with_gateways(self, credential=False, pods=()):
        """The worker and verifier Deployments carry a model-gateway
        container configured for an OpenAI-compatible upstream."""
        env = [{'name': 'AI_SDLC_MODEL_ADAPTER', 'value': 'openai'},
               {'name': 'AI_SDLC_MODEL_UPSTREAM_URL', 'value': 'http://10.89.0.1:18090/v1/chat/completions'},
               {'name': 'AI_SDLC_MODEL_UPSTREAM_MODEL', 'value': 'claude-sonnet'},
               {'name': 'AI_SDLC_MODEL_UPSTREAM_SECONDS', 'value': '300'},
               {'name': 'CODEX_WRAPPER_TOKEN', 'valueFrom': {'secretKeyRef': {'name': 'ai-sdlc-model-client', 'key': 'token'}}}]
        if credential:
            env.append({'name': 'AI_SDLC_MODEL_UPSTREAM_CREDENTIAL_FILE', 'value': '/var/run/ai-sdlc/model-upstream/credential'})
        for item in self.cluster[install.NAMESPACE]:
            if item['metadata']['name'] == 'ai-sdlc-worker':
                item['spec']['template']['spec']['containers'].append({'name': 'model-gateway', 'image': 'x', 'env': env})
        self.cluster['pods'] = list(pods)

    def test_model_upstream_unavailable_is_named_from_pod_status(self):
        from test_install_model_probe import NEW_MESSAGE, OLD_LOGS, gateway_pod
        for message in (NEW_MESSAGE, OLD_LOGS):
            with self.subTest(message=message[:30]):
                self.cluster = healthy_cluster()
                self.with_gateways(pods=[gateway_pod('ai-sdlc-worker-1', message=message)])
                report, checks = self.diagnose()
                item = checks['model-upstream']
                self.assertEqual((item['status'], item['reason']), ('fail', 'model-upstream-unavailable'))
                self.assertEqual(item['detail']['url'], 'http://10.89.0.1:18090/v1/chat/completions')
                self.assertEqual(item['detail']['model'], 'claude-sonnet')
                self.assertIn('model unavailable', item['detail']['containers'][0]['terminated']['message'])
                self.assertFalse(report['healthy'])
                self.assertReadOnly()
                self.assertIn('pods', [c[c.index('get') + 1] for c in self.run.calls if 'get' in c])

    def test_model_gateway_states(self):
        from test_install_model_probe import stamped_pod

        def recovered_gateway_pod(name):
            return stamped_pod(name, 'model-upstream-unavailable: x', '2026-12-09T15:00:05Z', ready=True,
                               started='2026-12-09T15:00:09Z')
        from test_install_model_probe import gateway_pod
        slow = ('model-benchmark-failed: model too slow for the installation ceiling (600s > 300s) after 5 startup '
                'benchmark attempts')
        for pods, status, reason in (
                ([gateway_pod('w', message=slow)], 'fail', 'model-benchmark-failed'),
                ([gateway_pod('w', waiting='ImagePullBackOff', restarts=0)], 'fail', 'model-gateway-not-ready'),
                ([gateway_pod('w', ready=True, waiting=None, restarts=1, message='model-upstream-unavailable: x')],
                 'warn', 'model-gateway-restarted'),
                ([gateway_pod('w', ready=True, waiting=None, restarts=0)], 'ok', 'model-gateway-running'),
                # Started after its exit, but no passed benchmark in its log yet: still a warning.
                ([recovered_gateway_pod('ai-sdlc-worker-1')], 'warn', 'model-gateway-restarted'),
                # A Pending pod without container statuses has no gateway started.
                ([{'metadata': {'name': 'w'}, 'status': {'phase': 'Pending'}}], 'fail', 'model-gateway-not-ready')):
            with self.subTest(reason=reason):
                self.cluster = healthy_cluster()
                self.with_gateways(pods=pods)
                _, checks = self.diagnose()
                self.assertEqual((checks['model-upstream']['status'], checks['model-upstream']['reason']),
                                 (status, reason))
        # Its current log shows the passed benchmark: recovered, not a warning (#1126).
        self.cluster = healthy_cluster()
        self.with_gateways(pods=[recovered_gateway_pod('ai-sdlc-worker-1')])
        self.cluster['gatewayLog'] = '\n'.join(json.dumps(e) for e in (
            {'event': 'model-benchmark-stagger', 'seconds': 3}, {'event': 'model-benchmark', 'profile': {}},
            {'event': 'model-call', 'outcome': 'ok'}))
        _, checks = self.diagnose()
        item = checks['model-upstream']
        self.assertEqual((item['status'], item['reason']), ('ok', 'model-gateway-recovered'))
        self.assertTrue(item['detail']['containers'][0]['recovered'])
        self.assertIn(install_doctor.gateway_log_read('ai-sdlc-worker-1'),
                      [tuple(c[c.index('logs'):]) for c in self.run.calls if 'logs' in c])
        self.assertReadOnly()
        # A later failed recheck in the same log: not recovered.
        self.cluster['gatewayLog'] += '\n' + json.dumps({'event': 'model-benchmark-recheck-failed', 'reason': 'x'})
        _, checks = self.diagnose()
        self.assertEqual(checks['model-upstream']['reason'], 'model-gateway-restarted')

    def test_the_opt_in_host_probe(self):
        from test_install_model_probe import gateway_pod
        healthy = [gateway_pod('w', ready=True, waiting=None, restarts=0)]
        sent = []

        def answer(result):
            def probe(target, credential):
                sent.append((target, credential))
                return result
            return probe
        unavailable = {'status': 'unavailable', 'errorClass': 'http-status', 'httpStatus': 502, 'message': 'retired'}
        for result, status, reason in (({'status': 'reachable', 'httpStatus': 200}, 'ok', 'model-upstream-reachable'),
                                       (unavailable, 'fail', 'model-upstream-unavailable')):
            with self.subTest(reason=reason):
                self.cluster = healthy_cluster()
                self.with_gateways(pods=healthy)
                _, checks = self.diagnose(model_probe={'credential_file': None, 'probe': answer(result)})
                self.assertEqual((checks['model-upstream']['status'], checks['model-upstream']['reason']), (status, reason))
                self.assertEqual(checks['model-upstream']['detail']['hostProbe'], result)
        # A reachable model clears an earlier restart; without the probe it warns.
        self.cluster = healthy_cluster()
        self.with_gateways(pods=[gateway_pod('w', ready=True, waiting=None, restarts=8, message='Error')])
        _, checks = self.diagnose(model_probe={'credential_file': None,
                                               'probe': answer({'status': 'reachable', 'httpStatus': 200})})
        self.assertEqual(checks['model-upstream']['reason'], 'model-upstream-reachable')
        self.assertEqual(checks['model-upstream']['detail']['containers'][0]['restarts'], 8)
        self.assertEqual(sent[0], ({'url': 'http://10.89.0.1:18090/v1/chat/completions', 'model': 'claude-sonnet',
                                    'seconds': 300, 'directAnswers': False}, None))
        # The gateway's directAnswers env reaches the probe target, so the
        # streamed shape request keeps the chat_template_kwargs parity.
        for item in self.cluster[install.NAMESPACE]:
            if item['metadata']['name'] == 'ai-sdlc-worker':
                for container in item['spec']['template']['spec']['containers']:
                    if container.get('name') == 'model-gateway':
                        container['env'].append({'name': 'AI_SDLC_MODEL_UPSTREAM_DIRECT_ANSWERS', 'value': 'true'})
        sent.clear()
        _, checks = self.diagnose(model_probe={'credential_file': None,
                                               'probe': answer({'status': 'reachable', 'httpStatus': 200})})
        self.assertEqual(checks['model-upstream']['reason'], 'model-upstream-reachable')
        self.assertIs(sent[0][0]['directAnswers'], True)
        self.assertNotIn('omitSamplingParameters', sent[0][0])
        # So does omitSamplingParameters (#1603): the probe omits temperature too.
        for item in self.cluster[install.NAMESPACE]:
            if item['metadata']['name'] == 'ai-sdlc-worker':
                for container in item['spec']['template']['spec']['containers']:
                    if container.get('name') == 'model-gateway':
                        container['env'].append({'name': 'AI_SDLC_MODEL_UPSTREAM_OMIT_SAMPLING', 'value': 'true'})
        sent.clear()
        self.diagnose(model_probe={'credential_file': None, 'probe': answer({'status': 'reachable', 'httpStatus': 200})})
        self.assertIs(sent[0][0]['omitSamplingParameters'], True)
        # A credential only in the cluster Secret is never read: the probe is skipped.
        self.cluster = healthy_cluster()
        self.with_gateways(credential=True, pods=healthy)
        sent.clear()
        _, checks = self.diagnose(model_probe={'credential_file': None, 'probe': answer(unavailable)})
        self.assertEqual((checks['model-upstream']['status'], checks['model-upstream']['reason']),
                         ('warn', 'model-upstream-credential-unavailable'))
        self.assertEqual(sent, [])
        self.assertReadOnly()

    def test_the_credential_goes_only_to_the_recorded_reviewed_target(self):
        from test_install_model_probe import gateway_pod
        healthy = [gateway_pod('w', ready=True, waiting=None, restarts=0)]
        token = self.state / 'token'
        token.write_text('fixture-token-0123456789\n')
        sent = []

        def probe(target, credential):
            sent.append(credential)
            return {'status': 'reachable', 'httpStatus': 200}
        url = 'http://10.89.0.1:18090/v1/chat/completions'
        for recorded, status, reason, expected in (
                (None, 'fail', 'model-upstream-target-mismatch', []),
                ({'url': 'http://10.89.0.9:18090/v1/chat/completions', 'model': 'claude-sonnet'}, 'fail',
                 'model-upstream-target-mismatch', []),
                ({'url': url, 'model': 'claude-sonnet', 'result': 'reachable'}, 'ok', 'model-upstream-reachable',
                 ['fixture-token-0123456789'])):
            with self.subTest(recorded=recorded):
                self.record.pop('modelUpstreamProbe', None)
                if recorded:
                    self.record['modelUpstreamProbe'] = recorded
                self.cluster = healthy_cluster()
                self.with_gateways(credential=True, pods=healthy)
                sent.clear()
                _, checks = self.diagnose(model_probe={'credential_file': token, 'probe': probe})
                self.assertEqual((checks['model-upstream']['status'], checks['model-upstream']['reason']), (status, reason))
                self.assertEqual(sent, expected)
        # A redirected Deployment outside the reviewed forms is never probed.
        self.cluster = healthy_cluster()
        self.with_gateways(pods=healthy)
        for item in self.cluster[install.NAMESPACE]:
            for container in item['spec']['template']['spec']['containers']:
                for variable in container.get('env', []):
                    if variable['name'] == 'AI_SDLC_MODEL_UPSTREAM_URL':
                        variable['value'] = 'http://203.0.113.7:80/v1/chat/completions'
        sent.clear()
        _, checks = self.diagnose(model_probe={'credential_file': None, 'probe': probe})
        self.assertEqual((checks['model-upstream']['status'], checks['model-upstream']['reason']),
                         ('fail', 'model-upstream-target-unsafe'))
        self.assertEqual(sent, [])

    def test_the_model_credential_option_requires_the_probe(self):
        with self.assertRaisesRegex(ValueError, '--probe-model-upstream'):
            install.main(['doctor', '--cluster', CLUSTER, '--model-credential-file', '/nonexistent'])

    def test_main_prints_json_and_exits_nonzero_on_a_failed_check(self):
        healthy = install_doctor.report(CLUSTER, [install_doctor.check('x', 'warn', 'r', 'd', 'fix')])
        broken = install_doctor.report(CLUSTER, [install_doctor.check('x', 'fail', 'r', 'd', 'fix')])
        for result, code in ((healthy, 0), (broken, 1)):
            output = io.StringIO()
            with patch.object(install_doctor, 'diagnose', return_value=copy.deepcopy(result)) as diagnose, \
                    contextlib.redirect_stdout(output):
                self.assertEqual(install.main(['doctor', '--cluster', CLUSTER]), code)
            self.assertEqual(json.loads(output.getvalue()), result)
            self.assertEqual(diagnose.call_args[0][0], CLUSTER)
        with self.assertRaisesRegex(ValueError, 'Invalid cluster name'):
            install.main(['doctor', '--cluster', 'Bad_Name'])

    def test_misplaced_doctor_rejects_before_any_effect(self):
        with patch.object(install.install_config, 'resolve') as resolve, patch.object(install, 'tools') as tools, \
                patch.object(install, 'run') as run:
            with self.assertRaisesRegex(ValueError, 'first argument'):
                install.main(['--cluster', CLUSTER, 'doctor'])
        resolve.assert_not_called()
        tools.assert_not_called()
        run.assert_not_called()


if __name__ == '__main__':
    unittest.main()
