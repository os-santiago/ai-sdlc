"""Which open ai-sdlc publication pull requests an upgrade actually strands.

The merge controller strands, and after the settle period supersedes, only
the publications of running work items: the issue's current generation, a
passed and cleaned-up review, no merge and no terminal merge stop
(docs/operations/merge-controller.md#stranded-publications). Any other open
pull request on a publication branch is out of its reach, and an upgrade
changes nothing for it (issue #1674).

The installer never re-implements that selection: it asks the release
manager, which runs the store's own query (store.InspectStrandingCandidates)
through a read-only subcommand of its image, executed in its running
container with kubectl exec. The release manager's database credential stays
in the pod; the installer reads no Secret and creates no object. Only a pod
whose annotation says its image has the subcommand is ever executed: an
older image would start a second release manager instead of answering. The
chart sets the annotation, so it holds only while the release-manager image
is not pinned older than the chart (docs/operations/openshift.md). A
publication whose merge request is still queued or claimed is a candidate:
the request may lapse unsent and the publication be stranded.

Shared by every install mode: a front door supplies its kubectl prefix and
runner; classify() is pure.
"""
import json
import re
import subprocess

DEPLOYMENT_COMPONENT = 'release-manager'
CONTAINER = 'release-manager'
COMMAND = ['/component', 'inspect-stranding-candidates']
MARKER = 'ai-sdlc.os-santiago.dev/stranding-inspection'
MARKER_VALUE = 'v1'
VERSION = 'ai-sdlc.stranding-candidates/v1'
MAX_PULL_REQUESTS = 1000
EXEC_TIMEOUT = 45
MAX_OUTPUT = 64 * 1024
_REPOSITORY = re.compile(r'[A-Za-z0-9][A-Za-z0-9._-]{0,99}/[A-Za-z0-9][A-Za-z0-9._-]{0,99}')
REPORT_FIELDS = {'version', 'candidates', 'candidatePullRequests', 'superseding', 'supersedingPullRequests'}


class Unavailable(ValueError):
    """The release manager could not be inspected; the reason is fixed text,
    never kubectl's or the pod's output."""


def _ready(pod):
    meta, status = pod.get('metadata') or {}, pod.get('status') or {}
    return (not meta.get('deletionTimestamp') and status.get('phase') == 'Running'
            and any(c.get('type') == 'Ready' and c.get('status') == 'True' for c in status.get('conditions') or []))


def inspection_pod(run, kubectl, namespace):
    """The name of a ready release manager pod whose image answers the
    inspection. Raises Unavailable otherwise."""
    result = run(kubectl + ['get', 'pods', '-n', namespace, '-l', 'app.kubernetes.io/component=' + DEPLOYMENT_COMPONENT,
                            '-o', 'json'], capture_output=True, check=False)
    if result.returncode != 0 or len(result.stdout or '') > 4 * 1024 * 1024:
        raise Unavailable('the release manager pods cannot be read (kubectl exit %d)' % result.returncode)
    try:
        pods = json.loads(result.stdout or '{}').get('items') or []
    except (ValueError, AttributeError):
        raise Unavailable('the release manager pods cannot be read') from None
    ready = [p for p in pods if isinstance(p, dict) and _ready(p)]
    if not ready:
        raise Unavailable('no release manager pod is ready')
    marked = sorted(p['metadata']['name'] for p in ready
                    if ((p['metadata'].get('annotations') or {}).get(MARKER) == MARKER_VALUE
                        and isinstance(p['metadata'].get('name'), str)))
    if not marked:
        raise Unavailable('the installed release manager predates the stranding inspection (no ' + MARKER
                          + ' annotation)')
    return marked[0]


def _pull_requests(value):
    if (not isinstance(value, list) or len(value) > MAX_PULL_REQUESTS
            or any(type(n) is not int or not 1 <= n <= 2147483647 for n in value) or len(set(value)) != len(value)):
        raise Unavailable('the release manager answered an invalid stranding report')
    return value


def parse(stdout):
    """The validated report: {'candidates': [N], 'superseding': [N]}."""
    if len(stdout or '') > MAX_OUTPUT:
        raise Unavailable('the release manager answered an invalid stranding report')
    try:
        report = json.loads(stdout)
    except ValueError:
        raise Unavailable('the release manager answered an invalid stranding report') from None
    if not isinstance(report, dict) or set(report) != REPORT_FIELDS or report['version'] != VERSION:
        raise Unavailable('the release manager answered an invalid stranding report')
    candidates = _pull_requests(report['candidatePullRequests'])
    superseding = _pull_requests(report['supersedingPullRequests'])
    if (report['candidates'] != len(candidates) or report['superseding'] != len(superseding)
            or set(candidates) & set(superseding)):
        raise Unavailable('the release manager answered an invalid stranding report')
    return {'candidates': candidates, 'superseding': superseding}


def inspect(run, kubectl, namespace, repository):
    """The release manager's stranding candidates of repository, read-only.
    Raises Unavailable with a fixed reason; kubectl's stderr (which may carry
    the pod's output) is never returned."""
    if not isinstance(repository, str) or not _REPOSITORY.fullmatch(repository):
        raise Unavailable('invalid repository')
    pod = inspection_pod(run, kubectl, namespace)
    try:
        result = run(kubectl + ['exec', '-n', namespace, 'pod/' + pod, '-c', CONTAINER, '--'] + COMMAND + [repository],
                     capture_output=True, check=False, timeout=EXEC_TIMEOUT)
    except (OSError, subprocess.SubprocessError) as error:  # a timeout or a missing kubectl: never the output
        raise Unavailable('the release manager inspection did not answer (' + type(error).__name__ + ')') from None
    if result.returncode != 0:
        raise Unavailable('the release manager refused the stranding inspection (exit %d)' % result.returncode)
    return parse(result.stdout)


def classify(pulls, report):
    """Split the open publication pull requests ({'pullRequest', 'issue'})
    into candidates (an upgrade that changes the selection strands them),
    superseding (the release manager closes them whatever the upgrade) and
    orphaned (out of the merge controller's reach; nothing happens to them)."""
    candidates, superseding = set(report['candidates']), set(report['superseding'])
    split = {'candidates': [], 'superseding': [], 'orphaned': []}
    for pull in pulls:
        number = pull['pullRequest']
        split['candidates' if number in candidates else 'superseding' if number in superseding else 'orphaned'].append(pull)
    return split
