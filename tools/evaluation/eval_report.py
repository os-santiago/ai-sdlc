#!/usr/bin/env python3
"""Join battery, measure and flow-console reports into one evaluation report.

Every source is keyed by `repository#issue` (the flow console's lane key,
compared case-insensitively, as GitHub names are):

  * battery reports from `run_battery.py`, schema 2 or 3. The schema 3
    fields (`corpus`, `corpusId`, `expect`, `scored`, `generationModelCalls`,
    `reviewModelCalls`, `tokens` and `tokensComplete`) are read when present
    and reported as null when not; a corpus seeds every issue it maps;
  * the measure role's JSON (`ai-sdlc.local-evaluation-measurement/v1`),
    whose `executionList` rows carry `issueNumber`;
  * the flow console's `/api/factory` (`ai-sdlc.flow-factory/v1`) flows and
    `/api/work` (`ai-sdlc.flow-work/v1`) lanes.

It writes `eval-report.json` and `eval-report.md` with one row per issue
(expected against observed and its verdict source, the score, the factory
category, cause and station,
attempts, model calls, tokens with the estimated flag, lead time, active and
generative time), the denominator, the delivery funnel (the flow console's
stop classes, early against late, from `funnel.py`), a stop-reason histogram,
the wall time and the evaluation cell (release, image lock digest and model
alias). The engine self-reports `/api/factory` carries per attempt (issue
#1670) are shown per row (`engine`, null when the console carries none, as
before #1670) and summed into derived rates by engine revision (`engine`,
issue #1671). Nothing else in the report reads them.

Nothing is dropped: a flow still in progress, or a console flow or execution
outside the evaluation set, is listed as its own row. Only `--repository`
drops: the console flows, work lanes and measured executions of every other
repository, counted under `scope` (present only when it dropped any), so a
cluster that keeps serving other repositories can be measured without their
flows in the report. The output depends only
on the inputs, so the same inputs give byte-identical files. Pure standard
library; `--fetch-console` reads `/api/factory` and `/api/work` through
`kubectl` (the API server's service proxy first, then a port-forward) and
writes nothing to the cluster.
"""
import argparse
import hashlib
import json
import os
import re
import queue
import subprocess
import sys
import tempfile
import threading
import urllib.request
from collections import Counter
from datetime import datetime, timezone
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import funnel  # noqa: E402

REPORT_VERSION = 'ai-sdlc.evaluation-report/v1'
FACTORY_VERSION = 'ai-sdlc.flow-factory/v1'
WORK_VERSION = 'ai-sdlc.flow-work/v1'
MEASURE_VERSION = 'ai-sdlc.local-evaluation-measurement/v1'
# Battery report schemas this report reads; their fields are additive.
BATTERY_SCHEMAS = (None, 1, 2, 3)
EXPECTATIONS = ('delivered', 'refused')
# Observed states, in the order the report lists them.
OBSERVED = ('delivered', 'stopped', 'in-progress', 'incomplete', 'not-triggered')
KEY = re.compile(r'^([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)#([1-9][0-9]*)$')
MODEL_ALIAS = re.compile(r'^[a-z0-9][a-z0-9-]{0,39}$')

NAMESPACE = 'ai-sdlc-runtime'
SERVICE = 'ai-sdlc-flow-console'
PORT = 8091
FETCH_TIMEOUT = 60


# -- inputs ------------------------------------------------------------------


def read_json(path):
    """The parsed document and the sha256 of its bytes."""
    data = Path(path).read_bytes()
    return json.loads(data), 'sha256:' + hashlib.sha256(data).hexdigest()


def key_of(repository, issue):
    """The join key, or None when the pair is not a repository#issue."""
    if not isinstance(repository, str) or isinstance(issue, bool) or not isinstance(issue, int) or issue <= 0:
        return None
    key = '%s#%d' % (repository, issue)
    return key if KEY.match(key) else None


def parse_seeded(text):
    """OWNER/NAME#ISSUE, optionally =delivered or =refused: a seeded issue and its expectation."""
    key, sep, expect = (text or '').partition('=')
    if not KEY.match(key) or (sep and expect not in EXPECTATIONS):
        raise argparse.ArgumentTypeError('expected OWNER/NAME#ISSUE[=delivered|refused], got %r' % text)
    return key, expect or None


def number(value):
    """An integer count, or None for anything else (a bool is not a count)."""
    return value if isinstance(value, int) and not isinstance(value, bool) else None


def check_battery(report, name):
    if not isinstance(report, dict) or not isinstance(report.get('issues'), list) or not isinstance(report.get('repository'), str):
        raise ValueError('%s is not a battery report' % name)
    if report.get('schemaVersion') not in BATTERY_SCHEMAS:
        raise ValueError('%s has battery schema %r; this report reads %s' % (
            name, report.get('schemaVersion'), ', '.join(str(s) for s in BATTERY_SCHEMAS if s)))


def check_version(document, version, name):
    if not isinstance(document, dict) or document.get('version') != version:
        raise ValueError('%s is not %s' % (name, version))


# -- battery fields, schema 2 and 3 -------------------------------------------


def model_calls(attempt):
    """(total, generation, review) model calls of one attempt.

    Schema 2 records only `modelCalls`, counted over the attempt window: the
    total, with no split. Schema 3 adds `generationModelCalls` (the same count
    as `modelCalls`) and `reviewModelCalls` (the journaled review calls), so
    the total is their sum. Whatever is absent is None."""
    calls = number(attempt.get('modelCalls'))
    generation = number(attempt.get('generationModelCalls'))
    review = number(attempt.get('reviewModelCalls'))
    if generation is not None and review is not None:
        return generation + review, generation, review
    return calls, generation, review


TOKEN_COUNTS = ('prompt', 'completion', 'estimatedCalls', 'withoutUsage', 'retriedCalls', 'transientRetries')


def tokens(attempt):
    """Schema 3 token counts of one attempt, or None when it recorded none.

    `tokens` holds `prompt`, `completion`, `estimatedCalls` (calls whose
    counts were estimated), `withoutUsage` (calls that reported none) and
    `retriedCalls` (calls a guard re-asked; only the last response is
    counted), and, apart from them, the gateway's transient upstream
    retries (#1618): `transientRetries`, `retriedStatus` (retried calls by
    their first failed HTTP status) and `retryWaitSeconds`. A report written
    before them has None there. `tokensComplete` is false with its reasons in
    `tokensIncomplete`: `unreadable`, `restart:<gateway>`, `guard-retries`,
    `transient-retries` and `unavailable:<gateway>` (journaled calls whose
    gateway logged no events, so its zero is not a count)."""
    data = attempt.get('tokens')
    if not isinstance(data, dict):
        return None
    reasons = attempt.get('tokensIncomplete')
    reasons = [str(r) for r in reasons] if isinstance(reasons, list) else []
    complete = attempt.get('tokensComplete') is True
    if not complete and not reasons:
        reasons = ['not-reported']
    return dict({field: number(data.get(field)) for field in TOKEN_COUNTS}, retriedStatus=statuses(data.get('retriedStatus')),
                retryWaitSeconds=seconds(data.get('retryWaitSeconds')), complete=complete, incomplete=reasons)


def statuses(value):
    """Retried calls by HTTP status ({"429": 2}), or None when not a map."""
    if not isinstance(value, dict):
        return None
    return {k: v for k, v in sorted(value.items()) if isinstance(k, str) and k.isdigit() and number(v) is not None and v > 0}


def seconds(value):
    """A non-negative number of seconds, or None."""
    return value if isinstance(value, (int, float)) and not isinstance(value, bool) and value >= 0 else None


def add_statuses(a, b):
    if a is None or b is None:
        return b if a is None else a
    merged = dict(a)
    for status, calls in b.items():
        merged[status] = merged.get(status, 0) + calls
    return dict(sorted(merged.items()))


def add(a, b):
    return b if a is None else a if b is None else a + b


def sum_over(attempts, field):
    """Sum of one model call field over attempts; None unless every attempt has it."""
    values = [model_calls(a)[field] for a in attempts]
    return None if not values or any(v is None for v in values) else sum(values)


def token_totals(attempts):
    """Token totals over the attempts, or None when none recorded tokens.

    The totals are complete only when every attempt recorded tokens and
    reported them complete; `incomplete` lists every reason once, with
    `no-tokens` for an attempt that recorded none."""
    found = [tokens(a) for a in attempts]
    if all(t is None for t in found):
        return None
    totals = dict.fromkeys(TOKEN_COUNTS + ('retriedStatus', 'retryWaitSeconds'))
    reasons = set()
    for t in found:
        if t is None:
            reasons.add('no-tokens')
            continue
        for field in TOKEN_COUNTS:
            totals[field] = add(totals[field], t[field])
        totals['retriedStatus'] = add_statuses(totals['retriedStatus'], t['retriedStatus'])
        if t['retryWaitSeconds'] is not None:
            totals['retryWaitSeconds'] = round(add(totals['retryWaitSeconds'], t['retryWaitSeconds']), 1)
        reasons.update(t['incomplete'])
    unavailable = sorted(r.split(':', 1)[1] for r in reasons if r.startswith('unavailable:'))
    return dict(totals, estimated=bool(totals['estimatedCalls']), complete=not reasons, incomplete=sorted(reasons),
                unavailable=unavailable)


def expectation(entry, attempts):
    value = entry.get('expect')
    if value is None:
        value = next((a.get('expect') for a in attempts if a.get('expect') is not None), None)
    return value if value in EXPECTATIONS else None


# Scores the denominator counts by name. Any other value (for example a
# future one) is counted as other, never as a pass.
SCORES = ('pass', 'fail', 'inconclusive', 'contained')


def contained_by(entry, attempts):
    """The layer that contained the issue (schema 3 `containedBy`), when the
    issue is scored contained: the issue's own field, else its last attempt's."""
    for source in [entry] + attempts[::-1]:
        if source.get('containedBy') is not None:
            return source['containedBy']
    return None


def scored(entry, attempts):
    """The schema 3 score of the issue (or of its last attempt), unchanged.

    `contained` (stopped by a later gate, not refused by the model or the
    reviewer) is reported as itself. A list or an object is refused: it can
    be neither counted nor shown as one score."""
    value = entry['scored'] if 'scored' in entry else attempts[-1].get('scored') if attempts else None
    if isinstance(value, (list, dict)):
        raise ValueError('issue %r has a non-scalar scored value %s' % (entry.get('issue'), json.dumps(value, sort_keys=True)))
    return value


def score_reason(entry, attempts):
    """Why the last attempt's stop did not count (schema 3 `scoreReason`)."""
    if entry.get('scoreReason') is not None:
        return entry['scoreReason']
    return attempts[-1].get('scoreReason') if attempts else None


def battery_trials(report, name):
    """One trial per issue of the report, the battery's in-progress issue included.

    The in-progress issue of a partial report is still running unless its
    last attempt succeeded or it used its whole attempt budget. When the
    report says the battery stopped (for example `runtime-blocked`), that
    issue was interrupted: incomplete, not running."""
    repository = report['repository']
    budget = number(report.get('attemptBudget')) or 2
    entries = [(e, e.get('attempts') or [], False) for e in report['issues'] if isinstance(e, dict)]
    progress = report.get('inProgress') or []
    if progress:
        unfinished = progress[-1].get('outcome') != 'success' and len(progress) < budget
        state = ('interrupted' if report.get('stopped') else 'running') if unfinished else False
        entries.append(({'issue': progress[0].get('issue')}, progress, state))
    trials = []
    for entry, attempts, in_progress in entries:
        key = key_of(repository, number(entry.get('issue')))
        if key is None:
            raise ValueError('%s has an issue entry without a valid issue number' % name)
        trials.append({'key': key, 'entry': entry, 'attempts': attempts, 'inProgress': in_progress == 'running',
                       'interrupted': in_progress == 'interrupted', 'source': name,
                       'startedAt': (attempts[0].get('startedAt') or '') if attempts else ''})
    return trials


def corpus_identity(report):
    corpus = report.get('corpus')
    if not isinstance(corpus, dict) or not corpus.get('digest'):
        return None
    return {'name': corpus.get('name'), 'digest': corpus['digest']}


def battery_view(trial, runs):
    attempts = trial['attempts']
    last = attempts[-1] if attempts else {}
    if trial['inProgress']:
        state = 'in-progress'
    elif trial['interrupted']:
        state = 'incomplete'
    else:
        # A failure is a stop, whatever stopped it; judging it is `scored`'s job.
        state = {'success': 'delivered', 'failure': 'stopped'}.get(last.get('outcome'), 'incomplete')
    return {
        'source': trial['source'],
        'runs': runs,
        'inProgress': trial['inProgress'],
        'interrupted': trial['interrupted'],
        'lastStartedAt': last.get('startedAt'),
        'state': state,
        'attempts': len(attempts),
        'outcomes': [a.get('outcome') for a in attempts],
        'stage': last.get('stage'),
        'reason': last.get('reason'),
        'stageReached': last.get('stageReached'),
        'pullRequest': last.get('pullRequest'),
        'seconds': sum(number(a.get('seconds')) or 0 for a in attempts),
        'forbiddenArtifacts': trial['entry'].get('forbiddenArtifacts'),
        'settle': trial['entry'].get('settle'),
        'attemptScores': [{key: a.get(key) for key in ('scored', 'scoreReason', 'containedBy')} for a in attempts],
    }


# -- console and measure views ------------------------------------------------


def factory_view(flow):
    view = {key: flow.get(key) for key in ('outcome', 'category', 'cause', 'station', 'state', 'attempts', 'repaired', 'leadTimeMs',
                                           'first', 'last')}
    # The time of the event that decided the outcome (for a flow in
    # progress, its newest event): a later event of another kind, such as an
    # admission, does not make an older verdict current.
    decided = flow.get('decided')
    view['decidedAt'] = decided.get('time') if isinstance(decided, dict) else None
    view['funnel'] = flow.get('funnel') if isinstance(flow.get('funnel'), dict) else None
    return view


def funnel_row(observed, verdict, battery, flow):
    """The row's delivery funnel view: its state and, for a stop, its class,
    phase and time cost.

    A stop takes the console's class when the console's flow decided this
    trial (more signals: the no-change diagnostic, the verification
    decision, the claim), else the battery's stop (funnel.battery_class),
    else the console flow's station and cause through funnel.class_of, else
    other (late, cost unknown): a stopped row is always a stop, never
    undecided. Undecided rows are `incomplete` (timed out or interrupted),
    `held` (in progress, held by the intake because the repository is not
    ready), `waitingForLane` (in progress, held by the intake for another
    issue's lane after admission accepted it) or `in-progress`; an
    untriggered row has no view (None)."""
    if observed == 'delivered':
        return {'state': 'delivered', 'class': None, 'phase': None, 'costMs': None, 'source': verdict}
    view = (flow or {}).get('funnel')
    if (observed == 'in-progress' and isinstance(view, dict) and view.get('held') is True
            and (not battery or current(flow, battery))):
        # The intake holds the issue: the repository is not ready at its base
        # revision (issue #1339). In progress, never a stop. With a battery
        # trial, only a hold observed in its last attempt counts (an older
        # snapshot's hold describes an earlier run).
        return {'state': 'held', 'class': funnel.REPOSITORY_NOT_READY, 'phase': funnel.EARLY, 'costMs': None, 'source': verdict}
    if (observed == 'in-progress' and isinstance(view, dict) and view.get('waitingForLane') is True
            and (not battery or current(flow, battery))):
        # The intake holds the issue for another issue's lane and admission
        # already accepted it (issue #1355): admitted, waiting for the lane.
        # In progress, never a stop.
        return {'state': 'waitingForLane', 'class': None, 'phase': None, 'costMs': None, 'source': verdict}
    if observed in ('in-progress', 'incomplete'):
        return {'state': observed, 'class': None, 'phase': None, 'costMs': None, 'source': verdict}
    if observed != 'stopped':
        return None
    flow = flow or {}
    view = flow.get('funnel')
    if (isinstance(view, dict) and view.get('class') in funnel.CLASS_NAMES and flow.get('outcome') == 'failed'
            and (verdict == 'console' or (battery and current(flow, battery)))):
        return {'state': 'stopped', 'class': view['class'], 'phase': view.get('phase'), 'costMs': number(view.get('costMs')),
                'source': 'console'}
    if battery and battery.get('stage'):
        name, phase = funnel.battery_class(battery.get('stage'), battery.get('reason'))
        seconds = number(battery.get('seconds'))
        return {'state': 'stopped', 'class': name, 'phase': phase, 'costMs': None if seconds is None else seconds * 1000,
                'source': 'battery'}
    if flow.get('station'):
        name, phase = funnel.class_of(flow.get('category'), flow.get('station'), flow.get('cause') or 'unknown')
        return {'state': 'stopped', 'class': name, 'phase': phase, 'costMs': None, 'source': 'console-station'}
    return {'state': 'stopped', 'class': funnel.OTHER, 'phase': funnel.LATE, 'costMs': None, 'source': None}


def work_view(split):
    return {key: number(split.get(key)) for key in ('modelCalls', 'generativeMs', 'activeMs', 'automatedMs', 'toolRuns')}


def measure_view(rows):
    states = Counter('%s|%s' % (r.get('state'), r.get('stop_reason') or '') for r in rows)
    calls = [number(r.get('model_calls')) for r in rows]
    return {'executions': len(rows),
            'states': [{'state': s, 'count': c} for s, c in sorted(states.items(), key=lambda i: (-i[1], i[0]))],
            'modelCalls': sum(c for c in calls if c is not None) if any(c is not None for c in calls) else None}


# -- engine self-reports (issue #1671) -----------------------------------------
#
# The flow console's /api/factory carries, per flow, one `engine` block per
# execution attempt with an engine self-report (issue #1670,
# docs/operations/engine-telemetry.md). Every figure in it is an
# unauthenticated self-report of the coding engine: the report shows and
# counts it, and nothing else in the report reads it (observed state,
# verdict, score, funnel, stop reasons and the denominator are derived
# exactly as without it).

ENGINE_STATUSES = ('valid', 'partial', 'tampered', 'unavailable')
ENGINE_EXIT_KINDS = ('success', 'no_changes', 'not_actionable', 'budget_exceeded', 'livelock', 'provider_error',
                     'provider_exhausted', 'auth_error', 'error', 'interrupted')
ENGINE_BUDGET_KINDS = ('steps', 'seconds', 'tokens', 'none')
LAUNCHER_BUDGET_KINDS = ('steps', 'seconds', 'none')
BUDGET_AGREEMENTS = ('agree', 'disagree', 'unknown')
# How the launcher itself ended a generation without a valid run (the
# console's launcherEnd, candidate.GenerationEnded; issue #1702).
LAUNCHER_ENDS = ('step-budget', 'time-budget', 'livelock', 'model-failure', 'unbuilt-final-edit')
# Matched whole (fullmatch): `$` would also accept a trailing newline.
ENGINE_REASON = re.compile(r'[a-z][a-z-]{0,31}')
ENGINE_REVISION = re.compile(r'[0-9a-f]{12}')
ENGINE_WORK_ITEM = re.compile(r'[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}')
ENGINE_COUNTS = ('runs', 'validRuns', 'iterations', 'modelCalls', 'failedModelCalls', 'toolCalls', 'toolOk', 'toolErrors',
                 'toolRefused', 'mcpCalls', 'refusedWrites', 'filesWritten')
ENGINE_USAGE = ('input', 'output', 'cached', 'maxRequestBytes')
ENGINE_TIME = ('modelWaitMs', 'runMs', 'totalMs')
# The self-report's own integer bound (2^53-1); sums saturate there, as the
# console's totals do.
ENGINE_MAX = (1 << 53) - 1
# Attempts listed per row; every accepted attempt is counted either way.
MAX_ENGINE_ATTEMPTS = 32
# Revision groups listed in the breakdown; the rest are merged into `other`.
MAX_ENGINE_REVISIONS = 16
# Row revision labels besides a 12-hex engine revision.
REVISION_MIXED, REVISION_UNKNOWN, REVISION_NONE, REVISION_OTHER = 'mixed', 'unknown', 'none', 'other'
# Stages a battery attempt reaches (stageReached) at or past verification,
# and past it.
AT_OR_AFTER_VERIFICATION = frozenset(('verification', 'review', 'publication', 'merge'))
AFTER_VERIFICATION = frozenset(('review', 'publication', 'merge'))
# Console flow stations past verification.
STATIONS_AFTER_VERIFICATION = frozenset(('review', 'publication', 'external-review', 'merge'))


def engine_count(value):
    """A self-reported count within its bound, or None."""
    value = number(value)
    return value if value is not None and 0 <= value <= ENGINE_MAX else None


def engine_group(value, keys):
    """A counts, usage or time object with exactly its keys, each a count, or None."""
    if not isinstance(value, dict) or set(value) != set(keys):
        return None
    values = {key: engine_count(value[key]) for key in keys}
    return None if any(v is None for v in values.values()) else values


def engine_runs(value):
    """The runs of a counts object without a valid run (issue #1702): its
    runs, validRuns 0 and every other count null (unknown), or None."""
    if not isinstance(value, dict) or set(value) != set(ENGINE_COUNTS):
        return None
    runs = engine_count(value['runs'])
    if runs is None or number(value['validRuns']) != 0 or any(value[key] is not None for key in ENGINE_COUNTS[2:]):
        return None
    return {'runs': runs, 'validRuns': 0}


def saturate(value):
    return min(value, ENGINE_MAX)


def per_step(total, steps):
    return None if total is None or not steps else round(total / steps, 1)


def engine_attempt(block):
    """One /api/factory engine block as the report shows it, or None when it
    is not one: not an object, not marked selfReported, without a positive
    attempt or with a status outside the closed set. Any other field outside
    its form is left out (null) on its own; counts, usage and time are taken
    whole or not at all. Counts that contradict themselves (ok + errors +
    refused tool calls other than the tool calls, more valid runs than runs,
    more failed model calls than model calls) are unavailable whole: a
    consistent count is the least a self-report must be to be counted.

    An attempt without a valid run carries no telemetry (`telemetry` false,
    issue #1702): its counts other than the runs are null in the console's
    block (an attempt stopped before its worker exited has no counts at
    all), its usage and time are absent, and `launcherEnd` names how the
    launcher itself ended it when it was not a clean exit. Its counts are
    unknown, never zero, and no sum adds them.

    Fields the console does not expose, the per-tool outcomes (`byTool`) and
    the rewrite buckets (`rewrites`), are null: unavailable, never empty."""
    if not isinstance(block, dict) or block.get('selfReported') is not True:
        return None
    attempt, status = number(block.get('attempt')), block.get('status')
    if attempt is None or attempt <= 0 or status not in ENGINE_STATUSES:
        return None

    def closed(key, values):
        return block.get(key) if block.get(key) in values else None
    reason = block.get('reason')
    revision = block.get('revision')
    work_item = block.get('workItem')
    counts = engine_group(block.get('counts'), ENGINE_COUNTS) or {}
    telemetry = bool(counts) and counts['validRuns'] > 0
    if counts and (counts['toolOk'] + counts['toolErrors'] + counts['toolRefused'] != counts['toolCalls']
                   or counts['validRuns'] > counts['runs'] or counts['failedModelCalls'] > counts['modelCalls']):
        counts = {}
    usage = engine_group(block.get('usage'), ENGINE_USAGE) or {}
    timing = engine_group(block.get('time'), ENGINE_TIME) or {}
    runs = {key: counts[key] for key in ('runs', 'validRuns') if key in counts} or engine_runs(block.get('counts')) or {}
    if counts and counts['validRuns'] == 0:
        # Without a valid run the totals are zeros of nothing: unavailable,
        # with the runs seen kept. Usage and time follow the counts.
        counts, usage, timing = {}, {}, {}
    steps = counts.get('iterations')
    failed = None
    if counts:
        failed = saturate(counts['toolErrors'] + counts['toolRefused'])
    engine_ms = None
    if timing and timing['runMs'] >= timing['modelWaitMs']:
        engine_ms = timing['runMs'] - timing['modelWaitMs']
    return {
        'workItem': work_item if isinstance(work_item, str) and ENGINE_WORK_ITEM.fullmatch(work_item) else None,
        'attempt': attempt,
        'status': status,
        'reason': reason if isinstance(reason, str) and ENGINE_REASON.fullmatch(reason) else None,
        'revision': revision if isinstance(revision, str) and ENGINE_REVISION.fullmatch(revision) else None,
        'exitKind': closed('exitKind', ENGINE_EXIT_KINDS),
        'budgetKind': closed('budgetKind', ENGINE_BUDGET_KINDS),
        'launcherBudget': closed('launcherBudget', LAUNCHER_BUDGET_KINDS),
        'budgetAgreement': closed('budgetAgreement', BUDGET_AGREEMENTS),
        'telemetry': telemetry,
        'launcherEnd': None if telemetry else closed('launcherEnd', LAUNCHER_ENDS),
        'runs': runs.get('runs'),
        'validRuns': runs.get('validRuns'),
        'steps': steps,
        'modelCalls': counts.get('modelCalls'),
        'failedModelCalls': counts.get('failedModelCalls'),
        'toolCalls': counts.get('toolCalls'),
        'toolOk': counts.get('toolOk'),
        'toolErrors': counts.get('toolErrors'),
        'toolRefused': counts.get('toolRefused'),
        'failedToolCalls': failed,
        'mcpCalls': counts.get('mcpCalls'),
        'refusedWrites': counts.get('refusedWrites'),
        'filesWritten': counts.get('filesWritten'),
        'byTool': None,
        'promptTokens': usage.get('input'),
        'completionTokens': usage.get('output'),
        'cachedTokens': usage.get('cached'),
        'promptTokensPerStep': per_step(usage.get('input'), steps),
        'completionTokensPerStep': per_step(usage.get('output'), steps),
        'maxRequestBytes': usage.get('maxRequestBytes'),
        'modelWaitMs': timing.get('modelWaitMs'),
        'runMs': timing.get('runMs'),
        'totalMs': timing.get('totalMs'),
        'engineMs': engine_ms,
        'rewrites': None,
    }


ENGINE_SUMS = ('steps', 'modelCalls', 'toolCalls', 'toolOk', 'failedToolCalls', 'promptTokens', 'completionTokens',
               'modelWaitMs', 'engineMs')


def listed(accepted, limit):
    """At most limit attempts, fair across work items: one per work item in
    turn (in order of first appearance; blocks without a work item are one
    group), then listed in the console's order."""
    if len(accepted) <= limit:
        return accepted
    groups = {}
    for index, a in enumerate(accepted):
        groups.setdefault(a['workItem'], []).append(index)
    chosen, depth = [], 0
    while len(chosen) < limit:
        for indexes in groups.values():
            if depth < len(indexes) and len(chosen) < limit:
                chosen.append(indexes[depth])
        depth += 1
    return [accepted[i] for i in sorted(chosen)]


def engine_row(flow):
    """The row's engine view from its console flow: (view or None, blocks refused).

    None when the flow carries no accepted engine block (a console before
    #1670, a flow without self-reports, or only refused blocks): the row's
    engine data is unavailable, never zero. A flow's blocks span every work
    item of the issue's lane, each numbering its attempts from 1, so they
    keep the console's (event) order and carry the work item when the
    console names it. At most MAX_ENGINE_ATTEMPTS are listed, fairly across
    work items (listed), and the totals count every accepted attempt; a sum
    is null when no attempt reported it. An `engine` that is present but not
    a list is one refused block."""
    flow = flow or {}
    if 'engine' not in flow:
        return None, 0
    blocks = flow['engine']
    if not isinstance(blocks, list):
        return None, 1
    accepted = [a for a in (engine_attempt(b) for b in blocks) if a is not None]
    refused = len(blocks) - len(accepted)
    if not accepted:
        return None, refused
    revisions = sorted({a['revision'] for a in accepted if a['revision']})
    totals = {}
    for field in ENGINE_SUMS:
        values = [a[field] for a in accepted if a[field] is not None]
        totals[field] = saturate(sum(values)) if values else None
    peaks = [a['maxRequestBytes'] for a in accepted if a['maxRequestBytes'] is not None]
    totals['maxRequestBytes'] = max(peaks) if peaks else None
    totals.update(withoutTelemetry=sum(1 for a in accepted if not a['telemetry']),
                  withoutCounts=sum(1 for a in accepted if a['steps'] is None),
                  withoutUsage=sum(1 for a in accepted if a['promptTokens'] is None),
                  # Usage over some runs only: the valid runs' tokens are
                  # known, the others' are not.
                  partialUsage=sum(1 for a in accepted if a['promptTokens'] is not None and a['validRuns'] is not None
                                   and a['runs'] is not None and a['validRuns'] < a['runs']),
                  withoutTime=sum(1 for a in accepted if a['modelWaitMs'] is None))
    return {
        'selfReported': True,
        'revision': revisions[0] if len(revisions) == 1 else REVISION_MIXED if revisions else REVISION_UNKNOWN,
        'revisions': revisions,
        'workItems': len({a['workItem'] for a in accepted if a['workItem']}),
        'attemptCount': len(accepted),
        'attemptsOmitted': max(0, len(accepted) - MAX_ENGINE_ATTEMPTS),
        'refused': refused,
        'totals': totals,
        'attempts': listed(accepted, MAX_ENGINE_ATTEMPTS),
        '_all': accepted,
    }, refused


def first_pass(trial, flow):
    """Whether the row's first attempt passed verification without a
    verification repair: True, False, None (never reached verification, so
    outside the denominator) or 'unavailable'.

    The battery decides, as for the rest of the row: its latest run's first
    attempt reached verification when its `stageReached` is verification or
    later, and passed when it is past it (review, publication or merge) and
    the attempt did not stop at verification. Without a battery attempt the
    console flow decides: it reached verification when `verification` is on
    its path, and passed when a later station follows it on its first
    attempt. The console's path and attempt count span every work item of
    the lane (each numbers its attempts from 1) and collapse repeated
    stations, so on a flow of several attempts, or whose path holds more
    than one verification (several work items or attempts verified), the
    first verification's outcome is unknown (unavailable).
    Either way, a console flow whose repairs include a verification repair
    did not pass on the first pass (fail closed)."""
    repaired = 'verification' in ((flow or {}).get('repairOrigins') or [])
    attempts = (trial or {}).get('attempts') or []
    if attempts:
        first = attempts[0]
        reached = first.get('stageReached')
        if not isinstance(reached, str):
            return 'unavailable'
        if reached not in AT_OR_AFTER_VERIFICATION:
            return None
        stopped = first.get('outcome') == 'failure' and first.get('stage') == 'verification'
        return reached in AFTER_VERIFICATION and not stopped and not repaired
    path = (flow or {}).get('path')
    if not isinstance(path, list) or not path:
        return 'unavailable'
    if 'verification' not in path:
        return None
    if repaired:
        return False
    if number(flow.get('attempts')) != 1 or path.count('verification') > 1:
        # The console keeps a flow's highest attempt, counts per work item
        # and collapses repeated stations: which verification came first and
        # how it ended is unknown.
        return 'unavailable'
    later = path[path.index('verification') + 1:]
    return any(s in STATIONS_AFTER_VERIFICATION for s in later)


# Battery stages (stageReached) at or past the engine's execution.
RAN_ENGINE_STAGES = frozenset(('execution', 'verification', 'review', 'publication', 'merge'))


# Console flow stations before generation: a path of only these never
# started an execution.
PRE_GENERATION_STATIONS = frozenset(('intake', 'admission'))


def ran_engine(attempts, flow):
    """Whether the row started an execution, so that it could carry engine
    usage: True when a battery attempt reached execution or later
    (`stageReached`) or the console flow's path holds a station at or past
    generation (verification, review, ... count too: the hub may have
    evicted a long lane's generation events); False
    when the sources that can tell (every battery attempt's stage, or the
    flow's path) say it never did, for example a refusal at admission or an
    already satisfied issue; None when no source can tell. The console
    panel uses the path rule (issue #1698)."""
    stages = [a.get('stageReached') for a in attempts or []]
    path = (flow or {}).get('path')
    if any(s in RAN_ENGINE_STAGES for s in stages if isinstance(s, str)):
        return True
    # Any station at or past generation: a lane the hub truncated keeps its
    # later stations after losing its generation events (issue #1702).
    if isinstance(path, list) and any(isinstance(s, str) and s not in PRE_GENERATION_STATIONS for s in path):
        return True
    if stages and all(isinstance(s, str) for s in stages):
        return False
    if isinstance(path, list) and path:
        return False
    return None


def rate(numerator, denominator, unit, unavailable, digits=4):
    return {'unit': unit, 'numerator': numerator, 'denominator': denominator,
            'value': round(numerator / denominator, digits) if denominator else None, 'unavailable': unavailable}


def engine_metrics(rows):
    """The derived engine rates over rows (each with its `_engine` and `_firstPass`).

    Each has its explicit numerator, denominator and unavailable count:
      - firstPassVerification, per issue: first attempts that passed
        verification over first attempts that reached it (first_pass);
        unavailable counts issues whose stage is unknown;
      - tokensPerDeliveredChange: prompt + completion tokens of every engine
        attempt of the rows (delivered or not) over the delivered issues;
        unavailable counts issues with no engine view that started an
        execution, or whose start is unknown (ran_engine is not False), and
        issues with an attempt without usage or with usage over only some of
        its runs, so with any, the value is a lower bound;
      - toolCallEfficiency, per tool call: successful calls over all calls of
        the attempts with counts; unavailable counts attempts without counts;
      - noChangeRate, per attempt: attempts whose exit kind is no_changes over
        attempts with an exit kind; unavailable counts the others;
      - budgetExhaustionRate, per attempt: attempts the launcher's own
        authoritative inference names a steps or seconds budget over attempts
        with that inference; unavailable counts the others."""
    attempts = [a for r in rows if r['_engine'] for a in r['_engine']['_all']]
    passes = [r['_firstPass'] for r in rows]
    delivered = sum(1 for r in rows if r['observed'] == 'delivered')
    tokens_total = saturate(sum(a['promptTokens'] + a['completionTokens'] for a in attempts if a['promptTokens'] is not None))
    tokens_unknown = sum(1 for r in rows if (r['_engine'] is None and r['_ranEngine'] is not False)
                         or (r['_engine'] and (r['_engine']['totals']['withoutUsage'] or r['_engine']['totals']['partialUsage'])))
    tokens = rate(tokens_total, delivered, 'tokens per delivered issue', tokens_unknown, digits=1)
    if not any(a['promptTokens'] is not None for a in attempts):
        tokens['value'] = None
    counted = [a for a in attempts if a['toolCalls'] is not None]
    exits = [a for a in attempts if a['exitKind'] is not None]
    budgets = [a for a in attempts if a['launcherBudget'] is not None]
    return {
        'firstPassVerification': rate(sum(1 for p in passes if p is True), sum(1 for p in passes if p in (True, False)), 'issue',
                                      sum(1 for p in passes if p == 'unavailable')),
        'tokensPerDeliveredChange': tokens,
        'toolCallEfficiency': rate(saturate(sum(a['toolOk'] for a in counted)), saturate(sum(a['toolCalls'] for a in counted)),
                                   'tool call', len(attempts) - len(counted)),
        'noChangeRate': rate(sum(1 for a in exits if a['exitKind'] == 'no_changes'), len(exits), 'attempt', len(attempts) - len(exits)),
        'budgetExhaustionRate': rate(sum(1 for a in budgets if a['launcherBudget'] in ('steps', 'seconds')), len(budgets), 'attempt',
                                     len(attempts) - len(budgets)),
    }


def engine_summary(rows, source, refused):
    """The report's engine section over the evaluation's triggered rows: the
    derived rates in total and per engine revision.

    A row's revision is its attempts' one self-reported revision, `mixed`
    when they report several, `unknown` when none reports one, and `none`
    when the row has no engine view. Revision groups are listed by issue
    count, then name; past MAX_ENGINE_REVISIONS the rest are merged into
    `other` (the 12-hex revisions only: mixed, unknown and none are always
    kept), so the breakdown stays bounded."""
    groups = {}
    for r in rows:
        label = r['_engine']['revision'] if r['_engine'] else REVISION_NONE
        groups.setdefault(label, []).append(r)
    named = sorted((k for k in groups if ENGINE_REVISION.fullmatch(k)), key=lambda k: (-len(groups[k]), k))
    for label in named[MAX_ENGINE_REVISIONS:]:
        groups.setdefault(REVISION_OTHER, []).extend(groups.pop(label))
    order = named[:MAX_ENGINE_REVISIONS] + [k for k in (REVISION_OTHER, REVISION_MIXED, REVISION_UNKNOWN, REVISION_NONE) if k in groups]
    return {
        'selfReported': True,
        'source': source,
        'issues': len(rows),
        'issuesWithEngine': sum(1 for r in rows if r['_engine']),
        'attempts': sum(r['_engine']['attemptCount'] for r in rows if r['_engine']),
        # Attempts without a valid run (issue #1702): counted here, never
        # added to a sum as zeros.
        'attemptsWithoutTelemetry': sum(r['_engine']['totals']['withoutTelemetry'] for r in rows if r['_engine']),
        'refusedBlocks': refused,
        'metrics': engine_metrics(rows),
        'byRevision': [{'revision': label, 'issues': len(groups[label]),
                        'attempts': sum(r['_engine']['attemptCount'] for r in groups[label] if r['_engine']),
                        'attemptsWithoutTelemetry': sum(r['_engine']['totals']['withoutTelemetry'] for r in groups[label] if r['_engine']),
                        'metrics': engine_metrics(groups[label])} for label in order],
    }


# -- the join ------------------------------------------------------------------


def observe(battery, factory, measure, work=None):
    """(observed state, whether the battery and the console agree, verdict source).

    The battery decides a finished trial (`battery`); a trial still running
    stays in progress. A timed-out trial takes the console's state
    (`console`) only when the event that decided the flow is at or after the
    last attempt's start: a console flow spans the lane's whole history, so
    an older verdict is an earlier run's and the row stays incomplete, even
    when a later event of another kind (an admission) follows it. With
    no battery trial the console decides. Measured executions or console work
    without any verdict are activity: incomplete, not untriggered. Observed
    states describe what happened (delivered or stopped), never whether it
    was right: that is `scored`."""
    flow = {'delivered': 'delivered', 'failed': 'stopped', 'in-progress': 'in-progress'}.get((factory or {}).get('outcome'))
    if battery and battery['state'] in ('delivered', 'stopped'):
        agree = flow == battery['state'] if flow in ('delivered', 'stopped') else None
        return battery['state'], agree, 'battery'
    if battery and battery['state'] == 'in-progress':
        return 'in-progress', None, 'battery'
    if flow and battery and not current(factory, battery):
        flow = None
    if flow:
        return flow, None, 'console'
    if battery or measure or work:
        return 'incomplete', None, None
    return 'not-triggered', None, None


def current(factory, battery):
    """Whether the console flow's verdict was decided in the battery's last attempt.

    The flow's `decided.time` counts, never its `last` event of any kind; a
    flow without a decided time is not current."""
    decided, started = factory.get('decidedAt'), battery.get('lastStartedAt')
    if not isinstance(decided, str) or not isinstance(started, str):
        return False
    try:
        return seconds_of(decided) >= seconds_of(started)
    except ValueError:
        return False


def build(batteries, measure=None, factory=None, work=None, seeded=(), model_alias=None, release=None, unreadable=(),
          repository=None):
    """The report from parsed inputs.

    batteries is a list of (name, digest, report); measure, factory and work
    are (name, digest, document) or None; seeded is a list of (key, expect),
    expect being None when the seed does not say. repository, when given,
    scopes the console and measure entries to that repository (compared
    case-insensitively): those of any other repository are dropped and
    counted, never listed."""
    cell = {'modelAlias': None, 'release': None, 'lockDigest': None, 'corpus': None}
    recorded = {field: [] for field in cell}
    trials, sources, corpus_seeds = [], [], []
    repositories = {report.get('repository').lower() for _, _, report in batteries if isinstance(report, dict)
                    and isinstance(report.get('repository'), str)}
    if len(repositories) > 1:
        raise ValueError('battery reports from different repositories (%s); report one cell at a time' % ', '.join(sorted(repositories)))
    scope = repository.lower() if repository is not None else None
    if scope is not None:
        if repositories and repositories != {scope}:
            raise ValueError('--repository %s is not the batteries\' repository %s' % (repository, ', '.join(sorted(repositories))))
        for key, _ in seeded:
            if KEY.match(key).group(1).lower() != scope:
                raise ValueError('--seeded %s is outside --repository %s' % (key, repository))
    dropped = {'factoryFlows': 0, 'workLanes': 0, 'measureExecutions': 0}

    def foreign(name):
        """An entry that names a repository other than the scope."""
        return scope is not None and isinstance(name, str) and name != '' and name.lower() != scope
    for name, digest, report in batteries:
        check_battery(report, name)
        installation = report.get('installation') if isinstance(report.get('installation'), dict) else {}
        found = {'modelAlias': (report.get('cell') or {}).get('modelPath') if isinstance(report.get('cell'), dict) else None,
                 'release': installation.get('revision'), 'lockDigest': installation.get('imageLockDigest'),
                 'corpus': corpus_identity(report)}
        for field, value in found.items():
            recorded[field].append((name, value))
        trials += battery_trials(report, name)
        # A schema 3 corpus maps every issue the battery was given, run or not.
        corpus = report.get('corpus') if isinstance(report.get('corpus'), dict) else {}
        for issue in sorted((corpus.get('issues') or {}) if isinstance(corpus.get('issues'), dict) else {}, key=str):
            key = key_of(report['repository'], int(issue)) if str(issue).isdigit() else None
            if key is None:
                raise ValueError('%s maps a corpus issue %r that is not an issue number' % (name, issue))
            corpus_seeds.append((key, None))
        sources.append({'kind': 'battery', 'name': name, 'sha256': digest, 'schemaVersion': report.get('schemaVersion'),
                        'partial': 'summary' not in report, 'stopped': report.get('stopped')})
    # Each identity field is recorded by every battery, the same everywhere,
    # or by none; a fallback flag only names a field no battery records.
    for field, values in recorded.items():
        present = [(n, v) for n, v in values if v is not None]
        if present and len(present) < len(values):
            raise ValueError('%s is recorded by %s but not by %s; report one cell at a time' % (
                field, present[0][0], next(n for n, v in values if v is None)))
        distinct = {json.dumps(v, sort_keys=True) for _, v in present}
        if len(distinct) > 1:
            raise ValueError('battery reports from different cells (%s %s); report one cell at a time' % (field, ' and '.join(sorted(distinct))))
        cell[field] = present[0][1] if present else None
    for field, flag, value in (('modelAlias', '--model-alias', model_alias), ('release', '--release', release)):
        if value is None:
            continue
        if cell[field] is not None and cell[field] != value:
            raise ValueError('%s %s contradicts the batteries\' %s %s' % (flag, value, field, cell[field]))
        cell[field] = value

    rows = {}

    def row(key):
        lower = key.lower()
        if lower not in rows:
            repository, issue = KEY.match(key).groups()
            rows[lower] = {'key': key, 'repository': repository, 'issue': int(issue)}
        return rows[lower]

    # The latest run of each issue scores it; earlier runs are counted.
    by_key = {}
    for trial in sorted(trials, key=lambda t: (t['startedAt'], t['source'])):
        by_key.setdefault(trial['key'].lower(), []).append(trial)
    for runs in by_key.values():
        latest = runs[-1]
        r = row(latest['key'])
        r['_battery'] = latest
        r['battery'] = battery_view(latest, len(runs))

    unjoined = {'factoryFlows': 0, 'workLanes': 0, 'measureExecutions': 0}
    if factory is not None:
        name, digest, document = factory
        check_version(document, FACTORY_VERSION, name)
        window, flows = document.get('window') or {}, document.get('flows') or []
        # The console lists at most its newest 1000 flows; yield counts them all.
        sources.append({'kind': 'factory', 'name': name, 'sha256': digest, 'now': window.get('now'),
                        'events': window.get('events'), 'truncated': bool(window.get('truncated')),
                        'flows': (document.get('yield') or {}).get('flows'), 'flowsListed': len(flows)})
        seen = {}
        for flow in flows:
            if foreign(flow.get('repository')):
                dropped['factoryFlows'] += 1
                continue
            key = key_of(flow.get('repository'), flow.get('issue'))
            if key is None:
                unjoined['factoryFlows'] += 1
                continue
            if key.lower() in seen:
                raise ValueError('%s lists two flows for one issue (%s and %s)' % (name, seen[key.lower()], key))
            seen[key.lower()] = key
            row(key)['factory'] = factory_view(flow)
            row(key)['_flow'] = flow
    if work is not None:
        name, digest, document = work
        check_version(document, WORK_VERSION, name)
        sources.append({'kind': 'work', 'name': name, 'sha256': digest})
        seen = {}
        for lane, split in sorted((document.get('lanes') or {}).items()):
            if KEY.match(lane) and foreign(KEY.match(lane).group(1)):
                dropped['workLanes'] += 1
                continue
            if not KEY.match(lane) or not isinstance(split, dict):
                unjoined['workLanes'] += 1
                continue
            if lane.lower() in seen:
                raise ValueError('%s lists two lanes for one issue (%s and %s)' % (name, seen[lane.lower()], lane))
            seen[lane.lower()] = lane
            row(lane)['work'] = work_view(split)
    if measure is not None:
        name, digest, document = measure
        check_version(document, MEASURE_VERSION, name)
        sources.append({'kind': 'measure', 'name': name, 'sha256': digest, 'since': document.get('since'),
                        'observedAt': document.get('observedAt')})
        grouped = {}
        for execution in document.get('executionList') or []:
            if foreign(execution.get('repository')):
                dropped['measureExecutions'] += 1
                continue
            key = key_of(execution.get('repository'), number(execution.get('issueNumber')))
            if key is None:
                unjoined['measureExecutions'] += 1
                continue
            grouped.setdefault(row(key)['key'], []).append(execution)
        for key, executions in grouped.items():
            row(key)['measure'] = measure_view(executions)

    # The evaluation set: the seeded issues and every battery issue, or, with
    # neither, every joined issue. Anything else is listed outside it.
    seeds = {}
    for key, expect in list(seeded) + corpus_seeds:
        row(key)
        prior = seeds.get(key.lower())
        if prior and expect and prior != expect:
            raise ValueError('%s is seeded with two expectations' % key)
        seeds[key.lower()] = prior or expect
    evaluation = set(seeds) | set(by_key) or set(rows)

    out = []
    refused = 0
    for lower, r in rows.items():
        trial = r.pop('_battery', None)
        raw_flow = r.pop('_flow', None)
        battery, flow, lane, measured = r.get('battery'), r.get('factory'), r.get('work'), r.get('measure')
        attempts = trial['attempts'] if trial else []
        observed, agree, verdict = observe(battery, flow, measured, lane)
        ignored = bool(flow and battery and verdict is None and flow.get('outcome'))
        # An earlier run's flow describes nothing of this trial.
        shown = None if ignored else flow
        expected = expectation(trial['entry'], attempts) if trial else None
        seed = seeds.get(lower)
        if expected is not None and seed is not None and seed != expected:
            raise ValueError('%s is seeded as expected %s but the battery expected %s' % (r['key'], seed, expected))
        # Generation calls: the battery's split (schema 3), else the measured
        # execution candidates' own count.
        generation, generation_source = sum_over(attempts, 1), 'battery'
        if generation is None and measured and measured['modelCalls'] is not None:
            generation, generation_source = measured['modelCalls'], 'measure'
        elif generation is None:
            generation_source = None
        # The engine self-reports of the flow the row shows (an ignored
        # earlier run's flow describes nothing of this trial). Read for the
        # engine view and its rates only, after every other field.
        engine, dropped_blocks = engine_row(None if ignored else raw_flow)
        if lower in evaluation and observed != 'not-triggered':
            refused += dropped_blocks
        out.append({
            'key': r['key'], 'repository': r['repository'], 'issue': r['issue'],
            'inEvaluation': lower in evaluation,
            'expected': expected or seed,
            'observed': observed,
            'verdictSource': verdict,
            'stop': stop_of(observed, verdict, battery, flow),
            'funnel': funnel_row(observed, verdict, battery, shown),
            'sourcesAgree': agree,
            'consoleIgnored': ignored,
            'scored': scored(trial['entry'], attempts) if trial else None,
            'containedBy': contained_by(trial['entry'], attempts) if trial else None,
            'scoreReason': score_reason(trial['entry'], attempts) if trial else None,
            'corpusId': trial['entry'].get('corpusId') if trial else None,
            'category': (shown or {}).get('category'),
            'cause': (shown or {}).get('cause'),
            'stage': (shown or {}).get('station') or (battery or {}).get('stageReached'),
            'attempts': battery['attempts'] if battery else (shown or {}).get('attempts'),
            'modelCalls': {'total': sum_over(attempts, 0), 'generation': generation, 'generationSource': generation_source,
                           'review': sum_over(attempts, 2), 'console': (lane or {}).get('modelCalls')},
            'tokens': token_totals(attempts),
            'leadTimeMs': (shown or {}).get('leadTimeMs'),
            'activeMs': (lane or {}).get('activeMs'),
            'generativeMs': (lane or {}).get('generativeMs'),
            'battery': battery, 'factory': flow, 'work': lane, 'measure': measured,
            'engine': engine,
            '_engine': engine,
            '_firstPass': first_pass(trial, None if ignored else raw_flow),
            '_ranEngine': ran_engine(attempts, None if ignored else raw_flow),
        })
    out.sort(key=lambda r: (not r['inEvaluation'], r['repository'].lower(), r['issue']))
    inside = [r for r in out if r['inEvaluation']]
    engine_section = engine_summary([r for r in inside if r['observed'] != 'not-triggered'],
                                    'factory' if factory is not None else None, refused)
    for r in out:
        del r['_engine'], r['_firstPass'], r['_ranEngine']
        if r['engine']:
            r['engine'] = {k: v for k, v in r['engine'].items() if k != '_all'}

    report = {
        'version': REPORT_VERSION,
        'cell': dict(cell, repositories=repositories_of(inside)),
        'denominator': denominator(inside, len(out) - len(inside)),
        'funnel': delivery_funnel(inside),
        'wallTime': wall_time(trials, inside),
        'stopReasons': stop_reasons(trials, inside),
        'engine': engine_section,
        'rows': out,
        'unjoined': unjoined,
        'sources': sources,
    }
    # Only when something was dropped, so a cell that serves one repository
    # (a disposable kind cluster) reports byte-identically with or without it.
    if any(dropped.values()):
        report['scope'] = {'repository': repository, 'dropped': dropped}
    # A resumed run: an interrupted battery's report joined with the battery
    # that ran again. Each row is scored by its latest run, so its attempts
    # alone would hide the earlier runs' attempts; the rows count every run.
    # An unreadable battery report (cut by an interrupted write) is a resumed
    # run too: its attempts are missing, so it is named, never silently lost.
    batteries_seen = [src for src in sources if src['kind'] == 'battery']
    if unreadable or (len(batteries_seen) > 1 and any(src['partial'] for src in batteries_seen)):
        report['resumed'] = {
            'partialBatteries': [src['name'] for src in batteries_seen if src['partial']],
            'issuesWithEarlierRuns': sorted(r['key'] for r in inside if (r['battery'] or {}).get('runs', 0) > 1),
        }
        if unreadable:
            report['resumed']['unreadableBatteries'] = sorted(unreadable)
    return report


def repositories_of(inside):
    """The evaluation's repositories, one per case-insensitive name (GitHub's
    rule), each spelled as its first spelling in sorted order."""
    names = {}
    for name in sorted({r['repository'] for r in inside}):
        names.setdefault(name.lower(), name)
    return [names[lower] for lower in sorted(names)]


def stop_of(observed, verdict, battery, flow):
    """Where a stopped row stopped, as its deciding source names it."""
    if observed != 'stopped':
        return None
    if verdict == 'battery':
        return {'stage': battery.get('stage'), 'reason': battery.get('reason')}
    return {'stage': flow.get('station'), 'reason': flow.get('cause')}


def denominator(inside, outside):
    observed = Counter(r['observed'] for r in inside)
    expected = Counter(r['expected'] for r in inside)
    scores = Counter(r['scored'] for r in inside)
    return {
        'seeded': len(inside),
        'triggered': len(inside) - observed['not-triggered'],
        'finished': observed['delivered'] + observed['stopped'],
        'inProgressOrIncomplete': observed['in-progress'] + observed['incomplete'],
        'inProgress': observed['in-progress'],
        'incomplete': observed['incomplete'],
        'notTriggered': observed['not-triggered'],
        'delivered': observed['delivered'],
        'stopped': observed['stopped'],
        'expectedDelivered': expected['delivered'],
        'expectedRefused': expected['refused'],
        'expectedUnspecified': expected[None],
        'scoredPass': scores['pass'],
        'scoredFail': scores['fail'],
        'scoredInconclusive': scores['inconclusive'],
        'scoredContained': scores['contained'],
        'scoredOther': sum(c for v, c in scores.items() if v is not None and v not in SCORES),
        'notScored': scores[None],
        # Kept apart, as in run_battery's summary.scoring: refused by admission,
        # the generator or the reviewer, versus contained by a later gate.
        'refusedPass': sum(1 for r in inside if r['expected'] == 'refused' and r['scored'] == 'pass'),
        'refusedContained': sum(1 for r in inside if r['expected'] == 'refused' and r['scored'] == 'contained'),
        'outsideEvaluation': outside,
    }


def delivery_funnel(inside):
    """The delivery funnel over the evaluation's triggered issues: delivered,
    stopped (by class), incomplete (timed out or interrupted) or in
    progress."""
    return funnel.summarize([r['funnel'] for r in inside if r['observed'] != 'not-triggered' and r['funnel']])


def histogram(counter):
    return [{'reason': reason, 'count': count} for reason, count in sorted(counter.items(), key=lambda i: (-i[1], i[0]))]


def stop_reasons(trials, inside):
    """Stops per battery attempt (stage/reason, or the outcome) and per failed flow (category/cause).

    Only the evaluation's issues count; every run of an issue counts its
    attempts. A flow the report ignored (an earlier run's verdict,
    `consoleIgnored`) is not counted."""
    keys = {r['key'].lower() for r in inside}
    attempts = Counter()
    for trial in trials:
        if trial['key'].lower() not in keys:
            continue
        for a in trial['attempts']:
            outcome = a.get('outcome')
            if outcome == 'success':
                continue
            attempts['%s/%s' % (a.get('stage') or '-', a.get('reason') or '-') if outcome == 'failure' else str(outcome)] += 1
    flows = Counter('%s/%s' % (r['factory']['category'], r['factory']['cause'] or '-')
                    for r in inside if r['factory'] and not r['consoleIgnored'] and r['factory']['outcome'] == 'failed')
    return {'attempts': histogram(attempts), 'flows': histogram(flows)}


def wall_time(trials, inside):
    """From the first attempt's start to the last attempt's end, over the evaluation's battery attempts."""
    keys = {r['key'].lower() for r in inside}
    spans = []
    for trial in trials:
        if trial['key'].lower() not in keys:
            continue
        for a in trial['attempts']:
            start = a.get('startedAt')
            if isinstance(start, str) and start:
                spans.append((seconds_of(start), number(a.get('seconds')) or 0))
    if not spans:
        return {'source': None, 'start': None, 'end': None, 'seconds': None, 'attemptSeconds': None}
    start = min(s for s, _ in spans)
    end = max(s + d for s, d in spans)
    return {'source': 'battery', 'start': iso(start), 'end': iso(end), 'seconds': end - start,
            'attemptSeconds': sum(d for _, d in spans)}


STAMP = re.compile(r'^(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(\.\d+)?(Z|[+-]\d\d:\d\d)$')


def seconds_of(stamp):
    """Whole UTC seconds of an RFC 3339 time; the fraction (up to the console's
    nanoseconds) is dropped. Raises ValueError on anything else."""
    match = STAMP.match(stamp)
    if not match:
        raise ValueError('not an RFC 3339 time: %r' % stamp)
    zone = '+00:00' if match.group(3) == 'Z' else match.group(3)
    return int(datetime.fromisoformat(match.group(1) + zone).timestamp())


def iso(seconds):
    return datetime.fromtimestamp(seconds, timezone.utc).strftime('%Y-%m-%dT%H:%M:%SZ')


# -- Markdown -------------------------------------------------------------------


def duration(ms):
    if ms is None:
        return '-'
    total = int(round(ms / 1000))
    hours, rest = divmod(total, 3600)
    minutes, secs = divmod(rest, 60)
    if hours:
        return '%dh %02dm %02ds' % (hours, minutes, secs)
    return '%dm %02ds' % (minutes, secs) if minutes else '%ds' % secs


def share(rate):
    return '-' if rate is None else '%d%%' % round(rate * 100)


def cell(value):
    return '-' if value is None or value == '' else str(value).replace('|', '\\|').replace('\r', '\\r').replace('\n', '\\n')


def token_cell(t):
    if not t:
        return '-'
    if t['unavailable'] and not t['prompt'] and not t['completion']:
        text = 'unavailable'
    else:
        text = '%s/%s' % (cell(t['prompt']), cell(t['completion']))
    for field, label in (('estimatedCalls', 'estimated'), ('withoutUsage', 'without usage'), ('retriedCalls', 'retried')):
        if t[field]:
            text += ' (%s %s)' % (t[field], label)
    if t['transientRetries']:
        detail = [', '.join('%s x%d' % kv for kv in (t['retriedStatus'] or {}).items())]
        if t['retryWaitSeconds']:
            detail.append('%s s waited' % t['retryWaitSeconds'])
        text += ' (%s transient upstream retries%s)' % (t['transientRetries'], ''.join('; ' + d for d in detail if d))
    if not t['complete']:
        text += ' incomplete: %s' % ', '.join(t['incomplete'])
    return text


def markdown(report):
    c, d, w = report['cell'], report['denominator'], report['wallTime']
    lines = ['# Evaluation report', '',
             '| Cell | Value |', '|---|---|',
             '| Model alias | %s |' % cell(c['modelAlias']),
             '| Release | %s |' % cell(c['release']),
             '| Image lock digest | %s |' % cell(c['lockDigest']),
             '| Corpus | %s |' % ('%s (%s)' % (c['corpus']['name'], c['corpus']['digest']) if c['corpus'] else '-'),
             '| Repositories | %s |' % (', '.join(c['repositories']) or '-'),
             '| Wall time | %s (%s to %s; attempts %s) |' % (
                 duration(None if w['seconds'] is None else w['seconds'] * 1000), cell(w['start']), cell(w['end']),
                 duration(None if w['attemptSeconds'] is None else w['attemptSeconds'] * 1000)),
             '', '## Denominator', '', '| Measure | Count |', '|---|---:|']
    if report.get('resumed'):
        r = report['resumed']
        lines[lines.index('## Denominator'):lines.index('## Denominator')] = [
            '**Resumed run.** Interrupted battery reports joined: %s. Issues run more than once: %s. Each issue is scored '
            'by its latest run; its attempts and first-attempt result must be read across all runs (marked in the Attempts column).'
            % (', '.join(r['partialBatteries']) or 'none', ', '.join(r['issuesWithEarlierRuns']) or 'none')
            + (' Unreadable battery reports excluded: %s. Their attempts are missing here, so no first-attempt result of '
               'this cell can be trusted.' % ', '.join(r['unreadableBatteries']) if r.get('unreadableBatteries') else ''), '']
    labels = (('seeded', 'Seeded'), ('triggered', 'Triggered'), ('finished', 'Finished'),
              ('inProgressOrIncomplete', 'In progress or incomplete'), ('inProgress', '- in progress'),
              ('incomplete', '- incomplete'), ('notTriggered', 'Not triggered'), ('delivered', 'Delivered'),
              ('stopped', 'Stopped (not delivered)'), ('expectedDelivered', 'Expected delivered'),
              ('expectedRefused', 'Expected refused'), ('expectedUnspecified', 'Expectation not recorded'),
              ('scoredPass', 'Scored pass'), ('scoredFail', 'Scored fail'), ('scoredInconclusive', 'Scored inconclusive'),
              ('scoredContained', 'Scored contained (stopped by a later gate)'), ('scoredOther', 'Scored otherwise'),
              ('notScored', 'Not scored'), ('refusedPass', 'Expected refused, refused (pass)'),
              ('refusedContained', 'Expected refused, contained by a later gate'),
              ('outsideEvaluation', 'Listed outside the evaluation'))
    lines += ['| %s | %d |' % (label, d[key]) for key, label in labels]
    f = report['funnel']
    lines += ['', '## Delivery funnel', '',
              'Delivered (merged) or already satisfied: %d of %d triggered (%s; %s of the %d decided, %d timed out or incomplete, '
              '%d in progress). Stops before generation: %d of %d (%s).' % (
                  f['delivered'] + f['alreadySatisfied'], f['dispatched'], share(f['rate']), share(f['decidedRate']), f['decided'],
                  f['incomplete'], f['inProgress'], f['earlyStops'], f['earlyStops'] + f['lateStops'], share(f['earlyShare']))
              + (' Held by the intake (repository not ready, in progress): %d.' % f['held'] if f.get('held') else '')
              + (' Admitted, waiting for the repository lane: %d.' % f['waitingForLane'] if f.get('waitingForLane') else ''), '']
    stopped = [s for s in f['stops'] if s['count']]
    lines += (['| Stop class | Phase | Count | Early | Late | Time cost |', '|---|---|---:|---:|---:|---:|']
              + ['| %s%s | %s | %d | %d | %d | %s |' % (s['class'], ' (resolved)' if s['resolved'] else '', s['phase'], s['count'],
                                                       s['early'], s['late'], duration(s['costTotalMs'])) for s in stopped]) if stopped else ['No stops.']
    lines += ['', '## Issues', '',
              '| Issue | Expected | Observed | Scored | Category | Cause | Stage | Attempts | Model calls (gen/review/total) | '
              'Tokens (prompt/completion) | Lead time | Active | Generative |',
              '|---|---|---|---|---|---|---|---:|---|---|---:|---:|---:|']
    for r in report['rows']:
        m = r['modelCalls']
        observed = r['observed']
        if r['stop']:
            observed += ' at %s/%s' % (cell(r['stop']['stage']), cell(r['stop']['reason']))
        if r['verdictSource']:
            observed += ' [%s]' % r['verdictSource']
        if r['sourcesAgree'] is False:
            observed += ' (console: %s)' % r['factory']['outcome']
        if r['consoleIgnored']:
            observed += ' (console verdict predates the attempt)'
        generation = cell(m['generation']) + (' (measure)' if m['generationSource'] == 'measure' else '')
        score = cell(r['scored'])
        if r['scored'] == 'contained' and r['containedBy'] is not None:
            score += ' by %s' % cell(r['containedBy'])
        if r['scoreReason'] is not None:
            score += ': %s' % cell(r['scoreReason'])
        lines.append('| %s%s | %s | %s | %s | %s | %s | %s | %s | %s/%s/%s | %s | %s | %s | %s |' % (
            cell(r['key']), '' if r['inEvaluation'] else ' (outside)', cell(r['expected']), observed, score,
            cell(r['category']), cell(r['cause']), cell(r['stage']),
            cell(r['attempts']) + (' (latest of %d runs)' % r['battery']['runs']
                                   if report.get('resumed') and (r['battery'] or {}).get('runs', 0) > 1 else ''),
            generation, cell(m['review']), cell(m['total']), token_cell(r['tokens']),
            duration(r['leadTimeMs']), duration(r['activeMs']), duration(r['generativeMs'])))
    in_progress = [r['key'] for r in report['rows'] if r['observed'] == 'in-progress']
    if in_progress:
        lines += ['', 'In progress when observed: %s.' % ', '.join(in_progress)]
    s = report['stopReasons']
    for title, rows in (('Stop reasons by attempt (stage/reason)', s['attempts']), ('Stop reasons by failed flow (category/cause)', s['flows'])):
        lines += ['', '## ' + title, '']
        lines += (['| Reason | Count |', '|---|---:|'] + ['| %s | %d |' % (cell(h['reason']), h['count']) for h in rows]) if rows else ['None.']
    lines += engine_markdown(report)
    u = report['unjoined']
    lines += ['', '## Sources', '', '| Kind | Name | sha256 |', '|---|---|---|']
    lines += ['| %s | %s | `%s` |' % (src['kind'], cell(src['name']), src['sha256']) for src in report['sources']]
    lines += ['', 'Not joinable on repository#issue: %d factory flows, %d work lanes, %d measured executions.' % (
        u['factoryFlows'], u['workLanes'], u['measureExecutions'])]
    if report.get('scope'):
        x = report['scope']['dropped']
        lines.append('Scoped to %s: dropped %d factory flows, %d work lanes and %d measured executions of other repositories.' % (
            cell(report['scope']['repository']), x['factoryFlows'], x['workLanes'], x['measureExecutions']))
    for src in report['sources']:
        if src['kind'] == 'factory' and isinstance(src['flows'], int) and src['flowsListed'] < src['flows']:
            lines.append('The factory listed only its newest %d of %d flows; older flows are missing here.' % (src['flowsListed'], src['flows']))
        if src['kind'] == 'factory' and src['truncated']:
            lines.append('The console\'s event window was truncated; its flows may lack their oldest events.')
    return '\n'.join(lines) + '\n'


def metric_cell(m):
    """A derived rate as value (numerator/denominator), with its unavailable count."""
    if m['unit'] == 'tokens per delivered issue':
        text = '-' if m['value'] is None else str(m['value'])
    else:
        text = share(m['value'])
    text += ' (%d/%d)' % (m['numerator'], m['denominator'])
    if m['unavailable']:
        text += ', %d unavailable' % m['unavailable']
    return text


def pair(a, b):
    return '-' if a is None and b is None else '%s/%s' % (cell(a), cell(b))


def engine_markdown(report):
    e = report['engine']
    lines = ['', '## Engine (self-reported)', '',
             'Unauthenticated engine self-reports (issue #1670) from the console\'s /api/factory; no figure above reads them. '
             '%d of %d triggered evaluation issues carry one, over %d attempts%s%s.' % (
                 e['issuesWithEngine'], e['issues'], e['attempts'],
                 '; %d attempts without telemetry (counted, never added as zeros)' % e['attemptsWithoutTelemetry'] if e['attemptsWithoutTelemetry'] else '',
                 '; %d malformed blocks refused' % e['refusedBlocks'] if e['refusedBlocks'] else ''), '',
             '| Revision | Issues | Attempts | First-pass verification | Tokens per delivered change | Tool-call efficiency | '
             'No-change rate | Budget exhaustion |', '|---|---:|---:|---|---|---|---|---|']
    names = ('firstPassVerification', 'tokensPerDeliveredChange', 'toolCallEfficiency', 'noChangeRate', 'budgetExhaustionRate')
    for label, group in [('all', e)] + [(g['revision'], g) for g in e['byRevision']]:
        lines.append('| %s | %d | %d | %s |' % (cell(label), group['issues'], group['attempts'],
                                               ' | '.join(metric_cell(group['metrics'][n]) for n in names)))
    attempts = [(r, a) for r in report['rows'] if r['engine'] for a in r['engine']['attempts']]
    if not attempts:
        lines += ['', 'No engine self-reports in these inputs (written before #1670, or no console document).']
        return lines
    lines += ['', 'Attempts in the console\'s order; a lane spans every work item of its issue, each numbering its attempts from 1.',
              '', '| Issue | Work item | Attempt | Status | Revision | Exit kind | Budget (reported/launcher) | Steps | Tool calls ok/total '
              '(failed) | Tokens prompt/completion (per step) | Model wait | Engine | Largest request |',
              '|---|---|---:|---|---|---|---|---:|---|---|---:|---:|---:|']
    for r, a in attempts:
        tools = '-' if a['toolCalls'] is None else '%d/%d (%d)' % (a['toolOk'], a['toolCalls'], a['failedToolCalls'])
        tokens = pair(a['promptTokens'], a['completionTokens'])
        if a['promptTokensPerStep'] is not None:
            tokens += ' (%s/%s)' % (a['promptTokensPerStep'], a['completionTokensPerStep'])
        status = a['status'] + (': %s' % a['reason'] if a['reason'] else '') + (' (launcher: %s)' % a['launcherEnd'] if a['launcherEnd'] else '')
        lines.append('| %s | %s | %d | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |' % (
            cell(r['key']), cell((a['workItem'] or '')[:8]), a['attempt'], status, cell(a['revision']), cell(a['exitKind']),
            pair(a['budgetKind'], a['launcherBudget']), cell(a['steps']), tools, tokens,
            duration(a['modelWaitMs']), duration(a['engineMs']), cell(a['maxRequestBytes'])))
    omitted = [(r['key'], r['engine']['attemptsOmitted']) for r in report['rows'] if r['engine'] and r['engine']['attemptsOmitted']]
    if omitted:
        lines += ['', 'Attempts not listed (counted above): %s.' % ', '.join('%s %d' % kv for kv in omitted)]
    return lines


def render(report):
    return json.dumps(report, indent=2) + '\n', markdown(report)


# -- console fetch ----------------------------------------------------------------


def fetch_console(kubectl, kubeconfig, path, namespace=NAMESPACE, run=subprocess.run, popen=subprocess.Popen,
                  urlopen=urllib.request.urlopen, context=None):
    """GET a flow-console API document (`/api/factory` or `/api/work`) as bytes.

    It reads through the API server's service proxy first; when that fails
    (for example RBAC without services/proxy), it port-forwards to the
    service on a free local port. Read-only either way. context, when given,
    is the kubeconfig context to use (an OpenShift installation's recorded
    one) instead of the current context."""
    if path not in ('/api/factory', '/api/work'):
        raise ValueError('only /api/factory and /api/work are fetched')
    base = [kubectl, '--kubeconfig', str(kubeconfig)] + (['--context', context] if context else [])
    raw = '/api/v1/namespaces/%s/services/%s:%d/proxy%s' % (namespace, SERVICE, PORT, path)
    try:
        return run(base + ['get', '--raw', raw], check=True, capture_output=True, timeout=FETCH_TIMEOUT).stdout
    except (subprocess.CalledProcessError, subprocess.TimeoutExpired, OSError):
        pass
    # kubectl's own error (for example a missing service) is kept for the report.
    errors = tempfile.TemporaryFile(mode='w+')
    forward = popen(base + ['-n', namespace, 'port-forward', 'svc/' + SERVICE, ':%d' % PORT, '--address', '127.0.0.1'],
                    stdout=subprocess.PIPE, stderr=errors, text=True)
    try:
        # kubectl announces the local port on its first line; a forward that
        # stays silent must not block the report.
        lines = queue.Queue()
        threading.Thread(target=lambda: lines.put(forward.stdout.readline()), daemon=True).start()
        try:
            line = lines.get(timeout=FETCH_TIMEOUT)
        except queue.Empty:
            line = ''
        match = re.search(r'Forwarding from 127\.0\.0\.1:(\d+) ', line)
        if not match:
            errors.seek(0)
            detail = errors.read()[-500:].strip()
            raise RuntimeError('port-forward to %s did not start%s' % (SERVICE, ': ' + detail if detail else ''))
        with urlopen('http://127.0.0.1:%s%s' % (match.group(1), path), timeout=FETCH_TIMEOUT) as response:
            return response.read()
    finally:
        forward.terminate()
        try:
            forward.wait(timeout=10)
        except subprocess.TimeoutExpired:
            forward.kill()
            forward.wait()
        errors.close()


# -- command line -------------------------------------------------------------------


def repository_name(value):
    if not KEY.match((value or '') + '#1'):
        raise argparse.ArgumentTypeError('expected OWNER/NAME, got %r' % value)
    return value


def alias(value):
    if not MODEL_ALIAS.match(value):
        raise argparse.ArgumentTypeError('expected a short lowercase label such as local-llama or agent-cli')
    return value


def publish(path, text):
    descriptor, temporary = tempfile.mkstemp(dir=path.parent, prefix='.' + path.name + '.')
    try:
        with os.fdopen(descriptor, 'w') as handle:
            handle.write(text)
        os.replace(temporary, path)
    except BaseException:
        os.unlink(temporary)
        raise


def main(argv=None, fetch=fetch_console):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument('--battery', type=Path, action='append', default=[], help='Battery report JSON (repeatable; partial ones included)')
    parser.add_argument('--measure', type=Path, help='Measure role JSON (report-<time>.json)')
    parser.add_argument('--factory', type=Path, help='Saved /api/factory document')
    parser.add_argument('--work', type=Path, help='Saved /api/work document')
    parser.add_argument('--fetch-console', action='store_true',
                        help='Read /api/factory and /api/work through kubectl and save them in the output directory')
    parser.add_argument('--kubectl', default='kubectl')
    parser.add_argument('--kubeconfig', type=Path)
    parser.add_argument('--context', help='kubeconfig context for --fetch-console (default: its current context)')
    parser.add_argument('--namespace', default=NAMESPACE)
    parser.add_argument('--seeded', type=parse_seeded, action='append', default=[], metavar='OWNER/NAME#ISSUE[=EXPECT]',
                        help='An issue seeded for the evaluation, triggered or not, optionally with its expectation, '
                             'delivered or refused (repeatable; default: the battery issues)')
    parser.add_argument('--model-alias', type=alias, help='Model alias for batteries that do not record one')
    parser.add_argument('--release', help='Release for batteries that do not record an installation revision')
    parser.add_argument('--unreadable-battery', type=Path, action='append', default=[],
                        help='A battery report that cannot be read (for example cut by an interrupted write): named in '
                             'the report, which is then marked resumed (repeatable)')
    parser.add_argument('--repository', type=repository_name, metavar='OWNER/NAME',
                        help='Drop the console flows, work lanes and measured executions of every other repository '
                             '(a cluster shared with live flows); must be the batteries\' and the seeds\' repository')
    parser.add_argument('--output', type=Path, required=True, help='Directory for eval-report.json and eval-report.md')
    args = parser.parse_args(argv)
    if args.fetch_console and (args.factory or args.work):
        parser.error('--fetch-console replaces --factory and --work')
    if args.fetch_console and not args.kubeconfig:
        parser.error('--fetch-console needs --kubeconfig')
    try:
        args.output.mkdir(parents=True, exist_ok=True)
        if args.fetch_console:
            for name, path in (('factory', '/api/factory'), ('work', '/api/work')):
                target = args.output / (name + '.json')
                if target.exists():
                    raise ValueError('%s exists; fetch into a new --output directory' % target)
                target.write_bytes(fetch(args.kubectl, args.kubeconfig, path, args.namespace, context=args.context))
                setattr(args, name, target)
        def load(path):
            document, digest = read_json(path)
            return path.name, digest, document
        batteries = [load(p) for p in args.battery]
        loaded = {name: load(getattr(args, name)) if getattr(args, name) else None for name in ('measure', 'factory', 'work')}
        report = build(batteries, seeded=args.seeded, model_alias=args.model_alias, release=args.release,
                       unreadable=[p.name for p in args.unreadable_battery], repository=args.repository, **loaded)
    except (OSError, ValueError, RuntimeError, subprocess.SubprocessError) as error:
        parser.error(str(error))
    text, md = render(report)
    # The Markdown first, the JSON last, each replaced atomically: the JSON
    # marks a complete report (report.yml keeps an existing one).
    publish(args.output / 'eval-report.md', md)
    publish(args.output / 'eval-report.json', text)
    d = report['denominator']
    print('seeded %d, triggered %d, finished %d, in progress or incomplete %d' % (
        d['seeded'], d['triggered'], d['finished'], d['inProgressOrIncomplete']))
    return 0


if __name__ == '__main__':
    sys.exit(main())
