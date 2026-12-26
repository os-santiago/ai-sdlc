#!/usr/bin/env python3
"""Mailbox read failures in the executor conformance harness (#1778)."""

import subprocess
import unittest

import verify_executor
from verify_executor import classify_read_failure, mailbox_read, settle_read_failure

RUNNING = {'running': {'startedAt': '2026-12-26T00:00:00Z'}}
TERMINATED = {'terminated': {'exitCode': 124}}


class FakeClock:
    def __init__(self, now=100.0):
        self.now = now
        self.sleeps = []

    def __call__(self):
        return self.now

    def sleep(self, seconds):
        self.sleeps.append(seconds)
        self.now += seconds


class Worker:
    """Reports the given states in order, then repeats the last one."""

    def __init__(self, *states):
        self.states = list(states)
        self.calls = 0

    def __call__(self):
        self.calls += 1
        if self.calls > 1000:
            raise AssertionError('settle loop never ends')
        return self.states[min(self.calls, len(self.states)) - 1]


def failure():
    return classify_read_failure(1, b'error: unable to upgrade connection: container not found\n')


class ClassifyReadFailureTest(unittest.TestCase):
    def test_names_each_failure_class(self):
        cases = (
            (None, b'', 'exec-timeout'),
            (124, b'', 'helper-deadline'),
            (1, b'error: unable to upgrade connection: pod does not exist', 'exec-transport'),
            (1, b'Error from server: error dialing backend', 'exec-transport'),
            (1, b'mailbox envelope changed or exceeded limit', 'helper-error'),
            (1, b'', 'helper-error'),
            (137, b'', 'unexpected-exit'),
        )
        for returncode, stderr, name in cases:
            with self.subTest(name=name, stderr=stderr):
                self.assertEqual(classify_read_failure(returncode, stderr)['class'], name)

    def test_keeps_exit_code_and_bounded_stderr(self):
        named = classify_read_failure(1, b'  mailbox envelope changed or exceeded limit\n')
        self.assertEqual(named, {'class': 'helper-error', 'exitCode': 1,
                                 'stderr': 'mailbox envelope changed or exceeded limit'})
        long = classify_read_failure(1, b'x' * 1000 + b'tail')
        self.assertEqual(len(long['stderr']), 400)
        self.assertTrue(long['stderr'].endswith('tail'))

    def test_description_names_the_class(self):
        text = verify_executor.describe_read_failure(failure())
        self.assertIn('class=exec-transport', text)
        self.assertIn('exit=1', text)
        self.assertIn('container not found', text)


class MailboxReadTest(unittest.TestCase):
    def test_returns_the_exec_result(self):
        calls = []

        def run(argv, **options):
            calls.append((argv, options))
            return subprocess.CompletedProcess(argv, 3, b'', b'')

        self.assertEqual(mailbox_read(['kubectl', 'exec'], run), (3, b'', b''))
        self.assertEqual(calls, [(['kubectl', 'exec'], {'capture_output': True, 'timeout': 10})])

    def test_a_hung_exec_is_a_named_outcome(self):
        def run(argv, **options):
            raise subprocess.TimeoutExpired(argv, options['timeout'], stderr=b'partial')

        returncode, stdout, stderr = mailbox_read(['kubectl', 'exec'], run)
        self.assertEqual((returncode, stdout, stderr), (None, b'', b'partial'))
        self.assertEqual(classify_read_failure(returncode, stderr)['class'], 'exec-timeout')


class SettleReadFailureTest(unittest.TestCase):
    def test_accepts_a_failure_once_the_worker_is_terminated(self):
        clock, worker = FakeClock(), Worker(TERMINATED)
        self.assertEqual(settle_read_failure(worker, failure(), clock.now + 60, clock, clock.sleep), TERMINATED)
        self.assertEqual((worker.calls, clock.sleeps), (1, []))

    def test_waits_for_the_reported_worker_exit(self):
        clock, worker = FakeClock(), Worker(RUNNING, RUNNING, TERMINATED)
        self.assertEqual(settle_read_failure(worker, failure(), clock.now + 60, clock, clock.sleep), TERMINATED)
        self.assertEqual(worker.calls, 3)
        self.assertEqual(clock.sleeps, [verify_executor.READ_FAILURE_POLL_SECONDS] * 2)

    def test_a_failure_while_the_worker_runs_is_final(self):
        clock, worker = FakeClock(), Worker(RUNNING)
        start = clock.now
        with self.assertRaises(ValueError) as raised:
            settle_read_failure(worker, failure(), start + 60, clock, clock.sleep)
        self.assertIn('Mailbox read failed: class=exec-transport', str(raised.exception))
        self.assertIn('worker still running', str(raised.exception))
        self.assertEqual(clock.now - start, verify_executor.READ_FAILURE_SETTLE_SECONDS)
        polls = int(verify_executor.READ_FAILURE_SETTLE_SECONDS / verify_executor.READ_FAILURE_POLL_SECONDS)
        self.assertEqual(worker.calls, polls + 1)

    def test_the_external_deadline_caps_the_wait(self):
        clock, worker = FakeClock(), Worker(RUNNING)
        start = clock.now
        with self.assertRaises(ValueError):
            settle_read_failure(worker, failure(), start + 2, clock, clock.sleep)
        self.assertEqual(clock.now - start, 2)

    def test_a_past_deadline_still_observes_once(self):
        clock = FakeClock()
        self.assertEqual(settle_read_failure(Worker(TERMINATED), failure(), clock.now - 1, clock, clock.sleep),
                         TERMINATED)
        with self.assertRaises(ValueError):
            settle_read_failure(Worker(RUNNING), failure(), clock.now - 1, clock, clock.sleep)
        self.assertEqual(clock.sleeps, [])

    def test_termination_observed_at_the_bound_is_accepted(self):
        clock = FakeClock()
        polls = int(verify_executor.READ_FAILURE_SETTLE_SECONDS / verify_executor.READ_FAILURE_POLL_SECONDS)
        worker = Worker(*([RUNNING] * polls + [TERMINATED]))
        self.assertEqual(settle_read_failure(worker, failure(), clock.now + 60, clock, clock.sleep), TERMINATED)
        self.assertEqual(worker.calls, polls + 1)


if __name__ == '__main__':
    unittest.main()
