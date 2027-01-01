"""Installer option for the delivery station: --delivery and the project
manifest's delivery section (docs/operations/project-manifest-installation.md#delivery)."""
import contextlib
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import install
import install_config
import project_install

EXAMPLE = install.ROOT / 'examples/quarkus-super-heroes-rest-villains.project.json'
REPOSITORY = 'os-santiago/quarkus-super-heroes'
SCOPE = ['--profile', 'verification', '--repository', REPOSITORY, '--independent-review', '--publication', '--merge']


def helm():
    return os.environ.get('AI_SDLC_TEST_HELM') or shutil.which('helm')


class DeliveryScopeTests(unittest.TestCase):
    def test_scope_requires_a_section_whose_namespace_is_the_environment(self):
        manifest = json.loads(EXAMPLE.read_text())
        self.assertEqual(project_install.delivery_scope(manifest, 'ai-sdlc-production'), {'namespace': 'ai-sdlc-production'})
        for bad, environment in ((dict(manifest, delivery=None), 'ai-sdlc-production'),
                                 ({k: v for k, v in manifest.items() if k != 'delivery'}, 'ai-sdlc-production'),
                                 (dict(manifest, delivery=[]), 'ai-sdlc-production'),
                                 (None, 'ai-sdlc-production'),
                                 (manifest, 'ai-sdlc-staging'),
                                 (dict(manifest, delivery=dict(manifest['delivery'], namespace=None)), 'ai-sdlc-production'),
                                 (dict(manifest, delivery={}), 'ai-sdlc-production')):
            with self.subTest(bad=bad if bad is None else bad.get('delivery'), environment=environment), self.assertRaises(ValueError):
                project_install.delivery_scope(bad, environment)

    def test_poms_protected_needs_a_glob_covering_every_depth(self):
        # project.Manifest.ProtectsPOMs: the delivery dependency refresh runs
        # merged build code, so a candidate's POM change must be a harness
        # change and the repository root's .mvn directory — where Maven reads
        # extensions.xml, maven.config and jvm.config — must be covered
        # (docs/operations/delivery-controller.md#dependency-refresh).
        manifest = json.loads(EXAMPLE.read_text())
        self.assertTrue(project_install.poms_protected(manifest))
        protected = [
            dict(manifest, verification=dict(manifest['verification'], dependencies=None)),
            dict(manifest, verification=dict(manifest['verification'], harnessGlobs=['src/**'],
                                             dependencies={'cachePath': '/deps', 'keyGlobs': ['**/pom.xml', '.mvn/**']})),
            dict(manifest, verification=dict(manifest['verification'], harnessGlobs=['**'], dependencies=None)),
            dict(manifest, verification=dict(manifest['verification'], harnessGlobs=['*/**'], dependencies=None)),
            dict(manifest, verification=dict(manifest['verification'], harnessGlobs=['**/pom.xml', '**/.mvn/**'],
                                             dependencies=None)),
            # The POM and .mvn covers may live in different lists.
            dict(manifest, verification=dict(manifest['verification'], harnessGlobs=['**/pom.xml'],
                                             dependencies={'cachePath': '/deps', 'keyGlobs': ['.mvn/**']})),
        ]
        for good in protected:
            with self.subTest(verification=good['verification']):
                self.assertTrue(project_install.poms_protected(good))
        unprotected = [
            None,
            {},
            dict(manifest, verification=None),
            dict(manifest, verification={}),
            dict(manifest, verification=dict(manifest['verification'], harnessGlobs=['pom.xml'], dependencies=None)),
            dict(manifest, verification=dict(manifest['verification'], harnessGlobs=['*/pom.xml'], dependencies=None)),
            dict(manifest, verification=dict(manifest['verification'], harnessGlobs=['rest-villains/pom.xml'], dependencies=None)),
            # A first segment matching pom.xml and mod, but not every directory.
            dict(manifest, verification=dict(manifest['verification'], harnessGlobs=['*o*/**'], dependencies=None)),
            dict(manifest, verification=dict(manifest['verification'], harnessGlobs=['??*/**'], dependencies=None)),
            # Outside the manifest glob dialect: fnmatch classes are not trusted.
            dict(manifest, verification=dict(manifest['verification'], harnessGlobs=['[amp_]*/**'], dependencies=None)),
            dict(manifest, verification=dict(manifest['verification'], harnessGlobs=['[!.]*/**'], dependencies=None)),
            dict(manifest, verification=dict(manifest['verification'], harnessGlobs=['.mvn/**', 'mvnw'], dependencies=None)),
            dict(manifest, verification=dict(manifest['verification'], harnessGlobs=[],
                                             dependencies={'cachePath': '/deps', 'keyGlobs': ['package-lock.json']})),
            # POMs covered, the root .mvn unguarded (issue #1273).
            dict(manifest, verification=dict(manifest['verification'], harnessGlobs=['**/pom.xml'], dependencies=None)),
            dict(manifest, verification=dict(manifest['verification'], harnessGlobs=['**/pom.xml', '.mvn/*'],
                                             dependencies=None)),
            dict(manifest, verification=dict(manifest['verification'], harnessGlobs=['**/pom.xml', 'rest-villains/.mvn/**'],
                                             dependencies=None)),
            dict(manifest, verification=dict(manifest['verification'],
                                             harnessGlobs=['**/pom.xml', '.mvn/extensions.xml', '.mvn/maven.config',
                                                           '.mvn/jvm.config'], dependencies=None)),
        ]
        for bad in unprotected:
            with self.subTest(verification=None if bad is None else bad.get('verification')):
                self.assertFalse(project_install.poms_protected(bad))

    def test_scope_requires_the_pinned_registry(self):
        # The controller builds for and reads only the pinned registry; the
        # push credential exists only there.
        manifest = json.loads(EXAMPLE.read_text())
        for registry in ('registry.example.net:5000', '10.96.200.50:5000', 'registry.ai-sdlc-delivery.svc.cluster.local:5001', None):
            bad = dict(manifest, delivery=dict(manifest['delivery'], registry=registry))
            with self.subTest(registry=registry), self.assertRaisesRegex(ValueError, 'pinned delivery registry'):
                project_install.delivery_scope(bad, 'ai-sdlc-production')


class DeliveryOptionTests(unittest.TestCase):
    def manifests(self, directory):
        manifest = json.loads(EXAMPLE.read_text())
        plain = Path(directory) / 'plain.json'
        plain.write_text(json.dumps({k: v for k, v in manifest.items() if k != 'delivery'}))
        staging = Path(directory) / 'staging.json'
        staging.write_text(json.dumps(dict(manifest, delivery=dict(manifest['delivery'], namespace='ai-sdlc-staging'))))
        return plain, staging

    def test_option_is_refused_before_tools_without_its_scope(self):
        with tempfile.TemporaryDirectory() as directory:
            plain, staging = self.manifests(directory)
            full = ['plan', *SCOPE, '--tekton-ci', '--project-manifest', str(EXAMPLE), '--delivery']
            without = lambda option: [arg for arg in full if arg != option]
            invalid = [
                # Publication already needs the manifest of a non-reference repository.
                (['plan', *SCOPE, '--tekton-ci', '--delivery'], 'Publication requires a reviewed repository'),
                (['plan', '--profile', 'verification', '--repository', REPOSITORY, '--tekton-ci', '--delivery'],
                 'requires --project-manifest with a delivery section'),
                (['plan', *SCOPE, '--tekton-ci', '--project-manifest', str(plain), '--delivery'], 'with a delivery section'),
                (['plan', *SCOPE, '--tekton-ci', '--project-manifest', str(staging), '--delivery'],
                 r'delivery.namespace must equal the authority environment \(ai-sdlc-production\)'),
                (full + ['--environment', 'ai-sdlc-staging'], r'must equal the authority environment \(ai-sdlc-staging\)'),
                (without('--merge'), 'requires --merge'),
                (without('--tekton-ci'), 'requires --tekton-ci'),
                (['status', '--repository', REPOSITORY, '--delivery'], 'plan or local'),
                (['credentials', '--repository', REPOSITORY, '--github-auth', 'gh-cli', '--delivery'], 'plan or local'),
                (['sandbox', '--repository', REPOSITORY, '--delivery'], 'plan or local'),
                (['local', '--configure-prepared', '--platform', 'konflux', '--build-bundle', 'b.json', '--build-images', 'i.json',
                  '--provenance-trust', 't.json', '--repository', 'os-santiago/saferus', '--profile', 'verification', '--merge',
                  '--publication', '--independent-review', '--github-auth', 'gh-cli', '--delivery'], 'without --configure-prepared'),
            ]
            with patch.object(install, 'tools') as tools, patch.object(install, 'run') as run:
                for argv, message in invalid:
                    with self.subTest(argv=argv), self.assertRaisesRegex(ValueError, message):
                        install.main(argv)
                tools.assert_not_called()
                run.assert_not_called()

    def plan(self, *options, manifest=EXAMPLE, errors=None):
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
             contextlib.redirect_stdout(output), contextlib.redirect_stderr(errors if errors is not None else io.StringIO()):
            self.assertEqual(install.main(['plan', *SCOPE, '--tekton-ci', '--project-manifest', str(manifest), *options]), 0)
        [(values, stdout)] = rendered
        return values, stdout, json.loads(output.getvalue())

    def test_plan_reports_the_station_and_renders_the_switch_only_with_the_option(self):
        values, stdout, plan = self.plan('--delivery')
        self.assertEqual(plan['deliveryStation'], {'enabled': True, 'namespace': 'ai-sdlc-production'})
        # The autonomous issue-to-production flag keeps its meaning.
        self.assertIs(plan['deliveryEnabled'], False)
        # The plan has no cluster to read API server addresses from: a
        # TEST-NET-1 placeholder renders the controller's egress rule.
        self.assertEqual(values['delivery'], {'enabled': True, 'apiServerCIDRs': ['192.0.2.1/32']})
        self.assertEqual(json.loads(values['authority']['policyJSON'])['environment'], 'ai-sdlc-production')
        plain_values, plain_stdout, plain = self.plan()
        self.assertNotIn('deliveryStation', plain)
        self.assertNotIn('delivery', plain_values)
        self.assertEqual(json.loads(plain_values['authority']['policyJSON'])['environment'], 'ai-sdlc-production')
        # Without the option the plan output is otherwise identical, except
        # that the host resource estimate counts the delivery station.
        self.assertIn('delivery', [c['component'] for c in plan['resourceBudget']['estimate']['contributors']])
        self.assertNotIn('delivery', [c['component'] for c in plain['resourceBudget']['estimate']['contributors']])
        self.assertEqual({k: v for k, v in plan.items() if k not in ('deliveryStation', 'resourceBudget')},
                         {k: v for k, v in plain.items() if k != 'resourceBudget'})
        if helm() is not None:
            # The switch adds only the delivery controller's documents.
            import yaml
            plain_docs = [d for d in yaml.safe_load_all(plain_stdout) if d]
            docs = [d for d in yaml.safe_load_all(stdout) if d]
            # The internal component policy only excludes the controller.
            self.assertEqual([d['metadata']['name'] for d in plain_docs if d not in docs], ['ai-sdlc-internal'])
            added = [d for d in docs if d not in plain_docs and d['metadata']['name'] != 'ai-sdlc-internal']
            self.assertTrue(added and all('delivery-controller' in d['metadata']['name'] for d in added))

    def test_a_repository_manager_turns_on_the_dependency_refresh(self):
        url = 'https://nexus.example.com/repository/maven-public/'
        values, stdout, plan = self.plan('--delivery', '--repository-manager-url', url, '--repository-manager-egress-cidr', '10.20.0.0/16')
        self.assertEqual(values['delivery'], {'enabled': True, 'apiServerCIDRs': ['192.0.2.1/32'], 'dependencyRefresh': True})
        self.assertIn('repository-manager', plan['repositoryManager']['dependencyTask'])
        # An external manager whose consumers may reach any public address
        # on its port never turns the refresh on.
        values, _, plan = self.plan('--delivery', '--repository-manager-url', url)
        self.assertNotIn('dependencyRefresh', values['delivery'])
        self.assertIn('egress-cidr', plan['repositoryManager']['deliveryRefresh'])
        if helm() is not None:
            self.assertIn('AI_SDLC_DELIVERY_DEPENDENCY_REFRESH', stdout)
        # Without a repository manager the controller never fills the cache.
        values, stdout, _ = self.plan('--delivery')
        self.assertNotIn('dependencyRefresh', values['delivery'])
        if helm() is not None:
            self.assertNotIn('AI_SDLC_DELIVERY_DEPENDENCY_REFRESH', stdout)

    def test_the_refresh_is_refused_for_a_manifest_that_protects_no_pom(self):
        # The fill compiles and packages the merged POMs outside the sandbox:
        # without keyGlobs or harnessGlobs covering pom.xml at every depth a
        # candidate could change the build the refresh runs
        # (docs/operations/delivery-controller.md#dependency-refresh).
        manifest = json.loads(EXAMPLE.read_text())
        verification = manifest['verification']
        del verification['dependencies']
        verification['harnessGlobs'] = [g for g in verification['harnessGlobs'] if g != '**/pom.xml']
        self.assertFalse(project_install.poms_protected(manifest))
        with tempfile.TemporaryDirectory() as directory:
            unprotected = Path(directory) / 'unprotected.json'
            unprotected.write_text(json.dumps(manifest))
            url = 'https://nexus.example.com/repository/maven-public/'
            full = ['plan', *SCOPE, '--tekton-ci', '--project-manifest', str(unprotected), '--delivery',
                    '--repository-manager-url', url, '--repository-manager-egress-cidr', '10.20.0.0/16']
            with patch.object(install, 'tools') as tools, patch.object(install, 'run') as run:
                with self.assertRaisesRegex(ValueError, 'protects its POMs'):
                    install.main(full)
                tools.assert_not_called()
                run.assert_not_called()
            # Without a refresh there is nothing to refuse: no repository
            # manager, or an external one without pinned egress, keeps it off.
            values, _, _ = self.plan('--delivery', manifest=unprotected)
            self.assertNotIn('dependencyRefresh', values['delivery'])
            values, _, _ = self.plan('--delivery', '--repository-manager-url', url, manifest=unprotected)
            self.assertNotIn('dependencyRefresh', values['delivery'])

    def test_the_refresh_is_refused_for_a_manifest_that_protects_no_mvn_config(self):
        # The refresh's Maven reads .mvn at the checkout root — the Task exports
        # MAVEN_BASEDIR as that root
        # (task-maven-dependencies.yaml) — so without a glob covering
        # .mvn/<anything> there a candidate could name a build extension the
        # refresh loads outside the sandbox (issue #1273).
        manifest = json.loads(EXAMPLE.read_text())
        verification = manifest['verification']
        del verification['dependencies']
        verification['harnessGlobs'] = ['pom.xml', '**/pom.xml']
        self.assertFalse(project_install.poms_protected(manifest))
        with tempfile.TemporaryDirectory() as directory:
            unprotected = Path(directory) / 'unprotected-mvn.json'
            unprotected.write_text(json.dumps(manifest))
            url = 'https://nexus.example.com/repository/maven-public/'
            full = ['plan', *SCOPE, '--tekton-ci', '--project-manifest', str(unprotected), '--delivery',
                    '--repository-manager-url', url, '--repository-manager-egress-cidr', '10.20.0.0/16']
            with patch.object(install, 'tools') as tools, patch.object(install, 'run') as run:
                with self.assertRaisesRegex(ValueError, 'protects its POMs'):
                    install.main(full)
                tools.assert_not_called()
                run.assert_not_called()

    def test_approval_gate_is_set_only_with_its_option(self):
        values, stdout, plan = self.plan('--delivery', '--delivery-approval')
        self.assertEqual(values['delivery']['approval'], {'required': True})
        self.assertEqual(plan['deliveryStation'], {'enabled': True, 'namespace': 'ai-sdlc-production', 'approval': {'required': True}})
        values, stdout, plan = self.plan('--delivery', '--delivery-approval', '--delivery-approval-timeout-hours', '4')
        self.assertEqual(values['delivery']['approval'], {'required': True, 'timeoutHours': 4})
        if helm() is not None:
            self.assertIn('AI_SDLC_DELIVERY_APPROVAL_TIMEOUT', stdout)
        values, stdout, plan = self.plan('--delivery')
        self.assertNotIn('approval', values['delivery'])
        self.assertNotIn('approval', plan['deliveryStation'])
        if helm() is not None:
            self.assertNotIn('AI_SDLC_DELIVERY_APPROVAL', stdout)
        full = ['plan', *SCOPE, '--tekton-ci', '--project-manifest', str(EXAMPLE)]
        with patch.object(install, 'tools') as tools, patch.object(install, 'run') as run:
            for argv, message in ((full + ['--delivery-approval'], '--delivery-approval requires --delivery'),
                                  (full + ['--delivery', '--delivery-approval-timeout-hours', '4'], 'requires --delivery-approval'),
                                  (full + ['--delivery', '--delivery-approval', '--delivery-approval-timeout-hours', '0'], '1 to 168'),
                                  (full + ['--delivery', '--delivery-approval', '--delivery-approval-timeout-hours', '169'], '1 to 168')):
                with self.subTest(argv=argv), self.assertRaisesRegex(ValueError, message):
                    install.main(argv)
            tools.assert_not_called()
            run.assert_not_called()

    def test_console_counts_the_outer_loop_only_with_the_station(self):
        values, stdout, _ = self.plan('--flow-console')
        self.assertEqual(values['console'], {'enabled': True})
        url = 'http://10.89.0.86:30084/'
        values, stdout, _ = self.plan('--flow-console', '--delivery', '--production-url', url)
        self.assertEqual(values['console'], {'enabled': True, 'outerLoop': True, 'productionUrl': url})
        if helm() is not None:
            import yaml
            [console] = [d for d in yaml.safe_load_all(stdout) if d and d['kind'] == 'Deployment'
                         and d['metadata']['name'] == 'ai-sdlc-flow-console']
            env = {e['name']: e.get('value') for e in console['spec']['template']['spec']['containers'][0]['env']}
            self.assertEqual(env['AI_SDLC_FLOW_CONSOLE_OUTER_LOOP'], 'true')
            self.assertEqual(env['AI_SDLC_FLOW_CONSOLE_PRODUCTION_URL'], url)
        values, _, _ = self.plan('--flow-console', '--production-url', url)
        self.assertEqual(values['console'], {'enabled': True, 'productionUrl': url})

    def test_production_url_is_refused_before_tools(self):
        base = ['plan', *SCOPE, '--tekton-ci', '--project-manifest', str(EXAMPLE)]
        for options, message in (
                (['--production-url', 'http://10.89.0.86:30084/'], 'requires --flow-console'),
                (['--flow-console', '--production-url', ''], 'absolute http or https'),
                (['--flow-console', '--production-url', 'ftp://host/'], 'absolute http or https'),
                (['--flow-console', '--production-url', 'http://user:pw@host/'], 'absolute http or https'),
                (['--flow-console', '--production-url', 'http://host/\n'], 'absolute http or https'),
                (['--flow-console', '--production-url', 'http://host/' + 'a' * 512], 'absolute http or https')):
            with self.subTest(options=options), patch.object(install, 'tools') as tools:
                with self.assertRaisesRegex(ValueError, message):
                    install.main(base + options)
                tools.assert_not_called()

    def test_plan_derives_the_production_url_from_the_manifest_node_port(self):
        # With the station and the console but no --production-url, the plan
        # reports the derivation; it reads no cluster, so the address is a
        # placeholder in the report and TEST-NET-1 in the preview render.
        values, stdout, plan = self.plan('--flow-console', '--delivery')
        self.assertEqual(plan['productionUrl'], {'source': 'derived', 'module': 'rest-villains', 'nodePort': 30084,
                                                 'url': 'http://<control-plane address>:30084/'})
        self.assertEqual(values['console'], {'enabled': True, 'outerLoop': True, 'productionUrl': 'http://192.0.2.1:30084/'})
        if helm() is not None:
            self.assertIn('http://192.0.2.1:30084/', stdout)
        # An explicit flag always wins and is reported as such.
        url = 'https://heroes.example.test/'
        values, _, plan = self.plan('--flow-console', '--delivery', '--production-url', url)
        self.assertEqual(plan['productionUrl'], {'source': 'flag', 'url': url})
        self.assertEqual(values['console']['productionUrl'], url)
        # Nothing links production without the console, and the console
        # without the station derives nothing: the plan and values are unchanged.
        for options in (('--delivery',), ('--flow-console',)):
            values, _, plan = self.plan(*options)
            with self.subTest(options=options):
                self.assertNotIn('productionUrl', plan)
                self.assertNotIn('productionUrl', values.get('console', {}))

    def test_manifest_without_node_port_installs_without_a_link(self):
        # Backward compatible: no nodePort and no flag is the console without
        # a production link, as before, with a reason-coded warning.
        manifest = json.loads(EXAMPLE.read_text())
        module = {k: v for k, v in manifest['delivery']['modules'][0].items() if k != 'nodePort'}
        with tempfile.TemporaryDirectory() as directory:
            for name, extra in (('absent', {}), ('zero', {'nodePort': 0})):
                path = Path(directory) / (name + '.json')
                path.write_text(json.dumps(dict(manifest, delivery=dict(manifest['delivery'], modules=[dict(module, **extra)]))))
                errors = io.StringIO()
                values, _, plan = self.plan('--flow-console', '--delivery', manifest=path, errors=errors)
                with self.subTest(name=name):
                    self.assertEqual(plan['productionUrl'], {'source': 'none', 'reason': 'production-url-no-node-port'})
                    self.assertEqual(values['console'], {'enabled': True, 'outerLoop': True})
                    self.assertIn('Warning: no production link (production-url-no-node-port)', errors.getvalue())
                # The flag still sets the link without a nodePort.
                values, _, plan = self.plan('--flow-console', '--delivery', '--production-url', 'https://h.example.test/', manifest=path)
                self.assertEqual(plan['productionUrl'], {'source': 'flag', 'url': 'https://h.example.test/'})
                self.assertEqual(values['console']['productionUrl'], 'https://h.example.test/')
        # Delivery needs --tekton-ci, which is kind-only today; another
        # platform derives nothing either, should that change.
        for platform in ('openshift', 'konflux'):
            with self.subTest(platform=platform):
                self.assertEqual(install.production_url_source(platform, manifest), (None, 'production-url-not-kind'))
        self.assertIn('production-url-not-kind', install.production_url_warning('production-url-not-kind'))
        self.assertEqual(install.production_url_source('kind', manifest), ({'module': 'rest-villains', 'nodePort': 30084}, None))
        # The first module that declares a NodePort, in declaration order.
        second = dict(manifest['delivery']['modules'][0], name='rest-heroes', deployment='rest-heroes', nodePort=30083)
        self.assertEqual(install.production_url_source('kind', dict(manifest, delivery=dict(manifest['delivery'], modules=[module, second]))),
                         ({'module': 'rest-heroes', 'nodePort': 30083}, None))

    def test_invalid_node_port_is_refused_before_tools(self):
        manifest = json.loads(EXAMPLE.read_text())
        with tempfile.TemporaryDirectory() as directory, \
             patch.object(install, 'tools') as tools, patch.object(install, 'run') as run:
            for name, port in (('container-port', 8084), ('below', 29999), ('above', 32768), ('text', '30084'),
                               ('boolean', True), ('false', False), ('negative', -1)):
                module = dict(manifest['delivery']['modules'][0], nodePort=port)
                path = Path(directory) / (name + '.json')
                path.write_text(json.dumps(dict(manifest, delivery=dict(manifest['delivery'], modules=[module]))))
                argv = ['plan', *SCOPE, '--tekton-ci', '--delivery', '--flow-console', '--project-manifest', str(path)]
                with self.subTest(port=port), self.assertRaisesRegex(ValueError, 'node port from 30000 to 32767'):
                    install.main(argv)
            # Every module is checked, not only the first that declares one,
            # and the ports are distinct, as the migrator requires.
            first = manifest['delivery']['modules'][0]
            second = dict(first, name='rest-heroes', deployment='rest-heroes')
            for name, ports, message in (('later-invalid', (30084, 8083), 'node port from 30000 to 32767'),
                                         ('duplicate', (30084, 30084), 'must be distinct')):
                modules = [dict(first, nodePort=ports[0]), dict(second, nodePort=ports[1])]
                path = Path(directory) / (name + '.json')
                path.write_text(json.dumps(dict(manifest, delivery=dict(manifest['delivery'], modules=modules))))
                argv = ['plan', *SCOPE, '--tekton-ci', '--delivery', '--flow-console', '--project-manifest', str(path)]
                with self.subTest(name=name), self.assertRaisesRegex(ValueError, message):
                    install.main(argv)
            # A module without one beside a module with one is fine.
            self.assertEqual(install.project_install.delivery_node_port(dict(manifest, delivery=dict(
                manifest['delivery'], modules=[dict(first, nodePort=0), dict(second, nodePort=30083)]))),
                {'module': 'rest-heroes', 'nodePort': 30083})
            tools.assert_not_called()
            run.assert_not_called()

    def test_control_plane_address_is_the_node_internal_ipv4(self):
        calls = []
        def fake(output, returncode=0):
            def run(command, **kwargs):
                calls.append([str(v) for v in command])
                return subprocess.CompletedProcess(command, returncode, output)
            return run
        with patch.object(install, 'run', side_effect=fake('fd00::5 10.89.0.117')):
            self.assertEqual(install.control_plane_address(['kubectl'], 'ai-sdlc-quarkus'), '10.89.0.117')
        # Read-only: one get of the cluster's control-plane node.
        self.assertEqual(calls[0][:4], ['kubectl', 'get', 'node', 'ai-sdlc-quarkus-control-plane'])
        for output, returncode in (('', 0), ('fd00::5', 0), ('not-an-address', 0), ('10.89.0.117', 1)):
            with self.subTest(output=output, returncode=returncode), \
                 patch.object(install, 'run', side_effect=fake(output, returncode)), \
                 self.assertRaisesRegex(ValueError, 'production-url-no-node-address'):
                install.control_plane_address(['kubectl'], 'ai-sdlc-quarkus')
        source = {'module': 'rest-villains', 'nodePort': 30084}
        self.assertEqual(install.derived_production_url('10.89.0.117', source), 'http://10.89.0.117:30084/')
        self.assertTrue(install.valid_production_url(install.derived_production_url(
            install.PRODUCTION_ADDRESS_PLACEHOLDER, source)))

    def test_local_install_passes_the_namespace_and_sets_the_values_switch(self):
        class ChartApplied(Exception):
            pass
        def local(*options, compile_error=None, node_address='10.89.0.117', captured=None):
            captured = captured if captured is not None else {}
            captured.update({'events': [], 'node_reads': 0})
            with tempfile.TemporaryDirectory() as directory:
                state = Path(directory) / 'ai-sdlc' / 'delivery-fixture'
                def run(command, **kwargs):
                    argv = [str(v) for v in command]
                    if argv[:2] == ['kind', 'create']:
                        captured['events'].append('kind-create')
                    if argv[:3] == ['kind', 'get', 'clusters']:
                        return subprocess.CompletedProcess(argv, 0, '')
                    if argv[:3] == ['kind', 'export', 'kubeconfig']:
                        (state / 'kubeconfig').write_text('fixture only\n')
                    if argv[0] == 'kubectl' and 'get' in argv and 'node' in argv:
                        captured['node_reads'] += 1
                        return subprocess.CompletedProcess(argv, 0, node_address)
                    if 'kube-system' in argv and 'jsonpath={.metadata.uid}' in argv:
                        return subprocess.CompletedProcess(argv, 0, 'fixture-uid')
                    if argv[0] == 'kubectl' and 'apply' in argv and json.loads(kwargs.get('input') or '{}').get('kind') == 'Namespace':
                        captured['events'].append(('namespace', argv[argv.index('apply'):], json.loads(kwargs['input'])))
                    if argv[0] == 'kubectl' and 'delete' in argv and ('namespace' in argv or 'ns' in argv):
                        captured['events'].append('namespace-delete')
                    if argv[0] == 'helm' and 'upgrade' in argv:
                        captured['events'].append('helm-upgrade')
                        # The installer's own values come with the last -f.
                        last = len(argv) - 1 - argv[::-1].index('-f')
                        captured['values'] = json.loads(Path(argv[last + 1]).read_text())
                        raise ChartApplied()
                    return subprocess.CompletedProcess(argv, 0, '')
                def identities(*args, **kwargs):
                    captured['delivery_namespace'] = kwargs.get('delivery_namespace')
                    return {'authority': {'policyJSON': json.dumps({'repository': REPOSITORY})}}
                def compile_installation(run, provider, image, policy, manifest):
                    captured['events'].append(('compile', image, policy, manifest['delivery']['namespace']))
                    if compile_error:
                        raise ValueError(compile_error)
                def material(provider, image, repository, environment):
                    return {'policy': {'repository': repository, 'environment': environment}}
                import candidate_install
                tekton = patch.object(install.tekton_ci_install, 'install', side_effect=lambda *a, **k: captured['events'].append('tekton-ci') or {})
                tekton.start()
                self.addCleanup(tekton.stop)
                # The host resource preflight has its own tests (test_host_resources_install).
                preflight = patch.object(install, 'resource_preflight', return_value=None)
                preflight.start()
                self.addCleanup(preflight.stop)
                with contextlib.ExitStack() as stack:
                    stack.enter_context(patch.dict(os.environ, XDG_STATE_HOME=directory))
                    stack.enter_context(patch.object(install.project_install, 'compile_installation', side_effect=compile_installation))
                    stack.enter_context(patch.object(install, 'identity_material', side_effect=material))
                    stack.enter_context(patch.object(install, 'tools', return_value={name: name for name in ('helm', 'kind', 'kubectl')}))
                    stack.enter_context(patch.object(install.shutil, 'which', return_value='/fixture/provider'))
                    stack.enter_context(patch.object(install, 'host_prerequisites'))
                    stack.enter_context(patch.object(install, 'run', side_effect=run))
                    stack.enter_context(patch.object(install.kind_nodes, 'validate_options', return_value=None))
                    stack.enter_context(patch.object(install, 'shadow_intake_config', return_value={}))
                    stack.enter_context(patch.object(install, 'configure_identities', side_effect=identities))
                    stack.enter_context(patch('github_merge_install.reconcile', return_value={'RulesetID': 1}))
                    stack.enter_context(patch.object(install, 'configure_github_client'))
                    stack.enter_context(patch.object(install, 'configure_publication_client', return_value='1'))
                    stack.enter_context(patch.object(candidate_install, 'model_credentials', return_value='1'))
                    stack.enter_context(patch.object(candidate_install, 'review_credentials'))
                    stack.enter_context(patch.object(candidate_install, 'apply_source_credential'))
                    stack.enter_context(patch.object(candidate_install, 'api_cidrs', return_value=['10.96.0.1/32']))
                    stack.enter_context(patch('offline_runtime.install'))
                    stack.enter_context(contextlib.redirect_stderr(io.StringIO()))
                    stack.enter_context(self.assertRaisesRegex(ValueError, compile_error) if compile_error else self.assertRaises(ChartApplied))
                    install.main(['local', '--cluster', 'delivery-fixture', '--provider', 'podman', '--github-auth', 'gh-cli',
                                  *SCOPE, '--tekton-ci', '--project-manifest', str(EXAMPLE), *options])
            return captured
        lock = install.image_lock(install.LOCAL / 'images.lock.json')
        with tempfile.TemporaryDirectory() as pins:
            pin = Path(pins) / 'delivery-images.json'
            pin.write_text(json.dumps({'version': 'ai-sdlc.delivery-images/v1', 'revision': lock['image']['tag'], 'digest': 'sha256:' + 'd' * 64}))
            on = local('--delivery', '--delivery-images', str(pin))
            refused = local('--delivery', '--delivery-images', str(pin), compile_error='invalid project manifest')
            # A pin from another publication is refused before any effect.
            pin.write_text(json.dumps({'version': 'ai-sdlc.delivery-images/v1', 'revision': 'f' * 40, 'digest': 'sha256:' + 'd' * 64}))
            with self.assertRaisesRegex(ValueError, 'different publication'):
                local('--delivery', '--delivery-images', str(pin))
        migrator = lock['image']['repository'] + '@' + lock['migrator']['digest']
        # The pinned migrator validates the manifest strictly before the cluster exists.
        # Tekton CI (the ai-sdlc-ci namespace, quotas and admission policies)
        # is installed before the chart grants the controller its Role there.
        # The delivery namespace is then server-side applied, with the
        # production role's labels and field manager, before the chart
        # renders the controller's Role and RoleBinding in it (#946).
        namespace = ('namespace', ['apply', '--server-side', '--field-manager', 'ai-sdlc-production', '-f', '-'],
                     {'apiVersion': 'v1', 'kind': 'Namespace',
                      'metadata': {'name': 'ai-sdlc-production', 'labels': install.PRODUCTION_NAMESPACE_LABELS}})
        self.assertEqual(on['events'], [('compile', migrator, {'repository': REPOSITORY, 'environment': 'ai-sdlc-production'},
                                         'ai-sdlc-production'), 'kind-create', 'tekton-ci', namespace, 'helm-upgrade'])
        self.assertEqual(refused['events'][-1][0], 'compile')
        self.assertNotIn('kind-create', refused['events'])
        self.assertNotIn('values', refused)
        self.assertEqual(on['delivery_namespace'], 'ai-sdlc-production')
        self.assertEqual(on['values']['delivery'], {'enabled': True, 'digest': 'sha256:' + 'd' * 64})
        # The local values carry the console options beside its digest.
        console = {'version': 'ai-sdlc.console-images/v1', 'revision': lock['image']['tag'], 'digest': 'sha256:' + 'c' * 64}
        with tempfile.TemporaryDirectory() as pins:
            (Path(pins) / 'delivery-images.json').write_text(json.dumps({'version': 'ai-sdlc.delivery-images/v1', 'revision': lock['image']['tag'], 'digest': 'sha256:' + 'd' * 64}))
            (Path(pins) / 'console-images.json').write_text(json.dumps(console))
            shown = local('--delivery', '--delivery-images', str(Path(pins) / 'delivery-images.json'),
                          '--flow-console', '--console-images', str(Path(pins) / 'console-images.json'),
                          '--production-url', 'http://10.89.0.86:30084/')
            derived = local('--delivery', '--delivery-images', str(Path(pins) / 'delivery-images.json'),
                            '--flow-console', '--console-images', str(Path(pins) / 'console-images.json'))
            # Without a nodePort (and without the flag) the console installs
            # as before, without a link, and the node is not read.
            manifest = json.loads(EXAMPLE.read_text())
            module = {k: v for k, v in manifest['delivery']['modules'][0].items() if k != 'nodePort'}
            bare = Path(pins) / 'bare.project.json'
            bare.write_text(json.dumps(dict(manifest, delivery=dict(manifest['delivery'], modules=[module]))))
            unlinked = local('--delivery', '--delivery-images', str(Path(pins) / 'delivery-images.json'),
                             '--flow-console', '--console-images', str(Path(pins) / 'console-images.json'),
                             '--project-manifest', str(bare))
            # A declared nodePort with an unreadable address is refused once
            # the cluster is ours, before any namespace, Tekton, Secret,
            # identity or chart effect.
            partial = {}
            with self.assertRaisesRegex(ValueError, 'production-url-no-node-address'):
                local('--delivery', '--delivery-images', str(Path(pins) / 'delivery-images.json'),
                      '--flow-console', '--console-images', str(Path(pins) / 'console-images.json'), node_address='',
                      captured=partial)
            self.assertEqual([e if isinstance(e, str) else e[0] for e in partial['events']], ['compile', 'kind-create'])
            self.assertEqual(partial['node_reads'], 1)
        self.assertEqual(shown['values']['console'], {'enabled': True, 'digest': 'sha256:' + 'c' * 64,
                                                      'outerLoop': True, 'productionUrl': 'http://10.89.0.86:30084/'})
        # The explicit flag wins: the node is not read.
        self.assertEqual(shown['node_reads'], 0)
        # Without the flag, the URL is derived from the control-plane node's
        # current address and the manifest's NodePort on every install.
        self.assertEqual(derived['values']['console'], {'enabled': True, 'digest': 'sha256:' + 'c' * 64,
                                                        'outerLoop': True, 'productionUrl': 'http://10.89.0.117:30084/'})
        self.assertEqual(derived['node_reads'], 1)
        self.assertEqual(unlinked['values']['console'], {'enabled': True, 'digest': 'sha256:' + 'c' * 64, 'outerLoop': True})
        self.assertEqual(unlinked['node_reads'], 0)
        # Without --delivery, a delivery pin is refused.
        with self.assertRaisesRegex(ValueError, '--delivery-images requires --delivery'):
            install.main(['plan', *SCOPE, '--tekton-ci', '--project-manifest', str(EXAMPLE), '--delivery-images', 'x.json'])
        off = local()
        # Without --delivery the namespace is neither applied nor deleted.
        self.assertEqual(off['events'], ['kind-create', 'helm-upgrade'])
        self.assertIsNone(off['delivery_namespace'])
        self.assertNotIn('delivery', off['values'])


class ProductionNamespaceTests(unittest.TestCase):
    ROLE = install.ROOT / 'deploy/ansible/local-evaluation/roles/production'

    def test_installer_namespace_equals_the_production_role_template(self):
        import yaml
        template = (self.ROLE / 'templates/namespace.yaml.j2').read_text()
        rendered = yaml.safe_load(template.replace('{{ ai_sdlc_production_namespace_name }}', 'ai-sdlc-production'))
        self.assertEqual(install.production_namespace('ai-sdlc-production'), rendered)
        # The same field manager as the role's server-side apply.
        apply = (self.ROLE / 'tasks/apply.yml').read_text()
        self.assertIn("'apply', '--server-side', '--field-manager', '" + install.PRODUCTION_FIELD_MANAGER + "'", apply)

    def test_example_node_ports_equal_the_production_role(self):
        # The derived production link reaches the role's NodePort only if the
        # manifest declares the same one for each module it delivers.
        import yaml
        role = {m['name']: m['node_port'] for m in yaml.safe_load(
            (self.ROLE / 'defaults/main.yml').read_text())['ai_sdlc_production_modules']}
        modules = json.loads(EXAMPLE.read_text())['delivery']['modules']
        self.assertTrue(modules)
        for module in modules:
            self.assertEqual(module['nodePort'], role[module['deployment']], module['name'])

    def test_apply_is_server_side_and_never_deletes(self):
        calls = []
        api = type('Api', (), {'run': staticmethod(lambda argv, **kwargs: calls.append((argv, kwargs)))})
        for _ in range(2):
            install.ensure_production_namespace(['kubectl', '--context', 'fixture'], 'ai-sdlc-production', installer=api)
        # Idempotent: the same declarative apply each time, nothing else.
        self.assertEqual(len(calls), 2)
        self.assertEqual(calls[0][0], calls[1][0])
        self.assertEqual(calls[0][0], ['kubectl', '--context', 'fixture', 'apply', '--server-side',
                                       '--field-manager', 'ai-sdlc-production', '-f', '-'])
        self.assertNotIn('--force-conflicts', calls[0][0])
        manifest = json.loads(calls[0][1]['input'])
        # Not Helm-owned: no Helm labels or release annotations.
        self.assertNotIn('annotations', manifest['metadata'])
        self.assertNotIn('app.kubernetes.io/managed-by', manifest['metadata']['labels'])


class DeliveryConfigurationTests(unittest.TestCase):
    def setUp(self):
        self.fixture = json.loads((install.ROOT / 'examples/homedir.local-install.json').read_text())
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.path = Path(self.tmp.name) / 'install.json'
        shutil.copy(EXAMPLE, Path(self.tmp.name) / 'project.json')
        self.full = dict(self.fixture, repository=REPOSITORY, profile='verification', independentReview=True,
                         publication=True, merge=True, projectManifest='project.json',
                         images=str((install.ROOT / 'examples' / self.fixture['images']).resolve()))

    def load(self, **fields):
        self.path.write_text(json.dumps(dict(self.full, **fields)))
        return install_config.load(self.path)

    def test_recorded_option_is_a_boolean_with_a_manifest_and_merge(self):
        values, digest = self.load(delivery=True)
        self.assertIs(values['delivery'], True)
        self.assertNotEqual(self.load()[1], digest)
        self.assertNotIn('delivery', self.load()[0])
        self.assertIs(self.load(delivery=False)[0]['delivery'], False)
        without_manifest = {k: v for k, v in self.full.items() if k != 'projectManifest'}
        for bad in (dict(self.full, delivery='yes'), dict(self.full, delivery=1), dict(self.full, delivery=True, merge=False),
                    dict({k: v for k, v in self.full.items() if k != 'merge'}, delivery=True),
                    dict(without_manifest, delivery=True)):
            self.path.write_text(json.dumps(bad))
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                install_config.load(self.path)

    def test_schema_agrees_with_the_parser(self):
        try:
            import jsonschema
        except ImportError:
            self.skipTest('jsonschema is installed by tools/quality-requirements.txt')
        schema = json.loads((install.ROOT / 'spec/local-install.schema.json').read_text())
        validator = jsonschema.Draft202012Validator(schema)
        accepted = [dict(self.full, delivery=True), dict(self.full, delivery=False), self.full]
        refused = [dict(self.full, delivery='yes'), dict(self.full, delivery=True, merge=False),
                   dict({k: v for k, v in self.full.items() if k != 'merge'}, delivery=True),
                   dict({k: v for k, v in self.full.items() if k != 'projectManifest'}, delivery=True, repository='os-santiago/homedir'),
                   dict(self.full, repository='os-santiago/homedir'),
                   dict(self.full, profile='candidate', independentReview=False, publication=False, merge=False),
                   dict({k: v for k, v in self.full.items() if k != 'projectManifest'}),
                   dict(self.full, projectManifest='')]
        for config in accepted:
            with self.subTest(accepted=config):
                self.assertEqual(list(validator.iter_errors(config)), [])
                self.path.write_text(json.dumps(config))
                install_config.load(self.path)
        for config in refused:
            with self.subTest(refused=config):
                self.assertNotEqual(list(validator.iter_errors(config)), [])
                self.path.write_text(json.dumps(config))
                with self.assertRaises(ValueError):
                    install_config.load(self.path)

    def test_recorded_false_is_the_omitted_option(self):
        # delivery: false is accepted wherever omitting it is: it requests nothing.
        self.path.write_text(json.dumps(dict(self.full, delivery=False)))
        args = install.argparse.Namespace(**{k: None for k in ('config', 'command', 'cluster', 'provider', 'repository', 'environment',
                                                               'profile', 'images', 'independent_review', 'publication', 'merge',
                                                               'project_manifest', 'delivery')})
        args.config, args.command = self.path, 'local'
        install_config.resolve(args)
        self.assertIs(args.delivery, False)
        output = io.StringIO()
        with patch.object(install, 'tools', return_value={'helm': 'helm'}), patch.object(install, 'run'), \
             contextlib.redirect_stdout(output):
            self.assertEqual(install.main(['plan', '--config', str(self.path)]), 0)
        self.assertNotIn('deliveryStation', json.loads(output.getvalue()))

    def test_recorded_option_plans_and_conflicts_with_the_command_line(self):
        self.path.write_text(json.dumps(dict(self.full, delivery=True)))
        output = io.StringIO()
        with patch.object(install, 'tools', return_value={'helm': 'helm'}), patch.object(install, 'run'), \
             contextlib.redirect_stdout(output):
            self.assertEqual(install.main(['plan', '--config', str(self.path), '--tekton-ci']), 0)
        self.assertEqual(json.loads(output.getvalue())['deliveryStation'], {'enabled': True, 'namespace': 'ai-sdlc-production'})
        self.path.write_text(json.dumps(dict(self.full, delivery=False)))
        with patch.object(install, 'tools') as tools:
            with self.assertRaisesRegex(ValueError, 'conflicts'):
                install.main(['plan', '--config', str(self.path), '--tekton-ci', '--delivery'])
            tools.assert_not_called()
        # Status addresses the same scope without the plan/local-only option.
        self.path.write_text(json.dumps(dict(self.full, delivery=True)))
        with patch.object(install, 'tools', return_value={'helm': 'helm', 'kind': 'kind', 'kubectl': 'kubectl'}), \
             patch.object(install, 'run', side_effect=ValueError('stop at cluster access')):
            with self.assertRaisesRegex(ValueError, 'stop at cluster access'):
                install.main(['status', '--config', str(self.path)])


if __name__ == '__main__':
    unittest.main()
