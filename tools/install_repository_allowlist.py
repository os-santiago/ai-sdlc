"""The operator repository allowlist (issue #1757, stage S2).

``./install.sh repository allowlist`` changes which repositories, beyond the
built-in default (the recorded home repository and the home owner's
``ai-sdlc-eval-*`` repositories), ``repository rotate`` may point an
installation at. The allowlist lives in the installation database as an
append-only hash chain (migration 0098, ``repository_allowlist_revisions``):
each change is one recorded, attributed revision of the whole document,
written only by the maintenance identity through the release's migrator.

- ``--add OWNER/NAME --project-manifest FILE [--grant-delivery]``: an exact
  repository (never a reference installation, never a wildcard), pinned to
  the SHA-256 of its project manifest as loaded (unfilled). The installed
  GitHub credentials' account must have write access to it, and the ambient
  gh CLI must be that account (the revision's actor is ``gh:<login>``).
  ``--grant-delivery`` records a delivery grant (the environment and the
  digest of the installation's delivery options); nothing uses it before
  stage S3.
- ``--remove OWNER/NAME``: never the repository the installation serves.
- ``--show``: the recorded allowlist, read-only.

``--plan`` prints the change, read-only and deterministic for the same inputs
and recorded head; ``--confirm`` must carry its digest. The change is one
``record-repository-allowlist`` call, compared and swapped on the head digest
the plan read. It holds the rotation lock and is refused while a rotation is
interrupted.

This module is the shared base for every install mode: the local front door
is ``main`` (below) and the OpenShift one ``openshift_up.repository_rotate``.
No output or state carries Secret content.
"""
import argparse
import json
from pathlib import Path
import re
import sys
import time

import install_repository_rotate as rotation
import install_rotation
import project_install

PLAN_VERSION = 'ai-sdlc.repository-allowlist-plan/v1'
REPORT_VERSION = 'ai-sdlc.repository-allowlist-change/v1'
SHOW_VERSION = 'ai-sdlc.repository-allowlist-show/v1'
# GitHub's login grammar: the actor is gh:<login> (the store's actor check).
LOGIN = re.compile(r'[A-Za-z0-9][A-Za-z0-9-]{0,38}')
REASON = re.compile(r'[ -~]{1,500}')
# A record refused without a reason class (the maintenance lock was busy,
# a transient failure) is retried after the head is read again, this often.
RECORD_ATTEMPTS = 3
RECORD_RETRY_SECONDS = 2


def reason_text(value):
    if not isinstance(value, str) or not REASON.fullmatch(value):
        raise rotation.Refused('--reason must be 1 to 500 printable ASCII characters')
    return value


def built_in_rule(home):
    return {'home': home, 'evaluation': home.split('/')[0] + '/' + rotation.EVAL_PREFIX + '*'}


def delivery_options_digest(options):
    """The SHA-256 of the installation's delivery options
    (install_rotation.delivery_options_digest, the one the rotation compares
    with the grant), refused when delivery is off or an option's file cannot
    be read."""
    try:
        value = install_rotation.delivery_options_digest(options)
    except ValueError as error:
        raise rotation.Refused(str(error)) from None
    if value is None:
        raise rotation.Refused('--grant-delivery needs delivery enabled in the installation\'s configuration')
    return value


def account_actor(adapter, uid, target, served):
    """gh:<login> of the installed credentials' account, once it is checked
    to have write access to target (github_client.inspect, with the stored
    token) and the ambient gh CLI is the same account
    (rotation.check_account). An installation without credentials cannot
    vouch for the target."""
    try:
        account = rotation.check_account(adapter, uid, target, served)
    except rotation.Refused:
        raise
    except ValueError:  # github_client's refusal: no write access, or another account
        raise rotation.Refused('The installed GitHub credentials\' account has no write access to ' + target
                               + '; it cannot be allowlisted with them') from None
    if account['actorID'] is None:
        raise rotation.Refused('The installation has no GitHub credentials to check write access to ' + target
                               + ' with; install them first')
    if not isinstance(account['actorLogin'], str) or not LOGIN.fullmatch(account['actorLogin']):
        raise rotation.Refused('The GitHub account login cannot be recorded as the allowlist actor')
    return 'gh:' + account['actorLogin']


def current(adapter, uid):
    """The recorded allowlist (rotation.read_allowlist); a migrator that
    predates it is refused here: there is nothing to change."""
    try:
        return rotation.read_allowlist(adapter, uid)
    except rotation.AllowlistUnsupported:
        raise rotation.AllowlistRefused(rotation.ALLOWLIST_UNREADABLE, 'The release\'s migrator predates the '
                                        'repository allowlist; upgrade the runtime first') from None


def entries_of(allowlist):
    return [dict(entry) for entry in ((allowlist['document'] or {}).get('entries') or [])]


def plan(adapter, action, target=None, manifest_path=None, grant_delivery=False, reason=None):
    """The allowlist change, read-only: every refusal that needs no change is
    made here, and the plan's digest is the --confirm token."""
    if action not in ('add', 'remove'):
        raise rotation.Refused('Unsupported allowlist action')
    if action == 'remove' and (manifest_path is not None or grant_delivery):
        raise rotation.Refused('--remove takes no --project-manifest and no --grant-delivery')
    if action == 'add' and manifest_path is None:
        raise rotation.Refused('--add needs --project-manifest: the repository\'s reviewed project manifest')
    reason = reason_text(reason)
    target = rotation.repository(target)
    uid = rotation.cluster_uid(adapter)
    live = rotation.live_binding(adapter, uid)
    served = rotation.repository(live['policy']['repository'])
    home = rotation.home_of(adapter, served)
    allowlist = current(adapter, uid)
    entries = entries_of(allowlist)
    found = next((entry for entry in entries if entry['repository'].lower() == target), None)
    if action == 'add':
        if target in project_install.REFERENCES:
            raise rotation.Refused(target + ' is a built-in reference installation; it is never allowlisted')
        if rotation.built_in(target, home):
            raise rotation.Refused(target + ' is already allowed by the built-in default (' + home + ' and '
                                   + built_in_rule(home)['evaluation'] + ')')
        try:
            manifest = project_install.load(manifest_path, target)
        except ValueError as error:
            raise rotation.Refused(str(error)) from None
        if grant_delivery and not project_install.has_delivery(manifest):
            raise rotation.Refused('--grant-delivery needs a delivery section in the project manifest of ' + target)
        entry = {'delivery': ({'environment': live['policy'].get('environment'),
                               'optionsSHA256': delivery_options_digest(adapter.options)} if grant_delivery else None),
                 'manifestSHA256': rotation.manifest_digest(manifest), 'repository': target}
        if entry['delivery'] is not None and not rotation.ALLOWLIST_ENVIRONMENT.fullmatch(str(entry['delivery']['environment'])):
            raise rotation.Refused('The installed environment cannot be recorded in a delivery grant')
        if found == entry:
            raise rotation.Refused(target + ' is already allowlisted with this manifest and grant')
        entries = [item for item in entries if item is not found] + [entry]
        actor = account_actor(adapter, uid, target, served)
    else:
        if found is None:
            raise rotation.Refused(target + ' is not in the repository allowlist')
        if target == served.lower():
            raise rotation.Refused('The installation serves ' + target + '; rotate it away before removing it from the '
                                   'allowlist')
        # A running or interrupted repository connect to it (#1757 S7c):
        # the store would refuse its record as revoked mid-way; finish,
        # roll back or clear it first.
        authority = rotation.read_resource(adapter, 'configmap', rotation.AUTHORITY) or {}
        # Not while a set-home holds the installation (#1757 S8b, N4): its
        # record re-reads the allowlist entry of the new home.
        import install_repository_home
        install_repository_home.refuse_home_plan(adapter, resource=authority)
        marker = rotation.connect_marker(authority)
        intent = rotation.read_intent(adapter.state)
        if (marker is not None and marker[1].lower() == target) or (
                intent is not None and rotation.connecting(intent) and intent['plan']['target'].lower() == target):
            raise rotation.Refused('A repository connect to ' + target + ' is running or interrupted; finish, roll '
                                   'back or clear it before removing it from the allowlist')
        entry = found
        entries = [item for item in entries if item is not found]
        actor = account_actor(adapter, uid, served, served)
    entries.sort(key=lambda item: item['repository'].encode())
    document = rotation.allowlist_document({'clusterUID': uid, 'entries': entries,
                                            'version': rotation.ALLOWLIST_DOCUMENT_VERSION})
    return {'version': PLAN_VERSION, 'platform': adapter.platform, 'cluster': adapter.cluster, 'clusterUID': uid,
            'configurationSHA256': adapter.configuration, 'action': action, 'repository': target,
            'entry': entry, 'served': served, 'builtIn': built_in_rule(home), 'actor': actor, 'reason': reason,
            'head': {'revision': allowlist['revision'], 'digest': allowlist['digest']},
            'document': document, 'documentSHA256': rotation.digest(document), 'revision': allowlist['revision'] + 1}


def record(adapter, planned, context=None):
    """The one recorded revision: record-repository-allowlist compared and
    swapped on the head the plan read. A refusal without a reason class
    (the maintenance lock busy) is retried, bounded, once the head is read
    again: still the plan's head, the same record is sent; already the
    planned document, it was recorded; anything else is stale."""
    context = context or {}
    sleep = context.get('sleep', time.sleep)
    payload = {'documentJSON': rotation.canonical(planned['document']).decode(),
               'previousDigest': planned['head']['digest'], 'actor': planned['actor'], 'reason': planned['reason']}
    for attempt in range(RECORD_ATTEMPTS):
        try:
            with adapter.database() as url:
                report = rotation.migrator(adapter, 'record-repository-allowlist', dict(payload, databaseURL=url))
        except rotation.AllowlistStale:
            raise rotation.AllowlistRefused(rotation.ALLOWLIST_CHANGED, 'The repository allowlist changed since the plan; '
                                            'review it again with --plan') from None
        except rotation.AllowlistInvalid:
            raise rotation.AllowlistRefused(rotation.ALLOWLIST_UNREADABLE, 'The recorded repository allowlist does not '
                                            'validate (its hash chain is broken: tamper evidence); nothing was '
                                            'recorded') from None
        except rotation.AllowlistUnsupported:
            raise rotation.AllowlistRefused(rotation.ALLOWLIST_UNREADABLE, 'The release\'s migrator predates the '
                                            'repository allowlist; upgrade the runtime first') from None
        except rotation.Refused:
            raise
        except Exception:  # the lock, the forward or the database; never its text
            # The record may have committed before its answer was lost: an
            # unreadable head leaves the outcome unknown, never "unchanged".
            try:
                head = current(adapter, planned['clusterUID'])
            except rotation.Refused:
                raise rotation.AllowlistRefused(rotation.ALLOWLIST_UNREADABLE, 'The repository allowlist record failed '
                                                'and its head could not be read again: the outcome is unknown; check '
                                                'it with --show before planning again') from None
            if head['digest'] == planned['documentSHA256'] and head['revision'] == planned['revision']:
                return {'revision': head['revision'], 'digest': head['digest'],
                        'previousDigest': planned['head']['digest'], 'recovered': True}
            # Another revision landed: never record over it, neither on the
            # planned head nor rebased onto the new one (the plan, and its
            # review, were of the head it read; a concurrent --remove would
            # be undone).
            if head['digest'] != planned['head']['digest'] or head['revision'] != planned['head']['revision']:
                raise rotation.AllowlistRefused(rotation.ALLOWLIST_CHANGED, 'The repository allowlist changed since the '
                                                'plan; review it again with --plan') from None
            if attempt + 1 == RECORD_ATTEMPTS:
                raise rotation.Refused('The repository allowlist could not be recorded (the maintenance lock stayed '
                                       'busy); nothing was recorded, try again') from None
            sleep(RECORD_RETRY_SECONDS)
            continue
        if (not isinstance(report, dict) or report.get('version') != rotation.ALLOWLIST_REVISION_VERSION
                or report.get('revision') != planned['revision'] or report.get('digest') != planned['documentSHA256']
                or report.get('previousDigest') != planned['head']['digest']
                or report.get('entries') != len(planned['document']['entries'])):
            raise rotation.Refused('The repository allowlist revision was not recorded as planned')
        return {'revision': report['revision'], 'digest': report['digest'], 'previousDigest': report['previousDigest']}
    raise rotation.Refused('The repository allowlist could not be recorded')


def show(adapter):
    """The recorded allowlist and the built-in default, read-only."""
    uid = rotation.cluster_uid(adapter)
    live = rotation.live_binding(adapter, uid)
    served = rotation.repository(live['policy']['repository'])
    home = rotation.home_of(adapter, served)
    allowlist = current(adapter, uid)
    return {'version': SHOW_VERSION, 'cluster': adapter.cluster, 'served': served, 'builtIn': built_in_rule(home),
            'revision': allowlist['revision'], 'digest': allowlist['digest'], 'entries': entries_of(allowlist)}


def change(adapter, action, target=None, manifest_path=None, grant_delivery=False, reason=None, confirm=None,
           show_plan=False, context=None):
    """The command: the plan, or the confirmed change, under the rotation
    lock and never while a rotation is interrupted."""
    if show_plan and confirm is not None:
        raise rotation.Refused('--plan is read-only; it takes no --confirm')
    if not show_plan and confirm is None:
        raise rotation.Refused('Review the change with --plan, then run it with --confirm <its digest>')
    with rotation.rotation_lock(adapter.state):
        rotation.refuse_interrupted(adapter.state)
        planned = plan(adapter, action, target, manifest_path, grant_delivery, reason)
        token = rotation.digest(planned)
        if show_plan:
            return {'plan': planned, 'confirm': token}
        if confirm != token:
            raise rotation.Refused('The plan-digest token does not match the current plan; review it again with --plan')
        recorded = record(adapter, planned, context)
        return {'version': REPORT_VERSION, 'action': action, 'repository': planned['repository'], **recorded}


def add_arguments(parser):
    selected = parser.add_mutually_exclusive_group(required=True)
    selected.add_argument('--add', metavar='OWNER/NAME', help='Allow rotating to this exact repository')
    selected.add_argument('--remove', metavar='OWNER/NAME', help='Remove this repository from the allowlist')
    selected.add_argument('--show', action='store_true', help='Print the recorded allowlist; read-only')
    parser.add_argument('--project-manifest', type=Path, help='With --add: the repository\'s reviewed project manifest '
                        '(its SHA-256 is pinned)')
    parser.add_argument('--grant-delivery', action='store_true', help='With --add: record a delivery grant for the '
                        'installation\'s delivery options (used from stage S3 of #1757)')
    parser.add_argument('--reason', help='Why (recorded with the revision): 1 to 500 printable characters')
    parser.add_argument('--plan', action='store_true', help='Print the change and its --confirm token; read-only')
    parser.add_argument('--confirm', help='The plan digest --plan printed')


def run_from_args(adapter, args, context=None):
    """The allowlist command of a front door's parsed arguments (add_arguments)."""
    if args.show:
        if args.project_manifest is not None or args.grant_delivery or args.reason is not None or args.plan \
                or args.confirm is not None:
            raise rotation.Refused('--show takes no other option')
        return show(adapter)
    action, target = ('add', args.add) if args.add is not None else ('remove', args.remove)
    return change(adapter, action, target, args.project_manifest, args.grant_delivery, args.reason, args.confirm,
                  args.plan, context)


USAGE = ('Usage: ./install.sh repository allowlist --config LOCAL.json (--add OWNER/NAME --project-manifest FILE '
         '[--grant-delivery] | --remove OWNER/NAME) --reason TEXT (--plan | --confirm TOKEN), or ./install.sh '
         'repository allowlist --config LOCAL.json --show')


def main(argv):
    parser = argparse.ArgumentParser(prog='install.sh repository allowlist', description=__doc__.split('\n\n')[0])
    parser.add_argument('--config', type=Path, required=True, help='The installation\'s reviewed LocalInstallation JSON')
    add_arguments(parser)
    args = parser.parse_args(argv)
    return rotation.report(run_from_args(rotation.local_adapter(args.config), args))


if __name__ == '__main__':
    sys.exit(main(sys.argv[1:]))
