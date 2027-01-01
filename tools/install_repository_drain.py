"""Drain one repository before an audited rotation (issue #1642, epic #1639).

A rotation keeps the database, so the departing repository's work must end
before the installation is rebound: signed messages still in flight for the
old repository fail closed after the rebind. The drain pauses issue intake
(the shared chart's ``runtime.intakePaused``, every other stage keeps
running so in-flight work can finish) and polls the migrator's
``inspect-repository-quiescence`` report until the repository is quiescent,
within a bounded timeout.

Quiescent means no work in flight in any class of
``store.RepositoryQuiescence`` (runtime/k8s/internal/store/
repository_quiescence.go), the same definition ``store.DisconnectRepository``
refuses on. Publications awaiting merge are a separate class: they block the
drain unless the operator parks them explicitly (``park_awaiting_merge``).
Parking writes nothing: the publications stay open, scoped to their
repository (#1641), and resume when the installation serves it again; the
result records how many were parked.

A drain that times out, or fails, changes nothing: when it paused the intake
itself it restores the original values before it raises, and it never parks.
A drain that succeeds leaves the intake paused for the rebind.

This module is the shared base for every install mode. It takes the
installation's chart values and two callables a front door provides (thin
per-platform overlays, wired by ``repository rotate``, #1643):

- ``apply(values)`` upgrades the runtime release to those chart values and
  returns once the upgrade is observed;
- ``inspect()`` runs ``inspect-repository-quiescence`` with the database
  connection on private stdin and returns its decoded report. It raises
  InspectionDenied for a permanent refusal (the migrator's ``:
  maintenance-identity``, or an invalid request) and InspectionUnavailable
  when the inspection is unavailable for now, each with one reason class of
  REASONS (issue #1686); any other ValueError counts as ``unknown``.

A drain that times out names the reason classes of the inspections that
failed, with their counts. Refusals name counts and reason classes only,
never a payload, identifier, connection or a process's stderr.
"""
import copy
import re
import time

REPORT_VERSION = 'ai-sdlc.repository-quiescence/v1'
VERSION = 'ai-sdlc.repository-drain/v1'

# store.RepositoryQuiescence's JSON names in report order, awaitingMerge
# last (test_install_repository_drain reads them from the Go source).
CLASSES = ('outbox', 'authorizedOutbox', 'executions', 'verifications', 'reviews', 'publications', 'merges',
           'deliveryRuns', 'deliveryRequests', 'terminalRequests', 'strandingIntents', 'retiredBranchDeletions',
           'uncertainEffects', 'externalReviewRounds', 'externalReviewReplies', 'feedbackIntents',
           'verificationHandoffs', 'pendingHandoffs', 'pendingRepairs', 'releaseHandoffs', 'cleanups', 'awaitingMerge')
AWAITING_MERGE = 'awaitingMerge'

MAX_TIMEOUT_SECONDS = 3600
DEFAULT_TIMEOUT_SECONDS = 900
DEFAULT_INTERVAL_SECONDS = 5


# Why a quiescence inspection did not produce a report (issue #1686): a
# fixed vocabulary with a fixed text each. The migrator's refusal suffixes
# (store.QuiescenceReason*, plus ": maintenance-identity") map onto it; the
# rest are the host side's own. Nothing else is ever shown.
REASONS = {
    'maintenance-lock-busy': 'the maintenance advisory lock is held exclusively (a migration, an upgrade fence or a '
                             'repository connection change)',
    'identity-refused': 'the database connection is not the maintenance identity on a primary',
    'statement-timeout': 'the inspection exceeded its statement or lock timeout',
    'connection-failed': 'the migrator could not reach the database or the connection broke',
    'invalid-request': 'the migrator refused the request as malformed',
    'query-failed': 'the database refused the inspection query',
    'port-forward-failed': 'forwarding the maintenance database to this host failed',
    'migrator-unavailable': 'the pinned migrator image could not run or timed out',
    'invalid-output': 'the migrator output was oversized or not JSON',
    'unknown': 'the migrator refused without a reason class (a migrator older than issue #1686)',
}
# Reasons retrying cannot fix: the drain stops at once.
PERMANENT_REASONS = ('identity-refused', 'invalid-request')
# The migrator's refusal suffix -> reason.
MIGRATOR_REASONS = {'maintenance-identity': 'identity-refused', 'maintenance-lock-busy': 'maintenance-lock-busy',
                    'statement-timeout': 'statement-timeout', 'connection-failed': 'connection-failed',
                    'invalid-request': 'invalid-request', 'query-failed': 'query-failed'}
_REFUSAL = re.compile(r'(?:[0-9/: ]+)?(?:Error: )?repository quiescence inspection denied: ([a-z-]{1,40})')


def migrator_reason(stderr):
    """The reason class of the migrator's refusal: its last stderr line must
    be the fixed refusal with a known suffix, or it is ``unknown``. Only the
    constant is returned, never the text."""
    lines = (stderr or '').strip().splitlines()
    match = _REFUSAL.fullmatch(lines[-1].strip()) if lines else None
    return MIGRATOR_REASONS.get(match.group(1), 'unknown') if match else 'unknown'


class DrainTimeout(ValueError):
    """The repository did not become quiescent in time; nothing changed.
    reasons: {label: count} of the inspections that were unavailable
    (InspectionUnavailable.label)."""

    def __init__(self, message, reasons=None):
        super().__init__(message)
        self.reasons = dict(reasons or {})


# The kubectl error class of a failed forward (bootstrap_database_forward.
# FAILURES), shown with port-forward-failed.
FORWARD_DETAILS = ('forbidden', 'unauthorized', 'not-found', 'timeout', 'pod-changed', 'error')


class InspectionUnavailable(ValueError):
    """The inspection produced no report, for one reason class of REASONS
    (an unknown class becomes ``unknown``). detail: for port-forward-failed,
    the kubectl error class (FORWARD_DETAILS); label names both, e.g.
    ``port-forward-failed(forbidden)``."""

    def __init__(self, reason, detail=None):
        self.reason = reason if reason in REASONS else 'unknown'
        self.detail = detail if self.reason == 'port-forward-failed' and detail in FORWARD_DETAILS else None
        self.label = self.reason + ('(' + self.detail + ')' if self.detail else '')
        super().__init__('The repository quiescence inspection is unavailable: %s (%s)'
                         % (self.label, REASONS[self.reason]))


class InspectionDenied(InspectionUnavailable):
    """The inspection can never succeed (a reason of PERMANENT_REASONS, such
    as the migrator's ``: maintenance-identity``): the drain stops at once
    instead of polling until its deadline."""

    def __init__(self, reason='identity-refused'):
        super().__init__(reason)
        ValueError.__init__(self, 'The repository quiescence inspection is denied: %s (%s); the drain cannot succeed'
                            % (self.reason, REASONS[self.reason]))


def reasons_summary(reasons):
    """'maintenance-lock-busy x3, port-forward-failed x1', most frequent first."""
    return ', '.join('%s x%d' % (reason, count) for reason, count in
                     sorted(reasons.items(), key=lambda item: (-item[1], item[0])))


class IntakeRestoreFailed(RuntimeError):
    """The drain failed and restoring the original values failed too: the
    intake stays paused and an operator must restore it."""


def counts_of(report, repository):
    """The counts of a well-formed report for repository, or ValueError."""
    if (not isinstance(report, dict) or set(report) != {'version', 'repository', 'counts', 'busy', 'quiescent'}
            or report['version'] != REPORT_VERSION or report['repository'] != repository
            or not isinstance(report['counts'], dict) or list(report['counts']) != list(CLASSES)
            or any(type(value) is not int or value < 0 for value in report['counts'].values())
            or type(report['busy']) is not bool or type(report['quiescent']) is not bool):
        raise ValueError('Invalid repository quiescence report')
    counts = dict(report['counts'])
    busy = any(counts[name] for name in CLASSES if name != AWAITING_MERGE)
    if report['busy'] != busy or report['quiescent'] != (not busy and counts[AWAITING_MERGE] == 0):
        raise ValueError('Inconsistent repository quiescence report')
    return counts


def blocking(counts, park_awaiting_merge):
    """Names of the classes that keep the drain waiting, in report order."""
    return [name for name in CLASSES if counts[name] and not (park_awaiting_merge and name == AWAITING_MERGE)]


def summary(counts, names=CLASSES):
    parts = ['%s=%d' % (name, counts[name]) for name in names if counts[name]]
    return ' '.join(parts) or 'none'


def drain_values(values):
    """The chart values with issue intake paused and nothing else changed.

    The whole runtime must be running: a paused runtime runs no stage, so
    its in-flight work could never end.
    """
    runtime = values.get('runtime') if isinstance(values, dict) else None
    if not isinstance(runtime, dict) or runtime.get('paused') is not False or type(runtime.get('intakePaused')) is not bool:
        raise ValueError('Repository drain requires a running runtime with an explicit intake setting')
    result = copy.deepcopy(values)
    result['runtime']['intakePaused'] = True
    return result


def drain(values, apply, inspect, repository, park_awaiting_merge=False, timeout=DEFAULT_TIMEOUT_SECONDS,
          interval=DEFAULT_INTERVAL_SECONDS, clock=time.monotonic, sleep=time.sleep):
    """Pause intake and wait until repository is quiescent.

    Returns the drain record. Raises DrainTimeout (naming the counts that
    still block) when the deadline passes first, and re-raises a refused
    report; either way the original values are restored first when this
    drain paused the intake.
    """
    if (type(timeout) is not int or not 1 <= timeout <= MAX_TIMEOUT_SECONDS
            or type(interval) not in (int, float) or not 0 < interval <= 60 or type(park_awaiting_merge) is not bool):
        raise ValueError('Invalid repository drain bounds')
    target = drain_values(values)
    original = copy.deepcopy(values)
    paused_here = values['runtime']['intakePaused'] is False
    deadline = clock() + timeout
    try:
        if paused_here:
            apply(target)
        last, reasons = None, {}
        while True:
            try:
                report, available = inspect(), True
            except InspectionDenied:
                raise
            except InspectionUnavailable as failure:
                # Unavailable for now: keep polling, and count its reason.
                report, available = None, False
                reasons[failure.label] = reasons.get(failure.label, 0) + 1
            except ValueError:
                report, available = None, False
                reasons['unknown'] = reasons.get('unknown', 0) + 1
            if available:
                last = counts_of(report, repository)
                # A report that arrives after the deadline is a timeout, not
                # a success: the drain is bounded by its own clock.
                if not blocking(last, park_awaiting_merge) and clock() <= deadline:
                    return {'version': VERSION, 'repository': repository, 'quiescent': True, 'intakePaused': True,
                            'parkedAwaitingMerge': last[AWAITING_MERGE] if park_awaiting_merge else 0,
                            'pausedByDrain': paused_here}
            if clock() >= deadline:
                break
            sleep(min(interval, max(0, deadline - clock())))
        if last is None:
            top = min(reasons, key=lambda reason: (-reasons[reason], reason))
            message = ('Repository drain timed out: the quiescence inspection was unavailable (' + reasons_summary(reasons)
                       + '): ' + REASONS[top.split('(')[0]])
        else:
            message = 'Repository drain timed out with work in flight: ' + summary(last, blocking(last, park_awaiting_merge))
            if reasons:
                message += '; the quiescence inspection was also unavailable (' + reasons_summary(reasons) + ')'
        raise DrainTimeout(message, reasons)
    except BaseException as failure:
        if paused_here:
            try:
                apply(original)
            except Exception:
                cause = str(failure) if isinstance(failure, (DrainTimeout, InspectionDenied)) else 'Repository drain failed'
                raise IntakeRestoreFailed(cause + '; restoring the original intake setting failed, so the intake stays paused') from None
        raise
