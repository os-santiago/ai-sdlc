#!/usr/bin/env python3
"""Tests for the Docker Hub mirror rules of CI (issue #1175)."""
import json
from pathlib import Path
import re
import shutil
import sys
import tempfile
import textwrap
import unittest
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))
import check_docker_hub_refs as lint  # noqa: E402
import ci_docker_hub_mirror as mirror  # noqa: E402
import ci_postgres_service as postgres  # noqa: E402

ROOT = Path(__file__).resolve().parents[1]
BK = lint.BUILDKIT_IMAGE
PG = 'mirror.gcr.io/library/postgres:17-alpine@sha256:' + 'a' * 64
CONFIG = '[registry."docker.io"]\n  mirrors = ["mirror.gcr.io"]\n'


def workflow(jobs):
    return 'name: t\non: [pull_request]\njobs:\n' + textwrap.indent(textwrap.dedent(jobs), '  ')


MIRRORED = '''\
build:
  runs-on: ubuntu-latest
  steps:
    - uses: actions/checkout@v0
    - name: Route Docker Hub pulls
      run: python3 tools/ci_docker_hub_mirror.py
    - run: docker run --rm alpine true
'''


class Repository:
    def __init__(self, files, allowlist=None, config=CONFIG, pin='FROM %s\n' % BK):
        self.directory = tempfile.mkdtemp()
        self.root = Path(self.directory)
        for name, text in files.items():
            path = self.root / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(text)
        if allowlist is not None:
            (self.root / '.github/docker-hub-allowlist.txt').write_text(allowlist)
        if config is not None:
            (self.root / '.github/buildkitd.toml').write_text(config)
        if pin is not None:
            (self.root / '.github/buildkit').mkdir(parents=True, exist_ok=True)
            (self.root / '.github/buildkit/Containerfile').write_text(pin)

    def __enter__(self):
        return self.root

    def __exit__(self, *_):
        shutil.rmtree(self.directory)


def findings(jobs, allowlist=None, config=CONFIG, name='.github/workflows/w.yml', pin='FROM %s\n' % BK):
    with Repository({name: workflow(jobs) if name.startswith('.github/workflows') else jobs},
                    allowlist, config, pin) as root:
        return [message for _, _, message in lint.check(root)]


class ReferenceRules(unittest.TestCase):
    def test_registry_defaults_to_docker_hub(self):
        for reference, host in (('postgres:17', 'docker.io'), ('kindest/node:v1', 'docker.io'),
                                ('docker.io/library/golang@sha256:' + 'b' * 64, 'docker.io'),
                                ('mirror.gcr.io/library/postgres:17', 'mirror.gcr.io'),
                                ('quay.io/org/image:tag', 'quay.io'), ('localhost/image:x', 'localhost'),
                                ('registry:5000/image', 'registry:5000')):
            self.assertEqual(lint.registry(reference), host, reference)

    def test_repository_workflows_pass(self):
        self.assertEqual(lint.check(ROOT), [])

    def test_service_image_from_docker_hub_fails(self):
        for image in ('postgres:17-alpine', 'docker.io/library/postgres:17', 'library/postgres@sha256:' + 'c' * 64):
            jobs = MIRRORED + '  services:\n    db:\n      image: %s\n' % image
            self.assertTrue(any('pulls from Docker Hub' in m for m in findings(jobs)), image)

    def test_mirror_reference_needs_a_digest(self):
        jobs = MIRRORED + '  services:\n    db:\n      image: mirror.gcr.io/library/postgres:17-alpine\n'
        self.assertTrue(any('pinned by @sha256 digest' in m for m in findings(jobs)))

    def test_pinned_mirror_other_registries_and_expressions_pass(self):
        for image in (PG, 'quay.io/org/postgres:17', '${{ matrix.image }}'):
            jobs = MIRRORED + '  services:\n    db:\n      image: %s\n' % image
            self.assertEqual(findings(jobs), [], image)

    def test_job_container_from_docker_hub_fails(self):
        jobs = MIRRORED.replace('  runs-on: ubuntu-latest\n', '  runs-on: ubuntu-latest\n  container: node:22\n')
        self.assertTrue(any('node:22 pulls from Docker Hub' in m for m in findings(jobs)))

    def test_explicit_docker_hub_reference_before_the_mirror_step_fails(self):
        for text in ('docker.io/library/golang:1.25', 'kindest/node:v1.35.8'):
            early = MIRRORED.replace('    - uses: actions/checkout@v0\n',
                                     '    - uses: actions/checkout@v0\n      with:\n        ref: %s\n' % text)
            self.assertTrue(any('explicit Docker Hub reference outside' in m for m in findings(early)), text)
            env = MIRRORED.replace('  runs-on: ubuntu-latest\n', '  runs-on: ubuntu-latest\n  env:\n    IMAGE: %s\n' % text)
            self.assertTrue(any('explicit Docker Hub reference outside' in m for m in findings(env)), text)

    def test_explicit_docker_hub_reference_after_the_mirror_step_passes(self):
        for command in ('docker pull docker.io/library/golang:1.25', 'kind create cluster --image kindest/node:v1.35.8',
                        'docker pull mirror.gcr.io/kindest/node:v1@sha256:' + 'd' * 64):
            self.assertEqual(findings(MIRRORED + '    - run: %s\n' % command), [], command)

    def test_comments_are_ignored(self):
        jobs = MIRRORED + '    # docker.io/library/golang was here\n    - run: true  # image: postgres:17\n'
        self.assertEqual(findings(jobs), [])

    def test_allowlisted_reference_passes_and_unused_entry_fails(self):
        jobs = MIRRORED + '  services:\n    db:\n      image: postgres:17\n'
        allowed = '.github/workflows/w.yml:postgres:17  # not mirrored in this test\n'
        self.assertEqual(findings(jobs, allowed), [])
        self.assertEqual(findings(MIRRORED, allowed), ['unused allowlist entry .github/workflows/w.yml:postgres:17'])

    def test_allowlist_entry_needs_a_reason(self):
        with self.assertRaisesRegex(ValueError, 'needs a reason'):
            findings(MIRRORED, '.github/workflows/w.yml:build\n')

    def test_docker_scheme_actions_fail(self):
        jobs = MIRRORED + '    - uses: docker://alpine:3\n'
        self.assertTrue(any('docker://alpine:3 actions are pulled' in m for m in findings(jobs)))

    def test_podman_commands_fail(self):
        for command in ('podman run --rm alpine true', 'podman  pull alpine', 'podman image pull alpine',
                        'podman container create alpine'):
            jobs = MIRRORED + '    - run: %s\n' % command
            self.assertTrue(any('podman ignores the daemon registry mirror' in m for m in findings(jobs)), command)
        self.assertEqual(findings(MIRRORED + '    - run: podman --version\n'), [])

    def test_docker_scheme_and_podman_allowlist_entries(self):
        jobs = MIRRORED + '    - uses: docker://alpine:3\n    - run: podman pull alpine\n'
        allowed = ('.github/workflows/w.yml:docker://alpine:3  # test\n'
                   '.github/workflows/w.yml:podman  # test\n')
        self.assertEqual(findings(jobs, allowed), [])
        self.assertEqual(sorted(findings(MIRRORED, allowed)),
                         ['unused allowlist entry .github/workflows/w.yml:docker://alpine:3',
                          'unused allowlist entry .github/workflows/w.yml:podman'])

    def test_workflow_jobs_indented_by_four_spaces_fail(self):
        text = 'name: t\non: [push]\njobs:\n    build:\n      runs-on: ubuntu-latest\n      steps:\n        - run: echo hi\n'
        with Repository({'.github/workflows/w.yml': text}) as root:
            self.assertTrue(any('no jobs found under jobs:' in m for _, _, m in lint.check(root)))
        with Repository({'.github/workflows/w.yml': workflow(MIRRORED)}) as root:
            self.assertFalse(any('no jobs found' in m for _, _, m in lint.check(root)))


class DaemonMirrorRule(unittest.TestCase):
    def test_docker_job_without_mirror_step_fails(self):
        jobs = MIRRORED.replace('    - name: Route Docker Hub pulls\n      run: python3 tools/ci_docker_hub_mirror.py\n', '')
        self.assertEqual(findings(jobs), ['job build uses Docker before running tools/ci_docker_hub_mirror.py'])

    def test_mirror_step_after_the_first_docker_step_fails(self):
        jobs = MIRRORED + '    - run: python3 tools/ci_docker_hub_mirror.py\n'
        jobs = jobs.replace('    - name: Route Docker Hub pulls\n      run: python3 tools/ci_docker_hub_mirror.py\n', '', 1)
        self.assertEqual(findings(jobs), ['job build uses Docker before running tools/ci_docker_hub_mirror.py'])

    def test_kind_and_provider_flags_count_as_docker(self):
        for command in ('python3 tools/verify.py --provider docker', './install.sh local --config c.json',
                        'kind create cluster'):
            jobs = 'build:\n  runs-on: ubuntu-latest\n  steps:\n    - run: %s\n' % command
            self.assertEqual(len(findings(jobs)), 1, command)

    def test_job_without_docker_needs_no_mirror(self):
        jobs = 'lint:\n  runs-on: ubuntu-latest\n  steps:\n    - run: go vet ./...\n'
        self.assertEqual(findings(jobs), [])

    def test_allowlisted_job_passes(self):
        jobs = 'build:\n  runs-on: ubuntu-latest\n  steps:\n    - run: docker version\n'
        self.assertEqual(findings(jobs, '.github/workflows/w.yml:build  # only prints the version\n'), [])

    def test_composite_action_steps_are_checked(self):
        action = 'name: a\nruns:\n  using: composite\n  steps:\n    - run: docker pull alpine\n      shell: bash\n'
        self.assertEqual(findings(action, name='.github/actions/a/action.yml'),
                         ['job composite uses Docker before running tools/ci_docker_hub_mirror.py'])


BUILDING = MIRRORED.replace('ci_docker_hub_mirror.py\n', 'ci_docker_hub_mirror.py --pull-buildkit\n')


class BuildKitRules(unittest.TestCase):
    def test_builder_job_must_pre_pull_buildkit(self):
        builder = ('    - uses: docker/setup-buildx-action@0\n      with:\n'
                   '        driver-opts: image=%s\n        buildkitd-config: .github/buildkitd.toml\n' % BK)
        self.assertEqual(findings(MIRRORED + builder),
                         ['job build builds with BuildKit: its mirror step must pass --pull-buildkit'])
        self.assertEqual(findings(BUILDING + builder), [])

    def test_setup_buildx_needs_the_pinned_image_and_config(self):
        bare = BUILDING + '    - uses: docker/setup-buildx-action@0\n'
        self.assertEqual(len(findings(bare)), 2)
        configured = BUILDING + ('    - uses: docker/setup-buildx-action@0\n      with:\n'
                                 '        driver-opts: image=%s\n        buildkitd-config: .github/buildkitd.toml\n' % BK)
        self.assertEqual(findings(configured), [])

    def test_setup_buildx_with_another_buildkit_image_fails(self):
        other = BUILDING + ('    - uses: docker/setup-buildx-action@0\n      with:\n'
                            '        driver-opts: image=moby/buildkit:buildx-stable-1\n'
                            '        buildkitd-config: .github/buildkitd.toml\n')
        messages = findings(other)
        self.assertTrue(any('BuildKit image moby/buildkit:buildx-stable-1 must be' in m for m in messages))
        self.assertTrue(any('must set driver-opts' in m for m in messages))

    def test_buildx_create_needs_the_pinned_image_and_config(self):
        bare = BUILDING + '    - run: |\n        docker buildx create --name b --driver docker-container\n'
        self.assertEqual(len(findings(bare)), 2)
        configured = BUILDING + ('    - run: |\n        docker buildx create --name b --driver docker-container \\\n'
                                 '          --driver-opt image=%s \\\n'
                                 '          --buildkitd-config .github/buildkitd.toml\n' % BK)
        self.assertEqual(findings(configured), [])

    def test_python_keyword_named_image_is_not_a_buildkit_option(self):
        jobs = MIRRORED + "    - run: python3 -c \"image=register_digest('x')\"\n"
        self.assertEqual(findings(jobs), [])

    def test_buildkitd_config_must_mirror_docker_hub(self):
        self.assertEqual(findings(MIRRORED, config='[worker.oci]\n'),
                         ['must mirror docker.io through mirror.gcr.io'])
        self.assertEqual(findings(MIRRORED, config=None), ['must mirror docker.io through mirror.gcr.io'])

    def test_buildkit_pin_file_must_match_the_builders_image(self):
        # Dependabot updates .github/buildkit/Containerfile; the builders must follow it (#1363).
        for pin in ('FROM moby/buildkit:v0.1.0@sha256:' + 'a' * 64 + '\n', '# FROM %s\n' % BK,
                    'FROM %s AS b\n' % BK, None):
            found = findings(MIRRORED, pin=pin)
            self.assertEqual(len(found), 1, pin)
            self.assertTrue(found[0].startswith('must be FROM ' + BK), found)
        self.assertEqual(findings(MIRRORED), [])
        self.assertEqual(findings(MIRRORED, pin='# The BuildKit image.\nFROM %s\n' % BK), [])

    def test_the_repository_pin_file_matches_the_builders_image(self):
        self.assertIn('\nFROM %s\n' % BK, (ROOT / '.github/buildkit/Containerfile').read_text())


class Pins(unittest.TestCase):
    def test_ci_postgres_is_the_helm_chart_digest_and_no_service_container_remains(self):
        values = (ROOT / 'runtime/k8s/deploy/helm/ai-sdlc-k8s-runtime/values.yaml').read_text()
        shipped = re.search(r'image: docker\.io/library/postgres:(17-alpine@sha256:[0-9a-f]{64})', values).group(1)
        self.assertEqual(postgres.IMAGE, 'postgres:' + shipped)
        users = 0
        for path in sorted((ROOT / '.github/workflows').glob('*.yml')):
            text = path.read_text()
            self.assertNotIn('\n    services:\n', text, path.name)
            users += text.count('python3 tools/ci_postgres_service.py')
        self.assertGreaterEqual(users, 3)

    def test_buildkit_image_is_tag_and_digest_pinned(self):
        self.assertRegex(BK, r'^moby/buildkit:v[0-9.]+@sha256:[0-9a-f]{64}$')


class DaemonConfiguration(unittest.TestCase):
    def test_mirror_is_added_first_and_other_settings_kept(self):
        existing = {'exec-opts': ['native.cgroupdriver=cgroupfs'], 'registry-mirrors': ['https://other.example']}
        self.assertEqual(mirror.merged_config(existing), {
            'exec-opts': ['native.cgroupdriver=cgroupfs'],
            'registry-mirrors': ['https://mirror.gcr.io', 'https://other.example']})
        self.assertEqual(existing['registry-mirrors'], ['https://other.example'])

    def test_merge_is_idempotent(self):
        once = mirror.merged_config({})
        self.assertEqual(mirror.merged_config(once), once)
        self.assertEqual(mirror.merged_config({'registry-mirrors': ['https://mirror.gcr.io/']}),
                         {'registry-mirrors': ['https://mirror.gcr.io']})

    def test_invalid_configuration_is_refused(self):
        for bad in ([], {'registry-mirrors': 'https://mirror.gcr.io'}, {'registry-mirrors': [1]}):
            with self.assertRaises(ValueError):
                mirror.merged_config(bad)

    def test_reported_ignores_trailing_slash(self):
        self.assertTrue(mirror.reported(['https://mirror.gcr.io/']))
        self.assertFalse(mirror.reported(None))
        self.assertFalse(mirror.reported(['https://other.example/']))

    def test_main_writes_reloads_and_waits_for_the_daemon(self):
        calls = []

        def run(command, **kwargs):
            calls.append(command)
            if command[:2] == ['docker', 'info']:
                return mock.Mock(returncode=0, stdout=json.dumps(['https://mirror.gcr.io/']) + '\n')
            if command[0] == 'install':
                Path(command[-1]).write_text(Path(command[-2]).read_text())
            return mock.Mock(returncode=0)

        with tempfile.TemporaryDirectory() as directory:
            config = Path(directory) / 'daemon.json'
            config.write_text(json.dumps({'cgroup-parent': '/actions_job'}))
            with mock.patch.object(mirror.subprocess, 'run', side_effect=run), \
                    mock.patch('sys.stdout'):
                self.assertEqual(mirror.main(['--config', str(config), '--no-sudo']), 0)
            self.assertEqual(json.loads(config.read_text()),
                             {'cgroup-parent': '/actions_job', 'registry-mirrors': ['https://mirror.gcr.io']})
        self.assertIn(['systemctl', 'reload', 'docker'], calls)
        self.assertEqual(calls[-1][:2], ['docker', 'info'])

    def test_main_fails_when_the_daemon_never_reports_the_mirror(self):
        def run(command, **kwargs):
            if command[:2] == ['docker', 'info']:
                return mock.Mock(returncode=0, stdout='null\n')
            if command[0] == 'install':
                Path(command[-1]).write_text(Path(command[-2]).read_text())
            return mock.Mock(returncode=0)

        with tempfile.TemporaryDirectory() as directory, \
                mock.patch.object(mirror.subprocess, 'run', side_effect=run), \
                mock.patch.object(mirror, 'RELOAD_TIMEOUT_SECONDS', 0):
            with self.assertRaisesRegex(SystemExit, 'did not report registry mirror'):
                mirror.main(['--config', str(Path(directory) / 'daemon.json'), '--no-sudo'])

    def test_pull_retries_with_backoff_then_succeeds(self):
        results = iter([1, 1, 0])
        delays = []
        with mock.patch.object(mirror.subprocess, 'run', side_effect=lambda *a, **k: mock.Mock(returncode=next(results), stderr='')), \
                mock.patch('sys.stdout'):
            self.assertEqual(mirror.pull(BK, delays=(1, 2, 3), sleep=delays.append), 3)
        self.assertEqual(delays, [1, 2])

    def test_pull_gives_up_after_the_bounded_attempts(self):
        delays = []
        with mock.patch.object(mirror.subprocess, 'run', return_value=mock.Mock(returncode=1, stderr='')) as run, \
                mock.patch('sys.stdout'):
            with self.assertRaisesRegex(SystemExit, 'after 3 attempts'):
                mirror.pull(BK, delays=(1, 2), sleep=delays.append)
        self.assertEqual(run.call_count, 3)
        self.assertEqual(delays, [1, 2])

    def test_pull_does_not_retry_a_permanent_error(self):
        for stderr in ('Error response from daemon: manifest unknown',
                       'invalid reference format',
                       'Error response from daemon: pull access denied for x',
                       'Error response from daemon: repository does not exist or may require docker login',
                       'Error response from daemon: manifest for mirror.gcr.io/library/x@sha256:ab not found',
                       'failed to resolve reference "mirror.gcr.io/library/x@sha256:ab": not found'):
            delays = []
            with mock.patch.object(mirror.subprocess, 'run', return_value=mock.Mock(returncode=1, stderr=stderr)) as run, \
                    mock.patch('sys.stdout'), mock.patch('sys.stderr') as err:
                with self.assertRaisesRegex(SystemExit, 'permanent error'):
                    mirror.pull(BK, delays=(1, 2), sleep=delays.append)
            self.assertEqual((run.call_count, delays), (1, []), stderr)
            self.assertIn(stderr, ''.join(c.args[0] for c in err.write.call_args_list))

    def test_pull_retries_transient_errors_and_shows_them(self):
        for stderr in ('toomanyrequests: quota exceeded',
                       'denied: Quota exceeded for quota metric',
                       'error parsing HTTP 404 response body: "404 page not found"',
                       'failed to authorize: failed to fetch oauth token: 401 Unauthorized',
                       'Get "https://mirror.gcr.io/v2/": dial tcp: lookup mirror.gcr.io: no such host',
                       'received unexpected HTTP status: 503 Service Unavailable',
                       'something docker never said before'):
            outcomes = [mock.Mock(returncode=1, stderr=stderr), mock.Mock(returncode=0, stderr='')]
            with mock.patch.object(mirror.subprocess, 'run', side_effect=outcomes), mock.patch('sys.stdout'), \
                    mock.patch('sys.stderr') as err:
                self.assertEqual(mirror.pull(BK, delays=(0,), sleep=lambda _: None), 2, stderr)
            self.assertIn(stderr, ''.join(c.args[0] for c in err.write.call_args_list))

    def test_pull_timeout_shows_dockers_partial_error(self):
        hung = mirror.subprocess.TimeoutExpired('docker', 1, stderr=b'pulling layer...')
        with mock.patch.object(mirror.subprocess, 'run', side_effect=[hung, mock.Mock(returncode=0, stderr='')]), \
                mock.patch('sys.stdout'), mock.patch('sys.stderr') as err:
            self.assertEqual(mirror.pull(BK, delays=(0,), sleep=lambda _: None), 2)
        self.assertIn('pulling layer...', ''.join(c.args[0] for c in err.write.call_args_list))

    def test_pull_timeout_counts_as_a_failed_attempt(self):
        outcomes = [mirror.subprocess.TimeoutExpired('docker', 1), mock.Mock(returncode=0, stderr='')]
        with mock.patch.object(mirror.subprocess, 'run', side_effect=outcomes), mock.patch('sys.stdout'):
            self.assertEqual(mirror.pull(BK, delays=(0,), sleep=lambda _: None), 2)

    def test_pull_refuses_an_unpinned_reference(self):
        with mock.patch.object(mirror.subprocess, 'run') as run:
            with self.assertRaisesRegex(SystemExit, 'pinned by @sha256'):
                mirror.pull('postgres:17-alpine')
        run.assert_not_called()

    def test_mirror_must_be_https(self):
        with self.assertRaises(SystemExit):
            mirror.main(['--mirror', 'http://mirror.gcr.io', '--no-sudo'])


class PostgresService(unittest.TestCase):
    def test_run_command_publishes_only_on_loopback_with_the_former_service_settings(self):
        command = postgres.run_command()
        self.assertEqual(command[-1], postgres.IMAGE)
        self.assertIn('127.0.0.1:5432:5432', command)
        for setting in ('POSTGRES_USER=postgres', 'POSTGRES_PASSWORD=local-ci-only', 'POSTGRES_DB=ai_sdlc_test'):
            self.assertIn(setting, command)
        self.assertIn('pg_isready -U postgres', command)

    def _main(self, statuses):
        calls = []

        def run(command, **kwargs):
            calls.append(command)
            if command[:2] == ['docker', 'inspect']:
                return mock.Mock(returncode=0, stdout=next(statuses) + '\n')
            return mock.Mock(returncode=0)

        with mock.patch.object(postgres.subprocess, 'run', side_effect=run), \
                mock.patch.object(postgres.ci_docker_hub_mirror, 'pull') as pull, mock.patch('sys.stdout'):
            try:
                return postgres.main([], sleep=lambda _: None), calls, pull
            except SystemExit as error:
                return error, calls, pull

    def test_main_pulls_with_retry_starts_and_waits_until_healthy(self):
        result, calls, pull = self._main(iter(['starting', 'starting', 'healthy']))
        self.assertEqual(result, 0)
        pull.assert_called_once_with(postgres.IMAGE)
        self.assertEqual(calls[0], postgres.run_command())

    def test_main_fails_and_prints_logs_when_unhealthy(self):
        result, calls, _ = self._main(iter(['starting', 'unhealthy']))
        self.assertIsInstance(result, SystemExit)
        self.assertIn('did not become healthy', str(result))
        self.assertEqual(calls[-1][:2], ['docker', 'logs'])


if __name__ == '__main__':
    unittest.main()
