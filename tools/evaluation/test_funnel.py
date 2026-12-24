"""Tests for funnel.py: the flow console's delivery funnel classes."""
import sys
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import eval_report  # noqa: E402
import funnel  # noqa: E402


class SharedTable(unittest.TestCase):
    def test_examples_map_as_in_the_console(self):
        # TestFunnelClassTableParity runs the same examples through the Go
        # mapping, so both sides agree on every one.
        examples = funnel.TABLE['examples']
        self.assertTrue(examples)
        for x in examples:
            got = funnel.class_of(x['category'], x['station'], x['cause'], x['noChange'], x['generationStarted'])
            self.assertEqual(got, (x['class'], x['phase']), x)

    def test_author_decisions_are_early_admission_refusals(self):
        # Issue #1356: a decision awaiting the author is an early, unresolved
        # admission-refused stop, from the console's flow and from a battery.
        self.assertEqual(funnel.AUTHOR_DECISIONS, ('needs-clarification', 'requires-decomposition'))
        for decision in funnel.AUTHOR_DECISIONS:
            for started in (True, False):
                self.assertEqual(funnel.class_of('admission-refused', 'admission', decision, '', started), ('admission-refused', 'early'))
            self.assertEqual(funnel.battery_class('admission', decision), ('admission-refused', 'early'))
        self.assertNotIn('admission-refused', funnel.RESOLVED)

    def test_table_is_closed(self):
        self.assertEqual(len(set(funnel.CLASS_NAMES)), len(funnel.CLASS_NAMES))
        self.assertEqual(funnel.CLASS_NAMES[-1], 'other')
        self.assertEqual(funnel.RESOLVED, {'already-satisfied'})
        self.assertEqual(funnel.STAGES, ('admitted', 'probed', 'generated', 'verified', 'reviewed', 'merged', 'delivered'))
        for c in funnel.CLASSES:
            self.assertIn(c['phase'], ('early', 'late', 'either'))
        stations = ['intake', 'admission', 'probe', 'generation', 'verification', 'repair', 'review', 'publication',
                    'external-review', 'merge', 'build', 'unknown']
        for station in stations:
            for started in (True, False):
                for cause in ('rejected', 'already-satisfied', 'generation-no-change', 'criterion-conflict'):
                    name, phase = funnel.class_of(None, station, cause, '', started)
                    self.assertIn(name, funnel.CLASS_NAMES)
                    self.assertIn(phase, ('early', 'late'))


class BatteryClasses(unittest.TestCase):
    def test_battery_stops(self):
        cases = [
            (('admission', 'rejected'), ('admission-refused', 'early')),
            (('admission', 'already-satisfied'), ('admission-refused', 'early')),
            (('review', 'already-satisfied'), ('review-rejected', 'late')),
            (('publication', 'already-satisfied'), ('publication-refused', 'late')),
            (('admission', 'needs-clarification'), ('admission-refused', 'early')),
            (('execution', 'uncertain'), ('generation-stopped', 'late')),
            (('execution', 'generation-no-change'), ('generation-no-change', 'late')),
            (('handoff', 'unsupported-recipe'), ('generation-stopped', 'late')),
            (('verification', 'comparison-failed'), ('verification-refused', 'late')),
            (('verification', 'already-satisfied'), ('already-satisfied', 'late')),
            # Issue #1337: a disputed test-only candidate is an unresolved
            # verification refusal, never already-satisfied.
            (('verification', 'no-failing-test'), ('verification-refused', 'late')),
            (('review', 'rejected'), ('review-rejected', 'late')),
            (('review', 'criterion-conflict'), ('criterion-conflict', 'late')),
            # Issue #1650: a review stopped by its model provider (the review
            # reason the broker now records) is no rejection; an uncertain
            # review stop keeps its class.
            (('review', 'model-provider-rate-limited'), ('review-provider-stopped', 'late')),
            (('review', 'model-provider'), ('review-provider-stopped', 'late')),
            (('review', 'model-provider-request-too-large'), ('review-provider-stopped', 'late')),
            (('review', 'uncertain'), ('review-rejected', 'late')),
            (('publication', 'denied-path'), ('publication-refused', 'late')),
            (('merge', 'required-check-failed'), ('merge-refused', 'late')),
            (('timeout', None), ('other', 'late')),
            ((None, None), ('other', 'late')),
        ]
        for (stage, reason), want in cases:
            self.assertEqual(funnel.battery_class(stage, reason), want, (stage, reason))


class Summary(unittest.TestCase):
    def test_counts_rates_and_phases(self):
        rows = [
            {'state': 'delivered'},
            {'state': 'stopped', 'class': 'already-satisfied', 'phase': 'late', 'costMs': 1000},
            {'state': 'stopped', 'class': 'admission-refused', 'phase': 'early', 'costMs': 2000},
            {'state': 'stopped', 'class': 'review-rejected', 'phase': 'late', 'costMs': 3000},
            {'state': 'stopped', 'class': 'review-rejected', 'phase': 'late', 'costMs': None},
            {'state': 'stopped', 'class': 'no-such-class', 'phase': 'late', 'costMs': 4000},
            {'state': 'in-progress'},
            {'state': 'incomplete'},
        ]
        f = funnel.summarize(rows)
        self.assertEqual((f['dispatched'], f['delivered'], f['alreadySatisfied'], f['stopped'], f['inProgress'], f['incomplete'], f['decided']),
                         (8, 1, 1, 4, 1, 1, 6))
        self.assertEqual((f['rate'], f['decidedRate'], f['earlyStops'], f['lateStops'], f['earlyShare']), (0.25, 0.3333, 1, 3, 0.25))
        self.assertEqual((f['earlyCostMs'], f['lateCostMs']), (2000, 7000))
        self.assertEqual([s['class'] for s in f['stops']], list(funnel.CLASS_NAMES))
        stops = {s['class']: s for s in f['stops']}
        self.assertEqual((stops['review-rejected']['count'], stops['review-rejected']['late'], stops['review-rejected']['costTotalMs']), (2, 2, 3000))
        # An unknown class is never dropped: it counts as other.
        self.assertEqual(stops['other']['count'], 1)
        self.assertEqual(stops['already-satisfied']['count'], 1)

    def test_a_flow_waiting_for_the_lane_is_in_progress_and_counted(self):
        # Issue #1355: admitted while the intake holds the issue for another
        # issue's lane; in progress, never a stop (FactoryFunnel.WaitingForLane).
        f = funnel.summarize([{'state': 'waitingForLane'}, {'state': 'in-progress'}, {'state': 'delivered'}])
        self.assertEqual((f['dispatched'], f['inProgress'], f['waitingForLane'], f['held'], f['stopped'], f['decided']), (3, 2, 1, 0, 0, 1))

    def test_a_held_flow_is_in_progress_and_counted_in_its_class(self):
        f = funnel.summarize([{'state': 'held', 'class': 'repository-not-ready', 'phase': 'early'}, {'state': 'delivered'}])
        self.assertEqual((f['dispatched'], f['inProgress'], f['held'], f['stopped'], f['decided'], f['earlyStops']), (2, 1, 1, 0, 1, 0))
        stops = {s['class']: s for s in f['stops']}
        self.assertEqual((stops['repository-not-ready']['held'], stops['repository-not-ready']['count'], stops['repository-not-ready']['early'],
                          stops['repository-not-ready']['phase']), (1, 0, 0, 'early'))
        self.assertEqual(sum(s['count'] for s in f['stops'] if not s['resolved']), f['stopped'])

    def test_empty(self):
        f = funnel.summarize([])
        self.assertEqual((f['dispatched'], f['rate'], f['decidedRate'], f['earlyShare']), (0, None, None, None))


class ReportRows(unittest.TestCase):
    def battery(self, **kw):
        view = {'state': 'stopped', 'stage': 'execution', 'reason': 'uncertain', 'seconds': 60, 'lastStartedAt': '2026-12-01T10:00:00Z'}
        view.update(kw)
        return view

    def flow(self, decided, cls='generation-no-change'):
        return {'outcome': 'failed', 'decidedAt': decided, 'funnel': {'class': cls, 'phase': 'late', 'costMs': 1234}}

    def test_console_class_when_current(self):
        row = eval_report.funnel_row('stopped', 'battery', self.battery(), self.flow('2026-12-01T10:05:00Z'))
        self.assertEqual(row, {'state': 'stopped', 'class': 'generation-no-change', 'phase': 'late', 'costMs': 1234, 'source': 'console'})

    def test_battery_class_when_the_console_verdict_is_older(self):
        row = eval_report.funnel_row('stopped', 'battery', self.battery(), self.flow('2026-12-01T09:00:00Z'))
        self.assertEqual(row, {'state': 'stopped', 'class': 'generation-stopped', 'phase': 'late', 'costMs': 60000, 'source': 'battery'})

    def test_console_verdict_and_other_states(self):
        self.assertEqual(eval_report.funnel_row('stopped', 'console', None, self.flow('2026-12-01T09:00:00Z', 'admission-refused'))['class'],
                         'admission-refused')
        self.assertEqual(eval_report.funnel_row('delivered', 'battery', self.battery(), None)['state'], 'delivered')
        self.assertEqual(eval_report.funnel_row('in-progress', 'battery', self.battery(), None)['state'], 'in-progress')
        self.assertEqual(eval_report.funnel_row('incomplete', None, self.battery(), None)['state'], 'incomplete')
        self.assertIsNone(eval_report.funnel_row('not-triggered', None, None, None))

    def test_a_held_in_progress_row(self):
        held = {'outcome': 'in-progress', 'funnel': {'class': 'repository-not-ready', 'phase': 'early', 'held': True, 'detail': 'baseline-red'}}
        self.assertEqual(eval_report.funnel_row('in-progress', 'console', None, held),
                         {'state': 'held', 'class': 'repository-not-ready', 'phase': 'early', 'costMs': None, 'source': 'console'})
        self.assertEqual(eval_report.funnel_row('in-progress', 'console', None, {'funnel': {'held': False}})['state'], 'in-progress')
        # With a battery trial, only a hold observed in its last attempt is
        # the trial's.
        battery = {'lastStartedAt': '2026-12-02T00:00:00Z'}
        stale = dict(held, decidedAt='2026-12-01T00:00:00Z')
        self.assertEqual(eval_report.funnel_row('in-progress', 'battery', battery, stale)['state'], 'in-progress')
        fresh = dict(held, decidedAt='2026-12-02T01:00:00Z')
        self.assertEqual(eval_report.funnel_row('in-progress', 'battery', battery, fresh)['state'], 'held')
        self.assertEqual(funnel.class_of('admission-refused', 'intake', 'repository-not-ready'), ('repository-not-ready', 'early'))

    def test_an_admitted_flow_waiting_for_the_lane_is_in_progress(self):
        waiting = {'outcome': 'in-progress', 'funnel': {'waitingForLane': True, 'reached': 'admitted'}}
        self.assertEqual(eval_report.funnel_row('in-progress', 'console', None, waiting),
                         {'state': 'waitingForLane', 'class': None, 'phase': None, 'costMs': None, 'source': 'console'})
        self.assertEqual(eval_report.funnel_row('in-progress', 'console', None, {'funnel': {'waitingForLane': False}})['state'],
                         'in-progress')
        # With a battery trial, only a hold observed in its last attempt
        # counts (an older snapshot's hold describes an earlier run).
        battery = {'lastStartedAt': '2026-12-02T00:00:00Z'}
        stale = dict(waiting, decidedAt='2026-12-01T00:00:00Z')
        self.assertEqual(eval_report.funnel_row('in-progress', 'battery', battery, stale)['state'], 'in-progress')
        fresh = dict(waiting, decidedAt='2026-12-02T01:00:00Z')
        self.assertEqual(eval_report.funnel_row('in-progress', 'battery', battery, fresh)['state'], 'waitingForLane')

    def test_an_admission_awaiting_the_author_is_a_decided_early_stop(self):
        # Issue #1356, the hb6dw quarkus-super-heroes#93 shape: the console
        # reads the needs-clarification decision as a failed admission-refused
        # flow, so the report counts it as a decided, unresolved early stop.
        flow = {'outcome': 'failed', 'category': 'admission-refused', 'station': 'admission', 'cause': 'needs-clarification',
                'decidedAt': '2026-12-16T09:00:30Z', 'funnel': {'class': 'admission-refused', 'phase': 'early', 'costMs': 30000}}
        observed, _, verdict = eval_report.observe(None, flow, None)
        self.assertEqual((observed, verdict), ('stopped', 'console'))
        row = eval_report.funnel_row(observed, verdict, None, flow)
        self.assertEqual(row, {'state': 'stopped', 'class': 'admission-refused', 'phase': 'early', 'costMs': 30000, 'source': 'console'})
        f = funnel.summarize([row, {'state': 'delivered'}])
        self.assertEqual((f['decided'], f['stopped'], f['earlyStops'], f['lateStops'], f['inProgress'], f['rate'], f['decidedRate']),
                         (2, 1, 1, 0, 0, 0.5, 0.5))

    def test_a_stopped_row_is_always_a_stop(self):
        # A console document without funnel views (an older console): the
        # flow's station and cause map through class_of.
        row = eval_report.funnel_row('stopped', 'console', None, {'outcome': 'failed', 'category': 'review-refused', 'station': 'review',
                                                                  'cause': 'criterion-conflict', 'funnel': None})
        self.assertEqual((row['state'], row['class'], row['phase'], row['source']), ('stopped', 'criterion-conflict', 'late', 'console-station'))
        # Nothing names the stop: other, late, cost unknown.
        row = eval_report.funnel_row('stopped', 'console', None, {'outcome': 'failed', 'funnel': None})
        self.assertEqual(row, {'state': 'stopped', 'class': 'other', 'phase': 'late', 'costMs': None, 'source': None})
        row = eval_report.funnel_row('stopped', 'battery', self.battery(stage=None), None)
        self.assertEqual((row['class'], row['phase']), ('other', 'late'))
        # Counted as a stop, so the decided rate is not inflated.
        f = funnel.summarize([{'state': 'delivered'}, row, {'state': 'incomplete'}])
        self.assertEqual((f['decided'], f['stopped'], f['incomplete'], f['inProgress'], f['decidedRate']), (2, 1, 1, 0, 0.5))


if __name__ == '__main__':
    unittest.main()
