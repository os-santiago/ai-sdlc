"""A first target repository and a first issue: ./install.sh sample-target and first-issue.

sample-target copies one of the small public AI-SDLC sample repositories
(Python or Go, standard library only, with a `test` CI check) at its pinned
`eval-v1` baseline into a new repository you own, creates the trigger label
and writes the matching project manifest, so quickstart has a known-good
target (docs/sample-target.md). first-issue prints a ready issue (title,
body with an `## Acceptance criteria` list) and the label step for it.

Both are dry runs by default: they print what they would do and change
nothing. Only --yes performs the GitHub writes (create the repository, push,
create the label; or file the issue and label it), always with the account
of your own `gh` session. Nothing is ever deleted.
"""
import argparse
import json
from pathlib import Path
import re
import shlex
import subprocess
import sys
import tempfile

import admission_readiness

ROOT = Path(__file__).resolve().parents[1]
CORPUS = ROOT / 'tools' / 'evaluation' / 'corpus' / 'v1'
TRIGGER_LABEL = 'ai-sdlc:shadow'
LABEL_COLOR = '5319e7'
LABEL_DESCRIPTION = 'Deliver with ai-sdlc'
BASELINE = 'eval-v1'
# The baselines the evaluation corpus pins (tools/evaluation/corpus/v1):
# the clone is refused unless the tag still names this exact commit.
SAMPLES = {
    'python': {'source': 'os-santiago/ai-sdlc-sample-python', 'name': 'ai-sdlc-sample-python',
               'commit': '65b2d78d6c3c3be8a82bfc0132f26d53b2c3aaf9',
               'issues': ('py-is-pangram', 'py-count-suffix', 'py-is-armstrong')},
    'go': {'source': 'os-santiago/ai-sdlc-sample', 'name': 'ai-sdlc-sample-go',
           'commit': '4a66ca9da5c4f7d0fce6a13715875aeb95f46640',
           'issues': ('go-power-of-two', 'go-trim-values')},
}
OWNER = re.compile(r'[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?')
NAME = re.compile(r'[A-Za-z0-9._-]{1,100}')
REPOSITORY = re.compile(OWNER.pattern + r'/' + NAME.pattern)
SHA = re.compile(r'[0-9a-f]{40}')
CRITERIA = re.compile(r'^#{1,6}[ \t]+(acceptance criteria|ac)[ \t]*:?[ \t]*$', re.IGNORECASE | re.MULTILINE)
MIN_BODY = 120


def run(argv, **kwargs):
    """Run a command; tests replace this. Output not captured goes to standard error."""
    if not kwargs.get('capture_output') and 'stdout' not in kwargs:
        kwargs['stdout'] = sys.stderr.fileno()
    kwargs.setdefault('stdin', subprocess.DEVNULL)
    return subprocess.run(argv, text=True, check=kwargs.pop('check', True), **kwargs)


def quoted(argv):
    return ' '.join(shlex.quote(str(part)) for part in argv)


def require_gh(runner):
    """gh is installed and logged in to github.com; its output is never printed."""
    try:
        status = runner(['gh', 'auth', 'status', '--hostname', 'github.com'], check=False,
                        stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    except OSError:
        raise ValueError('The GitHub CLI (gh) is not installed: install it from https://cli.github.com/') from None
    if status.returncode != 0:
        raise ValueError('gh is not logged in: run gh auth login (the account that will own the repository)')


def sample_manifest(language, repository):
    """The corpus manifest for the sample, filled for repository; quickstart records the real merge rule ID."""
    template = json.loads((CORPUS / 'manifests' / (language + '.project.json')).read_text())
    if template.get('repository') != '${REPOSITORY}' or template.get('merge', {}).get('rulesetID') != '${RULESET_ID}':
        raise ValueError('The %s sample manifest template lost its placeholders' % language)
    template['repository'] = repository
    template['merge']['rulesetID'] = 1
    if '${' in json.dumps(template):
        raise ValueError('The %s sample manifest template holds an unknown placeholder' % language)
    return template


def sample_plan(args):
    sample = SAMPLES[args.language]
    name = args.name or sample['name']
    if not OWNER.fullmatch(args.owner or ''):
        raise ValueError('--owner must be a GitHub user or organization name')
    if not NAME.fullmatch(name) or name in ('.', '..'):
        raise ValueError('--name must be a GitHub repository name')
    repository = args.owner + '/' + name
    manifest = (args.manifest_out or Path(name + '.project.json')).expanduser().resolve()
    return sample, repository, manifest


def describe_sample(sample, repository, manifest, visibility):
    source = 'https://github.com/%s.git' % sample['source']
    return [
        'Sample target: a copy of %s at %s (commit %s) as %s (%s).' % (sample['source'], BASELINE, sample['commit'],
                                                                        repository, visibility),
        '  1. ' + quoted(['git', '-C', 'DIR', 'fetch', '--quiet', '--no-tags', source, 'refs/tags/' + BASELINE])
        + ' into a new repository DIR   (refused unless the tag names commit ' + sample['commit'] + ')',
        '  2. ' + quoted(['gh', 'repo', 'create', repository, '--' + visibility, '--source', 'DIR', '--remote', 'origin',
                          '--push']) + '   (main = the baseline)',
        '  3. check that main is the baseline commit and that GitHub Actions are enabled (the `test` check)',
        '  4. ' + quoted(['gh', 'label', 'create', TRIGGER_LABEL, '--repo', repository, '--color', LABEL_COLOR,
                          '--description', LABEL_DESCRIPTION]),
        '  5. write the project manifest ' + str(manifest),
    ]


def next_steps_sample(repository, manifest, language):
    return [
        '', 'Next steps:',
        '  ./install.sh quickstart --repository %s --project-manifest %s' % (repository, shlex.quote(str(manifest))),
        '  ./install.sh first-issue --repository %s --language %s          # prints the issue; --yes files it'
        % (repository, language),
    ]


def create_sample(args, runner=run):
    sample, repository, manifest = sample_plan(args)
    visibility = 'private' if args.private else 'public'
    document = sample_manifest(args.language, repository)
    if manifest.exists():
        raise ValueError('%s already exists; choose --manifest-out' % manifest)
    if not args.yes:
        print('\n'.join(describe_sample(sample, repository, manifest, visibility)
                        + ['', 'Dry run: nothing was changed. Rerun with --yes to do it with your gh account.']))
        return 0
    require_gh(runner)
    if runner(['gh', 'repo', 'view', repository, '--json', 'name'], check=False, capture_output=True).returncode == 0:
        raise ValueError('%s already exists; choose another --name or --owner (nothing was changed)' % repository)
    with tempfile.TemporaryDirectory(prefix='ai-sdlc-sample-') as work:
        checkout = Path(work) / 'sample'
        # Fetch the annotated tag into an empty repository and check out the
        # commit it names (^{commit}): `git clone --branch TAG` of an
        # annotated tag warns "refs/tags/eval-v1 ... is not a commit!" (#1126).
        runner(['git', 'init', '--quiet', '--initial-branch=main', str(checkout)])
        git = ['git', '-C', str(checkout), '-c', 'core.hooksPath=/dev/null', '-c', 'advice.detachedHead=false']
        runner(git + ['fetch', '--quiet', '--no-tags', 'https://github.com/%s.git' % sample['source'],
                      'refs/tags/' + BASELINE])
        head = runner(git + ['rev-parse', '--verify', 'FETCH_HEAD^{commit}'], capture_output=True).stdout.strip()
        if head != sample['commit']:
            raise ValueError('%s %s is %s, not the pinned %s; nothing was created' % (sample['source'], BASELINE, head,
                                                                                    sample['commit']))
        runner(git + ['checkout', '--quiet', '-B', 'main', head])
        runner(['gh', 'repo', 'create', repository, '--' + visibility, '--source', str(checkout), '--remote', 'origin',
                '--push', '--description', 'AI-SDLC sample target (copy of %s at %s)' % (sample['source'], BASELINE)])
    try:
        remote = runner(['gh', 'api', 'repos/%s/commits/main' % repository, '--jq', '.sha'],
                        capture_output=True).stdout.strip()
        if remote != sample['commit']:
            raise ValueError('%s main is %s, expected %s' % (repository, remote, sample['commit']))
        enabled = runner(['gh', 'api', 'repos/%s/actions/permissions' % repository, '--jq', '.enabled'],
                         capture_output=True).stdout.strip()
        runner(['gh', 'label', 'create', TRIGGER_LABEL, '--repo', repository, '--color', LABEL_COLOR,
                '--description', LABEL_DESCRIPTION], capture_output=True)
    except (ValueError, OSError, subprocess.CalledProcessError) as error:
        detail = error.stderr.strip() if getattr(error, 'stderr', None) else str(error)
        raise ValueError('%s was created but setting it up failed (%s). It was not deleted: review it, finish the '
                         'remaining steps by hand or delete it yourself with gh repo delete %s'
                         % (repository, detail, repository)) from None
    manifest.parent.mkdir(parents=True, exist_ok=True)
    with open(manifest, 'x') as output:
        output.write(json.dumps(document, indent=2) + '\n')
    lines = ['Created %s from %s at %s (%s), label %s, manifest %s.' % (repository, sample['source'], BASELINE,
                                                                      sample['commit'][:12], TRIGGER_LABEL, manifest)]
    if enabled != 'true':
        lines.append('WARNING: GitHub Actions are disabled on %s, so the required `test` check never runs and '
                     'nothing merges. Enable them under Settings > Actions > General.' % repository)
    print('\n'.join(lines + next_steps_sample(repository, manifest, args.language)))
    return 0


# First issue ------------------------------------------------------------


def corpus_issue(issue_id):
    corpus = json.loads((CORPUS / 'corpus.json').read_text())
    for issue in corpus['issues']:
        if issue['id'] == issue_id:
            return issue['title'], (CORPUS / issue['body']).read_text()
    raise ValueError('Unknown sample issue ' + issue_id)


def check_body(body):
    """The admission basics (docs/try-it.md#issue-format), checked before filing."""
    problems = []
    if len(body.strip()) < MIN_BODY:
        problems.append('the body is shorter than %d characters' % MIN_BODY)
    match = CRITERIA.search(body)
    if not match:
        problems.append('there is no "## Acceptance criteria" heading')
    else:
        # The section ends at a heading of the same or a higher level: a
        # deeper sub-heading (### groups) belongs to it (#1347).
        level = len(match.group()) - len(match.group().lstrip('#'))
        section = re.split(r'^#{1,%d}[ \t]' % level, body[match.end():], maxsplit=1, flags=re.MULTILINE)[0]
        # Nested bullets and label lines are read as context (#1345).
        items = admission_readiness.section_items(section)
        if not any(item[2] != 'label' for item in items):
            problems.append('the acceptance criteria heading has no list under it')
        # The refusing readiness rules (#1340), with the patterns admission
        # compiles: an issue admission would refuse is not filed.
        codes = admission_readiness.refusals(items)
        if 'criteria-not-observable' in codes:
            problems.append('every acceptance criterion is vague (criteria-not-observable)')
        if 'criteria-contradictory' in codes:
            problems.append('two acceptance criteria are the same statement with a different status code or limit '
                            '(criteria-contradictory)')
    if problems:
        raise ValueError('The issue body would be decided needs-clarification: ' + '; '.join(problems)
                         + ' (docs/try-it.md#issue-format)')


def first_issue(args, runner=run):
    if not REPOSITORY.fullmatch(args.repository or ''):
        raise ValueError('--repository must be OWNER/REPO')
    if args.body:
        if not args.title:
            raise ValueError('--body needs --title')
        title, body, source = args.title, args.body.read_text(), str(args.body)
    else:
        issues = SAMPLES[args.language]['issues']
        issue_id = args.issue or issues[0]
        if issue_id not in issues:
            raise ValueError('--issue for %s is one of %s' % (args.language, ', '.join(issues)))
        title, body = corpus_issue(issue_id)
        title, source = args.title or title, 'sample issue ' + issue_id
    check_body(body)
    repository, label = args.repository, args.label
    if not re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9:._ -]{0,49}', label or ''):
        raise ValueError('--label must be 1-50 letters, digits, spaces or :._-')
    if not args.yes:
        if args.body_out:
            with open(args.body_out, 'x') as output:
                output.write(body)
        lines = ['Title: ' + title, '', body.rstrip(), '',
                 '--- Steps (as the account the installation authorized; filing alone does nothing, the label starts it):',
                 '  ' + quoted(['gh', 'label', 'create', label, '--repo', repository, '--color', LABEL_COLOR,
                                '--description', LABEL_DESCRIPTION]) + '   (once; skip if it exists)',
                 '  ' + quoted(['gh', 'issue', 'create', '--repo', repository, '--title', title, '--body-file',
                                str(args.body_out or 'issue.md')]),
                 '  ' + quoted(['gh', 'issue', 'edit', 'NUMBER', '--repo', repository, '--add-label', label]),
                 '', 'Dry run: nothing was filed. Rerun with --yes to file and label it with your gh account.']
        if not args.body and 'sample' not in repository.split('/', 1)[1].lower():
            lines.append('Note: this %s targets the AI-SDLC %s sample\'s packages; for your own repository pass '
                         '--title and --body FILE in the same shape.' % (source, args.language))
        print('\n'.join(lines))
        return 0
    require_gh(runner)
    labels = runner(['gh', 'label', 'list', '--repo', repository, '--search', label, '--json', 'name', '--limit', '100'],
                    capture_output=True).stdout
    if label not in [entry.get('name') for entry in json.loads(labels or '[]')]:
        runner(['gh', 'label', 'create', label, '--repo', repository, '--color', LABEL_COLOR,
                '--description', LABEL_DESCRIPTION], capture_output=True)
    with tempfile.NamedTemporaryFile('w', suffix='.md', prefix='ai-sdlc-issue-') as handle:
        handle.write(body)
        handle.flush()
        url = runner(['gh', 'issue', 'create', '--repo', repository, '--title', title, '--body-file', handle.name],
                     capture_output=True).stdout.strip().splitlines()[-1:]
    match = re.fullmatch(r'https://github\.com/[^/]+/[^/]+/issues/(\d+)', url[0] if url else '')
    if not match:
        raise ValueError('gh issue create did not print an issue URL; check the repository, then label the issue by hand')
    if args.no_label:
        print('Filed %s (not labelled). Start it with: gh issue edit %s --repo %s --add-label %s'
              % (url[0], match[1], repository, label))
        return 0
    runner(['gh', 'issue', 'edit', match[1], '--repo', repository, '--add-label', label], capture_output=True)
    print('Filed and labelled %s with %s. Watch it in the console: type %s in the Issue filter.'
          % (url[0], label, match[1]))
    return 0


def main_sample(argv, runner=run):
    parser = argparse.ArgumentParser(prog='install.sh sample-target', description=__doc__.splitlines()[0])
    parser.add_argument('--owner', required=True, help='GitHub user or organization that will own the copy')
    parser.add_argument('--language', choices=sorted(SAMPLES), default='python', help='Sample to copy (default python)')
    parser.add_argument('--name', help='Repository name (default ai-sdlc-sample-python or ai-sdlc-sample-go)')
    parser.add_argument('--private', action='store_true', help='Create a private repository (default public)')
    parser.add_argument('--manifest-out', type=Path, help='Where to write the project manifest (default ./NAME.project.json)')
    parser.add_argument('--yes', action='store_true', help='Do it: create the repository, push and label with your gh account')
    return create_sample(parser.parse_args(argv), runner)


def main_first_issue(argv, runner=run):
    parser = argparse.ArgumentParser(prog='install.sh first-issue', description='Print (or with --yes file) a first issue')
    parser.add_argument('--repository', required=True, help='OWNER/REPO the installation serves')
    parser.add_argument('--language', choices=sorted(SAMPLES), default='python', help='Sample the issue targets (default python)')
    parser.add_argument('--issue', help='Sample issue ID (default the first for the language)')
    parser.add_argument('--title', help='Issue title (required with --body)')
    parser.add_argument('--body', type=Path, help='Your own issue body (Markdown) instead of a sample issue')
    parser.add_argument('--body-out', type=Path, help='Dry run: also write the body to this new file (for gh issue create --body-file)')
    parser.add_argument('--label', default=TRIGGER_LABEL, help='Trigger label (default %s)' % TRIGGER_LABEL)
    parser.add_argument('--no-label', action='store_true', help='With --yes: file the issue but do not label it')
    parser.add_argument('--yes', action='store_true', help='File the issue and label it with your gh account')
    return first_issue(parser.parse_args(argv), runner)
