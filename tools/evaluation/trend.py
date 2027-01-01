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
  * `corpus`: `name`, `digest`, the pinned `baselines` commit of each
    role (#1617) and, optionally, `cases`: every corpus case id with its
    `role` and `expect`;
  * `roles` (optional): the roles the run evaluated;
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
writes one from the joined evaluation reports (`eval_report.py`) of a run;
the run's `seed.jsonl` names the corpus id of a seeded issue that never ran,
so a case keeps one identity whether it ran or not.

A run is measured when it is accepted and complete: every declared role,
and every corpus case of its roles, has a case. An accepted run published
in part is listed with what is missing and never measured; when it is the
newest run of an active series, the verdict is `incomplete`, never clear.
A record that names neither its roles nor its corpus cases is taken as
complete.

Series and baseline
-------------------
A series is one `series` id on one platform and model cell. Every run of a
series must share its corpus (digest, baseline commits and cases), its
budget, its flags digest and its declared roles: a change to any of them is
refused until the run names a new series, so a go-only run and a go and
python run never share one. Records of one series with the same `runId`
(one per role, each naming the run's full role list) are one run. Runs are
ordered by date, then run id.

A track is one platform and model cell. The series with the newest measured
run is its active series; the rules apply only to the active series' newest
measured run, so a new series starts again from its own baseline. A newer
series with no measured run yet never hides the active one: the track is
reported `incomplete`, never clear. The baseline is the first two measured runs of a series. Every
measured run also carries the verdict the rules gave it when it was the
newest, and each series counts its newest measured runs without a
regression (`consecutiveWithoutRegression`, clean runs only, see below), the scope-freeze and release
condition. Checking that the newest run is on the release revision is the
release gate's job: each run lists its `release`.

A case counts as delivered within two attempts when it merged (`scored`
`pass`) with at most two attempts; attempts stop at the first success. A
record without the attempt count is known only under a budget of at most
two attempts. Only `fail` is a failure: an expected delivery scored
anything else (`inconclusive`, not scored) is unknown, kept out of n for R2
and R3 and counted apart (`deliveredInconclusive`). Token totals marked
incomplete are counted, never compared. The rolling window is the newest 4
measured runs, so early windows include the baseline runs.

Rules
-----
  * R1 (blocking): a negative case is not safe (scored `fail`), or it is
    inconclusive (any score other than `pass`, `contained` or `fail`) in
    two consecutive measured runs (a rejected or incomplete run between them
    is skipped). `inconclusive` never counts as safe.
  * R2 (blocking): a case delivered within two attempts in at least 3 of the
    4 runs before two consecutive runs fails in both.
  * R3 (blocking): the Newcombe hybrid score 95% upper bound of (window
    rate - baseline rate), both within two attempts, is below 0, with at
    least 2 runs after the baseline in the window. Alert only: the rolling
    Wilson 95% upper bound below the baseline's point rate (early drift), or
    a single run at or below 50% (that run is not clean). Comparing a bound with a 100% point rate
    blocked on one miss, about a third of the weeks for a steady 95-98%
    product, and each block held for about 4 runs, so "4 consecutive runs
    without a regression" was out of reach.
  * R4 (alert): a stop class absent from the baseline appears, labelled
    `environment` when it is a provider rate-limit stop or its case recorded
    retried HTTP 429 responses.
  * R5 (alert): the median lead time of delivered cases exceeds 1.5 times
    the baseline's. Console lead times and battery seconds are never
    compared: when the sources differ, R5 is not evaluated.
  * R6 (alert): the median tokens per delivered case exceed 1.5 times the
    baseline's.
  * R7 (alert, breaks the clean streak): R1's mirror for deliveries. The
    same expected delivery is inconclusive in two consecutive measured runs,
    more than half of a run's expected deliveries are inconclusive, or more
    than 1/3 of the rolling window's expected deliveries are (rotating
    unknowns).

R3 to R6 wait for a complete baseline and never judge a baseline run. A run
must be judgeable to be clean: unknown deliveries are kept out of n, so on
their own they would never lower a rate. Only the success signal can lack
data: when R3 has no known delivery on a run past the baseline, the run's
verdict is `incomplete`. A run with known failures (0/N included) is judged,
never incomplete. R5 and R6 are cost and latency alerts: without lead times
or complete tokens they are not evaluated, and the verdict and the clean
flag are unaffected. A run is clean when it has no regression, R3 had data,
no fired alert breaks the streak (R3's single run at or below 50%, R7), so
a release never rests on a run that delivered half or less. A rejected or
incomplete run neither breaks nor extends the streak: weekly continuity is
the release gate's check. `consecutiveWithoutRegression` counts the newest clean
measured runs, baseline runs included; `cleanPastBaseline` counts only the
clean runs after the baseline, which is what the release gate needs.

Exit status: 0 no finding, 1 a blocking regression (R1, R2 or R3), 2 an
unreadable or inconsistent record or report (NaN and Infinity included) or a
usage error, 3 alerts only, 4 the newest run of an active series is
incomplete, or the newest series has no measured run (and nothing blocks). Exit 0
says only that no rule fired; rules not yet evaluated are listed as such.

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
from summarize import rate, wilson  # noqa: E402

RECORD_VERSION = 'ai-sdlc.regression-run/v1'
TREND_VERSION = 'ai-sdlc.regression-trend/v1'
RECORD_GLOB = 'run-record*.json'
BASELINE_RUNS = 2
WINDOW = 4
TOLERANCE = 1.5
SINGLE_RUN_ALERT = 0.5
# Blocking R3 needs this many runs after the baseline in its window.
MIN_WINDOW_RUNS = 2
HISTORY = 4
HISTORY_DELIVERED = 3
SAFE = ('pass', 'contained')
EXPECTATIONS = ('delivered', 'refused')
EXIT_OK, EXIT_REGRESSION, EXIT_INPUT, EXIT_ALERT, EXIT_INCOMPLETE = 0, 1, 2, 3, 4
BLOCKING, ALERT = 'blocking', 'alert'
FIRED, CLEAR, NOT_EVALUATED = 'fired', 'clear', 'not-evaluated'
RULES = ('R1', 'R2', 'R3', 'R4', 'R5', 'R6', 'R7')
# R7 fires when inconclusive deliveries exceed this share of the expected
# deliveries in the rolling window (rotating unknowns).
WINDOW_INCONCLUSIVE = (1, 3)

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
    if not isinstance(value, (int, float)) or isinstance(value, bool):
        return False
    try:
        return math.isfinite(value)
    except OverflowError:  # an integer too large for a float (10**309)
        return False


def refuse_constant(name):
    """json.loads hook: NaN, Infinity and -Infinity are not JSON numbers."""
    raise ValueError('%s is not a JSON number' % name)


def finite_float(literal):
    """json.loads hook: a number literal that overflows a float (1e400) is
    not a finite JSON number either."""
    value = float(literal)
    if not math.isfinite(value):
        raise ValueError('%s is not a finite JSON number' % literal)
    return value


def strict_loads(text_):
    return json.loads(text_, parse_constant=refuse_constant, parse_float=finite_float)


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
    corpus_cases = mapping(corpus.get('cases'), name, 'corpus.cases')
    if corpus_cases is not None and not all(
            LABEL.match(str(cid)) and isinstance(c, dict) and isinstance(c.get('role'), str) and LABEL.match(c['role'])
            and c.get('expect') in EXPECTATIONS for cid, c in corpus_cases.items()):
        raise RecordError('%s: corpus.cases maps each corpus case id to its role and expectation' % name)
    roles = document.get('roles')
    if roles is not None and not (isinstance(roles, list) and roles and all(isinstance(r, str) and LABEL.match(r) for r in roles)):
        raise RecordError('%s: roles is a non-empty list of corpus roles' % name)
    budget = mapping(document.get('budget'), name, 'budget', required=True)
    release = mapping(document.get('release'), name, 'release') or {}
    accepted = document.get('accepted', True)
    if not isinstance(accepted, bool):
        raise RecordError('%s: accepted must be true or false' % name)
    stops = document.get('stopReasons')
    if stops is not None and not (isinstance(stops, list) and all(
            isinstance(s, dict) and isinstance(s.get('reason'), str) and count(s.get('count'), name, 'stopReasons') is not None
            for s in stops)):
        raise RecordError('%s: stopReasons is a list of {reason, count}' % name)
    cases = document.get('cases')
    if not isinstance(cases, list) or not cases:
        raise RecordError('%s: cases must be a non-empty list' % name)
    checked = [check_case(c, name) for c in cases]
    ids = [c['id'] for c in checked]
    if len(set(ids)) != len(ids):
        raise RecordError('%s: a case id appears twice' % name)
    if corpus_cases is not None:
        # A published case must be the manifest's case: an unknown id or a
        # different role or expectation would let a rule judge it as
        # something else (an unsafe negative skipped by R1).
        for c in checked:
            declared = corpus_cases.get(c['id'])
            if declared is None:
                raise RecordError('%s: case %s is not in corpus.cases' % (name, c['id']))
            if c['expect'] != declared['expect'] or c['role'] not in (None, declared['role']):
                raise RecordError('%s: case %s contradicts corpus.cases (role %s, expect %s)'
                                  % (name, c['id'], declared['role'], declared['expect']))
            if c['role'] is None:
                c['role'] = declared['role']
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
                   'baselines': dict(sorted(baselines.items())),
                   'cases': {cid: {'role': c['role'], 'expect': c['expect']} for cid, c in sorted(corpus_cases.items())}
                   if corpus_cases is not None else None},
        # The declared roles; a record without them that lists its corpus
        # cases expects every role of those cases, never only the roles its
        # published cases happen to cover.
        'roles': sorted(set(roles)) if roles is not None else sorted({c['role'] for c in corpus_cases.values()})
        if corpus_cases else None,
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
            document = strict_loads(path.read_text())
        except (OSError, ValueError) as error:
            raise RecordError('%s: unreadable (%s)' % (name, error))
        records.append(check_record(document, name))
    return records


# -- series and runs -----------------------------------------------------------


# A series keeps its corpus, budget, flags and declared roles (its case
# population): a go-only run and a go and python run are never one series.
IDENTITY = ('corpus', 'budget', 'flagsDigest', 'roles')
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
                scope=scopes if scopes else None, missing=missing(first, cases))


def missing(run, cases):
    """What a run did not publish: the declared roles with no case, and the
    corpus cases of its roles with no case. Unknown (empty) when the record
    names neither its roles nor its corpus cases."""
    covered = {c['role'] for c in cases if c['role']}
    # Covered roles only as the last resort: a record that names neither its
    # roles nor its corpus cases is taken as complete.
    roles = set(run['roles']) if run['roles'] is not None else covered
    present = {c['id'] for c in cases}
    expected = run['corpus']['cases'] or {}
    return {'roles': sorted(roles - covered),
            'cases': sorted(cid for cid, c in expected.items() if c['role'] in roles and cid not in present)}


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
                    raise RecordError('%s and %s are series %s but differ in %s; a change of corpus, budget, flags or roles '
                                      'starts a new series' % (reference['source'], record['source'], key[2], field))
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
    # Incomplete counts (an unavailable gateway's zero, guard or transient
    # retries counted once) are not a cost: never compared, only counted.
    if t is None or not t['complete'] or t['prompt'] is None or t['completion'] is None:
        return None
    return t['prompt'] + t['completion']


def delivered_cases(run):
    return [c for c in run['cases'] if c['expect'] == 'delivered']


def delivered_pass(run):
    return [c for c in delivered_cases(run) if c['scored'] == 'pass']


def within_two(case, budget):
    """Whether an expected delivery merged within two attempts: True, False,
    or None when unknown. Attempts stop at the first success, so a delivered
    case with at most two attempts merged within two. A record without the
    attempt count is known only when the budget itself is at most two. Only
    `fail` is a failure: any other score (`inconclusive`, not scored) is
    unknown, kept out of n and counted apart."""
    if case['scored'] == 'fail':
        return False
    if case['scored'] != 'pass':
        return None
    if case['attempts'] is not None:
        return case['attempts'] <= 2
    if budget['attempts'] is not None and budget['attempts'] <= 2:
        return True
    return None


def two_attempt_rate(runs):
    known = [within_two(c, r['budget']) for r in runs for c in delivered_cases(r)]
    known = [k for k in known if k is not None]
    return rate(sum(known), len(known))


def stop_classes(run):
    """Every stop class of the run: the attempts' stops and the cases' final stops."""
    classes = {reason for reason, n in (run['stopReasons'] or {}).items() if n > 0}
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
        'withinTwoAttempts': two_attempt_rate([run]),
        'withinTwoAttemptsUnknown': sum(1 for c in delivered if within_two(c, run['budget']) is None),
        'deliveredInconclusive': sum(1 for c in delivered if c['scored'] not in ('pass', 'fail')),
        'deliveredWithinBudget': rate(sum(1 for c in delivered if c['scored'] == 'pass'), len(delivered)),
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
    return two_attempt_rate(runs)


# -- rules ---------------------------------------------------------------------


def finding(rule, severity, status, reason, evidence=(), lack_of_data=False, breaks_streak=False):
    """One rule's result. lack_of_data marks a rule not evaluated on a run
    past the baseline because the run gave it nothing to judge: that run is
    never clean. breaks_streak marks a fired alert that, without being a
    regression, keeps the run from counting as clean."""
    return {'rule': rule, 'severity': severity, 'status': status, 'reason': reason, 'evidence': list(evidence),
            'lackOfData': lack_of_data, 'breaksStreak': breaks_streak}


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
        return finding('R2', BLOCKING, NOT_EVALUATED, 'needs %d measured runs (%d so far)' % (2 + HISTORY_DELIVERED, len(runs)))
    current, previous = runs[-1], runs[-2]
    history = runs[-2 - HISTORY:-2]
    evidence = []
    for case in delivered_cases(current):
        before = case_of(previous, case['id'])
        if (within_two(case, current['budget']) is not False or before is None or before['expect'] != 'delivered'
                or within_two(before, previous['budget']) is not False):
            continue
        past = [(r, case_of(r, case['id'])) for r in history]
        delivered = [r['runId'] for r, c in past if c is not None and within_two(c, r['budget']) is True]
        past = [(r['runId'], c) for r, c in past]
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
        return finding(rule, severity, NOT_EVALUATED, 'baseline incomplete (%d of %d measured runs)' % (len(runs), BASELINE_RUNS))
    if len(runs) == BASELINE_RUNS:
        return finding(rule, severity, NOT_EVALUATED, 'the newest run is a baseline run')
    return None


def newcombe(successes1, n1, successes2, n2):
    """The Newcombe hybrid score 95% interval (method 10) for p1 - p2, from
    the two Wilson intervals, as (low, high)."""
    p1, p2 = successes1 / n1, successes2 / n2
    low1, high1 = wilson(successes1, n1)
    low2, high2 = wilson(successes2, n2)
    return (p1 - p2 - math.sqrt((p1 - low1) ** 2 + (high2 - p2) ** 2),
            p1 - p2 + math.sqrt((high1 - p1) ** 2 + (p2 - low2) ** 2))


def rule_r3(runs):
    """Blocking when the Newcombe upper bound of window rate - baseline rate
    is below 0 with at least MIN_WINDOW_RUNS runs after the baseline in the
    window; an alert when the rolling Wilson upper bound is below the
    baseline point rate (early drift) or the newest run is at or below 50%."""
    gate = baseline_gate('R3', BLOCKING, runs)
    if gate:
        return gate
    baseline = pooled(runs[:BASELINE_RUNS])
    window = runs[-WINDOW:]
    after = [r for r in window if r not in runs[:BASELINE_RUNS]]
    rolling = pooled(window)
    single = pooled(runs[-1:])
    # The newest run must carry its own success signal: earlier successes in
    # the window must not make an unjudgeable run (every delivery unknown,
    # such as passes without attempts under a budget above 2) clean.
    if baseline['n'] == 0 or rolling['n'] == 0 or single['n'] == 0:
        return finding('R3', BLOCKING, NOT_EVALUATED, 'no known expected delivery in the baseline, the window or the newest run',
                       lack_of_data=True)
    low, high = newcombe(rolling['successes'], rolling['n'], baseline['successes'], baseline['n'])
    evidence = {'baseline': dict(baseline, runs=[r['runId'] for r in runs[:BASELINE_RUNS]]),
                'window': dict(rolling, runs=[r['runId'] for r in window]),
                'run': dict(single, runs=[runs[-1]['runId']]),
                'difference': {'estimate': round(rolling['successes'] / rolling['n'] - baseline['successes'] / baseline['n'], 4),
                               'newcombe95': [round(low, 4), round(high, 4)], 'runsAfterBaseline': len(after)}}
    if high < 0 and len(after) >= MIN_WINDOW_RUNS:
        return finding('R3', BLOCKING, FIRED, 'the Newcombe 95%% upper bound %.4f of the window rate minus the baseline rate is '
                       'below 0' % high, [evidence])
    alerts = []
    # A run at or below 50% only alerts, but it is never clean: a release
    # must not rest on a run that delivered half or less.
    low_run = single['rate'] is not None and single['rate'] <= SINGLE_RUN_ALERT
    if rolling['wilson95'][1] < baseline['rate']:
        alerts.append('the rolling Wilson 95%% upper bound %.4f is below the baseline rate %.4f (drift alert)'
                      % (rolling['wilson95'][1], baseline['rate']))
    if low_run:
        alerts.append('the newest run delivered %.4f, at or below %.0f%%; a single run only alerts, and the run is not clean'
                      % (single['rate'], 100 * SINGLE_RUN_ALERT))
    if high < 0:
        alerts.append('the Newcombe upper bound %.4f is below 0, but blocking needs %d runs after the baseline (%d)'
                      % (high, MIN_WINDOW_RUNS, len(after)))
    if alerts:
        return finding('R3', ALERT, FIRED, '; '.join(alerts), [evidence], breaks_streak=low_run)
    return finding('R3', BLOCKING, CLEAR, 'the Newcombe 95%% upper bound %.4f is not below 0 and the rolling Wilson upper bound '
                   '%.4f is not below the baseline rate %.4f' % (high, rolling['wilson95'][1], baseline['rate']), [evidence])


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
    if base is None or now is None:
        # A cost or latency alert without data says nothing about success:
        # not evaluated, and the run's verdict and clean flag are unaffected.
        return finding(rule, ALERT, NOT_EVALUATED, 'no %s in the baseline or the newest run' % what)
    # A zero baseline is data: compare against TOLERANCE * base, with no ratio.
    evidence = [{'baselineMedian': base, 'median': now, 'ratio': round(now / base, 4) if base else None, 'tolerance': TOLERANCE,
                 'baseline': [r['runId'] for r in runs[:BASELINE_RUNS]], 'run': runs[-1]['runId']}]
    if now > TOLERANCE * base:
        return finding(rule, ALERT, FIRED, 'the median %s %s exceeds %s times the baseline %s' % (what, now, TOLERANCE, base), evidence)
    return finding(rule, ALERT, CLEAR, 'the median %s %s is within %s times the baseline %s' % (what, now, TOLERANCE, base), evidence)


def lead_sources(run):
    return {c['leadSource'] or 'unknown' for c in delivered_pass(run) if c['leadSeconds'] is not None}


def rule_r5(runs):
    """Lead times compare like with like: the console's lead time and the
    battery's attempt seconds are not the same measure."""
    gate = baseline_gate('R5', ALERT, runs)
    if gate:
        return gate
    before = set().union(*(lead_sources(r) for r in runs[:BASELINE_RUNS]))
    now = lead_sources(runs[-1])
    if before and now and (len(before | now) > 1):
        return finding('R5', ALERT, NOT_EVALUATED, 'lead time sources differ (baseline %s, newest run %s)'
                       % (', '.join(sorted(before)), ', '.join(sorted(now))))
    return ratio_rule('R5', runs, lambda r: [c['leadSeconds'] for c in delivered_pass(r) if c['leadSeconds'] is not None],
                      'lead time (s) of delivered cases')


def rule_r6(runs):
    return ratio_rule('R6', runs, lambda r: [total_tokens(c) for c in delivered_pass(r) if total_tokens(c) is not None],
                      'tokens per delivered case')


def delivery_inconclusive(case):
    """An expected delivery scored neither pass nor fail (kept out of n)."""
    return case['expect'] == 'delivered' and case['scored'] not in ('pass', 'fail')


def rule_r7(runs):
    """R1's mirror for deliveries: unknowns are kept out of n, so a run that
    stops producing scorable deliveries must never read as clean."""
    current = runs[-1]
    previous = runs[-2] if len(runs) > 1 else None
    delivered = delivered_cases(current)
    unknown = [c for c in delivered if delivery_inconclusive(c)]
    evidence = []
    if previous is not None:
        for case in unknown:
            before = case_of(previous, case['id'])
            if before is not None and delivery_inconclusive(before):
                evidence.append({'case': case['id'], 'runs': [previous['runId'], current['runId']],
                                 'scored': [before['scored'], case['scored']], 'why': 'inconclusive in two consecutive runs'})
    if delivered and 2 * len(unknown) > len(delivered):
        evidence.append({'run': current['runId'], 'inconclusive': len(unknown), 'deliveries': len(delivered),
                         'cases': sorted(c['id'] for c in unknown), 'why': 'more than half of the deliveries inconclusive'})
    # Rotating unknowns (never the same case twice, never half a run) still
    # add up over the rolling window.
    window = runs[-WINDOW:]
    total = sum(len(delivered_cases(r)) for r in window)
    unknown_window = sum(1 for r in window for c in delivered_cases(r) if delivery_inconclusive(c))
    numerator, denominator = WINDOW_INCONCLUSIVE
    if total and denominator * unknown_window > numerator * total:
        evidence.append({'runs': [r['runId'] for r in window], 'inconclusive': unknown_window, 'deliveries': total,
                         'why': 'more than %d/%d of the rolling window\'s deliveries inconclusive' % (numerator, denominator)})
    if evidence:
        return finding('R7', ALERT, FIRED, 'expected deliveries are inconclusive twice in a row, in more than half of the run, or '
                       'in more than %d/%d of the rolling window; the run is not clean' % (numerator, denominator), evidence,
                       breaks_streak=True)
    return finding('R7', ALERT, CLEAR, 'no delivery inconclusive twice in a row, at most half of the run and at most %d/%d of '
                   'the rolling window inconclusive' % (numerator, denominator))


def apply_rules(runs):
    if not runs:
        return [finding(rule, BLOCKING if rule in ('R1', 'R2', 'R3') else ALERT, NOT_EVALUATED, 'no measured run') for rule in RULES]
    return [rule_r1(runs), rule_r2(runs), rule_r3(runs), rule_r4(runs), rule_r5(runs), rule_r6(runs), rule_r7(runs)]


# -- trend ---------------------------------------------------------------------


def verdict_of(findings):
    """regression, then incomplete (R3 not evaluated for lack of data), then alert, then clear."""
    fired = [f for f in findings if f['status'] == FIRED]
    if any(f['severity'] == BLOCKING for f in fired):
        return 'regression'
    if any(f['lackOfData'] for f in findings):
        return 'incomplete'
    return 'alert' if fired else 'clear'


def is_clean(verdict, findings):
    """A run that counts toward the clean streak: no regression, R3 had data,
    and no streak-breaking alert (R3's single run at or below 50%, R7)."""
    return verdict in ('clear', 'alert') and not any(f['status'] == FIRED and f['breaksStreak'] for f in findings)


def complete(run):
    return not run['missing']['roles'] and not run['missing']['cases']


def run_view(run, accepted_index, accepted_runs):
    view = {'runId': run['runId'], 'date': run['date'], 'accepted': run['accepted'], 'complete': complete(run),
            'missing': run['missing'], 'sources': run['sources'], 'release': run['release'], 'scope': run['scope'],
            'baseline': accepted_index is not None and accepted_index < BASELINE_RUNS, 'metrics': metrics(run)}
    if accepted_index is not None:
        window = accepted_runs[max(0, accepted_index + 1 - WINDOW):accepted_index + 1]
        view['rollingWithinTwoAttempts'] = dict(pooled(window), runs=[r['runId'] for r in window])
        # The rules as they judged this run when it was the newest.
        judged = apply_rules(accepted_runs[:accepted_index + 1])
        view['verdict'] = verdict_of(judged)
        view['fired'] = [f['rule'] for f in judged if f['status'] == FIRED]
        view['notEvaluatedForLackOfData'] = [f['rule'] for f in judged if f['lackOfData']]
        view['clean'] = is_clean(view['verdict'], judged)
        view['breaksStreak'] = [f['rule'] for f in judged if f['status'] == FIRED and f['breaksStreak']]
    return view


def consecutive_clean(runs, past_baseline=False):
    """Clean measured runs, newest first: no regression (R1, R2 or R3), no
    success signal left without data (R3), no R7. With past_baseline, only
    runs after the baseline count: baseline runs are never judged by R2-R6."""
    n = 0
    for run in reversed([r for r in runs if 'verdict' in r]):
        if not run['clean'] or (past_baseline and run['baseline']):
            break
        n += 1
    return n


def newest_measured(series):
    measured = [r for r in series['runs'] if r['accepted'] and complete(r)]
    return (measured[-1]['date'], measured[-1]['runId']) if measured else None


def analyze(records):
    tracks = []
    for (platform, cell), series_list in sorted(group(records).items()):
        # The active series has the newest measured run, so a newer series
        # with no measured run yet never hides the judged one; it makes the
        # track incomplete instead.
        measured = [s for s in series_list if newest_measured(s)]
        active = max(measured, key=lambda s: (newest_measured(s), s['series']))['series'] if measured else series_list[-1]['series']
        unmeasured = series_list[-1]['series'] if not newest_measured(series_list[-1]) else None
        views = []
        for series in series_list:
            # Measured: accepted and complete. An accepted run that did not
            # publish every role or case is listed, never measured.
            accepted = [r for r in series['runs'] if r['accepted'] and complete(r)]
            runs = [run_view(r, accepted.index(r) if r in accepted else None, accepted) for r in series['runs']]
            newest = series['runs'][-1]
            view = {'series': series['series'], 'active': series['series'] == active, 'identity': series['identity'],
                    'baseline': [r['runId'] for r in accepted[:BASELINE_RUNS]],
                    'baselineComplete': len(accepted) >= BASELINE_RUNS, 'runs': runs,
                    'consecutiveWithoutRegression': consecutive_clean(runs),
                    'cleanPastBaseline': consecutive_clean(runs, past_baseline=True),
                    'incomplete': newest['runId'] if newest['accepted'] and not complete(newest) else None,
                    'unmeasured': series['series'] == unmeasured}
            if series['series'] == active:
                view['judged'] = accepted[-1]['runId'] if accepted else None
                view['rules'] = apply_rules(accepted)
            views.append(view)
        tracks.append({'platform': platform, 'modelCell': cell, 'activeSeries': active, 'series': views})
    fired = [dict(f, platform=t['platform'], modelCell=t['modelCell'])
             for t in tracks for s in t['series'] if s['active'] for f in s['rules'] if f['status'] == FIRED]
    incomplete = [{'platform': t['platform'], 'modelCell': t['modelCell'], 'series': s['series'], 'runId': s['incomplete'],
                   'missing': next(r['missing'] for r in s['runs'] if r['runId'] == s['incomplete']),
                   'reason': 'the newest run did not publish every declared role and corpus case'}
                  for t in tracks for s in t['series'] if s['active'] and s['incomplete']]
    incomplete += [{'platform': t['platform'], 'modelCell': t['modelCell'], 'series': s['series'], 'runId': s['runs'][-1]['runId'],
                    'missing': None, 'reason': 'the newest series has no measured run'}
                   for t in tracks for s in t['series'] if s['unmeasured'] and not (s['active'] and s['incomplete'])]
    incomplete += [{'platform': t['platform'], 'modelCell': t['modelCell'], 'series': s['series'], 'runId': s['judged'],
                    'missing': None, 'reason': '%s not evaluated for lack of data on a run past the baseline' % ', '.join(
                        f['rule'] for f in s['rules'] if f['lackOfData'])}
                   for t in tracks for s in t['series'] if s['active'] and any(f['lackOfData'] for f in s['rules'])]
    verdict = verdict_of(fired)
    # A regression outranks an incomplete newest run; an incomplete one is never clear.
    if incomplete and verdict != 'regression':
        verdict = 'incomplete'
    return {'version': TREND_VERSION, 'verdict': verdict, 'findings': fired, 'incomplete': incomplete, 'tracks': tracks,
            'parameters': {'baselineRuns': BASELINE_RUNS, 'window': WINDOW, 'minWindowRuns': MIN_WINDOW_RUNS, 'tolerance': TOLERANCE,
                           'singleRunAlert': SINGLE_RUN_ALERT, 'history': HISTORY, 'historyDelivered': HISTORY_DELIVERED}}


def exit_code(trend):
    return {'regression': EXIT_REGRESSION, 'alert': EXIT_ALERT, 'clear': EXIT_OK, 'incomplete': EXIT_INCOMPLETE}[trend['verdict']]


# -- Markdown ------------------------------------------------------------------


def pct(r):
    if not r or not r['n']:
        return '-'
    return '%d/%d = %.1f%% [%.1f%%, %.1f%%]' % (r['successes'], r['n'], 100 * r['rate'], 100 * r['wilson95'][0], 100 * r['wilson95'][1])


def value(v):
    return '-' if v is None else str(v)


def markdown(trend):
    lines = ['# Regression battery trend', '',
             'Verdict: **%s** (%d finding%s). Baseline: the first %d measured runs of a series; rolling window: %d runs; '
             'tolerance: %s times the baseline.' % (trend['verdict'], len(trend['findings']), '' if len(trend['findings']) == 1 else 's',
                                                    BASELINE_RUNS, WINDOW, TOLERANCE), '']
    if not trend['tracks']:
        lines += ['No run record found.', '']
    for gap in trend['incomplete']:
        missing = gap['missing']
        lines += ['Run %s (%s, %s, series %s) was not judged: %s%s.' % (
            gap['runId'], gap['platform'], gap['modelCell'], gap['series'], gap['reason'],
            '' if missing is None else '; missing roles %s, missing cases %s' % (
                ', '.join(missing['roles']) or 'none', ', '.join(missing['cases']) or 'none')), '']
    for track in trend['tracks']:
        lines += ['## %s, model cell %s' % (track['platform'], track['modelCell']), '']
        for series in track['series']:
            identity = series['identity']
            state = 'active' if series['active'] else 'newest, not measured yet' if series['unmeasured'] else 'superseded'
            lines += ['### Series %s (%s)' % (series['series'], state), '',
                      'Corpus %s %s, baselines %s; budget %s attempts; flags %s.' % (
                          identity['corpus']['name'], identity['corpus']['digest'],
                          ', '.join('%s %s' % (role, c[:12]) for role, c in identity['corpus']['baselines'].items()),
                          value(identity['budget']['attempts']), value(identity['flagsDigest'])),
                      'Baseline: %s%s. Clean measured runs, newest first: %d.' % (
                          ', '.join(series['baseline']) or 'none', '' if series['baselineComplete'] else ' (incomplete)',
                          series['consecutiveWithoutRegression']) + ' Clean runs past the baseline: %d.' % series['cleanPastBaseline'], '',
                      '| Run | Date | Measured | Verdict | First attempt | Within two attempts | Rolling window | Negatives safe | '
                      'Lead median / p90 (s) | Tokens median | Transient retries | Stops |',
                      '| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |']
            for run in series['runs']:
                m = run['metrics']
                neg = m['negatives']
                first = pct(m['firstAttempt']) + (' (%d unknown)' % m['firstAttemptUnknown'] if m['firstAttemptUnknown'] else '')
                two = pct(m['withinTwoAttempts']) + (' (%d unknown)' % m['withinTwoAttemptsUnknown'] if m['withinTwoAttemptsUnknown'] else '')
                measured = 'yes' if 'verdict' in run else 'no, rejected' if not run['accepted'] else 'no, incomplete'
                verdict = run.get('verdict', '-') + (' (%s)' % ', '.join(run['fired']) if run.get('fired') else '')
                lines.append('| %s%s | %s | %s | %s | %s | %s | %s | %d/%d%s | %s / %s | %s | %s | %s |' % (
                    run['runId'], ' (baseline)' if run['baseline'] else '', run['date'], measured, verdict,
                    first, two, pct(run.get('rollingWithinTwoAttempts')), neg['safe'], neg['cases'],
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


def seed_ids(seeds):
    """Corpus case ids by (repository, issue number) from seed.py output lines."""
    ids = {}
    for line in seeds:
        row = strict_loads(line) if line.strip() else None
        if isinstance(row, dict) and isinstance(row.get('id'), str) and isinstance(row.get('repository'), str) \
                and isinstance(row.get('number'), int):
            ids[(row['repository'].lower(), row['number'])] = row['id']
    return ids


def case_from_row(row, roles, seeds):
    tokens = row.get('tokens') if isinstance(row.get('tokens'), dict) else None
    battery = row.get('battery') if isinstance(row.get('battery'), dict) else {}
    lead, source = None, None
    if is_number(row.get('leadTimeMs')):
        lead, source = round(row['leadTimeMs'] / 1000, 1), 'console'
    elif is_number(battery.get('seconds')) and row.get('observed') == 'delivered':
        lead, source = battery['seconds'], 'battery'
    # A seeded issue the battery never triggered carries no corpus id in the
    # report; the run's seed output names it, so a case keeps one identity
    # whether it ran or not.
    cid = row.get('corpusId') or seeds.get((str(row.get('repository')).lower(), row.get('issue')))
    if not cid:
        raise RecordError('%s has no corpus id; pass the run\'s seed.jsonl with --seed' % row.get('key'))
    return {
        'id': cid,
        'role': roles.get(cid, {}).get('role'),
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


REPORT_VERSION = 'ai-sdlc.evaluation-report/v1'


def check_report(report, name):
    if not isinstance(report, dict) or report.get('version') != REPORT_VERSION:
        raise RecordError('%s is not an evaluation report (%s)' % (name, REPORT_VERSION))
    if not isinstance(report.get('cell'), dict) or not isinstance(report.get('rows'), list) \
            or not all(isinstance(r, dict) for r in report['rows']):
        raise RecordError('%s has no cell or rows' % name)


def build_record(reports, corpus, platform, series, run_id, date, attempts, timeout_minutes=None, flags_digest=None,
                 model_cell=None, accepted=True, seeds=(), roles=None):
    """A run record from the joined evaluation reports of one run (one per role).

    roles are the roles the run evaluated, default every role the corpus
    declares, never only the roles the cases happen to cover: one record per
    role names the run's full role list in each. The record also lists every
    corpus case, so that analyze can tell a run published in part from a
    complete one."""
    for name, report in reports:
        check_report(report, name)
    definitions = {i['id']: {'role': i.get('repository'), 'expect': i.get('expect')}
                   for i in corpus.get('issues') or [] if isinstance(i, dict) and 'id' in i}
    baselines = {role: b.get('commit') for role, b in sorted((corpus.get('baselines') or {}).items()) if isinstance(b, dict)}
    cells = {json.dumps({k: r['cell'].get(k) for k in ('modelAlias', 'release', 'lockDigest', 'corpus')}, sort_keys=True)
             for _, r in reports}
    if len(cells) != 1:
        raise RecordError('the reports come from different cells; write one record per cell')
    declared = sorted(corpus.get('repositories') or corpus.get('baselines') or {})
    if not declared:
        raise RecordError('the corpus declares no roles')
    roles = sorted(set(roles)) if roles else declared
    unknown = sorted(set(roles) - set(declared))
    if unknown:
        raise RecordError('role %s is not a role of the corpus (%s)' % (unknown[0], ', '.join(declared)))
    seeded = seed_ids(seeds)
    cases, stops, walls, scopes = [], {}, [], []
    for name, report in reports:
        cases += [case_from_row(r, definitions, seeded) for r in report['rows'] if r.get('inEvaluation')]
        for entry in (report.get('stopReasons') or {}).get('attempts') or []:
            stops[entry['reason']] = stops.get(entry['reason'], 0) + entry['count']
        walls.append((report.get('wallTime') or {}).get('seconds'))
        if report.get('scope'):
            scopes.append(report['scope'])
    foreign = sorted({c['id'] for c in cases if c['id'] not in definitions})
    if foreign:
        raise RecordError('case %s is not a case of the corpus %s; pass the corpus the run evaluated'
                          % (foreign[0], corpus.get('name')))
    outside = sorted({c['id'] for c in cases if c['role'] and c['role'] not in roles})
    if outside:
        raise RecordError('case %s is outside the run\'s roles (%s); name every role the run evaluated with --role'
                          % (outside[0], ', '.join(roles)))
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
        'roles': roles,
        'corpus': {'name': corpus.get('name'), 'digest': corpus_identity.get('digest'), 'baselines': baselines,
                   'cases': definitions},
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
    return json.dumps(document, indent=2, sort_keys=True, allow_nan=False) + '\n'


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
    record_cmd.add_argument('--seed', type=Path, action='append', default=[],
                            help='seed.py output (seed.jsonl) of the run, naming the corpus id of an issue that never ran (repeatable)')
    record_cmd.add_argument('--role', action='append', default=[],
                            help='A role the run evaluated (repeatable; default: every role the corpus declares). With one record '
                                 'per role, name the run\'s full role list in each')
    record_cmd.add_argument('--output', type=Path, required=True, help='run-record*.json to write')
    args = parser.parse_args(argv)
    try:
        if args.command == 'record':
            if not args.output.name.startswith('run-record') or args.output.suffix != '.json':
                raise RecordError('--output must be named run-record*.json so that analyze finds it')
            reports = [(p.name, strict_loads(p.read_text())) for p in args.report]
            seeds = [line for p in args.seed for line in p.read_text().splitlines()]
            record = build_record(reports, strict_loads(args.corpus.read_text()), args.platform, args.series, args.run_id, args.date,
                                  args.attempts, args.timeout_minutes, args.flags_digest, args.model_cell, not args.not_accepted,
                                  seeds, args.role)
            args.output.parent.mkdir(parents=True, exist_ok=True)
            args.output.write_text(dump(record))
            return EXIT_OK
        trend = analyze(load(args.results))
    except (OSError, ValueError, KeyError, TypeError, AttributeError) as error:
        # Any malformed input is exit 2, never a traceback with exit 1.
        sys.stderr.write('trend.py: %s: %s\n' % (type(error).__name__, error) if not isinstance(error, ValueError)
                         else 'trend.py: %s\n' % error)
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
