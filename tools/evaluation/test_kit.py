"""Tests of the evaluation kit front end (kit.py): configuration schema, plan,
--check, resume and the hash-pinned Ansible bootstrap. Playbooks are replaced
by a stub ansible-playbook; nothing reaches GitHub, a cluster or PyPI."""
import contextlib
import io
import json
import os
from pathlib import Path
import re
import shutil
import sys
import tempfile
import unittest
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))
import kit  # noqa: E402

try:
    import jsonschema
except ImportError:  # the evaluation workflow runs without third-party packages
    jsonschema = None

REVISION = 'a' * 40
STUB_ANSIBLE = r'''
import json, os, sys
from pathlib import Path
playbook = Path(sys.argv[1]).stem
variables = json.loads(Path(sys.argv[3][1:]).read_text())
role = variables.get('ai_sdlc_eval_role')
key = playbook if role is None else role + '/' + playbook
with open(os.environ['STUB_ANSIBLE_LOG'], 'a') as log:
    log.write(json.dumps({'phase': key, 'cwd': os.getcwd(), 'config': os.environ.get('ANSIBLE_CONFIG')}) + '\n')
print('stub ran ' + key)
if os.environ.get('STUB_FAIL') == key:
    sys.exit(4)
if playbook == 'cluster':
    state = Path(os.environ['XDG_STATE_HOME']) / 'ai-sdlc' / variables['ai_sdlc_cluster']
    state.mkdir(parents=True, exist_ok=True)
    (state / 'ownership.json').write_text(json.dumps({'clusterUID': os.environ['STUB_UID']}))
if playbook == 'report':
    report = Path(variables['ai_sdlc_eval_cell_dir']) / 'report'
    report.mkdir(parents=True, exist_ok=True)
    (report / 'eval-report.json').write_text(json.dumps({'denominator': {'seeded': 4, 'triggered': 4, 'finished': 4,
                                                                         'scoredPass': 3, 'scoredFail': 1}}))
'''


def sample(**change):
    config = {
        'apiVersion': 'ai-sdlc.io/evaluation/v1', 'kind': 'Evaluation', 'runId': 'r1',
        'release': {'revision': REVISION, 'imagesLock': 'images/images.lock.json'},
        'owner': 'os-santiago', 'corpus': {'version': 'v1', 'roles': ['go', 'java']},
        'model': {'upstream': 'upstream.json', 'credentialFile': 'credential', 'cell': 'hosted-api'},
        'cluster': {'name': 'ai-sdlc-eval-t', 'provider': 'podman', 'workers': 2},
        'run': {'attempts': 2, 'timeoutMinutes': 15, 'settleMinutes': 5}, 'output': 'out',
    }
    config.update(change)
    return config


class Base(unittest.TestCase):
    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp(prefix='ai-sdlc-kit-'))
        self.addCleanup(shutil.rmtree, self.tmp, ignore_errors=True)
        (self.tmp / 'images').mkdir()
        (self.tmp / 'images/images.lock.json').write_text(json.dumps({'image': {'tag': REVISION}}))
        (self.tmp / 'upstream.json').write_text('{}')
        (self.tmp / 'credential').write_text('not read by the kit')
        self.environ = {'HOME': str(self.tmp / 'home'), 'XDG_STATE_HOME': str(self.tmp / 'state'),
                        'XDG_CACHE_HOME': str(self.tmp / 'cache'), 'PATH': os.environ['PATH'],
                        'STUB_ANSIBLE_LOG': str(self.tmp / 'ansible.jsonl'), 'STUB_UID': 'uid-1'}

    def write(self, config, name='eval.json'):
        path = self.tmp / name
        path.write_text(json.dumps(config))
        return path

    def main(self, *argv, environ=None):
        out, err = io.StringIO(), io.StringIO()
        with contextlib.redirect_stderr(err):
            code = kit.main(list(argv), out=out, environ=environ or self.environ)
        self.out, self.err = out.getvalue(), err.getvalue()
        return code


class Schema(Base):
    SCHEMA = json.loads(kit.SCHEMA.read_text())

    def assert_valid(self, config):
        kit.validate(config, self.SCHEMA)
        if jsonschema:
            jsonschema.validate(config, self.SCHEMA)

    def assert_invalid(self, config, message):
        with self.assertRaisesRegex(kit.KitError, message):
            kit.validate(config, self.SCHEMA)
        if jsonschema:
            with self.assertRaises(jsonschema.ValidationError):
                jsonschema.validate(config, self.SCHEMA)

    @unittest.skipUnless(jsonschema, 'jsonschema not installed')
    def test_schema_is_a_valid_draft_2020_12_schema(self):
        jsonschema.Draft202012Validator.check_schema(self.SCHEMA)

    def test_examples_and_minimal_configs_are_valid(self):
        self.assert_valid(json.loads((kit.ROOT / 'examples/evaluation.json').read_text()))
        self.assert_valid(sample())
        minimal = sample(release={'revision': REVISION}, run={})
        minimal['cluster'] = {'name': 'ai-sdlc-eval-t'}
        del minimal['model']['credentialFile']
        self.assert_valid(minimal)
        self.assert_valid(sample(release={'revision': REVISION, 'imagesRun': 46447049629, 'tag': 'v0.1.0-alpha.1'},
                                 install={'flags': {'timeout': '25m', 'generation-steps': 32, 'admission-feedback': True},
                                          'roleFlags': {'java': {'tekton-ci': False}}}))

    def test_invalid_configs_are_refused(self):
        cases = [
            (sample(apiVersion='ai-sdlc.io/evaluation/v2'), r'\$\.apiVersion: must be'),
            (sample(extra=1), 'unknown field extra'),
            (sample(runId='Run_1'), r'\$\.runId: does not match'),
            (sample(release={'revision': REVISION[:39]}), r'\$\.release\.revision'),
            (sample(release={'revision': REVISION, 'imagesLock': 'l.json', 'imagesRun': 1}), 'set at most one of imagesLock, imagesRun'),
            (sample(owner='OS-Santiago'), r'\$\.owner'),
            (sample(corpus={'version': 'v1', 'roles': []}), 'wrong number of items'),
            (sample(corpus={'version': 'v1', 'roles': ['go', 'go']}), 'items must be unique'),
            (sample(corpus={'version': 'v1', 'roles': ['rust']}), r'roles\[0\]: must be one of'),
            (sample(corpus={'version': 'v2', 'roles': ['go']}), r'\$\.corpus\.version'),
            (sample(model={'upstream': 'u.json', 'cell': 'Hosted'}), r'\$\.model\.cell'),
            (sample(model={'cell': 'hosted-api'}), 'upstream is required'),
            (sample(model={'upstream': 'u\n.json', 'cell': 'x'}), r'\$\.model\.upstream: does not match'),
            # Only ai-sdlc-eval-* clusters are recreated; never another workflow's cluster.
            (sample(cluster={'name': 'ai-sdlc-quarkus'}), r'\$\.cluster\.name: does not match'),
            (sample(cluster={'name': 'ai-sdlc-eval-' + 'x' * 24}), r'\$\.cluster\.name'),
            (sample(cluster={'name': 'ai-sdlc-eval-t', 'workers': 9}), 'at most 8'),
            (sample(cluster={'name': 'ai-sdlc-eval-t', 'hostAllowlist': {'enabled': 'yes'}}), 'expected boolean'),
            (sample(run={'attempts': 0}), 'at least 1'),
            (sample(run={'timeoutMinutes': 1.5}), 'expected integer'),
            (sample(install={'flags': {'Bad': True}}), "key 'Bad': does not match"),
            (sample(install={'flags': {'timeout': {'m': 25}}}), 'expected string or integer or boolean'),
            (sample(install={'roleFlags': {'rust': {}}}), 'unknown field rust'),
            (sample(output=''), 'length out of range'),
        ]
        for config, message in cases:
            with self.subTest(message=message):
                self.assert_invalid(config, message)
        config = sample()
        del config['output']
        self.assert_invalid(config, 'output is required')

    def test_unsupported_schema_keywords_are_refused(self):
        with self.assertRaisesRegex(kit.KitError, 'unsupported keywords: oneOf'):
            kit.validate({}, {'oneOf': [{}]})
        with self.assertRaisesRegex(kit.KitError, 'Unsupported schema reference'):
            kit.validate({}, {'$ref': 'https://example.invalid/schema'})

    def test_duplicate_keys_and_non_json_are_refused(self):
        path = self.tmp / 'dup.json'
        path.write_text('{"runId": "a", "runId": "b"}')
        with self.assertRaisesRegex(kit.KitError, 'Duplicate key'):
            kit.load_config(path)
        path.write_text('{')
        with self.assertRaisesRegex(kit.KitError, 'not JSON'):
            kit.load_config(path)


class Resolve(Base):
    def plan(self, config=None, head=REVISION):
        config = config or sample()
        return kit.resolve(config, self.write(config), self.environ, head=head)

    def test_plan_has_one_cell_per_role_in_order(self):
        plan = self.plan()
        self.assertEqual([p['key'] for p in plan['phases']],
                         ['images', 'go/corpus', 'go/cluster', 'go/run', 'go/report',
                          'java/corpus', 'java/cluster', 'java/caches', 'java/run', 'java/report'])
        self.assertEqual(plan['output'], str(self.tmp / 'out'))
        go = plan['phases'][1]['vars']
        self.assertEqual(go['ai_sdlc_eval_manifest'], str(self.tmp / 'out/repositories/ai-sdlc-eval-go-r1.project.json'))
        self.assertEqual((go['ai_sdlc_cluster_action'], go['ai_sdlc_confirm_destroy']), ('recreate', 'ai-sdlc-eval-t'))
        self.assertEqual(go['ai_sdlc_images_mode'], 'release-lock')
        self.assertEqual(go['ai_sdlc_images_lock'], str(self.tmp / 'images/images.lock.json'))
        self.assertFalse(go['ai_sdlc_source_checkout'])
        self.assertFalse(go['ai_sdlc_allowlist_during_install'])
        flags = go['ai_sdlc_install_flags']
        self.assertEqual((flags['model-upstream'], flags['model-credential-file'], flags['workers']),
                         (str(self.tmp / 'upstream.json'), str(self.tmp / 'credential'), 2))
        self.assertNotIn('tekton-ci', flags)
        self.assertNotIn('repository', flags)
        java = plan['phases'][6]['vars']
        self.assertTrue(java['ai_sdlc_install_flags']['tekton-ci'])
        self.assertEqual(java['ai_sdlc_tekton_project'], str(self.tmp / 'out/repositories/ai-sdlc-eval-java-r1.tekton-project.json'))
        self.assertEqual(java['ai_sdlc_tekton_cache_repository'], 'os-santiago/ai-sdlc-eval-java-r1')
        self.assertEqual(plan['cells'][1]['issues'], ['java-villain-power-list'])

    def test_run_mode_images_worktree_and_allowlist(self):
        config = sample(release={'revision': REVISION, 'imagesRun': 7})
        config['cluster']['hostAllowlist'] = {'enabled': True, 'keep': ['10.89.0.1'], 'pruneNetwork': '10.89.0.0/24'}
        plan = self.plan(config, head='b' * 40)
        variables = plan['phases'][1]['vars']
        self.assertEqual((variables['ai_sdlc_images_mode'], variables['ai_sdlc_images_run_id']), ('run', '7'))
        self.assertEqual(variables['ai_sdlc_images_lock'], str(self.tmp / 'out/images/images.lock.json'))
        # Another checkout revision: the tools run from a worktree at the release.
        self.assertTrue(variables['ai_sdlc_source_checkout'])
        self.assertEqual(variables['ai_sdlc_source_worktree'], str(self.tmp / 'out/source'))
        self.assertEqual((variables['ai_sdlc_allowlist_during_install'], variables['ai_sdlc_allowlist_prune'],
                          variables['ai_sdlc_allowlist_keep']), (True, True, ['10.89.0.1']))

    def test_role_flags_override_and_reserved_flags_are_refused(self):
        plan = self.plan(sample(install={'flags': {'merge': False, 'timeout': '25m'},
                                         'roleFlags': {'java': {'dependency-proxy': False}}}))
        java = plan['phases'][6]['vars']['ai_sdlc_install_flags']
        self.assertEqual((java['merge'], java['timeout'], java['dependency-proxy']), (False, '25m', False))
        self.assertNotIn('--merge', plan['cells'][0]['installer'])
        for name in kit.RESERVED_FLAGS:
            with self.subTest(flag=name), self.assertRaisesRegex(kit.KitError, 'dedicated fields'):
                self.plan(sample(install={'roleFlags': {'go': {name: 'x'}}}))

    def test_missing_files_are_refused_without_reading_them(self):
        (self.tmp / 'credential').unlink()
        with self.assertRaisesRegex(kit.KitError, 'model.credentialFile .* is not a file'):
            self.plan()
        with self.assertRaisesRegex(kit.KitError, 'release.imagesLock .* is not a file'):
            self.plan(sample(release={'revision': REVISION, 'imagesLock': 'nope.json'},
                             model={'upstream': 'upstream.json', 'cell': 'x'}))

    def test_release_tag_must_resolve_to_the_revision(self):
        config = sample(release={'revision': REVISION, 'imagesLock': 'images/images.lock.json', 'tag': 'v9.9.9'})
        with mock.patch.object(kit, 'git', side_effect=lambda *a: 'b' * 40 if a[0] == 'rev-parse' and a[-1].startswith('v') else REVISION):
            with self.assertRaisesRegex(kit.KitError, 'is b{40}, not release.revision'):
                self.plan(config, head=None)
        with mock.patch.object(kit, 'git', return_value=None):
            with self.assertRaisesRegex(kit.KitError, 'not in this checkout'):
                self.plan(config, head=None)


class Check(Base):
    def test_check_prints_the_full_plan_and_changes_nothing(self):
        config = self.write(sample())
        venv = self.tmp / 'venv'
        self.assertEqual(self.main('--config', str(config), '--check', '--venv', str(venv)), 0, self.err)
        for key in ('images', 'go/corpus', 'go/cluster', 'go/run', 'go/report', 'java/caches', 'java/report'):
            self.assertRegex(self.out, r'\n +\d+ %s +pending +ansible-playbook ' % re.escape(key))
        self.assertIn('python3 tools/evaluation/eval_repos.py install --manifest %s -- local --cluster ai-sdlc-eval-t'
                      % (self.tmp / 'out/repositories/ai-sdlc-eval-go-r1.project.json'), self.out)
        self.assertIn('cell go: os-santiago/ai-sdlc-eval-go-r1, issues go-power-of-two (delivered)', self.out)
        self.assertIn('would be created with pip --require-hashes', self.out)
        self.assertNotIn('not read by the kit', self.out)
        self.assertFalse((self.tmp / 'out').exists())
        self.assertFalse(venv.exists())
        self.assertFalse((self.tmp / 'ansible.jsonl').exists())

    def test_check_refuses_an_invalid_config(self):
        self.assertEqual(self.main('--config', str(self.write(sample(cluster={'name': 'ai-sdlc-quarkus'}))), '--check'), 1)
        self.assertIn('cluster.name', self.err)

    def test_check_shows_finished_phases(self):
        config = self.write(sample())
        plan = kit.resolve(sample(), config, self.environ)
        (self.tmp / 'out').mkdir()
        kit.write_json(self.tmp / 'out/state.json', {'version': kit.STATE_VERSION, 'identity': plan['identity'],
                                                    'phases': {'images': {'result': 'done'}}})
        self.assertEqual(self.main('--config', str(config), '--check'), 0, self.err)
        self.assertRegex(self.out, r' 1 images +done ')


class Run(Base):
    def setUp(self):
        super().setUp()
        stub = self.tmp / 'ansible-playbook'
        stub.write_text('#!' + sys.executable + '\n' + STUB_ANSIBLE)
        stub.chmod(0o755)
        self.config = self.write(sample())
        self.args = ['--config', str(self.config), '--ansible-playbook', str(stub)]

    def ran(self):
        log = self.tmp / 'ansible.jsonl'
        phases = [json.loads(line)['phase'] for line in log.read_text().splitlines()] if log.exists() else []
        log.unlink(missing_ok=True)
        return phases

    def state(self):
        return json.loads((self.tmp / 'out/state.json').read_text())

    def test_a_run_writes_the_report_directory_and_timestamps_every_phase(self):
        self.assertEqual(self.main(*self.args), 0, self.err)
        self.assertEqual(self.ran(), ['images', 'go/corpus', 'go/cluster', 'go/run', 'go/report',
                                      'java/corpus', 'java/cluster', 'java/caches', 'java/run', 'java/report'])
        out = self.tmp / 'out'
        events = json.loads((out / 'timeline.json').read_text())['events']
        for phase in ('images', 'go/run', 'java/report'):
            starts = [e for e in events if e['phase'] == phase and e['event'] == 'start']
            ends = [e for e in events if e['phase'] == phase and e['event'] == 'end']
            self.assertEqual(len(starts), 1)
            self.assertEqual(ends[0]['result'], 'done')
            self.assertRegex(starts[0]['at'], r'^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$')
        self.assertIn('| go | os-santiago/ai-sdlc-eval-go-r1 | 4 | 4 | 4 | 3 | - | 1 |', (out / 'index.md').read_text())
        self.assertIn('stub ran go/run', (out / 'logs/04-go-run.log').read_text())
        variables = json.loads((out / 'go/ansible-vars.json').read_text())
        self.assertEqual(variables['ai_sdlc_eval_role'], 'go')
        self.assertNotIn('not read by the kit', json.dumps(variables))
        self.assertEqual(oct((out / 'go/ansible-vars.json').stat().st_mode & 0o777), '0o600')
        self.assertEqual(self.state()['phases']['go/cluster']['clusterUID'], 'uid-1')

    def test_a_rerun_resumes_after_the_failed_phase_and_then_does_nothing(self):
        self.assertEqual(self.main(*self.args, environ=dict(self.environ, STUB_FAIL='go/run')), 1)
        self.assertIn('phase go/run failed (exit 4)', self.err)
        self.assertEqual(self.ran(), ['images', 'go/corpus', 'go/cluster', 'go/run'])
        self.assertEqual(self.state()['phases']['go/run']['result'], 'failed')
        self.assertEqual(self.main(*self.args), 0, self.err)
        self.assertEqual(self.ran(), ['go/run', 'go/report', 'java/corpus', 'java/cluster', 'java/caches', 'java/run', 'java/report'])
        # Everything done: an idempotent rerun runs no playbook.
        self.assertEqual(self.main(*self.args), 0, self.err)
        self.assertEqual(self.ran(), [])
        self.assertEqual(self.out.count(' skip '), 10)

    def test_a_replaced_cluster_is_reinstalled_before_the_cell_continues(self):
        self.assertEqual(self.main(*self.args, environ=dict(self.environ, STUB_FAIL='go/run')), 1)
        self.ran()
        ownership = self.tmp / 'state/ai-sdlc/ai-sdlc-eval-t/ownership.json'
        ownership.write_text(json.dumps({'clusterUID': 'uid-other'}))
        self.assertEqual(self.main(*self.args, environ=dict(self.environ, STUB_FAIL='go/report', STUB_UID='uid-2')), 1)
        self.assertEqual(self.ran(), ['go/cluster', 'go/run', 'go/report'])

    def test_a_cluster_replaced_after_its_battery_is_refused(self):
        self.assertEqual(self.main(*self.args, environ=dict(self.environ, STUB_FAIL='go/report')), 1)
        self.ran()
        (self.tmp / 'state/ai-sdlc/ai-sdlc-eval-t/ownership.json').write_text(json.dumps({'clusterUID': 'uid-other'}))
        self.assertEqual(self.main(*self.args), 1)
        self.assertIn('was replaced before its report', self.err)
        self.assertEqual(self.ran(), [])

    def test_another_run_in_the_same_output_is_refused(self):
        self.assertEqual(self.main(*self.args, environ=dict(self.environ, STUB_FAIL='go/corpus')), 1)
        self.ran()
        self.write(sample(run={'attempts': 3}))
        self.assertEqual(self.main(*self.args), 1)
        self.assertIn('holds another evaluation run', self.err)
        self.assertEqual(self.ran(), [])
        # A role added later joins the same run.
        self.write(sample(corpus={'version': 'v1', 'roles': ['go', 'java', 'python']}))
        self.assertEqual(self.main(*self.args), 0, self.err)
        ran = self.ran()
        self.assertNotIn('images', ran)
        self.assertEqual(ran[-4:], ['python/corpus', 'python/cluster', 'python/run', 'python/report'])


class Venv(Base):
    def test_bootstrap_installs_only_hash_pinned_requirements(self):
        venv = self.tmp / 'cache/ansible'
        calls = []

        def run(argv, check):
            calls.append([str(a) for a in argv])
            if argv[1:3] == ['-m', 'venv']:
                (Path(argv[3]) / 'bin').mkdir(parents=True)
            else:
                executable = venv / 'bin/ansible-playbook'
                executable.write_text('#!/bin/sh\n')
                executable.chmod(0o755)
        self.assertEqual(kit.ensure_venv(venv, run=run, python='python3'), venv / 'bin/ansible-playbook')
        self.assertEqual(calls[0], ['python3', '-m', 'venv', str(venv)])
        self.assertEqual(calls[1], [str(venv / 'bin/python'), '-m', 'pip', 'install', '--quiet', '--disable-pip-version-check',
                                    '--require-hashes', '--only-binary', ':all:', '--no-deps', '-r', str(kit.REQUIREMENTS)])
        self.assertTrue(kit.venv_ready(venv))
        # Ready: reused without running anything.
        self.assertEqual(kit.ensure_venv(venv, run=lambda *a, **k: self.fail('ran')), venv / 'bin/ansible-playbook')
        # Changed pins (marker digest differs): rebuilt in place.
        (venv / kit.VENV_MARKER).write_text('incomplete\n')
        calls.clear()
        kit.ensure_venv(venv, run=run, python='python3')
        self.assertEqual(len(calls), 2)

    def test_bootstrap_refuses_foreign_directories_and_old_python(self):
        foreign = self.tmp / 'mine'
        (foreign / 'bin').mkdir(parents=True)
        (foreign / 'pyvenv.cfg').write_text('home = /usr\n')
        with self.assertRaisesRegex(kit.KitError, 'is not a kit virtual environment'):
            kit.ensure_venv(foreign, run=lambda *a, **k: self.fail('ran'))
        self.assertTrue((foreign / 'pyvenv.cfg').exists())
        with self.assertRaisesRegex(kit.KitError, 'Python 3.12 or later'):
            kit.ensure_venv(self.tmp / 'new', run=lambda *a, **k: self.fail('ran'), version=(3, 11))

    def test_kit_requirements_are_hash_pinned_and_match_ci(self):
        text = kit.REQUIREMENTS.read_text()
        requirements = re.findall(r'^([a-z0-9][a-z0-9._-]*)==([^ \\\n]+)((?: \\\n +--hash=sha256:[0-9a-f]{64})+)\n?$',
                                  text, re.M)
        names = [name for name, _, _ in requirements]
        self.assertIn('ansible-core', names)
        self.assertEqual(len(names), len(set(names)))
        # Every non-comment line belongs to one of the parsed requirements.
        body = [line for line in text.splitlines() if line.strip() and not line.startswith('#')]
        self.assertEqual(len(body), sum(1 + hashes.count('--hash') for _, _, hashes in requirements))
        ci = dict(line.split('==') for line in (kit.PLAYBOOKS / 'requirements.txt').read_text().split())
        self.assertEqual(dict((n, v) for n, v, _ in requirements)['ansible-core'], ci['ansible-core'])


if __name__ == '__main__':
    unittest.main()
