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
            (('admission', 'needs-clarification'), ('admission-refused', 'early')),
            (('execution', 'uncertain'), ('generation-stopped', 'late')),
            (('execution', 'generation-no-change'), ('generation-no-change', 'late')),
            (('handoff', 'unsupported-recipe'), ('generation-stopped', 'late')),
            (('verification', 'comparison-failed'), ('verification-refused', 'late')),
            (('verification', 'already-satisfied'), ('already-satisfied', 'late')),
            (('review', 'rejected'), ('review-rejected', 'late')),
            (('review', 'criterion-conflict'), ('criterion-conflict', 'late')),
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
        ]
        f = funnel.summarize(rows)
        self.assertEqual((f['dispatched'], f['delivered'], f['alreadySatisfied'], f['stopped'], f['inProgress'], f['decided']),
                         (7, 1, 1, 4, 1, 6))
        self.assertEqual((f['rate'], f['decidedRate'], f['earlyStops'], f['lateStops'], f['earlyShare']), (0.2857, 0.3333, 1, 3, 0.25))
        self.assertEqual((f['earlyCostMs'], f['lateCostMs']), (2000, 7000))
        self.assertEqual([s['class'] for s in f['stops']], list(funnel.CLASS_NAMES))
        stops = {s['class']: s for s in f['stops']}
        self.assertEqual((stops['review-rejected']['count'], stops['review-rejected']['late'], stops['review-rejected']['costTotalMs']), (2, 2, 3000))
        # An unknown class is never dropped: it counts as other.
        self.assertEqual(stops['other']['count'], 1)
        self.assertEqual(stops['already-satisfied']['count'], 1)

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
        self.assertIsNone(eval_report.funnel_row('in-progress', 'battery', self.battery(), None))
        self.assertIsNone(eval_report.funnel_row('stopped', 'console', None, {'outcome': 'failed', 'funnel': None}))


if __name__ == '__main__':
    unittest.main()
