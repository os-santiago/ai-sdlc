#!/usr/bin/env python3
"""Open or update the one scc pin-bump pull request (issue #1659).

Stopgap until the worker consumes a signed scc image by digest (epic #1658,
E2). The worker image builds scc from source at the commit named by
``ARG SCC_ENGINE_PIN`` in runtime/k8s/components/worker/Containerfile, and
``mirroredSCCPin`` in internal/modelmailbox/tool_surface_linux_test.go names
the revision the mailbox tool-surface check mirrors. When
os-santiago/sc-agent-cli main moves past that pin, this script rewrites both
sites to the new commit on one fixed branch and opens a pull request for it,
or updates the open one in place. A human reviews the coupling checklist in
the body; nothing here merges.

Commands:

* ``plan``: report whether main pins the newest (or the requested) upstream
  commit, without writing anything but the optional outputs.
* ``apply --sha SHA``: rewrite both sites in the working tree to SHA.
* ``sync``: ``plan`` on the base branch, then create, update or close the
  bump pull request through git and the gh CLI (used by
  .github/workflows/scc-pin-bump.yml).

Refusals (exit 1, nothing written): a SHA that is not a full lowercase
40-character commit, one not reachable from sc-agent-cli main, one that is
not a descendant of the current pin (a rollback or a divergent commit), the
two sites disagreeing or not appearing exactly once, more than one open bump
pull request, and a merge of the base branch into the bump branch that
conflicts.

Deterministic, standard library only; network access is limited to fetching
sc-agent-cli main (commits only, no trees or blobs) and what git and gh do in
``sync``. No force push, ever: an existing bump branch is updated by merging
the base branch into it.
"""
import argparse
from dataclasses import dataclass
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[1]
UPSTREAM = 'https://github.com/os-santiago/sc-agent-cli'
UPSTREAM_BRANCH = 'main'
CONTAINERFILE = 'runtime/k8s/components/worker/Containerfile'
MIRROR_TEST = 'runtime/k8s/internal/modelmailbox/tool_surface_linux_test.go'
BRANCH = 'automation/scc-pin-bump'
BOT_NAME = 'github-actions[bot]'
BOT_EMAIL = '41898282+github-actions[bot]@users.noreply.github.com'
FULL_SHA = re.compile(r'[0-9a-f]{40}')
# One site each: (file, canonical whole-line pattern, any declaration). Every
# declaration of the name is counted, whatever its value or indentation, and
# the file is refused unless there is exactly one and it is the canonical
# line; a comment that only quotes the name is not a declaration.
SITES = (
    (CONTAINERFILE,
     re.compile(r'^(ARG SCC_ENGINE_PIN=)([0-9a-f]{40})$', re.M),
     re.compile(r'^[ \t]*ARG[ \t]+SCC_ENGINE_PIN\b', re.M | re.I)),
    (MIRROR_TEST,
     re.compile(r'^(const mirroredSCCPin = ")([0-9a-f]{40})(")$', re.M),
     # At the start of a statement line, so a // comment that quotes it is
     # not a declaration.
     re.compile(r'^[ \t]*(?:(?:const|var)[ \t]+)?mirroredSCCPin\b[ \t]*'
                r'(?:string[ \t]*)?:?=(?!=)', re.M)),
)
# Hidden marker in the bump body naming its target independently of the title.
MARKER = re.compile(r'<!-- scc-pin-bump-target: ([0-9a-f]{40}) -->')
MAX_LISTED_COMMITS = 50


class Refusal(Exception):
    """A condition this script will not act on; the message says why."""


@dataclass
class Plan:
    status: str  # 'current' or 'bump'
    current: str
    target: str
    commits: list  # (sha, subject) from current (exclusive) to target


def git(*args, cwd=None, check=True):
    result = subprocess.run(
        ['git', *args], cwd=cwd, text=True, capture_output=True, check=False)
    if check and result.returncode != 0:
        raise Refusal('git %s failed: %s' % (' '.join(args), result.stderr.strip()))
    return result


def _read(path):
    # newline='': the bytes as git stores them, so a CRLF pin line is refused
    # (as the Go mirror check refuses it) rather than silently normalized.
    with open(path, encoding='utf-8', newline='') as f:
        return f.read()


def read_pin(root):
    """Return the pin both sites carry; refuse unless they agree."""
    pins = []
    for name, pattern, declaration in SITES:
        text = _read(Path(root) / name)
        matches = pattern.findall(text)
        declared = len(declaration.findall(text))
        if len(matches) != 1 or declared != 1:
            raise Refusal('%s: expected exactly one pin line, found %d canonical '
                          'of %d declarations' % (name, len(matches), declared))
        pins.append(matches[0][1])
    if len(set(pins)) != 1:
        raise Refusal('the pin sites disagree: %s=%s, %s=%s'
                      % (SITES[0][0], pins[0], SITES[1][0], pins[1]))
    return pins[0]


def write_pin(root, target):
    """Rewrite both sites to target; return True when a file changed."""
    if not FULL_SHA.fullmatch(target):
        raise Refusal('%r is not a full 40-character lowercase commit SHA' % target)
    read_pin(root)  # refuse before writing anything
    changed = False
    for name, pattern, _ in SITES:
        path = Path(root) / name
        text = _read(path)
        new = pattern.sub(lambda m: m.group(1) + target + ''.join(m.groups()[2:]), text)
        if new != text:
            with open(path, 'w', encoding='utf-8', newline='') as out:
                out.write(new)
            changed = True
    return changed


class Upstream:
    """sc-agent-cli main fetched commits-only into a temporary bare repo."""

    def __init__(self, url, branch=UPSTREAM_BRANCH):
        self.url = url
        self.branch = branch
        self._dir = tempfile.TemporaryDirectory(prefix='scc-upstream-')
        self.path = self._dir.name
        git('init', '-q', '--bare', self.path)
        git('fetch', '-q', '--no-tags', '--filter=tree:0', url,
            '+refs/heads/%s:refs/heads/%s' % (branch, branch), cwd=self.path)
        self.tip = git('rev-parse', 'refs/heads/' + branch, cwd=self.path).stdout.strip()

    def close(self):
        self._dir.cleanup()

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        self.close()

    def has_commit(self, sha):
        return git('cat-file', '-e', sha + '^{commit}', cwd=self.path,
                   check=False).returncode == 0

    def is_ancestor(self, older, newer):
        return git('merge-base', '--is-ancestor', older, newer, cwd=self.path,
                   check=False).returncode == 0

    def on_main(self, sha):
        return self.has_commit(sha) and self.is_ancestor(sha, 'refs/heads/' + self.branch)

    def commits(self, older, newer):
        out = git('log', '--format=%H %s', '%s..%s' % (older, newer),
                  cwd=self.path).stdout
        return [tuple(line.split(' ', 1)) if ' ' in line else (line, '')
                for line in out.splitlines()]


def verify_target(upstream, current, target):
    """Refuse a target off main or not after current; True when it moves."""
    if not FULL_SHA.fullmatch(target):
        raise Refusal('%r is not a full 40-character lowercase commit SHA' % target)
    if not upstream.on_main(target):
        raise Refusal('%s is not reachable from sc-agent-cli %s'
                      % (target, upstream.branch))
    if not upstream.on_main(current):
        raise Refusal('the current pin %s is not reachable from sc-agent-cli %s'
                      % (current, upstream.branch))
    if current == target:
        return False
    if not upstream.is_ancestor(current, target):
        raise Refusal('%s does not descend from the current pin %s (a rollback or '
                      'a divergent commit needs a human change)' % (target, current))
    return True


def plan(root, upstream, sha=None):
    current = read_pin(root)
    target = sha or upstream.tip
    if not verify_target(upstream, current, target):
        return Plan('current', current, target, [])
    return Plan('bump', current, target, upstream.commits(current, target))


def apply(root, upstream, target):
    """Rewrite the tree's pin to target after the same checks as plan."""
    current = read_pin(root)
    if not verify_target(upstream, current, target):
        return False
    return write_pin(root, target)


def title(target):
    return 'build(worker): bump the scc engine pin to sc-agent-cli main %s' % target[:12]


def commit_message(p):
    return '%s\n\nsc-agent-cli %s...%s (%d commits), opened by the scc pin-bump\nworkflow (#1659).\n' % (
        title(p.target), p.current[:12], p.target[:12], len(p.commits))


def _subject(text):
    # Upstream text goes inside a fenced block: no Markdown, links or mentions.
    return text.replace('`', "'")


def body(p, upstream_url=UPSTREAM):
    listed = p.commits[:MAX_LISTED_COMMITS]
    lines = ''.join('%s %s\n' % (sha[:12], _subject(s)) for sha, s in listed)
    if len(p.commits) > len(listed):
        lines += '... %d more\n' % (len(p.commits) - len(listed))
    return '''<!-- scc-pin-bump-target: {target} -->
Automated scc engine pin bump (#1659, the stopgap of epic #1658), opened by
`.github/workflows/scc-pin-bump.yml`. Deterministic, no GenAI. It is never
auto-merged: a human reviews the coupling checklist and records the gates.

- From: `{current}`
- To: `{target}` (verified reachable from sc-agent-cli `main`)
- Upstream compare: {url}/compare/{current}...{target}

Upstream commits ({count}):

```text
{lines}```

Changed sites: `ARG SCC_ENGINE_PIN` in `{containerfile}` and `mirroredSCCPin` in `{mirror}`.

## Pin-coupled sites to re-check against the new revision

- [ ] Mailbox tool-call parsing and markup regex: `checkResponseTools` and `embeddedMarkup` in `runtime/k8s/internal/modelmailbox/tool_surface_linux.go`.
- [ ] Budget check order and the shared exit 22: `budgetExitCode` in `runtime/k8s/internal/executor/assignment.go`.
- [ ] Reviewview compression marker and limit: `compressedMarker` in `runtime/k8s/internal/reviewview/rewrite.go`.
- [ ] MCP env scrubbing: `sccRunConfiguration` in `runtime/k8s/internal/executor/launch_linux.go` (sc-agent-cli `src/mcp/client.ts`).
- [ ] The `files_changed` count of the run summary: `runtime/k8s/internal/engine/scc.go`.
- [ ] The reviewed-default comment above `ARG SCC_ENGINE_PIN` and the reviewed default in `runtime/k8s/README.md` ("Engine source pin") describe the new revision.

## Gates before merge (record the results here)

- [ ] Full Go and Python CI green on the final head.
- [ ] `tools/verify_model_mailbox.py` with the real engine.
- [ ] SNO regression battery run (link the run record).
- [ ] Rollout planned: a worker image change strands published pull requests waiting to merge (`stranding_check`, #1508).

Note: a pull request opened or updated with the workflow's `GITHUB_TOKEN`
does not start `pull_request` workflows. A maintainer closes and reopens it
(or pushes a commit) to run CI.
'''.format(current=p.current, target=p.target, url=upstream_url,
           count=len(p.commits), lines=lines or '(none)\n',
           containerfile=CONTAINERFILE, mirror=MIRROR_TEST)


def write_outputs(path, p):
    with open(path, 'a', encoding='utf-8') as out:
        out.write('status=%s\ncurrent=%s\ntarget=%s\n' % (p.status, p.current, p.target))


def gh_cli(*args):
    result = subprocess.run(['gh', *args], text=True, capture_output=True, check=False)
    if result.returncode != 0:
        raise Refusal('gh %s failed: %s' % (args[0] if args else '', result.stderr.strip()))
    return result.stdout


def _json(text):
    return json.loads(text or '[]')


def _target_of(pr):
    """The target a bump pull request names in its body marker, or None."""
    found = MARKER.search(pr.get('body') or '')
    return found.group(1) if found else None


def _closed_unmerged_targets(gh, repo, base, branch):
    """Every target of a bump pull request a human closed unmerged (all pages)."""
    owner = repo.split('/', 1)[0]
    out = gh('api', '--paginate',
             'repos/%s/pulls?state=closed&base=%s&head=%s:%s&per_page=100'
             % (repo, base, owner, branch),
             '--jq', '.[] | {body, merged_at}')
    targets = set()
    for line in out.splitlines():
        if line.strip():
            pr = json.loads(line)
            if not pr.get('merged_at') and _target_of(pr):
                targets.add(_target_of(pr))
    return targets


def sync(root, upstream, repo, base, branch=BRANCH, sha=None, gh=gh_cli,
         log=print):
    """Bring the one bump pull request in line with sc-agent-cli main.

    root is a full-history checkout of repo with an ``origin`` remote; its
    work tree may be left on the bump branch.
    """
    if branch == base:
        raise Refusal('the bump branch must differ from the base branch %s' % base)
    git('fetch', '-q', 'origin', '+refs/heads/%s:refs/remotes/origin/%s' % (base, base), cwd=root)
    git('checkout', '-q', '--detach', 'origin/' + base, cwd=root)
    p = plan(root, upstream, sha)
    prs = _json(gh('pr', 'list', '-R', repo, '--head', branch, '--base', base,
                   '--state', 'open', '--json', 'number,body'))
    if len(prs) > 1:
        raise Refusal('%d open pull requests from %s; close all but one'
                      % (len(prs), branch))
    number = str(prs[0]['number']) if prs else None
    published_target = _target_of(prs[0]) if prs else None
    if p.status == 'current':
        if number:
            gh('pr', 'close', number, '-R', repo, '--delete-branch', '--comment',
               '%s already pins sc-agent-cli %s; closing the superseded bump.'
               % (base, p.current))
            log('closed #%s: %s already pins %s' % (number, base, p.current))
        else:
            log('%s already pins %s; nothing to do' % (base, p.current))
        return p
    if not number and p.target in _closed_unmerged_targets(gh, repo, base, branch):
        log('a bump to %s was closed unmerged; not reopening it' % p.target)
        return p
    remote = git('ls-remote', '--heads', 'origin', branch, cwd=root).stdout.strip()
    if number and remote:
        git('fetch', '-q', 'origin',
            '+refs/heads/%s:refs/remotes/origin/%s' % (branch, branch), cwd=root)
        git('checkout', '-q', '-B', branch, 'origin/' + branch, cwd=root)
        merged = git('-c', 'user.name=' + BOT_NAME, '-c', 'user.email=' + BOT_EMAIL,
                     'merge', '-q', '--no-edit', 'origin/' + base, cwd=root, check=False)
        if merged.returncode != 0:
            git('merge', '--abort', cwd=root, check=False)
            raise Refusal('merging %s into %s conflicts; resolve it on #%s by hand'
                          % (base, branch, number))
    else:
        if remote:
            # A stale bot branch with no open pull request: delete it (never
            # force-push over it) and start again from the base branch.
            git('push', '-q', 'origin', '--delete', branch, cwd=root)
        git('checkout', '-q', '-B', branch, 'origin/' + base, cwd=root)
    if apply(root, upstream, p.target):
        git('-c', 'user.name=' + BOT_NAME, '-c', 'user.email=' + BOT_EMAIL,
            'commit', '-q', '-m', commit_message(p), '--', CONTAINERFILE, MIRROR_TEST,
            cwd=root)
    head = git('rev-parse', 'HEAD', cwd=root).stdout.strip()
    published = ''
    if number and remote:
        published = git('rev-parse', 'origin/' + branch, cwd=root).stdout.strip()
    if head != published:
        # A fast-forward of the bump branch, or its first push.
        git('push', '-q', 'origin', 'HEAD:refs/heads/' + branch, cwd=root)
    with tempfile.NamedTemporaryFile('w', suffix='.md', delete=False,
                                     encoding='utf-8') as f:
        f.write(body(p, upstream.url))
    try:
        if number and published_target == p.target:
            # Same target: keep the checklist and gate results a reviewer
            # recorded in the body.
            log('#%s already targets %s; body left as recorded' % (number, p.target))
        elif number:
            gh('pr', 'edit', number, '-R', repo, '--title', title(p.target),
               '--body-file', f.name)
            gh('pr', 'comment', number, '-R', repo, '--body',
               'The bump target moved from `%s` to `%s`. The checklist and gates '
               'were reset: results recorded before applied to the previous target.'
               % (published_target or 'unknown', p.target))
            log('updated #%s to %s' % (number, p.target))
        else:
            gh('pr', 'create', '-R', repo, '--base', base, '--head', branch,
               '--title', title(p.target), '--body-file', f.name)
            log('opened a bump pull request to %s' % p.target)
    finally:
        os.unlink(f.name)
    return p


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.split('\n\n')[0])
    parser.add_argument('--root', default=str(ROOT))
    parser.add_argument('--upstream', default=UPSTREAM)
    sub = parser.add_subparsers(dest='command', required=True)
    p_plan = sub.add_parser('plan')
    p_plan.add_argument('--sha', default='')
    p_plan.add_argument('--body-file')
    p_plan.add_argument('--github-output')
    p_apply = sub.add_parser('apply')
    p_apply.add_argument('--sha', required=True)
    p_sync = sub.add_parser('sync')
    p_sync.add_argument('--sha', default='')
    p_sync.add_argument('--repo', required=True)
    p_sync.add_argument('--base', default='main')
    p_sync.add_argument('--branch', default=BRANCH)
    args = parser.parse_args(argv)
    sha = args.sha.strip() or None
    try:
        if sha is not None and not FULL_SHA.fullmatch(sha):
            raise Refusal('%r is not a full 40-character lowercase commit SHA' % sha)
        with Upstream(args.upstream) as upstream:
            if args.command == 'plan':
                result = plan(args.root, upstream, sha)
                print('%s: %s -> %s' % (result.status, result.current, result.target))
                if args.body_file and result.status == 'bump':
                    Path(args.body_file).write_text(body(result, upstream.url), encoding='utf-8')
                if args.github_output:
                    write_outputs(args.github_output, result)
            elif args.command == 'apply':
                print('changed' if apply(args.root, upstream, sha) else 'unchanged')
            else:
                sync(args.root, upstream, args.repo, args.base, args.branch, sha)
    except Refusal as exc:
        print('scc_pin_bump: refused: %s' % exc, file=sys.stderr)
        return 1
    return 0


if __name__ == '__main__':
    sys.exit(main())
