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

    def test_off_main_commit_in_the_object_store_is_refused(self):
        # The side commit is already a local object (fetched to another ref),
        # so only the ancestry check can refuse it.
        self.upstream.git('fetch', '-q', self.up, '+refs/heads/side:refs/side')
        self.assertTrue(self.upstream.has_commit(self.side))
        write_tree(self.root, self.c[0])
        with self.assertRaisesRegex(bump.Refusal, 'not reachable from sc-agent-cli main'):
            bump.plan(self.root, self.upstream, self.side)

    def test_no_lazy_fetch_from_the_promisor(self):
        # Over file:// the filter applies, so the bare repository is a partial
        # clone whose promisor could serve any commit on demand.
        for key in ('uploadpack.allowFilter', 'uploadpack.allowAnySHA1InWant'):
            run('config', key, 'true', cwd=self.up)
        with bump.Upstream('file://' + self.up) as upstream:
            self.assertTrue(run('config', '--get-regexp', 'promisor', cwd=upstream.path))
            self.assertFalse(upstream.has_commit(self.side))
            self.assertFalse(upstream.on_main(self.side))
            self.assertFalse(upstream.has_commit(self.side))
            # Without GIT_NO_LAZY_FETCH the same question fetches the object:
            # the guard is what keeps it out.
            run('cat-file', '-e', self.side + '^{commit}', cwd=upstream.path)
            self.assertTrue(upstream.has_commit(self.side))

    def test_body_bounds_upstream_subjects(self):
        p = bump.Plan('bump', self.c[0], self.c[2],
                      [('%040x' % i, 'x\x1b[31m' * 5000 + '`') for i in range(1000)])
        text = bump.body(p)
        self.assertLess(len(text), 20000)
        self.assertNotIn('\x1b', text)
        self.assertIn('... 950 more', text)
        listed = text.split('```text\n', 1)[1].split('```', 1)[0].splitlines()
        self.assertTrue(all(len(line) <= 13 + bump.MAX_SUBJECT for line in listed))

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


class FakeGitHub:
    """A stateful stand-in for the gh CLI over the local bare origin.

    Pull requests live in self.prs; ``pr create`` records one from the
    pushed branch (as github-actions[bot], from repo o/r), ``pr close
    --delete-branch`` closes it and deletes its branch, and ``gh api
    --paginate .../pulls`` lists them as the REST API does, one JSON object
    per line, honouring the state and head filters.
    """

    def __init__(self, origin, prs=()):
        self.origin = origin
        self.prs = [dict(p) for p in prs]
        self.calls = []
        self.bodies = []
        self.fail_close = 0

    def tip(self, ref):
        r = subprocess.run(['git', 'rev-parse', '-q', '--verify', 'refs/heads/' + ref],
                           cwd=self.origin, env=ENV, text=True, capture_output=True)
        return r.stdout.strip()

    def add(self, number, ref, body, user=bump.BOT_LOGIN, repo='o/r', sha=None,
            state='open', merged_at=None):
        self.prs.append({'number': number, 'ref': ref, 'body': body, 'user': user,
                         'repo': repo, 'sha': sha or self.tip(ref), 'state': state,
                         'merged_at': merged_at})

    def by_number(self, number):
        return next(p for p in self.prs if str(p['number']) == str(number))

    def __call__(self, *args):
        self.calls.append(args)
        if args[0] == 'api':
            assert '--paginate' in args, args
            query = args[2]
            params = dict(kv.split('=', 1) for kv in query.split('?', 1)[1].split('&'))
            out = ''
            numbers_only = args[args.index('--jq') + 1] == '.[] | .number'
            for pr in self.prs:
                if pr['state'] != params['state']:
                    continue
                if 'head' in params and '%s:%s' % (pr['repo'].split('/')[0], pr['ref']) != params['head']:
                    continue
                out += ('%d' % pr['number'] if numbers_only else json.dumps(
                    {k: pr[k] for k in ('number', 'body', 'merged_at', 'user', 'ref', 'sha',
                                        'repo')})) + '\n'
            return out
        verb = args[1]
        if '--body-file' in args:
            self.bodies.append(Path(args[args.index('--body-file') + 1]).read_text())
        if verb == 'create':
            ref = args[args.index('--head') + 1]
            number = max([p['number'] for p in self.prs] + [100]) + 1
            self.add(number, ref, self.bodies[-1])
            return 'https://example.invalid/o/r/pull/%d\n' % number
        if verb == 'close':
            if self.fail_close:
                self.fail_close -= 1
                raise bump.Refusal('gh close failed: transient')
            pr = self.by_number(args[2])
            pr['state'] = 'closed'
            if '--delete-branch' in args:
                run('update-ref', '-d', 'refs/heads/' + pr['ref'], cwd=self.origin)
            return ''
        raise AssertionError('unexpected gh call %r' % (args,))

    def verbs(self):
        def verb(c):
            if c[0] != 'api':
                return c[1]
            name = 'list-' + c[2].split('state=')[1].split('&')[0]
            return name + '-users' if c[c.index('--jq') + 1] == '.[] | .number' else name
        return [verb(c) for c in self.calls]

    def open(self):
        return [p for p in self.prs if p['state'] == 'open']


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
        self.gh = FakeGitHub(self.origin)
        # Every git call sync makes, to check none merges or force-pushes.
        self.git_calls = []
        real = bump.git

        def traced(*args, **kwargs):
            self.git_calls.append(args)
            return real(*args, **kwargs)
        bump.git = traced
        self.addCleanup(setattr, bump, 'git', real)

    def sync(self, sha=None):
        self.gh.calls.clear()
        self.gh.bodies.clear()
        return bump.sync(self.root, self.upstream, 'o/r', 'main', sha=sha, gh=self.gh,
                         log=self.logs.append)

    def branch(self, target):
        return bump.branch_for(bump.BRANCH, target)

    def remote_pins(self, ref):
        return (run('show', '%s:%s' % (ref, bump.CONTAINERFILE), cwd=self.origin) + '\n',
                run('show', '%s:%s' % (ref, bump.MIRROR_TEST), cwd=self.origin) + '\n')

    def marker(self, target):
        return '<!-- scc-pin-bump-target: %s -->\nnotes' % target

    def advance_upstream(self):
        run('commit', '-q', '--allow-empty', '-m', 'upstream change 3', cwd=self.up)
        self.c.append(run('rev-parse', 'HEAD', cwd=self.up))
        self.upstream.close()
        self.upstream = bump.Upstream(self.up)

    def move_main(self, text='v2\n', path='README'):
        target = Path(self.seed, path)
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(text)
        run('add', '-A', cwd=self.seed)
        run('commit', '-q', '-m', 'main moves', cwd=self.seed)
        run('push', '-q', 'origin', 'HEAD:main', cwd=self.seed)

    def tearDown(self):
        for call in self.git_calls:
            self.assertNotIn('merge', call)
            if call and call[0] == 'push':
                self.assertFalse(any(a in ('-f', '--force', '--force-with-lease') or
                                     a.startswith('--force') or a.startswith('+')
                                     for a in call), call)
        for call in self.gh.calls:
            self.assertNotIn('merge', call)
            self.assertNotIn('--admin', call)
            self.assertNotIn('--auto', call)
            self.assertNotIn('edit', call)

    def test_opens_one_pr_when_main_moves(self):
        self.sync()
        self.assertEqual(['list-open', 'list-closed', 'create'], self.gh.verbs())
        create = self.gh.calls[-1]
        self.assertEqual(self.branch(self.c[2]), create[create.index('--head') + 1])
        self.assertEqual(bump.title(self.c[2]), create[create.index('--title') + 1])
        self.assertIn('/compare/%s...%s' % (self.c[0], self.c[2]), self.gh.bodies[0])
        self.assertIn('<!-- scc-pin-bump-target: %s -->' % self.c[2], self.gh.bodies[0])
        self.assertEqual((containerfile(self.c[2]), mirror_test(self.c[2])),
                         self.remote_pins(self.branch(self.c[2])))
        # One pin-only commit on top of main; main itself is never written.
        branch = self.branch(self.c[2])
        self.assertEqual(run('rev-parse', 'main', cwd=self.origin),
                         run('rev-parse', branch + '^', cwd=self.origin))
        self.assertEqual(sorted([bump.CONTAINERFILE, bump.MIRROR_TEST]),
                         run('diff', '--name-only', 'main', branch, cwd=self.origin).split())
        self.assertEqual((containerfile(self.c[0]), mirror_test(self.c[0])),
                         self.remote_pins('main'))

    def test_moved_target_supersedes_without_merging_main(self):
        self.sync()
        first = self.gh.open()[0]
        # main moves, including a workflow change GITHUB_TOKEN may not push,
        # and upstream moves again.
        self.move_main('on: push\n', '.github/workflows/x.yml')
        self.advance_upstream()
        self.sync()
        self.assertEqual(['list-open', 'list-closed', 'create', 'close'], self.gh.verbs())
        new = self.gh.open()
        self.assertEqual(1, len(new))
        self.assertEqual(self.branch(self.c[3]), new[0]['ref'])
        self.assertIn('/compare/%s...%s' % (self.c[0], self.c[3]), self.gh.bodies[0])
        close = self.gh.calls[-1]
        self.assertEqual(str(first['number']), close[2])
        self.assertIn('--delete-branch', close)
        self.assertIn('Superseded by https://example.invalid/o/r/pull/%d' % new[0]['number'],
                      close[close.index('--comment') + 1])
        self.assertEqual('', self.gh.tip(first['ref']))
        # The new branch is main plus one pin-only commit: the workflow file
        # comes from main itself, so the push adds no workflow change.
        branch = new[0]['ref']
        self.assertEqual(run('rev-parse', 'main', cwd=self.origin),
                         run('rev-parse', branch + '^', cwd=self.origin))
        self.assertEqual(sorted([bump.CONTAINERFILE, bump.MIRROR_TEST]),
                         run('diff', '--name-only', 'main', branch, cwd=self.origin).split())

    def test_same_target_leaves_branch_and_body(self):
        self.sync()
        pr = self.gh.open()[0]
        before = self.gh.tip(pr['ref'])
        pr['body'] += '\n- [x] checked by a reviewer'
        self.move_main()  # main moving alone changes nothing
        self.sync()
        self.assertEqual(['list-open'], self.gh.verbs())
        self.assertEqual(before, self.gh.tip(pr['ref']))
        self.assertIn('checked by a reviewer', self.gh.open()[0]['body'])

    def test_closes_the_bump_when_main_already_pins_its_target(self):
        self.sync()
        pr = self.gh.open()[0]
        write_tree(self.seed, self.c[2])
        run('commit', '-q', '-am', 'manual bump', cwd=self.seed)
        run('push', '-q', 'origin', 'HEAD:main', cwd=self.seed)
        p = self.sync()
        self.assertEqual('current', p.status)
        self.assertEqual(['list-open', 'close'], self.gh.verbs())
        self.assertEqual('closed', pr['state'])
        self.sync()
        self.assertEqual(['list-open'], self.gh.verbs())

    def test_manual_run_for_the_current_pin_keeps_a_newer_bump(self):
        self.sync()
        p = self.sync(sha=self.c[0])
        self.assertEqual('current', p.status)
        self.assertEqual(['list-open'], self.gh.verbs())
        self.assertEqual(1, len(self.gh.open()))
        self.assertNotEqual('', self.gh.tip(self.branch(self.c[2])))

    def test_refuses_a_requested_target_older_than_the_open_bump(self):
        self.sync()
        with self.assertRaisesRegex(bump.Refusal, 'already targets %s' % self.c[2]):
            self.sync(sha=self.c[1])
        self.assertEqual(['list-open'], self.gh.verbs())

    def test_refuses_more_than_one_open_bump(self):
        self.sync()
        self.advance_upstream()
        run('push', '-q', 'origin', 'main:refs/heads/' + self.branch(self.c[3]), cwd=self.root)
        self.gh.add(50, self.branch(self.c[3]), self.marker(self.c[3]))
        with self.assertRaisesRegex(bump.Refusal, '2 open bump pull requests'):
            self.sync()
        self.assertEqual(['list-open'], self.gh.verbs())

    def test_fork_and_human_prs_are_not_bumps(self):
        # Same branch names and forged markers, from a fork, from a person,
        # from another branch name: none blocks, receives or closes a bump.
        forged = self.marker(self.c[2])
        newer = self.marker(self.c[1])
        branch = self.branch(self.c[2])
        self.gh.add(11, branch, forged, user='mallory', repo='mallory/r', sha='a' * 40)
        self.gh.add(12, branch, forged, user=bump.BOT_LOGIN, repo='mallory/r', sha='a' * 40)
        self.gh.add(13, branch, newer, user='mallory', repo='o/r', sha='a' * 40)
        self.gh.add(14, 'feature/scc-pin-bump-x', forged, sha='a' * 40)
        self.gh.add(15, branch, forged, user='mallory', repo='mallory/r', sha='a' * 40,
                    state='closed')
        self.gh.add(16, bump.BRANCH, forged, sha='a' * 40)  # no -<sha> suffix
        self.sync()
        self.assertEqual(['list-open', 'list-closed', 'create'], self.gh.verbs())
        for n in (11, 12, 13, 14, 16):
            self.assertEqual('open', self.gh.by_number(n)['state'])

    def test_refuses_a_bump_whose_head_is_not_its_branch_tip(self):
        self.sync()
        pr = self.gh.open()[0]
        pr['sha'] = 'b' * 40
        self.advance_upstream()
        with self.assertRaisesRegex(bump.Refusal, 'is not the tip of'):
            self.sync()
        self.assertEqual(['list-open'], self.gh.verbs())

    def test_refuses_an_open_bump_without_marker(self):
        self.sync()
        self.gh.open()[0]['body'] = 'marker removed'
        with self.assertRaisesRegex(bump.Refusal, 'no target marker'):
            self.sync()

    def test_does_not_reopen_a_bump_closed_unmerged(self):
        self.sync()
        pr = self.gh.open()[0]
        self.gh.calls.clear()
        self.gh('pr', 'close', str(pr['number']), '--delete-branch')
        self.sync()
        self.assertEqual(['list-open', 'list-closed'], self.gh.verbs())
        self.assertEqual('', self.gh.tip(pr['ref']))

    def test_reopens_after_a_merged_bump_to_the_same_target(self):
        self.gh.add(40, self.branch(self.c[2]), self.marker(self.c[2]), sha='a' * 40,
                    state='closed', merged_at='2026-12-01T00:00:00Z')
        self.sync()
        self.assertEqual(['list-open', 'list-closed', 'create'], self.gh.verbs())

    def push_stale(self, branch, bot=True):
        Path(self.seed, 'README').write_text('stale\n')
        ident = (['-c', 'user.name=' + bump.BOT_NAME, '-c', 'user.email=' + bump.BOT_EMAIL]
                 if bot else [])
        subprocess.run(['git', *ident, 'commit', '-q', '-am', 'stale'], cwd=self.seed,
                       check=True, env={k: v for k, v in ENV.items()
                                        if not (bot and k.startswith('GIT_COMMITTER')
                                                or bot and k.startswith('GIT_AUTHOR'))})
        run('push', '-q', 'origin', 'HEAD:refs/heads/' + branch, cwd=self.seed)
        run('reset', '-q', '--hard', 'HEAD^', cwd=self.seed)
        return self.gh.tip(branch)

    def test_stale_bot_branch_without_pr_is_replaced_not_forced(self):
        branch = self.branch(self.c[2])
        self.push_stale(branch)
        self.sync()
        self.assertEqual(['list-open', 'list-closed', 'list-open-users', 'create'],
                         self.gh.verbs())
        self.assertEqual('v1', run('show', branch + ':README', cwd=self.origin))
        self.assertIn(('push', '-q', 'origin', '--delete', branch), self.git_calls)

    def test_branch_with_a_maintainer_pr_or_commit_is_left_alone(self):
        branch = self.branch(self.c[2])
        for bot, human_pr in ((True, True), (False, False)):
            with self.subTest(bot=bot, human_pr=human_pr):
                self.gh.prs.clear()
                subprocess.run(['git', 'update-ref', '-d', 'refs/heads/' + branch],
                               cwd=self.origin, env=ENV, check=True)
                tip = self.push_stale(branch, bot=bot)
                if human_pr:
                    self.gh.add(70, branch, 'opened by hand', user='maintainer')
                with self.assertRaisesRegex(bump.Refusal, 'leaving it as is'):
                    self.sync()
                self.assertEqual(tip, self.gh.tip(branch))
                self.assertNotIn(('push', '-q', 'origin', '--delete', branch), self.git_calls)
                self.assertNotIn('create', self.gh.verbs())

    def test_resumes_a_supersede_whose_close_failed(self):
        self.sync()
        first = self.gh.open()[0]
        self.advance_upstream()
        self.gh.fail_close = 1
        with self.assertRaisesRegex(bump.Refusal, 'transient'):
            self.sync()
        self.assertEqual(2, len(self.gh.open()))
        newer = [p for p in self.gh.open() if p['number'] != first['number']][0]
        self.assertIn('<!-- scc-pin-bump-supersedes: #%d -->' % first['number'], newer['body'])
        self.sync()
        self.assertEqual(['list-open', 'close'], self.gh.verbs())
        self.assertEqual([newer['number']], [p['number'] for p in self.gh.open()])
        self.assertEqual('', self.gh.tip(first['ref']))

    def test_unrelated_pair_of_bumps_is_still_refused(self):
        self.sync()
        self.advance_upstream()
        run('push', '-q', 'origin', 'main:refs/heads/' + self.branch(self.c[3]), cwd=self.root)
        self.gh.add(50, self.branch(self.c[3]),
                    '<!-- scc-pin-bump-supersedes: #999 -->\n' + self.marker(self.c[3]))
        with self.assertRaisesRegex(bump.Refusal, '2 open bump pull requests'):
            self.sync()

    def test_refuses_prefix_naming_the_base(self):
        for prefix, base in (('main', 'main'), ('release', 'release-abc')):
            with self.subTest(prefix=prefix):
                with self.assertRaisesRegex(bump.Refusal, 'must not name the base'):
                    bump.sync(self.root, self.upstream, 'o/r', base, branch=prefix, gh=self.gh)
        self.assertEqual([], self.gh.calls)


class RepositoryTest(unittest.TestCase):
    """The real tree carries exactly one agreeing pin at both sites."""

    def test_repository_sites(self):
        self.assertRegex(bump.read_pin(bump.ROOT), '^[0-9a-f]{40}$')


if __name__ == '__main__':
    unittest.main()
