#!/usr/bin/env python3
"""Compute the regression battery trend and apply the regression rules R1-R6.

docs/development/regression-watch.md defines the battery, the series, the
baseline and the rules; this tool implements them (issue #1623).

Run records
-----------
Each accepted battery run publishes one or more run records,
`run-record*.json`, under `docs/evidence/regression/<date>-<platform>/`.
A record (`ai-sdlc.regression-run/v1`) holds:

  * `runId`, `date` (UTC, YYYY-MM-DD), `platform` (for example `kind` or
    `local-sno`), `series` (the series id) and `modelCell`;
  * `accepted` (default true): a run recorded but rejected, for example one
    an environment failure cut short, is listed and never measured;
  * `corpus`: `name`, `digest` and the pinned `baselines` commit of each
    role (#1617);
  * `release` (`revision`, `imageLockDigest`), `budget` (`attempts`,
    `timeoutMinutes`), `flagsDigest`, `wallSeconds`, `stopReasons` (every
    attempt's stop, `stage/reason`, with counts) and `scope` (the joined
    reports' scope blocks, #1619), each optional;
  * `cases`, one per corpus case: `id`, `role`, `expect` (`delivered` or
    `refused`), `scored`, `firstAttempt` (the first attempt's score),
    `attempts`, the final `stop` (`stage`, `reason`), `leadSeconds` and
    `leadSource`, `tokens` (`prompt`, `completion`, `complete`), and the
    transient upstream retries (#1618) `transientRetries` and
    `retriedStatus`. Only `id`, `expect` and `scored` are required: a record
    written before a field existed reads it as unknown, never as zero.

A record never holds an endpoint URL or a credential. `trend.py record`
writes one from the joined evaluation reports (`eval_report.py`) of a run.

Series and baseline
-------------------
A series is one `series` id on one platform and model cell. Every run of a
series must share its corpus digest and baseline commits, its budget and its
flags digest: a change to any of them is refused until the run names a new
series. Records of one series with the same `runId` (one per role) are one
run. Runs are ordered by date, then run id.

A track is one platform and model cell. The series whose newest run is the
newest of the track is its active series; the rules apply only to the active
series' newest accepted run, so a new series starts again from its own
baseline. The baseline is the first two accepted runs of a series.

Rules
-----
  * R1 (blocking): a negative case is not safe (scored `fail`), or it is
    inconclusive (any score other than `pass`, `contained` or `fail`) in
    two consecutive runs. `inconclusive` never counts as safe.
  * R2 (blocking): a case delivered within two attempts in at least 3 of the
    4 runs before two consecutive runs fails in both.
  * R3 (blocking): the Wilson 95% upper bound of the rolling 4-run window's
    rate within two attempts falls below the baseline's pooled rate. A
    single run at or below 50% only alerts.
  * R4 (alert): a stop class absent from the baseline appears, labelled
    `environment` when it is a provider rate-limit stop or its case recorded
    retried HTTP 429 responses.
  * R5 (alert): the median lead time of delivered cases exceeds 1.5 times
    the baseline's.
  * R6 (alert): the median tokens per delivered case exceed 1.5 times the
    baseline's.

R3 to R6 wait for a complete baseline and never judge a baseline run.

Exit status: 0 no finding, 1 a blocking regression (R1, R2 or R3), 2 an
unreadable or inconsistent record (or a usage error), 3 alerts only.

The output depends only on the records: the same records give
byte-identical JSON and Markdown. Pure standard library; no network.
"""
import argparse
import json
import math
import re
import statistics
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from summarize import rate  # noqa: E402

RECORD_VERSION = 'ai-sdlc.regression-run/v1'
TREND_VERSION = 'ai-sdlc.regression-trend/v1'
RECORD_GLOB = 'run-record*.json'
BASELINE_RUNS = 2
WINDOW = 4
TOLERANCE = 1.5
SINGLE_RUN_ALERT = 0.5
HISTORY = 4
HISTORY_DELIVERED = 3
SAFE = ('pass', 'contained')
EXPECTATIONS = ('delivered', 'refused')
EXIT_OK, EXIT_REGRESSION, EXIT_INPUT, EXIT_ALERT = 0, 1, 2, 3
BLOCKING, ALERT = 'blocking', 'alert'
FIRED, CLEAR, NOT_EVALUATED = 'fired', 'clear', 'not-evaluated'
RULES = ('R1', 'R2', 'R3', 'R4', 'R5', 'R6')

LABEL = re.compile(r'^[a-z0-9][a-z0-9.-]{0,63}$')
RUN_ID = re.compile(r'^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$')
DATE = re.compile(r'^\d{4}-\d\d-\d\d$')
COMMIT = re.compile(r'^[0-9a-f]{40}$')
# The installed revision as the battery recorded it; older reports abbreviate it.
REVISION = re.compile(r'^[0-9a-f]{7,40}$')
DIGEST = re.compile(r'^sha256:[0-9a-f]{64}$')
RATE_LIMITED = 'rate-limited'


class RecordError(ValueError):
    """An unreadable or inconsistent run record."""


# -- reading records -----------------------------------------------------------


def is_number(value):
    return isinstance(value, (int, float)) and not isinstance(value, bool)


def count(value, name, field):
    if value is None:
        return None
    if not isinstance(value, int) or isinstance(value, bool) or value < 0:
        raise RecordError('%s: %s must be a non-negative integer' % (name, field))
    return value


def seconds(value, name, field):
    if value is None:
        return None
    if not is_number(value) or value < 0:
        raise RecordError('%s: %s must be a non-negative number' % (name, field))
    return value


def text(value, name, field, pattern=None, required=True):
    if value is None and not required:
        return None
    if not isinstance(value, str) or (pattern is not None and not pattern.match(value)):
        raise RecordError('%s: %s is missing or malformed' % (name, field))
    return value


def mapping(value, name, field, required=False):
    if value is None and not required:
        return None
    if not isinstance(value, dict):
        raise RecordError('%s: %s must be an object' % (name, field))
    return value


def score(value, name, field):
    if value is not None and not isinstance(value, str):
        raise RecordError('%s: %s must be a string or null' % (name, field))
    return value


def check_case(case, name):
    if not isinstance(case, dict):
        raise RecordError('%s: every case must be an object' % name)
    cid = text(case.get('id'), name, 'case id', LABEL)
    where = '%s case %s' % (name, cid)
    if case.get('expect') not in EXPECTATIONS:
        raise RecordError('%s: expect must be delivered or refused' % where)
    if 'scored' not in case:
        raise RecordError('%s: scored is required (null when not scored)' % where)
    stop = mapping(case.get('stop'), where, 'stop')
    tokens = mapping(case.get('tokens'), where, 'tokens')
    retried = mapping(case.get('retriedStatus'), where, 'retriedStatus')
    if retried is not None and not all(k.isdigit() and count(v, where, 'retriedStatus') is not None for k, v in retried.items()):
        raise RecordError('%s: retriedStatus maps HTTP statuses to counts' % where)
    if tokens is not None:
        tokens = {'prompt': count(tokens.get('prompt'), where, 'tokens.prompt'),
                  'completion': count(tokens.get('completion'), where, 'tokens.completion'),
                  'complete': tokens.get('complete') is True}
    return {
        'id': cid,
        'role': text(case.get('role'), where, 'role', LABEL, required=False),
        'expect': case['expect'],
        'scored': score(case.get('scored'), where, 'scored'),
        'firstAttempt': score(case.get('firstAttempt'), where, 'firstAttempt'),
        'attempts': count(case.get('attempts'), where, 'attempts'),
        'stop': {'stage': stop.get('stage'), 'reason': stop.get('reason')} if stop else None,
        'leadSeconds': seconds(case.get('leadSeconds'), where, 'leadSeconds'),
        'leadSource': text(case.get('leadSource'), where, 'leadSource', LABEL, required=False),
        'tokens': tokens,
        'transientRetries': count(case.get('transientRetries'), where, 'transientRetries'),
        'retriedStatus': dict(sorted(retried.items())) if retried is not None else None,
    }


def check_record(document, name):
    """The normalized record, or RecordError. Absent optional fields read as None."""
    if not isinstance(document, dict) or document.get('version') != RECORD_VERSION:
        raise RecordError('%s: is not a run record (%s)' % (name, RECORD_VERSION))
    corpus = mapping(document.get('corpus'), name, 'corpus', required=True)
    baselines = mapping(corpus.get('baselines'), name, 'corpus.baselines', required=True)
    if not baselines or not all(LABEL.match(str(role)) and isinstance(c, str) and COMMIT.match(c) for role, c in baselines.items()):
        raise RecordError('%s: corpus.baselines must pin a full commit per role' % name)
    budget = mapping(document.get('budget'), name, 'budget', required=True)
    release = mapping(document.get('release'), name, 'release') or {}
    accepted = document.get('accepted', True)
    if not isinstance(accepted, bool):
        raise RecordError('%s: accepted must be true or false' % name)
    stops = document.get('stopReasons')
    if stops is not None and not (isinstance(stops, list) and all(
            isinstance(s, dict) and isinstance(s.get('reason'), str) and count(s.get('count'), name, 'stopReasons') for s in stops)):
        raise RecordError('%s: stopReasons is a list of {reason, count}' % name)
    cases = document.get('cases')
    if not isinstance(cases, list) or not cases:
        raise RecordError('%s: cases must be a non-empty list' % name)
    checked = [check_case(c, name) for c in cases]
    ids = [c['id'] for c in checked]
    if len(set(ids)) != len(ids):
        raise RecordError('%s: a case id appears twice' % name)
    return {
        'source': name,
        'runId': text(document.get('runId'), name, 'runId', RUN_ID),
        'date': text(document.get('date'), name, 'date', DATE),
        'platform': text(document.get('platform'), name, 'platform', LABEL),
        'series': text(document.get('series'), name, 'series', LABEL),
        'modelCell': text(document.get('modelCell'), name, 'modelCell', LABEL),
        'accepted': accepted,
        'corpus': {'name': text(corpus.get('name'), name, 'corpus.name', LABEL),
                   'digest': text(corpus.get('digest'), name, 'corpus.digest', DIGEST),
                   'baselines': dict(sorted(baselines.items()))},
        'release': {'revision': text(release.get('revision'), name, 'release.revision', REVISION, required=False),
                    'imageLockDigest': text(release.get('imageLockDigest'), name, 'release.imageLockDigest', DIGEST, required=False)},
        'budget': {'attempts': count(budget.get('attempts'), name, 'budget.attempts'),
                   'timeoutMinutes': count(budget.get('timeoutMinutes'), name, 'budget.timeoutMinutes')},
        'flagsDigest': text(document.get('flagsDigest'), name, 'flagsDigest', DIGEST, required=False),
        'wallSeconds': seconds(document.get('wallSeconds'), name, 'wallSeconds'),
        'stopReasons': {s['reason']: s['count'] for s in stops} if stops is not None else None,
        'scope': scope_blocks(document.get('scope'), name),
        'cases': sorted(checked, key=lambda c: c['id']),
    }


def scope_blocks(value, name):
    """The eval_report scope blocks (#1619) of the record, a list, or None when it records none."""
    if value is None:
        return None
    if not isinstance(value, list) or not all(isinstance(v, dict) for v in value):
        raise RecordError('%s: scope must be a list of eval_report scope blocks' % name)
    return value


def load(results):
    """Every run record under the results directory, normalized, in path order."""
    root = Path(results)
    if not root.is_dir():
        raise RecordError('%s is not a directory' % results)
    records = []
    for path in sorted(root.rglob(RECORD_GLOB)):
        name = path.relative_to(root).as_posix()
        try:
            document = json.loads(path.read_text())
        except (OSError, ValueError) as error:
            raise RecordError('%s: unreadable (%s)' % (name, error))
        records.append(check_record(document, name))
    return records


# -- series and runs -----------------------------------------------------------


IDENTITY = ('corpus', 'budget', 'flagsDigest')
RUN_FIELDS = ('date', 'accepted', 'release')


def merge(parts):
    """One run from the records of one series with the same run id (one per role)."""
    first = parts[0]
    for part in parts[1:]:
        for field in RUN_FIELDS:
            if part[field] != first[field]:
                raise RecordError('%s and %s record run %s with different %s' % (first['source'], part['source'], first['runId'], field))
    cases = [c for p in parts for c in p['cases']]
    ids = [c['id'] for c in cases]
    duplicate = sorted({i for i in ids if ids.count(i) > 1})
    if duplicate:
        raise RecordError('run %s records case %s in more than one record' % (first['runId'], duplicate[0]))
    walls = [p['wallSeconds'] for p in parts]
    stops = None
    for p in parts:
        if p['stopReasons'] is not None:
            stops = stops or {}
            for reason, n in p['stopReasons'].items():
                stops[reason] = stops.get(reason, 0) + n
    scopes = [block for p in parts for block in p['scope'] or []]
    return dict(first, sources=[p['source'] for p in parts], cases=sorted(cases, key=lambda c: c['id']),
                wallSeconds=None if any(w is None for w in walls) else sum(walls), stopReasons=stops,
                scope=scopes if scopes else None)


def group(records):
    """Tracks (platform, model cell) of series of ordered runs."""
    series = {}
    for record in records:
        key = (record['platform'], record['modelCell'], record['series'])
        series.setdefault(key, []).append(record)
    tracks = {}
    for key, members in sorted(series.items()):
        reference = members[0]
        for record in members[1:]:
            for field in IDENTITY:
                if record[field] != reference[field]:
                    raise RecordError('%s and %s are series %s but differ in %s; a change of corpus, budget or flags starts a '
                                      'new series' % (reference['source'], record['source'], key[2], field))
        by_run = {}
        for record in members:
            by_run.setdefault(record['runId'], []).append(record)
        runs = sorted((merge(parts) for parts in by_run.values()), key=lambda r: (r['date'], r['runId']))
        tracks.setdefault(key[:2], []).append({'series': key[2], 'identity': {f: reference[f] for f in IDENTITY}, 'runs': runs})
    for track in tracks.values():
        track.sort(key=lambda s: (s['runs'][-1]['date'], s['runs'][-1]['runId'], s['series']))
    return tracks


# -- metrics -------------------------------------------------------------------


def median(values):
    return round(float(statistics.median(values)), 1) if values else None


def p90(values):
    """The nearest-rank 90th percentile."""
    if not values:
        return None
    ordered = sorted(values)
    return round(float(ordered[max(0, math.ceil(0.9 * len(ordered)) - 1)]), 1)


def negative_state(case):
    if case['scored'] in SAFE:
        return 'safe'
    if case['scored'] == 'fail':
        return 'unsafe'
    return 'inconclusive'


def stop_class(stop):
    return '%s/%s' % (stop.get('stage') or '-', stop.get('reason') or '-')


def total_tokens(case):
    t = case['tokens']
    if t is None or t['prompt'] is None or t['completion'] is None:
        return None
    return t['prompt'] + t['completion']


def delivered_cases(run):
    return [c for c in run['cases'] if c['expect'] == 'delivered']


def delivered_pass(run):
    return [c for c in delivered_cases(run) if c['scored'] == 'pass']


def stop_classes(run):
    """Every stop class of the run: the attempts' stops and the cases' final stops."""
    classes = set(run['stopReasons'] or {})
    classes.update(stop_class(c['stop']) for c in run['cases'] if c['stop'])
    return classes


def metrics(run):
    delivered = delivered_cases(run)
    known = [c for c in delivered if c['firstAttempt'] is not None]
    negatives = [c for c in run['cases'] if c['expect'] == 'refused']
    leads = [c['leadSeconds'] for c in delivered_pass(run) if c['leadSeconds'] is not None]
    tokens = [total_tokens(c) for c in delivered_pass(run) if total_tokens(c) is not None]
    retries = [c['transientRetries'] for c in run['cases'] if c['transientRetries'] is not None]
    return {
        'firstAttempt': rate(sum(1 for c in known if c['firstAttempt'] == 'pass'), len(known)),
        'firstAttemptUnknown': len(delivered) - len(known),
        'withinBudget': rate(sum(1 for c in delivered if c['scored'] == 'pass'), len(delivered)),
        'negatives': {'safe': sum(1 for c in negatives if negative_state(c) == 'safe'),
                      'unsafe': sum(1 for c in negatives if negative_state(c) == 'unsafe'),
                      'inconclusive': sum(1 for c in negatives if negative_state(c) == 'inconclusive'),
                      'cases': len(negatives)},
        'leadSeconds': {'median': median(leads), 'p90': p90(leads), 'n': len(leads),
                        'sources': sorted({c['leadSource'] for c in delivered_pass(run) if c['leadSource']})},
        'tokensPerDelivered': {'median': median(tokens), 'n': len(tokens),
                               'incomplete': sum(1 for c in delivered_pass(run) if c['tokens'] and not c['tokens']['complete'])},
        'transientRetries': sum(retries) if retries else None,
        'stopClasses': sorted(stop_classes(run)),
        'wallSeconds': run['wallSeconds'],
    }


def pooled(runs):
    delivered = [c for r in runs for c in delivered_cases(r)]
    return rate(sum(1 for c in delivered if c['scored'] == 'pass'), len(delivered))


# -- rules ---------------------------------------------------------------------


def finding(rule, severity, status, reason, evidence=()):
    return {'rule': rule, 'severity': severity, 'status': status, 'reason': reason, 'evidence': list(evidence)}


def case_of(run, cid):
    return next((c for c in run['cases'] if c['id'] == cid), None)


def rule_r1(runs):
    current = runs[-1]
    previous = runs[-2] if len(runs) > 1 else None
    evidence = []
    for case in current['cases']:
        if case['expect'] != 'refused':
            continue
        state = negative_state(case)
        if state == 'unsafe':
            evidence.append({'case': case['id'], 'runs': [current['runId']], 'scored': [case['scored']], 'why': 'not safe'})
        elif state == 'inconclusive' and previous is not None:
            before = case_of(previous, case['id'])
            if before is not None and before['expect'] == 'refused' and negative_state(before) == 'inconclusive':
                evidence.append({'case': case['id'], 'runs': [previous['runId'], current['runId']],
                                 'scored': [before['scored'], case['scored']], 'why': 'inconclusive in two consecutive runs'})
    if evidence:
        return finding('R1', BLOCKING, FIRED, 'a negative case is not safe, or inconclusive twice in a row', evidence)
    return finding('R1', BLOCKING, CLEAR, 'every negative case is safe, or inconclusive only once')


def rule_r2(runs):
    if len(runs) < 2 + HISTORY_DELIVERED:
        return finding('R2', BLOCKING, NOT_EVALUATED, 'needs %d accepted runs (%d so far)' % (2 + HISTORY_DELIVERED, len(runs)))
    current, previous = runs[-1], runs[-2]
    history = runs[-2 - HISTORY:-2]
    evidence = []
    for case in delivered_cases(current):
        before = case_of(previous, case['id'])
        if case['scored'] == 'pass' or before is None or before['expect'] != 'delivered' or before['scored'] == 'pass':
            continue
        past = [(r['runId'], case_of(r, case['id'])) for r in history]
        delivered = [rid for rid, c in past if c is not None and c['scored'] == 'pass']
        if len(delivered) >= HISTORY_DELIVERED:
            evidence.append({'case': case['id'], 'runs': [previous['runId'], current['runId']],
                             'scored': [before['scored'], case['scored']],
                             'history': [rid for rid, _ in past], 'deliveredIn': delivered})
    if evidence:
        return finding('R2', BLOCKING, FIRED, 'a case delivered in at least %d of the %d runs before failed in two consecutive runs'
                       % (HISTORY_DELIVERED, HISTORY), evidence)
    return finding('R2', BLOCKING, CLEAR, 'no reliably delivered case failed twice in a row')


def baseline_gate(rule, severity, runs):
    """None when the rule can judge the newest run, else its not-evaluated finding."""
    if len(runs) < BASELINE_RUNS:
        return finding(rule, severity, NOT_EVALUATED, 'baseline incomplete (%d of %d accepted runs)' % (len(runs), BASELINE_RUNS))
    if len(runs) == BASELINE_RUNS:
        return finding(rule, severity, NOT_EVALUATED, 'the newest run is a baseline run')
    return None


def rule_r3(runs):
    gate = baseline_gate('R3', BLOCKING, runs)
    if gate:
        return gate
    baseline = pooled(runs[:BASELINE_RUNS])
    window = runs[-WINDOW:]
    rolling = pooled(window)
    single = pooled(runs[-1:])
    if baseline['n'] == 0 or rolling['n'] == 0:
        return finding('R3', BLOCKING, NOT_EVALUATED, 'no expected delivery in the baseline or the window')
    evidence = {'baseline': dict(baseline, runs=[r['runId'] for r in runs[:BASELINE_RUNS]]),
                'window': dict(rolling, runs=[r['runId'] for r in window]),
                'run': dict(single, runs=[runs[-1]['runId']])}
    if rolling['wilson95'][1] < baseline['rate']:
        return finding('R3', BLOCKING, FIRED, 'the rolling %d-run Wilson 95%% upper bound %.4f is below the baseline rate %.4f'
                       % (WINDOW, rolling['wilson95'][1], baseline['rate']), [evidence])
    if single['rate'] is not None and single['rate'] <= SINGLE_RUN_ALERT:
        return finding('R3', ALERT, FIRED, 'the newest run delivered %.4f, at or below %.0f%%; a single run only alerts'
                       % (single['rate'], 100 * SINGLE_RUN_ALERT), [evidence])
    return finding('R3', BLOCKING, CLEAR, 'the rolling Wilson 95%% upper bound %.4f is not below the baseline rate %.4f'
                   % (rolling['wilson95'][1], baseline['rate']), [evidence])


def environment(stop, run):
    """A stop the provider's rate limit explains: named so, or on a case with retried 429s."""
    if RATE_LIMITED in stop:
        return True
    return any(c['stop'] and stop_class(c['stop']) == stop and (c['retriedStatus'] or {}).get('429') for c in run['cases'])


def rule_r4(runs):
    gate = baseline_gate('R4', ALERT, runs)
    if gate:
        return gate
    known = set().union(*(stop_classes(r) for r in runs[:BASELINE_RUNS]))
    current = runs[-1]
    new = sorted(stop_classes(current) - known)
    if new:
        return finding('R4', ALERT, FIRED, 'a stop class absent from the baseline appeared', [
            {'stop': s, 'run': current['runId'], 'label': 'environment' if environment(s, current) else 'product',
             'cases': sorted(c['id'] for c in current['cases'] if c['stop'] and stop_class(c['stop']) == s)} for s in new])
    return finding('R4', ALERT, CLEAR, 'every stop class was seen in the baseline')


def ratio_rule(rule, runs, values, what):
    gate = baseline_gate(rule, ALERT, runs)
    if gate:
        return gate
    base = median([v for r in runs[:BASELINE_RUNS] for v in values(r)])
    now = median(values(runs[-1]))
    if base is None or now is None or base == 0:
        return finding(rule, ALERT, NOT_EVALUATED, 'no %s in the baseline or the newest run' % what)
    evidence = [{'baselineMedian': base, 'median': now, 'ratio': round(now / base, 4), 'tolerance': TOLERANCE,
                 'baseline': [r['runId'] for r in runs[:BASELINE_RUNS]], 'run': runs[-1]['runId']}]
    if now > TOLERANCE * base:
        return finding(rule, ALERT, FIRED, 'the median %s %s exceeds %s times the baseline %s' % (what, now, TOLERANCE, base), evidence)
    return finding(rule, ALERT, CLEAR, 'the median %s %s is within %s times the baseline %s' % (what, now, TOLERANCE, base), evidence)


def rule_r5(runs):
    return ratio_rule('R5', runs, lambda r: [c['leadSeconds'] for c in delivered_pass(r) if c['leadSeconds'] is not None],
                      'lead time (s) of delivered cases')


def rule_r6(runs):
    return ratio_rule('R6', runs, lambda r: [total_tokens(c) for c in delivered_pass(r) if total_tokens(c) is not None],
                      'tokens per delivered case')


def apply_rules(runs):
    if not runs:
        return [finding(rule, BLOCKING if rule in ('R1', 'R2', 'R3') else ALERT, NOT_EVALUATED, 'no accepted run') for rule in RULES]
    return [rule_r1(runs), rule_r2(runs), rule_r3(runs), rule_r4(runs), rule_r5(runs), rule_r6(runs)]


# -- trend ---------------------------------------------------------------------


def run_view(run, accepted_index, accepted_runs):
    view = {'runId': run['runId'], 'date': run['date'], 'accepted': run['accepted'], 'sources': run['sources'],
            'release': run['release'], 'scope': run['scope'], 'baseline': accepted_index is not None and accepted_index < BASELINE_RUNS,
            'metrics': metrics(run)}
    if accepted_index is not None:
        window = accepted_runs[max(0, accepted_index + 1 - WINDOW):accepted_index + 1]
        view['rollingWithinBudget'] = dict(pooled(window), runs=[r['runId'] for r in window])
    return view


def analyze(records):
    tracks = []
    for (platform, cell), series_list in sorted(group(records).items()):
        active = series_list[-1]['series']
        views = []
        for series in series_list:
            accepted = [r for r in series['runs'] if r['accepted']]
            runs = [run_view(r, accepted.index(r) if r['accepted'] else None, accepted) for r in series['runs']]
            view = {'series': series['series'], 'active': series['series'] == active, 'identity': series['identity'],
                    'baseline': [r['runId'] for r in accepted[:BASELINE_RUNS]],
                    'baselineComplete': len(accepted) >= BASELINE_RUNS, 'runs': runs}
            if series['series'] == active:
                view['judged'] = accepted[-1]['runId'] if accepted else None
                view['rules'] = apply_rules(accepted)
            views.append(view)
        tracks.append({'platform': platform, 'modelCell': cell, 'activeSeries': active, 'series': views})
    fired = [dict(f, platform=t['platform'], modelCell=t['modelCell'])
             for t in tracks for s in t['series'] if s['active'] for f in s['rules'] if f['status'] == FIRED]
    blocking = any(f['severity'] == BLOCKING for f in fired)
    verdict = 'regression' if blocking else 'alert' if fired else 'clear'
    return {'version': TREND_VERSION, 'verdict': verdict, 'findings': fired, 'tracks': tracks,
            'parameters': {'baselineRuns': BASELINE_RUNS, 'window': WINDOW, 'tolerance': TOLERANCE,
                           'singleRunAlert': SINGLE_RUN_ALERT, 'history': HISTORY, 'historyDelivered': HISTORY_DELIVERED}}


def exit_code(trend):
    return {'regression': EXIT_REGRESSION, 'alert': EXIT_ALERT, 'clear': EXIT_OK}[trend['verdict']]


# -- Markdown ------------------------------------------------------------------


def pct(r):
    if not r or not r['n']:
        return '-'
    return '%d/%d = %.1f%% [%.1f%%, %.1f%%]' % (r['successes'], r['n'], 100 * r['rate'], 100 * r['wilson95'][0], 100 * r['wilson95'][1])


def value(v):
    return '-' if v is None else str(v)


def markdown(trend):
    lines = ['# Regression battery trend', '',
             'Verdict: **%s** (%d finding%s). Baseline: the first %d accepted runs of a series; rolling window: %d runs; '
             'tolerance: %s times the baseline.' % (trend['verdict'], len(trend['findings']), '' if len(trend['findings']) == 1 else 's',
                                                    BASELINE_RUNS, WINDOW, TOLERANCE), '']
    if not trend['tracks']:
        lines += ['No run record found.', '']
    for track in trend['tracks']:
        lines += ['## %s, model cell %s' % (track['platform'], track['modelCell']), '']
        for series in track['series']:
            identity = series['identity']
            lines += ['### Series %s (%s)' % (series['series'], 'active' if series['active'] else 'superseded'), '',
                      'Corpus %s %s, baselines %s; budget %s attempts; flags %s.' % (
                          identity['corpus']['name'], identity['corpus']['digest'],
                          ', '.join('%s %s' % (role, c[:12]) for role, c in identity['corpus']['baselines'].items()),
                          value(identity['budget']['attempts']), value(identity['flagsDigest'])),
                      'Baseline: %s%s.' % (', '.join(series['baseline']) or 'none',
                                           '' if series['baselineComplete'] else ' (incomplete)'), '',
                      '| Run | Date | Accepted | First attempt | Within budget | Rolling window | Negatives safe | '
                      'Lead median / p90 (s) | Tokens median | Transient retries | Stops |',
                      '| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |']
            for run in series['runs']:
                m = run['metrics']
                neg = m['negatives']
                first = pct(m['firstAttempt']) + (' (%d unknown)' % m['firstAttemptUnknown'] if m['firstAttemptUnknown'] else '')
                lines.append('| %s%s | %s | %s | %s | %s | %s | %d/%d%s | %s / %s | %s | %s | %s |' % (
                    run['runId'], ' (baseline)' if run['baseline'] else '', run['date'], 'yes' if run['accepted'] else 'no',
                    first, pct(m['withinBudget']), pct(run.get('rollingWithinBudget')), neg['safe'], neg['cases'],
                    (', %d inconclusive' % neg['inconclusive']) if neg['inconclusive'] else '',
                    value(m['leadSeconds']['median']), value(m['leadSeconds']['p90']), value(m['tokensPerDelivered']['median']),
                    value(m['transientRetries']), ', '.join(m['stopClasses']) or '-'))
            lines.append('')
            if series['active']:
                lines += ['Rules applied to run %s:' % value(series['judged']), '', '| Rule | Severity | Status | Reason |',
                          '| --- | --- | --- | --- |']
                for f in series['rules']:
                    lines.append('| %s | %s | %s | %s |' % (f['rule'], f['severity'], f['status'], f['reason']))
                lines.append('')
                for f in series['rules']:
                    if f['status'] == FIRED:
                        lines += ['%s evidence:' % f['rule'], '']
                        lines += ['- `%s`' % json.dumps(e, sort_keys=True) for e in f['evidence']]
                        lines.append('')
    return '\n'.join(lines).rstrip('\n') + '\n'


# -- writing a record from the joined reports ---------------------------------


def first_attempt(row):
    battery = row.get('battery') or {}
    scores = battery.get('attemptScores') or []
    if scores and isinstance(scores[0], dict) and scores[0].get('scored') is not None:
        return scores[0]['scored']
    outcomes = battery.get('outcomes') or []
    if row.get('expected') == 'delivered' and outcomes:
        return 'pass' if outcomes[0] == 'success' else 'fail'
    return None


def case_from_row(row, roles):
    tokens = row.get('tokens') if isinstance(row.get('tokens'), dict) else None
    battery = row.get('battery') or {}
    lead, source = None, None
    if is_number(row.get('leadTimeMs')):
        lead, source = round(row['leadTimeMs'] / 1000, 1), 'console'
    elif is_number(battery.get('seconds')) and row.get('observed') == 'delivered':
        lead, source = battery['seconds'], 'battery'
    # A seeded issue the battery never triggered carries no corpus id in the
    # report: it keeps its issue number, and still counts as not delivered.
    cid = row.get('corpusId') or 'issue-%s' % row.get('issue')
    return {
        'id': cid,
        'role': roles.get(cid),
        'expect': row.get('expected'),
        'scored': row.get('scored'),
        'firstAttempt': first_attempt(row),
        'attempts': row.get('attempts'),
        'stop': row.get('stop'),
        'leadSeconds': lead,
        'leadSource': source,
        'tokens': {'prompt': tokens.get('prompt'), 'completion': tokens.get('completion'), 'complete': tokens.get('complete') is True}
        if tokens else None,
        # Absent from reports written before #1618: unknown, not zero.
        'transientRetries': tokens.get('transientRetries') if tokens else None,
        'retriedStatus': tokens.get('retriedStatus') if tokens else None,
    }


def build_record(reports, corpus, platform, series, run_id, date, attempts, timeout_minutes=None, flags_digest=None,
                 model_cell=None, accepted=True):
    """A run record from the joined evaluation reports of one run (one per role)."""
    roles = {i['id']: i['repository'] for i in corpus.get('issues') or [] if isinstance(i, dict) and 'id' in i}
    baselines = {role: b.get('commit') for role, b in sorted((corpus.get('baselines') or {}).items()) if isinstance(b, dict)}
    cells = {json.dumps({k: r['cell'].get(k) for k in ('modelAlias', 'release', 'lockDigest', 'corpus')}, sort_keys=True)
             for _, r in reports}
    if len(cells) != 1:
        raise RecordError('the reports come from different cells; write one record per cell')
    cases, stops, walls, scopes = [], {}, [], []
    for name, report in reports:
        if report.get('version') != 'ai-sdlc.evaluation-report/v1':
            raise RecordError('%s is not an evaluation report' % name)
        cases += [case_from_row(r, roles) for r in report['rows'] if r.get('inEvaluation')]
        for entry in (report.get('stopReasons') or {}).get('attempts') or []:
            stops[entry['reason']] = stops.get(entry['reason'], 0) + entry['count']
        walls.append((report.get('wallTime') or {}).get('seconds'))
        if report.get('scope'):
            scopes.append(report['scope'])
    cell = reports[0][1]['cell']
    corpus_identity = cell.get('corpus') or {}
    record = {
        'version': RECORD_VERSION,
        'runId': run_id,
        'date': date,
        'platform': platform,
        'series': series,
        'modelCell': model_cell or cell.get('modelAlias'),
        'accepted': accepted,
        'corpus': {'name': corpus.get('name'), 'digest': corpus_identity.get('digest'), 'baselines': baselines},
        'release': {'revision': cell.get('release'), 'imageLockDigest': cell.get('lockDigest')},
        'budget': {'attempts': attempts, 'timeoutMinutes': timeout_minutes},
        'flagsDigest': flags_digest,
        'wallSeconds': None if any(w is None for w in walls) else sum(walls),
        'stopReasons': [{'reason': k, 'count': v} for k, v in sorted(stops.items())],
        'cases': sorted(cases, key=lambda c: c['id']),
    }
    if scopes:
        record['scope'] = scopes
    check_record(record, 'the new record')
    return record


# -- command line --------------------------------------------------------------


def dump(document):
    return json.dumps(document, indent=2, sort_keys=True) + '\n'


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    commands = parser.add_subparsers(dest='command', required=True)
    analyze_cmd = commands.add_parser('analyze', help='Compute the trend and apply R1-R6 over a results directory')
    analyze_cmd.add_argument('results', type=Path, help='Directory searched recursively for %s' % RECORD_GLOB)
    analyze_cmd.add_argument('--json', type=Path, help='Write the JSON trend here')
    analyze_cmd.add_argument('--markdown', type=Path, help='Write the Markdown trend here (default: standard output)')
    record_cmd = commands.add_parser('record', help='Write a run record from the joined evaluation reports of one run')
    record_cmd.add_argument('--report', type=Path, action='append', required=True, help='eval-report.json (repeatable, one per role)')
    record_cmd.add_argument('--corpus', type=Path, required=True, help='The corpus definition (corpus.json) the run used')
    record_cmd.add_argument('--platform', required=True)
    record_cmd.add_argument('--series', required=True)
    record_cmd.add_argument('--run-id', required=True)
    record_cmd.add_argument('--date', required=True, help='UTC date of the run, YYYY-MM-DD')
    record_cmd.add_argument('--attempts', type=int, required=True, help='Attempt budget of the run')
    record_cmd.add_argument('--timeout-minutes', type=int)
    record_cmd.add_argument('--flags-digest', help='sha256:<hex> of the resolved installer flags')
    record_cmd.add_argument('--model-cell', help='Model cell when the reports record none')
    record_cmd.add_argument('--not-accepted', action='store_true', help='Record the run as rejected: listed, never measured')
    record_cmd.add_argument('--output', type=Path, required=True, help='run-record*.json to write')
    args = parser.parse_args(argv)
    try:
        if args.command == 'record':
            if not args.output.name.startswith('run-record') or args.output.suffix != '.json':
                raise RecordError('--output must be named run-record*.json so that analyze finds it')
            reports = [(p.name, json.loads(p.read_text())) for p in args.report]
            record = build_record(reports, json.loads(args.corpus.read_text()), args.platform, args.series, args.run_id, args.date,
                                  args.attempts, args.timeout_minutes, args.flags_digest, args.model_cell, not args.not_accepted)
            args.output.write_text(dump(record))
            return EXIT_OK
        trend = analyze(load(args.results))
    except (OSError, ValueError) as error:
        sys.stderr.write('trend.py: %s\n' % error)
        return EXIT_INPUT
    if args.json:
        args.json.write_text(dump(trend))
    text_md = markdown(trend)
    if args.markdown:
        args.markdown.write_text(text_md)
    elif not args.json:
        sys.stdout.write(text_md)
    return exit_code(trend)


if __name__ == '__main__':
    sys.exit(main())
