#!/usr/bin/env python3
"""Open or update the one scc pin-bump pull request (issue #1659).

Stopgap until the worker consumes a signed scc image by digest (epic #1658,
E2). The worker image builds scc from source at the commit named by
``ARG SCC_ENGINE_PIN`` in runtime/k8s/components/worker/Containerfile, and
``mirroredSCCPin`` in internal/modelmailbox/tool_surface_linux_test.go names
the revision the mailbox tool-surface check mirrors. When
os-santiago/sc-agent-cli main moves past that pin, this script rewrites both
sites to the new commit in one pin-only commit on top of the base branch, on
a branch named for the target, and opens a pull request for it. A human
reviews the coupling checklist in the body; nothing here merges.

Commands:

* ``plan``: report whether main pins the newest (or the requested) upstream
  commit, without writing anything but the optional outputs.
* ``apply --sha SHA``: rewrite both sites in the working tree to SHA.
* ``sync``: ``plan`` on the base branch, then open, keep, supersede or close
  the bump pull request through git and the gh CLI (used by
  .github/workflows/scc-pin-bump.yml):

  - the open bump already targets the plan's commit: nothing changes, so the
    checklist and gate results a reviewer recorded in its body stay;
  - the target moves: a new branch ``<prefix>-<sha12>`` from the base branch
    plus one pin-only commit (no merge of the base branch, so the push never
    carries a workflow change the App token, without the workflows
    permission, may not write), a new pull request,
    then the old one is closed as superseded, and its branch deleted only if
    its tip, read again after the close, is still the checked head;
  - the base branch already pins a commit at or after the open bump's target:
    the bump is closed;
  - a bump that holds human work is never closed, superseded or deleted: its
    branch must still be exactly the workflow's one pin-only commit (parent on
    the base branch, only the two pin sites changed, the App bot's identity)
    and no person may have reviewed, commented on or edited it (bots such as
    CodeRabbit aside). Otherwise the run leaves it open and
    says why once in a comment; a maintainer updates or closes it;
  - a branch for the target with no open bump (a pull request creation that
    failed after the push) is reused when it is exactly the workflow's pin
    commit for that target and no pull request uses it, and otherwise left
    alone. The workflow deletes branches only by closing its own bump.

  Residual risk, accepted: ownership is checked again right before each
  close, but a maintainer push or review landing between that check and the
  close (seconds) is not detected. GitHub offers "Restore branch" on a closed
  pull request, but a commit pushed after the last recorded head may not be
  recoverable that way. sync refuses a work tree with local
  changes, so a bump commit carries the pin rewrite only.

  Only pull requests from a branch of this repository with the prefix,
  opened by the workflow's GitHub App bot (``<slug>[bot]``), whose head is
  that branch's current tip, count as bumps; a fork's or a human's pull request with the same branch
  name or a forged marker is ignored. Markers are read only from the first
  lines of the body, and upstream subjects cannot open an HTML comment.

Refusals (exit 1, nothing written): a SHA that is not a full lowercase
40-character commit, one not reachable from sc-agent-cli main, one that is
not a descendant of the current pin (a rollback or a divergent commit), one
older than the open bump's target, the two sites disagreeing or not
appearing exactly once, more than one open bump pull request, an open bump
without a target marker, and an open bump whose head is not its branch tip.

Deterministic, standard library only; network access is limited to fetching
sc-agent-cli main (commits only, no trees or blobs; lazy fetching is off, so
an object outside that fetch is never pulled in) and what git and gh do in
``sync``. No force push, ever.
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
# The identity bumps had before the workflow moved to a GitHub App.
LEGACY_LOGIN = 'github-actions[bot]'
LEGACY_EMAIL = '41898282+github-actions[bot]@users.noreply.github.com'
APP_SLUG = re.compile(r'[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?')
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
# Names the bump a new one replaces, so a run can finish a supersede whose
# close failed.
SUPERSEDES = re.compile(r'<!-- scc-pin-bump-supersedes: #([0-9]+) -->')
MAX_LISTED_COMMITS = 50
HUMAN_WORK = ("commits beyond the workflow's pin commit, or a review, comment or body "
              "edit by a person")
# One "<type> <login>" line per actor (a review or conversation comment).
ACTORS_JQ = '.[] | .user.type + " " + .user.login'
# The editors of a pull request's body: "<type> <login>" per edit, and MORE
# when there are more edits than one page.
EDITS_QUERY = '''query($owner: String!, $name: String!, $number: Int!) {
  repository(owner: $owner, name: $name) { pullRequest(number: $number) {
    userContentEdits(first: 100) { pageInfo { hasNextPage }
      nodes { editor { __typename login } } } } } }'''
EDITS_JQ = ('.data.repository.pullRequest.userContentEdits | '
            '(.nodes[] | (.editor.__typename // "None") + " " + (.editor.login // "")), '
            '(if .pageInfo.hasNextPage then "MORE" else empty end)')
MAX_SUBJECT = 200  # characters per listed upstream subject


class Refusal(Exception):
    """A condition this script will not act on; the message says why."""


@dataclass
class Plan:
    status: str  # 'current' or 'bump'
    current: str
    target: str
    commits: list  # (sha, subject) from current (exclusive) to target


@dataclass(frozen=True)
class Identity:
    """The GitHub App bot the workflow acts as: it opens the bump pull
    requests (login) and authors and commits the pin commit (name, email)."""
    login: str
    email: str

    @property
    def name(self):
        return self.login


def app_identity(gh, slug):
    """The bot identity of the GitHub App with this slug: ``<slug>[bot]``,
    with the noreply email GitHub gives it, ``<id>+<slug>[bot]@users.noreply
    .github.com``, where id is the bot user's numeric id."""
    if not APP_SLUG.fullmatch(slug or ''):
        raise Refusal('%r is not a GitHub App slug' % slug)
    login = slug + '[bot]'
    user_id = gh('api', 'users/%s%%5Bbot%%5D' % slug, '--jq', '.id').strip()
    if not user_id.isdigit():
        raise Refusal('cannot resolve the user id of %s' % login)
    return Identity(login, '%s+%s@users.noreply.github.com' % (user_id, login))


def git(*args, cwd=None, check=True, env=None):
    result = subprocess.run(
        ['git', *args], cwd=cwd, text=True, capture_output=True, check=False,
        env=None if env is None else {**os.environ, **env})
    if check and result.returncode != 0:
        raise Refusal('git %s failed: %s' % (' '.join(args), result.stderr.strip()))
    return result


def git_blob(root, rev, name):
    """A file at a revision, byte for byte (no newline translation), as text."""
    result = subprocess.run(['git', 'show', '%s:%s' % (rev, name)], cwd=root,
                            capture_output=True, check=False)
    if result.returncode != 0:
        raise Refusal('git show %s:%s failed' % (rev, name))
    return result.stdout.decode('utf-8', 'surrogateescape')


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
        self.git('fetch', '-q', '--no-tags', '--filter=tree:0', url,
                 '+refs/heads/%s:refs/heads/%s' % (branch, branch))
        self.tip = self.git('rev-parse', 'refs/heads/' + branch).stdout.strip()

    def git(self, *args, check=True):
        # The filtered fetch makes this a partial clone whose promisor is the
        # upstream URL: without GIT_NO_LAZY_FETCH, asking about any commit
        # (cat-file, merge-base) would fetch it on demand, off main or not.
        return git(*args, cwd=self.path, check=check, env={'GIT_NO_LAZY_FETCH': '1'})

    def close(self):
        self._dir.cleanup()

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        self.close()

    def has_commit(self, sha):
        return self.git('cat-file', '-e', sha + '^{commit}', check=False).returncode == 0

    def is_ancestor(self, older, newer):
        return self.git('merge-base', '--is-ancestor', older, newer,
                        check=False).returncode == 0

    def on_main(self, sha):
        return self.has_commit(sha) and self.is_ancestor(sha, 'refs/heads/' + self.branch)

    def commits(self, older, newer):
        out = self.git('log', '--format=%H %s', '%s..%s' % (older, newer)).stdout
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
    # Upstream text goes inside a fenced block: no Markdown, links or mentions,
    # no control characters, and a bounded length.
    text = ''.join(c if c.isprintable() else ' ' for c in text).replace('`', "'")
    # No HTML comment can open or close inside the listing.
    text = text.replace('<!--', '<! --').replace('-->', '-- >')
    return text if len(text) <= MAX_SUBJECT else text[:MAX_SUBJECT - 3] + '...'


def body(p, upstream_url=UPSTREAM, supersedes=None):
    listed = p.commits[:MAX_LISTED_COMMITS]
    lines = ''.join('%s %s\n' % (sha[:12], _subject(s)) for sha, s in listed)
    if len(p.commits) > len(listed):
        lines += '... %d more\n' % (len(p.commits) - len(listed))
    head = '<!-- scc-pin-bump-supersedes: #%s -->\n' % supersedes if supersedes else ''
    return head + '''<!-- scc-pin-bump-target: {target} -->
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
- [ ] The telemetry schema copy: `runtime/k8s/internal/enginetelemetry/testdata/run-telemetry.v2.schema.json` is byte-identical to sc-agent-cli's `schemas/run-telemetry.v2.schema.json` at the new revision (compare the sha256), and `TestValidatorMirrorsThePinnedSchema` passes.
- [ ] The telemetry consumer: descriptor 4 and `--telemetry-fd` in `runTelemetered` (`runtime/k8s/internal/executor/launch_linux.go`), and the summary checks and count invariants in `runtime/k8s/internal/enginetelemetry` against sc-agent-cli `src/utils/telemetry.ts` (see `docs/operations/engine-telemetry.md`).
- [ ] The reviewed-default comment above `ARG SCC_ENGINE_PIN` and the reviewed default in `runtime/k8s/README.md` ("Engine source pin") describe the new revision.

## Gates before merge (record the results here)

- [ ] Full Go and Python CI green on the final head.
- [ ] `tools/verify_model_mailbox.py` with the real engine.
- [ ] SNO regression battery run (link the run record).
- [ ] Rollout planned: a worker image change strands published pull requests waiting to merge (`stranding_check`, #1508).

Opened by the scc pin-bump GitHub App, so CI runs on it like on any other
pull request.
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


def _markers(text):
    """The (target, superseded number) markers on a bump body's first lines.

    Only the leading marker lines the workflow writes are read (reading
    stops at the first other line): a marker anywhere else, such as inside
    an upstream subject, is ignored.
    """
    target = supersedes = None
    for line in (text or '').splitlines():
        if (m := MARKER.fullmatch(line)) and target is None:
            target = m.group(1)
        elif (m := SUPERSEDES.fullmatch(line)) and supersedes is None and target is None:
            supersedes = m.group(1)
        else:
            break
    return target, supersedes


def _target_of(pr):
    """The target a bump pull request names in its body marker, or None."""
    return _markers(pr.get('body'))[0]


def branch_for(prefix, target):
    return '%s-%s' % (prefix, target[:12])


def bot_bumps(gh, repo, base, prefix, state, ident, head=None, others=None):
    """Bump pull requests the workflow itself opened, from every page.

    A pull request counts only when its head is a branch of repo itself (not
    a fork, which can reuse any branch name) starting with ``<prefix>-``, it
    targets base, and the workflow's App bot (ident, ``<slug>[bot]``) opened
    it: a fork's or a person's pull request, with or without a forged marker,
    never blocks, receives or closes a bump. Pull requests from a prefixed
    branch of repo by anyone else (such as github-actions[bot] before the
    move to the App) are appended to others when it is given.
    """
    query = 'repos/%s/pulls?state=%s&base=%s&per_page=100' % (repo, state, base)
    if head:
        query += '&head=%s:%s' % (repo.split('/', 1)[0], head)
    out = gh('api', '--paginate', query, '--jq',
             '.[] | {number, body, merged_at, user: .user.login, ref: .head.ref,'
             ' sha: .head.sha, repo: .head.repo.full_name}')
    bumps = []
    for line in out.splitlines():
        if not line.strip():
            continue
        pr = json.loads(line)
        if (str(pr.get('repo') or '').lower() == repo.lower()
                and str(pr.get('ref') or '').startswith(prefix + '-')):
            if pr.get('user') == ident.login:
                bumps.append(dict(pr, target=_target_of(pr)))
            elif others is not None:
                others.append(pr)
    return bumps


def remote_tip(root, branch):
    out = git('ls-remote', '--heads', 'origin', 'refs/heads/' + branch, cwd=root).stdout
    return out.split()[0] if out.strip() else ''


def _write_body(text):
    with tempfile.NamedTemporaryFile('w', suffix='.md', delete=False,
                                     encoding='utf-8') as f:
        f.write(text)
    return f.name


def sync(root, upstream, repo, base, ident, branch=BRANCH, sha=None, gh=gh_cli,
         log=print):
    """Bring the one bump pull request in line with sc-agent-cli main.

    root is a full-history checkout of repo with an ``origin`` remote; its
    work tree may be left on a bump branch. branch is the prefix of the
    per-target bump branches.
    """
    prefix = branch
    if prefix == base or base.startswith(prefix + '-'):
        raise Refusal('the bump branch prefix %s must not name the base branch %s'
                      % (prefix, base))
    if git('status', '--porcelain', '--untracked-files=no', cwd=root).stdout.strip():
        # The bump commit takes the pin files from the work tree: a local
        # change would ride along in a pull request that claims pins only.
        raise Refusal('the work tree has local changes; run sync on a clean checkout')
    git('fetch', '-q', 'origin', '+refs/heads/%s:refs/remotes/origin/%s' % (base, base), cwd=root)
    git('checkout', '-q', '--detach', 'origin/' + base, cwd=root)
    p = plan(root, upstream, sha)
    others = []
    bumps = bot_bumps(gh, repo, base, prefix, 'open', ident, others=others)
    for pr in others:
        # Never touched, but named: typically a bump left by the
        # github-actions[bot] identity before the move to the GitHub App.
        log('::warning::#%s from %s was opened by %s, not by %s: it is not a bump this '
            'workflow manages; close it (and delete its branch) if it is a leftover from '
            'before the GitHub App' % (pr['number'], pr.get('ref'), pr.get('user'), ident.login))
    if len(bumps) == 2:
        # Finish a supersede whose close failed: the newer bump names the
        # older one. Any other pair is refused below.
        for new, prev in (bumps, bumps[::-1]):
            named = _markers(new.get('body'))[1]
            # The replacement must itself be a valid bump (target marker, head
            # at its branch tip, the workflow's pin commit for a later target)
            # before the old one is closed; otherwise both stay and the pair
            # is refused below.
            if (named == str(prev['number']) and new['target'] and prev['target']
                    and new['target'] != prev['target']
                    and upstream.has_commit(prev['target'])
                    and upstream.is_ancestor(prev['target'], new['target'])
                    and bot_only(root, base, new['ref'], new['sha'], new['target'], ident)):
                if not _closable(root, gh, repo, base, prev, ident):
                    _hold(gh, repo, prev['number'], 'superseded:#%s' % new['number'],
                          'Superseded by #%s, but this pull request holds human work (%s), '
                          'so the workflow leaves it open; it makes no further bumps until a '
                          'maintainer closes one of the two.' % (new['number'], HUMAN_WORK), ident)
                    log('#%s is superseded by #%s but holds human work; stopping'
                        % (prev['number'], new['number']))
                    return p
                _close_superseded(root, gh, repo, prev, new, log)
                log('closed #%s, superseded by #%s' % (prev['number'], new['number']))
                bumps = [new]
                break
    if len(bumps) > 1:
        raise Refusal('%d open bump pull requests (%s); close all but one'
                      % (len(bumps), ', '.join('#%s' % b['number'] for b in bumps)))
    old = bumps[0] if bumps else None
    if old:
        if not old['target']:
            raise Refusal('open bump #%s has no target marker; fix it by hand' % old['number'])
        if remote_tip(root, old['ref']) != old['sha']:
            raise Refusal('open bump #%s: its head %s is not the tip of %s'
                          % (old['number'], old['sha'], old['ref']))
    number = str(old['number']) if old else None
    if p.status == 'current':
        if old and upstream.has_commit(old['target']) and upstream.is_ancestor(old['target'], p.current):
            if not _closable(root, gh, repo, base, old, ident):
                _hold(gh, repo, number, 'current:' + p.current,
                      '%s already pins sc-agent-cli %s, at or after this bump\'s target, '
                      'but this pull request holds human work (%s), so it is left open '
                      'for a maintainer to close.' % (base, p.current, HUMAN_WORK), ident)
                log('#%s is obsolete but holds human work; left open' % number)
                return p
            _close(root, gh, repo, old,
                   '%s already pins sc-agent-cli %s, at or after this bump\'s target; '
                   'closing it.' % (base, p.current), log)
            log('closed #%s: %s already pins %s' % (number, base, p.current))
        elif old:
            # A manual run for the current pin must not close a newer bump.
            log('#%s targets %s, after %s; left open' % (number, old['target'], p.current))
        else:
            log('%s already pins %s; nothing to do' % (base, p.current))
        return p
    if old and old['target'] == p.target:
        # Same target: the branch and the body (checklist and recorded gate
        # results) stay as they are.
        log('#%s already targets %s; left as is' % (number, p.target))
        return p
    if old and upstream.has_commit(old['target']) and upstream.is_ancestor(p.target, old['target']):
        raise Refusal('open bump #%s already targets %s, after %s'
                      % (number, old['target'], p.target))
    if old and not _closable(root, gh, repo, base, old, ident):
        _hold(gh, repo, number, 'moved:' + p.target,
              'sc-agent-cli main moved to `%s`, but this pull request holds human work '
              '(%s), so the workflow does not supersede it. Update the pin here by hand, '
              'or close this pull request to let the next run open a bump to the new '
              'target.' % (p.target, HUMAN_WORK), ident)
        log('#%s holds human work; not superseding it' % number)
        return p
    new_branch = branch_for(prefix, p.target)
    if any(b['target'] == p.target and not b.get('merged_at')
           for b in bot_bumps(gh, repo, base, prefix, 'closed', ident, head=new_branch)):
        log('a bump to %s was closed unmerged; not reopening it' % p.target)
        return p
    leftover = remote_tip(root, new_branch)
    if leftover:
        # A branch for this target with no open bump, typically left by a
        # pull request creation that failed after the push. It is never
        # deleted or rewritten: it is reused as is when it is exactly the
        # workflow's pin commit for this target and no pull request uses it;
        # otherwise it is a person's and the run stops.
        users = gh('api', '--paginate', 'repos/%s/pulls?state=open&head=%s:%s&per_page=100'
                   % (repo, repo.split('/', 1)[0], new_branch), '--jq', '.[] | .number')
        if users.strip():
            raise Refusal('%s has an open pull request not opened by the workflow (#%s); '
                          'leaving it as is' % (new_branch, ', #'.join(users.split())))
        if not bot_only(root, base, new_branch, leftover, p.target, ident):
            author = git('log', '-1', '--format=%ae', leftover, cwd=root).stdout.strip()
            why = ('it was left by %s, before the move to the GitHub App' % LEGACY_LOGIN
                   if author == LEGACY_EMAIL else
                   'it holds more than the workflow\'s pin commit for %s' % p.target)
            raise Refusal('%s: %s; leaving it as is (delete it to let the workflow recreate '
                          'it)' % (new_branch, why))
        log('reusing %s at %s' % (new_branch, leftover))
    else:
        git('checkout', '-q', '-B', new_branch, 'origin/' + base, cwd=root)
        if not apply(root, upstream, p.target):
            raise Refusal('the pin did not change on %s' % new_branch)
        git('-c', 'user.name=' + ident.name, '-c', 'user.email=' + ident.email,
            'commit', '-q', '-m', commit_message(p), '--', CONTAINERFILE, MIRROR_TEST,
            cwd=root)
        git('push', '-q', 'origin', 'HEAD:refs/heads/' + new_branch, cwd=root)
    path = _write_body(body(p, upstream.url, supersedes=number))
    try:
        url = gh('pr', 'create', '-R', repo, '--base', base, '--head', new_branch,
                 '--title', title(p.target), '--body-file', path).strip()
    finally:
        os.unlink(path)
    log('opened %s for %s' % (url, p.target))
    if old:
        # Check again right before closing: a maintainer may have pushed or
        # reviewed while the new bump was being opened. A residual window
        # between this check and the close remains (documented in the module
        # docstring); the next run's resume path holds the pair if it fails.
        if not _closable(root, gh, repo, base, old, ident):
            _hold(gh, repo, number, 'superseded:' + url,
                  'Superseded by %s, but this pull request gained human work while it '
                  'was being opened, so the workflow leaves it open.' % url, ident)
            log('#%s gained human work; left open beside %s' % (number, url))
            return p
        _close_superseded(root, gh, repo, old, {'url': url, 'target': p.target}, log)
        log('closed #%s as superseded' % number)
    return p


def bot_only(root, base, branch, sha, target, ident):
    """True when branch is at sha and sha is exactly the workflow's pin commit.

    That is: the one commit in base..sha, with a single parent already on
    base, authored and committed by the workflow, changing only the two pin
    sites, and pinning target. A maintainer's extra commit, a merge of the
    base branch, or any other change makes it human work.
    """
    git('fetch', '-q', 'origin', '+refs/heads/%s:refs/remotes/origin/%s' % (branch, branch),
        cwd=root)
    if git('rev-parse', 'origin/' + branch, cwd=root).stdout.strip() != sha:
        return False
    if git('rev-list', 'origin/%s..%s' % (base, sha), cwd=root).stdout.split() != [sha]:
        return False
    # base..sha being sha alone means its parents are all on base; one parent
    # rules out a merge (such as "Update branch").
    parents = git('rev-list', '--parents', '-n', '1', sha, cwd=root).stdout.split()[1:]
    if len(parents) != 1:
        return False
    emails = git('log', '-1', '--format=%ae %ce', sha, cwd=root).stdout.split()
    if emails != [ident.email, ident.email]:
        return False
    changed = git('diff', '--name-only', parents[0], sha, cwd=root).stdout.split()
    if sorted(changed) != sorted([CONTAINERFILE, MIRROR_TEST]):
        return False
    for name, pattern, _ in SITES:
        # The file must be its parent's with only the pin rewritten to target.
        before = git_blob(root, parents[0], name)
        after = git_blob(root, sha, name)
        if len(pattern.findall(before)) != 1:
            return False
        expected = pattern.sub(lambda m: m.group(1) + target + ''.join(m.groups()[2:]), before)
        if after != expected or expected == before:
            return False
    return True


def _people(out):
    """Logins of the "<type> <login>" lines whose actor is not a Bot."""
    people = []
    for line in out.splitlines():
        kind, _, login = line.strip().partition(' ')
        if line.strip() and kind != 'Bot':
            people.append(login or kind)
    return people


def human_work(gh, repo, number):
    """What people recorded on the pull request outside its commits: reviews,
    conversation comments ("please hold"), and edits of its body (checklist
    ticks, gate results). Bots, such as CodeRabbit editing in its summary or
    this workflow's own hold comments, do not count. An edit history longer
    than one page, or an editor GitHub no longer resolves, counts (fail
    closed)."""
    found = []
    for kind, path in (('review', 'pulls/%s/reviews' % number),
                       ('comment', 'issues/%s/comments' % number)):
        out = gh('api', '--paginate', 'repos/%s/%s?per_page=100' % (repo, path),
                 '--jq', ACTORS_JQ)
        found += ['%s by %s' % (kind, who) for who in _people(out)]
    owner, name = repo.split('/', 1)
    out = gh('api', 'graphql', '-f', 'query=' + EDITS_QUERY, '-F', 'owner=' + owner,
             '-F', 'name=' + name, '-F', 'number=%s' % number, '--jq', EDITS_JQ)
    lines = out.splitlines()
    if 'MORE' in lines:
        found.append('body edits beyond one page')
    editors = _people('\n'.join(line for line in lines if line != 'MORE'))
    found += ['body edit by %s' % who for who in editors]
    return found


def _closable(root, gh, repo, base, bump, ident):
    """The workflow may close a bump (and delete its branch) only when the
    branch is still exactly its own pin commit and no person reviewed,
    commented on or edited it; the small window between this check and the
    close is accepted."""
    return (bot_only(root, base, bump['ref'], bump['sha'], bump['target'], ident)
            and not human_work(gh, repo, bump['number']))


def _hold(gh, repo, number, key, text, ident):
    """Say once per key, on the pull request, why the workflow left it alone."""
    marker = '<!-- scc-pin-bump-hold: %s -->' % key
    said = gh('api', '--paginate', 'repos/%s/issues/%s/comments?per_page=100' % (repo, number),
              '--jq', '.[] | select(.user.login == "%s") | .body' % ident.login)
    if marker not in said:
        gh('pr', 'comment', str(number), '-R', repo, '--body', marker + '\n' + text)


def _close(root, gh, repo, bump, comment, log=print):
    """Close a bump, then delete its branch only if its tip, read again right
    after the close, is still the head that was checked; a branch that moved
    meanwhile (a maintainer's push) is kept."""
    gh('pr', 'close', str(bump['number']), '-R', repo, '--comment', comment)
    if remote_tip(root, bump['ref']) == bump['sha']:
        git('push', '-q', 'origin', '--delete', bump['ref'], cwd=root)
    else:
        log('%s moved after #%s was checked; branch kept' % (bump['ref'], bump['number']))


def _close_superseded(root, gh, repo, old, new, log=print):
    where = new.get('url') or '#%s' % new['number']
    _close(root, gh, repo, old,
           'Superseded by %s, which targets `%s`. The checklist and gate results '
           'recorded here applied to `%s` and must be redone there.'
           % (where, new['target'], old['target']), log)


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
    p_sync.add_argument('--app-slug', required=True,
                        help='slug of the GitHub App whose token the workflow uses')
    p_sync.add_argument('--branch', default=BRANCH,
                        help='prefix of the per-target bump branches')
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
                ident = app_identity(gh_cli, args.app_slug)
                sync(args.root, upstream, args.repo, args.base, ident, args.branch, sha)
    except Refusal as exc:
        print('scc_pin_bump: refused: %s' % exc, file=sys.stderr)
        return 1
    return 0


if __name__ == '__main__':
    sys.exit(main())
