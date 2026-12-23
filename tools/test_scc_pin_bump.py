"""Tests for tools/scc_pin_bump.py (issue #1659).

Upstream (sc-agent-cli) and the ai-sdlc origin are real local git
repositories; only the gh CLI is a recording fake.
"""
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
import scc_pin_bump as bump  # noqa: E402

ENV = {**os.environ, 'GIT_AUTHOR_NAME': 't', 'GIT_AUTHOR_EMAIL': 't@example.invalid',
       'GIT_COMMITTER_NAME': 't', 'GIT_COMMITTER_EMAIL': 't@example.invalid',
       'GIT_CONFIG_GLOBAL': os.devnull, 'GIT_CONFIG_NOSYSTEM': '1'}
os.environ.update({k: ENV[k] for k in ('GIT_CONFIG_GLOBAL', 'GIT_CONFIG_NOSYSTEM')})


# The Go mirror test (sccPinOverrides) scans every repository file, .pyc
# included, for a literal SCC_ENGINE_PIN value and would read this one as a
# pin, so it is joined at run time where no constant folding reaches it.
SEMVER_ARG = '='.join(['ARG SCC_ENGINE_PIN', 'v1.2.3']) + '\n'


def run(*args, cwd):
    return subprocess.run(['git', *args], cwd=cwd, env=ENV, check=True, text=True,
                          capture_output=True).stdout.strip()


def containerfile(pin):
    return ('FROM node AS scc\n# pinned engine; see ARG SCC_ENGINE_PIN below\n'
            'ARG SCC_ENGINE_PIN=' + pin + '\nRUN true\n')


def mirror_test(pin):
    return 'package modelmailbox\n\nconst mirroredSCCPin = "' + pin + '"\n'


def write_tree(root, pin, mirror=None):
    for name, text in ((bump.CONTAINERFILE, containerfile(pin)),
                       (bump.MIRROR_TEST, mirror_test(mirror or pin))):
        path = Path(root) / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text, encoding='utf-8')


def tree_pins(root):
    return ((Path(root) / bump.CONTAINERFILE).read_text(),
            (Path(root) / bump.MIRROR_TEST).read_text())


class Fixture(unittest.TestCase):
    """Upstream main c0 - c1 - c2, plus side commit s1 off c1 on a branch."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.up = os.path.join(self.tmp.name, 'upstream')
        os.mkdir(self.up)
        run('init', '-q', '-b', 'main', cwd=self.up)
        self.c = []
        for i in range(3):
            run('commit', '-q', '--allow-empty', '-m', 'upstream change %d `tick` @someone' % i,
                cwd=self.up)
            self.c.append(run('rev-parse', 'HEAD', cwd=self.up))
        run('checkout', '-q', '-b', 'side', self.c[1], cwd=self.up)
        run('commit', '-q', '--allow-empty', '-m', 'side', cwd=self.up)
        self.side = run('rev-parse', 'HEAD', cwd=self.up)
        run('checkout', '-q', 'main', cwd=self.up)
        self.upstream = bump.Upstream(self.up)
        self.addCleanup(lambda: self.upstream.close())
        self.root = os.path.join(self.tmp.name, 'tree')


class PlanApplyTest(Fixture):
    def test_rewrites_both_sites_to_main_tip(self):
        write_tree(self.root, self.c[0])
        p = bump.plan(self.root, self.upstream)
        self.assertEqual(('bump', self.c[0], self.c[2]), (p.status, p.current, p.target))
        self.assertEqual([self.c[2], self.c[1]], [sha for sha, _ in p.commits])
        self.assertTrue(bump.apply(self.root, self.upstream, p.target))
        self.assertEqual((containerfile(self.c[2]), mirror_test(self.c[2])),
                         tree_pins(self.root))
        # The comment that names the ARG is untouched.
        self.assertIn('see ARG SCC_ENGINE_PIN below', tree_pins(self.root)[0])

    def test_requested_main_commit(self):
        write_tree(self.root, self.c[0])
        p = bump.plan(self.root, self.upstream, self.c[1])
        self.assertEqual(('bump', self.c[1]), (p.status, p.target))

    def test_idempotent_when_pin_is_current(self):
        write_tree(self.root, self.c[2])
        before = tree_pins(self.root)
        p = bump.plan(self.root, self.upstream)
        self.assertEqual(('current', []), (p.status, p.commits))
        self.assertFalse(bump.apply(self.root, self.upstream, self.c[2]))
        self.assertEqual(before, tree_pins(self.root))

    def test_refuses_sha_not_on_main(self):
        write_tree(self.root, self.c[0])
        before = tree_pins(self.root)
        unknown = 'f' * 40
        for sha in (self.side, unknown):
            with self.subTest(sha=sha):
                with self.assertRaisesRegex(bump.Refusal, 'not reachable from sc-agent-cli main'):
                    bump.plan(self.root, self.upstream, sha)
                with self.assertRaisesRegex(bump.Refusal, 'not reachable'):
                    bump.apply(self.root, self.upstream, sha)
        self.assertEqual(before, tree_pins(self.root))

    def test_refuses_current_pin_off_main(self):
        write_tree(self.root, self.side)
        with self.assertRaisesRegex(bump.Refusal, 'current pin .* not reachable'):
            bump.plan(self.root, self.upstream)

    def test_refuses_rollback(self):
        write_tree(self.root, self.c[2])
        with self.assertRaisesRegex(bump.Refusal, 'does not descend'):
            bump.plan(self.root, self.upstream, self.c[0])

    def test_refuses_malformed_sha(self):
        write_tree(self.root, self.c[0])
        for sha in (self.c[2][:12], self.c[2].upper(), self.c[2] + '0', 'main', 'v1.2.3',
                    ' ' + self.c[2]):
            with self.subTest(sha=sha):
                with self.assertRaisesRegex(bump.Refusal, 'not a full 40-character'):
                    bump.plan(self.root, self.upstream, sha)
                with self.assertRaisesRegex(bump.Refusal, 'not a full 40-character'):
                    bump.write_pin(self.root, sha)

    def test_refuses_disagreeing_sites(self):
        write_tree(self.root, self.c[0], mirror=self.c[1])
        with self.assertRaisesRegex(bump.Refusal, 'disagree'):
            bump.plan(self.root, self.upstream)

    def test_refuses_missing_or_duplicate_site(self):
        for text in ('FROM node\n', containerfile(self.c[0]) * 2,
                     containerfile(self.c[0]).replace('\nARG', '\n  ARG'),
                     containerfile(self.c[0]).replace(self.c[0], 'v1.2.3'),
                     containerfile(self.c[0]) + SEMVER_ARG,
                     containerfile(self.c[0]) + '  arg SCC_ENGINE_PIN\n',
                     containerfile(self.c[0]).replace('\n', '\r\n')):
            with self.subTest(text=text):
                write_tree(self.root, self.c[0])
                (Path(self.root) / bump.CONTAINERFILE).write_bytes(text.encode())
                with self.assertRaisesRegex(bump.Refusal, 'exactly one pin line'):
                    bump.write_pin(self.root, self.c[2])
                self.assertEqual(text.encode(), (Path(self.root) / bump.CONTAINERFILE).read_bytes())

    def test_refuses_second_mirror_declaration(self):
        write_tree(self.root, self.c[0])
        path = Path(self.root) / bump.MIRROR_TEST
        for extra in ('var mirroredSCCPin = "v1.2.3"\n', 'const mirroredSCCPin string = "x"\n',
                      '\tmirroredSCCPin = "%s"\n' % self.c[1]):
            with self.subTest(extra=extra):
                path.write_text(mirror_test(self.c[0]) + extra)
                with self.assertRaisesRegex(bump.Refusal, 'exactly one pin line'):
                    bump.read_pin(self.root)
        for extra in ('const (\n\tmirroredSCCPin = "v1.2.3"\n)\n', 'mirroredSCCPin := "x"\n',
                      'var  mirroredSCCPin="x"\n'):
            with self.subTest(extra=extra):
                path.write_text(mirror_test(self.c[0]) + extra)
                with self.assertRaisesRegex(bump.Refusal, 'exactly one pin line'):
                    bump.read_pin(self.root)
        # Uses and comments are not declarations.
        for extra in ('func f(p string) bool { return p == mirroredSCCPin || mirroredSCCPin != p }\n',
                      '// mirroredSCCPin = "%s" was the old pin\n' % self.c[1],
                      '\t// const mirroredSCCPin = "v1.2.3"\n',
                      'var x = mirroredSCCPin\n'):
            with self.subTest(extra=extra):
                path.write_text(mirror_test(self.c[0]) + extra)
                self.assertEqual(self.c[0], bump.read_pin(self.root))
        containerfile_path = Path(self.root) / bump.CONTAINERFILE
        containerfile_path.write_text(containerfile(self.c[0]) + '# ' + SEMVER_ARG)
        path.write_text(mirror_test(self.c[0]))
        self.assertEqual(self.c[0], bump.read_pin(self.root))

    def test_body_and_outputs(self):
        write_tree(self.root, self.c[0])
        p = bump.plan(self.root, self.upstream)
        text = bump.body(p)
        self.assertIn('%s/compare/%s...%s' % (bump.UPSTREAM, self.c[0], self.c[2]), text)
        for site in ('checkResponseTools', 'embeddedMarkup', 'budgetExitCode', 'exit 22',
                     'compressedMarker', 'MCP env scrubbing', 'files_changed',
                     'verify_model_mailbox.py', 'SNO regression battery', 'stranding_check',
                     'never\nauto-merged', 'GITHUB_TOKEN'):
            self.assertIn(site, text)
        # Upstream subjects cannot break out of the fenced block.
        self.assertIn("upstream change 2 'tick' @someone", text)
        self.assertEqual(2, text.count('```'))
        out = os.path.join(self.tmp.name, 'out')
        bump.write_outputs(out, p)
        self.assertEqual('status=bump\ncurrent=%s\ntarget=%s\n' % (self.c[0], self.c[2]),
                         Path(out).read_text())

    def test_cli_plan_and_refusal(self):
        write_tree(self.root, self.c[0])
        out = os.path.join(self.tmp.name, 'out')
        body_file = os.path.join(self.tmp.name, 'body.md')
        self.assertEqual(0, bump.main(['--root', self.root, '--upstream', self.up, 'plan',
                                       '--body-file', body_file, '--github-output', out]))
        self.assertIn('status=bump', Path(out).read_text())
        self.assertIn(self.up + '/compare/', Path(body_file).read_text())
        self.assertEqual(1, bump.main(['--root', self.root, '--upstream', self.up, 'apply',
                                       '--sha', self.side]))
        self.assertEqual(containerfile(self.c[0]), tree_pins(self.root)[0])


class FakeGH:
    def __init__(self, open_prs=(), closed_prs=()):
        self.calls = []
        self.open_prs = list(open_prs)
        self.closed_prs = list(closed_prs)
        self.bodies = []

    def __call__(self, *args):
        self.calls.append(args)
        if args[:2] == ('pr', 'list'):
            self.assertEqual('open', args[args.index('--state') + 1])
            return json.dumps(self.open_prs)
        if args[0] == 'api':
            assert '--paginate' in args and 'state=closed' in args[2], args
            # One JSON object per line, as gh api --paginate --jq prints them.
            return ''.join(json.dumps(pr) + '\n' for pr in self.closed_prs)
        if '--body-file' in args:
            self.bodies.append(Path(args[args.index('--body-file') + 1]).read_text())
        return ''

    @staticmethod
    def assertEqual(a, b):
        assert a == b, (a, b)

    def verbs(self):
        return ['list-open' if c[:2] == ('pr', 'list') else
                'list-closed' if c[0] == 'api' else c[1] for c in self.calls]


class SyncTest(Fixture):
    """sync against a bare local origin standing in for ai-sdlc."""

    def setUp(self):
        super().setUp()
        self.origin = os.path.join(self.tmp.name, 'origin.git')
        run('init', '-q', '--bare', '-b', 'main', self.origin, cwd=self.tmp.name)
        seed = os.path.join(self.tmp.name, 'seed')
        run('clone', '-q', self.origin, seed, cwd=self.tmp.name)
        write_tree(seed, self.c[0])
        Path(seed, 'README').write_text('v1\n')
        run('add', '-A', cwd=seed)
        run('commit', '-q', '-m', 'seed', cwd=seed)
        run('push', '-q', 'origin', 'HEAD:main', cwd=seed)
        self.seed = seed
        run('clone', '-q', self.origin, self.root, cwd=self.tmp.name)
        self.logs = []

    def sync(self, gh, sha=None):
        return bump.sync(self.root, self.upstream, 'o/r', 'main', sha=sha, gh=gh,
                         log=self.logs.append)

    def remote_pins(self, ref):
        return (run('show', '%s:%s' % (ref, bump.CONTAINERFILE), cwd=self.origin) + '\n',
                run('show', '%s:%s' % (ref, bump.MIRROR_TEST), cwd=self.origin) + '\n')

    def open_pr(self, target, number=7):
        return {'number': number, 'body': '<!-- scc-pin-bump-target: %s -->\nnotes' % target}

    def advance_upstream(self):
        run('commit', '-q', '--allow-empty', '-m', 'upstream change 3', cwd=self.up)
        self.c.append(run('rev-parse', 'HEAD', cwd=self.up))
        self.upstream.close()
        self.upstream = bump.Upstream(self.up)

    def assert_never_forced_or_merged(self, gh):
        for call in gh.calls:
            self.assertNotIn('merge', call)
            self.assertNotIn('--admin', call)
            self.assertNotIn('--auto', call)

    def test_opens_one_pr_when_main_moves(self):
        gh = FakeGH()
        self.sync(gh)
        self.assertEqual(['list-open', 'list-closed', 'create'], gh.verbs())
        create = gh.calls[-1]
        self.assertEqual(bump.BRANCH, create[create.index('--head') + 1])
        self.assertEqual(bump.title(self.c[2]), create[create.index('--title') + 1])
        self.assertIn('/compare/%s...%s' % (self.c[0], self.c[2]), gh.bodies[0])
        self.assertEqual((containerfile(self.c[2]), mirror_test(self.c[2])),
                         self.remote_pins(bump.BRANCH))
        # main itself is never written.
        self.assertEqual((containerfile(self.c[0]), mirror_test(self.c[0])),
                         self.remote_pins('main'))
        self.assert_never_forced_or_merged(gh)

    def test_updates_the_open_pr_in_place_by_merging_main(self):
        self.sync(FakeGH())
        first = run('rev-parse', bump.BRANCH, cwd=self.origin)
        # main moves on in ai-sdlc and upstream moves again.
        Path(self.seed, 'README').write_text('v2\n')
        run('commit', '-q', '-am', 'main moves', cwd=self.seed)
        run('push', '-q', 'origin', 'HEAD:main', cwd=self.seed)
        self.advance_upstream()
        gh = FakeGH(open_prs=[self.open_pr(self.c[2])])
        self.sync(gh)
        self.assertEqual(['list-open', 'edit', 'comment'], gh.verbs())
        self.assertEqual('7', gh.calls[1][2])
        self.assertIn('/compare/%s...%s' % (self.c[0], self.c[3]), gh.bodies[0])
        self.assertIn('<!-- scc-pin-bump-target: %s -->' % self.c[3], gh.bodies[0])
        self.assertIn('moved from `%s` to `%s`' % (self.c[2], self.c[3]),
                      gh.calls[2][gh.calls[2].index('--body') + 1])
        head = run('rev-parse', bump.BRANCH, cwd=self.origin)
        # A fast-forward of the published branch: nothing was rewritten.
        run('merge-base', '--is-ancestor', first, head, cwd=self.origin)
        run('merge-base', '--is-ancestor', 'main', head, cwd=self.origin)
        self.assertEqual((containerfile(self.c[3]), mirror_test(self.c[3])),
                         self.remote_pins(bump.BRANCH))
        self.assertEqual('v2', run('show', bump.BRANCH + ':README', cwd=self.origin))
        self.assert_never_forced_or_merged(gh)

    def test_rerun_same_target_keeps_the_recorded_body(self):
        first = FakeGH()
        self.sync(first)
        self.assertIn('<!-- scc-pin-bump-target: %s -->' % self.c[2], first.bodies[0])
        before = run('rev-parse', bump.BRANCH, cwd=self.origin)
        gh = FakeGH(open_prs=[self.open_pr(self.c[2])])
        self.sync(gh)
        self.assertEqual(['list-open'], gh.verbs())
        self.assertEqual(before, run('rev-parse', bump.BRANCH, cwd=self.origin))

    def test_main_moving_with_the_same_target_merges_but_keeps_the_body(self):
        self.sync(FakeGH())
        before = run('rev-parse', bump.BRANCH, cwd=self.origin)
        Path(self.seed, 'README').write_text('v2\n')
        run('commit', '-q', '-am', 'main moves', cwd=self.seed)
        run('push', '-q', 'origin', 'HEAD:main', cwd=self.seed)
        gh = FakeGH(open_prs=[self.open_pr(self.c[2])])
        self.sync(gh)
        self.assertEqual(['list-open'], gh.verbs())
        head = run('rev-parse', bump.BRANCH, cwd=self.origin)
        self.assertNotEqual(before, head)
        run('merge-base', '--is-ancestor', before, head, cwd=self.origin)

    def test_closes_the_bump_when_main_already_pins_the_tip(self):
        write_tree(self.seed, self.c[2])
        run('commit', '-q', '-am', 'manual bump', cwd=self.seed)
        run('push', '-q', 'origin', 'HEAD:main', cwd=self.seed)
        gh = FakeGH(open_prs=[self.open_pr(self.c[1])])
        p = self.sync(gh)
        self.assertEqual('current', p.status)
        self.assertEqual(['list-open', 'close'], gh.verbs())
        self.assertIn('--delete-branch', gh.calls[-1])
        gh = FakeGH()
        self.sync(gh)
        self.assertEqual(['list-open'], gh.verbs())

    def test_refuses_more_than_one_open_pr(self):
        gh = FakeGH(open_prs=[self.open_pr(self.c[1]), self.open_pr(self.c[2], 8)])
        with self.assertRaisesRegex(bump.Refusal, '2 open pull requests'):
            self.sync(gh)
        self.assertEqual(['list-open'], gh.verbs())
        self.assertEqual('', run('branch', '--list', bump.BRANCH, cwd=self.origin))

    def test_does_not_reopen_a_bump_closed_unmerged(self):
        # Found by its body marker even after a title edit, on any page.
        closed = [{'body': 'x', 'merged_at': None}] * 150 + [
            {'body': self.open_pr(self.c[2])['body'], 'merged_at': None}]
        gh = FakeGH(closed_prs=closed)
        self.sync(gh)
        self.assertEqual(['list-open', 'list-closed'], gh.verbs())
        self.assertEqual('', run('branch', '--list', bump.BRANCH, cwd=self.origin))

    def test_reopens_after_a_merged_or_other_target_bump(self):
        gh = FakeGH(closed_prs=[{'body': self.open_pr(self.c[2])['body'], 'merged_at': '2026-12-01'},
                                {'body': self.open_pr(self.c[1])['body'], 'merged_at': None}])
        self.sync(gh)
        self.assertEqual(['list-open', 'list-closed', 'create'], gh.verbs())

    def test_refuses_branch_equal_to_base(self):
        gh = FakeGH()
        with self.assertRaisesRegex(bump.Refusal, 'must differ'):
            bump.sync(self.root, self.upstream, 'o/r', 'main', branch='main', gh=gh)
        self.assertEqual([], gh.calls)

    def test_stale_branch_without_pr_is_replaced_not_forced(self):
        run('push', '-q', 'origin', 'HEAD:refs/heads/' + bump.BRANCH, cwd=self.seed)
        Path(self.seed, 'README').write_text('stale\n')
        run('commit', '-q', '-am', 'stale', cwd=self.seed)
        run('push', '-q', 'origin', 'HEAD:refs/heads/' + bump.BRANCH, cwd=self.seed)
        gh = FakeGH()
        self.sync(gh)
        self.assertEqual(['list-open', 'list-closed', 'create'], gh.verbs())
        self.assertEqual('v1', run('show', bump.BRANCH + ':README', cwd=self.origin))
        self.assertEqual(containerfile(self.c[2]), self.remote_pins(bump.BRANCH)[0])

    def test_conflicting_merge_is_refused(self):
        self.sync(FakeGH())
        write_tree(self.seed, self.c[1])
        run('commit', '-q', '-am', 'manual bump to c1', cwd=self.seed)
        run('push', '-q', 'origin', 'HEAD:main', cwd=self.seed)
        before = run('rev-parse', bump.BRANCH, cwd=self.origin)
        gh = FakeGH(open_prs=[self.open_pr(self.c[2])])
        with self.assertRaisesRegex(bump.Refusal, 'conflicts'):
            self.sync(gh)
        self.assertEqual(['list-open'], gh.verbs())
        self.assertEqual(before, run('rev-parse', bump.BRANCH, cwd=self.origin))


class RepositoryTest(unittest.TestCase):
    """The real tree carries exactly one agreeing pin at both sites."""

    def test_repository_sites(self):
        self.assertRegex(bump.read_pin(bump.ROOT), '^[0-9a-f]{40}$')


if __name__ == '__main__':
    unittest.main()
