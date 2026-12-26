#!/usr/bin/env python3
"""Mailbox read failures in the executor conformance harness (#1778)."""

import contextlib
import inspect
import io
import json
import subprocess
import unittest

import verify_executor
from verify_executor import (classify_read_failure, drive_mailbox, mailbox_read, on_failed_read,
                             settle_read_failure)

RUNNING = {'running': {'startedAt': '2026-12-26T00:00:00Z'}}
TERMINATED = {'terminated': {'exitCode': 124}}
WAITING = {'waiting': {'reason': 'ContainerCreating'}}


def pod(worker, mailbox=RUNNING):
    # The mailbox container comes first: worker_state must pick the worker by name.
    return {'status': {'containerStatuses': [{'name': 'mailbox', 'state': mailbox},
                                             {'name': 'worker', 'state': worker}]}}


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

    def __init__(self, *states, clock=None, takes=0):
        self.states = list(states)
        self.calls = 0
        self.timeouts = []
        self.clock, self.takes = clock, takes

    def __call__(self, timeout):
        self.calls += 1
        self.timeouts.append(timeout)
        if self.calls > 1000:
            raise AssertionError('settle loop never ends')
        if self.clock is not None:
            self.clock.now += self.takes  # the query itself consumes time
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
            (1, b'unable to upgrade connection: container not found ("mailbox")', 'exec-transport'),
            (1, b'Unable to connect to the server: EOF', 'exec-transport'),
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
        # No query starts with a zero budget: the last one starts one poll before the bound.
        self.assertEqual(worker.calls, polls)
        self.assertNotIn('observation failed', str(raised.exception))

    def test_the_external_deadline_caps_the_wait(self):
        clock, worker = FakeClock(), Worker(RUNNING)
        start = clock.now
        with self.assertRaises(ValueError):
            settle_read_failure(worker, failure(), start + 2, clock, clock.sleep)
        self.assertEqual(clock.now - start, 2)

    def test_a_past_deadline_fails_without_an_unbounded_query(self):
        clock = FakeClock()
        worker = Worker(TERMINATED)
        with self.assertRaises(ValueError) as raised:
            settle_read_failure(worker, failure(), clock.now - 1, clock, clock.sleep)
        self.assertIn('class=exec-transport', str(raised.exception))
        self.assertIn('no worker observation before the deadline', str(raised.exception))
        self.assertEqual((worker.calls, clock.sleeps), (0, []))

    def test_termination_observed_at_the_bound_is_accepted(self):
        # The last query starts at 9.5 s, uses its whole 0.5 s budget and returns exactly at the bound.
        clock = FakeClock()
        start = clock.now
        worker = Worker(*([RUNNING] * 19))

        def observe(timeout):
            state = worker(timeout)
            if worker.calls == 20:
                clock.now += timeout
                return TERMINATED
            return state

        self.assertEqual(settle_read_failure(observe, failure(), start + 60, clock, clock.sleep), TERMINATED)
        self.assertEqual(clock.now - start, verify_executor.READ_FAILURE_SETTLE_SECONDS)
        self.assertEqual(worker.timeouts[-1], .5)

    def test_each_query_gets_only_the_remaining_budget(self):
        clock = FakeClock()
        worker = Worker(RUNNING, RUNNING, TERMINATED, clock=clock, takes=.25)
        self.assertEqual(settle_read_failure(worker, failure(), clock.now + 60, clock, clock.sleep), TERMINATED)
        bound = verify_executor.READ_FAILURE_SETTLE_SECONDS
        self.assertEqual(worker.timeouts, [bound, bound - .75, bound - 1.5])

    def test_a_termination_reported_after_the_bound_is_not_accepted(self):
        # A query that starts at 9.5 s and returns terminated 2 s later is outside the 10 s bound.
        clock = FakeClock()
        start = clock.now
        worker = Worker(*([RUNNING] * 19), clock=clock)

        def observe(timeout):
            state = worker(timeout)
            if worker.calls == 20:
                clock.now += 2
                return TERMINATED
            return state

        with self.assertRaises(ValueError) as raised:
            settle_read_failure(observe, failure(), start + 60, clock, clock.sleep)
        self.assertIn('class=exec-transport', str(raised.exception))
        self.assertIn('observed after the settle bound', str(raised.exception))
        self.assertEqual(worker.timeouts[-1], .5)

    def test_the_last_sleep_stops_at_the_bound(self):
        clock = FakeClock()
        start = clock.now
        with self.assertRaises(ValueError) as raised:
            settle_read_failure(Worker(RUNNING), failure(), start + .75, clock, clock.sleep)
        self.assertIn('worker still running', str(raised.exception))
        self.assertEqual(clock.sleeps, [.5, .25])
        self.assertEqual(clock.now - start, .75)

    def test_an_observation_error_keeps_the_read_failure_and_its_cause(self):
        clock = FakeClock()
        cause = ValueError('Executor Pod was replaced')

        def observe(timeout):
            raise cause

        with self.assertRaises(ValueError) as raised:
            settle_read_failure(observe, failure(), clock.now + 60, clock, clock.sleep)
        text = str(raised.exception)
        self.assertIn('Mailbox read failed: class=exec-transport; exit=1', text)
        self.assertIn('container not found', text)
        self.assertIn('worker observation failed: ValueError: Executor Pod was replaced', text)
        self.assertIs(raised.exception.__cause__, cause)

    def test_a_timed_out_query_keeps_the_read_failure(self):
        clock = FakeClock()

        def observe(timeout):
            raise subprocess.TimeoutExpired(['kubectl', 'get'], timeout)

        with self.assertRaises(ValueError) as raised:
            settle_read_failure(observe, failure(), clock.now + 60, clock, clock.sleep)
        self.assertIn('class=exec-transport', str(raised.exception))
        self.assertIsInstance(raised.exception.__cause__, subprocess.TimeoutExpired)


    def test_a_waiting_worker_is_not_terminated(self):
        clock = FakeClock()
        with self.assertRaises(ValueError):
            settle_read_failure(Worker(WAITING), failure(), clock.now + 60, clock, clock.sleep)


class Pods:
    """Full pod documents in order, then the last one again."""

    def __init__(self, *documents):
        self.documents = list(documents)
        self.calls = 0
        self.timeouts = []

    def __call__(self, timeout=None):
        self.calls += 1
        self.timeouts.append(timeout)
        if self.calls > 1000:
            raise AssertionError('loop never ends')
        return self.documents[min(self.calls, len(self.documents)) - 1]


class Reads:
    def __init__(self, *results):
        self.results = list(results)
        self.calls = 0

    def __call__(self):
        self.calls += 1
        if self.calls > len(self.results):
            raise AssertionError('read after the worker terminated')
        return self.results[self.calls - 1]


TRANSPORT_FAILURE = (1, b'', b'error: unable to upgrade connection: container not found\n')


def drive(pods, reads, expected_exit=124, handle=None, clock=None):
    clock = clock or FakeClock()
    handled = []

    def default(stdout):
        handled.append(stdout)
        return False

    return drive_mailbox(pods, reads, handle or default, expected_exit, clock.now + 25, lambda: 1,
                         clock=clock, sleep=clock.sleep), handled, clock


class OnFailedReadTest(unittest.TestCase):
    def test_a_running_worker_raises_with_the_class(self):
        clock = FakeClock()
        with self.assertRaises(ValueError) as raised, contextlib.redirect_stderr(io.StringIO()) as err:
            on_failed_read(1, b'mailbox envelope changed or exceeded limit', Pods(pod(RUNNING)), clock.now + 60,
                           clock, clock.sleep)
        self.assertIn('class=helper-error', str(raised.exception))
        self.assertEqual(err.getvalue(), '')

    def test_a_terminated_worker_is_accepted_printed_and_returned(self):
        clock = FakeClock()
        with contextlib.redirect_stderr(io.StringIO()) as err:
            pods = Pods(pod(RUNNING), pod(TERMINATED))
            got = on_failed_read(*TRANSPORT_FAILURE[::2], pods, clock.now + 2, clock, clock.sleep)
        self.assertEqual(got['class'], 'exec-transport')
        self.assertEqual(pods.timeouts, [2, 1.5])  # the pod query is bounded by the remaining budget
        self.assertEqual(json.loads(err.getvalue()), {'mailboxReadFailureAtWorkerExit': got})

    def test_the_worker_is_found_by_name_not_position(self):
        clock = FakeClock()
        # A terminated mailbox in front of a running worker is not the worker's exit.
        with self.assertRaises(ValueError), contextlib.redirect_stderr(io.StringIO()):
            on_failed_read(*TRANSPORT_FAILURE[::2], Pods(pod(RUNNING, mailbox=TERMINATED)), clock.now + 60,
                           clock, clock.sleep)
        with contextlib.redirect_stderr(io.StringIO()):
            on_failed_read(*TRANSPORT_FAILURE[::2], Pods(pod(TERMINATED, mailbox=RUNNING)), clock.now + 60,
                           clock, clock.sleep)


class DriveMailboxTest(unittest.TestCase):
    def test_an_accepted_failure_is_recorded_and_the_exit_code_still_decides(self):
        with contextlib.redirect_stderr(io.StringIO()):
            (exit_code, failures), _, _ = drive(Pods(pod(RUNNING), pod(RUNNING), pod(TERMINATED)),
                                                Reads(TRANSPORT_FAILURE))
        self.assertEqual(exit_code, 124)
        self.assertEqual([item['class'] for item in failures], ['exec-transport'])

    def test_a_wrong_exit_code_fails_after_an_accepted_read_failure(self):
        terminated_zero = {'terminated': {'exitCode': 0}}
        with self.assertRaises(ValueError) as raised, contextlib.redirect_stderr(io.StringIO()):
            drive(Pods(pod(RUNNING), pod(terminated_zero)), Reads(TRANSPORT_FAILURE))
        self.assertIn('SCC launcher exited 0', str(raised.exception))

    def test_a_read_failure_while_the_worker_runs_fails_with_its_class(self):
        with self.assertRaises(ValueError) as raised, contextlib.redirect_stderr(io.StringIO()):
            drive(Pods(pod(RUNNING)), Reads(TRANSPORT_FAILURE, (3, b'', b'')))
        self.assertIn('Mailbox read failed: class=exec-transport', str(raised.exception))
        self.assertIn('worker still running', str(raised.exception))

    def test_requests_are_handled_and_an_empty_mailbox_polls(self):
        (exit_code, failures), handled, clock = drive(
            Pods(pod(RUNNING), pod(RUNNING), pod(TERMINATED)), Reads((0, b'{"r":1}', b''), (3, b'', b'')))
        self.assertEqual((exit_code, failures, handled), (124, [], [b'{"r":1}']))
        self.assertEqual(clock.sleeps, [.1, .1])

    def test_a_held_request_polls_without_sleeping(self):
        (_, _), _, clock = drive(Pods(pod(RUNNING), pod(TERMINATED)), Reads((0, b'{}', b'')), handle=lambda _: True)
        self.assertEqual(clock.sleeps, [])

    def test_the_external_deadline_still_bounds_the_loop(self):
        with self.assertRaises(ValueError) as raised:
            drive(Pods(pod(RUNNING)), Reads(*([(3, b'', b'')] * 400)))
        self.assertIn('exceeded external deadline', str(raised.exception))

    def test_the_deadline_bounds_a_held_request_that_never_sleeps(self):
        clock = FakeClock()
        pods = Pods(pod(RUNNING))

        def observe():
            clock.now += 1  # each pod read takes time even when the loop never sleeps
            return pods()

        with self.assertRaises(ValueError) as raised:
            drive(observe, Reads(*([(0, b'{}', b'')] * 100)), handle=lambda _: True, clock=clock)
        self.assertIn('exceeded external deadline', str(raised.exception))

    def test_verify_wires_the_loop_and_reports_every_accepted_failure(self):
        # verify() needs a cluster; pin that it drives the mailbox through
        # drive_mailbox and puts its failures into the report.
        source = inspect.getsource(verify_executor.verify)
        self.assertIn('exit_code, read_failures = drive_mailbox(', source)
        self.assertIn('mailboxReadFailuresAtWorkerExit=read_failures', source)
        self.assertNotIn("['name'] == 'worker')", source)


if __name__ == '__main__':
    unittest.main()
