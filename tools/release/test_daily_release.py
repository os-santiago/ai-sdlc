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
import datetime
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
    'token-assignment': ('token: abc123def', 'credential-assignment'),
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
    'localhost': ('localhost:8080', 'localhost'),
    'cluster-domain': ('apps.cluster-abc12.sandbox', 'cluster-domain'),
    'api-domain': ('api.ocp.lab', 'cluster-domain'),
    'svc': ('gateway.ai-sdlc.svc', 'hostname'),
    'home-path': ('/home/someone/project', 'home-path'),
    'root-path': ('run from /root', 'home-path'),
    'macos-home': ('/Users/someone', 'home-path'),
    'tilde': ('read ~/kubeconfig', 'home-path'),
    'windows-home': ('C:\\Users\\someone', 'home-path'),
    'var-home': ('mounted at /var/home/someone/x', 'home-path'),
    'gitlab-token': ('glpat-' + 'abcdefghij0123456789', 'token-prefix'),
    'slack-token': ('xoxb-' + '0123456789-abcdefghij', 'token-prefix'),
    'hf-token': ('hf_' + 'AbCdEfGhIjKlMnOpQrSt', 'token-prefix'),
    'tld-fr': ('push to depot.exemple.fr', 'hostname'),
    'tld-ca': ('mirror.lab.ca', 'hostname'),
    'tld-br': ('repo.empresa.br', 'hostname'),
    'tld-eu': ('cache.vendor.eu', 'hostname'),
    'tld-edu': ('git.university.edu', 'hostname'),
    'tld-gov': ('portal.agency.gov', 'hostname'),
    'tld-priv': ('build.office.priv', 'hostname'),
    'fullwidth-dot': ('mirror\uff0einternal', 'hostname'),
    'ideographic-dot': ('mirror\u3002corp', 'hostname'),
    'fullwidth-ip': ('\uff11\uff10.0.0.1', 'ipv4'),
    'arabic-indic-ip': ('\u0661\u0660.\u0668\u0669.0.\u0661\u0660\u0669', 'ipv4'),
    'public-ip-no-version-context': ('host at 1.25.5.1 today', 'ipv4'),
    'private-ip-in-version-context': ('bump the pin to 10.89.0.109', 'ipv4'),
    'srv-path': ('installed under /srv/ai/install.sh', 'local-path'),
    'tmp-path': ('logs in /tmp/run-1', 'local-path'),
    'etc-path': ('edit /etc/hosts', 'local-path'),
    'public-host-lookalike': ('pull from evilgithub.com/x', 'hostname'),
    'url-public-userinfo': ('https://user@github.com/x', 'url'),
    'url-private-host': ('see https://wiki.office.priv/page', 'url'),
    'opaque-mixed': ('Zm9vYmFyQmF6UXV4MTIzNDU2Nzg5MA', 'opaque-string'),
    'opaque-alnum': ('a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6e7f8', 'opaque-string'),
    # Audit round 2: corporate and cloud domains are exact hosts, not wildcards.
    'corp-subdomain': ('ssh to bastion.corp.redhat.com', 'hostname'),
    'int-subdomain': ('jenkins.int.redhat.com is down', 'hostname'),
    'lab-subdomain': ('node1.lab.redhat.io rebooted', 'hostname'),
    'cloud-project-registry': ('push to myproj.us-docker.pkg.dev/app', 'hostname'),
    'foundation-subdomain': ('see internal.cncf.io', 'hostname'),
    'version-word-not-adjacent': ('fix: update allowlist for 52.14.3.9', 'ipv4'),
    'version-quad-outside-history': ('Bump golang to 1.25.5.1', 'ipv4'),
    'leading-zero-private-ip': ('cache at 10.0.0.01', 'ipv4'),
    'octal-private-ip': ('cache at 012.0.0.1', 'ipv4'),
    'homoglyph-tld': ('log in at evil.c\u043em', 'hostname'),
    'homoglyph-label': ('pull from re\u0440o.example', 'hostname'),
    'password-letters': ('password=hunterxyz', 'credential-assignment'),
    'password-colon-letters': ('password: correcthorse', 'credential-assignment'),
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
    # The audit's false positives (P2-3).
    'Mirror images from quay.io and registry.redhat.io.',
    'Basic authentication is not supported.',
    'Patch the apps.v1.Deployment rollout strategy.',
    'No secret: is stored in the evidence.',
    'The token: v1 format is unchanged.',
    'Read and/or write tools/release/fixtures and spec/README.md.',
    'Bearer tokens are rotated by the operator.',
    'Modules from k8s.io, golang.org and cel.dev; see https://github.com/os-santiago/ai-sdlc/issues/1.',
    'route.openshift.io and tekton.dev/v1 objects',
    'release-notes.md, get.sh, daily_release.py and go.mod',
    'the octets 300.1.2.3 and 01.2.3.4 are not addresses',
    'Mirror from registry.access.redhat.com, catalog.redhat.com and pkg.go.dev.',
]
# Commit subjects that must pass the history scan (versions=True): a dotted
# quad directly after a version word or a "v" is a version there. Evidence and
# context refuse them (audit round 2: context refuses every quad).
HISTORY_BENIGN = [
    'Bump golang to 1.25.5.1 and helm to v3.19.0.1.',
    'Tag v1.2.3.4 names a build.',
    'build(deps): bump helm from 3.19.0.1 to 3.19.0.2',
    'chore: pin python 3.12.1.0 in the image',
]


def git(repo, *args, env=None):
    environment = {key: value for key, value in os.environ.items() if key not in dr.GIT_LOCATION_VARIABLES}
    environment.update(GIT_ENV, **(env or {}))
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
        clock = mock.patch.object(dr, 'today', return_value=datetime.date(2026, 12, 27))
        clock.start()
        self.addCleanup(clock.stop)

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
        self.assertEqual(sorted(os.listdir(self.output)), sorted([dr.NOTES_NAME, dr.DECK_NAME, dr.CHECKS_NAME]))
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
        origin = git(self.repo, 'rev-parse', 'main~3')
        self.evidence['install']['from_revision'] = origin
        notes, _ = self.assert_accepted()
        self.assertIn('upgrade from %s: pass' % origin[:12], notes)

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
        self.context['limitations'], self.context['highlights'] = BENIGN[:12], BENIGN[12:]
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
                # Named by id, never by name (audit round 2).
                self.assertIn('check runs %d' % self.checks['check_runs'][-1]['id'], stderr)
                self.assertNotIn(self.checks['check_runs'][-1]['name'], stderr)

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
        stderr = self.assert_refused('checks-empty')
        self.assertIn('has no check runs', stderr)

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
        image = next(run['id'] for run in runs if run['name'] == 'images (worker)')
        self.assertIn('image check runs %d' % image, stderr)
        self.assertNotIn('worker', stderr)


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



LEAKY_SUBJECT = ('fix: allow 192.0.2.10 for /home/alice and ghp_' + 'A1b2C3d4E5f6G7h8I9j0K1l2'
                 + ' see https://evil.example/login (#15)')


class AuditRoundOneTest(Case):
    """Guards added for the independent audit at 3f59abe6."""

    def _extend_main(self, subject, when='2026-12-26T16:00:00Z', body=None, branch='extra'):
        git(self.repo, 'checkout', '-q', '-b', branch, self.head)
        try:
            sha = commit(self.repo, subject, when, body)
        finally:
            git(self.repo, 'checkout', '-q', 'main')
        self.addCleanup(git, self.repo, 'branch', '-q', '-D', branch)
        ref = 'refs/remotes/origin/' + branch
        git(self.repo, 'update-ref', ref, sha)
        self.addCleanup(git, self.repo, 'update-ref', '-d', ref)
        self.main_ref = ref
        self._retarget(sha)
        return sha

    def _retarget(self, sha):
        self.candidate = sha
        self.evidence['revision'] = sha
        for run in self.checks['check_runs']:
            run['head_sha'] = sha

    # P1-1: commit subjects go through the refusal list.
    def test_leaky_subject_is_refused_without_echo(self):
        sha = self._extend_main(LEAKY_SUBJECT)
        stderr = self.assert_refused('history-sensitive')
        for leak in ('192.0.2.10', '/home/alice', 'ghp_', 'evil.example', 'https://'):
            self.assertNotIn(leak, stderr)
        self.assertIn(sha[:12], stderr)
        for rule in ('home-path', 'hostname', 'ipv4', 'token-prefix', 'url'):
            self.assertIn(rule, stderr)

    def test_title_override_publishes_the_release(self):
        # Positive twin: the same history with a replacement title.
        sha = self._extend_main(LEAKY_SUBJECT)
        self.context['title_overrides'] = {sha: 'fix: allow the documented test range'}
        notes, deck = self.assert_accepted()
        self.assertIn('- fix: allow the documented test range (#15) (title redacted)\n', notes)
        self.assertIn('fix: allow the documented test range (#15) (title redacted)', deck)
        self.assertEqual(notes.count('(title redacted)'), 1)  # only the overridden commit
        self.assertIn(sha, notes)  # the release commit, in the header
        for text in (notes, deck):
            self.assertNotIn('192.0.2.10', text)
            self.assertNotIn('/home/alice', text)

    def test_leaky_override_is_refused(self):
        sha = self._extend_main(LEAKY_SUBJECT)
        self.context['title_overrides'] = {sha: 'see mirror.internal'}
        self.assert_refused('context-sensitive')
        self.context['title_overrides'] = {'main': 'x'}
        self.assert_refused('context-schema')

    def test_leaky_merge_body_line_is_refused(self):
        git(self.repo, 'checkout', '-q', '-b', 'leaky-topic', self.head)
        commit(self.repo, 'topic', '2026-12-26T16:00:00Z')
        git(self.repo, 'checkout', '-q', '-b', 'leaky-main', self.head)
        git(self.repo, 'merge', '-q', '--no-ff', 'leaky-topic', '-m', 'Merge pull request #16 from someone/topic',
            '-m', 'Point the cache at 10.1.2.3', env={'GIT_AUTHOR_DATE': '2026-12-26T17:00:00Z',
                                                    'GIT_COMMITTER_DATE': '2026-12-26T17:00:00Z'})
        sha = git(self.repo, 'rev-parse', 'HEAD')
        git(self.repo, 'checkout', '-q', 'main')
        for branch in ('leaky-topic', 'leaky-main'):
            self.addCleanup(git, self.repo, 'branch', '-q', '-D', branch)
        git(self.repo, 'update-ref', 'refs/remotes/origin/leaky', sha)
        self.addCleanup(git, self.repo, 'update-ref', '-d', 'refs/remotes/origin/leaky')
        self.main_ref = 'refs/remotes/origin/leaky'
        self._retarget(sha)
        stderr = self.assert_refused('history-sensitive')
        self.assertNotIn('10.1.2.3', stderr)

    # L5: bidi and separators are neutralized in titles, refused in context.
    def test_bidi_and_separators_in_titles_are_neutralized(self):
        for char in ('\u2028', '\u2029', '\u202a', '\u202e', '\u2066', '\u2069', '\x1b', '\x7f'):
            with self.subTest(char=repr(char)):
                self.setUp()
                self._extend_main('fix: safe%stext (#17)' % char, branch='bidi')
                notes, deck = self.assert_accepted()
                self.assertIn('fix: safe text (#17)', notes)
                self.assertIn('fix: safe text (#17)', deck)
                self.assertNotIn(char, notes + deck)
                self.doCleanups()

    def test_bidi_and_separators_in_context_are_refused(self):
        for char in ('\u2028', '\u2029', '\u202a', '\u202e', '\u2066', '\u2069'):
            with self.subTest(char=repr(char)):
                self.context['highlights'] = ['Plain %s text.' % char]
                self.assert_refused('context-schema')

    # P2-1, L1, L2: check runs.
    def _set(self, name, **fields):
        run = next(run for run in self.checks['check_runs'] if run['name'] == name)
        run.update(fields)

    def test_skipped_or_neutral_image_and_sign_runs_are_red(self):
        for name in ('images (worker)', 'sign (worker)'):
            for conclusion in ('skipped', 'neutral'):
                with self.subTest(name=name, conclusion=conclusion):
                    self.setUp()
                    self._set(name, conclusion=conclusion)
                    stderr = self.assert_refused('checks-red')
                    run_id = next(run['id'] for run in self.checks['check_runs'] if run['name'] == name)
                    self.assertIn('check runs %d' % run_id, stderr)
                    self.assertNotIn(name, stderr)

    def test_all_skipped_listing_is_refused(self):
        runs = [run for run in self.checks['check_runs'] if not run['name'].startswith(('images', 'sign'))]
        for run in runs:
            run['conclusion'] = 'skipped'
        self.checks = {'total_count': len(runs), 'check_runs': runs}
        self.assert_refused('checks-empty')
        runs[0]['conclusion'] = 'success'  # positive twin: past the guard, to the image rule
        self.assert_refused('checks-no-images')

    def test_image_runs_must_come_from_github_actions(self):
        for app in ({'slug': 'other-app'}, {}, None, 'github-actions'):
            with self.subTest(app=app):
                self.setUp()
                self._set('sign (orchestrator)', app=app)
                self.assert_refused('checks-red')
        self.setUp()
        self._set('lint', app={'slug': 'other-app'})  # other runs may come from any app, still green
        self.assert_accepted()

    def test_duplicate_or_missing_run_ids(self):
        self.checks['check_runs'][1]['id'] = self.checks['check_runs'][0]['id']
        self.assert_refused('checks-unreadable')
        for run_id in (None, '1001', True):
            with self.subTest(run_id=run_id):
                self.setUp()
                self.checks['check_runs'][1]['id'] = run_id
                self.assert_refused('checks-unreadable')

    def test_more_runs_than_the_total(self):
        self.checks['total_count'] -= 1
        self.assert_refused('checks-incomplete')

    # L3: tags.
    def _tag(self, name, ref):
        git(self.repo, 'tag', name, ref)
        self.addCleanup(git, self.repo, 'tag', '-d', name)

    def test_version_must_beat_every_existing_tag(self):
        self._tag('v0.2.0-beta.7', self.tag_commit)  # an older commit, a newer number
        stderr = self.assert_refused('version-not-newer')
        self.assertIn('v0.2.0-beta.7', stderr)
        self.version = 'v0.2.0-beta.8'
        self.assert_refused('previous-not-latest')  # beta.7 is now the newest tag on the history

    def test_candidate_already_released_under_another_tag(self):
        self._tag('v0.1.9', self.head)
        self.assert_refused('git-already-released')

    def test_previous_must_be_the_newest_tag_on_the_history(self):
        self._tag('v0.2.0-beta.3', 'main~1')
        self.version = 'v0.2.0-beta.4'
        stderr = self.assert_refused('previous-not-latest')
        self.assertIn('v0.2.0-beta.3', stderr)
        self.previous = 'v0.2.0-beta.3'  # positive twin
        self.evidence['install']['from_revision'] = git(self.repo, 'rev-parse', 'main~1')
        self.assert_accepted()

    def test_reproduction_after_a_later_release(self):
        git(self.repo, 'checkout', '-q', '-b', 'later', self.head)
        try:
            later = commit(self.repo, 'feat: later work (#20)', '2026-12-28T10:00:00Z')
        finally:
            git(self.repo, 'checkout', '-q', 'main')
        self.addCleanup(git, self.repo, 'branch', '-q', '-D', 'later')
        git(self.repo, 'update-ref', 'refs/remotes/origin/later', later)
        self.addCleanup(git, self.repo, 'update-ref', '-d', 'refs/remotes/origin/later')
        self.main_ref = 'refs/remotes/origin/later'
        self._tag('v0.2.0-beta.3', later)
        self.assert_refused('version-not-newer')  # a new release must beat beta.3
        self._tag('v0.2.0-beta.2', self.head)  # published: reproduce it
        notes, _ = self.assert_accepted()
        self.assertEqual(notes, (FIXTURES / 'expected' / dr.NOTES_NAME).read_text(encoding='utf-8'))

    def test_unrelated_and_non_release_tags_are_ignored(self):
        self._tag('security-log-signatures', self.head)
        self._tag('vnext', self.head)
        self.assert_accepted()

    # L4: dates and the upgrade origin.
    def test_evidence_in_the_future(self):
        self.evidence['date'] = '2026-12-29'
        self.assert_refused('evidence-in-future')
        self.evidence['date'] = '2026-12-28'  # one day of skew is allowed
        self.assert_accepted()

    def test_upgrade_origin_must_be_an_earlier_commit_of_the_candidate(self):
        for origin, message in (('ab' * 20, 'not a commit in this repository'),
                                (self.head, 'cannot start from the candidate')):
            with self.subTest(message=message):
                self.evidence['install']['from_revision'] = origin
                stderr = self.assert_refused('evidence-upgrade-origin')
                self.assertIn(message, stderr)
        git(self.repo, 'checkout', '-q', '-b', 'side', self.tag_commit)
        try:
            side = commit(self.repo, 'side work', '2026-12-21T10:00:00Z')
        finally:
            git(self.repo, 'checkout', '-q', 'main')
        self.addCleanup(git, self.repo, 'branch', '-q', '-D', 'side')
        self.evidence['install']['from_revision'] = side
        stderr = self.assert_refused('evidence-upgrade-origin')
        self.assertIn('not an ancestor', stderr)

    # L7: the committer date decides, not the author date.
    def test_committer_date_not_author_date(self):
        git(self.repo, 'checkout', '-q', '-b', 'late', self.head)
        try:
            git(self.repo, 'commit', '-q', '--allow-empty', '-m', 'late commit (#18)',
                env={'GIT_AUTHOR_DATE': '2026-12-20T10:00:00Z', 'GIT_COMMITTER_DATE': '2026-12-28T10:00:00Z'})
            sha = git(self.repo, 'rev-parse', 'HEAD')
        finally:
            git(self.repo, 'checkout', '-q', 'main')
        self.addCleanup(git, self.repo, 'branch', '-q', '-D', 'late')
        git(self.repo, 'update-ref', 'refs/remotes/origin/late', sha)
        self.addCleanup(git, self.repo, 'update-ref', '-d', 'refs/remotes/origin/late')
        self.main_ref = 'refs/remotes/origin/late'
        self._retarget(sha)
        self.evidence['date'] = '2026-12-27'  # after the author date, before the committer date
        self.assert_refused('evidence-predates-candidate')
        self.evidence['date'] = '2026-12-28'
        self.assert_accepted()

    # L8: the pull request number is the last (#N) only.
    def test_pull_request_suffix_anchoring(self):
        sha = self._extend_main('fix: follow-up of (#1714) (#1719)')
        notes, _ = self.assert_accepted()
        self.assertIn('- fix: follow-up of (#1714) (#1719)\n', notes)
        self.assertNotIn('(#1714) (#1719) (%s)' % sha[:12], notes)
        for subject, number, title in (('a (#1) (#2)', 2, 'a (#1)'), ('a (#1)x', None, 'a (#1)x'),
                                       ('a (#0)', None, 'a (#0)'), ('a(#12)  ', 12, 'a')):
            with self.subTest(subject=subject):
                match = dr.PR_SUFFIX.search(subject)
                self.assertEqual(int(match.group(1)) if match else None, number)
                self.assertEqual(subject[:match.start()] if match else subject, title)


class CodeRabbitRoundTest(Case):
    """Fixes for the CodeRabbit review of 08fe3853."""

    def test_shallow_clone_is_refused(self):
        shallow = self.dir / 'shallow'
        git(self.dir, 'clone', '-q', '--depth=1', '--no-local', 'file://' + str(self.repo), str(shallow))
        argv = self.argv()
        argv[argv.index('--repo') + 1] = str(shallow)
        argv[argv.index('--main-ref') + 1] = 'refs/remotes/origin/main'
        stderr = self.assert_refused('git-shallow', argv)
        self.assertIn('--unshallow', stderr)

    def test_integral_numbers_are_integers(self):
        for literal in ('734.0', '7.34e2'):
            with self.subTest(literal=literal):
                self.setUp()
                text = json.dumps(self.evidence).replace('"seconds": 734', '"seconds": ' + literal)
                self.assertIn(literal, text)
                argv = self.argv()
                argv[argv.index('--evidence') + 1] = str(self.write('integral.json', text))
                notes, _ = self.assert_accepted(argv)
                self.assertIn('pass in 734 s', notes)
        self.assertIsInstance(dr._finite_float('1.5'), float)

    def test_malformed_status_or_conclusion(self):
        for field, value in (('conclusion', ['success']), ('conclusion', 1), ('status', None), ('status', ['completed'])):
            with self.subTest(field=field, value=value):
                self.setUp()
                self.checks['check_runs'][0][field] = value
                self.assert_refused('checks-unreadable')

    def test_inherited_git_location_variables_are_ignored(self):
        other = self.dir / 'other'
        other.mkdir()
        git(other, 'init', '-q', '-b', 'main')
        commit(other, 'unrelated', '2026-12-20T10:00:00Z')
        with mock.patch.dict(os.environ, {'GIT_DIR': str(other / '.git'), 'GIT_WORK_TREE': str(other)}):
            notes, _ = self.assert_accepted()
        self.assertEqual(notes, (FIXTURES / 'expected' / dr.NOTES_NAME).read_text(encoding='utf-8'))

    def test_reproduction_with_a_later_version_on_an_earlier_commit(self):
        for name, ref in (('v0.2.0-beta.3', 'main~1'), ('v0.2.0-beta.2', self.head)):
            git(self.repo, 'tag', name, ref)
            self.addCleanup(git, self.repo, 'tag', '-d', name)
        notes, _ = self.assert_accepted()
        self.assertEqual(notes, (FIXTURES / 'expected' / dr.NOTES_NAME).read_text(encoding='utf-8'))

    def test_lone_surrogates_are_refused(self):
        argv = self.argv()
        text = json.dumps(self.context).replace('"highlights": [', '"highlights": ["bad \\ud800 escape", ', 1)
        argv[argv.index('--context') + 1] = str(self.write('surrogate.json', text))
        self.assert_refused('context-unreadable', argv)
        argv = self.argv()
        text = json.dumps(self.evidence)[:-1] + ', "\\udfff": 1}'
        argv[argv.index('--evidence') + 1] = str(self.write('surrogate-key.json', text))
        self.assert_refused('evidence-unreadable', argv)

    def test_published_checks_listing_is_reduced(self):
        run = self.checks['check_runs'][0]
        run.update(output={'title': 'x', 'summary': 'pushed to mirror.internal'}, node_id='CR_kwDOAbC123xyzQwE',
                   details_url='https://ci.office.priv/run/1')
        self.assert_accepted()
        published = (self.output / dr.CHECKS_NAME).read_text(encoding='utf-8')
        for gone in ('mirror.internal', 'office.priv', 'node_id', 'summary', 'details_url'):
            self.assertNotIn(gone, published)
        # The published listing reproduces the same release.
        first = (self.output / dr.NOTES_NAME).read_text(encoding='utf-8')
        self.output = self.out_parent / 'reproduced'
        argv = self.argv()
        argv[argv.index('--checks') + 1] = str(self.out_parent / 'release' / dr.CHECKS_NAME)
        notes, _ = self.assert_accepted(argv)
        self.assertEqual(notes, first)

    def test_leaky_check_name_is_refused(self):
        self.checks['check_runs'][0]['name'] = 'lint on 10.1.2.3'
        stderr = self.assert_refused('checks-sensitive')
        self.assertNotIn('10.1.2.3', stderr)


class AuditRoundTwoTest(Case):
    """Guards added for the delta re-audit at f9a67ec0."""

    _extend_main = AuditRoundOneTest._extend_main
    _retarget = AuditRoundOneTest._retarget

    # P2-A: exact corporate hosts, justified wildcard domains.
    def test_public_hosts(self):
        for host in ('registry.redhat.io', 'registry.access.redhat.com', 'access.redhat.com', 'catalog.redhat.com',
                     'quay.io', 'ghcr.io', 'pkg.go.dev', 'proxy.golang.org', 'sigs.k8s.io', 'raw.githubusercontent.com',
                     'route.openshift.io', 'triggers.tekton.dev', 'monitoring.coreos.com', 'rekor.sigstore.dev',
                     'mirror.gcr.io'):
            with self.subTest(host=host):
                self.assertTrue(dr.public_host(host))
                self.assertEqual(dr.sensitive_rules('Pull from %s today.' % host), [])
        for host in ('bastion.corp.redhat.com', 'jenkins.int.redhat.com', 'node1.lab.redhat.io',
                     'myproj.us-docker.pkg.dev', 'internal.cncf.io', 'mirror.quay.io', 'evil-github.com',
                     'github.com.evil.example', 'x.ghcr.io'):
            with self.subTest(host=host):
                self.assertFalse(dr.public_host(host))
                self.assertIn('hostname', dr.sensitive_rules('Pull from %s today.' % host))
        self.assertTrue(dr.PUBLIC_EXACT_HOSTS.isdisjoint(dr.PUBLIC_DOMAINS))

    # P2-B: a quad is a version only right after a version word or a "v".
    def test_history_version_position(self):
        for text in HISTORY_BENIGN:
            with self.subTest(text=text):
                self.assertEqual(dr.sensitive_rules(text, versions=True), [])
                self.assertEqual(dr.sensitive_rules(text), ['ipv4'])  # evidence, context, check names
        for text in ('fix: update allowlist for 52.14.3.9', 'Bump golang and point the probe at 52.14.3.9',
                     'release notes: host 52.14.3.9', 'pin it, then use 52.14.3.9', 'build a52.14.3.9 here',
                     'build x1.25.5.1 here', 'unpin to 52.14.3.9', 'go to 52.14.3.9',
                     'from 3.19.0.1 to 52.14.3.9', 'helm v3.1.0.1 and 52.14.3.9',
                     'helm v3.1.0.1, moved to 52.14.3.9'):
            with self.subTest(text=text):
                self.assertEqual(dr.sensitive_rules(text, versions=True), ['ipv4'])

    def test_restricted_ranges_refused_in_version_position(self):
        # B09, B10: shared (100.64/10) and private (172.16/12) ranges, edges included.
        for quad in ('100.64.0.1', '100.127.255.1', '172.16.0.1', '172.31.255.1', '10.1.2.3', '192.168.1.1',
                     '127.0.0.1', '169.254.1.1'):
            for text in ('bump to %s', 'helm v%s'):
                with self.subTest(text=text % quad):
                    self.assertEqual(dr.sensitive_rules(text % quad, versions=True), ['ipv4'])
        for quad in ('100.63.0.1', '100.128.0.1', '172.15.0.1', '172.32.0.1'):
            with self.subTest(quad=quad):
                self.assertEqual(dr.sensitive_rules('bump to %s' % quad, versions=True), [])

    def test_leading_zero_octets(self):
        for text in ('10.0.0.01', '010.0.0.1', '172.016.0.1', '192.168.001.1', '012.1.1.1', '0.0.0.01'):
            with self.subTest(text=text):
                self.assertEqual(dr.sensitive_rules(text, versions=True), ['ipv4'])
        for text in ('01.2.3.4', '1.02.3.4', '09.1.2.3'):
            with self.subTest(text=text):
                self.assertEqual(dr.sensitive_rules(text), [])

    def test_non_ascii_hostname(self):
        for text in ('evil.c\u043em', 're\u0440o.example/x', 'caf\u00e9.fr'):
            with self.subTest(text=text):
                self.assertIn('hostname', dr.sensitive_rules(text))
        for text in ('caf\u00e9 is open. Next line', 'na\u00efve. Done', 'r\u00e9sum\u00e9.md'):
            with self.subTest(text=text):
                self.assertEqual(dr.sensitive_rules(text), [])

    def test_password_letters(self):
        for text in ('password=hunterxyz', 'PASSWORD: correcthorse', 'pwd = "abcdefg"', 'passwd:letmein'):
            with self.subTest(text=text):
                self.assertIn('credential-assignment', dr.sensitive_rules(text))
        for text in ('The password: is never logged.', 'password=abc', 'token: verylongword'):
            with self.subTest(text=text):
                self.assertEqual(dr.sensitive_rules(text), [])

    def test_cluster_domain_api_version_exemption(self):
        # B21: only a Kubernetes API version label (v1, v1beta1, v2alpha3) is exempt.
        for text in ('apps.v1beta1.Deployment', 'api.v2alpha1.Thing', 'apps.v1.Deployment'):
            with self.subTest(text=text):
                self.assertEqual(dr.sensitive_rules(text), [])
        for text in ('apps.vault.cluster', 'apps.v1lab.cluster', 'api.v2x.lab', 'apps.v1gamma.cluster', 'apps.v.cluster',
                     'apps.vbeta1.cluster',
                     'apps.1v.cluster'):
            with self.subTest(text=text):
                self.assertIn('cluster-domain', dr.sensitive_rules(text))

    def test_history_version_subject_accepted_and_address_refused(self):
        self._extend_main('build(deps): bump golang to 1.25.5.1 (#17)')
        notes, _ = self.assert_accepted()
        self.assertIn('bump golang to 1.25.5.1', notes)
        self.setUp()
        self._extend_main('fix: update allowlist for 52.14.3.9 (#18)', branch='extra2')
        stderr = self.assert_refused('history-sensitive', secret='52.14.3.9')
        self.assertIn('[ipv4]', stderr)

    def test_context_refuses_version_quad(self):
        self.context['highlights'] = ['Bump golang to 1.25.5.1']
        self.assert_refused('context-sensitive', secret='1.25.5.1')

    # LOW: overrides.
    def test_override_of_clean_subject_is_refused(self):
        sha = self._extend_main('fix: a clean subject (#19)')
        self.context['title_overrides'] = {sha: 'fix: another title'}
        stderr = self.assert_refused('override-unneeded', secret='another title')
        self.assertIn(sha[:12], stderr)
        self.assertNotIn('clean subject', stderr)

    def test_override_of_clean_merge_body_is_refused(self):
        log = dr.changes(self.repo, self.tag_commit, self.head)
        merge = next(item for item in log if item['number'] is not None)
        with self.assertRaises(dr.Refusal) as caught:
            dr.changes(self.repo, self.tag_commit, self.head, {merge['sha']: 'x'})
        self.assertEqual(caught.exception.code, 'override-unneeded')

    def test_override_key_outside_the_release_is_refused(self):
        self.context['title_overrides'] = {self.tag_commit: 'fix: x'}  # a full SHA, but before the release
        stderr = self.assert_refused('override-unknown-commit', secret=self.tag_commit[:12])
        self.assertIn('1 title_overrides key(s)', stderr)
        self.context['title_overrides'] = {'f' * 40: 'fix: x'}
        self.assert_refused('override-unknown-commit')

    def test_short_sha_override_key_is_refused(self):
        # B19: the schema refuses a short key, and so does the tool on its own.
        sha = self._extend_main(LEAKY_SUBJECT)
        self.context['title_overrides'] = {sha[:12]: 'fix: x'}
        self.assert_refused('context-schema')
        for key in (sha[:12], sha.upper(), sha + '0', ' ' + sha):
            with self.subTest(key=key):
                with self.assertRaises(dr.Refusal) as caught:
                    dr.changes(self.repo, self.tag_commit, sha, {key: 'fix: x', sha: 'fix: y'})
                self.assertEqual(caught.exception.code, 'override-unknown-commit')

    # LOW: git environment and shallow detection.
    def test_every_git_location_variable_is_stripped(self):
        # B15: each variable, not only GIT_DIR.
        expected = {'GIT_DIR', 'GIT_WORK_TREE', 'GIT_INDEX_FILE', 'GIT_OBJECT_DIRECTORY',
                    'GIT_ALTERNATE_OBJECT_DIRECTORIES', 'GIT_COMMON_DIR', 'GIT_NAMESPACE', 'GIT_CEILING_DIRECTORIES',
                    'GIT_DISCOVERY_ACROSS_FILESYSTEM', 'GIT_REPLACE_REF_BASE', 'GIT_NO_REPLACE_OBJECTS',
                    'GIT_GRAFT_FILE', 'GIT_SHALLOW_FILE'}
        self.assertEqual(set(dr.GIT_LOCATION_VARIABLES), expected)
        seen = {}

        def fake_run(command, **kwargs):
            seen.update(kwargs['env'])
            return subprocess.CompletedProcess(command, 0, b'', b'')

        with mock.patch.dict(os.environ, {name: str(self.dir / 'elsewhere') for name in expected}), \
                mock.patch.object(dr.subprocess, 'run', side_effect=fake_run):
            dr.git(self.repo, 'status')
        for name in sorted(expected):
            with self.subTest(variable=name):
                self.assertNotIn(name, seen)
        # And a real run under every variable still reads --repo.
        with mock.patch.dict(os.environ, {name: str(self.dir / 'elsewhere') for name in expected}):
            self.assertEqual(dr._commit(self.repo, 'HEAD'), self.head)

    def test_unknown_shallow_answer_is_refused(self):
        # B17: anything but "false" (an old git echoing the option, an empty
        # answer) is a shallow repository: fail closed.
        real = dr.git
        for answer in (b'--is-shallow-repository\n', b'\n', b'true\n', b'False\n'):
            def fake(repo, *args, check=True, answer=answer):
                if args[:2] == ('rev-parse', '--is-shallow-repository'):
                    return subprocess.CompletedProcess(args, 0, answer, b'')
                return real(repo, *args, check=check)
            with self.subTest(answer=answer), mock.patch.object(dr, 'git', side_effect=fake):
                self.assert_refused('git-shallow')

    # LOW: check names are scanned before any refusal reads them.
    def test_check_name_scanned_before_other_guards(self):
        name = 'deploy to 10.1.2.3'
        for broken in ({'head_sha': self.tag_commit}, {'id': 'x'}, {'status': 1}, {'conclusion': 'failure'}):
            with self.subTest(broken=broken):
                self.setUp()
                self.checks['check_runs'][2].update(name=name, **broken)
                stderr = self.assert_refused('checks-sensitive', secret='10.1.2.3')
                self.assertIn('position 2 [ipv4]', stderr)
                self.assertNotIn('deploy to', stderr)

    def test_refusals_never_echo_check_names(self):
        run = self.checks['check_runs'][1]
        for broken, code in (({'head_sha': self.tag_commit}, 'checks-wrong-revision'),
                             ({'id': self.checks['check_runs'][0]['id']}, 'checks-unreadable'),
                             ({'status': 1}, 'checks-unreadable'), ({'conclusion': 'failure'}, 'checks-red')):
            with self.subTest(code=code, broken=broken):
                self.setUp()
                self.checks['check_runs'][1].update(name='unit tests', **broken)
                stderr = self.assert_refused(code)
                self.assertNotIn('unit tests', stderr)
        self.assertIn('name', run)


class DeterminismTest(Case):
    def test_golden_files(self):
        notes, deck = self.assert_accepted()
        golden = {dr.NOTES_NAME: notes, dr.DECK_NAME: deck,
                  dr.CHECKS_NAME: (self.output / dr.CHECKS_NAME).read_text(encoding='utf-8')}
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
