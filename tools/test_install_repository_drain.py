"""Tests for the repository drain (issue #1642)."""
from pathlib import Path
import re
import unittest

import install_repository_drain as drain

ROOT = Path(__file__).resolve().parents[1]
REPOSITORY = 'owner/ai-sdlc-eval-a'


def values(intake_paused=False, paused=False):
    return {'runtime': {'paused': paused, 'intakePaused': intake_paused, 'replicas': 1}, 'other': {'kept': True}}


def report(repository=REPOSITORY, **counts):
    full = {name: 0 for name in drain.CLASSES}
    full.update(counts)
    busy = any(full[name] for name in drain.CLASSES if name != 'awaitingMerge')
    return {'version': drain.REPORT_VERSION, 'repository': repository, 'counts': full, 'busy': busy,
            'quiescent': not busy and full['awaitingMerge'] == 0}


class Clock:
    def __init__(self):
        self.now = 0.0

    def __call__(self):
        return self.now

    def sleep(self, seconds):
        self.now += seconds


class Harness:
    def __init__(self, reports):
        self.reports = list(reports)
        self.applied = []
        self.clock = Clock()

    def apply(self, desired):
        self.applied.append(desired)

    def inspect(self):
        value = self.reports.pop(0) if len(self.reports) > 1 else self.reports[0]
        if isinstance(value, Exception):
            raise value
        return value

    def run(self, source=None, **options):
        options.setdefault('timeout', 30)
        options.setdefault('interval', 5)
        return drain.drain(values() if source is None else source, self.apply, self.inspect, REPOSITORY,
                           clock=self.clock, sleep=self.clock.sleep, **options)


class ClassesTests(unittest.TestCase):
    def test_classes_are_the_go_reports_json_names_in_order(self):
        # Oracle: the Go struct the migrator encodes is the source of truth.
        source = (ROOT / 'runtime/k8s/internal/store/repository_quiescence.go').read_text()
        body = source[source.index('type RepositoryQuiescence struct'):]
        body = body[:body.index('\n}\n')]
        self.assertEqual(tuple(re.findall(r'`json:"([A-Za-z]+)"`', body)), drain.CLASSES)


class DrainTests(unittest.TestCase):
    def test_pauses_intake_and_returns_once_quiescent(self):
        h = Harness([report(executions=1, feedbackIntents=2), report(verificationHandoffs=1), report()])
        result = h.run()
        self.assertEqual(result, {'version': drain.VERSION, 'repository': REPOSITORY, 'quiescent': True, 'intakePaused': True,
                                  'parkedAwaitingMerge': 0, 'pausedByDrain': True})
        self.assertEqual(h.applied, [{'runtime': {'paused': False, 'intakePaused': True, 'replicas': 1}, 'other': {'kept': True}}])
        self.assertEqual(h.clock.now, 10)

    def test_each_class_blocks_until_it_drains(self):
        for name in drain.CLASSES:
            with self.subTest(name=name):
                h = Harness([report(**{name: 1})])
                with self.assertRaises(drain.DrainTimeout) as raised:
                    h.run()
                self.assertEqual(str(raised.exception), 'Repository drain timed out with work in flight: %s=1' % name)

    def test_awaiting_merge_blocks_unless_parked(self):
        h = Harness([report(awaitingMerge=2)])
        with self.assertRaisesRegex(drain.DrainTimeout, 'awaitingMerge=2$'):
            h.run()
        parked = Harness([report(awaitingMerge=2)])
        result = parked.run(park_awaiting_merge=True)
        self.assertEqual(result['parkedAwaitingMerge'], 2)
        self.assertEqual(len(parked.applied), 1)
        # Parking never hides work in flight.
        busy = Harness([report(awaitingMerge=2, merges=1)])
        with self.assertRaisesRegex(drain.DrainTimeout, 'with work in flight: merges=1$'):
            busy.run(park_awaiting_merge=True)

    def test_timed_out_drain_changes_nothing(self):
        source = values()
        h = Harness([report(uncertainEffects=1, executions=3)])
        with self.assertRaises(drain.DrainTimeout) as raised:
            h.run(source=source, timeout=12)
        self.assertEqual(str(raised.exception), 'Repository drain timed out with work in flight: executions=3 uncertainEffects=1')
        self.assertEqual(h.applied[-1], values())  # the original values are restored
        self.assertEqual(len(h.applied), 2)
        self.assertEqual(source, values())
        self.assertLessEqual(h.clock.now, 12)

    def test_quiescent_report_after_the_deadline_is_a_timeout(self):
        h = Harness([report()])
        slow = h.inspect

        def inspect():
            h.clock.now += 2
            return slow()
        h.inspect = inspect
        with self.assertRaisesRegex(drain.DrainTimeout, 'with work in flight: none$'):
            h.run(timeout=1)
        self.assertEqual(h.applied[-1], values())

    def test_already_paused_intake_is_never_applied(self):
        h = Harness([report()])
        self.assertFalse(h.run(source=values(intake_paused=True))['pausedByDrain'])
        self.assertEqual(h.applied, [])
        timed = Harness([report(executions=1)])
        with self.assertRaises(drain.DrainTimeout):
            timed.run(source=values(intake_paused=True))
        self.assertEqual(timed.applied, [])

    def test_unavailable_inspection_keeps_polling_then_times_out(self):
        h = Harness([ValueError('private-sentinel'), report()])
        self.assertTrue(h.run()['quiescent'])
        never = Harness([ValueError('private-sentinel')])
        with self.assertRaisesRegex(drain.DrainTimeout, r'inspection was unavailable \(unknown x7\): ') as raised:
            never.run()
        self.assertNotIn('private-sentinel', str(raised.exception))
        self.assertEqual(raised.exception.reasons, {'unknown': 7})
        self.assertEqual(never.applied[-1], values())

    def test_a_timeout_names_the_reason_classes_of_the_unavailable_inspections(self):
        # Issue #1686: never a bare "unavailable" again.
        h = Harness([drain.InspectionUnavailable('maintenance-lock-busy'), drain.InspectionUnavailable('maintenance-lock-busy'),
                     drain.InspectionUnavailable('port-forward-failed'), drain.InspectionUnavailable('maintenance-lock-busy')])
        with self.assertRaises(drain.DrainTimeout) as raised:
            h.run(timeout=30)
        self.assertEqual(raised.exception.reasons, {'maintenance-lock-busy': 6, 'port-forward-failed': 1})
        self.assertEqual(str(raised.exception),
                         'Repository drain timed out: the quiescence inspection was unavailable (maintenance-lock-busy x6, '
                         'port-forward-failed x1): ' + drain.REASONS['maintenance-lock-busy'])
        self.assertEqual(h.applied[-1], values())
        # Work in flight seen earlier: the counts first, then the reasons.
        mixed = Harness([report(executions=1), drain.InspectionUnavailable('statement-timeout')])
        with self.assertRaises(drain.DrainTimeout) as raised:
            mixed.run(timeout=10)
        self.assertEqual(str(raised.exception), 'Repository drain timed out with work in flight: executions=1; the '
                         'quiescence inspection was also unavailable (statement-timeout x2)')

    def test_a_failed_forward_keeps_its_kubectl_error_class(self):
        h = Harness([drain.InspectionUnavailable('port-forward-failed', 'forbidden')])
        with self.assertRaises(drain.DrainTimeout) as raised:
            h.run(timeout=5)
        self.assertEqual(raised.exception.reasons, {'port-forward-failed(forbidden)': 2})
        self.assertTrue(str(raised.exception).endswith('(port-forward-failed(forbidden) x2): '
                                                       + drain.REASONS['port-forward-failed']))
        # A detail only for a forward, and only from the closed set.
        self.assertIsNone(drain.InspectionUnavailable('statement-timeout', 'forbidden').detail)
        self.assertIsNone(drain.InspectionUnavailable('port-forward-failed', 'private-sentinel').detail)
        import bootstrap_database_forward
        self.assertEqual(drain.FORWARD_DETAILS, bootstrap_database_forward.FAILURES)

    def test_reasons_are_a_closed_vocabulary(self):
        self.assertEqual(drain.InspectionUnavailable('private-sentinel').reason, 'unknown')
        self.assertNotIn('private-sentinel', str(drain.InspectionUnavailable('private-sentinel')))
        self.assertTrue(set(drain.PERMANENT_REASONS) <= set(drain.REASONS))
        self.assertTrue(set(drain.MIGRATOR_REASONS.values()) <= set(drain.REASONS))
        self.assertIsInstance(drain.InspectionDenied(), drain.InspectionUnavailable)
        self.assertEqual(drain.InspectionDenied().reason, 'identity-refused')

    def test_migrator_reasons_match_the_go_vocabulary(self):
        # Oracle: the store's reason constants and the migrator's identity suffix.
        source = (ROOT / 'runtime/k8s/internal/store/repository_quiescence.go').read_text()
        constants = set(re.findall(r'QuiescenceReason[A-Za-z]+ = "([a-z-]+)"', source))
        command = (ROOT / 'runtime/k8s/components/migrator/cmd/repository_quiescence.go').read_text()
        self.assertIn('denied("maintenance-identity")', command)
        self.assertEqual(set(drain.MIGRATOR_REASONS), constants | {'maintenance-identity'})

    def test_migrator_reason_reads_only_the_fixed_refusal(self):
        for stderr, reason in (
                ('2026/12/23 16:27:31 repository quiescence inspection denied: maintenance-lock-busy\n', 'maintenance-lock-busy'),
                ('Error: repository quiescence inspection denied: maintenance-identity\n', 'identity-refused'),
                ('repository quiescence inspection denied: statement-timeout', 'statement-timeout'),
                ('noise\nrepository quiescence inspection denied: connection-failed\n', 'connection-failed'),
                ('repository quiescence inspection denied: invalid-request', 'invalid-request'),
                ('repository quiescence inspection denied: query-failed', 'query-failed'),
                # A pre-#1686 migrator: no suffix.
                ('2026/12/23 16:27:31 repository quiescence inspection denied\n', 'unknown'),
                ('repository quiescence inspection denied: private-sentinel', 'unknown'),
                ('repository quiescence inspection denied: maintenance-lock-busy and more', 'unknown'),
                ('repository quiescence inspection denied: maintenance-lock-busy\nlater line', 'unknown'),
                ('', 'unknown'), (None, 'unknown')):
            with self.subTest(stderr=stderr):
                self.assertEqual(drain.migrator_reason(stderr), reason)

    def test_invalid_report_is_refused_and_restored(self):
        bad = report()
        bad_reports = [dict(bad, version='other'), report(repository='owner/other'), dict(bad, extra=1),
                       dict(bad, busy=True), dict(bad, quiescent=False), dict(bad, counts=dict(bad['counts'], executions=-1)),
                       dict(bad, counts=dict(bad['counts'], executions=True)), dict(bad, counts={'executions': 0}), None, []]
        for value in bad_reports:
            with self.subTest(value=value):
                h = Harness([value])
                with self.assertRaises(ValueError) as raised:
                    h.run()
                self.assertNotIsInstance(raised.exception, drain.DrainTimeout)
                self.assertEqual(h.applied[-1], values())

    def test_restore_failure_says_the_intake_stays_paused(self):
        h = Harness([report(executions=1)])
        calls = []

        def apply(desired):
            calls.append(desired)
            if len(calls) == 2:
                raise RuntimeError('private-sentinel')
        h.apply = apply
        with self.assertRaises(drain.IntakeRestoreFailed) as raised:
            h.run()
        self.assertNotIsInstance(raised.exception, ValueError)
        self.assertEqual(str(raised.exception),
                         'Repository drain timed out with work in flight: executions=1; restoring the original intake setting failed, so the intake stays paused')

    def test_denied_identity_fails_fast_and_restores(self):
        h = Harness([drain.InspectionDenied('identity-refused')])
        calls = []
        h.inspect_calls = calls
        inner = h.inspect

        def inspect():
            calls.append(1)
            return inner()
        h.inspect = inspect
        with self.assertRaises(drain.InspectionDenied):
            h.run(timeout=60)
        self.assertEqual(len(calls), 1)  # no polling until the deadline
        self.assertEqual(h.clock.now, 0)
        self.assertEqual(h.applied[-1], values())

    def test_refuses_a_paused_runtime_and_invalid_bounds(self):
        h = Harness([report()])
        for source in (values(paused=True), {'runtime': {'paused': False}}, {}, []):
            with self.subTest(source=source), self.assertRaises(ValueError):
                h.run(source=source)
        for options in ({'timeout': 0}, {'timeout': 3601}, {'timeout': 1.5}, {'interval': 0}, {'interval': 61},
                        {'park_awaiting_merge': 'yes'}):
            with self.subTest(options=options), self.assertRaises(ValueError):
                h.run(**options)
        self.assertEqual(h.applied, [])


if __name__ == '__main__':
    unittest.main()
