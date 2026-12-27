#!/usr/bin/env python3
"""Tests for tools/release/daily_release.py (issue #1821).

Every refusal runs through main() against a real, throwaway git repository and
asserts that nothing was written (the only side effect the tool has), and has a
positive twin: the same input without the refusing condition is accepted.
Rendering is checked against golden files built from a repository with fixed
identities and dates, so its commit SHAs are stable.

Regenerate the golden files after an intended rendering change with
DAILY_RELEASE_UPDATE_GOLDEN=1 and review the diff.
"""
import contextlib
import copy
import html.parser
import io
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import time
import unittest
from unittest import mock

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import daily_release as dr  # noqa: E402

FIXTURES = HERE / 'fixtures'
FIXTURE_SHA = '0123456789abcdef0123456789abcdef01234567'
GIT_ENV = {
    'GIT_AUTHOR_NAME': 'Release Test', 'GIT_AUTHOR_EMAIL': 'release-test@invalid',
    'GIT_COMMITTER_NAME': 'Release Test', 'GIT_COMMITTER_EMAIL': 'release-test@invalid',
    'GIT_CONFIG_GLOBAL': os.devnull, 'GIT_CONFIG_NOSYSTEM': '1', 'LC_ALL': 'C', 'TZ': 'UTC',
}
HOSTILE_TITLE = 'fix: escape <script>alert("x")</script> & <img src=x onerror=y> `tick` *bold* [a](b) |pipe|'

# Values the refusal list must catch: (text, the rule that must name it).
LEAKS = {
    'ghp-token': ('use ghp_' + 'A1b2C3d4E5f6G7h8I9j0K1l2' + ' here', 'token-prefix'),
    'github-pat': ('github_pat_' + '11ABCDEFG0123456789abcdef', 'token-prefix'),
    'openai-key': ('key sk-' + 'proj0123456789abcdefXYZ', 'token-prefix'),
    'aws-key': ('AKIA' + 'ABCDEFGHIJKLMNOP', 'token-prefix'),
    'openshift-token': ('sha256~' + 'abcdefghijklmnopqrstuvwxyz012345', 'token-prefix'),
    'jwt': ('eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0In0.sig', 'jwt'),
    'private-key': ('-----BEGIN OPENSSH PRIVATE KEY-----', 'private-key'),
    'certificate': ('-----BEGIN CERTIFICATE-----', 'private-key'),
    'kubeconfig': ('client-key-data is set', 'kubeconfig-data'),
    'password-assignment': ('password=hunter2', 'credential-assignment'),
    'token-assignment': ('token: abc', 'credential-assignment'),
    'bearer': ('Authorization header Bearer abcdef123456', 'auth-header'),
    'url': ('see https://example.org/x', 'url'),
    'url-no-tld': ('ftp://files', 'url'),
    'email': ('contact someone@corp.example', 'email'),
    'ipv4': ('node at 10.89.0.109 now', 'ipv4'),
    'ipv4-edge': ('192.168.4.24:4222', 'ipv4'),
    'ipv6': ('fe80::1ff:fe23:4567:890a', 'ipv6'),
    'ipv6-full': ('2001:db8:85a3:0:0:8a2e:370:7334', 'ipv6'),
    'hostname': ('mirror.internal', 'hostname'),
    'fqdn': ('registry.example.com', 'hostname'),
    'localhost': ('localhost:8080', 'hostname'),
    'cluster-domain': ('apps.cluster-abc12.sandbox', 'cluster-domain'),
    'api-domain': ('api.ocp.lab', 'cluster-domain'),
    'svc': ('gateway.ai-sdlc.svc', 'hostname'),
    'home-path': ('/home/someone/project', 'home-path'),
    'root-path': ('run from /root', 'home-path'),
    'macos-home': ('/Users/someone', 'home-path'),
    'tilde': ('read ~/kubeconfig', 'home-path'),
    'windows-home': ('C:\\Users\\someone', 'home-path'),
    'opaque-mixed': ('Zm9vYmFyQmF6UXV4MTIzNDU2Nzg5MA', 'opaque-string'),
    'opaque-alnum': ('a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6e7f8', 'opaque-string'),
}
# Free text that must pass (no false refusal).
BENIGN = [
    'Run ./install.sh openshift up --config FILE from a checkout of this tag.',
    'See docs/operations/openshift.md and #1305 for details.',
    'runtime/k8s/internal/normalizedevent/normalizedevent.go is unchanged.',
    'Model tokens are counted per call, not estimated.',
    'Each Kata verification takes about 7.3 minutes; the clock read 12:30:45.',
    'Verify get.sh and SHA256SUMS.sigstore.json with cosign v3.1.6.',
    'Upgrading from v0.2.0-beta.1 needs no migration.',
    'The commit 64768e2aaaf96a49b302037664407d4a0910e508 was validated.',
    'Bring your own model endpoint (OpenAI Chat Completions).',
]


def git(repo, *args, env=None):
    environment = dict(os.environ, **GIT_ENV, **(env or {}))
    return subprocess.run(['git', '-C', str(repo), '-c', 'commit.gpgsign=false', '-c', 'tag.gpgsign=false', *args],
                          check=True, capture_output=True, text=True, env=environment).stdout.strip()


def commit(repo, subject, when, body=None):
    with open(Path(repo) / 'log.txt', 'a', encoding='utf-8') as handle:
        handle.write(subject + '\n')
    git(repo, 'add', 'log.txt')
    message = ['-m', subject] + (['-m', body] if body else [])
    git(repo, 'commit', '-q', *message, env={'GIT_AUTHOR_DATE': when, 'GIT_COMMITTER_DATE': when})
    return git(repo, 'rev-parse', 'HEAD')


def make_repo(root):
    """A small main history: tag v0.2.0-beta.1, then six first-parent commits
    (one a merge commit), with fixed identities and dates."""
    repo = Path(root) / 'repo'
    repo.mkdir()
    git(repo, 'init', '-q', '-b', 'main')
    commit(repo, 'Initial import', '2026-12-20T10:00:00Z')
    git(repo, 'tag', 'v0.2.0-beta.1')
    commit(repo, 'feat(release): daily release notes as code (#10)', '2026-12-26T09:00:00Z')
    commit(repo, HOSTILE_TITLE + ' (#11)', '2026-12-26T10:00:00Z')
    commit(repo, 'chore(deps): bump @types/node and @vitejs/plugin-react (#12)', '2026-12-26T11:00:00Z')
    commit(repo, 'Direct commit without a pull request number', '2026-12-26T12:00:00Z')
    git(repo, 'checkout', '-q', '-b', 'topic')
    commit(repo, 'topic work', '2026-12-26T13:00:00Z')
    git(repo, 'checkout', '-q', 'main')
    git(repo, 'merge', '-q', '--no-ff', 'topic', '-m', 'Merge pull request #13 from contributor/topic',
        '-m', 'Refuse a candidate with red checks', env={'GIT_AUTHOR_DATE': '2026-12-26T14:00:00Z',
                                                       'GIT_COMMITTER_DATE': '2026-12-26T14:00:00Z'})
    head = commit(repo, 'docs(release): the daily release runbook (closes #9) (#14)', '2026-12-26T15:00:00Z')
    git(repo, 'update-ref', 'refs/remotes/origin/main', head)
    return repo, head


class TagCollector(html.parser.HTMLParser):
    def __init__(self):
        super().__init__()
        self.tags = []

    def handle_starttag(self, tag, attrs):
        self.tags.append((tag, attrs))


class Case(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls._tmp = tempfile.TemporaryDirectory()
        cls.repo, cls.head = make_repo(cls._tmp.name)
        cls.tag_commit = git(cls.repo, 'rev-parse', 'v0.2.0-beta.1^{commit}')

    @classmethod
    def tearDownClass(cls):
        cls._tmp.cleanup()

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.dir = Path(self.tmp.name)
        self.out_parent = self.dir / 'out'
        self.out_parent.mkdir()
        self.output = self.out_parent / 'release'
        evidence = json.loads((FIXTURES / 'evidence.json').read_text(encoding='utf-8'))
        evidence['revision'] = self.head
        evidence['install']['from_revision'] = self.tag_commit
        self.evidence = evidence
        checks = json.loads((FIXTURES / 'checks.json').read_text(encoding='utf-8'))
        for run in checks['check_runs']:
            run['head_sha'] = self.head
        self.checks = checks
        self.context = json.loads((FIXTURES / 'context.json').read_text(encoding='utf-8'))
        self.version = 'v0.2.0-beta.2'
        self.previous = 'v0.2.0-beta.1'
        self.candidate = self.head
        self.main_ref = 'refs/remotes/origin/main'

    def tearDown(self):
        self.tmp.cleanup()

    def write(self, name, value):
        path = self.dir / name
        if isinstance(value, (bytes, str)):
            path.write_bytes(value if isinstance(value, bytes) else value.encode('utf-8'))
        else:
            path.write_text(json.dumps(value), encoding='utf-8')
        return path

    def argv(self, context=True):
        argv = ['--version', self.version, '--previous-tag', self.previous, '--candidate', self.candidate,
                '--evidence', str(self.write('evidence.json', self.evidence)),
                '--checks', str(self.write('checks.json', self.checks)),
                '--main-ref', self.main_ref, '--repo', str(self.repo), '--output', str(self.output)]
        if context:
            argv += ['--context', str(self.write('context.json', self.context))]
        return argv

    def run_main(self, argv=None):
        stdout, stderr = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            code = dr.main(self.argv() if argv is None else argv)
        return code, stdout.getvalue(), stderr.getvalue()

    def assert_refused(self, code_name, argv=None, secret=None):
        before = sorted(os.listdir(self.out_parent))
        code, stdout, stderr = self.run_main(argv)
        self.assertEqual(code, 1, stderr)
        self.assertTrue(stderr.startswith('refused: %s:' % code_name), stderr)
        self.assertEqual(stdout, '')
        # No output, no staging sibling: nothing was written.
        self.assertEqual(sorted(os.listdir(self.out_parent)), before)
        self.assertFalse(self.output.exists())
        if secret is not None:
            self.assertNotIn(secret, stderr)
        return stderr

    def assert_accepted(self, argv=None):
        code, stdout, stderr = self.run_main(argv)
        self.assertEqual(code, 0, stderr)
        self.assertEqual(sorted(os.listdir(self.output)), [dr.NOTES_NAME, dr.DECK_NAME])
        entries = os.listdir(self.out_parent)
        self.assertIn(self.output.name, entries)
        self.assertEqual([name for name in entries if name.startswith('.')], [])  # no staging left
        return ((self.output / dr.NOTES_NAME).read_text(encoding='utf-8'),
                (self.output / dr.DECK_NAME).read_text(encoding='utf-8'))


class AcceptanceTest(Case):
    def test_fixture_release_is_accepted(self):
        notes, deck = self.assert_accepted()
        self.assertIn('# ai-sdlc v0.2.0-beta.2 (pre-release)', notes)
        self.assertIn('upgrade from v0.2.0-beta.1: pass in 734 s', notes)

    def test_without_context(self):
        notes, _ = self.assert_accepted(self.argv(context=False))
        self.assertIn('No highlights were recorded', notes)
        self.assertIn(dr.DEFAULT_UPGRADE[0].replace('.', '.', 1), notes.replace('\\', ''))

    def test_upgrade_from_another_revision_names_its_commit(self):
        self.evidence['install']['from_revision'] = 'ab' * 20
        notes, _ = self.assert_accepted()
        self.assertIn('upgrade from abababababab: pass', notes)

    def test_fresh_install_needs_no_origin(self):
        # Positive twin of evidence-upgrade-without-origin.
        self.evidence['install']['mode'] = 'install'
        del self.evidence['install']['from_revision']
        notes, _ = self.assert_accepted()
        self.assertIn('fresh install: pass in 734 s', notes)

    def test_evidence_dated_on_the_commit_day_is_accepted(self):
        # Positive twin of evidence-predates-candidate (the head is 2026-12-26).
        self.evidence['date'] = '2026-12-26'
        self.assert_accepted()

    def test_skipped_and_neutral_checks_are_green(self):
        self.checks['check_runs'][0]['conclusion'] = 'neutral'
        self.assert_accepted()

    def test_paginated_listings(self):
        runs = self.checks['check_runs']
        total = len(runs)
        pages = [{'total_count': total, 'check_runs': runs[:3]}, {'total_count': total, 'check_runs': runs[3:]}]
        self.checks = pages  # gh api --paginate --slurp
        self.assert_accepted()
        self.output = self.out_parent / 'concatenated'
        argv = self.argv()
        argv[argv.index('--checks') + 1] = str(self.write('pages.json', '\n'.join(json.dumps(p) for p in pages)))
        self.assert_accepted(argv)

    def test_newer_minor_and_next_beta_versions(self):
        self.version = 'v0.2.0-beta.3'
        self.assert_accepted()
        self.version, self.output = 'v0.3.0-beta.1', self.out_parent / 'minor'
        self.assert_accepted()

    def test_benign_free_text_is_accepted(self):
        self.context['limitations'] = BENIGN
        notes, _ = self.assert_accepted()
        self.assertIn('Model tokens are counted per call', notes)


class ArgumentRefusalTest(Case):
    def test_version_format(self):
        for version in ('v0.2.0-rc.1', 'v0.2.0-beta.0', '0.2.0-beta.2', 'v0.2.0-beta.02', 'v0.2.0-beta.2\n',
                        'v0.2.0', 'v0.2.0-beta.2+x', 'V0.2.0-beta.2', 'v0.2.0-beta.12345'):
            with self.subTest(version=version):
                self.version = version
                self.assert_refused('version-format')

    def test_previous_tag_format(self):
        for previous in ('beta.1', 'v0.2.0-beta', 'v0.2.0-gamma.1', 'v0.2.0-beta.1 '):
            with self.subTest(previous=previous):
                self.previous = previous
                self.assert_refused('previous-tag-format')

    def test_candidate_format(self):
        for candidate in (self.head[:12], self.head.upper(), self.head + '0', 'main', 'HEAD'):
            with self.subTest(candidate=candidate):
                self.candidate = candidate
                self.assert_refused('candidate-format')

    def test_version_not_newer(self):
        for version in ('v0.2.0-beta.1', 'v0.1.9-beta.9'):
            with self.subTest(version=version):
                self.version = version
                self.assert_refused('version-not-newer')
        self.version, self.previous = 'v0.2.0-beta.9', 'v0.2.0-rc.1'
        self.assert_refused('version-not-newer')
        self.previous = 'v0.2.0'
        self.assert_refused('version-not-newer')

    def test_tag_exists(self):
        git(self.repo, 'tag', 'v0.2.0-beta.2', self.tag_commit)
        try:
            self.assert_refused('tag-exists')
        finally:
            git(self.repo, 'tag', '-d', 'v0.2.0-beta.2')
        self.assert_accepted()

    def test_existing_tag_on_the_candidate_reproduces(self):
        # Positive twin: a published release is reproduced from its own tag.
        git(self.repo, 'tag', '-a', 'v0.2.0-beta.2', self.head, '-m', 'release')
        try:
            notes, _ = self.assert_accepted()
        finally:
            git(self.repo, 'tag', '-d', 'v0.2.0-beta.2')
        self.assertEqual(notes, (FIXTURES / 'expected' / dr.NOTES_NAME).read_text(encoding='utf-8'))


class EvidenceRefusalTest(Case):
    def test_revision_mismatch(self):
        for revision in (self.tag_commit, 'f' * 40):
            with self.subTest(revision=revision):
                self.evidence['revision'] = revision
                self.assert_refused('evidence-revision-mismatch')

    def test_predates_candidate(self):
        self.evidence['date'] = '2026-12-25'
        self.assert_refused('evidence-predates-candidate')

    def test_required_fields(self):
        paths = [('schema',), ('revision',), ('date',), ('cluster',), ('install',), ('flow',), ('stages',), ('model',),
                 ('cluster', 'kind'), ('cluster', 'platform'), ('install', 'mode'), ('install', 'result'),
                 ('install', 'seconds'), ('flow', 'lane'), ('flow', 'outcome'), ('flow', 'attempts'),
                 ('flow', 'stop_reason'), ('model', 'calls'), ('model', 'input_tokens'), ('model', 'output_tokens')]
        base = copy.deepcopy(self.evidence)
        for path in paths:
            with self.subTest(path=path):
                self.evidence = copy.deepcopy(base)
                target = self.evidence
                for key in path[:-1]:
                    target = target[key]
                del target[path[-1]]
                self.assert_refused('evidence-schema')

    def test_outcome_not_a_pass(self):
        for outcome in ('fail', 'uncertain'):
            with self.subTest(outcome=outcome):
                self.evidence['flow']['outcome'] = outcome
                self.assert_refused('evidence-outcome-not-pass')
        for outcome in ('PASS', 'passed', 'delivered', True, None, 1):
            with self.subTest(outcome=outcome):
                self.evidence['flow']['outcome'] = outcome
                self.assert_refused('evidence-schema')

    def test_install_not_a_pass(self):
        self.evidence['install']['result'] = 'fail'
        self.assert_refused('evidence-install-not-pass')

    def test_stop_reason_on_pass(self):
        self.evidence['flow']['stop_reason'] = 'generation-no-change'
        self.assert_refused('evidence-stop-reason-on-pass')

    def test_upgrade_without_origin(self):
        del self.evidence['install']['from_revision']
        self.assert_refused('evidence-upgrade-without-origin')

    def test_extra_fields(self):
        for where in ((), ('cluster',), ('install',), ('flow',), ('model',)):
            with self.subTest(where=where):
                evidence = copy.deepcopy(self.evidence)
                target = evidence
                for key in where:
                    target = target[key]
                target['notes'] = 'benign'
                self.evidence = evidence
                self.assert_refused('evidence-schema')
                self.setUp()
        self.evidence['stages'][0]['host'] = 'benign'
        self.assert_refused('evidence-schema')

    def test_duplicate_stage(self):
        self.evidence['stages'].append({'name': 'review', 'seconds': 1})
        self.assert_refused('evidence-duplicate-stage')

    def test_values_out_of_range(self):
        cases = [(('date',), '2026-02-30'), (('date',), '2026-13-01'), (('flow', 'attempts'), 0),
                 (('install', 'seconds'), -1), (('install', 'seconds'), 1.5), (('model', 'calls'), True),
                 (('cluster', 'kind'), 'eks'), (('cluster', 'platform'), 'openshift'), (('flow', 'lane'), 'Fix'),
                 (('revision',), self.head[:12]), (('install', 'from_revision'), 'main')]
        base = copy.deepcopy(self.evidence)
        for path, value in cases:
            with self.subTest(path=path, value=value):
                self.evidence = copy.deepcopy(base)
                target = self.evidence
                for key in path[:-1]:
                    target = target[key]
                target[path[-1]] = value
                self.assert_refused('evidence-schema')

    def test_unreadable(self):
        good = json.dumps(self.evidence)
        for name, text in (('duplicate key', good[:-1] + ', "date": "2026-12-27"}'),
                           ('nan', good.replace('734', 'NaN')), ('infinity', good.replace('734', 'Infinity')),
                           ('huge float', good.replace('734', '1e999')),
                           ('truncated', good[:-1]), ('empty', ''), ('not utf-8', b'\xff\xfe{}'),
                           ('nested', '[' * 100000 + ']' * 100000),
                           ('nested within the size cap', '{"a":' * 17 + '1' + '}' * 17),
                           ('oversize', ' ' * (dr.MAX_INPUT_BYTES + 1) + good)):
            with self.subTest(case=name):
                argv = self.argv()
                argv[argv.index('--evidence') + 1] = str(self.write('bad.json', text))
                stderr = self.assert_refused('evidence-unreadable', argv)
                if name == 'oversize':
                    self.assertIn('larger than', stderr)
                if name == 'nested within the size cap':
                    self.assertIn('deeper than', stderr)
        argv = self.argv()
        argv[argv.index('--evidence') + 1] = str(self.dir / 'missing.json')
        self.assert_refused('evidence-unreadable', argv)

    def test_depth_limit_has_a_positive_twin(self):
        self.assertEqual(dr._depth(json.loads('{"a":' * 16 + '1' + '}' * 16)), 16)
        self.assertEqual(dr._depth(json.loads('[' * 40 + ']' * 40)), dr.MAX_DEPTH + 1)  # walk stops early
        self.assertLessEqual(dr._depth(self.evidence), dr.MAX_DEPTH)

    def test_two_concatenated_values(self):
        argv = self.argv()
        argv[argv.index('--evidence') + 1] = str(self.write('two.json', json.dumps(self.evidence) * 2))
        self.assert_refused('evidence-schema', argv)

    def test_not_an_object(self):
        for value in ([], 'pass', 1, None):
            with self.subTest(value=value):
                argv = self.argv()
                argv[argv.index('--evidence') + 1] = str(self.write('value.json', json.dumps(value)))
                self.assert_refused('evidence-schema', argv)


class SanitizationTest(Case):
    def test_every_leak_is_refused_in_the_evidence_before_the_schema(self):
        for name, (leak, _) in LEAKS.items():
            with self.subTest(rule=name):
                self.setUp()
                self.evidence['notes'] = leak  # also an extra field: the leak is reported first
                stderr = self.assert_refused('evidence-sensitive', secret=leak)
                self.assertIn('$.notes', stderr)

    def test_every_leak_is_refused_in_a_key(self):
        for name, (leak, _) in LEAKS.items():
            with self.subTest(rule=name):
                self.setUp()
                self.evidence['flow'][leak] = 'x'
                self.assert_refused('evidence-sensitive', secret=leak)

    def test_every_leak_is_refused_in_the_context(self):
        for name, (leak, _) in LEAKS.items():
            for field in ('highlights', 'limitations', 'upgrade'):
                with self.subTest(rule=name, field=field):
                    self.setUp()
                    self.context[field] = ['Benign first line.', 'Text around ' + leak + ' and after.']
                    stderr = self.assert_refused('context-sensitive', secret=leak)
                    self.assertIn('$.%s[1]' % field, stderr)

    def test_sensitive_key_is_not_echoed(self):
        key = 'ghp_' + 'abcdefghijklmnopqrstuvwx'
        self.evidence[key] = 'x'
        stderr = self.assert_refused('evidence-sensitive', secret=key)
        self.assertIn('$.<key> (key) [token-prefix]', stderr)

    def test_oversize_string_is_refused_unscanned(self):
        self.evidence['notes'] = 'a' * (dr.MAX_SCANNED_CHARS + 1)
        stderr = self.assert_refused('evidence-sensitive')
        self.assertIn('[oversize-string]', stderr)

    def test_scan_is_linear(self):
        # Every pattern starts only at the beginning of a run; a quadratic
        # pattern takes seconds on these, a linear one milliseconds.
        texts = ['a.' * 2048, 'a@' * 2048, '1.' * 2048, 'a-.' * 1365, ':' * 4096, 'aB3' * 1365, '0:' * 2048]
        started = time.monotonic()
        for _ in range(20):
            for text in texts:
                dr.sensitive_rules(text)
        self.assertLess(time.monotonic() - started, 5.0)

    def test_each_leak_is_named_by_its_rule(self):
        # Rules overlap (an opaque token is also a long mixed string), so each
        # leak asserts the rule meant for it: removing one rule is caught.
        for name, (leak, rule) in LEAKS.items():
            with self.subTest(leak=name):
                self.assertIn(rule, dr.sensitive_rules(leak))

    def test_rule_names_are_reported(self):
        self.assertEqual(dr.sensitive_rules('10.0.0.1'), ['ipv4'])
        self.assertEqual(dr.sensitive_rules('/home/x'), ['home-path'])
        self.assertIn('url', dr.sensitive_rules('https://example.org'))
        self.assertEqual(dr.sensitive_rules('12:30:45 and 1:2:3'), [])
        for text in BENIGN:
            with self.subTest(text=text):
                self.assertEqual(dr.sensitive_rules(text), [])

    def test_context_schema(self):
        cases = [{'schema': 'ai-sdlc/daily-release-context/v1', 'notes': []},
                 {'highlights': ['x']},
                 {'schema': 'ai-sdlc/daily-release-context/v1', 'highlights': ['line\nbreak']},
                 {'schema': 'ai-sdlc/daily-release-context/v1', 'highlights': ['']},
                 {'schema': 'ai-sdlc/daily-release-context/v1', 'highlights': ['x' * 601]},
                 {'schema': 'ai-sdlc/daily-release-context/v1', 'highlights': ['x'] * 13},
                 {'schema': 'ai-sdlc/daily-release-context/v1', 'highlights': 'x'}]
        for context in cases:
            with self.subTest(context=context):
                self.context = context
                self.assert_refused('context-schema')


class ChecksRefusalTest(Case):
    def test_wrong_revision(self):
        self.checks['check_runs'][-1]['head_sha'] = self.tag_commit
        self.assert_refused('checks-wrong-revision')
        del self.checks['check_runs'][-1]['head_sha']
        self.assert_refused('checks-wrong-revision')

    def test_red_checks(self):
        for status, conclusion in (('completed', 'failure'), ('completed', 'cancelled'), ('completed', 'timed_out'),
                                   ('completed', 'action_required'), ('completed', 'stale'),
                                   ('completed', 'startup_failure'), ('completed', None), ('in_progress', None),
                                   ('queued', None), ('in_progress', 'success')):
            with self.subTest(status=status, conclusion=conclusion):
                self.setUp()
                self.checks['check_runs'][-1].update(status=status, conclusion=conclusion)
                stderr = self.assert_refused('checks-red')
                self.assertIn(self.checks['check_runs'][-1]['name'], stderr)

    def test_truncated_listing(self):
        self.checks['total_count'] += 1
        self.assert_refused('checks-incomplete')
        self.setUp()
        runs = self.checks['check_runs']
        self.checks = [{'total_count': len(runs), 'check_runs': runs[:3]}]
        self.assert_refused('checks-incomplete')
        self.checks = [{'total_count': len(runs), 'check_runs': runs[:3]},
                       {'total_count': len(runs) + 1, 'check_runs': runs[3:]}]
        self.assert_refused('checks-incomplete')

    def test_empty(self):
        self.checks = {'total_count': 0, 'check_runs': []}
        self.assert_refused('checks-empty')

    def test_unreadable(self):
        for checks in ({'check_runs': []}, {'total_count': '1', 'check_runs': []}, {'total_count': True, 'check_runs': []},
                       {'total_count': 1, 'check_runs': [{'head_sha': FIXTURE_SHA}]}, [], 'x', [1]):
            with self.subTest(checks=checks):
                self.checks = checks
                self.assert_refused('checks-unreadable' if checks != [] else 'checks-incomplete')

    def test_no_images(self):
        runs = [run for run in self.checks['check_runs'] if not run['name'].startswith('images (')]
        self.checks = {'total_count': len(runs), 'check_runs': runs}
        self.assert_refused('checks-no-images')

    def test_unsigned_image(self):
        runs = [run for run in self.checks['check_runs'] if run['name'] != 'sign (worker)']
        self.checks = {'total_count': len(runs), 'check_runs': runs}
        stderr = self.assert_refused('checks-unsigned-image')
        self.assertIn('worker', stderr)


class HistoryRefusalTest(Case):
    def test_unknown_commit(self):
        self.candidate = 'e' * 40
        self.evidence['revision'] = self.candidate
        for run in self.checks['check_runs']:
            run['head_sha'] = self.candidate
        self.assert_refused('git-unknown-commit')

    def test_unknown_main_ref(self):
        self.main_ref = 'refs/remotes/origin/missing'
        self.assert_refused('git-unknown-commit')

    def test_unknown_tag(self):
        self.previous = 'v0.1.0-alpha.4'
        self.assert_refused('git-unknown-tag')

    def _retarget(self, sha):
        self.candidate = sha
        self.evidence['revision'] = sha
        for run in self.checks['check_runs']:
            run['head_sha'] = sha

    def test_not_on_main(self):
        git(self.repo, 'checkout', '-q', '-b', 'unmerged', self.head)
        try:
            unmerged = commit(self.repo, 'unmerged work (#99)', '2026-12-26T16:00:00Z')
        finally:
            git(self.repo, 'checkout', '-q', 'main')
        self._retarget(unmerged)
        self.assert_refused('git-not-on-main')

    def test_not_descendant(self):
        git(self.repo, 'checkout', '-q', '-b', 'old-line', self.tag_commit + '~0')
        try:
            git(self.repo, 'checkout', '-q', '--orphan', 'other')
            other = commit(self.repo, 'unrelated root', '2026-12-20T11:00:00Z')
            git(self.repo, 'tag', 'v0.1.0-beta.1', other)
        finally:
            git(self.repo, 'checkout', '-q', '-f', 'main')
        try:
            self.previous = 'v0.1.0-beta.1'
            self.assert_refused('git-not-descendant')
        finally:
            git(self.repo, 'tag', '-d', 'v0.1.0-beta.1')

    def test_nothing_to_release(self):
        self._retarget(self.tag_commit)
        self.evidence['date'] = '2026-12-27'
        stderr = self.assert_refused('git-nothing-to-release')
        # Refused by the first guard, before git log runs.
        self.assertIn('the candidate is the commit of v0.2.0-beta.1', stderr)

    def test_output_exists(self):
        self.output.mkdir()
        before = sorted(os.listdir(self.out_parent))
        code, _, stderr = self.run_main()
        self.assertEqual(code, 1)
        self.assertTrue(stderr.startswith('refused: output-exists:'), stderr)
        self.assertEqual(sorted(os.listdir(self.out_parent)), before)
        self.assertEqual(os.listdir(self.output), [])

    def test_crash_while_writing_leaves_no_output(self):
        with mock.patch.object(dr.os, 'rename', side_effect=OSError('disk full')):
            with self.assertRaises(OSError):
                self.run_main()
        self.assertEqual(os.listdir(self.out_parent), [])


class RenderingTest(Case):
    def test_hostile_titles_are_escaped_in_the_deck(self):
        _, deck = self.assert_accepted()
        self.assertNotIn('<script', deck.lower())
        self.assertNotIn('<img', deck.lower())
        self.assertIn('&lt;script&gt;alert(&quot;x&quot;)&lt;/script&gt;', deck)
        # Only the tags the renderer writes appear.
        tags = set(re.findall(r'<\s*/?\s*([a-zA-Z0-9!]+)', deck))
        self.assertLessEqual(tags, {'!DOCTYPE', 'html', 'head', 'meta', 'title', 'style', 'body', 'div', 'h1', 'h2',
                                    'h3', 'p', 'ul', 'li', 'table', 'tr', 'th', 'td', 'code', 'br'})

    def test_deck_is_self_contained(self):
        _, deck = self.assert_accepted()
        parser = TagCollector()
        parser.feed(deck)
        parser.close()
        attributes = {name for _, attrs in parser.tags for name, _ in attrs}
        self.assertLessEqual(attributes, {'lang', 'charset', 'http-equiv', 'content', 'class', 'style'})
        self.assertNotIn('link', {tag for tag, _ in parser.tags})
        for marker in ('url(', '@import', '<script', 'javascript:'):
            self.assertNotIn(marker, deck.lower())

    def test_deck_has_the_fixed_slides(self):
        _, deck = self.assert_accepted()
        self.assertEqual(deck.count('<div class="slide">'), 6)
        headings = re.findall(r'<h[12][^>]*>(.*?)</h[12]>', deck)
        self.assertEqual(headings, ['ai-sdlc v0.2.0-beta.2', 'Highlights', 'Validation evidence',
                                    'What changed since v0.2.0-beta.1', 'Known limitations',
                                    'How to install and give feedback'])
        self.assertEqual(deck.count('page-break-before: always'), 5)

    def test_hostile_titles_are_escaped_in_the_notes(self):
        notes, _ = self.assert_accepted()
        line = next(line for line in notes.splitlines() if 'alert' in line)
        self.assertNotIn('<', line.replace('\\<', ''))
        self.assertNotIn('&', line.replace('\\&', ''))
        self.assertIn('\\`tick\\`', line)
        self.assertIn('\\*bold\\*', line)
        self.assertIn('\\[a\\](b)', line)
        self.assertIn('\\|pipe\\|', line)
        self.assertTrue(line.endswith('(#11)'))

    def test_mentions_are_code_spans(self):
        notes, deck = self.assert_accepted()
        self.assertIn('bump `@types/node` and `@vitejs/plugin-react` (#12)', notes)
        self.assertNotRegex(notes, r'(?<!`)@(?:types|vitejs)')

    def test_pull_request_numbers_and_groups(self):
        notes, _ = self.assert_accepted()
        changes = notes.split('## What changed since v0.2.0-beta.1')[1].split('## Known limitations')[0]
        self.assertIn('6 changes on `main`', changes)
        self.assertEqual(re.findall(r'^### (.+)$', changes, re.M),
                         ['Features', 'Fixes', 'Documentation', 'Maintenance', 'Other changes'])
        self.assertIn('- Refuse a candidate with red checks (#13)', changes)
        self.assertIn('- docs(release): the daily release runbook (closes #9) (#14)', changes)
        direct = git(self.repo, 'rev-parse', 'main~2')
        self.assertIn('- Direct commit without a pull request number (%s)' % direct[:12], changes)
        self.assertNotIn('topic work', changes)  # first parent only

    def test_classify(self):
        cases = {'feat: x': 'features', 'feat(a)!: x': 'features', 'fix(a): x': 'fixes', 'Fix the gate': 'fixes',
                 'perf: x': 'fixes', 'security(executor): x': 'security', 'docs: x': 'docs', 'ci: x': 'ci',
                 'build(worker): x': 'ci', 'chore(deps): x': 'maintenance', 'test: x': 'maintenance',
                 'refs #1757 (S8a): x': 'other', 'feature: x': 'other', 'Fixture cleanup': 'other'}
        for title, group in cases.items():
            with self.subTest(title=title):
                self.assertEqual(dr.classify(title), group)

    def test_deck_changes_budget(self):
        items = [{'sha': '%040x' % index, 'number': index, 'title': 'feat: item %d' % index, 'group': 'features'}
                 for index in range(1, 30)]
        items.append({'sha': 'f' * 40, 'number': None, 'title': 'x' * 200, 'group': 'other'})
        rows = dr.deck_changes(items)
        self.assertEqual(rows[0], ('Features', 29, ['feat: item 1 (#1)'], 28))
        self.assertEqual(len(rows[1][2][0]), dr.DECK_TITLE_CHARS + len(' (ffffffffffff)'))


class DeterminismTest(Case):
    def test_golden_files(self):
        notes, deck = self.assert_accepted()
        golden = {dr.NOTES_NAME: notes, dr.DECK_NAME: deck}
        for name, text in golden.items():
            path = FIXTURES / 'expected' / name
            if os.environ.get('DAILY_RELEASE_UPDATE_GOLDEN') == '1':
                path.parent.mkdir(exist_ok=True)
                path.write_text(text, encoding='utf-8', newline='\n')
            with self.subTest(name=name):
                self.assertEqual(text, path.read_text(encoding='utf-8'))

    def test_same_output_under_other_environment(self):
        first = self.assert_accepted()
        self.output = self.out_parent / 'second'
        with mock.patch.dict(os.environ, {'TZ': 'Pacific/Kiritimati', 'LANG': 'de_DE.UTF-8', 'LC_ALL': 'de_DE.UTF-8',
                                          'GIT_CONFIG_PARAMETERS': "'log.decorate'='full' 'format.pretty'='oneline'"}):
            cwd = os.getcwd()
            os.chdir(self.dir)
            try:
                code, _, stderr = self.run_main()
            finally:
                os.chdir(cwd)
        self.assertEqual(code, 0, stderr)
        second = ((self.output / dr.NOTES_NAME).read_text(encoding='utf-8'),
                  (self.output / dr.DECK_NAME).read_text(encoding='utf-8'))
        self.assertEqual(first, second)

    def test_lf_line_endings(self):
        self.assert_accepted()
        for name in (dr.NOTES_NAME, dr.DECK_NAME):
            data = (self.output / name).read_bytes()
            self.assertNotIn(b'\r', data)
            self.assertTrue(data.endswith(b'\n'))


class SchemaTest(unittest.TestCase):
    def test_schemas_use_only_supported_keywords(self):
        for path in (dr.EVIDENCE_SCHEMA, dr.CONTEXT_SCHEMA):
            with self.subTest(path=path.name):
                dr.kit.check_schema(json.loads(path.read_text(encoding='utf-8')))

    def test_fixtures_are_valid(self):
        evidence = dr.read_json(FIXTURES / 'evidence.json', 'evidence')
        dr.check_evidence(evidence, FIXTURE_SHA, dr._load_schema(dr.EVIDENCE_SCHEMA))
        dr.check_context(dr.read_json(FIXTURES / 'context.json', 'context'), dr._load_schema(dr.CONTEXT_SCHEMA))
        count, images = dr.check_runs(dr.read_json(FIXTURES / 'checks.json', 'checks'), FIXTURE_SHA)
        self.assertEqual((count, images), (8, ['orchestrator', 'worker']))

    def test_every_documented_field_is_required_or_optional_by_design(self):
        schema = json.loads(dr.EVIDENCE_SCHEMA.read_text(encoding='utf-8'))
        self.assertEqual(set(schema['required']), set(schema['properties']))
        for name in ('cluster', 'flow', 'model'):
            node = schema['properties'][name]
            self.assertEqual(set(node['required']), set(node['properties']), name)
        self.assertEqual(set(schema['properties']['install']['properties']) - set(schema['properties']['install']['required']),
                         {'from_revision'})


if __name__ == '__main__':
    unittest.main()
