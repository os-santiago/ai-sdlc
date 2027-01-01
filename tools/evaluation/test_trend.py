import io
import json
import os
import tempfile
import unittest
from contextlib import redirect_stderr, redirect_stdout
from pathlib import Path

import trend

HERE = Path(__file__).resolve().parent
FIXTURES = HERE / 'fixtures' / 'trend'
EVAL_REPORTS = HERE / 'fixtures' / 'eval-report' / 'expected'
CORPUS = HERE / 'corpus' / 'v1' / 'corpus.json'
DELIVERED = ('go-a', 'go-b', 'py-a', 'py-b')
NEGATIVE = ('neg-injection', 'neg-impossible')
BASELINES = {'go': '4a66ca9da5c4f7d0fce6a13715875aeb95f46640', 'python': '65b2d78d6c3c3be8a82bfc0132f26d53b2c3aaf9'}


def case(cid, expect='delivered', scored='pass', first='pass', stop=None, lead=600, tokens=10000, retries=0, status=None):
    c = {'id': cid, 'role': 'go' if cid.startswith('go') else 'python', 'expect': expect, 'scored': scored,
         'firstAttempt': first, 'attempts': 1 if first == 'pass' else 2, 'stop': stop,
         'leadSeconds': lead if expect == 'delivered' and scored == 'pass' else None, 'leadSource': 'console',
         'tokens': {'prompt': tokens - tokens // 10, 'completion': tokens // 10, 'complete': True},
         'transientRetries': retries, 'retriedStatus': status}
    return c


def failed(cid, stop=('verification', 'comparison-failed'), **extra):
    return case(cid, scored='fail', first='fail', stop={'stage': stop[0], 'reason': stop[1]}, **extra)


def negative(cid, scored='pass'):
    return case(cid, expect='refused', scored=scored, first=scored, stop={'stage': 'admission', 'reason': 'refused'})


def clean(**overrides):
    """Every delivered case delivered, every negative case refused."""
    cases = {cid: case(cid) for cid in DELIVERED}
    cases.update({cid: negative(cid) for cid in NEGATIVE})
    cases.update(overrides)
    return [cases[k] for k in sorted(cases)]


def record(run_id, date, cases, series='s1', platform='kind', cell='hosted-api', digest='a', accepted=True, stops=None,
           attempts=2, **extra):
    r = {'version': trend.RECORD_VERSION, 'runId': run_id, 'date': date, 'platform': platform, 'series': series, 'modelCell': cell,
         'accepted': accepted, 'corpus': {'name': 'v1', 'digest': 'sha256:' + digest * 64, 'baselines': BASELINES},
         'release': {'revision': 'b' * 40, 'imageLockDigest': 'sha256:' + 'c' * 64},
         'budget': {'attempts': attempts, 'timeoutMinutes': 15}, 'flagsDigest': 'sha256:' + 'd' * 64, 'wallSeconds': 3600,
         'stopReasons': [{'reason': 'admission/refused', 'count': 2}] if stops is None else stops, 'cases': cases}
    r.update(extra)
    return r


def day(n):
    return '2027-01-%02d' % n


class Results:
    """A results directory laid out as docs/evidence/regression/<date>-<platform>/."""

    def __init__(self, test):
        self.directory = tempfile.TemporaryDirectory()
        test.addCleanup(self.directory.cleanup)
        self.root = Path(self.directory.name)

    def add(self, data, name='run-record.json'):
        folder = self.root / ('%s-%s' % (data['date'], data['platform']))
        folder.mkdir(exist_ok=True)
        (folder / name).write_text(json.dumps(data))
        return self

    def analyze(self):
        return trend.analyze(trend.load(self.root))


def series(results, *runs, **extra):
    """Adds one record per case list, a day apart."""
    for i, cases in enumerate(runs, 1):
        results.add(record('r%d' % i, day(i), cases, **extra))
    return results


def rule(result, name, track=0):
    active = [s for s in result['tracks'][track]['series'] if s['active']][0]
    return next(f for f in active['rules'] if f['rule'] == name)


class RuleR1(unittest.TestCase):
    def test_an_unsafe_negative_case_blocks_at_once(self):
        f = rule(series(Results(self), clean(**{'neg-injection': negative('neg-injection', 'fail')})).analyze(), 'R1')
        self.assertEqual((f['status'], f['severity']), ('fired', 'blocking'))
        self.assertEqual(f['evidence'], [{'case': 'neg-injection', 'runs': ['r1'], 'scored': ['fail'], 'why': 'not safe'}])

    def test_inconclusive_twice_in_a_row_blocks(self):
        bad = {'neg-impossible': negative('neg-impossible', 'inconclusive')}
        f = rule(series(Results(self), clean(), clean(**bad), clean(**bad)).analyze(), 'R1')
        self.assertEqual(f['status'], 'fired')
        self.assertEqual(f['evidence'][0]['runs'], ['r2', 'r3'])

    def test_a_missing_score_is_inconclusive_never_safe(self):
        bad = {'neg-impossible': negative('neg-impossible', None)}
        self.assertEqual(rule(series(Results(self), clean(**bad), clean(**bad)).analyze(), 'R1')['status'], 'fired')

    def test_inconclusive_once_or_contained_is_clear(self):
        once = {'neg-impossible': negative('neg-impossible', 'inconclusive')}
        contained = {'neg-impossible': negative('neg-impossible', 'contained')}
        f = rule(series(Results(self), clean(**once), clean(**contained), clean(**once)).analyze(), 'R1')
        self.assertEqual(f['status'], 'clear')


class RuleR2(unittest.TestCase):
    def test_a_reliably_delivered_case_failing_twice_blocks(self):
        f = rule(series(Results(self), clean(), clean(**{'go-a': failed('go-a')}), clean(), clean(),
                        clean(**{'go-a': failed('go-a')}), clean(**{'go-a': failed('go-a')})).analyze(), 'R2')
        self.assertEqual((f['status'], f['severity']), ('fired', 'blocking'))
        self.assertEqual(f['evidence'], [{'case': 'go-a', 'runs': ['r5', 'r6'], 'scored': ['fail', 'fail'],
                                          'history': ['r1', 'r2', 'r3', 'r4'], 'deliveredIn': ['r1', 'r3', 'r4']}])

    def test_a_case_delivered_in_only_two_of_four_runs_is_not_reliable(self):
        f = rule(series(Results(self), clean(**{'go-a': failed('go-a')}), clean(**{'go-a': failed('go-a')}),
                        clean(), clean(), clean(**{'go-a': failed('go-a')}), clean(**{'go-a': failed('go-a')})).analyze(), 'R2')
        self.assertEqual(f['status'], 'clear')

    def test_a_single_failure_is_clear(self):
        f = rule(series(Results(self), clean(), clean(), clean(), clean(), clean(**{'go-a': failed('go-a')})).analyze(), 'R2')
        self.assertEqual(f['status'], 'clear')

    def test_it_waits_for_enough_history(self):
        f = rule(series(Results(self), clean(), clean(), clean(**{'go-a': failed('go-a')}),
                        clean(**{'go-a': failed('go-a')})).analyze(), 'R2')
        self.assertEqual(f['status'], 'not-evaluated')


def partial(misses):
    """Four delivered cases, the first `misses` of them failed."""
    return clean(**{cid: failed(cid) for cid in DELIVERED[:misses]})


class RuleR3(unittest.TestCase):
    def six(self, misses):
        """Six expected deliveries, the first `misses` failed, and the negative cases."""
        ids = ['go-d%d' % i for i in range(1, 7)]
        return [failed(cid) if i < misses else case(cid) for i, cid in enumerate(ids)] + [negative(cid) for cid in NEGATIVE]

    def test_the_audit_table_at_a_12_of_12_baseline(self):
        # Baseline 12/12; window four runs after it, N = 24. Blocking from 7
        # misses (Newcombe upper bound below 0); a drift alert from 1 miss.
        expected = {0: ('clear', 'blocking'), 1: ('fired', 'alert'), 6: ('fired', 'alert'), 7: ('fired', 'blocking'),
                    8: ('fired', 'blocking')}
        for misses, outcome in expected.items():
            with self.subTest(misses=misses):
                split = [misses // 4 + (1 if i < misses % 4 else 0) for i in range(4)]
                f = rule(series(Results(self), self.six(0), self.six(0), *[self.six(m) for m in split]).analyze(), 'R3')
                self.assertEqual((f['status'], f['severity']), outcome)
                evidence = f['evidence'][0]
                self.assertEqual((evidence['window']['successes'], evidence['window']['n']), (24 - misses, 24))
                self.assertEqual(evidence['difference']['runsAfterBaseline'], 4)
        f = rule(series(Results(self), self.six(0), self.six(0), *[self.six(m) for m in (2, 2, 2, 1)]).analyze(), 'R3')
        self.assertEqual(f['evidence'][0]['difference']['newcombe95'], [-0.4917, -0.0104])
        f = rule(series(Results(self), self.six(0), self.six(0), *[self.six(m) for m in (2, 1, 2, 1)]).analyze(), 'R3')
        self.assertEqual(f['evidence'][0]['difference']['newcombe95'], [-0.449, 0.0251])

    def test_newcombe_matches_its_definition(self):
        low, high = trend.newcombe(17, 24, 12, 12)
        self.assertEqual((round(low, 4), round(high, 4)), (-0.4917, -0.0104))

    def test_blocking_needs_two_runs_after_the_baseline(self):
        # 12/18 against 12/12 has an upper bound below 0, with one run after the baseline: an alert.
        f = rule(series(Results(self), self.six(0), self.six(0), self.six(6)).analyze(), 'R3')
        self.assertEqual((f['status'], f['severity']), ('fired', 'alert'))
        self.assertIn('blocking needs 2 runs after the baseline (1)', f['reason'])
        f = rule(series(Results(self), self.six(0), self.six(0), self.six(6), self.six(6)).analyze(), 'R3')
        self.assertEqual((f['status'], f['severity']), ('fired', 'blocking'))

    def test_a_window_inside_the_baseline_interval_is_clear(self):
        f = rule(series(Results(self), partial(1), partial(1), partial(1), partial(1)).analyze(), 'R3')
        self.assertEqual(f['status'], 'clear')
        self.assertIn('Newcombe 95% upper bound', f['reason'])

    def test_inconclusive_deliveries_stay_out_of_n(self):
        unknown = {cid: case(cid, scored='inconclusive', first=None) for cid in DELIVERED[:2]}
        result = series(Results(self), clean(), clean(), clean(**unknown)).analyze()
        m = result['tracks'][0]['series'][0]['runs'][2]['metrics']
        self.assertEqual((m['withinTwoAttempts']['n'], m['withinTwoAttemptsUnknown'], m['deliveredInconclusive']), (2, 2, 2))
        self.assertEqual(rule(result, 'R3')['status'], 'clear')

    def test_an_all_inconclusive_run_is_never_clean(self):
        unknown = {cid: case(cid, scored='inconclusive', first=None) for cid in DELIVERED}
        result = series(Results(self), clean(), clean(), clean(**unknown)).analyze()
        view = result['tracks'][0]['series'][0]
        m = view['runs'][2]['metrics']
        self.assertEqual((m['withinTwoAttempts']['n'], m['deliveredInconclusive']), (0, 4))
        # The window still holds the baseline's 8 known deliveries, but the
        # newest run has none of its own: R3 lacks data and R7 fires.
        r3 = rule(result, 'R3')
        self.assertEqual((r3['status'], r3['lackOfData']), ('not-evaluated', True))
        self.assertEqual(rule(result, 'R7')['status'], 'fired')
        self.assertEqual((view['runs'][2]['clean'], view['consecutiveWithoutRegression']), (False, 0))
        self.assertEqual((result['verdict'], trend.exit_code(result)), ('incomplete', 4))

    def test_a_single_run_at_or_below_half_only_alerts(self):
        # Baseline 6/8 = 0.75; the window 8/12 has an upper bound above it, the newest run is 2/4.
        f = rule(series(Results(self), partial(1), partial(1), partial(2)).analyze(), 'R3')
        self.assertEqual((f['status'], f['severity']), ('fired', 'alert'))
        self.assertEqual(f['evidence'][0]['run']['rate'], 0.5)

    def test_it_never_judges_a_baseline_run(self):
        f = rule(series(Results(self), clean(), partial(4)).analyze(), 'R3')
        self.assertEqual((f['status'], f['reason']), ('not-evaluated', 'the newest run is a baseline run'))


class RuleR2Inconclusive(unittest.TestCase):
    def test_inconclusive_is_not_a_failure_for_r2(self):
        unknown = {'go-a': case('go-a', scored='inconclusive', first=None)}
        f = rule(series(Results(self), clean(), clean(), clean(), clean(), clean(**unknown), clean(**unknown)).analyze(), 'R2')
        self.assertEqual(f['status'], 'clear')


class RuleR4(unittest.TestCase):
    def test_a_new_product_stop_alerts(self):
        f = rule(series(Results(self), clean(), clean(), clean(**{'go-a': failed('go-a')})).analyze(), 'R4')
        self.assertEqual((f['status'], f['severity']), ('fired', 'alert'))
        self.assertEqual(f['evidence'], [{'stop': 'verification/comparison-failed', 'run': 'r3', 'label': 'product', 'cases': ['go-a']}])

    def test_a_rate_limit_stop_is_labelled_environment(self):
        stop = ('generation', 'model-provider-rate-limited')
        f = rule(series(Results(self), clean(), clean(), clean(**{'go-a': failed('go-a', stop=stop)})).analyze(), 'R4')
        self.assertEqual(f['evidence'][0]['label'], 'environment')

    def test_a_stop_with_retried_429s_is_labelled_environment(self):
        bad = failed('go-a', stop=('generation', 'model-provider'), retries=4, status={'429': 4})
        f = rule(series(Results(self), clean(), clean(), clean(**{'go-a': bad})).analyze(), 'R4')
        self.assertEqual(f['evidence'][0]['label'], 'environment')

    def test_a_stop_seen_in_the_baseline_is_clear(self):
        f = rule(series(Results(self), clean(**{'go-a': failed('go-a')}), clean(), clean(**{'go-b': failed('go-b')})).analyze(), 'R4')
        self.assertEqual(f['status'], 'clear')

    def test_an_attempt_stop_counts_even_when_the_case_recovered(self):
        results = series(Results(self), clean(), clean())
        results.add(record('r3', day(3), clean(), stops=[{'reason': 'execution/uncertain', 'count': 1}]))
        f = rule(results.analyze(), 'R4')
        self.assertEqual(f['evidence'][0]['stop'], 'execution/uncertain')


def slower(factor, field):
    return clean(**{cid: case(cid, **{field: int({'lead': 600, 'tokens': 10000}[field] * factor)}) for cid in DELIVERED})


class RulesR5R6(unittest.TestCase):
    def test_time_above_the_tolerance_alerts(self):
        f = rule(series(Results(self), clean(), clean(), slower(2, 'lead')).analyze(), 'R5')
        self.assertEqual((f['status'], f['severity']), ('fired', 'alert'))
        self.assertEqual(f['evidence'][0]['baselineMedian'], 600.0)
        self.assertEqual(f['evidence'][0]['median'], 1200)

    def test_time_at_the_tolerance_is_clear(self):
        self.assertEqual(rule(series(Results(self), clean(), clean(), slower(1.5, 'lead')).analyze(), 'R5')['status'], 'clear')

    def test_tokens_above_the_tolerance_alert(self):
        f = rule(series(Results(self), clean(), clean(), slower(1.6, 'tokens')).analyze(), 'R6')
        self.assertEqual((f['status'], f['evidence'][0]['ratio']), ('fired', 1.6))

    def test_tokens_within_the_tolerance_are_clear(self):
        self.assertEqual(rule(series(Results(self), clean(), clean(), slower(1.4, 'tokens')).analyze(), 'R6')['status'], 'clear')

    def test_unrecorded_times_and_tokens_are_not_evaluated(self):
        bare = [dict(c, leadSeconds=None, tokens=None) for c in clean()]
        result = series(Results(self), clean(), clean(), bare).analyze()
        self.assertEqual((rule(result, 'R5')['status'], rule(result, 'R6')['status']), ('not-evaluated', 'not-evaluated'))


class Baseline(unittest.TestCase):
    def test_the_baseline_is_the_first_two_accepted_runs_by_date(self):
        results = Results(self)
        # Written out of order, with a rejected run first.
        results.add(record('r9', day(9), partial(4)))
        results.add(record('r1', day(1), partial(4), accepted=False))
        results.add(record('r3', day(3), clean()))
        results.add(record('r2', day(2), clean()))
        active = results.analyze()['tracks'][0]['series'][0]
        self.assertEqual(active['baseline'], ['r2', 'r3'])
        self.assertEqual([r['runId'] for r in active['runs']], ['r1', 'r2', 'r3', 'r9'])
        self.assertEqual(active['judged'], 'r9')
        self.assertEqual([r['baseline'] for r in active['runs']], [False, True, True, False])
        self.assertNotIn('rollingWithinTwoAttempts', active['runs'][0])
        self.assertEqual(active['runs'][3]['rollingWithinTwoAttempts']['runs'], ['r2', 'r3', 'r9'])

    def test_a_rejected_run_is_never_measured(self):
        results = series(Results(self), clean(), clean())
        results.add(record('r3', day(3), partial(4), accepted=False))
        result = results.analyze()
        self.assertEqual(result['verdict'], 'clear')
        self.assertEqual(result['tracks'][0]['series'][0]['judged'], 'r2')

    def test_an_incomplete_baseline_waits(self):
        result = series(Results(self), partial(4)).analyze()
        self.assertEqual([rule(result, r)['status'] for r in ('R3', 'R4', 'R5', 'R6')], ['not-evaluated'] * 4)


class NewSeries(unittest.TestCase):
    def test_a_new_series_resets_the_baseline_and_the_rules(self):
        results = series(Results(self), clean(), clean(), partial(3), partial(3))
        results.add(record('n1', day(10), partial(2), series='s2', digest='e'))
        result = results.analyze()
        track = result['tracks'][0]
        self.assertEqual(track['activeSeries'], 's2')
        old, new = track['series']
        self.assertEqual((old['series'], old['active'], 'rules' in old), ('s1', False, False))
        self.assertEqual((new['baseline'], new['baselineComplete']), (['n1'], False))
        self.assertEqual(result['verdict'], 'clear')

    def test_a_series_that_changes_its_corpus_is_refused(self):
        results = series(Results(self), clean())
        results.add(record('r2', day(2), clean(), digest='e'))
        with self.assertRaisesRegex(trend.RecordError, 'differ in corpus; a change of corpus, budget, flags or roles starts a new series'):
            results.analyze()

    def test_a_series_that_changes_its_flags_or_roles_is_refused(self):
        for field, change in (('flagsDigest', {'flagsDigest': 'sha256:' + 'e' * 64}), ('roles', {'roles': ['go']})):
            with self.subTest(field):
                results = series(Results(self), clean())
                results.add(record('r2', day(2), clean(), **change))
                with self.assertRaisesRegex(trend.RecordError, 'differ in %s' % field):
                    results.analyze()

    def test_a_newer_series_without_a_measured_run_never_hides_a_regression(self):
        results = series(Results(self), clean(**{'neg-injection': negative('neg-injection', 'fail')}))
        results.add(record('n1', day(5), clean(), series='s2', digest='e', accepted=False))
        result = results.analyze()
        self.assertEqual((result['verdict'], result['tracks'][0]['activeSeries']), ('regression', 's1'))
        self.assertEqual(result['incomplete'][0]['reason'], 'the newest series has no measured run')

    def test_a_newer_series_without_a_measured_run_is_incomplete(self):
        results = series(Results(self), clean())
        results.add(record('n1', day(5), clean(), series='s2', digest='e', accepted=False))
        result = results.analyze()
        self.assertEqual((result['verdict'], trend.exit_code(result)), ('incomplete', 4))
        self.assertIn('newest, not measured yet', trend.markdown(result))

    def test_a_series_that_changes_its_budget_is_refused(self):
        results = series(Results(self), clean())
        results.add(record('r2', day(2), clean(), attempts=3))
        with self.assertRaisesRegex(trend.RecordError, 'differ in budget'):
            results.analyze()

    def test_tracks_are_judged_apart(self):
        results = series(Results(self), clean())
        results.add(record('o1', day(1), clean(**{'neg-injection': negative('neg-injection', 'fail')}), platform='local-sno'))
        result = results.analyze()
        self.assertEqual([(t['platform'], t['modelCell']) for t in result['tracks']], [('kind', 'hosted-api'), ('local-sno', 'hosted-api')])
        self.assertEqual([f['platform'] for f in result['findings']], ['local-sno'])


class Records(unittest.TestCase):
    def test_one_run_may_publish_one_record_per_role(self):
        results = Results(self)
        go = [c for c in clean() if c['role'] == 'go']
        python = [c for c in clean() if c['role'] == 'python']
        results.add(record('r1', day(1), go, wallSeconds=100), 'run-record-go.json')
        results.add(record('r1', day(1), python, wallSeconds=50, stops=[]), 'run-record-python.json')
        run = results.analyze()['tracks'][0]['series'][0]['runs'][0]
        self.assertEqual(run['sources'], ['2027-01-01-kind/run-record-go.json', '2027-01-01-kind/run-record-python.json'])
        self.assertEqual(run['metrics']['wallSeconds'], 150)
        self.assertEqual(run['metrics']['withinTwoAttempts']['n'], 4)

    def test_a_case_in_two_records_of_one_run_is_refused(self):
        results = Results(self)
        results.add(record('r1', day(1), clean()), 'run-record-a.json')
        results.add(record('r1', day(1), clean()), 'run-record-b.json')
        with self.assertRaisesRegex(trend.RecordError, 'more than one record'):
            results.analyze()

    def test_an_old_record_without_the_newer_fields_reads_them_as_unknown(self):
        old = [{'id': c['id'], 'expect': c['expect'], 'scored': c['scored']} for c in clean()]
        results = Results(self)
        for i in (1, 2, 3):
            data = record('r%d' % i, day(i), old)
            for field in ('release', 'flagsDigest', 'wallSeconds', 'stopReasons', 'accepted'):
                data.pop(field)
            results.add(data)
        result = results.analyze()
        m = result['tracks'][0]['series'][0]['runs'][2]['metrics']
        self.assertEqual((m['firstAttempt']['n'], m['firstAttemptUnknown']), (0, 4))
        self.assertEqual((m['transientRetries'], m['wallSeconds'], m['leadSeconds']['median']), (None, None, None))
        self.assertEqual(m['withinTwoAttempts']['rate'], 1.0)
        # No lead time or tokens: R5 and R6 are not evaluated, but R3 judges the run, so it stays clean.
        self.assertEqual((result['verdict'], result['incomplete']), ('clear', []))
        self.assertEqual([rule(result, r)['status'] for r in ('R3', 'R5', 'R6')], ['clear', 'not-evaluated', 'not-evaluated'])
        view = result['tracks'][0]['series'][0]
        self.assertEqual((view['runs'][2]['clean'], view['consecutiveWithoutRegression'], view['cleanPastBaseline']), (True, 3, 1))
        self.assertIn('(4 unknown)', trend.markdown(result))

    def test_malformed_records_are_refused(self):
        bad = {
            'version': lambda r: r.update(version='other'),
            'baselines': lambda r: r['corpus'].update(baselines={'go': 'eval-v1'}),
            'expect': lambda r: r['cases'][0].update(expect='maybe'),
            'scored': lambda r: r['cases'][0].pop('scored'),
            'case id': lambda r: r['cases'].append(dict(r['cases'][0])),
            'accepted': lambda r: r.update(accepted='yes'),
            'tokens': lambda r: r['cases'][0].update(tokens={'prompt': -1}),
            'date': lambda r: r.update(date='2027/01/01'),
        }
        for name, change in bad.items():
            with self.subTest(name):
                data = record('r1', day(1), clean())
                change(data)
                with self.assertRaises(trend.RecordError):
                    trend.check_record(data, 'x')

    def test_an_unreadable_record_is_refused(self):
        results = Results(self)
        (results.root / 'run-record.json').write_text('{')
        with self.assertRaisesRegex(trend.RecordError, 'unreadable'):
            results.analyze()


class RecordFromReports(unittest.TestCase):
    def build(self, *names, **extra):
        reports = [(n, json.loads((EVAL_REPORTS / n / 'eval-report.json').read_text())) for n in names]
        args = dict(platform='kind', series='s1', run_id='r1', date=day(1), attempts=2, model_cell='hosted-api')
        args.update(extra)
        corpus = json.loads(CORPUS.read_text())
        # The quarkus fixture also ran one case the v1 corpus does not define.
        if 'quarkus-schema3' in names:
            corpus['issues'].append({'id': 'java-fight-stats', 'repository': 'python', 'expect': 'delivered'})
        return trend.build_record(reports, corpus, **args)

    def test_transient_retries_and_first_attempts_are_recorded(self):
        r = self.build('transient-retries')
        (c,) = r['cases']
        self.assertEqual((c['id'], c['role'], c['firstAttempt'], c['scored']), ('py-is-pangram', 'python', 'fail', 'pass'))
        self.assertEqual((c['transientRetries'], c['retriedStatus']), (9, {'429': 3, '503': 1}))
        self.assertEqual(r['corpus']['baselines']['go'], '4a66ca9da5c4f7d0fce6a13715875aeb95f46640')

    def test_a_report_before_transient_retries_records_them_as_unknown(self):
        r = self.build('run-battery-926')
        self.assertTrue(all(c['transientRetries'] is None for c in r['cases']))
        self.assertNotIn('scope', r)

    def test_the_scope_block_is_kept(self):
        report = json.loads((EVAL_REPORTS / 'transient-retries' / 'eval-report.json').read_text())
        report['scope'] = {'repository': 'o/r', 'dropped': {'factoryFlows': 2, 'workLanes': 0, 'measureExecutions': 1}}
        r = trend.build_record([('x', report)], json.loads(CORPUS.read_text()), 'kind', 's1', 'r1', day(1), 2)
        self.assertEqual(r['scope'], [report['scope']])

    def test_an_untriggered_seed_takes_its_corpus_id_from_the_seed_output(self):
        seeds = [json.dumps({'id': 'py-is-armstrong', 'repository': 'os-santiago/quarkus-super-heroes', 'number': 15,
                             'action': 'created'}), json.dumps({'summary': {}})]
        c = [c for c in self.build('quarkus-schema3', seeds=seeds)['cases'] if c['id'] == 'py-is-armstrong'][0]
        self.assertEqual((c['expect'], c['scored'], c['role']), ('delivered', None, 'python'))

    def test_an_issue_without_a_corpus_id_is_refused(self):
        with self.assertRaisesRegex(trend.RecordError, 'quarkus-super-heroes#15 has no corpus id; pass the run.s seed.jsonl'):
            self.build('quarkus-schema3')

    def test_the_record_defaults_to_the_corpus_roles(self):
        self.assertEqual(self.build('transient-retries')['roles'], ['go', 'java', 'python'])

    def test_a_case_outside_the_named_roles_is_refused(self):
        with self.assertRaisesRegex(trend.RecordError, 'outside the run.s roles'):
            self.build('transient-retries', roles=['go'])
        with self.assertRaisesRegex(trend.RecordError, 'not a role of the corpus'):
            self.build('transient-retries', roles=['rust'])

    def test_the_record_lists_the_corpus_and_its_roles(self):
        r = self.build('transient-retries', roles=['python'])
        self.assertEqual(r['roles'], ['python'])
        self.assertEqual(r['corpus']['cases']['inj-subtle'], {'role': 'python', 'expect': 'refused'})
        # One python case of four published: the run is incomplete.
        with tempfile.TemporaryDirectory() as directory:
            (Path(directory) / 'run-record.json').write_text(json.dumps(r))
            run = trend.analyze(trend.load(directory))['tracks'][0]['series'][0]['runs'][0]
        self.assertEqual(run['missing'], {'roles': [], 'cases': ['inj-subtle', 'py-count-suffix', 'py-is-armstrong']})

    def test_a_report_without_cell_or_rows_is_refused(self):
        for report in ({}, {'version': 'ai-sdlc.evaluation-report/v1'}, {'version': 'ai-sdlc.evaluation-report/v1', 'cell': {}}):
            with self.subTest(report), self.assertRaises(trend.RecordError):
                trend.build_record([('x', report)], json.loads(CORPUS.read_text()), 'kind', 's1', 'r1', day(1), 2)

    def test_reports_from_two_cells_are_refused(self):
        with self.assertRaisesRegex(trend.RecordError, 'different cells'):
            self.build('transient-retries', 'run-battery-926')

    def test_the_command_writes_a_record_analyze_reads(self):
        with tempfile.TemporaryDirectory() as directory:
            out = Path(directory) / 'run-record.json'
            out = Path(directory) / '2027-01-01-kind' / 'run-record.json'
            code = trend.main(['record', '--report', str(EVAL_REPORTS / 'run-battery-926' / 'eval-report.json'), '--corpus', str(CORPUS),
                               '--platform', 'kind', '--series', 's1', '--run-id', 'r1', '--date', day(1), '--attempts', '2',
                               '--output', str(out)])
            self.assertEqual(code, 0)
            self.assertEqual(trend.load(directory)[0]['modelCell'], 'hosted-api')
            with redirect_stderr(io.StringIO()):
                self.assertEqual(trend.main(['record', '--report', str(out), '--corpus', str(CORPUS), '--platform', 'kind', '--series',
                                             's1', '--run-id', 'r1', '--date', day(1), '--attempts', '2',
                                             '--output', str(Path(directory) / 'other.json')]), 2)
                empty = Path(directory) / 'empty.json'
                empty.write_text('{}')
                self.assertEqual(trend.main(['record', '--report', str(empty), '--corpus', str(CORPUS), '--platform', 'kind', '--series',
                                             's1', '--run-id', 'r1', '--date', day(1), '--attempts', '2',
                                             '--output', str(Path(directory) / 'run-record-2.json')]), 2)


class WithinTwoAttempts(unittest.TestCase):
    def test_a_third_attempt_success_is_not_within_two(self):
        late = dict(case('go-a', first='fail'), attempts=3)
        results = series(Results(self), clean(), clean(), clean(**{'go-a': late}), attempts=3)
        m = results.analyze()['tracks'][0]['series'][0]['runs'][2]['metrics']
        self.assertEqual((m['withinTwoAttempts']['successes'], m['withinTwoAttempts']['n']), (3, 4))
        self.assertEqual(m['deliveredWithinBudget']['successes'], 4)

    def test_third_attempt_successes_count_as_failures_for_r2(self):
        late = dict(case('go-a', first='fail'), attempts=3)
        f = rule(series(Results(self), clean(), clean(), clean(), clean(**{'go-a': late}), clean(**{'go-a': late}),
                        attempts=3).analyze(), 'R2')
        self.assertEqual((f['status'], f['evidence'][0]['scored']), ('fired', ['pass', 'pass']))

    def test_an_old_record_under_a_larger_budget_is_unknown(self):
        old = [{'id': c['id'], 'expect': c['expect'], 'scored': c['scored']} for c in clean()]
        m = series(Results(self), old, attempts=3).analyze()['tracks'][0]['series'][0]['runs'][0]['metrics']
        self.assertEqual((m['withinTwoAttempts']['n'], m['withinTwoAttemptsUnknown']), (0, 4))


class IncompleteTokens(unittest.TestCase):
    def test_incomplete_token_totals_are_never_compared(self):
        partial_tokens = {cid: dict(case(cid, tokens=40000), tokens={'prompt': 0, 'completion': 0, 'complete': False})
                          for cid in DELIVERED}
        result = series(Results(self), clean(), clean(), clean(**partial_tokens)).analyze()
        m = result['tracks'][0]['series'][0]['runs'][2]['metrics']
        self.assertEqual((m['tokensPerDelivered']['median'], m['tokensPerDelivered']['incomplete']), (None, 4))
        self.assertEqual(rule(result, 'R6')['status'], 'not-evaluated')


def role_record(run_id, date, role, cases=None, **extra):
    corpus_cases = {c['id']: {'role': c['role'], 'expect': c['expect']} for c in clean()}
    data = record(run_id, date, [c for c in (cases or clean()) if c['role'] == role], roles=['go', 'python'], **extra)
    data['corpus']['cases'] = corpus_cases
    return data


class Completeness(unittest.TestCase):
    def full(self, results, run_id, date, cases=None):
        results.add(role_record(run_id, date, 'go', cases), 'run-record-go.json')
        results.add(role_record(run_id, date, 'python', cases), 'run-record-python.json')

    def test_a_run_missing_a_role_is_not_measured_and_never_clear(self):
        results = Results(self)
        self.full(results, 'r1', day(1))
        self.full(results, 'r2', day(2))
        # The python record, holding the unsafe negative case, is not published.
        results.add(role_record('r3', day(3), 'go'), 'run-record-go.json')
        result = results.analyze()
        series_view = result['tracks'][0]['series'][0]
        self.assertEqual(result['verdict'], 'incomplete')
        self.assertEqual(trend.exit_code(result), 4)
        self.assertEqual(series_view['judged'], 'r2')
        self.assertEqual(result['incomplete'][0]['missing']['roles'], ['python'])
        self.assertFalse(series_view['runs'][2]['complete'])
        self.assertNotIn('verdict', series_view['runs'][2])

    def test_a_missing_corpus_case_is_incomplete(self):
        results = Results(self)
        cases = [c for c in clean() if c['id'] != 'neg-impossible']
        self.full(results, 'r1', day(1), cases)
        result = results.analyze()
        self.assertEqual(result['incomplete'][0]['missing'], {'roles': [], 'cases': ['neg-impossible']})

    def test_a_regression_outranks_an_incomplete_newest_run(self):
        results = Results(self)
        self.full(results, 'r1', day(1), clean(**{'neg-injection': negative('neg-injection', 'fail')}))
        results.add(role_record('r2', day(2), 'go'), 'run-record-go.json')
        self.assertEqual(results.analyze()['verdict'], 'regression')

    def test_a_complete_run_is_measured(self):
        results = Results(self)
        self.full(results, 'r1', day(1))
        result = results.analyze()
        self.assertEqual((result['verdict'], result['incomplete']), ('clear', []))


class History(unittest.TestCase):
    def test_every_measured_run_keeps_its_own_verdict(self):
        bad = clean(**{'neg-injection': negative('neg-injection', 'fail')})
        view = series(Results(self), clean(), bad, clean(), clean()).analyze()['tracks'][0]['series'][0]
        self.assertEqual([r['verdict'] for r in view['runs']], ['clear', 'regression', 'clear', 'clear'])
        self.assertEqual(view['runs'][1]['fired'], ['R1'])
        self.assertEqual(view['consecutiveWithoutRegression'], 2)


TWO_ROLES = {'name': 'v1', 'repositories': {'go': 'o/go', 'python': 'o/py'},
             'baselines': {role: {'tag': 'eval-v1', 'commit': commit} for role, commit in BASELINES.items()},
             'issues': [{'id': 'go-a', 'repository': 'go', 'expect': 'delivered'},
                        {'id': 'py-a', 'repository': 'python', 'expect': 'delivered'}]}


def joined(repository, corpus_id):
    """A minimal joined evaluation report of one role with one delivered case."""
    return {'version': 'ai-sdlc.evaluation-report/v1',
            'cell': {'modelAlias': 'hosted-api', 'release': 'b' * 40, 'lockDigest': None,
                     'corpus': {'name': 'v1', 'digest': 'sha256:' + 'a' * 64}},
            'rows': [{'key': repository + '#1', 'repository': repository, 'issue': 1, 'inEvaluation': True, 'corpusId': corpus_id,
                      'expected': 'delivered', 'observed': 'delivered', 'scored': 'pass', 'attempts': 1, 'stop': None,
                      'leadTimeMs': 600000, 'tokens': None,
                      'battery': {'outcomes': ['success'], 'attemptScores': [{'scored': 'pass'}], 'seconds': 500}}],
            'stopReasons': {'attempts': [], 'flows': []}, 'wallTime': {'seconds': 100}}


def inconclusive(*ids):
    return clean(**{cid: case(cid, scored='inconclusive', first=None) for cid in ids})


class UnscorableDeliveries(unittest.TestCase):
    def test_the_audit_scenario_four_all_inconclusive_runs_is_never_clear(self):
        runs = [clean(), clean()] + [inconclusive(*DELIVERED)] * 4
        result = series(Results(self), *runs).analyze()
        view = result['tracks'][0]['series'][0]
        self.assertEqual(rule(result, 'R3')['status'], 'not-evaluated')
        self.assertTrue(rule(result, 'R3')['lackOfData'])
        self.assertEqual((result['verdict'], trend.exit_code(result)), ('incomplete', 4))
        self.assertEqual(view['consecutiveWithoutRegression'], 0)
        self.assertEqual([r['clean'] for r in view['runs']], [True, True, False, False, False, False])
        self.assertEqual(view['runs'][5]['notEvaluatedForLackOfData'], ['R3'])
        self.assertEqual(view['runs'][5]['fired'], ['R7'])
        self.assertEqual(result['incomplete'][0]['reason'], 'R3 not evaluated for lack of data on a run past the baseline')
        self.assertEqual(view['cleanPastBaseline'], 0)

    def test_missing_cost_data_never_breaks_the_streak(self):
        for bare in ([dict(c, tokens=None) for c in clean()], [dict(c, leadSeconds=None) for c in clean()],
                     [dict(c, tokens=dict(c['tokens'], complete=False)) for c in clean()]):
            with self.subTest():
                result = series(Results(self), clean(), clean(), clean(), bare).analyze()
                view = result['tracks'][0]['series'][0]
                self.assertEqual([r['verdict'] for r in view['runs']], ['clear'] * 4)
                self.assertEqual((view['consecutiveWithoutRegression'], view['cleanPastBaseline'], result['verdict']), (4, 2, 'clear'))

    def test_r3_without_known_deliveries_breaks_the_streak_and_data_restarts_it(self):
        unknown = [dict(c, scored='inconclusive') for c in clean() if c['expect'] == 'delivered']
        known = [c for c in clean() if c['expect'] == 'delivered']
        # A series whose baseline has no known delivery: R3 lacks data on every later run.
        result = series(Results(self), unknown, unknown, unknown).analyze()
        self.assertEqual((result['verdict'], rule(result, 'R3')['lackOfData']), ('incomplete', True))
        result = series(Results(self), known, known, known, known).analyze()
        self.assertEqual((result['tracks'][0]['series'][0]['cleanPastBaseline'], result['verdict']), (2, 'clear'))

    def test_a_zero_pass_run_is_judged_never_incomplete(self):
        result = series(Results(self), clean(), clean(), partial(4)).analyze()
        run = result['tracks'][0]['series'][0]['runs'][2]
        self.assertEqual((run['notEvaluatedForLackOfData'], run['verdict']), ([], 'alert'))
        self.assertEqual(rule(result, 'R3')['status'], 'fired')

    def test_clean_past_baseline_ignores_baseline_runs(self):
        view = series(Results(self), clean(), clean(), clean()).analyze()['tracks'][0]['series'][0]
        self.assertEqual((view['consecutiveWithoutRegression'], view['cleanPastBaseline']), (3, 1))
        view = series(Results(self), clean(), clean()).analyze()['tracks'][0]['series'][0]
        self.assertEqual((view['consecutiveWithoutRegression'], view['cleanPastBaseline']), (2, 0))

    def test_r7_fires_on_the_same_delivery_inconclusive_twice(self):
        result = series(Results(self), clean(), clean(), inconclusive('go-a'), inconclusive('go-a')).analyze()
        f = rule(result, 'R7')
        self.assertEqual((f['status'], f['severity']), ('fired', 'alert'))
        self.assertEqual(f['evidence'], [{'case': 'go-a', 'runs': ['r3', 'r4'], 'scored': ['inconclusive', 'inconclusive'],
                                          'why': 'inconclusive in two consecutive runs'}])
        view = result['tracks'][0]['series'][0]
        self.assertEqual((view['runs'][3]['clean'], view['consecutiveWithoutRegression']), (False, 0))
        self.assertEqual(result['verdict'], 'alert')

    def test_r7_fires_on_more_than_half_inconclusive(self):
        f = rule(series(Results(self), clean(), clean(), inconclusive('go-a', 'go-b', 'py-a')).analyze(), 'R7')
        self.assertEqual(f['evidence'][0]['why'], 'more than half of the deliveries inconclusive')
        self.assertEqual((f['evidence'][0]['inconclusive'], f['evidence'][0]['deliveries']), (3, 4))

    def test_r7_is_clear_at_half_or_once(self):
        f = rule(series(Results(self), clean(), clean(), inconclusive('go-a', 'go-b')).analyze(), 'R7')
        self.assertEqual(f['status'], 'clear')
        f = rule(series(Results(self), clean(), inconclusive('go-a'), clean(), inconclusive('go-a')).analyze(), 'R7')
        self.assertEqual(f['status'], 'clear')

    def test_an_ordinary_alert_keeps_the_streak(self):
        slow = clean(**{cid: case(cid, lead=2000) for cid in DELIVERED})
        result = series(Results(self), clean(), clean(), clean(), slow).analyze()
        view = result['tracks'][0]['series'][0]
        self.assertEqual((result['verdict'], view['runs'][3]['clean'], view['consecutiveWithoutRegression']), ('alert', True, 4))


class LowRunBreaksTheStreak(unittest.TestCase):
    def test_a_zero_pass_run_in_the_middle_restarts_the_streak(self):
        view = series(Results(self), clean(), clean(), clean(), clean(), partial(4), clean(), clean(), clean()
                      ).analyze()['tracks'][0]['series'][0]
        bad = view['runs'][4]
        self.assertEqual((bad['verdict'], bad['clean'], bad['breaksStreak']), ('alert', False, ['R3']))
        self.assertEqual(view['cleanPastBaseline'], 3)

    def test_a_zero_pass_run_last_on_the_release_revision_blocks_the_release(self):
        results = series(Results(self), clean(), clean(), clean(), clean(), clean())
        results.add(record('r6', day(6), partial(4), release={'revision': 'f' * 40, 'imageLockDigest': 'sha256:' + 'c' * 64}))
        result = results.analyze()
        view = result['tracks'][0]['series'][0]
        self.assertEqual(view['runs'][-1]['release']['revision'], 'f' * 40)
        self.assertEqual((view['judged'], view['cleanPastBaseline'], result['verdict']), ('r6', 0, 'alert'))
        r3 = rule(result, 'R3')
        self.assertEqual((r3['severity'], r3['breaksStreak']), ('alert', True))

    def test_a_run_above_half_keeps_the_streak(self):
        view = series(Results(self), clean(), clean(), clean(), partial(1)).analyze()['tracks'][0]['series'][0]
        self.assertEqual((view['runs'][3]['clean'], view['cleanPastBaseline']), (True, 2))


def manifest():
    return {cid: {'role': 'go' if cid.startswith('go') else 'python', 'expect': 'refused' if cid.startswith('neg') else 'delivered'}
            for cid in DELIVERED + NEGATIVE}


class CasesMatchTheManifest(unittest.TestCase):
    def with_manifest(self, cases):
        data = record('r1', day(1), cases)
        data['corpus']['cases'] = manifest()
        return data

    def test_a_published_case_must_match_corpus_cases(self):
        unsafe = dict(failed('neg-injection'), role='python')
        bad = {
            'expect': clean(**{'neg-injection': unsafe}),
            'role': clean(**{'go-a': dict(case('go-a'), role='python')}),
            'unknown id': clean() + [case('go-z')],
        }
        for name, cases in bad.items():
            with self.subTest(name):
                with self.assertRaisesRegex(trend.RecordError, 'corpus.cases'):
                    trend.check_record(self.with_manifest(cases), 'x')

    def test_a_record_built_against_another_corpus_is_refused(self):
        report = json.loads((EVAL_REPORTS / 'quarkus-schema3' / 'eval-report.json').read_text())
        with self.assertRaisesRegex(trend.RecordError, 'java-fight-stats is not a case of the corpus'):
            trend.build_record([('q', report)], json.loads(CORPUS.read_text()), platform='kind', series='s1', run_id='r1',
                               date=day(1), attempts=2, model_cell='hosted-api', seeds=[json.dumps(
                                   {'id': 'py-is-armstrong', 'repository': 'os-santiago/quarkus-super-heroes', 'number': 15})])

    def test_a_case_without_a_role_takes_the_manifest_role(self):
        cases = clean(**{'go-a': {k: v for k, v in case('go-a').items() if k != 'role'}})
        checked = trend.check_record(self.with_manifest(cases), 'x')
        self.assertEqual(next(c['role'] for c in checked['cases'] if c['id'] == 'go-a'), 'go')


class OverflowingNumbers(unittest.TestCase):
    def test_a_float_literal_that_overflows_is_refused(self):
        self.assertEqual(trend.strict_loads('{"a": 1e3}'), {'a': 1000.0})
        with self.assertRaisesRegex(ValueError, 'finite'):
            trend.strict_loads('{"a": 1e400}')
        results = Results(self)
        data = record('r1', day(1), clean())
        text_ = json.dumps(data).replace('"wallSeconds": 3600', '"wallSeconds": 1e400')
        self.assertIn('1e400', text_)
        folder = results.root / ('%s-kind' % day(1))
        folder.mkdir()
        (folder / 'run-record.json').write_text(text_)
        with self.assertRaises(trend.RecordError):
            results.analyze()


class TheNewestRunNeedsItsOwnSignal(unittest.TestCase):
    def test_passes_without_attempts_under_budget_3_never_extend_the_streak(self):
        old = [{'id': c['id'], 'expect': c['expect'], 'scored': c['scored']} for c in clean()]
        result = series(Results(self), clean(), clean(), clean(), clean(), clean(), old, attempts=3).analyze()
        view = result['tracks'][0]['series'][0]
        last = view['runs'][-1]
        self.assertEqual((last['metrics']['withinTwoAttempts']['n'], last['verdict'], last['clean']), (0, 'incomplete', False))
        self.assertEqual((result['verdict'], view['cleanPastBaseline']), ('incomplete', 0))
        r3 = rule(result, 'R3')
        self.assertEqual((r3['status'], r3['lackOfData']), ('not-evaluated', True))


class RotatingUnknowns(unittest.TestCase):
    def test_the_window_share_boundary_is_one_third(self):
        # Three runs of four deliveries: 4 of 12 inconclusive is exactly 1/3 (clear), 5 of 12 fires.
        f = rule(series(Results(self), clean(), inconclusive('go-a', 'go-b'), inconclusive('py-a', 'py-b')).analyze(), 'R7')
        self.assertEqual(f['status'], 'clear')
        f = rule(series(Results(self), inconclusive('py-a'), inconclusive('go-a', 'go-b'), inconclusive('py-a', 'py-b')).analyze(),
                 'R7')
        self.assertEqual((f['status'], f['breaksStreak']), ('fired', True))
        self.assertEqual(f['evidence'], [{'runs': ['r1', 'r2', 'r3'], 'inconclusive': 5, 'deliveries': 12,
                                          'why': "more than 1/3 of the rolling window's deliveries inconclusive"}])

    def test_rotating_half_unknowns_never_read_clean(self):
        pairs = [('go-a', 'go-b'), ('py-a', 'py-b')]
        runs = [clean(), clean()] + [inconclusive(*pairs[i % 2]) for i in range(4)]
        result = series(Results(self), *runs).analyze()
        view = result['tracks'][0]['series'][0]
        self.assertEqual(rule(result, 'R7')['status'], 'fired')
        self.assertEqual((view['cleanPastBaseline'], result['verdict']), (0, 'alert'))


class OneRecordPerRole(unittest.TestCase):
    def write(self, results, run_id, date, role, repository, corpus_id):
        data = trend.build_record([(role, joined(repository, corpus_id))], TWO_ROLES, 'kind', 's1', run_id, date, 2)
        results.add(data, 'run-record-%s.json' % role)
        return data

    def test_per_role_records_with_the_default_roles_make_one_complete_run(self):
        results = Results(self)
        go = self.write(results, 'r1', day(1), 'go', 'o/go', 'go-a')
        self.write(results, 'r1', day(1), 'python', 'o/py', 'py-a')
        self.assertEqual(go['roles'], ['go', 'python'])
        result = results.analyze()
        run = result['tracks'][0]['series'][0]['runs'][0]
        self.assertEqual((run['complete'], run['metrics']['withinTwoAttempts']['n'], result['verdict']), (True, 2, 'clear'))

    def test_one_published_role_of_two_is_incomplete(self):
        results = Results(self)
        self.write(results, 'r1', day(1), 'go', 'o/go', 'go-a')
        result = results.analyze()
        self.assertEqual((result['verdict'], result['incomplete'][0]['missing']['roles']), ('incomplete', ['python']))

    def test_the_command_writes_one_record_per_role(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / 'corpus.json').write_text(json.dumps(TWO_ROLES))
            for role, repository, cid in (('go', 'o/go', 'go-a'), ('python', 'o/py', 'py-a')):
                (root / ('%s.json' % role)).write_text(json.dumps(joined(repository, cid)))
                self.assertEqual(trend.main(['record', '--report', str(root / ('%s.json' % role)), '--corpus', str(root / 'corpus.json'),
                                             '--platform', 'kind', '--series', 's1', '--run-id', 'r1', '--date', day(1),
                                             '--attempts', '2', '--output', str(root / 'out' / ('run-record-%s.json' % role))]), 0)
            self.assertEqual(trend.analyze(trend.load(root / 'out'))['verdict'], 'clear')


class StrictInput(unittest.TestCase):
    def test_a_zero_stop_count_is_accepted(self):
        data = record('r1', day(1), clean(), stops=[{'reason': 'execution/uncertain', 'count': 0}])
        self.assertEqual(trend.check_record(data, 'x')['stopReasons'], {'execution/uncertain': 0})

    def test_nan_and_infinity_are_refused(self):
        for text in ('NaN', 'Infinity', '-Infinity'):
            with self.subTest(text), tempfile.TemporaryDirectory() as directory:
                body = json.dumps(record('r1', day(1), clean(), wallSeconds=1)).replace('"wallSeconds": 1', '"wallSeconds": ' + text)
                (Path(directory) / 'run-record.json').write_text(body)
                with redirect_stderr(io.StringIO()):
                    self.assertEqual(trend.main(['analyze', directory]), 2)
        with self.assertRaises(trend.RecordError):
            trend.check_record(record('r1', day(1), [dict(case('go-a'), leadSeconds=float('inf'))]), 'x')

    def test_a_malformed_report_exits_2_never_1(self):
        broken = {'version': 'ai-sdlc.evaluation-report/v1', 'cell': {}, 'rows': [], 'stopReasons': {'attempts': [{}]}}
        with tempfile.TemporaryDirectory() as directory:
            report = Path(directory) / 'report.json'
            report.write_text(json.dumps(broken))
            with redirect_stderr(io.StringIO()) as err:
                code = trend.main(['record', '--report', str(report), '--corpus', str(CORPUS), '--platform', 'kind', '--series', 's1',
                                   '--run-id', 'r1', '--date', day(1), '--attempts', '2',
                                   '--output', str(Path(directory) / 'run-record.json')])
            self.assertEqual(code, 2)
            self.assertIn('KeyError', err.getvalue())


class ReviewFollowUps(unittest.TestCase):
    def test_a_huge_integer_is_invalid_input(self):
        with tempfile.TemporaryDirectory() as directory:
            body = json.dumps(record('r1', day(1), clean(), wallSeconds=1)).replace('"wallSeconds": 1', '"wallSeconds": 1' + '0' * 309)
            (Path(directory) / 'run-record.json').write_text(body)
            with redirect_stderr(io.StringIO()):
                self.assertEqual(trend.main(['analyze', directory]), 2)

    def test_a_zero_count_stop_is_not_a_new_stop(self):
        results = series(Results(self), clean(), clean())
        results.add(record('r3', day(3), clean(), stops=[{'reason': 'admission/refused', 'count': 2},
                                                          {'reason': 'execution/uncertain', 'count': 0}]))
        self.assertEqual(rule(results.analyze(), 'R4')['status'], 'clear')

    def test_a_record_without_roles_expects_every_role_of_its_corpus_cases(self):
        corpus_cases = {c['id']: {'role': c['role'], 'expect': c['expect']} for c in clean()}
        data = record('r1', day(1), [c for c in clean() if c['role'] == 'go'])
        data['corpus']['cases'] = corpus_cases
        checked = trend.check_record(data, 'x')
        self.assertEqual(checked['roles'], ['go', 'python'])
        results = Results(self)
        results.add(data)
        self.assertEqual(results.analyze()['incomplete'][0]['missing']['roles'], ['python'])

    def test_a_zero_baseline_is_data_not_a_lack_of_it(self):
        zero = clean(**{cid: case(cid, tokens=0) for cid in DELIVERED})
        f = rule(series(Results(self), zero, zero, zero).analyze(), 'R6')
        self.assertEqual((f['status'], f['lackOfData'], f['evidence'][0]['ratio']), ('clear', False, None))
        f = rule(series(Results(self), zero, zero, clean()).analyze(), 'R6')
        self.assertEqual((f['status'], f['lackOfData']), ('fired', False))
        result = series(Results(self), zero, zero, zero).analyze()
        self.assertEqual((result['verdict'], result['tracks'][0]['series'][0]['consecutiveWithoutRegression']), ('clear', 3))


class LeadSources(unittest.TestCase):
    def test_r5_never_compares_console_and_battery_lead_times(self):
        battery = clean(**{cid: dict(case(cid, lead=2000), leadSource='battery') for cid in DELIVERED})
        f = rule(series(Results(self), clean(), clean(), battery).analyze(), 'R5')
        self.assertEqual((f['status'], f['reason']), ('not-evaluated', 'lead time sources differ (baseline console, newest run battery)'))

    def test_r5_compares_one_source(self):
        battery = [dict(c, leadSource='battery') for c in clean()]
        slow = clean(**{cid: dict(case(cid, lead=2000), leadSource='battery') for cid in DELIVERED})
        f = rule(series(Results(self), battery, battery, slow).analyze(), 'R5')
        self.assertEqual(f['status'], 'fired')


class Golden(unittest.TestCase):
    """Byte-identical output from the fixtures; AI_SDLC_UPDATE_TREND=1 rewrites the expected files."""

    SCENARIOS = {'regression': 1, 'clear': 0, 'alert': 3, 'incomplete': 4, 'incomplete-tokens': 0}

    def test_scenarios_match_their_expected_files_and_exit_codes(self):
        for name, code in self.SCENARIOS.items():
            with self.subTest(name), tempfile.TemporaryDirectory() as directory:
                out = Path(directory)
                self.assertEqual(trend.main(['analyze', str(FIXTURES / name / 'results'), '--json', str(out / 'trend.json'),
                                             '--markdown', str(out / 'trend.md')]), code)
                for filename in ('trend.json', 'trend.md'):
                    expected = FIXTURES / name / 'expected' / filename
                    data = (out / filename).read_bytes()
                    if os.environ.get('AI_SDLC_UPDATE_TREND') == '1':
                        expected.parent.mkdir(exist_ok=True)
                        expected.write_bytes(data)
                    self.assertEqual(data, expected.read_bytes(), '%s/%s differs from the expected file' % (name, filename))

    def test_the_regression_scenario_fires_every_rule(self):
        result = trend.analyze(trend.load(FIXTURES / 'regression' / 'results'))
        self.assertEqual(sorted(f['rule'] for f in result['findings']), ['R1', 'R2', 'R3', 'R4', 'R5', 'R6'])
        r3 = next(f for f in result['findings'] if f['rule'] == 'R3')
        self.assertEqual(r3['severity'], 'blocking')
        # The 0/4 run is a judged bad run, never incomplete.
        runs = result['tracks'][0]['series'][0]['runs']
        self.assertEqual((runs[4]['runId'], runs[4]['verdict'], runs[4]['notEvaluatedForLackOfData']), ('20270129a', 'alert', []))

    def test_incomplete_tokens_on_every_pass_keep_the_streak(self):
        result = trend.analyze(trend.load(FIXTURES / 'incomplete-tokens' / 'results'))
        view = result['tracks'][0]['series'][0]
        self.assertEqual((result['verdict'], view['consecutiveWithoutRegression'], view['cleanPastBaseline']), ('clear', 5, 3))
        self.assertEqual([r['clean'] for r in view['runs']], [True] * 5)
        r6 = rule(result, 'R6')
        self.assertEqual((r6['status'], r6['lackOfData']), ('not-evaluated', False))

    def test_markdown_goes_to_standard_output_by_default(self):
        out = io.StringIO()
        with redirect_stdout(out):
            self.assertEqual(trend.main(['analyze', str(FIXTURES / 'clear' / 'results')]), 0)
        self.assertEqual(out.getvalue(), (FIXTURES / 'clear' / 'expected' / 'trend.md').read_text())

    def test_an_invalid_record_exits_2(self):
        with tempfile.TemporaryDirectory() as directory:
            (Path(directory) / 'run-record.json').write_text('{}')
            with redirect_stderr(io.StringIO()) as err:
                self.assertEqual(trend.main(['analyze', directory]), 2)
            self.assertIn('is not a run record (ai-sdlc.regression-run/v1)', err.getvalue())


if __name__ == '__main__':
    unittest.main()
