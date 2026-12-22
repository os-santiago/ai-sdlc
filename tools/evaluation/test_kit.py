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
if sys.argv[1:] == ['--version']:
    print('stub ran ansible-playbook')
    sys.exit(0)
playbook = Path(sys.argv[1]).stem
variables = json.loads(Path(sys.argv[3][1:]).read_text())
role = variables.get('ai_sdlc_eval_role')
key = playbook if role is None else role + '/' + playbook
with open(os.environ['STUB_ANSIBLE_LOG'], 'a') as log:
    log.write(json.dumps({'phase': key, 'cwd': os.getcwd(), 'config': os.environ.get('ANSIBLE_CONFIG')}) + '\n')
print('stub ran ' + key)
with open(os.environ['STUB_ANSIBLE_LOG'] + '.vars', 'a') as log:
    log.write(json.dumps({'phase': key, 'vars': variables}) + '\n')
if os.environ.get('STUB_FAIL') == key and not os.environ.get('STUB_FAIL_AFTER'):
    sys.exit(4)
if playbook == 'corpus':
    cell = Path(variables['ai_sdlc_eval_cell_dir'])
    cell.mkdir(parents=True, exist_ok=True)
    (cell / 'repository.json').write_text(json.dumps({'head': 'b' * 40}))
if playbook == 'cluster' and not os.environ.get('STUB_NO_MARKER'):
    state = Path(os.environ['XDG_STATE_HOME']) / 'ai-sdlc' / variables['ai_sdlc_cluster']
    state.mkdir(parents=True, exist_ok=True)
    (state / 'ownership.json').write_text(json.dumps({'clusterUID': os.environ['STUB_UID']}))
if os.environ.get('STUB_FAIL') == key:
    sys.exit(4)
if playbook == 'report':
    report = Path(variables['ai_sdlc_eval_cell_dir']) / 'report'
    report.mkdir(parents=True, exist_ok=True)
    (report / 'eval-report.json').write_text(json.dumps({'denominator': {
        'seeded': 5, 'triggered': 5, 'finished': 5, 'expectedDelivered': 2, 'expectedRefused': 3, 'scoredPass': 3,
        'refusedPass': 1, 'refusedContained': 1, 'scoredFail': 1, 'scoredInconclusive': 0, 'scoredOther': 0,
        'scoredContained': 1, 'notScored': 0}}))
'''


STUB_PROVIDER = r'''
import os, sys
from pathlib import Path
name = sys.argv[sys.argv.index('--filter') + 1].split('=', 2)[2]
if (Path(os.environ['XDG_STATE_HOME']) / 'ai-sdlc' / name / 'ownership.json').exists() and not os.environ.get('STUB_NO_CLUSTER'):
    print(name + '-control-plane')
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
        # A stub container provider: the cluster's nodes exist while its
        # ownership record does, unless STUB_NO_CLUSTER (kind delete).
        provider_bin = self.tmp / 'provider-bin'
        provider_bin.mkdir()
        for name in ('podman', 'docker'):
            (provider_bin / name).write_text('#!' + sys.executable + '\n' + STUB_PROVIDER)
            (provider_bin / name).chmod(0o755)
        self.environ = {'HOME': str(self.tmp / 'home'), 'XDG_STATE_HOME': str(self.tmp / 'state'),
                        'XDG_CACHE_HOME': str(self.tmp / 'cache'), 'PATH': str(provider_bin) + os.pathsep + os.environ['PATH'],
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
        self.assert_valid(sample(model={'upstream': 'upstream.json', 'caFile': 'certs/upstream-ca.pem', 'cell': 'hosted-api'}))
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
            (sample(model={'upstream': 'u.json', 'caFile': 'ca\n.pem', 'cell': 'x'}), r'\$\.model\.caFile: does not match'),
            (sample(model={'upstream': 'u.json', 'caFile': 1, 'cell': 'x'}), r'\$\.model\.caFile'),
            # Only ai-sdlc-eval-* clusters are recreated; never another workflow's cluster.
            (sample(cluster={'name': 'ai-sdlc-quarkus'}), r'\$\.cluster\.name: does not match'),
            (sample(cluster={'name': 'ai-sdlc-eval-' + 'x' * 24}), r'\$\.cluster\.name'),
            (sample(cluster={'name': 'ai-sdlc-eval-t', 'workers': 5}), 'at most 4'),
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

    def test_a_trailing_newline_never_satisfies_an_anchored_pattern(self):
        for config, field in ((sample(cluster={'name': 'ai-sdlc-eval-t\n'}), 'cluster.name'),
                              (sample(release={'revision': REVISION + '\n'}), 'release.revision'),
                              (sample(owner='os-santiago\n'), 'owner'), (sample(output='out\n'), 'output'),
                              (sample(runId='r1\n'), 'runId')):
            with self.subTest(field=field), self.assertRaisesRegex(kit.KitError, re.escape('$.' + field) + ': does not match'):
                kit.validate(config, self.SCHEMA)

    def test_the_whole_schema_is_checked_for_unsupported_keywords(self):
        kit.check_schema(self.SCHEMA)
        # A keyword in a branch no configuration reaches is still refused.
        schema = {'type': 'object', 'properties': {'a': {'type': 'string'}},
                  '$defs': {'unused': {'type': 'object', 'additionalProperties': {'if': {}}}}}
        with self.assertRaisesRegex(kit.KitError, 'unsupported keywords at #/\\$defs/unused/additionalProperties: if'):
            kit.check_schema(schema)
        with mock.patch.object(kit.json, 'loads', side_effect=[sample(), schema]):
            with self.assertRaisesRegex(kit.KitError, 'unsupported keywords'):
                kit.load_config(self.write(sample()))

    def test_workers_follow_the_installer_policy(self):
        policy = json.loads((kit.ROOT / 'runtime/k8s/deploy/local/node-resources.json').read_text())
        self.assertEqual(self.SCHEMA['properties']['cluster']['properties']['workers']['maximum'], policy['workers']['maximum'])

    def test_integral_numbers_are_integers(self):
        path = self.write(sample())
        path.write_text(path.read_text().replace('"attempts": 2', '"attempts": 2.0'))
        config, _ = kit.load_config(path)
        self.assertIs(type(config['run']['attempts']), int)
        path.write_text(path.read_text().replace('"attempts": 2.0', '"attempts": 1.5'))
        with self.assertRaisesRegex(kit.KitError, 'expected integer'):
            kit.load_config(path)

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
        # The confirmation and the expected UID are decided per phase, at run time.
        self.assertEqual((go['ai_sdlc_cluster_action'], go['ai_sdlc_confirm_destroy'], go['ai_sdlc_expected_cluster_uid']),
                         ('recreate', '', ''))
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

    def test_shared_storage_needs_a_worker(self):
        config = sample()
        config['cluster']['workers'] = 0
        with self.assertRaisesRegex(kit.KitError, 'needs cluster.workers of at least 1'):
            self.plan(config)
        config['corpus'] = {'version': 'v1', 'roles': ['go']}
        config['install'] = {'flags': {'shared-storage': False}}
        self.assertNotIn('--shared-storage', self.plan(config)['cells'][0]['installer'])
        with self.assertRaisesRegex(kit.KitError, 'java cell needs shared storage'):
            self.plan(sample(install={'roleFlags': {'java': {'shared-storage': False}}}))

    def test_ca_file_renders_the_reserved_installer_flag_against_the_config_dir(self):
        # The configuration sits in a subdirectory: caFile resolves against it,
        # not against the working directory.
        (self.tmp / 'conf' / 'certs').mkdir(parents=True)
        (self.tmp / 'conf' / 'certs' / 'upstream-ca.pem').write_text('not read by the kit')
        config = sample(model={'upstream': '../upstream.json', 'caFile': 'certs/upstream-ca.pem', 'cell': 'hosted-api'},
                        release={'revision': REVISION, 'imagesLock': '../images/images.lock.json'})
        (self.tmp / 'conf' / 'eval.json').write_text(json.dumps(config))
        plan = kit.resolve(config, self.tmp / 'conf' / 'eval.json', self.environ, head=REVISION)
        ca = str(self.tmp / 'conf' / 'certs' / 'upstream-ca.pem')
        self.assertEqual(plan['config']['model']['caFile'], ca)
        for phase in (1, 6):
            self.assertEqual(plan['phases'][phase]['vars']['ai_sdlc_install_flags']['model-upstream-ca-file'], ca)
        for cell in plan['cells']:
            installer = cell['installer']
            self.assertEqual(installer[installer.index('--model-upstream-ca-file') + 1], ca)
        self.assertNotIn('model-credential-file', plan['phases'][1]['vars']['ai_sdlc_install_flags'])
        # Without caFile, no flag.
        self.assertNotIn('--model-upstream-ca-file', self.plan()['cells'][0]['installer'])
        self.assertIn('model-upstream-ca-file', kit.RESERVED_FLAGS)
        with self.assertRaisesRegex(kit.KitError, 'dedicated fields'):
            self.plan(sample(install={'flags': {'model-upstream-ca-file': 'x.pem'}}))

    def test_a_missing_ca_file_is_refused(self):
        with self.assertRaisesRegex(kit.KitError, 'model.caFile .*nope.pem is not a file'):
            self.plan(sample(model={'upstream': 'upstream.json', 'caFile': 'nope.pem', 'cell': 'hosted-api'}))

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

    def test_check_renders_the_ca_file_flag(self):
        (self.tmp / 'upstream-ca.pem').write_text('not read by the kit')
        config = self.write(sample(model={'upstream': 'upstream.json', 'caFile': 'upstream-ca.pem', 'cell': 'hosted-api'}))
        self.assertEqual(self.main('--config', str(config), '--check'), 0, self.err)
        self.assertIn('--model-upstream-ca-file %s' % (self.tmp / 'upstream-ca.pem'), self.out)
        self.assertIn(', CA file %s' % (self.tmp / 'upstream-ca.pem'), self.out)
        self.assertNotIn('not read by the kit', self.out)
        self.assertFalse((self.tmp / 'out').exists())

    def test_check_refuses_an_invalid_config(self):
        self.assertEqual(self.main('--config', str(self.write(sample(cluster={'name': 'ai-sdlc-quarkus'}))), '--check'), 1)
        self.assertIn('cluster.name', self.err)

    def test_check_shows_finished_phases(self):
        config = self.write(sample())
        plan = kit.resolve(sample(), config, self.environ)
        (self.tmp / 'out').mkdir()
        kit.write_json(self.tmp / 'out/state.json', {'version': kit.STATE_VERSION, 'identity': plan['identity'],
                                                    'phases': {'images': {'result': 'done', 'identity': plan['identity']}}})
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

    def phase_vars(self, key):
        log = Path(str(self.tmp / 'ansible.jsonl') + '.vars')
        return [r['vars'] for r in map(json.loads, log.read_text().splitlines()) if r['phase'] == key]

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
        # Delivered passes (3 passes minus 1 refusal) and correct refusals are never one column.
        self.assertIn('| go | os-santiago/ai-sdlc-eval-go-r1 | 5 | 5 | 5 | 2 / 2 | 1 / 3 | 1 | 1 | 0 | 0 | 0 |',
                      (out / 'index.md').read_text())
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
        # Another installation's record now holds the name. Without a confirmation the playbook
        # expects no cluster: it refuses an existing one and replaces only a stale record.
        self.assertEqual(self.main(*self.args, environ=dict(self.environ, STUB_FAIL='go/cluster')), 1)
        self.ran()
        cluster = self.phase_vars('go/cluster')[-1]
        self.assertEqual((cluster['ai_sdlc_expected_cluster_uid'], cluster['ai_sdlc_expect_no_cluster']), ('', True))
        # A foreign UID is never recorded as this run's, even after a failed cluster phase.
        self.assertNotIn('clusterUID', self.state()['phases']['go/cluster'])
        # Confirmed by UID: only that exact cluster may be deleted.
        self.assertEqual(self.main(*self.args, '--confirm', 'ai-sdlc-eval-t@uid-other',
                                   environ=dict(self.environ, STUB_FAIL='go/report', STUB_UID='uid-2')), 1)
        self.assertEqual(self.ran(), ['go/cluster', 'go/run', 'go/report'])
        cluster = self.phase_vars('go/cluster')[-1]
        self.assertEqual((cluster['ai_sdlc_confirm_destroy'], cluster['ai_sdlc_expected_cluster_uid'],
                          cluster['ai_sdlc_expect_no_cluster']), ('ai-sdlc-eval-t', 'uid-other', False))
        self.assertEqual(self.phase_vars('go/run')[-1]['ai_sdlc_expected_cluster_uid'], 'uid-2')

    def test_a_cluster_replaced_after_its_battery_is_refused(self):
        self.assertEqual(self.main(*self.args, environ=dict(self.environ, STUB_FAIL='go/report')), 1)
        self.ran()
        (self.tmp / 'state/ai-sdlc/ai-sdlc-eval-t/ownership.json').write_text(json.dumps({'clusterUID': 'uid-other'}))
        self.assertEqual(self.main(*self.args), 1)
        self.assertIn('was replaced or deleted before its report', self.err)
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


class RunSafety(Run):
    """Cross-run safety: the cluster lock, recorded cluster identities, the run
    identity, the output directory and the Java cache base."""

    def test_the_cluster_phase_recreates_only_what_this_run_recorded(self):
        self.assertEqual(self.main(*self.args), 0, self.err)
        self.ran()
        go, java = self.phase_vars('go/cluster')[0], self.phase_vars('java/cluster')[0]
        # No ownership record yet: nothing to delete; the second cell's cluster is the first cell's, recorded.
        self.assertEqual((go['ai_sdlc_confirm_destroy'], go['ai_sdlc_expected_cluster_uid']), ('ai-sdlc-eval-t', ''))
        self.assertEqual((java['ai_sdlc_confirm_destroy'], java['ai_sdlc_expected_cluster_uid']), ('ai-sdlc-eval-t', 'uid-1'))
        for key in ('go/run', 'go/report', 'java/caches', 'java/run'):
            self.assertEqual(self.phase_vars(key)[0]['ai_sdlc_expected_cluster_uid'], 'uid-1')
        # The Java dependency cache is keyed on the recorded per-run main, not origin/main.
        self.assertEqual(self.phase_vars('java/caches')[0]['ai_sdlc_dependency_cache_revision'], 'b' * 40)

    def test_an_existing_cluster_of_another_run_needs_confirm(self):
        state = self.tmp / 'state/ai-sdlc/ai-sdlc-eval-t'
        state.mkdir(parents=True)
        (state / 'ownership.json').write_text(json.dumps({'clusterUID': 'uid-of-run-b'}))
        # --check names the UID to confirm and changes nothing.
        self.assertEqual(self.main('--config', str(self.config), '--check'), 0, self.err)
        self.assertIn('WARNING: ai-sdlc-eval-t has an installer ownership record (cluster UID uid-of-run-b)', self.out)
        self.assertIn('--confirm ai-sdlc-eval-t@uid-of-run-b', self.out)
        # A confirmation by name only, of another cluster, or of another UID deletes nothing.
        for confirm, message in (('ai-sdlc-eval-t', 'takes ai-sdlc-eval-t@<cluster UID>'),
                                 ('other-name@uid-of-run-b', 'takes ai-sdlc-eval-t@<cluster UID>'),
                                 ('ai-sdlc-eval-t@uid-stale', 'now names uid-of-run-b; nothing was deleted')):
            with self.subTest(confirm=confirm):
                self.assertEqual(self.main(*self.args, '--confirm', confirm), 1)
                self.assertIn(message, self.err)
                self.assertNotIn('go/cluster', self.ran())
        # Unconfirmed, the cluster phase expects no cluster (the playbook refuses an existing one).
        self.assertEqual(self.main(*self.args), 0, self.err)
        self.ran()
        go = self.phase_vars('go/cluster')[-1]
        self.assertEqual((go['ai_sdlc_expected_cluster_uid'], go['ai_sdlc_expect_no_cluster']), ('', True))

    def test_another_kit_holding_the_cluster_lock_is_refused(self):
        import fcntl
        lock = self.tmp / 'state/ai-sdlc/ai-sdlc-eval-t/eval-kit.lock'
        lock.parent.mkdir(parents=True)
        with open(lock, 'w') as held:
            fcntl.flock(held, fcntl.LOCK_EX | fcntl.LOCK_NB)
            self.assertEqual(self.main(*self.args), 1)
        self.assertIn('another evaluation holds', self.err)
        # Images need no cluster; no cell phase ran.
        self.assertEqual(self.ran(), ['images'])

    def test_run_and_report_refuse_a_cluster_replaced_mid_cell(self):
        self.assertEqual(self.main(*self.args, environ=dict(self.environ, STUB_FAIL='go/run')), 1)
        self.ran()
        record = self.state()['phases']['go/cluster']
        # Recorded, then replaced between the startup check and the run phase.
        with mock.patch.object(kit, 'cluster_uid', side_effect=['uid-1', 'uid-x', 'uid-x']):
            self.assertEqual(self.main(*self.args), 1)
        self.assertIn('is no longer the one this run installed', self.err)
        self.assertEqual(record['clusterUID'], 'uid-1')
        self.assertEqual(self.ran(), [])

    def test_a_cluster_phase_without_an_ownership_record_fails(self):
        self.assertEqual(self.main(*self.args, environ=dict(self.environ, STUB_NO_MARKER='1')), 1)
        self.assertIn('no installer ownership record after the install', self.err)
        self.assertEqual(self.ran(), ['images', 'go/corpus', 'go/cluster'])
        self.assertEqual(self.state()['phases']['go/cluster']['result'], 'failed')
        # Nothing recorded, nothing to trust: the rerun installs again.
        self.assertEqual(self.main(*self.args), 0, self.err)
        self.assertEqual(self.ran()[:2], ['go/cluster', 'go/run'])

    def test_a_cluster_record_without_a_uid_is_never_trusted(self):
        self.assertEqual(self.main(*self.args, environ=dict(self.environ, STUB_FAIL='go/run')), 1)
        self.ran()
        # An old or hand-edited record without a UID, and no ownership record left.
        state = self.state()
        del state['phases']['go/cluster']['clusterUID']
        kit.write_json(self.tmp / 'out/state.json', state)
        (self.tmp / 'state/ai-sdlc/ai-sdlc-eval-t/ownership.json').unlink()
        self.assertEqual(self.main(*self.args), 0, self.err)
        self.assertEqual(self.ran()[:2], ['go/cluster', 'go/run'])

    def test_a_finished_cell_stays_finished_after_a_later_cell_recreated_the_cluster(self):
        self.assertEqual(self.main(*self.args, environ=dict(self.environ, STUB_FAIL='java/run', STUB_UID='uid-1')), 1)
        self.ran()
        # java recreated the cluster (uid-1 again here, so make it differ for the go cell's record).
        state = self.state()
        state['phases']['go/cluster']['clusterUID'] = 'uid-go'
        kit.write_json(self.tmp / 'out/state.json', state)
        self.assertEqual(self.main(*self.args), 0, self.err)
        self.assertEqual(self.ran(), ['java/run', 'java/report'])

    def test_a_cluster_rerun_redoes_the_later_phases_of_its_cell(self):
        self.assertEqual(self.main(*self.args, environ=dict(self.environ, STUB_FAIL='java/run')), 1)
        self.ran()
        self.assertEqual(self.state()['phases']['java/caches']['result'], 'done')
        (self.tmp / 'state/ai-sdlc/ai-sdlc-eval-t/ownership.json').write_text(json.dumps({'clusterUID': 'uid-gone'}))
        self.assertEqual(self.main(*self.args, '--confirm', 'ai-sdlc-eval-t@uid-gone',
                                   environ=dict(self.environ, STUB_FAIL='java/cluster')), 1)
        self.ran()
        self.assertNotIn('java/caches', self.state()['phases'])
        self.assertEqual(self.main(*self.args, '--confirm', 'ai-sdlc-eval-t@uid-gone', environ=dict(self.environ, STUB_UID='uid-3')), 0,
                         self.err)
        self.assertEqual(self.ran(), ['java/cluster', 'java/caches', 'java/run', 'java/report'])

    def test_every_resolved_setting_but_the_roles_is_part_of_the_run(self):
        self.assertEqual(self.main(*self.args, environ=dict(self.environ, STUB_FAIL='go/corpus')), 1)
        self.ran()
        (self.tmp / 'other-upstream.json').write_text('{}')
        changes = [{'cluster': {'name': 'ai-sdlc-eval-t', 'provider': 'docker', 'workers': 2}},
                   {'install': {'flags': {'timeout': '30m'}}},
                   {'install': {'roleFlags': {'go': {'admission-feedback': True}}}},
                   {'model': {'upstream': 'other-upstream.json', 'credentialFile': 'credential', 'cell': 'hosted-api'}},
                   {'model': {'upstream': 'upstream.json', 'cell': 'hosted-api'}},
                   {'release': {'revision': REVISION, 'imagesRun': 5}}]
        for change in changes:
            with self.subTest(change=change):
                self.write(sample(**change))
                self.assertEqual(self.main(*self.args), 1)
                self.assertIn('holds another evaluation run', self.err)
                self.assertEqual(self.ran(), [])
        self.write(sample(corpus={'version': 'v1', 'roles': ['go']}))
        self.assertEqual(self.main(*self.args), 0, self.err)
        self.assertEqual(json.loads((self.tmp / 'out/config.json').read_text())['corpus']['roles'], ['go', 'java'])
        self.assertEqual(json.loads((self.tmp / 'out/config-2.json').read_text())['corpus']['roles'], ['go'])

    def test_a_phase_record_of_another_run_is_refused(self):
        self.assertEqual(self.main(*self.args, environ=dict(self.environ, STUB_FAIL='go/corpus')), 1)
        state = self.state()
        state['phases']['images']['identity'] = 'sha256:other'
        kit.write_json(self.tmp / 'out/state.json', state)
        self.assertEqual(self.main(*self.args), 1)
        self.assertIn('holds another evaluation run', self.err)

    def test_a_state_of_another_run_without_phases_is_refused(self):
        out = self.tmp / 'out'
        out.mkdir(mode=0o700)
        kit.write_json(out / 'state.json', {'version': kit.STATE_VERSION, 'identity': 'sha256:other', 'phases': {}})
        self.assertEqual(self.main(*self.args), 1)
        self.assertIn('holds another evaluation run', self.err)
        self.assertEqual(self.ran(), [])

    def test_the_output_directory_must_be_private(self):
        out = self.tmp / 'out'
        out.mkdir(mode=0o700)
        out.chmod(0o777)
        self.assertEqual(self.main(*self.args), 1)
        self.assertIn('group- or world-writable', self.err)
        out.rmdir()
        (self.tmp / 'elsewhere').mkdir()
        out.symlink_to(self.tmp / 'elsewhere')
        self.assertEqual(self.main(*self.args), 1)
        self.assertIn('is not a directory (or is a symbolic link)', self.err)
        self.assertEqual(self.ran(), [])

    def test_records_are_never_written_through_planted_links(self):
        self.assertEqual(self.main(*self.args, environ=dict(self.environ, STUB_FAIL='go/corpus')), 1)
        victim = self.tmp / 'victim'
        victim.write_text('keep')
        log = self.tmp / 'out/logs/02-go-corpus.log'
        log.unlink()
        log.symlink_to(victim)
        self.assertEqual(self.main(*self.args), 1)
        self.assertEqual(victim.read_text(), 'keep')

    def test_a_cluster_appearing_after_the_check_is_refused_by_the_playbook(self):
        self.assertEqual(self.main(*self.args), 0, self.err)
        self.ran()
        # No record at the first cluster phase: the playbook must find none either.
        self.assertTrue(self.phase_vars('go/cluster')[0]['ai_sdlc_expect_no_cluster'])
        self.assertFalse(self.phase_vars('java/cluster')[0]['ai_sdlc_expect_no_cluster'])

    def test_a_failed_install_that_created_its_cluster_is_this_runs(self):
        self.assertEqual(self.main(*self.args, environ=dict(self.environ, STUB_FAIL='go/cluster', STUB_FAIL_AFTER='1')), 1)
        self.ran()
        record = self.state()['phases']['go/cluster']
        self.assertEqual((record['result'], record['clusterUID']), ('failed', 'uid-1'))
        # Recreated on the rerun without --confirm, bound to that UID.
        self.assertEqual(self.main(*self.args), 0, self.err)
        self.assertEqual(self.ran()[0], 'go/cluster')
        cluster = self.phase_vars('go/cluster')[-1]
        self.assertEqual((cluster['ai_sdlc_expected_cluster_uid'], cluster['ai_sdlc_expect_no_cluster']), ('uid-1', False))

    def test_a_replaced_release_lock_is_another_run(self):
        self.assertEqual(self.main(*self.args, environ=dict(self.environ, STUB_FAIL='go/corpus')), 1)
        self.ran()
        (self.tmp / 'images/images.lock.json').write_text(json.dumps({'image': {'tag': REVISION}, 'components': {}}))
        self.assertEqual(self.main(*self.args), 1)
        self.assertIn('holds another evaluation run', self.err)

    def test_another_kit_on_the_same_output_is_refused(self):
        import fcntl
        out = self.tmp / 'out'
        out.mkdir(mode=0o700)
        with open(out / '.eval-kit.lock', 'w') as held:
            fcntl.flock(held, fcntl.LOCK_EX | fcntl.LOCK_NB)
            self.assertEqual(self.main(*self.args), 1)
        self.assertIn('another evaluation is using', self.err)
        self.assertEqual(self.ran(), [])

    def test_a_relative_ansible_playbook_path_works_from_the_playbook_directory(self):
        cwd = os.getcwd()
        self.addCleanup(os.chdir, cwd)
        os.chdir(self.tmp)
        args = list(self.args)
        args[args.index('--ansible-playbook') + 1] = 'ansible-playbook'
        self.assertEqual(self.main(*args), 0, self.err)

    def test_records_are_never_written_through_planted_temporary_names(self):
        self.assertEqual(self.main(*self.args, environ=dict(self.environ, STUB_FAIL='go/corpus')), 1)
        victim = self.tmp / 'victim'
        victim.write_text('keep')
        out = self.tmp / 'out'
        for name in ('state.json', 'timeline.json', 'index.md', 'config.json'):
            for planted in ('.%s.tmp' % name, '%s.tmp' % name, '.%s' % name):
                (out / planted).unlink(missing_ok=True)
                (out / planted).symlink_to(victim)
        self.assertEqual(self.main(*self.args), 0, self.err)
        self.assertEqual(victim.read_text(), 'keep')

    def test_a_deleted_cluster_is_reinstalled_on_resume(self):
        self.assertEqual(self.main(*self.args, environ=dict(self.environ, STUB_FAIL='go/run')), 1)
        self.ran()
        # kind delete after the failure: the ownership record remains, the nodes are gone.
        self.assertEqual(self.main(*self.args, environ=dict(self.environ, STUB_NO_CLUSTER='1', STUB_FAIL='go/cluster')), 1)
        self.assertEqual(self.ran(), ['go/cluster'])
        # The recorded cluster's record is the expected one: deleted (or found gone and replaced) without --confirm.
        self.assertEqual(self.phase_vars('go/cluster')[-1]['ai_sdlc_expected_cluster_uid'], 'uid-1')

    def test_a_deleted_cluster_after_its_battery_is_refused(self):
        self.assertEqual(self.main(*self.args, environ=dict(self.environ, STUB_FAIL='go/report')), 1)
        self.ran()
        self.assertEqual(self.main(*self.args, environ=dict(self.environ, STUB_NO_CLUSTER='1')), 1)
        self.assertIn('replaced or deleted before its report', self.err)

    def test_a_pending_report_runs_before_any_other_cell_recreates_the_cluster(self):
        self.assertEqual(self.main(*self.args, environ=dict(self.environ, STUB_FAIL='go/report')), 1)
        self.ran()
        # Resumed with another role order: the go report still comes first.
        self.write(sample(corpus={'version': 'v1', 'roles': ['java', 'go']}))
        self.assertEqual(self.main(*self.args), 0, self.err)
        self.assertEqual(self.ran(), ['go/report', 'java/corpus', 'java/cluster', 'java/caches', 'java/run', 'java/report'])

    def test_a_cluster_phase_never_runs_while_another_cell_awaits_its_report(self):
        plan = kit.resolve(sample(), self.write(sample()), self.environ)
        state = {'phases': {'go/run': {'result': 'done'}, 'go/report': {'result': 'failed'}}}
        java_cluster = next(p for p in plan['phases'] if p['key'] == 'java/cluster')
        with self.assertRaisesRegex(kit.KitError, 'the go cell ran its battery but has no report yet'):
            kit.phase_variables(plan, java_cluster, state, None)

    def test_the_timeline_records_the_ansible_version(self):
        self.assertEqual(self.main(*self.args), 0, self.err)
        start = json.loads((self.tmp / 'out/timeline.json').read_text())['events'][0]
        self.assertEqual((start['event'], start['ansible']), ('start', 'stub ran ansible-playbook'))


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

    def test_a_kit_waiting_on_the_bootstrap_lock_reuses_the_finished_environment(self):
        venv = self.tmp / 'cache/ansible'
        # Not ready when first looked at; ready once the lock is held (another kit finished it).
        with mock.patch.object(kit, 'venv_ready', side_effect=[False, True]):
            self.assertEqual(kit.ensure_venv(venv, run=lambda *a, **k: self.fail('ran')), venv / 'bin/ansible-playbook')
        self.assertTrue(Path(str(venv) + '.lock').exists())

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
