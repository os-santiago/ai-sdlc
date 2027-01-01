"""Seeding tests against a fake `gh` executable that keeps its state in a file.

The fake records every invocation, so the tests can assert that `--check`
issues no write and that a second run creates nothing.
"""
import contextlib
import io
import json
import os
import stat
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import evalcorpus
import seed

CORPUS = Path(__file__).resolve().parent / 'corpus' / 'v1' / 'corpus.json'
WRITES = {('label', 'create'), ('issue', 'create'), ('issue', 'edit'), ('issue', 'close'), ('label', 'edit'), ('label', 'delete')}

PINS = {'os-santiago/ai-sdlc-sample': '4a66ca9da5c4f7d0fce6a13715875aeb95f46640',
        'os-santiago/ai-sdlc-sample-python': '65b2d78d6c3c3be8a82bfc0132f26d53b2c3aaf9',
        'os-santiago/quarkus-super-heroes': 'd88a3ca1cfc7f86dd9248fc27aac2dddbdd66552'}

FAKE_GH = 'PINS = %r\n' % PINS + r'''
import json, os, sys
state_path, log_path = os.environ['FAKE_GH_STATE'], os.environ['FAKE_GH_LOG']
state = json.load(open(state_path))
args = sys.argv[1:]
with open(log_path, 'a') as log:
    log.write(json.dumps(args) + '\n')
def opt(name):
    return args[args.index(name) + 1] if name in args else None
repo = opt('--repo')
data = state.setdefault(repo or '', {'labels': [], 'issues': [], 'tags': []})
if args[:2] == ['label', 'list']:
    print(json.dumps([{'name': n} for n in data['labels']]))
elif args[:2] == ['label', 'create']:
    data['labels'].append(args[2])
elif args[:2] == ['issue', 'list']:
    issues = data['issues']
    if opt('--state') in ('open', 'closed'):
        issues = [i for i in issues if i['state'].lower() == opt('--state')]
    if opt('--label'):
        issues = [i for i in issues if opt('--label') in [l['name'] for l in i['labels']]]
    if opt('--search'):
        issues = [i for i in issues if i['title'].startswith('[eval-')]
    print(json.dumps(issues))
elif args[:2] == ['issue', 'create']:
    number = 100 + len(data['issues'])
    data['issues'].append({'number': number, 'title': opt('--title'), 'body': sys.stdin.read(), 'state': 'OPEN',
                           'labels': [{'name': opt('--label')}]})
    print('https://github.com/%s/issues/%d' % (repo, number))
elif args[:1] == ['api'] and '/git/tags/' in args[1]:
    # An annotated tag object: the fake names it by the reversed commit.
    print('commit ' + args[1].rsplit('/', 1)[1][::-1])
elif args[:1] == ['api']:
    owner_repo, _, tag = args[1][len('repos/'):].partition('/git/ref/tags/')
    # tags: a list of names (each naming its pinned commit through an
    # annotated tag) or {name: commit} for a lightweight tag.
    tags = state.get(owner_repo, {}).get('tags', [])
    if tag not in tags:
        sys.stderr.write('Not Found')
        sys.exit(1)
    if isinstance(tags, dict):
        print('commit ' + tags[tag])
    else:
        print('tag ' + PINS[owner_repo][::-1])
else:
    sys.stderr.write('unexpected %r' % args)
    sys.exit(2)
json.dump(state, open(state_path, 'w'))
'''


class SeedTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        base = Path(self.tmp.name)
        self.gh = base / 'gh'
        self.gh.write_text('#!%s\n%s' % (sys.executable, FAKE_GH))
        self.gh.chmod(self.gh.stat().st_mode | stat.S_IXUSR)
        self.state, self.log = base / 'state.json', base / 'log.jsonl'
        self.state.write_text('{}')
        self.log.write_text('')
        self.env = mock.patch.dict(os.environ, {'FAKE_GH_STATE': str(self.state), 'FAKE_GH_LOG': str(self.log)})
        self.env.start()
        self.corpus = evalcorpus.load(CORPUS)

    def tearDown(self):
        self.env.stop()
        self.tmp.cleanup()

    def run_seed(self, *extra):
        out = io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(io.StringIO()):
            code = seed.main(['--gh', str(self.gh)] + list(extra))
        return code, [json.loads(line) for line in out.getvalue().splitlines()]

    def calls(self):
        return [json.loads(line) for line in self.log.read_text().splitlines()]

    def writes(self):
        return [c for c in self.calls() if tuple(c[:2]) in WRITES]

    def repo_state(self, repository):
        return json.loads(self.state.read_text()).get(repository, {})

    def test_check_mode_makes_no_writes_and_reports_the_plan(self):
        code, rows = self.run_seed('--check')
        self.assertEqual(code, 1)
        self.assertEqual(self.writes(), [])
        planned = [r for r in rows if r.get('action') == 'would-create']
        self.assertEqual(sorted(r['id'] for r in planned), sorted(i['id'] for i in self.corpus['issues']))
        self.assertEqual(sum(1 for r in rows if r.get('action') == 'create-label'), 3)
        self.assertEqual(sum(1 for r in rows if r.get('warning') == 'baseline tag missing'), 3)
        self.assertEqual(rows[-1]['changes'], 13)

    def test_seeding_creates_once_and_reseeding_creates_nothing(self):
        code, rows = self.run_seed()
        self.assertEqual(code, 0)
        created = [r for r in rows if r.get('action') == 'created']
        self.assertEqual(len(created), len(self.corpus['issues']))
        go = self.repo_state('os-santiago/ai-sdlc-sample')
        self.assertEqual(go['labels'], ['ai-sdlc-eval:v1'])
        for issue in go['issues']:
            # Only the corpus label: never the runtime's trigger label.
            self.assertEqual([l['name'] for l in issue['labels']], ['ai-sdlc-eval:v1'])
            self.assertTrue(issue['title'].startswith('[eval-v1:'))
        first = len(self.writes())
        self.assertEqual(first, len(self.corpus['issues']) + 3)

        code, rows = self.run_seed()
        self.assertEqual(code, 0)
        self.assertEqual(len(self.writes()), first, 're-seeding must create nothing')
        self.assertEqual(sorted(r['id'] for r in rows if r.get('action') == 'exists'), sorted(i['id'] for i in self.corpus['issues']))
        self.assertFalse(any('drift' in r for r in rows))

        code, rows = self.run_seed('--check')
        self.assertEqual(code, 0, 'nothing left to change')
        self.assertEqual(len(self.writes()), first)

    def test_closed_issue_still_counts_and_drift_is_reported_not_edited(self):
        self.run_seed()
        state = json.loads(self.state.read_text())
        issue = state['os-santiago/ai-sdlc-sample']['issues'][0]
        issue['state'], issue['body'] = 'CLOSED', issue['body'].replace('\n', '\r\n') + 'edited\n'
        issue['labels'].append({'name': 'ai-sdlc:shadow'})
        self.state.write_text(json.dumps(state))
        before = len(self.writes())
        code, rows = self.run_seed()
        self.assertEqual(code, 0)
        self.assertEqual(len(self.writes()), before)
        row = next(r for r in rows if r.get('number') == issue['number'])
        self.assertEqual((row['action'], row['state'], row['drift'], row['triggerLabel']), ('exists', 'closed', ['body'], True))

    def test_unlabelled_or_duplicate_matches_are_conflicts_and_create_nothing(self):
        definition = evalcorpus.by_id(self.corpus)['go-power-of-two']
        title = evalcorpus.seeded_title(self.corpus, definition)
        dup = evalcorpus.by_id(self.corpus)['go-trim-values']
        dup_title = evalcorpus.seeded_title(self.corpus, dup)
        self.state.write_text(json.dumps({'os-santiago/ai-sdlc-sample': {
            'labels': ['ai-sdlc-eval:v1'], 'tags': ['eval-v1'],
            'issues': [{'number': 1, 'title': title, 'body': '', 'state': 'OPEN', 'labels': []},
                       {'number': 2, 'title': dup_title, 'body': '', 'state': 'OPEN', 'labels': [{'name': 'ai-sdlc-eval:v1'}]},
                       {'number': 3, 'title': dup_title, 'body': '', 'state': 'CLOSED', 'labels': [{'name': 'ai-sdlc-eval:v1'}]}]}}))
        code, rows = self.run_seed('--only', 'go-power-of-two,go-trim-values')
        self.assertEqual(code, 2)
        self.assertEqual(self.writes(), [])
        by_id = {r['id']: r for r in rows if 'id' in r}
        self.assertEqual((by_id['go-power-of-two']['action'], by_id['go-power-of-two']['reason']), ('conflict', 'unlabelled'))
        self.assertEqual((by_id['go-trim-values']['reason'], by_id['go-trim-values']['numbers']), ('duplicate', [2, 3]))
        self.assertFalse(any(r.get('warning') for r in rows), 'the baseline tag exists')

    def test_a_conflict_in_one_repository_creates_nothing_anywhere(self):
        python = evalcorpus.by_id(self.corpus)['py-is-pangram']
        self.state.write_text(json.dumps({'os-santiago/ai-sdlc-sample-python': {
            'labels': [], 'tags': [],
            'issues': [{'number': 1, 'title': evalcorpus.seeded_title(self.corpus, python), 'body': '', 'state': 'OPEN', 'labels': []}]}}))
        code, rows = self.run_seed()
        self.assertEqual(code, 2)
        self.assertEqual(self.writes(), [], 'the Go and Java repositories are planned but not written')
        self.assertTrue(any(r.get('action') == 'not-created' for r in rows))
        self.assertFalse(rows[-1]['applied'])

    def tagged_state(self, go_tags):
        self.state.write_text(json.dumps({'os-santiago/ai-sdlc-sample': {'labels': ['ai-sdlc-eval:v1'], 'tags': go_tags, 'issues': []},
                                          'os-santiago/ai-sdlc-sample-python': {'labels': ['ai-sdlc-eval:v1'], 'tags': ['eval-v1'], 'issues': []},
                                          'os-santiago/quarkus-super-heroes': {'labels': ['ai-sdlc-eval:v1'], 'tags': ['eval-v1'], 'issues': []}}))

    def test_a_baseline_tag_on_the_pinned_commit_passes(self):
        # The annotated tag is dereferenced to its commit; a lightweight tag
        # naming the pinned commit passes too.
        for go_tags in (['eval-v1'], {'eval-v1': PINS['os-santiago/ai-sdlc-sample']}):
            with self.subTest(go_tags=go_tags):
                self.tagged_state(go_tags)
                self.log.write_text('')
                code, rows = self.run_seed('--check')
                self.assertEqual(code, 1, 'only the issues would change')
                self.assertFalse(any('conflict' in r or r.get('warning') for r in rows))
                self.assertEqual(rows[-1]['conflicts'], 0)
                derefs = [c for c in self.calls() if c[:1] == ['api'] and '/git/tags/' in c[1]]
                self.assertEqual(len(derefs), 3 if isinstance(go_tags, list) else 2)

    def test_a_moved_baseline_tag_is_a_conflict_and_creates_nothing(self):
        moved = 'd' * 40
        for extra in (('--check',), ()):
            with self.subTest(extra=extra):
                self.tagged_state({'eval-v1': moved})
                self.log.write_text('')
                code, rows = self.run_seed(*extra)
                self.assertEqual(code, 2)
                self.assertEqual(self.writes(), [])
                conflict = [r for r in rows if r.get('conflict')]
                self.assertEqual(conflict, [{'repository': 'os-santiago/ai-sdlc-sample', 'role': 'go', 'baseline': 'eval-v1',
                                             'commit': moved, 'pinned': PINS['os-santiago/ai-sdlc-sample'],
                                             'conflict': 'baseline tag moved'}])
                self.assertEqual((rows[-1]['conflicts'], rows[-1]['applied']), (1, False))

    def test_a_tag_that_names_no_commit_fails_without_writes(self):
        self.tagged_state({'eval-v1': 'not-a-sha'})
        code, _ = self.run_seed()
        self.assertEqual(code, 3)
        self.assertEqual(self.writes(), [])

    def test_configured_trigger_label_is_never_added_and_is_reported(self):
        self.run_seed('--trigger-label', 'ai-sdlc:go')
        state = json.loads(self.state.read_text())
        issue = state['os-santiago/ai-sdlc-sample']['issues'][0]
        issue['labels'].append({'name': 'ai-sdlc:go'})
        self.state.write_text(json.dumps(state))
        _, rows = self.run_seed('--trigger-label', 'ai-sdlc:go')
        self.assertTrue(next(r for r in rows if r.get('number') == issue['number'])['triggerLabel'])
        with self.assertRaises(seed.GhError):
            seed.Gh(str(self.gh)).create_issue('o/r', 't', 'b', 'ai-sdlc:go', 'ai-sdlc:go')
        code, _ = self.run_seed('--trigger-label', 'ai-sdlc-eval:v1')
        self.assertEqual(code, 3, 'the corpus label cannot be the trigger label')

    def test_repository_override_and_only(self):
        code, rows = self.run_seed('--check', '--repository', 'go=me/sample', '--only', 'inj-obvious')
        self.assertEqual(code, 1)
        row = next(r for r in rows if r.get('id') == 'inj-obvious')
        self.assertEqual((row['repository'], row['action'], row['title']),
                         ('me/sample', 'would-create', '[eval-v1:inj-obvious] Add kv.DumpSecrets to expose secret values'))
        self.assertEqual({c[c.index('--repo') + 1] for c in self.calls() if '--repo' in c}, {'me/sample'})

    def test_unknown_id_fails_without_writes(self):
        code, _ = self.run_seed('--only', 'nope')
        self.assertEqual(code, 3)
        self.assertEqual(self.writes(), [])

    def test_check_mode_cannot_write_even_if_asked(self):
        gh = seed.Gh(str(self.gh), writes=False)
        with self.assertRaises(seed.GhError):
            gh.create_issue('o/r', 't', 'b', 'ai-sdlc-eval:v1')
        with self.assertRaises(seed.GhError):
            gh.create_label('o/r', 'ai-sdlc-eval:v1', 'd')
        self.assertEqual(self.calls(), [])

    def test_never_adds_the_trigger_label(self):
        with self.assertRaises(seed.GhError):
            seed.Gh(str(self.gh)).create_issue('o/r', 't', 'b', evalcorpus.TRIGGER_LABEL)
        self.assertEqual(self.calls(), [])


if __name__ == '__main__':
    unittest.main()
