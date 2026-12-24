"""Installer option for generator tools: --generation-tool-calls and
--generation-tool-seconds (docs/operations/candidate-runtime.md#generator-tools)."""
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

import candidate_install
import install
import tekton_ci_install

TESTDATA = install.ROOT / 'runtime/k8s/internal/execution/testdata'
MANIFEST = TESTDATA / 'generator-tools-project.json'
# The Go contract test replays these rendered profile and model sections:
# the assignment carries the tools, the workload and SCC configuration offer
# them, and the mailbox and controller admit a call
# (runtime/k8s/internal/execution/install_tools_linux_test.go).
RENDERED = TESTDATA / 'generator-tools-install-config.json'
REPOSITORY = 'os-santiago/quarkus-super-heroes'
UPSTREAM = {'adapter': 'openai', 'url': 'http://10.89.0.1:18090/v1/chat/completions', 'model': 'local-model',
            'cidr': '10.89.0.1/32', 'port': 18090, 'seconds': 300, 'directAnswers': True, 'callSeconds': 600,
            'reviewCallSeconds': 170, 'credentialSecret': ''}


def helm():
    return os.environ.get('AI_SDLC_TEST_HELM') or shutil.which('helm')


class GeneratorToolsInstallTests(unittest.TestCase):
    def setUp(self):
        self.lock_path = install.LOCAL / 'images.lock.json'
        self.lock = install.image_lock(self.lock_path)

    def values(self, **kwargs):
        return candidate_install.desired_values(install.ROOT, self.lock_path, self.lock, verification=True, **kwargs)

    def test_options_are_bounded_like_the_executor_profile(self):
        self.assertIsNone(candidate_install.tool_options())
        self.assertEqual(candidate_install.tool_options(4), (4, 300))
        self.assertEqual(candidate_install.tool_options(1, 120), (1, 120))
        self.assertEqual(candidate_install.tool_options(8, 900), (8, 900))
        for calls, seconds in ((0, None), (9, None), (True, None), ('4', None), (4.0, None),
                               (4, 119), (4, 901), (4, True), (4, '300')):
            with self.subTest(calls=calls, seconds=seconds), self.assertRaises(ValueError):
                candidate_install.tool_options(calls, seconds)
        with self.assertRaisesRegex(ValueError, 'requires --generation-tool-calls'):
            candidate_install.tool_options(None, 300)

    def test_default_installation_keeps_byte_identical_configuration(self):
        for kwargs in ({}, {'review': True, 'repair': True}, {'model_upstream': True, 'generation_steps': 32}):
            default = self.values(**kwargs)
            self.assertNotIn('generatorTools', default['candidate'])
            self.assertNotIn('tools', json.loads(default['candidate']['configJSON'])['profile'])
            enabled = candidate_install.apply_generation_tools(self.values(**kwargs), 4, 300)
            self.assertIs(enabled['candidate']['generatorTools'], True)
            # Only the profile's tools section differs.
            config = json.loads(enabled['candidate']['configJSON'])
            self.assertEqual(config['profile'].pop('tools'), {'calls': 4, 'seconds': 300})
            self.assertEqual(json.dumps(config, sort_keys=True), default['candidate']['configJSON'])

    def test_budget_leaves_room_for_a_model_call_and_warns_without_two(self):
        # Required: the tool window plus one model call window fits maxSeconds.
        # Default window (60 s) in 600 s: up to 540 s.
        candidate_install.apply_generation_tools(self.values(), 8, 540)
        with self.assertRaisesRegex(ValueError, 'lower --generation-tool-seconds to 540'):
            candidate_install.apply_generation_tools(self.values(), 8, 541)
        def upstream(call_seconds):
            with tempfile.TemporaryDirectory() as directory:
                path = Path(directory) / 'upstream.json'
                path.write_text(json.dumps(dict(UPSTREAM, seconds=min(call_seconds - 20, 300), callSeconds=call_seconds)))
                return candidate_install.apply_model_upstream(
                    self.values(generation_seconds=900, generation_steps=32, model_upstream=True), path)
        # The live shape: a 600 s window in 900 s leaves exactly 300 s.
        candidate_install.apply_generation_tools(upstream(600), 4, 300)
        with self.assertRaisesRegex(ValueError, 'lower --generation-tool-seconds to 300'):
            candidate_install.apply_generation_tools(upstream(600), 4, 301)
        # Advisory: a second window (to read the result) that does not fit is
        # reported, never refused.
        warning = candidate_install.tool_room_warning
        self.assertIsNone(warning({'maxSeconds': 600}, 480))
        self.assertIsNone(warning({'maxSeconds': 900, 'callSeconds': 300}, 300))
        self.assertIn('may not get a turn to read a late tool result', warning({'maxSeconds': 600}, 481))
        self.assertIn('two 600 s model call windows', warning({'maxSeconds': 900, 'callSeconds': 600}, 300))
        self.assertEqual(candidate_install.tool_room({'maxSeconds': 900, 'callSeconds': 600}, 300), 300)
        with self.assertRaisesRegex(ValueError, 'leaves no room'):
            candidate_install.tool_room({'maxSeconds': 900, 'callSeconds': 600}, 301)

    def test_kata_on_openshift_defaults_to_a_longer_tool_window(self):
        # #1194: builds inside a Kata VM over network storage outlast the
        # kind-sized default; only OpenShift with a kata class changes it.
        vm = candidate_install.vm_sandbox_runtime
        self.assertTrue(vm('openshift', 'kata'))
        self.assertTrue(vm('openshift', 'kata-qemu'))
        for platform, runtime_class in (('kind', 'kata'), ('kind', 'ai-sdlc-offline'), ('openshift', 'ai-sdlc-offline'),
                                        ('openshift', 'gvisor'), ('openshift', 'katana'), ('konflux', 'kata'), ('openshift', None)):
            with self.subTest(platform=platform, runtime_class=runtime_class):
                self.assertFalse(vm(platform, runtime_class))
        seconds = candidate_install.sandbox_tool_seconds
        self.assertEqual(seconds({'maxSeconds': 1800, 'callSeconds': 600}), 600)
        self.assertEqual(seconds({'maxSeconds': 1200}), 600)
        # Lowered to the room for one model call, never below the default.
        self.assertEqual(seconds({'maxSeconds': 600}), 540)
        self.assertEqual(seconds({'maxSeconds': 900, 'callSeconds': 600}), 300)
        self.assertEqual(seconds({'maxSeconds': 600, 'callSeconds': 600}), 300)

    def test_offered_tools_need_declared_modules(self):
        manifest = json.loads(MANIFEST.read_text())
        self.assertEqual(candidate_install.manifest_tools(manifest), ['build_test'])
        tools = manifest['tekton']['tools']
        for tekton in ({'tools': tools}, {'tools': tools, 'modules': {}}, {'tools': tools, 'modules': []},
                       {'modules': manifest['tekton']['modules']}, {'modules': manifest['tekton']['modules'], 'tools': {}}):
            with self.subTest(tekton=tekton):
                self.assertEqual(candidate_install.manifest_tools(dict(manifest, tekton=tekton)), [])

    def test_option_requires_tekton_ci_and_a_manifest_with_tools(self):
        with tempfile.TemporaryDirectory() as directory:
            manifest = json.loads(MANIFEST.read_text())
            without_tekton = Path(directory) / 'plain.json'
            without_tekton.write_text(json.dumps({k: v for k, v in manifest.items() if k != 'tekton'}))
            npm_only = Path(directory) / 'npm.json'
            npm_only.write_text(json.dumps(dict(manifest, tekton={'npmDirectories': ['ui'], 'modules': manifest['tekton']['modules'],
                                                                 'tools': [{'name': 'lock', 'pipeline': 'npm-lock-update'}]})))
            no_modules = Path(directory) / 'no-modules.json'
            no_modules.write_text(json.dumps(dict(manifest, tekton={'tools': manifest['tekton']['tools']})))
            scope = ['--repository', REPOSITORY]
            full = ['plan', '--profile', 'verification', '--tekton-ci', '--project-manifest', str(MANIFEST)] + scope
            invalid = [
                (full[:3] + full[4:] + ['--generation-tool-calls', '4'], 'requires --tekton-ci'),
                (['plan', '--profile', 'verification', '--tekton-ci', '--generation-tool-calls', '4'] + scope, 'requires --project-manifest'),
                (['plan', '--profile', 'verification', '--tekton-ci', '--project-manifest', str(without_tekton), '--generation-tool-calls', '4'] + scope,
                 'tekton.tools entry on maven-build-test'),
                (['plan', '--profile', 'verification', '--tekton-ci', '--project-manifest', str(npm_only), '--generation-tool-calls', '4'] + scope,
                 'tekton.tools entry on maven-build-test'),
                (['plan', '--profile', 'verification', '--tekton-ci', '--project-manifest', str(no_modules), '--generation-tool-calls', '4'] + scope,
                 'tekton.tools entry on maven-build-test and its tekton.modules'),
                (['plan', '--profile', 'candidate', '--tekton-ci', '--generation-tool-calls', '4'] + scope, 'requires --project-manifest'),
                (['plan', '--profile', 'shadow', '--tekton-ci', '--generation-tool-calls', '4'] + scope, 'candidate or verification'),
                (['plan', '--tekton-ci', '--generation-tool-calls', '4'] + scope, 'candidate or verification'),
                (['status', '--tekton-ci', '--generation-tool-calls', '4'] + scope, 'plan or local'),
                (full + ['--tekton-ci-repository', 'os-santiago/other', '--generation-tool-calls', '4'], 'include ' + REPOSITORY),
                (full + ['--generation-tool-seconds', '300'], 'requires --generation-tool-calls'),
                (full + ['--generation-tool-calls', '0'], 'from 1 to 8'),
                (full + ['--generation-tool-calls', '9'], 'from 1 to 8'),
                (full + ['--generation-tool-calls', '4', '--generation-tool-seconds', '119'], 'from 120 to 900'),
                (full + ['--generation-tool-calls', '4', '--generation-tool-seconds', '901'], 'from 120 to 900'),
            ]
            with patch.object(install, 'tools') as tools:
                for argv, message in invalid:
                    with self.subTest(argv=argv), self.assertRaisesRegex(ValueError, message):
                        install.main(argv)
                tools.assert_not_called()
            # The room check runs on the selected budget before any tool or cluster call.
            rendered = []
            with patch.object(install, 'tools', return_value={'helm': 'helm'}), \
                 patch.object(install, 'run', side_effect=lambda command, **_: rendered.append(command)), \
                 self.assertRaisesRegex(ValueError, 'leaves no room'):
                install.main(full + ['--generation-tool-calls', '4', '--generation-tool-seconds', '541'])
            self.assertEqual(rendered, [])

    def test_a_rotation_run_repeats_the_installed_budget_for_a_manifest_without_tools(self):
        """#1689: repository rotate's installer run (--rotation-intent)
        repeats the installed budget for a target whose manifest offers no
        tool; every other run still needs tekton.tools. The run reaches the
        tool cache (the first step after option checks), and local_gate binds
        --rotation-intent to the live intent before any cluster effect."""
        with tempfile.TemporaryDirectory() as directory:
            manifest = json.loads(MANIFEST.read_text())
            without_tekton = Path(directory) / 'plain.json'
            without_tekton.write_text(json.dumps({k: v for k, v in manifest.items() if k != 'tekton'}))
            argv = ['plan', '--profile', 'verification', '--tekton-ci', '--project-manifest', str(without_tekton),
                    '--repository', REPOSITORY, '--generation-tool-calls', '4', '--generation-tool-seconds', '600',
                    '--generation-seconds', '900']

            class Reached(Exception):
                pass
            with patch.object(install, 'tools', side_effect=Reached) as tools:
                with self.assertRaisesRegex(ValueError, 'tekton.tools entry on maven-build-test'):
                    install.main(argv)
                tools.assert_not_called()
                with self.assertRaises(Reached):
                    install.main(argv + ['--rotation-intent', 'f' * 64])
                # The other tool checks still apply under a rotation.
                with self.assertRaisesRegex(ValueError, 'requires --tekton-ci'):
                    install.main([a for a in argv if a != '--tekton-ci'] + ['--rotation-intent', 'f' * 64])
                with self.assertRaisesRegex(ValueError, 'requires --project-manifest'):
                    install.main(argv[:4] + argv[6:] + ['--rotation-intent', 'f' * 64])

    def test_reinstall_keeps_the_recorded_tool_budget(self):
        recorded = candidate_install.apply_generation_tools(self.values(), 4, 300)
        default = self.values()
        other = candidate_install.apply_generation_tools(self.values(), 4, 400)
        def installed(values):
            return patch.object(install, 'run', return_value=subprocess.CompletedProcess(
                [], 0, json.dumps({'data': {'config.json': values['candidate']['configJSON']}})))
        with installed(recorded):
            candidate_install.require_unchanged_tool_budget(['kubectl'], recorded)
            # Omitting the option would turn installed tools off: refused.
            for desired in (default, other):
                with self.subTest(desired=desired['candidate'].get('generatorTools')), \
                     self.assertRaisesRegex(ValueError, 'generator tool budget differs.*requires a reinstallation'):
                    candidate_install.require_unchanged_tool_budget(['kubectl'], desired)
        with installed(default):
            candidate_install.require_unchanged_tool_budget(['kubectl'], default)
            # Turning tools on in an existing installation is a budget change too.
            with self.assertRaisesRegex(ValueError, 'generator tool budget differs.*requires a reinstallation'):
                candidate_install.require_unchanged_tool_budget(['kubectl'], recorded)
        for bad in ({'calls': 0, 'seconds': 300}, {'calls': 9, 'seconds': 300}, {'calls': 4, 'seconds': 119},
                    {'calls': 4, 'seconds': 601}, {'calls': True, 'seconds': 300}, {'calls': 4},
                    {'calls': 4, 'seconds': 300, 'extra': 1}, [], 'on'):
            config = json.loads(recorded['candidate']['configJSON'])
            config['profile']['tools'] = bad
            broken = {'candidate': {'configJSON': json.dumps(config)}}
            with self.subTest(tools=bad), installed(broken), self.assertRaisesRegex(ValueError, 'malformed'):
                candidate_install.require_unchanged_tool_budget(['kubectl'], recorded)

    def test_reconcile_keeps_the_recorded_window_instead_of_the_kata_default(self):
        # #1194: an installation recorded at 300 s, reconciled on Kata without
        # --generation-tool-seconds, keeps 300 s; a first installation (no
        # recorded configuration) gets the computed default.
        def installed(values):
            return patch.object(install, 'run', return_value=subprocess.CompletedProcess(
                [], 0, json.dumps({'data': {'config.json': values['candidate']['configJSON']}}) if values else ''))
        budget = {'generation_seconds': 1800}
        recorded = candidate_install.apply_generation_tools(self.values(**budget), 4, 300)
        desired = candidate_install.apply_generation_tools(self.values(**budget), 4, 600)
        with installed(recorded):
            self.assertEqual(candidate_install.keep_recorded_tool_seconds(['kubectl'], desired, (4, 600)), 300)
            self.assertEqual(json.loads(desired['candidate']['configJSON'])['profile']['tools'], {'calls': 4, 'seconds': 300})
            candidate_install.require_unchanged_tool_budget(['kubectl'], desired)
        first = candidate_install.apply_generation_tools(self.values(**budget), 4, 600)
        with installed(None):
            self.assertEqual(candidate_install.keep_recorded_tool_seconds(['kubectl'], first, (4, 600)), 600)
            self.assertEqual(json.loads(first['candidate']['configJSON'])['profile']['tools'], {'calls': 4, 'seconds': 600})
            candidate_install.require_unchanged_tool_budget(['kubectl'], first)
        # An installation without tools keeps refusing tools turned on.
        plain = self.values(**budget)
        with installed(plain):
            self.assertEqual(candidate_install.keep_recorded_tool_seconds(['kubectl'], first, (4, 600)), 600)
            with self.assertRaisesRegex(ValueError, 'generator tool budget differs'):
                candidate_install.require_unchanged_tool_budget(['kubectl'], first)

    def local_order(self, *options):
        """The order of Tekton CI and the runtime chart in a local install.

        Drives install.main through a first local verification install with
        every cluster, credential and node effect faked, records the Tekton CI
        install and the Helm upgrade, and stops at the Helm upgrade."""
        class ChartApplied(Exception):
            pass
        events = []
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory) / 'ai-sdlc' / 'order-fixture'
            def run(command, **kwargs):
                argv = [str(v) for v in command]
                if argv[:3] == ['kind', 'get', 'clusters']:
                    return subprocess.CompletedProcess(argv, 0, '')
                if argv[:3] == ['kind', 'export', 'kubeconfig']:
                    (state / 'kubeconfig').write_text('fixture only\n')
                if 'kube-system' in argv and 'jsonpath={.metadata.uid}' in argv:
                    return subprocess.CompletedProcess(argv, 0, 'fixture-uid')
                if argv[0] == 'helm' and 'upgrade' in argv:
                    events.append('chart')
                    raise ChartApplied()
                return subprocess.CompletedProcess(argv, 0, '')
            def tekton(*_args, **_kwargs):
                events.append('tekton-ci')
                return {'ready': True}
            identities = {'authority': {'policyJSON': json.dumps({'repository': REPOSITORY})}}
            with patch.dict(os.environ, XDG_STATE_HOME=directory), \
                 patch.object(install, 'tools', return_value={name: name for name in ('helm', 'kind', 'kubectl')}), \
                 patch.object(install.shutil, 'which', return_value='/fixture/provider'), \
                 patch.object(install, 'host_prerequisites'), patch.object(install, 'run', side_effect=run), patch.object(install, 'resource_preflight', return_value=None), \
                 patch.object(install.kind_nodes, 'validate_options', return_value=None), \
                 patch.object(install, 'shadow_intake_config', return_value={}), \
                 patch.object(install, 'configure_identities', return_value=identities), \
                 patch.object(candidate_install, 'model_credentials', return_value='1'), \
                 patch.object(candidate_install, 'review_credentials'), \
                 patch.object(candidate_install, 'apply_source_credential'), \
                 patch.object(candidate_install, 'api_cidrs', return_value=['10.96.0.1/32']), \
                 patch('offline_runtime.install'), \
                 patch.object(tekton_ci_install, 'install', side_effect=tekton), \
                 contextlib.redirect_stderr(io.StringIO()), self.assertRaises(ChartApplied):
                install.main(['local', '--cluster', 'order-fixture', '--provider', 'podman', '--profile', 'verification',
                              '--repository', REPOSITORY, '--project-manifest', str(MANIFEST), '--tekton-ci',
                              '--independent-review', *options])
        return events

    def test_tekton_ci_admission_precedes_the_chart_grant_with_generator_tools(self):
        # The chart grants the execution controller its ai-sdlc-ci Role; with
        # generator tools Tekton CI (namespace, quotas and the admission
        # policies that bound the Role) is installed before that grant.
        self.assertEqual(self.local_order('--generation-tool-calls', '4'), ['tekton-ci', 'chart'])
        # Without tools the runtime still comes first, so a Tekton failure
        # leaves it intact.
        self.assertEqual(self.local_order(), ['chart'])

    def plan_render(self, *options, steps='32'):
        """The installer's own plan render through the real chart."""
        import yaml
        with tempfile.TemporaryDirectory() as directory:
            upstream = Path(directory) / 'upstream.json'
            upstream.write_text(json.dumps(UPSTREAM))
            rendered = []
            def run(command, **kwargs):
                argv = [str(v) for v in command]
                self.assertEqual(argv[1], 'template')
                result = subprocess.run([helm()] + argv[1:], capture_output=True, text=True)
                self.assertEqual(result.returncode, 0, result.stderr)
                rendered.append(result.stdout)
                return result
            output = io.StringIO()
            with patch.object(install, 'tools', return_value={'helm': 'helm'}), patch.object(install, 'run', side_effect=run), \
                 contextlib.redirect_stdout(output):
                self.assertEqual(install.main(['plan', '--profile', 'verification', '--repository', REPOSITORY,
                                               '--project-manifest', str(MANIFEST), '--tekton-ci', '--independent-review',
                                               '--publication', '--model-upstream', str(upstream), '--generation-seconds', '900',
                                               '--generation-steps', steps, *options]), 0)
        return [d for d in yaml.safe_load_all(rendered[0]) if d], json.loads(output.getvalue())

    def test_full_install_render_accepts_the_64_call_cap(self):
        # #1003 (48 under #968): --generation-steps 64 renders 64 calls with 64
        # calls' worth of request (128 KiB) and response (256 KiB) bytes, 48
        # still renders the bytes it rendered before, and 65 is refused before
        # any tool runs.
        if helm() is None:
            self.skipTest('helm required')
        for steps, input_bytes, output_bytes in (('48', 6291456, 12582912), ('64', 8388608, 16777216)):
            with self.subTest(steps=steps):
                docs, _ = self.plan_render(steps=steps)
                execution = next(d for d in docs if d['kind'] == 'ConfigMap' and d['metadata']['name'] == 'ai-sdlc-execution')
                config = json.loads(execution['data']['config.json'])
                self.assertEqual(config['profile']['maxSteps'], int(steps))
                self.assertEqual(config['model'], {'Limits': {'Calls': int(steps), 'InputBytes': input_bytes, 'OutputBytes': output_bytes},
                                                   'ResponseLimit': 262144})
        with self.assertRaisesRegex(ValueError, 'from 24 to 64'):
            self.plan_render(steps='65')

    def test_openshift_kata_plan_selects_the_sandbox_tool_window(self):
        # #1194: on OpenShift with the kata class an omitted
        # --generation-tool-seconds selects 600 s within the budget; an
        # explicit value wins, and a budget without room keeps 300.
        if helm() is None:
            self.skipTest('helm required')
        openshift = ('--platform', 'openshift', '--kubeconfig', '/nonexistent/kubeconfig', '--context', 'admin',
                     '--runtime-class', 'kata', '--generation-tool-calls', '4')
        for extra, expected in ((('--generation-seconds', '1800'), 600), ((), 300),
                                (('--generation-seconds', '1800', '--generation-tool-seconds', '240'), 240)):
            with self.subTest(extra=extra):
                docs, plan = self.plan_render(*openshift, *extra)
                self.assertEqual(plan['generatorTools']['seconds'], expected)
                execution = next(d for d in docs if d['kind'] == 'ConfigMap' and d['metadata']['name'] == 'ai-sdlc-execution')
                self.assertEqual(json.loads(execution['data']['config.json'])['profile']['tools'], {'calls': 4, 'seconds': expected})
        # kind keeps the generic default with the same budget.
        _, plan = self.plan_render('--generation-tool-calls', '4', '--generation-seconds', '1800')
        self.assertEqual(plan['generatorTools']['seconds'], 300)

    def test_full_install_render_offers_the_manifest_tools(self):
        if helm() is None:
            self.skipTest('helm required')
        docs, plan = self.plan_render('--generation-tool-calls', '4')
        # The live shape (600 s windows in 900 s) is installed with a warning.
        warning = plan['generatorTools'].pop('warning')
        self.assertIn('may not get a turn to read a late tool result', warning)
        self.assertEqual(plan['generatorTools'], {'calls': 4, 'seconds': 300, 'tools': ['build_test']})
        execution = next(d for d in docs if d['kind'] == 'ConfigMap' and d['metadata']['name'] == 'ai-sdlc-execution')
        config = json.loads(execution['data']['config.json'])
        self.assertEqual(config['profile']['tools'], {'calls': 4, 'seconds': 300})
        self.assertEqual(json.loads(RENDERED.read_text()), {'profile': config['profile'], 'model': config['model']},
                         'regenerate ' + str(RENDERED.relative_to(install.ROOT)) + ' from this render')
        # The manifest the policy binds is mounted with its tekton.tools.
        project = next(d for d in docs if d['kind'] == 'ConfigMap' and d['metadata']['name'].startswith('ai-sdlc-project-'))
        [manifest] = project['data'].values()
        self.assertEqual(json.loads(manifest), json.loads(MANIFEST.read_text()))
        # The execution controller may run the catalog in the CI namespace.
        tools = {(d['kind'], d['metadata']['namespace']): d for d in docs if d['metadata']['name'] == 'ai-sdlc-generator-tools'}
        self.assertEqual(set(tools), {('Role', 'ai-sdlc-ci'), ('RoleBinding', 'ai-sdlc-ci')})
        self.assertEqual(tools[('RoleBinding', 'ai-sdlc-ci')]['subjects'][0]['name'], 'ai-sdlc-execution-controller')
        # Only the review gateway (beside the verifier) narrows the model's
        # tools; the generator's gateway passes mcp__ai-sdlc__build_test through.
        narrowed = [d['metadata']['name'] for d in docs if d['kind'] == 'Deployment'
                    for c in d['spec']['template']['spec']['containers'] for e in c.get('env', [])
                    if e['name'] == 'AI_SDLC_MODEL_GATEWAY_TOOLS']
        self.assertEqual(narrowed, ['ai-sdlc-verifier'])
        # Without the option the same installation renders no tools at all.
        plain, plan = self.plan_render()
        self.assertNotIn('generatorTools', plan)
        self.assertFalse([d for d in plain if d['metadata']['name'] == 'ai-sdlc-generator-tools'])
        config = json.loads(next(d for d in plain if d['kind'] == 'ConfigMap'
                                 and d['metadata']['name'] == 'ai-sdlc-execution')['data']['config.json'])
        self.assertNotIn('tools', config['profile'])


if __name__ == '__main__':
    unittest.main()
