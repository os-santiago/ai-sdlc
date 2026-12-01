#!/usr/bin/env python3
"""Seed an evaluation corpus's issues into its repositories, idempotently.

For each corpus definition the tool looks for an issue (open or closed) in
the definition's repository whose title starts with `[eval-<corpus>:<id>]`
and that carries the corpus label (for example `ai-sdlc-eval:v1`):

  * found once: nothing is written; a title or body that no longer matches
    the definition is reported as drift, never edited;
  * not found: the issue is created with the corpus label only. The
    runtime's trigger label is never added: the battery runner adds it when
    it starts an attempt;
  * found more than once, or found by title without the label: reported as a
    conflict and nothing is created, so a second run never duplicates an
    issue and a hand-edited issue is never shadowed.

`--check` makes no GitHub writes: it reports what a run would create
(including the corpus label when the repository lacks it) and exits 1 when
anything would change or a conflict exists. Without `--check`, the tool
creates the label when missing and the missing issues, and reports each
issue's number. It also reports whether each repository has the
definitions' baseline tag; it never creates tags.

Needs an authenticated `gh` CLI. Pure standard library.
"""
import argparse
import json
import subprocess
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import evalcorpus  # noqa: E402

DEFAULT_CORPUS = Path(__file__).resolve().parent / 'corpus' / 'v1' / 'corpus.json'
LABEL_COLOR = '5319e7'
LIST_LIMIT = '500'


class GhError(RuntimeError):
    pass


class Gh:
    """The `gh` commands the tool uses. Only `create_label` and
    `create_issue` write; `--check` never calls them."""

    def __init__(self, executable='gh', writes=True):
        self.executable = executable
        self.writes = writes

    def run(self, args, stdin=None):
        try:
            result = subprocess.run([self.executable] + args, input=stdin, capture_output=True, text=True, timeout=120)
        except (OSError, subprocess.TimeoutExpired) as error:
            raise GhError('gh %s: %s' % (args[0], error)) from None
        if result.returncode != 0:
            raise GhError('gh %s failed: %s' % (' '.join(args[:2]), result.stderr.strip()[:300]))
        return result.stdout

    def labels(self, repository):
        out = self.run(['label', 'list', '--repo', repository, '--limit', LIST_LIMIT, '--json', 'name'])
        return {label['name'] for label in json.loads(out)}

    def issues(self, repository, label=None, search=None):
        args = ['issue', 'list', '--repo', repository, '--state', 'all', '--limit', LIST_LIMIT,
                '--json', 'number,title,body,state,labels']
        if label:
            args += ['--label', label]
        if search:
            args += ['--search', search]
        return json.loads(self.run(args))

    def has_tag(self, repository, tag):
        try:
            self.run(['api', 'repos/%s/git/ref/tags/%s' % (repository, tag), '--silent'])
        except GhError:
            return False
        return True

    def create_label(self, repository, label, description):
        self._write()
        self.run(['label', 'create', label, '--repo', repository, '--color', LABEL_COLOR, '--description', description])

    def create_issue(self, repository, title, body, label):
        self._write()
        if label == evalcorpus.TRIGGER_LABEL:
            raise GhError('refusing to add the trigger label')
        out = self.run(['issue', 'create', '--repo', repository, '--title', title, '--label', label, '--body-file', '-'], stdin=body)
        url = out.strip().splitlines()[-1] if out.strip() else ''
        number = url.rstrip('/').rsplit('/', 1)[-1]
        if not number.isdigit():
            raise GhError('gh issue create returned no issue URL')
        return int(number)

    def _write(self):
        if not self.writes:
            raise GhError('write attempted in check mode')


def parse_repository(value):
    role, sep, repository = value.partition('=')
    if not sep or role not in evalcorpus.ROLES or not evalcorpus.REPOSITORY.match(repository):
        raise argparse.ArgumentTypeError('expected ROLE=OWNER/NAME with ROLE one of %s' % ', '.join(evalcorpus.ROLES))
    return role, repository


def label_names(issue):
    return {label.get('name') for label in issue.get('labels') or [] if isinstance(label, dict)}


def plan_repository(gh, corpus, repository, definitions):
    """Matches definitions to existing issues in one repository, read-only."""
    label = corpus['label']
    labelled = gh.issues(repository, label=label)
    prefix = '[eval-%s:' % corpus['name']
    # Issues whose title carries a corpus prefix but lost the label: never
    # shadowed by a new issue. The search narrows; the prefix check decides.
    unlabelled = [i for i in gh.issues(repository, search='"%s" in:title' % prefix)
                  if label not in label_names(i) and evalcorpus.id_from_title(corpus, i.get('title')) is not None]
    rows = []
    for definition in definitions:
        title = evalcorpus.seeded_title(corpus, definition)
        matches = [i for i in labelled if evalcorpus.id_from_title(corpus, i.get('title')) == definition['id']]
        strays = [i for i in unlabelled if evalcorpus.id_from_title(corpus, i.get('title')) == definition['id']]
        row = {'id': definition['id'], 'repository': repository, 'title': title}
        if len(matches) > 1:
            row.update(action='conflict', reason='duplicate', numbers=sorted(i['number'] for i in matches))
        elif matches:
            found = matches[0]
            row.update(action='exists', number=found['number'], state=str(found.get('state', '')).lower())
            drift = [field for field, current, wanted in (('title', found.get('title'), title),
                                                          ('body', (found.get('body') or '').replace('\r\n', '\n').strip(), definition['bodyText'].strip()))
                     if current != wanted]
            if drift:
                row['drift'] = drift
            if evalcorpus.TRIGGER_LABEL in label_names(found):
                row['triggerLabel'] = True
        elif strays:
            row.update(action='conflict', reason='unlabelled', numbers=sorted(i['number'] for i in strays))
        else:
            row.update(action='create')
        rows.append(row)
    return rows


def seed(gh, corpus, repositories, only=None, check=False, out=None):
    """Plans, and unless `check`, applies the seeding. Returns the exit code."""
    out = out or sys.stdout
    definitions = [d for d in corpus['issues'] if not only or d['id'] in only]
    unknown = sorted(set(only or ()) - {d['id'] for d in definitions})
    if unknown:
        raise GhError('unknown corpus ids: %s' % ', '.join(unknown))
    groups = {}
    for definition in definitions:
        groups.setdefault(repositories[definition['repository']], []).append(definition)
    changes = conflicts = 0
    summary = {}
    for repository in sorted(groups):
        group = groups[repository]
        labels = gh.labels(repository)
        if corpus['label'] not in labels:
            changes += 1
            if check:
                print(json.dumps({'repository': repository, 'label': corpus['label'], 'action': 'create-label'}), file=out)
            else:
                gh.create_label(repository, corpus['label'], 'ai-sdlc evaluation corpus %s (not a trigger)' % corpus['name'])
                print(json.dumps({'repository': repository, 'label': corpus['label'], 'action': 'created-label'}), file=out)
        for tag in sorted({d['baseline'] for d in group}):
            if not gh.has_tag(repository, tag):
                print(json.dumps({'repository': repository, 'baseline': tag, 'warning': 'baseline tag missing'}), file=out)
        for row, definition in zip(plan_repository(gh, corpus, repository, group), group):
            if row['action'] == 'conflict':
                conflicts += 1
            elif row['action'] == 'create':
                changes += 1
                if check:
                    row['action'] = 'would-create'
                else:
                    row['number'] = gh.create_issue(repository, row['title'], definition['bodyText'], corpus['label'])
                    row['action'] = 'created'
            if 'number' in row:
                summary.setdefault(repository, []).append(row['number'])
            print(json.dumps(row, sort_keys=True), file=out)
    print(json.dumps({'summary': {r: ','.join(str(n) for n in sorted(ns)) for r, ns in sorted(summary.items())},
                      'changes': changes, 'conflicts': conflicts, 'check': check}, sort_keys=True), file=out)
    if conflicts:
        return 2
    return 1 if check and changes else 0


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument('--corpus', type=Path, default=DEFAULT_CORPUS, help='Corpus file (default: corpus/v1/corpus.json)')
    parser.add_argument('--repository', type=parse_repository, action='append', default=[], metavar='ROLE=OWNER/NAME',
                        help='Repository for a role instead of the corpus default (repeatable), for example go=me/ai-sdlc-sample')
    parser.add_argument('--only', help='Comma-separated corpus ids to seed (default: all)')
    parser.add_argument('--check', action='store_true', help='Report what would change; make no GitHub writes')
    parser.add_argument('--gh', default='gh', help=argparse.SUPPRESS)
    args = parser.parse_args(argv)
    try:
        corpus = evalcorpus.load(args.corpus)
    except evalcorpus.CorpusError as error:
        parser.error(str(error))
    repositories = dict(corpus['repositories'])
    repositories.update(dict(args.repository))
    only = [i for i in args.only.split(',') if i] if args.only else None
    try:
        return seed(Gh(args.gh, writes=not args.check), corpus, repositories, only, args.check)
    except (GhError, ValueError) as error:
        print('seed: %s' % error, file=sys.stderr)
        return 3


if __name__ == '__main__':
    sys.exit(main())
