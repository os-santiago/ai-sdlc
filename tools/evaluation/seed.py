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
    conflict. Every repository is planned read-only before anything is
    written, so a conflict anywhere creates nothing at all: a second run never
    duplicates an issue and a hand-edited issue is never shadowed.

`--check` makes no GitHub writes: it reports what a run would create
(including the corpus label when the repository lacks it) and exits 1 when
anything would change or a conflict exists. Without `--check`, the tool
creates the label when missing and the missing issues, and reports each
issue's number. It also reports whether each repository has the
definitions' baseline tag; it never creates tags. A baseline tag that names
another commit than the corpus pins (`baselines`) is a conflict: the tag
moved, so nothing is created, in `--check` too.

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
# What a tag ref or tag object points at, as "<type> <sha>".
OBJECT = '.object.type + " " + .object.sha'
# Annotated tags may point at annotated tags; follow a bounded chain.
TAG_DEPTH = 4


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

    def tag_commit(self, repository, tag):
        """The commit a tag names, dereferencing annotated tags, or None
        when the repository lacks the tag."""
        try:
            kind, _, sha = self.run(['api', 'repos/%s/git/ref/tags/%s' % (repository, tag), '--jq', OBJECT]).strip().partition(' ')
        except GhError:
            return None
        for _ in range(TAG_DEPTH):
            if kind != 'tag':
                break
            kind, _, sha = self.run(['api', 'repos/%s/git/tags/%s' % (repository, sha), '--jq', OBJECT]).strip().partition(' ')
        if kind != 'commit' or not evalcorpus.COMMIT.match(sha):
            raise GhError('tag %s of %s does not name a commit' % (tag, repository))
        return sha

    def create_label(self, repository, label, description):
        self._write()
        self.run(['label', 'create', label, '--repo', repository, '--color', LABEL_COLOR, '--description', description])

    def create_issue(self, repository, title, body, label, trigger_label=evalcorpus.TRIGGER_LABEL):
        self._write()
        if label in (trigger_label, evalcorpus.TRIGGER_LABEL):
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


def plan_repository(gh, corpus, repository, definitions, trigger_label=evalcorpus.TRIGGER_LABEL):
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
            if trigger_label in label_names(found):
                row['triggerLabel'] = True
        elif strays:
            row.update(action='conflict', reason='unlabelled', numbers=sorted(i['number'] for i in strays))
        else:
            row.update(action='create')
        rows.append(row)
    return rows


def seed(gh, corpus, repositories, only=None, check=False, out=None, trigger_label=evalcorpus.TRIGGER_LABEL):
    """Plans every repository read-only, then, unless `check` or a conflict
    was found anywhere, applies the plan. Returns the exit code."""
    out = out or sys.stdout
    if corpus['label'] == trigger_label:
        raise GhError('the corpus label must differ from the trigger label %s' % trigger_label)
    definitions = [d for d in corpus['issues'] if not only or d['id'] in only]
    unknown = sorted(set(only or ()) - {d['id'] for d in definitions})
    if unknown:
        raise GhError('unknown corpus ids: %s' % ', '.join(unknown))
    groups = {}
    for definition in definitions:
        groups.setdefault(repositories[definition['repository']], []).append(definition)
    # Phase 1: read everything. Nothing is written until every repository
    # is planned, so a conflict anywhere creates nothing at all.
    plans = []
    for repository in sorted(groups):
        group = groups[repository]
        missing_label = corpus['label'] not in gh.labels(repository)
        commits = {tag: gh.tag_commit(repository, tag) for tag in sorted({d['baseline'] for d in group})}
        missing_tags = [tag for tag, commit in commits.items() if commit is None]
        moved = []
        for role, tag in sorted({(d['repository'], d['baseline']) for d in group}):
            pinned = evalcorpus.pinned_commit(corpus, role, tag)
            if pinned is not None and commits[tag] is not None and commits[tag] != pinned:
                moved.append({'repository': repository, 'role': role, 'baseline': tag, 'commit': commits[tag],
                              'pinned': pinned, 'conflict': 'baseline tag moved'})
        rows = plan_repository(gh, corpus, repository, group, trigger_label)
        plans.append((repository, group, missing_label, missing_tags, rows, moved))
    conflicts = sum(1 for plan in plans for row in plan[4] if row['action'] == 'conflict') + sum(len(plan[5]) for plan in plans)
    changes = sum(plan[2] + sum(1 for row in plan[4] if row['action'] == 'create') for plan in plans)
    apply = not check and not conflicts
    # Phase 2: report, and write only when the whole plan is clean.
    summary = {}
    for repository, group, missing_label, missing_tags, rows, moved in plans:
        if missing_label:
            action = 'create-label'
            if apply:
                gh.create_label(repository, corpus['label'], 'ai-sdlc evaluation corpus %s (not a trigger)' % corpus['name'])
                action = 'created-label'
            print(json.dumps({'repository': repository, 'label': corpus['label'], 'action': action}), file=out)
        for tag in missing_tags:
            print(json.dumps({'repository': repository, 'baseline': tag, 'warning': 'baseline tag missing'}), file=out)
        for row in moved:
            print(json.dumps(row, sort_keys=True), file=out)
        for row, definition in zip(rows, group):
            if row['action'] == 'create':
                if apply:
                    row['number'] = gh.create_issue(repository, row['title'], definition['bodyText'], corpus['label'], trigger_label)
                    row['action'] = 'created'
                else:
                    row['action'] = 'would-create' if check else 'not-created'
            if 'number' in row:
                summary.setdefault(repository, []).append(row['number'])
            print(json.dumps(row, sort_keys=True), file=out)
    print(json.dumps({'summary': {r: ','.join(str(n) for n in sorted(ns)) for r, ns in sorted(summary.items())},
                      'changes': changes, 'conflicts': conflicts, 'check': check, 'applied': apply}, sort_keys=True), file=out)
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
    parser.add_argument('--trigger-label', default=evalcorpus.TRIGGER_LABEL,
                        help="The installation's trigger label (intake triggerLabel; default %(default)s): never added")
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
        return seed(Gh(args.gh, writes=not args.check), corpus, repositories, only, args.check, trigger_label=args.trigger_label)
    except (GhError, ValueError) as error:
        print('seed: %s' % error, file=sys.stderr)
        return 3


if __name__ == '__main__':
    sys.exit(main())
