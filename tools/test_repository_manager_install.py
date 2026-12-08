"""The repository manager: installer options, budgets, owned objects, the
consumer contract, and the provisioning sidecar against a fake Nexus API."""
import base64
import contextlib
import copy
import importlib.util
import io
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch
import xml.etree.ElementTree as ET

import kind_nodes
import repository_manager_install as rm

ROOT = Path(__file__).resolve().parents[1]
CHART = ROOT / 'runtime/k8s/deploy/helm/ai-sdlc-k8s-runtime'
spec = importlib.util.spec_from_file_location('installer', Path(__file__).with_name('install.py'))
installer = importlib.util.module_from_spec(spec)
spec.loader.exec_module(installer)
spec = importlib.util.spec_from_file_location('provision', CHART / 'files/repository-manager-provision.py')
provision = importlib.util.module_from_spec(spec)
spec.loader.exec_module(provision)

UID = 'fixture-uid'
GIB = 1024 ** 3
NEXUS = ['--repository-manager', 'nexus', '--repository-manager-accept-terms']


def image_lock(directory):
    lock = {'image': {'repository': 'quay.io/os-santiago/ai-sdlc'},
            'components': {key: {'digest': 'sha256:' + 'a' * 64} for key in installer.COMPONENTS},
            'migrator': {'digest': 'sha256:' + 'b' * 64}}
    path = Path(directory) / 'images.json'
    path.write_text(json.dumps(lock))
    return path


class OptionTests(unittest.TestCase):
    def plan(self, *options):
        """Run plan with a fake helm; return (rendered values, printed plan)."""
        with tempfile.TemporaryDirectory() as tmp:
            path = image_lock(tmp)
            rendered, printed = [], io.StringIO()
            def run(command, **kwargs):
                values = [str(command[i + 1]) for i, arg in enumerate(command) if arg == '-f']
                rendered.append(json.loads(Path(values[-1]).read_text()))
                return subprocess.CompletedProcess(command, 0, '')
            with patch.object(installer, 'tools', return_value={'helm': 'helm'}), \
                 patch.object(installer, 'run', side_effect=run), contextlib.redirect_stdout(printed), \
                 patch.object(rm, 'host_memory', return_value=32 * GIB):
                self.assertEqual(installer.main(['plan', '--images', str(path), *options]), 0)
            return rendered[-1], json.loads(printed.getvalue())

    def test_plan_renders_the_in_cluster_manager_only_when_selected(self):
        default, report = self.plan()
        self.assertNotIn('repositoryManager', default)
        self.assertNotIn('repositoryManager', report)
        values, report = self.plan(*NEXUS)
        self.assertEqual(values, dict(default, repositoryManager={
            'enabled': True, 'acceptTerms': True, 'heapMiB': 768, 'directMemoryMiB': 512, 'memoryMiB': 2048,
            'upstreamCIDRs': []}))
        self.assertEqual(report['repositoryManager']['mode'], 'nexus')
        self.assertEqual(report['repositoryManager']['memoryMiB'], 2048 + 64)
        self.assertEqual(report['repositoryManager']['consumerLabel'], {'ai-sdlc.io/ci-egress': 'repository-manager'})
        self.assertEqual(report['repositoryManager']['memoryBudget']['hostMemory'], 32 * GIB)
        values, _ = self.plan(*NEXUS, '--repository-manager-egress-cidr', '151.101.0.0/16')
        self.assertEqual(values['repositoryManager']['upstreamCIDRs'], ['151.101.0.0/16'])

    def test_an_external_manager_renders_nothing_in_the_cluster(self):
        default, _ = self.plan()
        values, report = self.plan('--repository-manager-url', 'https://nexus.example.com/repository/maven-public/')
        self.assertEqual(values, default)
        self.assertEqual(report['repositoryManager'], {
            'mode': 'external', 'url': 'https://nexus.example.com/repository/maven-public/', 'credential': False,
            'consumerSettings': 'ai-sdlc-ci/ai-sdlc-maven-settings',
            'consumerLabel': {'ai-sdlc.io/ci-egress': 'repository-manager'},
            'dependencyTask': 'maven-dependencies resolves through the manager (egress label repository-manager)',
            'deliveryRefresh': 'off: an external manager needs --repository-manager-egress-cidr',
            'consumerEgress': {'port': 443, 'cidrs': 'public'}})

    def test_external_credential_and_delivery_refresh_need_pinned_egress(self):
        with tempfile.TemporaryDirectory() as tmp:
            credential = Path(tmp) / 'credential'
            credential.write_text('reader:fixture-not-a-secret\n')
            url = 'https://nexus.example.com/repository/maven-public/'
            with self.assertRaisesRegex(ValueError, 'requires --repository-manager-egress-cidr'):
                self.plan('--repository-manager-url', url, '--repository-manager-credential-file', str(credential))
            _, report = self.plan('--repository-manager-url', url, '--repository-manager-credential-file', str(credential),
                                  '--repository-manager-egress-cidr', '10.20.0.0/16')
            self.assertTrue(report['repositoryManager']['credential'])
            self.assertEqual(report['repositoryManager']['deliveryRefresh'], 'allowed')
        self.assertTrue(rm.refresh_allowed({'mode': 'nexus', 'upstreamCIDRs': []}))
        self.assertFalse(rm.refresh_allowed({'mode': 'external', 'egressCIDRs': []}))
        self.assertTrue(rm.refresh_allowed({'mode': 'external', 'egressCIDRs': ['10.20.0.0/16']}))
        self.assertFalse(rm.refresh_allowed(None))

    def test_the_dependency_task_selection_never_carries_the_credential(self):
        self.assertIsNone(rm.task_selection(None))
        self.assertEqual(rm.task_selection({'mode': 'nexus', 'upstreamCIDRs': []}), {'mode': 'nexus', 'credential': False})
        external = {'mode': 'external', 'url': 'https://nexus.example.com/repository/maven-public/', 'port': 443, 'egressCIDRs': [],
                    'credential': {'username': 'reader', 'password': 'fixture-not-a-secret'}}
        selection = rm.task_selection(external)
        self.assertEqual(selection, {'mode': 'external', 'credential': True})
        self.assertNotIn('fixture-not-a-secret', json.dumps(selection))
        _, report = self.plan(*NEXUS)
        self.assertIn('repository-manager', report['repositoryManager']['dependencyTask'])

    def test_invalid_selections_fail_before_any_effect(self):
        with tempfile.TemporaryDirectory() as tmp:
            credential = Path(tmp) / 'credential'
            credential.write_text('reader:fixture-not-a-secret\n')
            cases = (
                (['plan', '--repository-manager', 'nexus'], 'accept-terms'),
                (['plan', '--repository-manager', 'artifactory', '--repository-manager-accept-terms'], 'takes nexus'),
                (['plan', *NEXUS, '--repository-manager-url', 'https://a.example/r/'], 'Choose one'),
                (['plan', '--repository-manager-accept-terms'], 'Choose one'),
                (['plan', *NEXUS, '--repository-manager-credential-file', str(credential)], 'for --repository-manager-url'),
                (['plan', '--repository-manager-url', 'https://a.example/r/', '--repository-manager-accept-terms'],
                 'accept-terms is for'),
                (['plan', *NEXUS, '--repository-manager-egress-cidr', '10.0.0.0/8'], 'public network'),
                (['plan', *NEXUS, '--repository-manager-egress-cidr', '151.101.0.1/16'], 'IPv4 networks'),
                (['plan', '--repository-manager-url', 'https://a.example/r/', '--repository-manager-egress-cidr',
                  '127.0.0.0/8'], 'never loopback'),
                (['status', *NEXUS], 'plan or local'),
                (['local', '--configure-prepared', *NEXUS], 'Prepared|plan or local'),
                (['plan', '--platform', 'konflux', *NEXUS], 'Konflux'),
            )
            for url in ('http://a.example/r/', 'https://a.example/r', 'https://user:pw@a.example/r/',
                        'https://a.example/r/?x=1', 'https://a.example/r/#f', 'https://127.0.0.1/r/',
                        'https://a.example:0/r/', 'https://a.example:70000/r/', 'https://a.example/<r>/',
                        'https://A.example/r/', 'https://a.example/r/\n', 'https://a/r/'):
                cases += ((['plan', '--repository-manager-url', url], 'must be an https://'),)
            for args, message in cases:
                with self.subTest(args=args), patch.object(installer, 'tools') as tools:
                    with self.assertRaisesRegex((ValueError, SystemExit), message):
                        installer.main(args)
                    tools.assert_not_called()

    def test_valid_urls_and_ports(self):
        for url, port in (('https://nexus.example.com/repository/maven-public/', 443),
                          ('https://artifactory.corp.example:8443/artifactory/api/maven/maven-remote/', 8443),
                          ('https://10.20.30.40/repository/maven-public/', 443), ('https://nexus.example.com/', 443)):
            self.assertTrue(rm.valid_url(url), url)
            self.assertEqual(rm.url_port(url), port)

    def test_credential_file_is_validated_without_quoting_it(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / 'credential'
            path.write_text('ci-reader:p@ss:word!\n')
            self.assertEqual(rm.read_credential(path), {'username': 'ci-reader', 'password': 'p@ss:word!'})
            for bad in ('no-colon-SENTINEL', 'user:with space SENTINEL', 'user:SENTINEL\nsecond:line',
                        ':SENTINEL', 'us er:SENTINEL', 'user:' + 'S' * 600, 'user:SENTINELé'):
                path.write_text(bad, encoding='utf-8')
                with self.subTest(bad=bad[:20]):
                    with self.assertRaises(ValueError) as caught:
                        rm.read_credential(path)
                    self.assertNotIn('SENTINEL', str(caught.exception))
                    self.assertNotIn('SSSS', str(caught.exception))
        with self.assertRaisesRegex(ValueError, 'Cannot read'):
            rm.read_credential(Path('/nonexistent/credential'))


class BudgetTests(unittest.TestCase):
    def test_memory_budget_refuses_a_small_capped_node_or_host(self):
        with tempfile.TemporaryDirectory() as tmp:
            meminfo = Path(tmp) / 'meminfo'
            meminfo.write_text('MemTotal:       33554432 kB\nMemFree: 1 kB\n')
            report = rm.memory_budget(None, 0, meminfo)
            self.assertEqual(report['hostMemory'], 32 * GIB)
            self.assertEqual(report['repositoryManagerBytes'], 2112 * 1024 ** 2)
            self.assertEqual(report['requiredBytes'], kind_nodes.MIN_MEMORY + 2112 * 1024 ** 2)
            rm.memory_budget(6 * GIB, 0, meminfo)
            with self.assertRaisesRegex(ValueError, 'raise --node-memory to at least 4160 MiB'):
                rm.memory_budget(4 * GIB, 0, meminfo)
            # With workers the manager runs on the uncapped control plane.
            rm.memory_budget(2 * GIB, 2, meminfo)
            meminfo.write_text('MemTotal:       3145728 kB\n')
            with self.assertRaisesRegex(ValueError, 'host has 3072 MiB'):
                rm.memory_budget(None, 0, meminfo)
            self.assertNotIn('hostMemory', rm.memory_budget(None, 0, Path(tmp) / 'absent'))

    def test_plan_refuses_a_node_memory_cap_that_cannot_hold_the_manager(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = image_lock(tmp)
            with patch.object(installer, 'tools') as tools, patch.object(rm, 'host_memory', return_value=32 * GIB):
                with self.assertRaisesRegex(ValueError, 'cannot hold the repository manager'):
                    installer.main(['plan', '--images', str(path), '--node-memory', '3g', *NEXUS])
                tools.assert_not_called()

    def test_pid_budget_counts_the_manager_as_a_service_pod(self):
        pod = kind_nodes.sandbox_pod_pids()
        baseline = kind_nodes.policy()['pidBudget']['nodeBaseline']
        single = kind_nodes.pid_budget(8192, sandbox=True, service_pods=1)
        self.assertEqual(single['required'], kind_nodes.pid_budget(8192, sandbox=True)['required'] + pod)
        self.assertEqual(single['servicePods'], 1)
        self.assertNotIn('servicePods', kind_nodes.pid_budget(8192, sandbox=True))
        with self.assertRaisesRegex(ValueError, 'and 1 service pod'):
            kind_nodes.pid_budget(baseline + 3 * pod + pod - 1, sandbox=True, service_pods=1)
        workers = kind_nodes.pid_budget(8192, sandbox=True, workers=2, service_pods=1)
        self.assertEqual(workers['servicePods'], 1)
        with self.assertRaisesRegex(ValueError, 'control plane'):
            kind_nodes.pid_budget(baseline + pod - 1, workers=1, service_pods=1)
        with self.assertRaises(ValueError):
            kind_nodes.pid_budget(8192, service_pods=-1)

    def test_scheduler_check_counts_requests_on_untainted_nodes(self):
        nodes = {'items': [
            {'metadata': {'name': 'control'}, 'spec': {}, 'status': {'allocatable': {'memory': '4Gi'}}},
            {'metadata': {'name': 'worker'}, 'spec': {'taints': [{'key': 'ai-sdlc.io/sandbox', 'effect': 'NoSchedule'}]},
             'status': {'allocatable': {'memory': '64Gi'}}}]}
        def pods(*items):
            return {'items': [{'metadata': {'namespace': ns, 'labels': labels}, 'spec': {
                'nodeName': node, 'containers': [{'resources': {'requests': {'memory': memory}}}]},
                'status': {'phase': phase}} for ns, labels, node, memory, phase in items]}
        def runner(pod_list):
            def run(command, **kwargs):
                return subprocess.CompletedProcess(command, 0, json.dumps(nodes if 'nodes' in command else pod_list))
            return run
        fits = pods(('ai-sdlc-runtime', {}, 'control', '1Gi', 'Running'),
                    ('ai-sdlc-dependencies', {'app.kubernetes.io/component': 'repository-manager'}, 'control', '2Gi', 'Running'),
                    ('done', {}, 'control', '3Gi', 'Succeeded'), ('ci', {}, 'worker', '60Gi', 'Running'))
        report = rm.require_schedulable(runner(fits), ['kubectl'])
        self.assertEqual(report['largestUnreservedBytes'], 3 * GIB)
        full = pods(('ai-sdlc-runtime', {}, 'control', '2560M', 'Running'))
        with self.assertRaisesRegex(ValueError, 'No schedulable node has 2112 MiB'):
            rm.require_schedulable(runner(full), ['kubectl'])
        self.assertEqual(rm.quantity('4194304Ki'), 4 * GIB)
        self.assertEqual(rm.quantity('1e9'), 10 ** 9)


class FakeKubernetes:
    """A run() double holding objects; get answers the installer's Go
    templates for owner, type and key names only."""
    def __init__(self, objects=None, namespaces=('ai-sdlc-ci',)):
        self.objects = copy.deepcopy(objects or {})
        self.namespaces = set(namespaces)
        self.calls = []

    def __call__(self, command, **kwargs):
        argv = [str(a) for a in command]
        self.calls.append((argv, kwargs.get('input')))
        verb = argv[1]
        if verb == 'get' and argv[2] == 'namespace':
            return subprocess.CompletedProcess(argv, 0, 'namespace/' + argv[3] if argv[3] in self.namespaces else '')
        if verb == 'get' and argv[2] == 'service':
            return subprocess.CompletedProcess(argv, 0, '10.96.12.34')
        if verb == 'get':
            kind, name, namespace = argv[2], argv[3], argv[argv.index('-n') + 1]
            item = self.objects.get((kind, namespace, name))
            if item is None:
                return subprocess.CompletedProcess(argv, 0, '')
            template = argv[-1]
            owner = item['metadata'].get('annotations', {}).get(rm.OWNER, '<no value>')
            if template.startswith('go-template={{.type}}'):
                keys = ''.join(k + ',' for k in sorted(item.get('stringData') or item.get('data') or {}))
                return subprocess.CompletedProcess(argv, 0, '%s|%s|%s' % (item.get('type'), owner, keys))
            return subprocess.CompletedProcess(argv, 0, 'found|' + owner)
        if verb in ('create', 'replace', 'apply'):
            item = json.loads(kwargs['input'])
            kind = {'Secret': 'secret', 'ConfigMap': 'configmap', 'NetworkPolicy': 'networkpolicy',
                    'Namespace': 'namespace'}[item['kind']]
            if kind == 'namespace':
                self.namespaces.add(item['metadata']['name'])
            else:
                self.objects[(kind, item['metadata']['namespace'], item['metadata']['name'])] = item
            return subprocess.CompletedProcess(argv, 0, '')
        if verb == 'delete':
            self.objects.pop((argv[2], argv[argv.index('-n') + 1], argv[3]), None)
            return subprocess.CompletedProcess(argv, 0, '')
        raise AssertionError(argv)

    def verbs(self):
        return [argv[1] for argv, _ in self.calls if argv[1] != 'get']


class OwnedObjectTests(unittest.TestCase):
    def test_namespace_is_created_for_helm_adoption_only_when_absent(self):
        kube = FakeKubernetes(namespaces=())
        self.assertEqual(rm.ensure_namespace(kube, ['kubectl']), 'created')
        created = json.loads(kube.calls[-1][1])
        self.assertEqual(created['metadata']['annotations'], {'meta.helm.sh/release-name': 'ai-sdlc',
                                                              'meta.helm.sh/release-namespace': 'ai-sdlc-runtime'})
        self.assertEqual(created['metadata']['labels'], dict(rm.NAMESPACE_LABELS, **{'app.kubernetes.io/managed-by': 'Helm'}))
        self.assertEqual(rm.ensure_namespace(kube, ['kubectl']), 'kept')
        self.assertEqual(kube.verbs(), ['create'])

    def test_chart_namespace_labels_match_the_adopted_namespace(self):
        text = (CHART / 'templates/dependencies-namespace.yaml').read_text()
        for key, value in rm.NAMESPACE_LABELS.items():
            self.assertIn('%s: %s' % (key, value), text)

    def test_admin_secret_is_generated_once_never_applied_and_never_printed(self):
        kube = FakeKubernetes()
        out, err = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            self.assertEqual(rm.ensure_admin_secret(kube, ['kubectl'], UID), 'created')
            self.assertEqual(rm.ensure_admin_secret(kube, ['kubectl'], UID), 'kept')
        self.assertEqual(kube.verbs(), ['create'])
        secret = kube.objects[('secret', rm.NAMESPACE, rm.ADMIN_SECRET)]
        password = secret['stringData']['password']
        self.assertGreaterEqual(len(password), 40)
        self.assertEqual(secret['metadata']['annotations'], {rm.OWNER: UID})
        self.assertNotIn(password, out.getvalue() + err.getvalue())
        create = next(c for c in kube.calls if c[0][1] == 'create')
        self.assertNotIn('apply', create[0])
        # Inspection reads type, owner and key names, never data.
        for argv, _ in kube.calls:
            if argv[1] == 'get':
                self.assertTrue(any(a.startswith('go-template=') for a in argv), argv)
                self.assertNotIn('$v', argv[-1].replace('$k, $v := .', ''))
        foreign = FakeKubernetes({('secret', rm.NAMESPACE, rm.ADMIN_SECRET): {
            'type': 'Opaque', 'metadata': {'annotations': {rm.OWNER: 'other'}}, 'data': {'password': 'x'}}})
        with self.assertRaisesRegex(ValueError, 'Refusing to adopt'):
            rm.ensure_admin_secret(foreign, ['kubectl'], UID)

    def test_settings_mirror_everything_to_the_group(self):
        document = ET.fromstring(rm.settings_xml('http://10.96.12.34:8081/repository/maven-public/'))
        ns = {'s': 'http://maven.apache.org/SETTINGS/1.2.0'}
        mirrors = document.findall('s:mirrors/s:mirror', ns)
        self.assertEqual(len(mirrors), 1)
        self.assertEqual(mirrors[0].find('s:mirrorOf', ns).text, '*')
        self.assertEqual(mirrors[0].find('s:url', ns).text, 'http://10.96.12.34:8081/repository/maven-public/')
        self.assertIsNone(document.find('s:servers', ns))
        with_credential = ET.fromstring(rm.settings_xml('https://a.example/r/', credential=True))
        server = with_credential.find('s:servers/s:server', ns)
        self.assertEqual(server.find('s:id', ns).text, mirrors[0].find('s:id', ns).text)
        self.assertEqual(server.find('s:password', ns).text, '${env.AI_SDLC_REPOSITORY_MANAGER_PASSWORD}')

    def test_in_cluster_contract_publishes_settings_by_cluster_ip(self):
        kube = FakeKubernetes()
        url = rm.service_url(kube, ['kubectl'])
        self.assertEqual(url, 'http://10.96.12.34:8081/repository/maven-public/')
        report = rm.publish_consumer_contract(kube, ['kubectl'], UID, {'mode': 'nexus', 'upstreamCIDRs': []}, url)
        self.assertEqual(report, {'published': True, 'configMap': 'ai-sdlc-ci/ai-sdlc-maven-settings', 'url': url})
        configmap = kube.objects[('configmap', 'ai-sdlc-ci', 'ai-sdlc-maven-settings')]
        self.assertEqual(configmap['data']['url'], url)
        self.assertEqual(configmap['data']['mode'], 'nexus')
        self.assertEqual(set(kube.objects), {('configmap', 'ai-sdlc-ci', 'ai-sdlc-maven-settings')})
        skipped = rm.publish_consumer_contract(FakeKubernetes(namespaces=()), ['kubectl'], UID, {'mode': 'nexus'}, url)
        self.assertEqual(skipped['published'], False)

    def test_external_contract_carries_credential_and_egress_and_is_removed(self):
        kube = FakeKubernetes()
        selection = {'mode': 'external', 'url': 'https://nexus.corp.example:8443/repository/maven-public/', 'port': 8443,
                     'egressCIDRs': ['10.20.0.0/16'], 'credential': {'username': 'reader', 'password': 'fixture-pw'}}
        out = io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(out):
            report = rm.publish_consumer_contract(kube, ['kubectl'], UID, selection, selection['url'])
        self.assertNotIn('fixture-pw', out.getvalue() + json.dumps(report))
        self.assertEqual(report['credentialSecret'], 'ai-sdlc-ci/ai-sdlc-repository-manager-credential')
        secret = kube.objects[('secret', 'ai-sdlc-ci', rm.CREDENTIAL_SECRET)]
        self.assertEqual(secret['stringData'], {'username': 'reader', 'password': 'fixture-pw'})
        self.assertNotIn('apply', next(argv for argv, i in kube.calls if i and '"Secret"' in i))
        policy = kube.objects[('networkpolicy', 'ai-sdlc-ci', rm.EXTERNAL_POLICY)]['spec']
        self.assertEqual(policy['podSelector'], {'matchLabels': {'ai-sdlc.io/ci-egress': 'repository-manager'}})
        self.assertEqual(policy['egress'][1], {'to': [{'ipBlock': {'cidr': '10.20.0.0/16'}}],
                                               'ports': [{'protocol': 'TCP', 'port': 8443}]})
        self.assertIn('<server>', kube.objects[('configmap', 'ai-sdlc-ci', rm.SETTINGS)]['data']['settings.xml'])
        # Republishing without the credential drops the Secret; switching to
        # the in-cluster manager drops the external policy.
        rm.publish_consumer_contract(kube, ['kubectl'], UID, {k: v for k, v in selection.items() if k != 'credential'},
                                     selection['url'])
        self.assertNotIn(('secret', 'ai-sdlc-ci', rm.CREDENTIAL_SECRET), kube.objects)
        rm.publish_consumer_contract(kube, ['kubectl'], UID, {'mode': 'nexus'}, 'http://10.96.12.34:8081/repository/maven-public/')
        self.assertNotIn(('networkpolicy', 'ai-sdlc-ci', rm.EXTERNAL_POLICY), kube.objects)
        default = rm.external_policy({'egressCIDRs': [], 'port': 443}, UID)['spec']['egress'][1]['to'][0]['ipBlock']
        self.assertEqual(default['cidr'], '0.0.0.0/0')
        self.assertIn('10.0.0.0/8', default['except'])
        kube.objects[('secret', rm.NAMESPACE, rm.ADMIN_SECRET)] = {
            'type': 'Opaque', 'metadata': {'annotations': {rm.OWNER: UID}}, 'data': {'password': 'x'}}
        kube.namespaces.add(rm.NAMESPACE)
        self.assertEqual(rm.remove(kube, ['kubectl'], UID),
                         ['ai-sdlc-ci/ai-sdlc-maven-settings', 'ai-sdlc-dependencies/repository-manager-admin'])
        self.assertEqual(kube.objects, {})

    def test_foreign_consumer_objects_are_never_modified(self):
        kube = FakeKubernetes({('configmap', 'ai-sdlc-ci', rm.SETTINGS): {'metadata': {}, 'data': {}}})
        with self.assertRaisesRegex(ValueError, 'without matching installation ownership'):
            rm.publish_consumer_contract(kube, ['kubectl'], UID, {'mode': 'nexus'}, 'http://10.0.0.1:8081/repository/maven-public/')
        self.assertEqual(kube.verbs(), [])

    def test_installer_values_match_the_chart_defaults(self):
        import yaml
        chart = yaml.safe_load((CHART / 'values.yaml').read_text())['repositoryManager']
        self.assertEqual((chart['heapMiB'], chart['directMemoryMiB'], chart['memoryMiB']),
                         (rm.HEAP_MIB, rm.DIRECT_MIB, rm.MEMORY_MIB))
        self.assertIs(chart['enabled'], False)
        self.assertIs(chart['acceptTerms'], False)
        template = (CHART / 'templates/repository-manager.yaml').read_text()
        self.assertIn('limits: {cpu: 200m, memory: %dMi' % rm.SIDECAR_MIB, template)


class LocalInstallTests(unittest.TestCase):
    def test_namespace_and_admin_secret_precede_the_chart(self):
        class ChartApplied(Exception):
            pass
        events = []
        with tempfile.TemporaryDirectory() as directory:
            path = image_lock(directory)
            state = Path(directory) / 'ai-sdlc' / 'rm-fixture'
            def run(command, **kwargs):
                argv = [str(v) for v in command]
                if argv[:3] == ['kind', 'get', 'clusters']:
                    return subprocess.CompletedProcess(argv, 0, '')
                if argv[:3] == ['kind', 'export', 'kubeconfig']:
                    (state / 'kubeconfig').write_text('fixture only\n')
                if 'kube-system' in argv and 'jsonpath={.metadata.uid}' in argv:
                    return subprocess.CompletedProcess(argv, 0, UID)
                if argv[0] == 'helm' and 'upgrade' in argv:
                    last = len(argv) - 1 - argv[::-1].index('-f')
                    events.append(('helm', json.loads(Path(argv[last + 1]).read_text()).get('repositoryManager')))
                    raise ChartApplied()
                return subprocess.CompletedProcess(argv, 0, '')
            def schedulable(run, kubectl):
                events.append('schedule')
                return {}
            def namespace(run, kubectl):
                events.append('namespace')
                return 'created'
            def secret(run, kubectl, uid):
                events.append(('secret', uid))
                return 'created'
            with patch.dict(os.environ, XDG_STATE_HOME=directory), \
                 patch.object(installer, 'tools', return_value={n: n for n in ('helm', 'kind', 'kubectl')}), \
                 patch.object(installer.shutil, 'which', return_value='/fixture/provider'), \
                 patch.object(installer, 'host_prerequisites'), patch.object(installer, 'resource_preflight', return_value=None), patch.object(installer, 'run', side_effect=run), \
                 patch.object(installer.kind_nodes, 'validate_options', return_value=None), \
                 patch.object(installer, 'configure_identities',
                              return_value={'authority': {'policyJSON': json.dumps({'repository': 'os-santiago/ai-sdlc'})}}), \
                 patch.object(rm, 'host_memory', return_value=32 * GIB), \
                 patch.object(rm, 'require_schedulable', side_effect=schedulable), \
                 patch.object(rm, 'ensure_namespace', side_effect=namespace), \
                 patch.object(rm, 'ensure_admin_secret', side_effect=secret), \
                 contextlib.redirect_stderr(io.StringIO()), self.assertRaises(ChartApplied):
                installer.main(['local', '--cluster', 'rm-fixture', '--provider', 'podman', '--images', str(path), *NEXUS])
        self.assertEqual(events[:3], ['schedule', 'namespace', ('secret', UID)])
        self.assertEqual(events[3][0], 'helm')
        self.assertEqual(events[3][1]['enabled'], True)

    def test_previous_selection_is_read_from_the_installation_report(self):
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory)
            self.assertFalse(installer.previous_repository_manager(state))
            (state / 'installation.json').write_text(json.dumps({'repositoryManager': {'mode': 'nexus'}}))
            self.assertTrue(installer.previous_repository_manager(state))
            (state / 'installation.json').write_text(json.dumps({'repositoryManager': {'removed': []}}))
            self.assertFalse(installer.previous_repository_manager(state))
            (state / 'installation.json').write_text('not json')
            self.assertFalse(installer.previous_repository_manager(state))


class FakeNexus:
    """The subset of the Nexus 3.99 REST API the provisioner uses, with the
    first-boot state: a generated admin password, terms not accepted, no blob
    store or repositories, anonymous holding nx-anonymous."""
    def __init__(self, initial='first-boot-pw', eula=True):
        self.password = initial
        self.eula = {'accepted': False, 'disclaimer': 'Use of Sonatype Nexus Repository - Community Edition...'} if eula else None
        self.telemetry = {'acknowledgement': False} if eula else None
        self.blobstores, self.repos, self.roles = [], {}, {}
        self.anonymous_user = {'userId': 'anonymous', 'firstName': 'Anonymous', 'lastName': 'User',
                               'emailAddress': 'anonymous@example.org', 'source': 'default', 'status': 'active',
                               'readOnly': False, 'roles': ['nx-anonymous'], 'externalRoles': []}
        self.anonymous = {'enabled': False, 'userId': 'anonymous', 'realmName': 'NexusAuthorizingRealm'}
        self.writable = True
        self.calls, self.headers = [], []

    def writes(self):
        return [(m, p) for m, p in self.calls if m != 'GET']

    def __call__(self, method, url, headers, data):
        path = url.split('/service/rest/v1', 1)[1]
        self.calls.append((method, path))
        self.headers.append(headers)
        body = None
        if data is not None:
            body = data.decode() if headers.get('Content-Type') == 'text/plain' else json.loads(data)
        if path == '/status/writable':
            return (200 if self.writable else 503), b''
        auth = headers.get('Authorization', '')
        if not auth.startswith('Basic ') or base64.b64decode(auth[6:]).decode() != 'admin:' + self.password:
            return 401, b''
        reply = lambda value, status=200: (status, json.dumps(value).encode())
        if path == '/security/users?userId=admin':
            return reply([{'userId': 'admin'}])
        if path == '/security/users/admin/change-password' and method == 'PUT':
            self.password = body
            return 204, b''
        if path in ('/system/eula', '/system/mandatory-telemetry-acknowledgement'):
            current = self.eula if path == '/system/eula' else self.telemetry
            if current is None:
                return 404, b''
            if method == 'GET':
                return reply(current)
            if path == '/system/eula' and body != {'accepted': True, 'disclaimer': self.eula['disclaimer']}:
                return 500, b''
            current.update(body)
            return 204, b''
        if path == '/blobstores':
            return reply(self.blobstores)
        if path == '/blobstores/file' and method == 'POST':
            self.blobstores.append({'name': body['name'], 'type': 'File'})
            return 204, b''
        for kind in ('proxy', 'group'):
            prefix = '/repositories/maven/' + kind
            if path == prefix and method == 'POST':
                self.repos[(kind, body['name'])] = dict(body, format='maven2', type=kind, url='http://x/' + body['name'])
                return 201, b''
            if path.startswith(prefix + '/'):
                key = (kind, path[len(prefix) + 1:])
                if method == 'GET':
                    return reply(self.repos[key]) if key in self.repos else (404, b'')
                self.repos[key] = dict(body, format='maven2', type=kind)
                return 204, b''
        if path == '/security/roles' and method == 'POST':
            self.roles[body['id']] = dict(body, source='default')
            return 200, b''
        if path.startswith('/security/roles/'):
            name = path.rsplit('/', 1)[1]
            if method == 'GET':
                return reply(self.roles[name]) if name in self.roles else (404, b'')
            self.roles[name] = dict(body, source='default')
            return 204, b''
        if path == '/security/users?userId=anonymous':
            return reply([self.anonymous_user])
        if path == '/security/users/anonymous' and method == 'PUT':
            self.anonymous_user = body
            return 204, b''
        if path == '/security/anonymous':
            if method == 'GET':
                return reply(self.anonymous)
            self.anonymous = body
            return reply(body)
        raise AssertionError((method, path))


CONFIG = {'upstreamURL': 'https://repo.maven.apache.org/maven2/', 'contentMaxAgeMinutes': -1,
          'metadataMaxAgeMinutes': 60, 'negativeCacheMinutes': 10, 'acceptTerms': True}


class ProvisionTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.initial = Path(self.tmp.name) / 'admin.password'
        self.initial.write_text('first-boot-pw')

    def test_first_pass_configures_everything_and_a_second_pass_writes_nothing(self):
        nexus = FakeNexus()
        api = provision.Nexus('http://127.0.0.1:8081', nexus)
        report = provision.provision(api, CONFIG, 'target-pw', self.initial)
        self.assertEqual(report, {'admin': 'replaced', 'terms': ['eula', 'telemetry'], 'blobStoreCreated': True,
                                  'maven-central': 'created', 'maven-public': 'created',
                                  'access': ['role-created', 'anonymous-roles', 'anonymous-access']})
        self.assertEqual(nexus.password, 'target-pw')
        change = nexus.calls.index(('PUT', '/security/users/admin/change-password'))
        self.assertEqual(nexus.headers[change]['Content-Type'], 'text/plain')
        proxy = nexus.repos[('proxy', 'maven-central')]
        self.assertEqual(proxy['maven']['versionPolicy'], 'RELEASE')
        self.assertEqual(proxy['maven']['layoutPolicy'], 'STRICT')
        self.assertEqual(proxy['proxy'], {'remoteUrl': 'https://repo.maven.apache.org/maven2/', 'contentMaxAge': -1,
                                          'metadataMaxAge': 60})
        self.assertEqual(proxy['negativeCache'], {'enabled': True, 'timeToLive': 10})
        self.assertEqual(nexus.repos[('group', 'maven-public')]['group'], {'memberNames': ['maven-central']})
        self.assertEqual(nexus.roles['ai-sdlc-consumer']['privileges'],
                         ['nx-repository-view-maven2-maven-public-browse', 'nx-repository-view-maven2-maven-public-read'])
        self.assertEqual(nexus.anonymous_user['roles'], ['ai-sdlc-consumer'])
        self.assertEqual(nexus.anonymous['enabled'], True)
        self.assertTrue(all('nx-admin' not in p and 'edit' not in p and 'add' not in p and 'delete' not in p
                            for p in nexus.roles['ai-sdlc-consumer']['privileges']))
        nexus.calls.clear()
        again = provision.provision(provision.Nexus('http://127.0.0.1:8081', nexus), CONFIG, 'target-pw', self.initial)
        self.assertEqual(again, {'admin': 'unchanged', 'terms': [], 'blobStoreCreated': False,
                                 'maven-central': 'unchanged', 'maven-public': 'unchanged', 'access': []})
        self.assertEqual(nexus.writes(), [])

    def test_drift_is_corrected_with_the_desired_configuration(self):
        nexus = FakeNexus()
        provision.provision(provision.Nexus('http://x', nexus), CONFIG, 'target-pw', self.initial)
        nexus.repos[('proxy', 'maven-central')]['maven']['versionPolicy'] = 'MIXED'
        nexus.anonymous_user['roles'] = ['nx-anonymous', 'nx-admin']
        nexus.roles['ai-sdlc-consumer']['privileges'].append('nx-repository-admin-*-*-*')
        nexus.calls.clear()
        report = provision.provision(provision.Nexus('http://x', nexus), dict(CONFIG, metadataMaxAgeMinutes=30),
                                     'target-pw', self.initial)
        self.assertEqual(report['maven-central'], 'updated')
        self.assertEqual(report['access'], ['role-updated', 'anonymous-roles'])
        self.assertEqual(nexus.repos[('proxy', 'maven-central')]['maven']['versionPolicy'], 'RELEASE')
        self.assertEqual(nexus.repos[('proxy', 'maven-central')]['proxy']['metadataMaxAge'], 30)
        self.assertEqual(nexus.anonymous_user['roles'], ['ai-sdlc-consumer'])

    def test_terms_are_never_accepted_without_the_operator(self):
        nexus = FakeNexus()
        with self.assertRaisesRegex(provision.ProvisionError, 'accept-terms'):
            provision.provision(provision.Nexus('http://x', nexus), dict(CONFIG, acceptTerms=False), 'target-pw',
                                self.initial)
        self.assertNotIn(('POST', '/system/eula'), nexus.calls)
        nexus.eula['accepted'] = True
        with self.assertRaisesRegex(provision.ProvisionError, 'telemetry'):
            provision.provision(provision.Nexus('http://x', nexus), dict(CONFIG, acceptTerms=False), 'target-pw',
                                self.initial)
        self.assertNotIn(('POST', '/system/mandatory-telemetry-acknowledgement'), nexus.calls)
        # Another edition without the endpoints needs nothing.
        other = FakeNexus(eula=False)
        report = provision.provision(provision.Nexus('http://x', other), dict(CONFIG, acceptTerms=False), 'target-pw',
                                     self.initial)
        self.assertEqual(report['terms'], [])

    def test_a_lost_secret_fails_clearly_without_quoting_any_password(self):
        nexus = FakeNexus(initial='current-pw-SENTINEL')
        self.initial.unlink()
        with self.assertRaises(provision.ProvisionError) as caught:
            provision.provision(provision.Nexus('http://x', nexus), CONFIG, 'other-pw-SENTINEL', self.initial)
        self.assertIn('repository-manager-data', str(caught.exception))
        self.assertNotIn('SENTINEL', str(caught.exception))
        self.initial.write_text('stale-SENTINEL')
        with self.assertRaises(provision.ProvisionError) as caught:
            provision.provision(provision.Nexus('http://x', nexus), CONFIG, 'other-pw-SENTINEL', self.initial)
        self.assertNotIn('SENTINEL', str(caught.exception))
        self.assertEqual(nexus.writes(), [])

    def test_http_errors_name_the_step_only(self):
        def transport(method, url, headers, data):
            return 500, b'{"echo": "secret-SENTINEL"}'
        with self.assertRaises(provision.ProvisionError) as caught:
            provision.Nexus('http://x', transport).call('GET', '/blobstores', password='pw-SENTINEL')
        self.assertEqual(str(caught.exception), 'GET /blobstores returned HTTP 500')

    def test_main_marks_readiness_after_a_complete_pass_and_never_prints_passwords(self):
        directory = Path(self.tmp.name)
        (directory / 'config.json').write_text(json.dumps(CONFIG))
        (directory / 'password').write_text('target-pw-SENTINEL\n')
        environ = {'PROVISION_CONFIG': str(directory / 'config.json'), 'ADMIN_PASSWORD_FILE': str(directory / 'password'),
                   'INITIAL_PASSWORD_FILE': str(self.initial), 'READY_FILE': str(directory / 'ready')}
        nexus = FakeNexus(initial='first-boot-pw')
        out, err = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            provision.main(environ, transport=nexus, sleep=lambda s: None, passes=2)
        self.assertTrue((directory / 'ready').exists())
        self.assertEqual(nexus.password, 'target-pw-SENTINEL')
        self.assertNotIn('SENTINEL', out.getvalue() + err.getvalue())
        self.assertNotIn('first-boot-pw', out.getvalue() + err.getvalue())
        self.assertEqual(len(out.getvalue().splitlines()), 2)
        # A failing pass keeps no new marker and reports the step.
        (directory / 'ready').unlink()
        (directory / 'password').unlink()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            provision.main(environ, transport=FakeNexus(), sleep=lambda s: None, passes=1)
        self.assertFalse((directory / 'ready').exists())
        self.assertIn('not mounted', err.getvalue())

    def test_wait_for_writable_status_is_bounded(self):
        nexus = FakeNexus()
        nexus.writable = False
        clock = iter(range(0, 10000, 100))
        with self.assertRaisesRegex(provision.ProvisionError, 'did not become writable'):
            provision.wait_writable(provision.Nexus('http://x', nexus), 500, sleep=lambda s: None,
                                    clock=lambda: next(clock))
        self.assertTrue(all('Authorization' not in h for h in nexus.headers))

    def test_configuration_is_strict(self):
        directory = Path(self.tmp.name)
        for bad in (dict(CONFIG, extra=1), dict(CONFIG, upstreamURL='http://repo/'), dict(CONFIG, acceptTerms='yes'),
                    dict(CONFIG, contentMaxAgeMinutes=-2), {k: v for k, v in CONFIG.items() if k != 'acceptTerms'}):
            (directory / 'c.json').write_text(json.dumps(bad))
            with self.subTest(bad=bad), self.assertRaises(provision.ProvisionError):
                provision.load_config(directory / 'c.json')


if __name__ == '__main__':
    unittest.main()
