"""Delivery registry selection (tools/delivery_registry.py, installer
--delivery-registry, chart delivery.registryMode;
docs/operations/openshift.md#delivery-registry)."""
import ast
import contextlib
import copy
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import delivery_registry as registry
import install

try:
    import yaml
except ImportError:  # tools/quality-requirements.txt installs it
    yaml = None

ROOT = install.ROOT
CHART = ROOT / 'runtime/k8s/deploy/helm/ai-sdlc-k8s-runtime'
LOCAL = ROOT / 'runtime/k8s/deploy/local/values.yaml'
CATALOG = ROOT / 'runtime/k8s/deploy/tekton-ci/ci'
EXAMPLE = ROOT / 'examples/quarkus-super-heroes-rest-villains.project.json'
REPOSITORY = 'os-santiago/quarkus-super-heroes'
SCOPE = ['--profile', 'verification', '--repository', REPOSITORY, '--independent-review', '--publication', '--merge']
NAMESPACE = 'ai-sdlc-production'
INTERNAL = 'image-registry.openshift-image-registry.svc:5000/' + NAMESPACE
EXTERNAL = 'registry.example.net:8443/delivery'
DIGEST = 'sha256:' + 'f' * 64


def helm():
    return os.environ.get('AI_SDLC_TEST_HELM') or shutil.which('helm')


def external(**overrides):
    options = dict(host=EXTERNAL, push_secret='delivery-push', egress_cidrs=['203.0.113.0/24'])
    options.update(overrides)
    return registry.select('external', **options)


def internal():
    return registry.select('internal', platform='openshift', namespace=NAMESPACE)


def catalog_items():
    return [d for name in ('task-oci-image-append.yaml', 'network-policy.yaml')
            for d in yaml.safe_load_all((CATALOG / name).read_text()) if d]


class SelectionTests(unittest.TestCase):
    def test_default_is_the_zot_registry_unchanged(self):
        self.assertEqual(registry.select(), registry.select('zot'))
        zot = registry.select()
        self.assertEqual(zot['registry'], 'registry.ai-sdlc-delivery.svc.cluster.local:5000')
        self.assertEqual(zot['tls'], 'plain-http')
        self.assertEqual(zot['push'], {'secret': 'ai-sdlc-registry-push'})
        # The pins other modules keep agree with the selection.
        import project_install
        import tekton_ci_run
        self.assertEqual(zot['registry'], project_install.DELIVERY_REGISTRY)
        self.assertEqual(zot['registry'], tekton_ci_run.DELIVERY_REGISTRY)
        self.assertEqual(registry.chart_values(zot), {})
        self.assertEqual(registry.role_bindings(zot, NAMESPACE), [])
        self.assertIsNone(registry.network_policy(zot))

    def test_internal_is_the_openshift_registry_of_the_delivery_namespace(self):
        selection = internal()
        self.assertEqual(selection['registry'], INTERNAL)
        self.assertEqual(selection['tls'], 'service-ca')
        self.assertEqual(selection['push'], {'serviceAccount': 'ai-sdlc-ci/ai-sdlc-ci-runner', 'clusterRole': 'system:image-builder'})
        self.assertEqual(registry.select('internal', platform='openshift', namespace='team-prod')['registry'],
                         'image-registry.openshift-image-registry.svc:5000/team-prod')
        self.assertEqual(registry.chart_values(selection), {'registryMode': 'internal', 'registry': INTERNAL})
        with self.assertRaisesRegex(ValueError, 'requires --platform openshift'):
            registry.select('internal', platform='kind')
        with self.assertRaisesRegex(ValueError, 'require --delivery-registry external'):
            registry.select('internal', platform='openshift', push_secret='x')

    def test_external_references_the_operator_secret_by_name(self):
        selection = external()
        self.assertEqual((selection['registry'], selection['host'], selection['tls']), (EXTERNAL, 'registry.example.net:8443', 'verified'))
        self.assertEqual(selection['push'], {'secret': 'delivery-push', 'namespace': 'ai-sdlc-ci'})
        self.assertEqual(registry.chart_values(selection), {
            'registryMode': 'external', 'registry': EXTERNAL, 'registryPushSecret': 'delivery-push',
            'registryInsecure': False, 'registryEgressCIDRs': ['203.0.113.0/24']})
        self.assertEqual(external(insecure=True)['tls'], 'insecure')
        self.assertEqual(registry.port(external(host='quay.io/acme')), 443)
        self.assertEqual(registry.port(selection), 8443)
        for bad, message in (({'host': None}, 'requires --delivery-registry-host'),
                             ({'host': 'https://quay.io/acme'}, 'host'),
                             ({'host': 'quay.io/acme:tag'}, 'host'),
                             ({'host': 'Quay.io/acme'}, 'host'),
                             ({'host': 'quay.io:0/acme'}, 'host'),
                             ({'host': 'quay.io:70000/acme'}, 'host'),
                             ({'host': 'quay.io/acme@sha256:' + 'a' * 64}, 'host'),
                             ({'host': 'registry.ai-sdlc-delivery.svc.cluster.local:5000'}, 'must not name'),
                             ({'host': 'image-registry.openshift-image-registry.svc:5000/x'}, 'must not name'),
                             ({'push_secret': None}, 'push-secret'),
                             ({'push_secret': 'Bad_Name'}, 'push-secret'),
                             ({'push_secret': 'ai-sdlc-registry-push'}, 'must not be'),
                             ({'egress_cidrs': None}, 'egress-cidr'),
                             ({'egress_cidrs': ['0.0.0.0/0']}, 'egress-cidr'),
                             ({'egress_cidrs': ['10.0.0.1/8']}, 'egress-cidr'),
                             ({'egress_cidrs': ['fd00::/8']}, 'egress-cidr'),
                             ({'insecure': 'yes'}, 'switch')):
            with self.subTest(bad=bad), self.assertRaisesRegex(ValueError, message):
                external(**bad)

    def test_options_of_another_mode_and_unknown_modes_are_refused(self):
        for options in ({'host': 'quay.io/acme'}, {'push_secret': 'x'}, {'insecure': True}, {'egress_cidrs': ['203.0.113.0/24']}):
            with self.subTest(options=options), self.assertRaisesRegex(ValueError, 'require --delivery-registry external'):
                registry.select('zot', **options)
        with self.assertRaisesRegex(ValueError, 'one of zot, internal, external'):
            registry.select('quay')

    def test_image_references_follow_the_mode(self):
        self.assertEqual(registry.image_reference(registry.select(), 'rest-villains', DIGEST),
                         'registry.ai-sdlc-delivery.svc.cluster.local:5000/rest-villains@' + DIGEST)
        self.assertEqual(registry.image_reference(internal(), 'rest-villains', DIGEST), INTERNAL + '/rest-villains@' + DIGEST)
        self.assertEqual(registry.image_reference(external(), 'rest-villains', DIGEST), EXTERNAL + '/rest-villains@' + DIGEST)
        with self.assertRaises(ValueError):
            registry.image_reference(internal(), 'rest-villains', 'latest')

    def test_rolebindings_exist_only_for_the_internal_registry(self):
        builder, puller = registry.role_bindings(internal(), NAMESPACE)
        self.assertEqual((builder['metadata'], builder['roleRef']['name'], builder['subjects']),
                         ({'name': 'ai-sdlc-delivery-image-builder', 'namespace': NAMESPACE}, 'system:image-builder',
                          [{'kind': 'ServiceAccount', 'name': 'ai-sdlc-ci-runner', 'namespace': 'ai-sdlc-ci'}]))
        self.assertEqual((puller['metadata']['namespace'], puller['roleRef']['name']), (NAMESPACE, 'system:image-puller'))
        self.assertEqual(puller['subjects'][0], {'apiGroup': 'rbac.authorization.k8s.io', 'kind': 'Group',
                                                 'name': 'system:serviceaccounts:' + NAMESPACE})
        # Bindings to the namespace-scoped use of reviewed cluster roles; no
        # ClusterRoleBinding and nothing bound to another namespace.
        self.assertEqual({b['kind'] for b in (builder, puller)}, {'RoleBinding'})
        self.assertEqual(registry.role_bindings(external(), NAMESPACE), [])

    def test_no_credential_is_ever_read(self):
        # The module takes and returns names only: no process, file, network
        # or environment access at all.
        tree = ast.parse(Path(registry.__file__).read_text())
        imports = {a.name for n in ast.walk(tree) if isinstance(n, (ast.Import, ast.ImportFrom))
                   for a in (n.names if isinstance(n, ast.Import) else [ast.alias(n.module)])}
        self.assertEqual(imports, {'copy', 'hashlib', 'ipaddress', 'json', 're'})
        calls = {n.func.id for n in ast.walk(tree) if isinstance(n, ast.Call) and isinstance(n.func, ast.Name)}
        self.assertFalse(calls & {'open', 'exec', 'eval', '__import__'})
        summary = json.dumps(registry.summary(external()))
        self.assertIn('delivery-push', summary)
        self.assertNotIn('dockerconfigjson', summary.replace('"', ''))


@unittest.skipIf(yaml is None, 'PyYAML is installed by tools/quality-requirements.txt')
class PushTaskTests(unittest.TestCase):
    def task(self, items):
        [task] = [i for i in items if i['kind'] == 'Task' and i['metadata']['name'] == 'oci-image-append']
        return task

    def test_zot_keeps_the_committed_catalog(self):
        items = catalog_items()
        before = copy.deepcopy(items)
        self.assertIs(registry.catalog(items, registry.select()), items)
        self.assertIs(registry.push_task(items, registry.select()), items)
        self.assertEqual(items, before)

    def test_internal_pushes_with_the_injected_dockercfg_over_service_ca_tls(self):
        items = catalog_items()
        before = copy.deepcopy(items)
        applied = registry.catalog(items, internal())
        self.assertEqual(items, before, 'the input is not modified')
        spec = self.task(applied)['spec']
        # No Secret is mounted: OpenShift injects the runner's dockercfg and
        # Tekton's credential initialization writes it.
        self.assertFalse([v for v in spec['volumes'] if 'secret' in v])
        self.assertIn({'name': 'registry-ca', 'configMap': {'name': 'openshift-service-ca.crt', 'defaultMode': 0o444,
                                                            'items': [{'key': 'service-ca.crt', 'path': 'ca.crt'}]}}, spec['volumes'])
        push = next(s for s in spec['steps'] if s['name'] == 'push')
        env = {e['name']: e['value'] for e in push['env']}
        self.assertEqual(env['DOCKER_CONFIG'], '$(credentials.path)/.docker')
        self.assertEqual(env['SSL_CERT_FILE'], '/etc/ai-sdlc/registry-ca/ca.crt')
        self.assertNotIn('--insecure', push['script'])
        self.assertIn('host=' + INTERNAL + '\n', push['script'])
        self.assertNotIn('REGISTRY_ADDRESS', push['script'])
        layer = next(s for s in spec['steps'] if s['name'] == 'layer')['script']
        self.assertIn("registry='image\\-registry\\.openshift\\-image\\-registry\\.svc:5000/ai\\-sdlc\\-production'", layer)
        self.assertIn('[ "$REGISTRY_ADDRESS" = \'image-registry.openshift-image-registry.svc:5000\' ]', layer)
        self.assertNotIn('ai-sdlc-delivery', json.dumps([spec['steps'], spec['volumes']]))
        [policy] = [i for i in applied if i['kind'] == 'NetworkPolicy' and i['metadata']['name'] == 'ai-sdlc-ci-registry']
        self.assertEqual(policy['spec']['egress'][1], {
            'to': [{'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'openshift-image-registry'}},
                    'podSelector': {'matchLabels': {'docker-registry': 'default'}}}],
            'ports': [{'protocol': 'TCP', 'port': 5000}]})
        self.assertEqual(policy['spec']['egress'][0]['ports'], [{'protocol': 'UDP', 'port': 5353}, {'protocol': 'TCP', 'port': 5353}])
        self.assertEqual(registry.tekton_params(internal()), [{'name': 'registry-address',
                                                                'value': 'image-registry.openshift-image-registry.svc:5000'}])

    def test_external_mounts_the_operator_secret_by_name(self):
        applied = registry.catalog(catalog_items(), external(), openshift=False)
        spec = self.task(applied)['spec']
        [auth] = [v for v in spec['volumes'] if 'secret' in v]
        self.assertEqual(auth['secret']['secretName'], 'delivery-push')
        push = next(s for s in spec['steps'] if s['name'] == 'push')
        self.assertNotIn('--insecure', push['script'])
        self.assertEqual({e['name']: e['value'] for e in push['env']}['DOCKER_CONFIG'], '/registry-auth')
        [policy] = [i for i in applied if i['kind'] == 'NetworkPolicy' and i['metadata']['name'] == 'ai-sdlc-ci-registry']
        self.assertEqual(policy['spec']['egress'], [
            {'to': [{'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'kube-system'}}}],
             'ports': [{'protocol': 'UDP', 'port': 53}, {'protocol': 'TCP', 'port': 53}]},
            {'to': [{'ipBlock': {'cidr': '203.0.113.0/24'}}], 'ports': [{'protocol': 'TCP', 'port': 8443}]}])
        # Plain HTTP only when the operator asks for it explicitly.
        insecure = self.task(registry.push_task(catalog_items(), external(insecure=True)))['spec']
        self.assertEqual(next(s for s in insecure['steps'] if s['name'] == 'push')['script'].count('crane --insecure '), 3)

    def test_an_unreviewed_task_is_refused(self):
        items = catalog_items()
        task = self.task(items)
        task['spec']['steps'][1]['script'] = task['spec']['steps'][1]['script'].replace('host=registry', 'host=other')
        with self.assertRaisesRegex(ValueError, 'not the reviewed push Task'):
            registry.push_task(items, internal())
        with self.assertRaisesRegex(ValueError, 'exactly one'):
            registry.push_task([], internal())


class InstallerTests(unittest.TestCase):
    def manifest(self, directory, prefix):
        manifest = json.loads(EXAMPLE.read_text())
        manifest['delivery'] = dict(manifest['delivery'], registry=prefix, baseImage=prefix + '/superheroes-jvm-base@' + DIGEST)
        path = Path(directory) / 'manifest.json'
        path.write_text(json.dumps(manifest))
        return path

    def plan(self, *options, manifest=EXAMPLE):
        rendered, output = [], io.StringIO()
        def run(command, **kwargs):
            argv = [str(v) for v in command]
            self.assertEqual(argv[1], 'template')
            values = [json.loads(Path(argv[i + 1]).read_text()) for i, arg in enumerate(argv)
                      if arg == '-f' and argv[i + 1].endswith('.json') and 'images' not in argv[i + 1] and '/profiles/' not in argv[i + 1]]
            result = subprocess.run([helm()] + argv[1:], capture_output=True, text=True) if helm() else None
            if result is not None:
                self.assertEqual(result.returncode, 0, result.stderr)
            rendered.append((values[-1], result.stdout if result else None))
            return result
        with patch.object(install, 'tools', return_value={'helm': 'helm'}), patch.object(install, 'run', side_effect=run), \
             contextlib.redirect_stdout(output), contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(install.main(['plan', *SCOPE, '--tekton-ci', '--project-manifest', str(manifest), '--delivery', *options]), 0)
        [(values, stdout)] = rendered
        return values, stdout, json.loads(output.getvalue())

    def test_explicit_zot_plans_exactly_as_the_default(self):
        values, stdout, plan = self.plan()
        explicit = self.plan('--delivery-registry', 'zot')
        self.assertEqual((values, stdout, plan), explicit)
        self.assertEqual(values['delivery'], {'enabled': True, 'apiServerCIDRs': ['192.0.2.1/32']})
        self.assertEqual(plan['deliveryStation'], {'enabled': True, 'namespace': NAMESPACE})

    def test_external_plan_renders_its_values_and_reports_names_only(self):
        with tempfile.TemporaryDirectory() as directory:
            manifest = self.manifest(directory, EXTERNAL)
            values, stdout, plan = self.plan('--delivery-registry', 'external', '--delivery-registry-host', EXTERNAL,
                                             '--delivery-registry-push-secret', 'delivery-push',
                                             '--delivery-registry-egress-cidr', '203.0.113.0/24', manifest=manifest)
        self.assertEqual(values['delivery'], {'enabled': True, 'apiServerCIDRs': ['192.0.2.1/32'], 'registryMode': 'external',
                                              'registry': EXTERNAL, 'registryPushSecret': 'delivery-push', 'registryInsecure': False,
                                              'registryEgressCIDRs': ['203.0.113.0/24']})
        self.assertEqual(plan['deliveryStation']['registry'], {
            'mode': 'external', 'registry': EXTERNAL, 'tls': 'verified', 'push': {'secret': 'delivery-push', 'namespace': 'ai-sdlc-ci'},
            'egressCIDRs': ['203.0.113.0/24']})
        if stdout is not None:
            self.assertIn(EXTERNAL + "/' + {", stdout.replace('"', "'"))

    def test_options_are_refused_before_any_tool(self):
        full = ['plan', *SCOPE, '--tekton-ci', '--project-manifest', str(EXAMPLE)]
        with tempfile.TemporaryDirectory() as directory:
            manifest = self.manifest(directory, EXTERNAL)
            ext = ['--delivery-registry', 'external', '--delivery-registry-host', EXTERNAL, '--delivery-registry-push-secret', 'p',
                   '--delivery-registry-egress-cidr', '203.0.113.0/24']
            cases = [
                (full + ['--delivery-registry', 'zot'], 'require --delivery'),
                (full + ['--delivery-registry-push-secret', 'p'], 'require --delivery'),
                (full + ['--delivery', '--delivery-registry', 'internal'], 'requires --platform openshift'),
                (full + ['--delivery', '--delivery-registry', 'external'], 'requires --delivery-registry-host'),
                (full + ['--delivery', '--delivery-registry-host', EXTERNAL], 'require --delivery-registry external'),
                # The manifest must name the selected registry.
                (full + ['--delivery'] + ext, r'pinned delivery registry \(registry.example.net:8443/delivery\)'),
                (['plan', *SCOPE, '--tekton-ci', '--project-manifest', str(manifest), '--delivery'],
                 r'pinned delivery registry \(registry.ai-sdlc-delivery'),
                # Until the controller reads it, a non-zot registry is plan only.
                (['local', *SCOPE, '--github-auth', 'gh-cli', '--tekton-ci', '--project-manifest', str(manifest), '--delivery'] + ext, 'plan only'),
            ]
            with patch.object(install, 'tools') as tools, patch.object(install, 'run') as run:
                for argv, message in cases:
                    with self.subTest(argv=argv), self.assertRaisesRegex(ValueError, message):
                        install.main(argv)
                tools.assert_not_called()
                run.assert_not_called()


@unittest.skipIf(helm() is None or yaml is None, 'needs helm (AI_SDLC_TEST_HELM) and PyYAML')
class ChartTests(unittest.TestCase):
    SECTION = {'namespace': NAMESPACE, 'rolloutSeconds': 300, 'smokeSeconds': 120,
               'modules': [{'name': 'rest-villains', 'paths': ['rest-villains/**'], 'deployment': 'rest-villains',
                            'container': 'rest-villains', 'port': 8084, 'smoke': ['/q/health/ready']}]}
    # The registry surfaces of a zot render as of 1bb1cc8c (before
    # registryMode existed); the full documents must not change either
    # (test_explicit_zot_renders_byte_identically).
    ZOT_GOLDEN = {
        'env': [{'name': 'AI_SDLC_DELIVERY_REGISTRY', 'value': 'registry.ai-sdlc-delivery.svc.cluster.local:5000'}],
        'registryAddress': "variables.pipeline != 'ai-sdlc-maven-image' || variables.params.exists(p, p.name == 'registry-address' &&\n"
                           "  string(p.value).matches('^(25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])([.](25[0-5]|2[0-4][0-9]|1[0-9]{2}|"
                           "[1-9]?[0-9])){3}:5000$'))",
        'egress': {'to': [{'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'ai-sdlc-delivery'}},
                           'podSelector': {'matchLabels': {'app.kubernetes.io/component': 'delivery-registry'}}}],
                   'ports': [{'protocol': 'TCP', 'port': 5000}]},
        'prefix': "'registry.ai-sdlc-delivery.svc.cluster.local:5000/'",
        'documents': [('Deployment', 'ai-sdlc-runtime', 'ai-sdlc-delivery-controller'),
                      ('NetworkPolicy', 'ai-sdlc-runtime', 'ai-sdlc-delivery-controller'),
                      ('Role', 'ai-sdlc-ci', 'ai-sdlc-delivery-controller'),
                      ('Role', 'ai-sdlc-production', 'ai-sdlc-delivery-controller'),
                      ('RoleBinding', 'ai-sdlc-ci', 'ai-sdlc-delivery-controller'),
                      ('RoleBinding', 'ai-sdlc-production', 'ai-sdlc-delivery-controller'),
                      ('ServiceAccount', 'ai-sdlc-runtime', 'ai-sdlc-delivery-controller'),
                      ('ValidatingAdmissionPolicy', None, 'ai-sdlc-delivery-controller-deployments'),
                      ('ValidatingAdmissionPolicy', None, 'ai-sdlc-delivery-controller-pipelineruns'),
                      ('ValidatingAdmissionPolicyBinding', None, 'ai-sdlc-delivery-controller-deployments'),
                      ('ValidatingAdmissionPolicyBinding', None, 'ai-sdlc-delivery-controller-pipelineruns')],
    }

    def values(self, delivery, prefix='registry.ai-sdlc-delivery.svc.cluster.local:5000', openshift=False):
        section = dict(self.SECTION, registry=prefix, baseImage=prefix + '/superheroes-jvm-base@' + DIGEST)
        manifest_json = json.dumps({'version': 'ai-sdlc.project/v1', 'repository': 'example/service', 'delivery': section},
                                   separators=(',', ':'))
        import hashlib
        policy = {'repository': 'example/service', 'projectSHA256': hashlib.sha256(manifest_json.encode()).hexdigest(),
                  'environment': NAMESPACE}
        result = {'runtime': {'mode': 'verification'}, 'verifier': {'digest': 'sha256:' + 'a' * 64},
                  'review': {'enabled': True, 'configJSON': '{}'}, 'publication': {'enabled': True},
                  'merge': {'enabled': True, 'configJSON': '{}'}, 'candidate': {'apiServerCIDRs': ['10.96.0.1/32']},
                  'project': {'manifestJSON': manifest_json}, 'authority': {'policyJSON': json.dumps(policy)},
                  'delivery': dict({'enabled': True, 'digest': DIGEST}, **delivery)}
        if openshift:
            result['openshift'] = {'enabled': True}
        return result

    def render(self, values):
        with tempfile.NamedTemporaryFile('w', suffix='.json') as file:
            json.dump(values, file)
            file.flush()
            return subprocess.run([helm(), 'template', 'ai-sdlc', str(CHART), '--namespace', 'ai-sdlc-runtime', '-f', str(LOCAL),
                                   '-f', file.name], capture_output=True, text=True)

    def documents(self, values):
        rendered = self.render(values)
        self.assertEqual(rendered.returncode, 0, rendered.stderr)
        return [d for d in yaml.safe_load_all(rendered.stdout) if d]

    def surfaces(self, docs):
        delivery = [d for d in docs if 'delivery' in d['metadata']['name']]
        controller = next(d for d in delivery if d['kind'] == 'Deployment')['spec']['template']['spec']['containers'][0]
        pipelineruns = next(d for d in delivery if d['metadata']['name'] == 'ai-sdlc-delivery-controller-pipelineruns'
                            and d['kind'] == 'ValidatingAdmissionPolicy')
        deployments = next(d for d in delivery if d['metadata']['name'] == 'ai-sdlc-delivery-controller-deployments'
                           and d['kind'] == 'ValidatingAdmissionPolicy')
        policy = next(d for d in delivery if d['kind'] == 'NetworkPolicy')
        prefixes = {e['expression'].split('.startsWith(', 1)[1].split(' + ', 1)[0]
                    for e in deployments['spec']['validations'] if '.startsWith(' in e['expression']}
        return {'env': [e for e in controller['env'] if e['name'].startswith('AI_SDLC_DELIVERY_REGISTRY')],
                'registryAddress': next(v['expression'] for v in pipelineruns['spec']['validations'] if 'registry-address' in v['expression']),
                'egress': policy['spec']['egress'][-2],
                'prefix': prefixes.pop() if len(prefixes) == 1 else prefixes,
                'documents': sorted((d['kind'], d['metadata'].get('namespace'), d['metadata']['name']) for d in delivery)}

    def test_explicit_zot_renders_byte_identically(self):
        for openshift in (False, True):
            default = self.render(self.values({}, openshift=openshift))
            self.assertEqual(default.returncode, 0, default.stderr)
            for explicit in ({'registryMode': 'zot'}, {'registryMode': 'zot', 'registryPushSecret': '', 'registryInsecure': False,
                                                       'registryEgressCIDRs': []}):
                with self.subTest(openshift=openshift, explicit=explicit):
                    rendered = self.render(self.values(explicit, openshift=openshift))
                    self.assertEqual(rendered.returncode, 0, rendered.stderr)
                    self.assertEqual(rendered.stdout, default.stdout)
        self.assertEqual(self.surfaces(self.documents(self.values({}))), self.ZOT_GOLDEN)

    def test_internal_renders_its_rolebindings_references_and_egress(self):
        selection = internal()
        docs = self.documents(self.values(registry.chart_values(selection), prefix=INTERNAL, openshift=True))
        surfaces = self.surfaces(docs)
        self.assertEqual(surfaces['prefix'], "'" + INTERNAL + "/'")
        self.assertEqual(surfaces['env'], [{'name': 'AI_SDLC_DELIVERY_REGISTRY', 'value': INTERNAL},
                                           {'name': 'AI_SDLC_DELIVERY_REGISTRY_MODE', 'value': 'internal'}])
        self.assertTrue(surfaces['registryAddress'].endswith('p.value == "image-registry.openshift-image-registry.svc:5000")'))
        self.assertEqual(surfaces['egress'], {
            'to': [{'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'openshift-image-registry'}},
                    'podSelector': {'matchLabels': {'docker-registry': 'default'}}}],
            'ports': [{'protocol': 'TCP', 'port': 5000}]})
        bindings = [d for d in docs if d['kind'] == 'RoleBinding' and 'image' in d['metadata']['name']]
        for binding in bindings:
            binding['metadata'].pop('labels')
        self.assertEqual(bindings, registry.role_bindings(selection, NAMESPACE))
        added = sorted(set(map(tuple, surfaces['documents'])) - set(map(tuple, self.ZOT_GOLDEN['documents'])))
        self.assertEqual(added, [('RoleBinding', NAMESPACE, 'ai-sdlc-delivery-image-builder'),
                                 ('RoleBinding', NAMESPACE, 'ai-sdlc-delivery-image-puller')])
        self.assertFalse([d for d in docs if d['kind'] in ('ClusterRoleBinding', 'Secret') and 'delivery' in d['metadata']['name']])

    def test_external_references_the_secret_name_without_reading_it(self):
        selection = external()
        docs = self.documents(self.values(registry.chart_values(selection), prefix=EXTERNAL))
        surfaces = self.surfaces(docs)
        self.assertEqual(surfaces['prefix'], "'" + EXTERNAL + "/'")
        self.assertTrue(surfaces['registryAddress'].endswith('p.value == "registry.example.net:8443")'))
        self.assertEqual(surfaces['egress'], {'to': [{'ipBlock': {'cidr': '203.0.113.0/24'}}], 'ports': [{'protocol': 'TCP', 'port': 8443}]})
        self.assertEqual(surfaces['documents'], self.ZOT_GOLDEN['documents'])
        # The controller holds no push credential in any mode.
        pod = next(d for d in docs if d['kind'] == 'Deployment' and d['metadata']['name'] == 'ai-sdlc-delivery-controller')
        self.assertFalse([v for v in pod['spec']['template']['spec']['volumes'] if 'secret' in v])
        self.assertFalse([d for d in docs if d['kind'] == 'Secret' and 'delivery-push' in json.dumps(d)])
        insecure = self.surfaces(self.documents(self.values(registry.chart_values(external(insecure=True)), prefix=EXTERNAL)))
        self.assertIn({'name': 'AI_SDLC_DELIVERY_REGISTRY_INSECURE', 'value': 'true'}, insecure['env'])

    def test_inconsistent_selections_are_refused(self):
        ext = registry.chart_values(external())
        cases = [
            (self.values({'registryMode': 'internal', 'registry': INTERNAL}, prefix=INTERNAL), 'requires openshift.enabled'),
            (self.values({'registryMode': 'internal', 'registry': INTERNAL[:-1] + 'x'}, prefix=INTERNAL[:-1] + 'x', openshift=True),
             'requires delivery.registry image-registry'),
            (self.values({'registryMode': 'internal', 'registry': INTERNAL, 'registryPushSecret': 'x'}, prefix=INTERNAL, openshift=True),
             'takes no'),
            (self.values({'registryPushSecret': 'x'}), 'require delivery.registryMode external'),
            (self.values({'registryInsecure': True}), 'require delivery.registryMode external'),
            (self.values(dict(ext, registryPushSecret='')), 'requires delivery.registryPushSecret'),
            (self.values(dict(ext, registryEgressCIDRs=[])), 'requires delivery.registryEgressCIDRs'),
            (self.values(dict(ext, registryAddress='10.96.200.50:5000')), 'takes no registryAddress'),
            (self.values(dict(ext, registry='registry.ai-sdlc-delivery.svc.cluster.local:5000/x'),
                         prefix='registry.ai-sdlc-delivery.svc.cluster.local:5000/x'), 'must not name'),
            # The manifest's registry must equal the selection's.
            (self.values(ext), "must equal the pinned delivery.registry"),
            (self.values({'registryMode': 'quay'}), ''),
        ]
        for values, message in cases:
            with self.subTest(delivery=values['delivery']):
                refused = self.render(values)
                self.assertNotEqual(refused.returncode, 0)
                self.assertIn(message, refused.stderr)


if __name__ == '__main__':
    unittest.main()
