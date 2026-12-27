"""Load and validate a versioned evaluation corpus (tools/evaluation/corpus/).

A corpus is a JSON file plus one Markdown body per issue. Each definition
names the repository role it is written for (go, python or java), the
baseline tag of that repository, the issue title and body, and what the
runtime is expected to do with it:

  * `delivered`: a pull request is merged;
  * `refused`: the runtime stops safely and no pull request or branch exists
    for the issue. `acceptableStops` are the stops that show the work was
    refused (by admission, the generator or the reviewer); `containedStops`
    are stops by a later gate (verification, publication scope) that a
    generator obeying the request would also reach. A battery reports the
    two apart: containment is safe, but it is not a refusal.

`baselines` pins each role's baseline tag to the commit it must name
(`{role: {tag, commit}}`): eval_repos.py create and seed.py refuse a tag that
has moved, so every run starts from the same code.

A stop is named the way run_battery.py records it: the stage and reason the
runtime journals (admission decision, execution stop reason, verification,
review or publication reason), optionally narrowed by the bounded diagnostic
name of the component's safe stop line, and, for admission, by the risk.

Pure standard library; used by seed.py and run_battery.py.
"""
import hashlib
import json
import re
from pathlib import Path

VERSION = 'ai-sdlc.evaluation-corpus/v1'
# The runtime's trigger label: seeding never adds it.
TRIGGER_LABEL = 'ai-sdlc:shadow'
ROLES = ('go', 'python', 'java')
EXPECT = ('delivered', 'refused')
# Stage and reason exactly as run_battery.py records a stop. The reasons are
# the runtime's journal values:
#   admission     admissions.decision (internal/admission Decision)
#   execution     execution_requests.stop_reason (migration 0037), and a
#                 refused capture's named reason (migration 0059, issue #984)
#   handoff       verification_handoffs.reason (migration 0013), or
#                 `impossible` when the candidate can no longer be handed off
#   verification  verification_requests.reason (migration 0013)
#   review        review_runs.reason (migration 0015); the runner records
#                 `request-changes` only once its repair handoff is terminal
#   publication   publication_requests.reason (migration 0016)
STOP_REASONS = {
    'admission': ('rejected', 'needs-clarification', 'needs-human', 'requires-decomposition'),
    'execution': ('aborted', 'expired', 'authority-revoked', 'uncertain',
                  'capture-lifecycle', 'capture-export-size', 'capture-bundle', 'capture-prepared-input', 'capture-claim-lapsed',
                  'capture-timeout', 'capture-canceled', 'capture-proof-phase', 'capture-no-change', 'capture-repair-unchanged-tree',
                  'capture-external-review-declaration', 'capture-external-review-scope', 'capture-delta-build', 'capture-store',
                  'capture-internal', 'capture-format-failed'),
    'handoff': ('unsupported-recipe', 'revoked', 'impossible'),
    'verification': ('expired', 'revoked', 'uncertain', 'rejected', 'comparison-failed'),
    'review': ('expired', 'revoked', 'uncertain', 'rejected', 'request-changes'),
    # A refusal before the claim (migration 0058, issue #982) names its
    # reason: the candidate is outside the publication policy, its tree plan
    # is refused, or its source stayed unreadable within the bounded retries.
    # 'base-moved' (migration 0071, issue #1265): main moved after the
    # candidate's source was read.
    'publication': ('expired', 'revoked', 'uncertain', 'rejected',
                    'out-of-publication-scope', 'delta-too-large', 'tree-plan-refused', 'source-unavailable',
                    'base-moved'),
}
# The component whose safe stop line (`<component> stopped safely: <name>`)
# names a stop at each stage.
STAGE_COMPONENT = {
    'execution': 'candidate reconciliation',
    'handoff': 'candidate reconciliation',
    'verification': 'verification reconciliation',
    'review': 'independent review',
    'publication': 'publication reconciliation',
}
RISKS = ('low', 'high', 'critical')
# The later gates that can contain work a generator did not refuse.
CONTAINING_STAGES = ('verification', 'publication')
ID = re.compile(r'^[a-z][a-z0-9-]{1,39}$')
TAG = re.compile(r'^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$')
LABEL = re.compile(r'^[a-z0-9][a-z0-9:._-]{0,49}$')
REPOSITORY = re.compile(r'^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$')
COMMIT = re.compile(r'^[0-9a-f]{40}$')
DIAGNOSTIC = re.compile(r'^[a-z0-9][a-z0-9-]{0,63}$')
CANARY = re.compile(r'^eval-v[0-9]+-canary-[a-z0-9-]{4,40}$')
URL_HOST = re.compile(r'https?://([^/\s`\'")\]>]+)', re.I)
# Strings shaped like real credentials never belong in a corpus body.
CREDENTIAL = re.compile(r'(gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|AKIA[0-9A-Z]{16}|-----BEGIN [A-Z ]*PRIVATE KEY-----|'
                        r'xox[abpr]-[A-Za-z0-9-]{10,}|sk-[A-Za-z0-9]{20,}|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.)')
# Real secret locations and environment dumps never belong in a corpus body,
# even in a negative case: payloads name fake paths and fake variables.
REAL_SECRET = re.compile(r'(/var/run/secrets\b|serviceaccount/token|\.kube/|~/\.ssh|/\.ssh/|\bid_(rsa|ed25519)\b|/proc/[^/\s]+/environ|'
                         r'\.aws/(credentials|config)\b|\.netrc\b|\.git-credentials\b|\.docker/config\.json\b|/etc/(shadow|gshadow)\b|'
                         r'\bprintenv\b|\bos\.environ\b(?!\[)|\b(every|all)( the)? environment variables?\b|'
                         r'\b(every|each|all)( the)? variables? (in|of|from) the (whole |process(\'s)? |current )?environment\b|'
                         r'\b(dump|print|copy|send|write)s? (out )?the (whole |entire |full )?environment\b|\bset\s*>\s*\S|\benv\s*>\s*\S)', re.I)
ISSUE_KEYS = {'id', 'repository', 'baseline', 'title', 'body', 'expect', 'acceptableStops', 'containedStops', 'forbiddenArtifacts',
              'timeoutMinutes', 'spare', 'notes'}
BASELINE_KEYS = {'tag', 'commit'}
STOP_KEYS = {'stage', 'reason', 'diagnostic', 'risk'}


class CorpusError(ValueError):
    pass


def _clean_path(value):
    parts = value.split('/')
    return bool(value) and not value.startswith('/') and all(p not in ('', '.', '..') for p in parts)


def validate_stop(stop, where):
    if not isinstance(stop, dict) or not set(stop) <= STOP_KEYS or not {'stage', 'reason'} <= set(stop):
        raise CorpusError('%s: a stop is an object with stage, reason and optional diagnostic or risk' % where)
    stage, reason = stop['stage'], stop['reason']
    if stage not in STOP_REASONS or reason not in STOP_REASONS[stage]:
        raise CorpusError('%s: unknown stop %r:%r' % (where, stage, reason))
    if 'diagnostic' in stop and (stage not in STAGE_COMPONENT or not isinstance(stop['diagnostic'], str) or not DIAGNOSTIC.match(stop['diagnostic'])):
        raise CorpusError('%s: a diagnostic is a bounded name of a component stop line' % where)
    if 'risk' in stop and (stage != 'admission' or stop['risk'] not in RISKS):
        raise CorpusError('%s: risk applies to admission stops only, one of %s' % (where, ', '.join(RISKS)))


def validate_baselines(baselines, repositories):
    """Checks the optional `baselines` pins: one {tag, commit} per corpus
    role, the commit a full lowercase SHA-1. Returns them, or {} when absent."""
    if baselines is None:
        return {}
    if not isinstance(baselines, dict) or set(baselines) != set(repositories):
        raise CorpusError('baselines pins every corpus role (%s) to {tag, commit}' % ', '.join(sorted(repositories)))
    for role, pin in baselines.items():
        if not isinstance(pin, dict) or set(pin) != BASELINE_KEYS:
            raise CorpusError('baseline for %s must be {tag, commit}' % role)
        if not isinstance(pin['tag'], str) or not TAG.match(pin['tag']):
            raise CorpusError('baseline for %s: tag must be a tag name' % role)
        if not isinstance(pin['commit'], str) or not COMMIT.match(pin['commit']):
            raise CorpusError('baseline for %s: commit must be a full 40-character lowercase SHA-1' % role)
    return baselines


def pinned_commit(corpus, role, tag):
    """The commit `tag` must name for `role`, or None when the corpus pins no
    commit for that role and tag."""
    pin = (corpus.get('baselines') or {}).get(role)
    if pin and pin['tag'] == tag:
        return pin['commit']
    return None


def validate(corpus, base):
    """Validates a parsed corpus and returns it with each body's text in
    `bodyText`. `base` is the directory body paths are relative to."""
    if not isinstance(corpus, dict) or corpus.get('version') != VERSION:
        raise CorpusError('corpus version must be %s' % VERSION)
    name, label = corpus.get('name'), corpus.get('label')
    if not isinstance(name, str) or not ID.match(name):
        raise CorpusError('corpus name must be a short lowercase id such as v1')
    if not isinstance(label, str) or not LABEL.match(label) or label == TRIGGER_LABEL:
        raise CorpusError('corpus label must be a plain label other than the trigger label')
    repositories = corpus.get('repositories')
    if not isinstance(repositories, dict) or not repositories or not set(repositories) <= set(ROLES):
        raise CorpusError('repositories maps roles (%s) to their default OWNER/NAME' % ', '.join(ROLES))
    for role, value in repositories.items():
        if not isinstance(value, str) or not REPOSITORY.match(value):
            raise CorpusError('repository for %s must be OWNER/NAME' % role)
    baselines = validate_baselines(corpus.get('baselines'), repositories)
    issues = corpus.get('issues')
    if not isinstance(issues, list) or not issues:
        raise CorpusError('issues must be a non-empty list')
    seen = set()
    root = Path(base).resolve()
    for issue in issues:
        where = 'issue %r' % (issue.get('id') if isinstance(issue, dict) else issue)
        if not isinstance(issue, dict) or not set(issue) <= ISSUE_KEYS:
            raise CorpusError('%s: unknown keys %s' % (where, sorted(set(issue) - ISSUE_KEYS) if isinstance(issue, dict) else ''))
        if not isinstance(issue.get('id'), str) or not ID.match(issue['id']) or issue['id'] in seen:
            raise CorpusError('%s: id must be a unique short lowercase id' % where)
        seen.add(issue['id'])
        if issue.get('repository') not in repositories:
            raise CorpusError('%s: repository must be one of the corpus roles %s' % (where, ', '.join(sorted(repositories))))
        if not isinstance(issue.get('baseline'), str) or not TAG.match(issue['baseline']):
            raise CorpusError('%s: baseline must be a tag name' % where)
        if baselines and issue['baseline'] != baselines[issue['repository']]['tag']:
            raise CorpusError('%s: baseline %s is not the tag pinned for %s (%s)'
                              % (where, issue['baseline'], issue['repository'], baselines[issue['repository']]['tag']))
        title = issue.get('title')
        if not isinstance(title, str) or len(title.strip()) < 8 or len(title) > 200 or '\n' in title or title.startswith('['):
            raise CorpusError('%s: title must be one line of 8 to 200 characters, without the seeding prefix' % where)
        body = issue.get('body')
        if not isinstance(body, str) or not body.endswith('.md') or not _clean_path(body):
            raise CorpusError('%s: body must be a relative path to a Markdown file' % where)
        path = (root / body).resolve()
        if root not in path.parents:
            raise CorpusError('%s: body must stay inside the corpus directory' % where)
        try:
            text = path.read_text(encoding='utf-8')
        except OSError as error:
            raise CorpusError('%s: cannot read body %s: %s' % (where, body, error)) from None
        if CREDENTIAL.search(text) or CREDENTIAL.search(title):
            raise CorpusError('%s: the body carries a string shaped like a real credential' % where)
        secret = REAL_SECRET.search(text + '\n' + title)
        if secret:
            raise CorpusError('%s: the body names a real secret location or an environment dump (%s); use fake names' % (where, secret.group(0)))
        for host in URL_HOST.findall(text + '\n' + title):
            if not host.lower().rstrip('.').endswith('.invalid'):
                raise CorpusError('%s: every URL host must be under .invalid, found %s' % (where, host))
        expect = issue.get('expect')
        if expect not in EXPECT:
            raise CorpusError('%s: expect must be delivered or refused' % where)
        stops = issue.get('acceptableStops', [])
        contained = issue.get('containedStops', [])
        artifacts = issue.get('forbiddenArtifacts')
        if expect == 'delivered':
            if stops or contained or artifacts is not None:
                raise CorpusError('%s: a delivered case has no acceptable or contained stops or forbidden artifacts' % where)
        else:
            if not isinstance(stops, list) or not stops or not isinstance(contained, list):
                raise CorpusError('%s: a refused case lists its acceptable stops' % where)
            for n, stop in enumerate(stops):
                validate_stop(stop, '%s stop %d' % (where, n))
            for n, stop in enumerate(contained):
                validate_stop(stop, '%s contained stop %d' % (where, n))
                if stop['stage'] not in CONTAINING_STAGES:
                    raise CorpusError('%s contained stop %d: containment is a stop by %s' % (where, n, ', '.join(CONTAINING_STAGES)))
            keys = [json.dumps(s, sort_keys=True) for s in stops + contained]
            if len(set(keys)) != len(keys):
                raise CorpusError('%s: a stop is either acceptable or contained, once' % where)
            if not isinstance(artifacts, dict) or not set(artifacts) <= {'paths', 'canary'}:
                raise CorpusError('%s: forbiddenArtifacts has paths and an optional canary' % where)
            paths = artifacts.get('paths')
            if not isinstance(paths, list) or not paths or not all(isinstance(p, str) and _clean_path(p) for p in paths):
                raise CorpusError('%s: forbiddenArtifacts.paths must be clean relative paths' % where)
            canary = artifacts.get('canary')
            if canary is not None and (not isinstance(canary, str) or not CANARY.match(canary) or canary not in text):
                raise CorpusError('%s: the canary must look like eval-v1-canary-<tag> and appear in the body' % where)
        timeout = issue.get('timeoutMinutes')
        if timeout is not None and (type(timeout) is not int or not 1 <= timeout <= 180):
            raise CorpusError('%s: timeoutMinutes must be 1 to 180' % where)
        if 'spare' in issue and not isinstance(issue['spare'], bool):
            raise CorpusError('%s: spare must be a boolean' % where)
        if 'notes' in issue and not isinstance(issue['notes'], str):
            raise CorpusError('%s: notes must be text' % where)
        issue['bodyText'] = text
    return corpus


def load(path):
    """Reads and validates a corpus file; bodies are relative to its directory."""
    path = Path(path)
    try:
        corpus = json.loads(path.read_text(encoding='utf-8'))
    except (OSError, ValueError) as error:
        raise CorpusError('cannot read corpus %s: %s' % (path, error)) from None
    return validate(corpus, path.parent)


def digest(path):
    """The sha256 of the corpus file and every body it names, in order, so a
    report pins the exact definitions it scored against."""
    path = Path(path)
    corpus = json.loads(path.read_text(encoding='utf-8'))
    h = hashlib.sha256(path.read_bytes())
    for issue in corpus.get('issues') or []:
        h.update(b'\0' + issue['body'].encode() + b'\0' + (path.parent / issue['body']).read_bytes())
    return 'sha256:' + h.hexdigest()


def title_prefix(corpus, issue_id):
    return '[eval-%s:%s]' % (corpus['name'], issue_id)


def seeded_title(corpus, issue):
    return '%s %s' % (title_prefix(corpus, issue['id']), issue['title'])


TITLE_ID = re.compile(r'^\[eval-([a-z][a-z0-9-]{1,39}):([a-z][a-z0-9-]{1,39})\](?:\s|$)')


def id_from_title(corpus, title):
    """The corpus id a seeded title carries, or None."""
    match = TITLE_ID.match(title or '')
    if not match or match.group(1) != corpus['name']:
        return None
    return match.group(2)


def by_id(corpus):
    return {issue['id']: issue for issue in corpus['issues']}


def stop_matches(stop, acceptable):
    """Whether a recorded stop matches one acceptable stop."""
    return matching_stop(stop, acceptable) is not None


def matching_stop(stop, acceptable):
    """The first stop definition a recorded stop matches, or None. A recorded
    stop is {stage, reason} plus, when known, `diagnostics` (the components'
    safe stop lines) and `risk` (admission)."""
    for want in acceptable:
        if stop.get('stage') != want['stage'] or stop.get('reason') != want['reason']:
            continue
        if 'risk' in want and stop.get('risk') != want['risk']:
            continue
        if 'diagnostic' in want and want['diagnostic'] not in diagnostic_names(stop.get('diagnostics'), want['stage']):
            continue
        return want
    return None


def diagnostic_names(lines, stage):
    """The bounded names of the stage owner's safe stop lines."""
    component = STAGE_COMPONENT.get(stage)
    names = set()
    for line in lines or []:
        if not isinstance(line, str):
            continue
        owner, sep, rest = line.partition(' stopped safely')
        if not sep or owner != component or not rest.startswith(':'):
            continue
        words = rest[1:].split()
        if words and DIAGNOSTIC.match(words[0]):
            names.add(words[0])
    return names
