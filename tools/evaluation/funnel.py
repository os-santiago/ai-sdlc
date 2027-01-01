"""Delivery funnel classes for evaluation reports (issue #1341).

The flow console's `/api/factory` and `/api/funnel` class every stopped flow
in one of a closed set of stop classes, early (before generation started) or
late, with already-satisfied counted as resolved. This module reads the same
tables from `funnel_classes.json` (the console's parity test,
`TestFunnelClassTableParity`, keeps them equal) so an evaluation battery's
report uses the same classes:

  * `class_of` is the console's mapping (`funnelClassOf`); the shared
    examples in the JSON run through both;
  * `battery_class` maps a battery attempt's stop (`stage`, `reason`) to a
    class. A battery reads the journal's raw stop reasons, not the console's
    events, so it sees fewer signals: no no-change diagnostic, no
    verification decision and no claim time. Its execution stops are taken
    as late (generation started), and `already-satisfied` appears only when
    the reason names it. Where the console's view of the same issue is
    current, `eval_report.py` prefers the console's class;
  * `summarize` totals classed rows like the console's funnel.

`AUTHOR_DECISIONS` (issue #1356) are the admission decisions that wait for
the issue's author to edit it (readiness and scope-fit refusals included).
The console ends such a flow as an early, unresolved `admission-refused`
stop with the decision as its cause (`failed` in `/api/factory`), and a
battery stops at stage `admission` with the decision as its reason, so both
land in the same class. A new revision that admission accepts starts a new
cycle. `needs-human` waits for a person the installation names and stays in
progress in the console.

Pure standard library.
"""
import json
from pathlib import Path

TABLE_PATH = Path(__file__).resolve().parent / 'funnel_classes.json'
TABLE = json.loads(TABLE_PATH.read_text(encoding='utf-8'))
STAGES = tuple(TABLE['stages'])
EARLY_STATIONS = frozenset(TABLE['earlyStations'])
SATISFIED_CAUSES = frozenset(TABLE['satisfiedCauses'])
SATISFIED_STATIONS = frozenset(TABLE['satisfiedStations'])
UNCONFIRMED_NO_CHANGE = frozenset(TABLE['unconfirmedNoChange'])
AUTHOR_DECISIONS = tuple(TABLE['authorDecisions'])
# Review stop causes a model provider caused (issue #1650).
PROVIDER_STOP_CAUSES = frozenset(TABLE['providerStopCauses'])
CLASSES = tuple(TABLE['classes'])
CLASS_NAMES = tuple(c['class'] for c in CLASSES)
RESOLVED = frozenset(c['class'] for c in CLASSES if c['resolved'])

ALREADY_SATISFIED = 'already-satisfied'
OTHER = 'other'
EARLY, LATE = 'early', 'late'
GENERATION_NO_CHANGE = 'generation-no-change'
# An issue the intake holds because the repository is not ready at its base
# revision (issue #1339): early, before admission.
REPOSITORY_NOT_READY = 'repository-not-ready'
# Stations that act on a generated candidate: generation started there.
AFTER_GENERATION = frozenset(('verification', 'repair', 'review', 'publication', 'external-review', 'merge'))
# A battery stage as the console's station.
BATTERY_STATIONS = {'intake': 'intake', 'admission': 'admission', 'probe': 'probe', 'execution': 'generation',
                    'handoff': 'generation', 'verification': 'verification', 'review': 'review',
                    'publication': 'publication', 'merge': 'merge'}


def class_of(category, station, cause, no_change='', generation_started=True):
    """(class, phase) of a stopped flow, as the console's funnelClassOf."""
    if station in AFTER_GENERATION:
        generation_started = True
    phase = EARLY if station in EARLY_STATIONS or not generation_started else LATE
    if category == 'quarantined':
        return 'quarantined', phase
    if category == 'unclassified':
        return OTHER, phase
    # already-satisfied counts only where the platform decides it
    # (verification). Baseline tests passing (unconfirmedNoChange) never
    # resolves a stop: it has its own unresolved class below.
    if cause in SATISFIED_CAUSES and station in SATISFIED_STATIONS:
        return ALREADY_SATISFIED, phase
    if station == 'intake' and cause == REPOSITORY_NOT_READY:
        return REPOSITORY_NOT_READY, phase
    if station in ('intake', 'admission'):
        return 'admission-refused', phase
    if station == 'probe':
        return 'probe-refused', phase
    if station == 'generation':
        if not generation_started:
            return 'not-started', phase
        if cause == GENERATION_NO_CHANGE and no_change in UNCONFIRMED_NO_CHANGE:
            return 'baseline-passes-unconfirmed', phase
        return (GENERATION_NO_CHANGE if cause == GENERATION_NO_CHANGE else 'generation-stopped'), phase
    if station == 'verification':
        return 'verification-refused', phase
    if station == 'repair':
        return 'repair-stopped', phase
    if station == 'review':
        if cause == 'criterion-conflict':
            return 'criterion-conflict', phase
        # A review stopped by its model provider (issue #1650) is no rejection.
        return ('review-provider-stopped' if cause in PROVIDER_STOP_CAUSES else 'review-rejected'), phase
    if station == 'publication':
        return 'publication-refused', phase
    if station in ('external-review', 'merge'):
        return 'merge-refused', phase
    return OTHER, phase


def battery_class(stage, reason):
    """(class, phase) of a battery attempt's stop; an unknown stage is other."""
    station = BATTERY_STATIONS.get(stage)
    if station is None:
        return OTHER, LATE
    return class_of(None, station, reason or 'unknown')


def summarize(rows):
    """The funnel over classed rows.

    Each row is a dict with `state` (`delivered`, `stopped`, `incomplete`
    or `in-progress`), and for a stop `class`, `phase` and `costMs` (or
    None). The fields are the console's FactoryFunnel subset: counts, the
    headline rate (delivered + already-satisfied) / dispatched, the rate
    over decided flows, early against late stops (resolved stops excepted)
    and every class with its count, early, late and total cost, in table
    order. `incomplete` (timed out or interrupted, battery only) is counted
    apart from `inProgress`; neither is decided. `held` (the intake holds
    the issue because the repository is not ready, issue #1339) is in
    progress and counted in `held` and in its class's `held`, never in a
    class's `count` or as a stop (so the unresolved classes' counts sum to
    `stopped`), as the console's FactoryFunnel.Held. `waitingForLane`
    (admission accepted the issue while the intake holds it for another
    issue's lane, issue #1355) is in progress and counted in
    `waitingForLane`, as the console's FactoryFunnel.WaitingForLane."""
    stops = {name: {'class': c['class'], 'phase': c['phase'], 'resolved': c['resolved'], 'held': 0, 'count': 0, 'early': 0,
                    'late': 0, 'costTotalMs': 0} for name, c in zip(CLASS_NAMES, CLASSES)}
    out = {'dispatched': 0, 'delivered': 0, 'alreadySatisfied': 0, 'stopped': 0, 'inProgress': 0, 'held': 0, 'waitingForLane': 0, 'incomplete': 0, 'decided': 0,
           'rate': None, 'decidedRate': None, 'earlyStops': 0, 'lateStops': 0, 'earlyShare': None,
           'earlyCostMs': 0, 'lateCostMs': 0}
    for row in rows:
        out['dispatched'] += 1
        state = row.get('state')
        if state == 'delivered':
            out['delivered'] += 1
            continue
        if state == 'incomplete':
            out['incomplete'] += 1
            continue
        if state == 'held':
            out['inProgress'] += 1
            out['held'] += 1
            stops[REPOSITORY_NOT_READY]['held'] += 1
            continue
        if state == 'waitingForLane':
            out['inProgress'] += 1
            out['waitingForLane'] += 1
            continue
        if state != 'stopped':
            out['inProgress'] += 1
            continue
        name = row.get('class') if row.get('class') in stops else OTHER
        early = row.get('phase') == EARLY
        cost = row.get('costMs') or 0
        s = stops[name]
        s['count'] += 1
        s['early' if early else 'late'] += 1
        s['costTotalMs'] += cost
        if name in RESOLVED:
            out['alreadySatisfied'] += 1
            continue
        out['stopped'] += 1
        out['earlyStops' if early else 'lateStops'] += 1
        out['earlyCostMs' if early else 'lateCostMs'] += cost
    out['decided'] = out['dispatched'] - out['inProgress'] - out['incomplete']
    resolved = out['delivered'] + out['alreadySatisfied']
    out['rate'] = ratio(resolved, out['dispatched'])
    out['decidedRate'] = ratio(resolved, out['decided'])
    out['earlyShare'] = ratio(out['earlyStops'], out['earlyStops'] + out['lateStops'])
    out['stops'] = [stops[name] for name in CLASS_NAMES]
    return out


def ratio(n, d):
    return round(n / d, 4) if d else None
