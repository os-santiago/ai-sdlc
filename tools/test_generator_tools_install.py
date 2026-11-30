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

    def test_budget_leaves_room_for_model_calls(self):
        # Default window (60 s) in 600 s: one tool call may take up to 540 s.
        candidate_install.apply_generation_tools(self.values(), 8, 540)
        with self.assertRaisesRegex(ValueError, 'lower it to 540'):
            candidate_install.apply_generation_tools(self.values(), 8, 541)
        # A model upstream with a 600 s window in 900 s leaves 300 s per tool call.
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'upstream.json'
            path.write_text(json.dumps(UPSTREAM))
            def upstream():
                return candidate_install.apply_model_upstream(
                    self.values(generation_seconds=900, generation_steps=32, model_upstream=True), path)
            candidate_install.apply_generation_tools(upstream(), 4, 300)
            with self.assertRaisesRegex(ValueError, 'leaves no room for a model call.*lower it to 300'):
                candidate_install.apply_generation_tools(upstream(), 4, 301)
        # At most half the steps and model calls go to tools (each needs a
        # model call to request it and another to read its result).
        values = self.values()
        config = json.loads(values['candidate']['configJSON'])
        config['model']['Limits']['Calls'] = 6
        values['candidate']['configJSON'] = json.dumps(config)
        candidate_install.apply_generation_tools(copy_values(values), 3, 300)
        with self.assertRaisesRegex(ValueError, 'too few steps or model calls'):
            candidate_install.apply_generation_tools(copy_values(values), 4, 300)

    def test_option_requires_tekton_ci_and_a_manifest_with_tools(self):
        with tempfile.TemporaryDirectory() as directory:
            manifest = json.loads(MANIFEST.read_text())
            without_tekton = Path(directory) / 'plain.json'
            without_tekton.write_text(json.dumps({k: v for k, v in manifest.items() if k != 'tekton'}))
            npm_only = Path(directory) / 'npm.json'
            npm_only.write_text(json.dumps(dict(manifest, tekton={'npmDirectories': ['ui'], 'modules': manifest['tekton']['modules'],
                                                                 'tools': [{'name': 'lock', 'pipeline': 'npm-lock-update'}]})))
            scope = ['--repository', REPOSITORY]
            full = ['plan', '--profile', 'verification', '--tekton-ci', '--project-manifest', str(MANIFEST)] + scope
            invalid = [
                (full[:3] + full[4:] + ['--generation-tool-calls', '4'], 'requires --tekton-ci'),
                (['plan', '--profile', 'verification', '--tekton-ci', '--generation-tool-calls', '4'] + scope, 'requires --project-manifest'),
                (['plan', '--profile', 'verification', '--tekton-ci', '--project-manifest', str(without_tekton), '--generation-tool-calls', '4'] + scope,
                 'tekton.tools entry on maven-build-test'),
                (['plan', '--profile', 'verification', '--tekton-ci', '--project-manifest', str(npm_only), '--generation-tool-calls', '4'] + scope,
                 'tekton.tools entry on maven-build-test'),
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

    def test_ci_namespace_is_prepared_owned_before_the_runtime_chart(self):
        applied = []
        def run(command, **kwargs):
            argv = [str(v) for v in command]
            if 'create' in argv and '--dry-run=client' in argv:
                # kubectl's own conversion of the reviewed namespace manifest.
                self.assertIn('kind: Namespace', kwargs['input'])
                return subprocess.CompletedProcess(argv, 0, json.dumps(
                    {'apiVersion': 'v1', 'kind': 'Namespace', 'metadata': {'name': 'ai-sdlc-ci', 'labels': {'pod-security.kubernetes.io/enforce': 'restricted'}}}))
            if 'get' in argv:
                return subprocess.CompletedProcess(argv, 0, current)
            if 'apply' in argv:
                applied.append(json.loads(kwargs['input']))
                return subprocess.CompletedProcess(argv, 0, '')
            raise AssertionError(argv)
        for current in ('', json.dumps({'metadata': {'annotations': {tekton_ci_install.OWNER_ANNOTATION: 'fixture-uid'}}})):
            applied.clear()
            self.assertEqual(tekton_ci_install.prepare_namespace(run, ['kubectl'], 'fixture-uid'), 'ai-sdlc-ci')
            [document] = applied
            [namespace] = document['items']
            self.assertEqual(namespace['metadata']['annotations'], {tekton_ci_install.OWNER_ANNOTATION: 'fixture-uid'})
            self.assertEqual(namespace['metadata']['labels'][tekton_ci_install.OWNER_LABEL], 'owned')
        current = json.dumps({'metadata': {'annotations': {}}})
        applied.clear()
        with self.assertRaisesRegex(ValueError, 'not owned by this installation'):
            tekton_ci_install.prepare_namespace(run, ['kubectl'], 'fixture-uid')
        self.assertEqual(applied, [])

    def plan_render(self, *options):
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
                                               '--generation-steps', '32', *options]), 0)
        return [d for d in yaml.safe_load_all(rendered[0]) if d], json.loads(output.getvalue())

    def test_full_install_render_offers_the_manifest_tools(self):
        if helm() is None:
            self.skipTest('helm required')
        docs, plan = self.plan_render('--generation-tool-calls', '4')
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


def copy_values(values):
    return json.loads(json.dumps(values))


if __name__ == '__main__':
    unittest.main()
