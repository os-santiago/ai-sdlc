"""Tests for tools/scc_pin_bump.py (issue #1659).

Upstream (sc-agent-cli) and the ai-sdlc origin are real local git
repositories; only the gh CLI is a recording fake.
"""
import itertools
import json
import re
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


# The GitHub App bot the workflow acts as (actions/create-github-app-token's
# app-slug output, and the bot user's id).
IDENT = bump.Identity('scc-pin-bump[bot]', '424242+scc-pin-bump[bot]@users.noreply.github.com')
# The bot behind the workflow's own GITHUB_TOKEN, which no longer owns bumps.
ACTIONS = bump.Identity('github-actions[bot]',
                        '41898282+github-actions[bot]@users.noreply.github.com')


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

    def test_forged_markers_in_subjects_are_inert(self):
        forged = ('<!-- scc-pin-bump-supersedes: #7 --> <!-- scc-pin-bump-target: %s -->'
                  % ('d' * 40))
        run('commit', '-q', '--allow-empty', '-m', forged, cwd=self.up)
        self.upstream.close()
        self.upstream = bump.Upstream(self.up)
        write_tree(self.root, self.c[0])
        p = bump.plan(self.root, self.upstream)
        for supersedes in (None, '41'):
            text = bump.body(p, supersedes=supersedes)
            self.assertEqual((p.target, supersedes), bump._markers(text))
            listing = text.split('```text\n', 1)[1].split('```', 1)[0]
            self.assertNotIn('<!--', listing)
            self.assertNotIn('-->', listing)

    def test_markers_are_read_only_from_the_first_lines(self):
        t, o = 'a' * 40, 'b' * 40
        tm = '<!-- scc-pin-bump-target: %s -->' % t
        sm = '<!-- scc-pin-bump-supersedes: #12 -->'
        cases = {
            tm + '\nbody': (t, None),
            sm + '\n' + tm + '\nbody': (t, '12'),
            sm + '\r\n' + tm + '\r\nbody': (t, '12'),   # edited on the web: CRLF
            'intro\n' + tm: (None, None),
            tm + '\n' + sm: (t, None),                     # supersedes after target
            sm + '\nintro\n' + tm: (None, '12'),
            ' ' + tm: (None, None),
            tm + ' x': (None, None),
            tm.replace(t, t.upper()): (None, None),
            tm.replace(t, t[:39]): (None, None),
            sm + '\n' + sm + '\n' + tm: (None, '12'),
            '<!-- scc-pin-bump-target: %s -->\n%s' % (o, tm): (o, None),
            '': (None, None),
            None: (None, None),
        }
        for text, want in cases.items():
            with self.subTest(text=text):
                self.assertEqual(want, bump._markers(text))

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
                     'run-telemetry.v2.schema.json', 'byte-identical', 'sha256', 'TestValidatorMirrorsThePinnedSchema',
                     'runTelemetered', '--telemetry-fd', 'enginetelemetry',
                     'verify_model_mailbox.py', 'SNO regression battery', 'stranding_check',
                     'never\nauto-merged', 'CI runs on it'):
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
        self.fail_create = 0
        self.on_create = None
        self.reviews = {}   # number -> [login]; a login ending in [bot] is a Bot
        self.comments = {}  # number -> [(login, body)]
        self.edits = {}     # number -> [(editor type or None, login)], 'MORE' for a next page
        self.on_close = None

    def tip(self, ref):
        r = subprocess.run(['git', 'rev-parse', '-q', '--verify', 'refs/heads/' + ref],
                           cwd=self.origin, env=ENV, text=True, capture_output=True)
        return r.stdout.strip()

    def add(self, number, ref, body, user=IDENT.login, repo='o/r', sha=None,
            state='open', merged_at=None):
        self.prs.append({'number': number, 'ref': ref, 'body': body, 'user': user,
                         'repo': repo, 'sha': sha or self.tip(ref), 'state': state,
                         'merged_at': merged_at})

    def by_number(self, number):
        return next(p for p in self.prs if str(p['number']) == str(number))

    def __call__(self, *args):
        self.calls.append(args)
        kind = lambda login: 'Bot' if login.endswith('[bot]') else 'User'
        if args[:2] == ('api', 'graphql'):
            fields = dict(a.split('=', 1) for a in args if '=' in a and not a.startswith('query='))
            assert fields.get('owner') == 'o' and fields.get('name') == 'r', args
            lines = ''
            for edit in self.edits.get(int(fields['number']), []):
                lines += ('MORE' if edit == 'MORE' else '%s %s' % (edit[0] or 'None', edit[1])) + '\n'
            return lines
        if args[0] == 'api':
            assert '--paginate' in args, args
            query = args[2]
            path = query.split('?', 1)[0]
            jq = args[args.index('--jq') + 1]
            if path.endswith('/reviews'):
                number = int(path.split('/')[-2])
                assert jq == bump.ACTORS_JQ, jq
                return ''.join('%s %s\n' % (kind(u), u) for u in self.reviews.get(number, []))
            if path.endswith('/comments'):
                number = int(path.split('/')[-2])
                if jq == bump.ACTORS_JQ:
                    return ''.join('%s %s\n' % (kind(u), u)
                                   for u, b in self.comments.get(number, []))
                # Honour the select() the script asks for.
                wanted = jq.split('select(.user.login == "', 1)[1].split('"', 1)[0]
                return ''.join(b + '\n' for u, b in self.comments.get(number, [])
                               if u == wanted)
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
        if verb == 'comment':
            self.comments.setdefault(int(args[2]), []).append(
                (IDENT.login, args[args.index('--body') + 1]))
            return ''
        if verb == 'create':
            if self.fail_create:
                self.fail_create -= 1
                raise bump.Refusal('gh create failed: transient')
            if self.on_create:
                self.on_create()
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
            if self.on_close:
                self.on_close()
            if '--delete-branch' in args:
                run('update-ref', '-d', 'refs/heads/' + pr['ref'], cwd=self.origin)
            return ''
        raise AssertionError('unexpected gh call %r' % (args,))

    def verbs(self):
        def verb(c):
            if c[0] != 'api':
                return c[1]
            if c[1] == 'graphql':
                return 'edits'
            if c[2].split('?')[0].endswith('/reviews'):
                return 'reviews'
            if c[2].split('?')[0].endswith('/comments'):
                return 'actors' if c[c.index('--jq') + 1] == bump.ACTORS_JQ else 'comments'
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
        self._real_git = real

        def traced(*args, **kwargs):
            self.git_calls.append(args)
            return real(*args, **kwargs)
        bump.git = traced
        self.addCleanup(setattr, bump, 'git', real)

    def sync(self, sha=None):
        self.gh.calls.clear()
        self.gh.bodies.clear()
        return bump.sync(self.root, self.upstream, 'o/r', 'main', IDENT, sha=sha, gh=self.gh,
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
        run('fetch', '-q', 'origin', cwd=self.seed)
        run('checkout', '-q', '--detach', 'origin/main', cwd=self.seed)
        target = Path(self.seed, path)
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(text)
        run('add', '-A', cwd=self.seed)
        run('commit', '-q', '-m', 'main moves', cwd=self.seed)
        run('push', '-q', 'origin', 'HEAD:main', cwd=self.seed)

    def tearDown(self):
        for i, call in enumerate(self.git_calls):
            self.assertNotIn('merge', call)
            if call and call[0] == 'push' and '--delete' in call:
                # Only right after re-reading that branch's tip.
                ref = call[-1]
                self.assertEqual(('ls-remote', '--heads', 'origin', 'refs/heads/' + ref),
                                 self.git_calls[i - 1][:4], call)
            if call and call[0] == 'push':
                    self.assertFalse(any(a in ('-f', '--force', '--force-with-lease') or
                                         a.startswith('--force') or a.startswith('+')
                                         for a in call), call)
        for call in self.gh.calls:
            self.assertNotIn('merge', call)
            self.assertNotIn('--admin', call)
            self.assertNotIn('--auto', call)
            self.assertNotIn('edit', call)
            self.assertNotIn('--delete-branch', call)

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
        # main moves, including a workflow change the App token may not push,
        # and upstream moves again.
        self.move_main('on: push\n', '.github/workflows/x.yml')
        self.advance_upstream()
        self.sync()
        self.assertEqual(['list-open', 'reviews', 'actors', 'edits', 'list-closed', 'create',
                          'reviews', 'actors', 'edits', 'close'],
                         self.gh.verbs())
        new = self.gh.open()
        self.assertEqual(1, len(new))
        self.assertEqual(self.branch(self.c[3]), new[0]['ref'])
        self.assertIn('/compare/%s...%s' % (self.c[0], self.c[3]), self.gh.bodies[0])
        close = self.gh.calls[-1]
        self.assertEqual(str(first['number']), close[2])
        self.assertNotIn('--delete-branch', close)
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
        self.assertEqual(['list-open', 'reviews', 'actors', 'edits', 'close'], self.gh.verbs())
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
        self.gh.add(12, branch, forged, user=IDENT.login, repo='mallory/r', sha='a' * 40)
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

    def commit_on(self, branch, path='README', text='human\n', bot=False, start=None,
                  merge_main=False):
        """Push one more commit to branch in origin (a maintainer's by default)."""
        run('fetch', '-q', 'origin', cwd=self.seed)
        run('checkout', '-q', '-B', 'scratch', start or 'origin/' + branch, cwd=self.seed)
        ident = (['-c', 'user.name=' + IDENT.name, '-c', 'user.email=' + IDENT.email]
                 if bot else [])
        env = {k: v for k, v in ENV.items() if not (bot and k.startswith(('GIT_AUTHOR', 'GIT_COMMITTER')))}
        if merge_main:
            subprocess.run(['git', *ident, 'merge', '-q', '--no-edit', 'origin/main'],
                           cwd=self.seed, env=env, check=True, capture_output=True)
        else:
            target = Path(self.seed, path)
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text(text)
            run('add', '-A', cwd=self.seed)
            subprocess.run(['git', *ident, 'commit', '-q', '-m', 'more'], cwd=self.seed,
                           env=env, check=True)
        # A fixture writing the local origin directly; a start other than the
        # branch replaces it.
        run('push', '-q', 'origin', ('+' if start else '') + 'HEAD:refs/heads/' + branch,
            cwd=self.seed)
        run('checkout', '-q', '--detach', 'origin/main', cwd=self.seed)
        return self.gh.tip(branch)

    def test_leftover_bot_branch_is_reused_not_rewritten(self):
        self.gh.fail_create = 1
        with self.assertRaisesRegex(bump.Refusal, 'transient'):
            self.sync()
        branch = self.branch(self.c[2])
        tip = self.gh.tip(branch)
        self.assertNotEqual('', tip)
        pushes = len([c for c in self.git_calls if c[0] == 'push'])
        self.sync()
        self.assertEqual(['list-open', 'list-closed', 'list-open-users', 'create'],
                         self.gh.verbs())
        self.assertEqual(tip, self.gh.tip(branch))
        self.assertEqual(pushes, len([c for c in self.git_calls if c[0] == 'push']))
        self.assertEqual(branch, self.gh.open()[0]['ref'])

    def test_branch_with_a_maintainer_pr_or_commit_is_left_alone(self):
        branch = self.branch(self.c[2])
        self.gh.fail_create = 1
        with self.assertRaisesRegex(bump.Refusal, 'transient'):
            self.sync()
        for case in ('human-pr', 'human-commit'):
            with self.subTest(case=case):
                self.gh.prs.clear()
                if case == 'human-pr':
                    self.gh.add(70, branch, 'opened by hand', user='maintainer')
                    tip = self.gh.tip(branch)
                else:
                    tip = self.commit_on(branch)
                with self.assertRaisesRegex(bump.Refusal, 'leaving it as is'):
                    self.sync()
                self.assertEqual(tip, self.gh.tip(branch))
                self.assertNotIn('create', self.gh.verbs())

    def test_supersede_is_held_while_the_bump_holds_human_work(self):
        for case in ('commit', 'update-branch', 'review'):
            with self.subTest(case=case):
                self.setUp_fresh()
                self.sync()
                pr = self.gh.open()[0]
                if case == 'commit':
                    pr['sha'] = self.commit_on(pr['ref'], bump.CONTAINERFILE,
                                               containerfile(self.c[2]) + '# fix\n')
                elif case == 'update-branch':
                    self.move_main()
                    pr['sha'] = self.commit_on(pr['ref'], merge_main=True)
                else:
                    self.gh.reviews[pr['number']] = ['coderabbitai[bot]', 'maintainer']
                tip = self.gh.tip(pr['ref'])
                self.advance_upstream()
                self.sync()
                self.assertNotIn('create', self.gh.verbs())
                self.assertNotIn('close', self.gh.verbs())
                self.assertEqual('comment', self.gh.verbs()[-1])
                self.assertIn('holds human work', self.gh.comments[pr['number']][0][1])
                self.assertEqual(tip, self.gh.tip(pr['ref']))
                # Said once: the next run only reads the comments.
                self.sync()
                self.assertNotIn('comment', self.gh.verbs())
                self.assertEqual(1, len(self.gh.comments[pr['number']]))
                self.c.pop()

    def setUp_fresh(self):
        self.tearDown()
        self.tmp.cleanup()
        self.upstream.close()
        bump.git = self._real_git
        self.setUp()

    def test_bot_review_alone_does_not_hold_a_supersede(self):
        self.sync()
        pr = self.gh.open()[0]
        self.gh.reviews[pr['number']] = ['coderabbitai[bot]', 'github-actions[bot]']
        self.advance_upstream()
        self.sync()
        self.assertEqual('closed', pr['state'])

    def test_obsolete_bump_with_human_work_is_not_closed(self):
        self.sync()
        pr = self.gh.open()[0]
        pr['sha'] = self.commit_on(pr['ref'], 'docs/note.md')
        write_tree(self.seed, self.c[2])
        run('commit', '-q', '-am', 'manual bump', cwd=self.seed)
        run('push', '-q', 'origin', 'HEAD:main', cwd=self.seed)
        self.sync()
        self.assertEqual('open', pr['state'])
        self.assertEqual(['list-open', 'comments', 'comment'], self.gh.verbs())

    def test_bot_only_mutations(self):
        """Each way a branch can differ from the workflow's own pin commit."""
        self.sync()
        pr = self.gh.open()[0]
        good = pr['sha']
        cases = {
            'workflow commit': (lambda: good, True),
            'extra maintainer commit': (lambda: self.commit_on(pr['ref']), False),
            'extra bot-identity commit': (lambda: self.commit_on(pr['ref'], bot=True), False),
            'bot commit touching a third file': (
                lambda: self.commit_on(pr['ref'], 'README', 'x\n', bot=True, start='origin/main'), False),
            'bot pin commit plus a third file': (
                lambda: self._pin_commit(bot=True, start='origin/main', target=self.c[2],
                                         extra='docs/extra.md'), False),
            'bot pin commit with an extra Containerfile line': (
                lambda: self._pin_commit(bot=True, start='origin/main', target=self.c[2],
                                         extra_line=True), False),
            'bot pin commit converting the Containerfile to CRLF': (
                lambda: self._pin_commit(bot=True, start='origin/main', target=self.c[2],
                                         crlf=True), False),
            'bot pin commit already on main': (lambda: self._pin_on_main(pr), False),
            'bot merge of two base commits': (lambda: self._bot_merge_of_base(pr), False),
            'pin-only commit by a person': (
                lambda: self._pin_commit(bot=False, start='origin/main', target=self.c[2]), False),
            'bot pin commit to another target': (
                lambda: self._pin_commit(bot=True, start='origin/main', target=self.c[1]), False),
            'bot pin commit off the base branch': (
                lambda: self._pin_commit(bot=True, start=self._side_base(), target=self.c[2]), False),
            'bot merge of main': (lambda: self._merge_after_move(pr), False),
        }
        results = {}
        main = run('rev-parse', 'main', cwd=self.origin)
        for name, (make, want) in cases.items():
            run('update-ref', 'refs/heads/' + pr['ref'], good, cwd=self.origin)
            run('update-ref', 'refs/heads/main', main, cwd=self.origin)
            run('fetch', '-q', 'origin', '+refs/heads/main:refs/remotes/origin/main', cwd=self.root)
            sha = make()
            results[name] = bump.bot_only(self.root, 'main', pr['ref'], sha, self.c[2], IDENT)
            self.assertEqual(want, results[name], name)
        # A sha that is not the branch tip is never the workflow's.
        run('update-ref', 'refs/heads/' + pr['ref'], good, cwd=self.origin)
        self.assertFalse(bump.bot_only(self.root, 'main', pr['ref'], 'c' * 40, self.c[2], IDENT))

    def _pin_commit(self, bot, start, target, extra=None, push_to=None, extra_line=False,
                    crlf=False, ident=IDENT):
        branch = push_to or self.gh.open()[0]['ref']
        run('fetch', '-q', 'origin', cwd=self.seed)
        run('checkout', '-q', '-B', 'scratch', start, cwd=self.seed)
        write_tree(self.seed, target)
        if extra_line:
            with open(Path(self.seed, bump.CONTAINERFILE), 'a') as f:
                f.write('RUN extra\n')
        if crlf:
            path = Path(self.seed, bump.CONTAINERFILE)
            path.write_bytes(path.read_bytes().replace(b'\n', b'\r\n'))
        if extra:
            Path(self.seed, extra).parent.mkdir(parents=True, exist_ok=True)
            Path(self.seed, extra).write_text('extra\n')
            run('add', '-A', cwd=self.seed)
        flags = (['-c', 'user.name=' + ident.name, '-c', 'user.email=' + ident.email]
                 if bot else [])
        env = {k: v for k, v in ENV.items() if not (bot and k.startswith(('GIT_AUTHOR', 'GIT_COMMITTER')))}
        subprocess.run(['git', *flags, 'commit', '-q', '-am', 'pin'], cwd=self.seed, env=env,
                       check=True)
        subprocess.run(['git', 'push', '-q', 'origin', '+HEAD:refs/heads/' + branch],
                       cwd=self.seed, env=ENV, check=True)  # test fixture only
        run('checkout', '-q', '--detach', 'origin/main', cwd=self.seed)
        return self.gh.tip(branch)

    def _pin_on_main(self, pr):
        sha = self._pin_commit(bot=True, start='origin/main', target=self.c[2])
        run('update-ref', 'refs/heads/main', sha, cwd=self.origin)
        run('fetch', '-q', 'origin', cwd=self.root)  # sync fetches base first
        return sha

    def _bot_merge_of_base(self, pr):
        # A merge whose parents are both on main, pinning the target against
        # its first parent: one commit in main..sha, but two parents.
        run('fetch', '-q', 'origin', cwd=self.seed)
        base = run('rev-parse', 'origin/main', cwd=self.seed)
        self.move_main('m\n', 'docs/m.md')
        run('fetch', '-q', 'origin', cwd=self.seed)
        run('checkout', '-q', '-B', 'scratch', base, cwd=self.seed)
        env = {k: v for k, v in ENV.items() if not k.startswith(('GIT_AUTHOR', 'GIT_COMMITTER'))}
        ident = ['-c', 'user.name=' + IDENT.name, '-c', 'user.email=' + IDENT.email]
        subprocess.run(['git', *ident, 'merge', '-q', '--no-ff', '--no-commit', 'origin/main'],
                       cwd=self.seed, env=env, check=True, capture_output=True)
        subprocess.run(['git', 'rm', '-q', '-r', '--cached', 'docs/m.md'], cwd=self.seed, env=env,
                       check=True)
        os.unlink(os.path.join(self.seed, 'docs/m.md'))
        write_tree(self.seed, self.c[2])
        run('add', '-A', cwd=self.seed)
        subprocess.run(['git', *ident, 'commit', '-q', '-m', 'merge'], cwd=self.seed, env=env,
                       check=True)
        subprocess.run(['git', 'push', '-q', 'origin', '+HEAD:refs/heads/' + pr['ref']],
                       cwd=self.seed, env=ENV, check=True)  # test fixture only
        run('checkout', '-q', '--detach', 'origin/main', cwd=self.seed)
        run('fetch', '-q', 'origin', cwd=self.root)  # sync fetches base first
        return self.gh.tip(pr['ref'])

    def _side_base(self):
        run('fetch', '-q', 'origin', cwd=self.seed)
        run('checkout', '-q', '-B', 'side', 'origin/main', cwd=self.seed)
        Path(self.seed, 'README').write_text('side\n')
        run('commit', '-q', '-am', 'not on main', cwd=self.seed)
        sha = run('rev-parse', 'HEAD', cwd=self.seed)
        run('checkout', '-q', '--detach', 'origin/main', cwd=self.seed)
        return sha

    def _merge_after_move(self, pr):
        self.move_main('v9\n', 'docs/moved.md')
        return self.commit_on(pr['ref'], bot=True, merge_main=True)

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
        self.assertEqual(['list-open', 'reviews', 'actors', 'edits', 'close'], self.gh.verbs())
        self.assertEqual([newer['number']], [p['number'] for p in self.gh.open()])
        self.assertEqual('', self.gh.tip(first['ref']))

    def fail_first_close(self):
        self.sync()
        first = self.gh.open()[0]
        self.advance_upstream()
        self.gh.fail_close = 1
        with self.assertRaisesRegex(bump.Refusal, 'transient'):
            self.sync()
        newer = [p for p in self.gh.open() if p['number'] != first['number']][0]
        return first, newer

    def test_resume_refuses_an_invalid_replacement(self):
        for case in ('no-target', 'moved-head', 'human-commit'):
            with self.subTest(case=case):
                self.setUp_fresh()
                first, newer = self.fail_first_close()
                if case == 'no-target':
                    newer['body'] = newer['body'].replace('scc-pin-bump-target', 'removed')
                elif case == 'moved-head':
                    newer['sha'] = 'e' * 40
                else:
                    newer['sha'] = self.commit_on(newer['ref'])
                with self.assertRaisesRegex(bump.Refusal, '2 open bump pull requests'):
                    self.sync()
                self.assertEqual('open', first['state'])
                self.assertNotIn('close', self.gh.verbs())
                self.assertNotEqual('', self.gh.tip(first['ref']))
                self.c.pop()

    def test_resume_stops_while_the_old_bump_holds_human_work(self):
        first, newer = self.fail_first_close()
        self.gh.reviews[first['number']] = ['maintainer']
        self.advance_upstream()  # upstream moves past the newer bump too
        self.sync()
        self.assertNotIn('create', self.gh.verbs())
        self.assertNotIn('close', self.gh.verbs())
        self.assertEqual(2, len(self.gh.open()))
        self.assertIn('makes no further bumps', self.gh.comments[first['number']][0][1])

    def test_supersede_rechecks_the_old_bump_right_before_closing(self):
        self.sync()
        first = self.gh.open()[0]
        self.advance_upstream()

        def maintainer_pushes():
            first['sha'] = self.commit_on(first['ref'])
        self.gh.on_create = maintainer_pushes
        self.sync()
        self.assertEqual('open', first['state'])
        self.assertEqual(['create', 'comments', 'comment'], self.gh.verbs()[-3:])
        self.assertNotEqual('', self.gh.tip(first['ref']))

    def test_refuses_a_dirty_work_tree(self):
        Path(self.root, bump.CONTAINERFILE).write_text(containerfile(self.c[0]) + 'RUN evil\n')
        with self.assertRaisesRegex(bump.Refusal, 'local changes'):
            self.sync()
        self.assertEqual([], self.gh.calls)

    def test_human_conversation_comment_holds_a_supersede(self):
        self.sync()
        pr = self.gh.open()[0]
        self.gh.comments[pr['number']] = [('coderabbitai[bot]', 'summary'),
                                          ('maintainer', 'please hold this one')]
        self.advance_upstream()
        self.sync()
        self.assertEqual('open', pr['state'])
        self.assertNotIn('create', self.gh.verbs())
        self.assertIn('holds human work', self.gh.comments[pr['number']][-1][1])

    def test_bot_comments_alone_do_not_hold(self):
        self.sync()
        pr = self.gh.open()[0]
        self.gh.comments[pr['number']] = [('coderabbitai[bot]', 'summary'),
                                          (IDENT.login, '<!-- scc-pin-bump-hold: x -->')]
        self.advance_upstream()
        self.sync()
        self.assertEqual('closed', pr['state'])

    def test_body_edits_by_a_person_hold_a_supersede(self):
        cases = {
            'person edit': ([('Bot', 'coderabbitai'), ('User', 'maintainer')], True),
            'unknown editor': ([(None, '')], True),
            'more edits than one page': ([('Bot', 'coderabbitai'), 'MORE'], True),
            'bot edits only': ([('Bot', 'coderabbitai'), ('Bot', 'github-actions')], False),
            'no edits': ([], False),
        }
        for name, (edits, held) in cases.items():
            with self.subTest(name=name):
                self.setUp_fresh()
                self.sync()
                pr = self.gh.open()[0]
                self.gh.edits[pr['number']] = edits
                self.advance_upstream()
                self.sync()
                self.assertEqual('open' if held else 'closed', pr['state'], name)
                self.c.pop()

    def test_resume_refuses_a_replacement_older_than_the_old_bump(self):
        # A (newer target) is open; B pins an older target but names A as the
        # bump it supersedes: finishing that "supersede" would move backwards.
        self.sync()
        a = self.gh.open()[0]
        b_branch = self.branch(self.c[1])
        b_sha = self._pin_commit(bot=True, start='origin/main', target=self.c[1],
                                 push_to=b_branch)
        plan = bump.Plan('bump', self.c[0], self.c[1], [])
        self.gh.add(60, b_branch, bump.body(plan, supersedes=str(a['number'])), sha=b_sha)
        with self.assertRaisesRegex(bump.Refusal, '2 open bump pull requests'):
            self.sync()
        self.assertEqual('open', a['state'])
        self.assertNotIn('close', self.gh.verbs())

    def test_branch_moved_during_close_is_kept(self):
        self.sync()
        pr = self.gh.open()[0]
        self.advance_upstream()
        moved = {}

        def maintainer_pushes():
            moved['tip'] = self.commit_on(pr['ref'])
        self.gh.on_close = maintainer_pushes
        self.sync()
        self.assertEqual('closed', pr['state'])
        self.assertEqual(moved['tip'], self.gh.tip(pr['ref']))

    def test_superseded_branch_is_deleted_after_rereading_its_tip(self):
        self.sync()
        pr = self.gh.open()[0]
        self.advance_upstream()
        self.sync()
        self.assertEqual('', self.gh.tip(pr['ref']))
        self.assertIn(('push', '-q', 'origin', '--delete', pr['ref']), self.git_calls)

    def test_github_actions_bot_no_longer_owns_bumps(self):
        # A pull request by the GITHUB_TOKEN bot, or a commit under its
        # identity, is not the App's: it neither blocks nor is closed.
        branch = self.branch(self.c[1])
        sha = self._pin_commit(bot=True, start='origin/main', target=self.c[1], push_to=branch,
                               ident=ACTIONS)
        self.gh.add(30, branch, self.marker(self.c[1]), user=ACTIONS.login, sha=sha)
        self.assertFalse(bump.bot_only(self.root, 'main', branch, sha, self.c[1], IDENT))
        self.assertTrue(bump.bot_only(self.root, 'main', branch, sha, self.c[1], ACTIONS))
        self.sync()
        self.assertEqual(['list-open', 'list-closed', 'create'], self.gh.verbs())
        self.assertEqual('open', self.gh.by_number(30)['state'])
        new = self.gh.open()[-1]
        self.assertEqual(IDENT.login, new['user'])
        self.assertEqual('%s %s' % (IDENT.email, IDENT.email),
                         run('log', '-1', '--format=%ae %ce', new['ref'], cwd=self.origin))

    def test_legacy_bump_pr_is_named_not_touched(self):
        branch = self.branch(self.c[1])
        sha = self._pin_commit(bot=True, start='origin/main', target=self.c[1], push_to=branch,
                               ident=ACTIONS)
        self.gh.add(30, branch, self.marker(self.c[1]), user=ACTIONS.login, sha=sha)
        self.sync()
        warning = [l for l in self.logs if l.startswith('::warning::#30 ')]
        self.assertEqual(1, len(warning), self.logs)
        self.assertIn('github-actions[bot]', warning[0])
        self.assertIn('close it', warning[0])
        self.assertEqual('open', self.gh.by_number(30)['state'])
        self.assertEqual(sha, self.gh.tip(branch))

    def test_legacy_leftover_branch_is_named_in_the_refusal(self):
        branch = self.branch(self.c[2])
        self._pin_commit(bot=True, start='origin/main', target=self.c[2], push_to=branch,
                         ident=ACTIONS)
        with self.assertRaisesRegex(bump.Refusal, 'left by github-actions\\[bot\\], before the '
                                    'move to the GitHub App; leaving it as is'):
            self.sync()
        human = self.branch(self.c[2])
        self.commit_on(human)  # now a person's commit on top
        with self.assertRaisesRegex(bump.Refusal, 'holds more than the workflow'):
            self.sync()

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
                    bump.sync(self.root, self.upstream, 'o/r', base, IDENT, branch=prefix,
                              gh=self.gh)
        self.assertEqual([], self.gh.calls)


class AppIdentityTest(unittest.TestCase):
    def test_identity_follows_the_app_slug(self):
        calls = []

        def gh(*args):
            calls.append(args)
            return '424242\n'
        self.assertEqual(IDENT, bump.app_identity(gh, 'scc-pin-bump'))
        self.assertEqual([('api', 'users/scc-pin-bump%5Bbot%5D', '--jq', '.id')], calls)

    def test_refuses_a_bad_slug_or_user_id(self):
        for slug in ('', 'Scc', '-scc', 'scc-', 'scc pin', 'scc[bot]', 'a/b', 'x' * 65, None):
            with self.subTest(slug=slug):
                with self.assertRaisesRegex(bump.Refusal, 'not a GitHub App slug'):
                    bump.app_identity(lambda *a: '1', slug)
        for out in ('', 'null', '12a', '-1', '1 2'):
            with self.subTest(out=out):
                with self.assertRaisesRegex(bump.Refusal, 'cannot resolve the user id'):
                    bump.app_identity(lambda *a, out=out: out, 'scc-pin-bump')


class WorkflowContractTest(unittest.TestCase):
    """The bump job authenticates as the GitHub App, with the narrow token."""

    def setUp(self):
        self.text = (bump.ROOT / '.github/workflows/scc-pin-bump.yml').read_text()
        self.bump = self.text.split('\n  bump:\n', 1)[1]

    def test_app_token_is_pinned_and_scoped(self):
        self.assertRegex(self.bump, r'uses: actions/create-github-app-token@[0-9a-f]{40} # v\d')
        for line in ('client-id: ${{ secrets.SCC_PIN_BUMP_CLIENT_ID }}',
                     'private-key: ${{ secrets.SCC_PIN_BUMP_APP_PRIVATE_KEY }}',
                     'owner: os-santiago', 'repositories: ai-sdlc',
                     'permission-contents: write', 'permission-pull-requests: write'):
            self.assertIn(line, self.bump)
        self.assertEqual(2, self.bump.count('permission-'))
        self.assertNotIn('create-github-app-token', self.text.split('\n  bump:\n', 1)[0])

    def test_missing_secrets_fail_early_and_by_name(self):
        check = self.bump.index('::error::')
        self.assertLess(check, self.bump.index('create-github-app-token'))
        message = self.bump[check:].split('\n', 1)[0]
        for word in ('SCC_PIN_BUMP_CLIENT_ID', 'SCC_PIN_BUMP_APP_PRIVATE_KEY', 'Contents',
                     'scc-pin-bump environment', 'main only',
                     'Pull requests', 'read and write'):
            self.assertIn(word, message)
        # The check sees only whether the secrets are set, never their values.
        head = self.bump[:check]
        self.assertIn("secrets.SCC_PIN_BUMP_APP_PRIVATE_KEY != ''", head)
        self.assertEqual(1, self.text.count('secrets.SCC_PIN_BUMP_APP_PRIVATE_KEY }}'))

    def test_secret_check_step_runs_as_documented(self):
        # Run the step's own script: it stops, naming both secrets, unless
        # both are set.
        step = self.bump.split('- name: Require the scc pin-bump GitHub App secrets', 1)[1]
        block = step.split('        run: |\n', 1)[1]
        script = ''
        for line in block.splitlines():
            if line.strip() and not line.startswith(' ' * 10):
                break
            script += line[10:] + '\n'
        # None: the variable is not set at all (a renamed env key).
        for has_id, has_key in itertools.product(('true', 'false', None), repeat=2):
            with self.subTest(has_id=has_id, has_key=has_key):
                env = {'PATH': os.environ['PATH']}
                env.update({k: v for k, v in (('HAS_CLIENT_ID', has_id),
                                              ('HAS_APP_KEY', has_key)) if v is not None})
                r = subprocess.run(['bash', '-e', '-c', script], capture_output=True, text=True,
                                   env=env)
                ok = has_id == has_key == 'true'
                self.assertEqual(0 if ok else 1, r.returncode)
                self.assertEqual(not ok, r.stdout.startswith(
                    '::error::Set the secrets SCC_PIN_BUMP_CLIENT_ID and '
                    'SCC_PIN_BUMP_APP_PRIVATE_KEY'))

    def test_secrets_come_from_the_main_only_environment(self):
        # The bump job, and only it, runs in the scc-pin-bump environment
        # whose secrets only main can read; no job reads repository secrets
        # outside it.
        jobs = self.text.split('\njobs:\n', 1)[1]
        names = re.findall(r'^  ([A-Za-z0-9_-]+):\n', jobs, re.M)
        self.assertEqual(['test', 'bump'], names)
        self.assertEqual(1, self.text.count('environment:'))
        self.assertRegex(self.bump, r'\n    environment: scc-pin-bump\n')
        self.assertNotIn('environment:', self.text.split('\n  bump:\n', 1)[0])
        self.assertNotIn('secrets.', self.text.split('\n  bump:\n', 1)[0])
        self.assertNotIn('app-id:', self.bump)

    def test_token_reaches_only_the_sync_step(self):
        self.assertIn('persist-credentials: false', self.bump)
        self.assertEqual(1, self.text.count('steps.app-token.outputs.token'))
        sync = self.bump[self.bump.index('steps.app-token.outputs.token'):]
        self.assertIn('--app-slug "$APP_SLUG"', sync)
        self.assertNotIn('github.token', self.bump)
        # GITHUB_TOKEN itself only reads.
        perms = self.bump.split('permissions:', 1)[1].split('steps:', 1)[0]
        self.assertEqual(['contents: read'], [l.strip() for l in perms.strip().splitlines()])


class RepositoryTest(unittest.TestCase):
    """The real tree carries exactly one agreeing pin at both sites."""

    def test_repository_sites(self):
        self.assertRegex(bump.read_pin(bump.ROOT), '^[0-9a-f]{40}$')


if __name__ == '__main__':
    unittest.main()
