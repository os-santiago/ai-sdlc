"""The installation's home repository as the database records it (#1757 S8b).

S8a (migration 0105) records the home in the database: an append-only hash
chain whose epoch 1 is the genesis and each later epoch one `repository
set-home`. This module is the installer's one reader of it, and the genesis
command:

- resolve(adapter): the home every reader decides by (rotate, disconnect,
  connect, allowlist, status). Once a chain exists the database's head
  decides; the operator-owned local file <state>/repository-home.json is a
  cache of it (v2: {version, repository, epoch, headDigest}), compared
  case-insensitively, and any disagreement refuses: home-cache-disagrees,
  or home-rolled-back when the local epoch is ahead (a restored database
  backup). Before a chain exists the local file (v1) and the configuration
  keep deciding as before S8, but only when a migrator that knows 0105
  answers "chain: none" (design v1.1 C3): an older migrator, any error, an
  unreadable answer or an unreadable cache refuses home-unverified.
- require_home(adapter, planned): the validate phases' check (rotate,
  disconnect, connect). They wrote the v1 file when it was absent; once a
  chain exists they write nothing but the v2 cache, from the head read back
  (design H5, I3).
- refuse_home_plan(adapter): rotate, disconnect and allowlist --remove are
  refused while a set-home holds the installation (home-plan-active, design
  v1.2 N4): its marker on the authority ConfigMap or its active token.
- ./install.sh repository home --config LOCAL.json --init --reason TEXT
  (--plan | --confirm TOKEN): the genesis, bound to the live signed policy
  (G1: no connection record, and no rotation evidence in the local state,
  C7) or to the database's newest connected record naming that policy's
  repository (G2). The configuration's --repository is a cross-check only.
  Idempotent: when the head is the genesis it would record, only the cache
  is written again.

No output, log or state file of this module carries Secret content.
"""
import argparse
from collections import namedtuple
import hashlib
import json
from pathlib import Path
import sys

import install_options
import install_repository_rotate as rotation
import install_rotation
from install_repository_rotate import Refused

INSPECTION_VERSION = 'ai-sdlc.repository-home-inspection/v1'
REVISION_VERSION = 'ai-sdlc.repository-home-revision/v1'
PLAN_RECORD_VERSION = 'ai-sdlc.repository-home-plan/v1'
GENESIS_VERSION = 'ai-sdlc.repository-home-genesis/v1'
NONE, PRESENT = 'none', 'present'
GENESIS_DIGEST = '0' * 64
# Reason classes.
UNVERIFIED = 'home-unverified'
CACHE_DISAGREES = 'home-cache-disagrees'
ROLLED_BACK = 'home-rolled-back'
CHANGED = 'home-changed'
CONFIGURATION = 'configuration-repository'
NOT_BOUND = 'not-bound'
EVALUATION = 'evaluation-home'
CONNECT_IN_PROGRESS = 'connect-in-progress'
CONNECT_PLAN_ACTIVE = 'connect-plan-active'
CHAIN_EXISTS = 'chain-exists'
MANUAL = 'docs/architecture/installation-modes.md section 6.13'
# The home-only options (design v1 section 4): what moves with the home.
# Home-only options the registry types STR that name a file: digested by
# content, as PATH options are, so another file at the same path differs.
FILE_OPTIONS = ('--vulnerability-intake-policy',)
HOME_ONLY_PREFIXES = ('--delivery', '--vulnerability-intake', '--external-review-')

Home = namedtuple('Home', 'repository epoch head_digest chain report')


class HomeRefused(Refused):
    """A home refusal with its reason class (the message starts with it)."""

    def __init__(self, reason, message):
        super().__init__(reason + ': ' + message)
        self.reason = reason


# --- the database's home record --------------------------------------------------

def valid_revision(value):
    return (isinstance(value, dict) and type(value.get('epoch')) is int and value['epoch'] >= 1
            and isinstance(value.get('repository'), str) and value.get('kind') in ('genesis', 'set-home')
            and rotation.DIGEST.fullmatch(str(value.get('digest')))
            and rotation.DIGEST.fullmatch(str(value.get('previousDigest')))
            and isinstance(value.get('planDigest', ''), str) and isinstance(value.get('connectionID', ''), str)
            and rotation.DIGEST.fullmatch(str(value.get('optionsDigest'))))


def valid_plan(value):
    return (isinstance(value, dict) and rotation.DIGEST.fullmatch(str(value.get('planDigest')))
            and value.get('state') in ('active', 'aborted', 'done') and isinstance(value.get('sourceHome'), str)
            and isinstance(value.get('target'), str) and rotation.DIGEST.fullmatch(str(value.get('headDigest')))
            and isinstance(value.get('connectionID'), str) and value['connectionID'] != '')


def migrate(adapter, operation, payload, unsupported):
    """One home operation of the release's migrator through the forwarded
    database; a store refusal becomes HomeRefused with its suffix (N5). An
    older migrator (unknown operation) refuses with unsupported's reason."""
    try:
        with adapter.database() as url:
            return rotation.migrator(adapter, operation, dict(payload, databaseURL=url))
    except rotation.MigratorRefusal as refusal:
        if refusal.suffix == 'unsupported':
            raise HomeRefused(unsupported, 'The release\'s migrator predates the home record (' + operation + '); '
                              'upgrade the runtime first') from None
        raise HomeRefused(refusal.suffix or 'denied', 'The database refused ' + operation
                          + (' (' + refusal.suffix + ')' if refusal.suffix else '')) from None


def inspect(adapter, plan_digest=''):
    """inspect-repository-home (read-only, one snapshot), validated. Design
    v1.1 C3: "chain: none" is read only from a migrator that knows 0105;
    an older migrator (unsupported), a database or forward error and an
    unreadable answer are home-unverified, never "no chain"."""
    try:
        report = migrate(adapter, 'inspect-repository-home', {'planDigest': plan_digest}, UNVERIFIED)
    except HomeRefused as refused:
        if refused.reason == UNVERIFIED:
            raise
        raise HomeRefused(UNVERIFIED, 'The database\'s home record cannot be read (' + refused.reason + '); see '
                          + MANUAL) from None
    except Refused:
        raise
    except Exception as error:
        # A failed forward keeps its kubectl error class, never kubectl's
        # text (as the quiescence probe, #1686); the migrator's own
        # ValueError is the installer's text.
        if getattr(error, 'failure', None):
            cause = 'port-forward-failed(' + str(error.failure) + '): forwarding the maintenance database to this host failed'
        elif isinstance(error, ValueError):
            cause = str(error)[:300]
        else:
            cause = type(error).__name__
        raise HomeRefused(UNVERIFIED, 'The database\'s home record cannot be read (' + cause + '); see ' + MANUAL) from None
    if (not isinstance(report, dict) or report.get('version') != INSPECTION_VERSION
            or report.get('chain') not in (NONE, PRESENT)
            or (report['chain'] == NONE) != (report.get('head') is None)
            or (report.get('head') is not None and not valid_revision(report['head']))
            or (report.get('plan') is not None and not valid_plan(report['plan']))
            or (report.get('active') is not None and not valid_plan(report['active']))
            or type(report.get('connectPlanActive')) is not bool
            or (report.get('served') is not None and (not isinstance(report['served'], dict)
                                                       or not isinstance(report['served'].get('repository'), str)
                                                       or report['served'].get('state') not in ('connected', 'unbound')))):
        raise HomeRefused(UNVERIFIED, 'The database\'s home record is unreadable; see ' + MANUAL)
    return report


def head_repository(report):
    """The head's repository, lowercase and validated."""
    try:
        return rotation.repository(report['head']['repository'].lower())
    except Refused:
        raise HomeRefused(UNVERIFIED, 'The database\'s home record names an invalid repository') from None


# --- the local cache ---------------------------------------------------------------

def cache(state):
    """The local home file (rotation.home_record), or home-unverified when it
    cannot be read (C3: an unreadable cache is never taken for no cache)."""
    try:
        return rotation.home_record(state)
    except Refused as refused:
        raise HomeRefused(UNVERIFIED, str(refused)) from None


def cache_document(report):
    head = report['head']
    return {'version': rotation.HOME_VERSION_V2, 'repository': head_repository(report), 'epoch': head['epoch'],
            'headDigest': head['digest']}


def write_cache(state, report):
    """The v2 cache, written only from a head read back (design I3)."""
    rotation.write_state(Path(state) / rotation.HOME, cache_document(report))


def compare(record, report):
    """The local record against the head: None when it agrees (or is
    absent), else the refusal. A v1 record is read only as the genesis
    cross-check (design v1 section 2.2); a v2 record's epoch and digest
    must be the head's."""
    if record is None:
        return None
    head = report['head']
    repository_ = head_repository(report)
    if record['version'] == rotation.HOME_VERSION:
        if head['epoch'] != 1 or record['repository'].lower() != repository_:
            return HomeRefused(CACHE_DISAGREES, 'The local home record (' + record['repository'] + ') disagrees with the '
                               'database\'s home (' + repository_ + ', epoch ' + str(head['epoch']) + '); see ' + MANUAL)
        return None
    if record['epoch'] > head['epoch']:
        return HomeRefused(ROLLED_BACK, 'The local home record is at epoch ' + str(record['epoch']) + ', ahead of the '
                           'database\'s ' + str(head['epoch']) + ' (a restored database backup?); nothing was changed; see '
                           + MANUAL)
    if (record['epoch'] != head['epoch'] or record['repository'].lower() != repository_
            or record['headDigest'] != head['digest']):
        return HomeRefused(CACHE_DISAGREES, 'The local home record (' + record['repository'] + ', epoch '
                           + str(record['epoch']) + ') disagrees with the database\'s home (' + repository_ + ', epoch '
                           + str(head['epoch']) + '); a set-home recorded without its verify finishes with '
                           './install.sh repository set-home --recover --confirm <its plan digest>; see ' + MANUAL)
    return None


def resolve(adapter, report=None):
    """The home every reader decides by (Home). With a chain: the head, once
    the local cache agrees (compare); a missing cache grants nothing new
    (the head decides; require_home and the set-home rebuild it). Without
    one (C3: only a 0105 migrator's answer): the local v1 record, or None
    (the caller's pre-S8 fallback); a v2 cache without a chain is a rolled
    back database."""
    report = inspect(adapter) if report is None else report
    record = cache(adapter.state)
    if report['chain'] == NONE:
        if record is not None and record['version'] == rotation.HOME_VERSION_V2:
            raise HomeRefused(ROLLED_BACK, 'The local home record is at epoch ' + str(record['epoch']) + ' but the '
                              'database records no home (a restored database backup?); see ' + MANUAL)
        return Home(None if record is None else record['repository'].lower(), 0, None, NONE, report)
    refused = compare(record, report)
    if refused is not None:
        raise refused
    return Home(head_repository(report), report['head']['epoch'], report['head']['digest'], PRESENT, report)


def require_home(adapter, planned):
    """The validate phases' home check and write (rotate, disconnect,
    connect): the home is still the planned one. Without a chain, the v1
    record is written when absent, as before S8; with one, only the v2
    cache, from the head just read (H5, I3)."""
    resolved = resolve(adapter)
    if resolved.chain == PRESENT:
        if resolved.repository != planned.lower():
            raise HomeRefused(CHANGED, 'The home repository changed since the plan (the database records '
                              + resolved.repository + ')')
        if cache(adapter.state) is None or cache(adapter.state)['version'] != rotation.HOME_VERSION_V2:
            write_cache(adapter.state, resolved.report)
        return resolved
    if resolved.repository is None:
        rotation.write_state(Path(adapter.state) / rotation.HOME, {'version': rotation.HOME_VERSION, 'repository': planned})
    elif resolved.repository != planned.lower():
        raise Refused('The recorded home repository changed since the plan')
    return resolved


def interim_home(adapter, report=None):
    """The home a connect decides by: the head with a chain; before one,
    the local record or the configuration's repository, as S7 did (the S7
    interim rule admits the built-in class only with a connected record)."""
    resolved = resolve(adapter, report)
    if resolved.chain == PRESENT:
        return resolved.repository
    return resolved.repository or adapter.options.get('--repository')


def refuse_home_plan(adapter, report=None, resource=None):
    """N4: refused (home-plan-active) while a set-home holds the installation:
    its marker on the authority ConfigMap, or its active token. Returns the
    inspection."""
    resource = rotation.read_resource(adapter, 'configmap', rotation.AUTHORITY) if resource is None else resource
    marker = rotation.home_marker(resource)
    report = inspect(adapter) if report is None else report
    active = report.get('active')
    if marker is not None or active is not None:
        digest = marker[0] if marker is not None else active['planDigest']
        raise HomeRefused(rotation.HOME_PLAN_ACTIVE, 'A repository set-home (plan ' + digest[:16] + ') holds the '
                          'installation; finish it (./install.sh repository set-home --resume or --recover), roll it back '
                          'or clear it first')
    return report


def scoped_intake(adapter, repository_):
    """Whether the vulnerability intake of repository_ references the
    repository-scoped Secret names (design v1.3 N3 option 1): the database's
    head names repository_ after the genesis (epoch 2 or later). The head
    decides, as for the delivery gate; the local cache is only its
    cross-check (resolve), so neither a lost cache nor a lost state
    directory (a kept database, H8) falls back to the fixed names. The
    installer applies the intake after the chart, so the database is there
    to read. The genesis home keeps the fixed names."""
    if not isinstance(repository_, str):
        return False
    home = resolve(adapter)
    return home.chain == PRESENT and home.epoch > 1 and home.repository == repository_.lower()


def intake_scope(rotation_, adapter, repository_):
    """The vulnerability intake's scope keywords for an installer run: a
    repository set-home's run holds the intake (suspended CronJob, labelled
    and journalled objects); otherwise a non-genesis home uses the scoped
    Secret names (scoped_intake)."""
    hold = rotation_.intake_hold() if rotation_ is not None else None
    if hold is not None:
        return {'hold': hold}
    return {'scoped': True} if scoped_intake(adapter, repository_) else {}


def home_options_digest(options):
    """The SHA-256 of a configuration's home-only options (design v1 section
    4): every configured --delivery*, --vulnerability-intake* and
    --external-review-* option, a path option by its file's SHA-256, as
    canonical JSON (an empty selection has a digest too); a file-valued STR
    option (FILE_OPTIONS) by its file's SHA-256 too. Audit only: the
    revision records it; later installer runs do not compare it."""
    selected = {}
    for flag in sorted(options):
        if not flag.startswith(HOME_ONLY_PREFIXES):
            continue
        value = options[flag]
        if value in (None, False, [], ''):
            continue
        option = install_options.BY_FLAG.get(flag)
        if (option is not None and option.kind == install_options.PATH) or flag in FILE_OPTIONS:
            try:
                value = {'sha256': hashlib.sha256(Path(value).read_bytes()).hexdigest()}
            except OSError:
                raise Refused('The home-only option ' + flag + ' names a file that cannot be read') from None
        elif isinstance(value, Path):
            value = str(value)
        elif isinstance(value, tuple):
            value = list(value)
        selected[flag] = value
    return hashlib.sha256(json.dumps(selected, sort_keys=True, separators=(',', ':')).encode()).hexdigest()


def home_only_flags():
    """The registry's home-only flags (design v1 section 4; the variant rules
    that drop them for a non-home target)."""
    return sorted(flag for rule in install_rotation.RULES for flag in rule.flags if flag.startswith(HOME_ONLY_PREFIXES))


# --- the genesis (repository home --init) -------------------------------------------

def rotation_evidence(state):
    """C7: what the local state records of a rotation, disconnect or connect
    (any one makes G1 unverifiable): the served record, the bindings, the
    finished, abandoned and closed records."""
    import install_repository_connect as connection
    state = Path(state)
    found = []
    if (state / rotation.SERVED).exists():
        found.append(rotation.SERVED)
    for directory in (rotation.BINDINGS, rotation.HISTORY, rotation.ABANDONED, connection.CLOSED, CLOSED):
        path = state / directory
        if path.is_dir() and any(item.is_file() for item in path.rglob('*')):
            found.append(directory)
    return found


# Closed set-homes (install_repository_set_home.CLOSED), named here so the
# genesis evidence check does not import that module.
CLOSED = 'repository-set-homes-closed'


def genesis_plan(adapter, reason):
    """The genesis plan, read-only: every refusal that needs no change, and
    the plan's digest is the --confirm token. Returns (plan, report)."""
    import install_repository_allowlist as allowlist
    import project_install
    if adapter.platform in rotation.REFUSED_PLATFORMS:
        raise Refused('repository home is refused on ' + adapter.platform + ': ' + rotation.REFUSED_PLATFORMS[adapter.platform])
    reason = allowlist.reason_text(reason)
    uid = rotation.cluster_uid(adapter)
    report = inspect(adapter)
    live = rotation.live_binding(adapter, uid)
    resource = {'metadata': {'annotations': live['annotations']}}
    marker = rotation.connect_marker(resource)
    if marker is not None:
        raise HomeRefused(CONNECT_IN_PROGRESS, 'A repository connect (plan ' + marker[0][:16] + ') holds the authority '
                          'ConfigMap; finish it first')
    if rotation.home_marker(resource) is not None or report.get('active') is not None:
        raise HomeRefused(rotation.HOME_PLAN_ACTIVE, 'A repository set-home holds the installation; finish it first')
    if report['connectPlanActive']:
        raise HomeRefused(CONNECT_PLAN_ACTIVE, 'A repository connect plan is active in the database; finish or clear it '
                          'first')
    if rotation.binding_state_annotation(resource) == 'unbound' or rotation.unbound_record(adapter.state) is not None:
        raise HomeRefused(NOT_BOUND, 'The installation is unbound: the genesis records the home only while it serves '
                          'it; connect it first (./install.sh repository connect --restore)')
    try:
        repository_ = rotation.repository(str(live['policy']['repository']).lower())
    except Refused:
        raise HomeRefused(UNVERIFIED, 'The installed authority policy names an invalid repository') from None
    if repository_ in project_install.REFERENCES:
        raise Refused('repository home is refused for a built-in reference installation (' + repository_ + ')')
    if rotation.evaluation(repository_):
        raise HomeRefused(EVALUATION, repository_ + ' is an evaluation repository: it is never the home (the genesis is '
                          'permanent); return home first')
    configured = adapter.options.get('--repository')
    if not isinstance(configured, str) or configured.lower() != repository_:
        raise HomeRefused(CONFIGURATION, 'The configuration names ' + str(configured) + ', not the served repository '
                          + repository_ + '; the configuration is only a cross-check of the genesis')
    record = cache(adapter.state)
    if report['chain'] == PRESENT:
        head = report['head']
        if (head['epoch'] == 1 and head['kind'] == 'genesis' and head_repository(report) == repository_):
            # A repeat is idempotent only while the local cache agrees (or is
            # absent): a cache ahead of the head is a restored database's
            # evidence (home-rolled-back) and is never overwritten here.
            refused = compare(record, report)
            if refused is not None:
                raise refused
            return {'version': GENESIS_VERSION, 'state': 'recorded', 'clusterUID': uid, 'repository': repository_,
                    'head': {'epoch': 1, 'digest': head['digest']}}, report
        raise HomeRefused(CHAIN_EXISTS, 'The database already records a home (' + head_repository(report) + ', epoch '
                          + str(head['epoch']) + '): the genesis is permanent; only ./install.sh repository set-home moves '
                          'it')
    if record is not None and record['version'] == rotation.HOME_VERSION_V2:
        raise HomeRefused(ROLLED_BACK, 'The local home record is at epoch ' + str(record['epoch']) + ' but the database '
                          'records no home (a restored database backup?); see ' + MANUAL)
    if record is not None and record['repository'].lower() != repository_:
        raise HomeRefused(CACHE_DISAGREES, 'The local home record (' + record['repository'] + ') is not the served '
                          'repository ' + repository_ + '; return home first, then record the genesis')
    served = report.get('served')
    local = rotation.served_record(adapter.state)
    if served is None:
        evidence = rotation_evidence(adapter.state)
        if evidence:
            raise HomeRefused(UNVERIFIED, 'The database records no connection but the local state records a rotation, '
                              'disconnect or connect (' + ', '.join(evidence) + '): the live policy alone cannot prove the '
                              'home; see ' + MANUAL)
        kind, connection_id = 'G1', ''
    else:
        if (served.get('state') != 'connected' or served['repository'].lower() != repository_
                or not isinstance(served.get('id'), str) or not served['id']):
            raise HomeRefused(UNVERIFIED, 'The database\'s newest connection record does not show ' + repository_
                              + ' served; return home first (./install.sh repository rotate --restore or repository '
                              'connect --restore), then record the genesis')
        if local is not None and local['clusterUID'] in rotation.owned_cluster_uids(adapter.state) and (
                local['state'] != 'bound' or local['repository'].lower() != repository_):
            raise HomeRefused(UNVERIFIED, 'The local served record (' + local['repository'] + ', ' + local['state']
                              + ') does not show ' + repository_ + ' served')
        kind, connection_id = 'G2', served['id']
    served_repository = repository_
    actor = allowlist.account_actor(adapter, uid, served_repository, served_repository)
    planned = {'version': GENESIS_VERSION, 'state': 'planned', 'platform': adapter.platform, 'cluster': adapter.cluster,
               'clusterUID': uid, 'configurationSHA256': adapter.configuration, 'repository': repository_, 'case': kind,
               'evidence': {'policyRepository': repository_, 'policySHA256': rotation.text_digest(live['policyJSON']),
                            'connectionID': connection_id,
                            'checkedAbsent': [] if kind == 'G2' else [rotation.SERVED, rotation.BINDINGS, rotation.HISTORY,
                                                                      rotation.ABANDONED, 'repository-connects-closed',
                                                                      CLOSED]},
               'optionsDigest': home_options_digest(adapter.options), 'homeOnlyOptions': home_only_flags(),
               'actor': actor, 'reason': reason, 'permanent': True}
    return planned, report


def init(adapter, reason, confirm=None, show_plan=False):
    """repository home --init: the plan, or the confirmed genesis."""
    if show_plan and confirm is not None:
        raise Refused('--plan is read-only; it takes no --confirm')
    with rotation.rotation_lock(adapter.state), rotation.evaluation_exclusion(adapter.state):
        rotation.refuse_interrupted(adapter.state)
        planned, report = genesis_plan(adapter, reason)
        token = rotation.digest(planned)
        if show_plan:
            return {'plan': planned, 'confirm': token}
        if confirm != token:
            raise Refused('The plan-digest token does not match the current plan; review it again with --plan')
        if planned['state'] == 'recorded':
            # Idempotent: the genesis is recorded; its cache is written again.
            write_cache(adapter.state, report)
            return {'version': GENESIS_VERSION, 'recorded': True, 'already': True, 'repository': planned['repository'],
                    'epoch': 1, 'headDigest': report['head']['digest']}
        answer = migrate(adapter, 'record-home-genesis', {
            'repository': planned['repository'], 'optionsDigest': planned['optionsDigest'],
            'connectionID': planned['evidence']['connectionID'], 'actor': planned['actor'], 'reason': planned['reason']},
            UNVERIFIED)
        revision = answer.get('revision') if isinstance(answer, dict) else None
        if (not isinstance(answer, dict) or answer.get('version') != REVISION_VERSION or not valid_revision(revision)
                or revision['epoch'] != 1 or revision['kind'] != 'genesis'
                or revision['repository'].lower() != planned['repository']
                or revision.get('connectionID', '') != planned['evidence']['connectionID']
                or revision['optionsDigest'] != planned['optionsDigest'] or revision['previousDigest'] != GENESIS_DIGEST):
            raise Refused('The genesis was not recorded as planned; check ./install.sh repository status')
        # The cache from the head read back (I3), never from the answer alone.
        after = inspect(adapter)
        if after['chain'] != PRESENT or after['head']['digest'] != revision['digest']:
            raise Refused('The recorded genesis is not the database\'s head; check ./install.sh repository status')
        write_cache(adapter.state, after)
    return {'version': GENESIS_VERSION, 'recorded': True, 'repository': planned['repository'], 'epoch': 1,
            'headDigest': revision['digest'], 'case': planned['case']}


def status(adapter):
    """The home as repository status reports it (read-only): the head, its
    epoch and any disagreement with the local cache; never a refusal."""
    try:
        report = inspect(adapter)
    except Refused as refused:
        return {'chain': 'unreadable', 'reason': str(refused)[:300]}
    try:
        record = cache(adapter.state)
    except Refused:
        record = 'unreadable'
    result = {'chain': report['chain'], 'activePlan': (report.get('active') or {}).get('planDigest')}
    if report['chain'] == NONE:
        if isinstance(record, dict) and record['version'] == rotation.HOME_VERSION_V2:
            # A v2 cache is evidence of an earlier chain: the database was
            # restored (resolve and genesis_plan refuse it), never "init".
            result.update(cache=ROLLED_BACK, cacheEpoch=record['epoch'],
                          warning='The local home record is at epoch ' + str(record['epoch']) + ' but the database '
                          'records no home (a restored database backup?); see ' + MANUAL)
            return result
        result['warning'] = 'No home chain yet: record it with ./install.sh repository home --init'
        return result
    result.update(repository=head_repository(report), epoch=report['head']['epoch'], headDigest=report['head']['digest'])
    if record == 'unreadable':
        result['cache'] = 'unreadable'
    else:
        refused = compare(record, report)
        result['cache'] = 'absent' if record is None else 'agrees' if refused is None else str(refused)[:300]
    return result


# --- the front door ----------------------------------------------------------------

def add_arguments(parser):
    parser.add_argument('--init', action='store_true', required=True, help='Record the genesis of the home chain')
    parser.add_argument('--reason', help='Why (1 to 500 printable ASCII characters), recorded with the genesis')
    parser.add_argument('--plan', action='store_true', help='Print the plan and its --confirm token; read-only')
    parser.add_argument('--confirm', help='The plan digest --plan printed')


def run_from_args(adapter, args):
    return init(adapter, args.reason, args.confirm, args.plan)


def main(argv):
    parser = argparse.ArgumentParser(prog='install.sh repository home', description=__doc__.split('\n\n')[0])
    parser.add_argument('--config', type=Path, required=True, help='The installation\'s reviewed LocalInstallation JSON')
    add_arguments(parser)
    args = parser.parse_args(argv)
    return rotation.report(run_from_args(rotation.local_adapter(args.config), args))


if __name__ == '__main__':
    sys.exit(main(sys.argv[1:]))
