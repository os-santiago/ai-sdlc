"""Hosted OpenAI-compatible upstreams at install (issues #1603, #1604): a path
prefix, a list of egress addresses, omitSamplingParameters, and the probe's
bounded transient retry, the same policy as the gateways'."""
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import time
import socket
import threading
import unittest
from unittest.mock import patch

import install_doctor
import install_model_presets as presets
import install_model_probe as probe
import model_upstream_runtime_upgrade as upstreams

HTTPS = {'adapter': 'openai', 'url': 'https://models.team.example/oai/v1/chat/completions', 'model': 'hosted-model',
         'cidr': '', 'port': 443, 'seconds': 300, 'directAnswers': False, 'callSeconds': 330,
         'reviewCallSeconds': 170, 'credentialSecret': ''}
ADDRESSES = ['10.20.1.11/32', '10.20.1.12/32', '10.20.2.7/32']


class DocumentTests(unittest.TestCase):
    def test_a_path_prefix_is_accepted_and_every_other_rule_kept(self):
        for url in ('https://models.team.example/oai/v1/chat/completions',
                    'https://models.team.example/chat/completions',
                    'https://models.team.example/v1/chat/completions'):
            self.assertEqual(upstreams.validate_upstream(dict(HTTPS, url=url))['url'], url)
        self.assertEqual(upstreams.validate_upstream(dict(
            HTTPS, url='http://10.89.0.1:18090/prefix/v1/chat/completions', cidr='10.89.0.1/32', port=18090))['port'],
            18090)
        for url in ('https://models.team.example/oai/v1/chat/completions?api-version=1',
                    'https://models.team.example/oai/v1/chat/completions#x',
                    'https://user:pw@models.team.example/oai/v1/chat/completions',
                    'https://models.team.example/oai/../v1/chat/completions',
                    'https://models.team.example//chat/completions',
                    'https://models.team.example/oai/v1/completions',
                    'http://models.team.example/oai/v1/chat/completions',
                    'https://10.20.1.11/oai/v1/chat/completions'):
            with self.subTest(url=url), self.assertRaises(ValueError):
                upstreams.validate_upstream(dict(HTTPS, url=url))
        self.assertTrue(probe.safe_target('https://models.team.example/oai/v1/chat/completions'))
        self.assertFalse(probe.safe_target('https://models.team.example/oai/v1/chat/completions?x=1'))

    def test_a_list_of_private_addresses_renders_every_one_as_cidrs(self):
        values = upstreams.gateway_values(dict(HTTPS, cidr=ADDRESSES))['upstream']
        self.assertEqual((values['cidr'], values['cidrs']), ('', ADDRESSES))
        small = upstreams.gateway_values(dict(HTTPS, cidr=['10.20.1.0/24', 'fd00::1/128']))['upstream']
        self.assertEqual(small['cidrs'], ['10.20.1.0/24', 'fd00::1/128'])
        # One entry, or the string form, renders exactly as before.
        for cidr in (['10.20.1.11/32'], '10.20.1.11/32'):
            values = upstreams.gateway_values(dict(HTTPS, cidr=cidr))['upstream']
            self.assertEqual((values['cidr'], 'cidrs' in values), ('10.20.1.11/32', False))
        self.assertNotIn('cidrs', upstreams.gateway_values(HTTPS)['upstream'])

    def test_an_unsafe_or_ambiguous_list_is_refused(self):
        for cidr in ([], ['10.20.1.11/32'] * 2, ['10.20.1.0/24', '10.20.1.11/32'], ['8.8.8.8/32'],
                     ['10.20.0.0/16'], ['fd00::/64'], ['10.20.1.11'], ['10.20.1.11/32', ''],
                     ['10.0.0.%d/32' % n for n in range(9)], ['10.20.1.11/32', 7], '10.20.1.0/24',
                     {'a': '10.20.1.11/32'}, ['FD00::1/128']):
            with self.subTest(cidr=cidr), self.assertRaises(ValueError):
                upstreams.validate_upstream(dict(HTTPS, cidr=cidr))
        http = dict(HTTPS, url='http://10.89.0.1:18090/v1/chat/completions', port=18090)
        self.assertEqual(upstreams.gateway_values(dict(http, cidr=['10.89.0.1/32']))['upstream']['cidr'], '10.89.0.1/32')
        with self.assertRaisesRegex(ValueError, 'one CIDR required'):
            upstreams.validate_upstream(dict(http, cidr=['10.89.0.1/32', '10.89.0.2/32']))

    def test_omit_sampling_parameters_is_optional_and_strict(self):
        self.assertNotIn('omitSamplingParameters', upstreams.gateway_values(HTTPS)['upstream'])
        self.assertNotIn('omitSamplingParameters',
                         upstreams.gateway_values(dict(HTTPS, omitSamplingParameters=False))['upstream'])
        self.assertIs(upstreams.gateway_values(dict(HTTPS, omitSamplingParameters=True))['upstream']
                      ['omitSamplingParameters'], True)
        for value in ('true', 1, None):
            with self.subTest(value=value), self.assertRaises(ValueError):
                upstreams.validate_upstream(dict(HTTPS, omitSamplingParameters=value))


class PresetTests(unittest.TestCase):
    def test_the_openai_compatible_preset_writes_a_prefix_a_list_and_the_sampling_switch(self):
        document = presets.build_upstream('openai-compatible', url=HTTPS['url'], model='hosted-model', cidr=ADDRESSES,
                                          omitSamplingParameters=True)
        self.assertEqual((document['url'], document['cidr'], document['omitSamplingParameters']),
                         (HTTPS['url'], ADDRESSES, True))
        plain = presets.build_upstream('openai-compatible', url=HTTPS['url'], model='hosted-model')
        self.assertEqual(plain['cidr'], '')
        self.assertNotIn('omitSamplingParameters', plain)


class Paced(BaseHTTPRequestHandler):
    """A paced upstream: the first answers (with streamed_only, the first
    streamed answers) are scripted failures."""
    failures, seen, streamed_only = [], [], False

    def log_message(self, *args):
        pass

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
        Paced.seen.append((self.path, body))
        if Paced.failures and (body.get('stream') or not Paced.streamed_only):
            status, headers = Paced.failures.pop(0)
            return self.reply(status, json.dumps({'error': {'message': 'paced by admission'}}).encode(), headers)
        if body.get('stream'):
            call = {'index': 0, 'id': 'c', 'type': 'function', 'function': {'name': 'read_file', 'arguments': '{}'}}
            data = (b'data: ' + json.dumps({'choices': [{'index': 0, 'delta': {'tool_calls': [call]}}]}).encode()
                    + b'\n\ndata: [DONE]\n\n')
            return self.reply(200, data, {'Content-Type': 'text/event-stream'})
        self.reply(200, json.dumps({'choices': [{'message': {'role': 'assistant', 'content': 'OK'}}]}).encode())

    def reply(self, status, data, headers=None):
        self.send_response(status)
        for key, value in dict({'Content-Type': 'application/json'}, **(headers or {})).items():
            self.send_header(key, value)
        self.send_header('Content-Length', str(len(data)))
        self.end_headers()
        self.wfile.write(data)


class ModuleClock:
    """Stands in for the time module inside one module: its own monotonic
    and sleep, every other attribute the real module's."""

    def __init__(self, monotonic, sleep):
        self.monotonic, self.sleep = monotonic, sleep

    def __getattr__(self, name):
        return getattr(time, name)


class ProbeRetryTests(unittest.TestCase):
    """The probe's retry waits are recorded, never slept for real here, and
    never counted in its seconds."""

    @classmethod
    def setUpClass(cls):
        cls.server = ThreadingHTTPServer(('127.0.0.1', 0), Paced)
        cls.server.daemon_threads = True
        threading.Thread(target=cls.server.serve_forever, daemon=True).start()
        cls.url = 'http://127.0.0.1:%d/oai/v1/chat/completions' % cls.server.server_address[1]

    @classmethod
    def tearDownClass(cls):
        cls.server.shutdown()
        cls.server.server_close()

    def setUp(self):
        Paced.failures, Paced.seen, Paced.streamed_only, self.waits = [], [], False, []
        self.offset = [0.0]
        real = time.monotonic
        # Only the probe and the gateway policy see the paced clock: patching
        # the time module itself also recorded the sleeps of other threads,
        # such as a stub handler another test module left dripping (#1708).
        clock = ModuleClock(lambda: real() + self.offset[0], self.wait)
        for module in (probe, probe.upstream_policy):
            patcher = patch.object(module, 'time', clock)
            patcher.start()
            self.addCleanup(patcher.stop)

    def wait(self, seconds):
        self.waits.append(seconds)
        self.offset[0] += seconds

    def upstream(self, **extra):
        return dict(HTTPS, url=self.url, cidr='127.0.0.1/32', **extra)

    def test_a_429_then_200_is_reachable_and_honours_retry_after(self):
        Paced.failures = [(429, {'Retry-After': '4'})]
        result = probe.probe(self.upstream())
        self.assertEqual((result['status'], result['retries'], result['retryWaitSeconds']), ('reachable', 1, 4.0))
        self.assertEqual(self.waits, [4])
        # 4 s passed on the probe's clock, but its seconds exclude the wait.
        self.assertLess(result['seconds'], 1)
        self.assertEqual([path for path, _ in Paced.seen], ['/oai/v1/chat/completions'] * 3)

    def test_a_sleep_in_another_thread_is_neither_recorded_nor_skipped(self):
        # Issue #1708: the probe tests' /drip handler keeps sleeping in its own
        # thread after its test ends; those sleeps are not the probe's waits.
        stop, first, slept = threading.Event(), threading.Event(), []
        self.addCleanup(stop.set)

        def other():
            while not stop.is_set():
                started = time.perf_counter()
                time.sleep(0.01)
                slept.append(time.perf_counter() - started)
                first.set()
        thread = threading.Thread(target=other, daemon=True)
        thread.start()
        self.assertTrue(first.wait(5))
        Paced.failures = [(429, {'Retry-After': '4'})]
        result = probe.probe(self.upstream())
        stop.set()
        thread.join(5)
        self.assertFalse(thread.is_alive())
        self.assertEqual((result['status'], result.get('retries'), self.waits), ('reachable', 1, [4]))
        self.assertTrue(slept)
        self.assertGreaterEqual(min(slept), 0.009)  # really slept, not skipped by the probe's patch

    def test_a_passing_502_or_504_on_the_streamed_request_is_retried(self):
        Paced.failures, Paced.streamed_only = [(502, {}), (504, {})], True
        self.addCleanup(setattr, Paced, 'streamed_only', False)
        with patch.object(probe.upstream_policy.random, 'uniform', return_value=1.0):
            result = probe.probe(self.upstream())
        self.assertEqual((result['status'], result['retries'], self.waits), ('reachable', 2, [2, 5]))
        self.assertEqual([body.get('stream') for _, body in Paced.seen], [False, True, True, True])

    def test_a_persistent_429_fails_after_bounded_retries_with_a_clear_message(self):
        Paced.failures = [(429, {'Retry-After': '1'})] * 50
        with patch.object(probe.upstream_policy.random, 'uniform', return_value=1.0):
            result = probe.probe(self.upstream())
        # The gateway's retry window (issue #1634), bounded by the probe's own
        # window and PROBE_RETRY_MIN_SECONDS: the backoff ladder, with the 1 s
        # Retry-After as a lower bound, until too little window is left.
        retries = len(Paced.seen) - 1
        self.assertGreaterEqual(retries, 3)
        self.assertEqual(self.waits[:3], [2, 5, 10])
        self.assertTrue(all(wait >= 1 for wait in self.waits), self.waits)
        self.assertEqual((result['status'], result['httpStatus'], result['retries']), ('unavailable', 429, retries))
        self.assertEqual(len(Paced.seen), retries + 1)
        waited = '%.1f' % result['retryWaitSeconds']
        with self.assertRaisesRegex(ValueError, r'http-status: HTTP 429: paced by admission \(after %d transient '
                                    r'retries, %s s waited\); likely cause: the upstream is rate limiting .*'
                                    r'honouring Retry-After' % (retries, waited.replace('.', '\\.'))):
            probe.preflight({'upstream': self.upstream()}, None, False, None,
                            probe_fn=lambda upstream, credential: result)

    def test_a_long_retry_after_a_short_window_or_a_refusal_is_not_retried(self):
        for failure, seconds in (((429, {'Retry-After': '45'}), 30), ((429, {'Retry-After': '3'}), 7),
                                 ((400, {}), 30), ((401, {}), 30), ((500, {}), 30)):
            Paced.failures, Paced.seen, self.waits = [failure], [], []
            with self.subTest(failure=failure, seconds=seconds):
                result = probe.probe(self.upstream(), seconds=seconds)
                self.assertEqual((result['status'], len(Paced.seen), self.waits), ('unavailable', 1, []))
                self.assertNotIn('retries', result)

    def test_a_wait_whose_retry_the_window_then_refuses_is_still_recorded(self):
        # A 1 s Retry-After that really takes 3 s leaves under the 5 s minimum
        # of a 7 s window: no retry, but the wait is reported, not dropped.
        def slow(seconds):
            self.waits.append(seconds)
            self.offset[0] += 3
        Paced.failures = [(429, {'Retry-After': '1'})]
        # The jitter is pinned so the backoff step (1 s) is no longer than the
        # Retry-After, which is then the wait (a lower bound, issue #1634).
        with patch.object(probe.upstream_policy.time, 'sleep', side_effect=slow), \
                patch.object(probe.upstream_policy.random, 'uniform', return_value=0.5):
            result = probe.probe(self.upstream(), seconds=7)
        self.assertEqual((result['httpStatus'], result['retries'], result['retryWaitSeconds'], self.waits),
                         (429, 0, 3.0, [1]))
        self.assertEqual(len(Paced.seen), 1)
        self.assertIn('(after 0 transient retries, 3.0 s waited)', probe.describe(result))

    def test_the_watchdog_timeout_keeps_the_retry_accounting_and_excludes_the_wait(self):
        release = threading.Event()
        self.addCleanup(release.set)
        started = []

        def blocking(seconds):
            started.append(time.monotonic())
            release.wait(10)  # still waiting when the watchdog gives up
        Paced.failures = [(429, {'Retry-After': '1'})]
        with patch.object(probe, 'PROBE_RETRY_MIN_SECONDS', 0), \
                patch.object(probe.upstream_policy.time, 'sleep', side_effect=blocking):
            result = probe.probe(self.upstream(), seconds=3)
        self.assertEqual((result['status'], result['errorClass'], result['retries']), ('unavailable', 'timeout', 0))
        self.assertTrue(started)
        self.assertGreaterEqual(result['retryWaitSeconds'], 2.5)
        self.assertLess(result['seconds'], 1.5)  # the wait in progress is not counted

    def test_omit_sampling_parameters_sends_no_temperature_on_either_request(self):
        self.assertEqual(probe.probe(self.upstream())['status'], 'reachable')
        self.assertEqual([body.get('temperature') for _, body in Paced.seen], [0, 0])
        Paced.seen = []
        self.assertEqual(probe.probe(self.upstream(omitSamplingParameters=True))['status'], 'reachable')
        self.assertEqual(len(Paced.seen), 2)
        self.assertFalse([body for _, body in Paced.seen if 'temperature' in body])
        # The same rule as the gateway's adapter: one list of parameters.
        self.assertEqual(probe.upstream_policy.SAMPLING_PARAMETERS, ('temperature',))


def resolving(*addresses):
    def resolve(host, port, family=0, kind=0):
        if host != 'models.team.example':
            raise socket.gaierror('unknown')
        return [(socket.AF_INET6 if ':' in a else socket.AF_INET, socket.SOCK_STREAM, 6, '', (a, port))
                for a in addresses]
    return resolve


class EgressPreflightTests(unittest.TestCase):
    REACHABLE = staticmethod(lambda upstream, credential: {'status': 'reachable', 'httpStatus': 200})

    def preflight(self, cidr, resolve, skip=False):
        upstream = upstreams.gateway_values(dict(HTTPS, cidr=cidr))
        return probe.preflight(upstream, None, skip, None, probe_fn=self.REACHABLE, resolve=resolve)

    def test_every_resolved_address_listed_passes_silently(self):
        report = self.preflight(ADDRESSES, resolving('10.20.1.11', '10.20.1.12', '10.20.2.7'))
        self.assertEqual(report['result'], 'reachable')
        self.assertNotIn('egress', report)
        self.assertIsNone(probe.egress_warning(report))

    def test_addresses_outside_the_list_warn_with_the_remedy(self):
        report = self.preflight('10.20.1.11/32', resolving('10.20.1.11', '10.20.1.12', '10.20.2.7'))
        self.assertEqual(report['egress'], {'resolved': 3, 'outside': ['10.20.1.12', '10.20.2.7']})
        warning = probe.egress_warning(report)
        self.assertIn('3 address(es), 2 outside the gateways\' egress rule (10.20.1.12, 10.20.2.7)', warning)
        self.assertIn(probe.EGRESS_REASON, warning)
        self.assertIn('"cidr"', warning)

    def test_no_resolved_address_inside_is_refused_before_any_request(self):
        def never(*args):
            raise AssertionError('no probe expected')
        upstream = upstreams.gateway_values(dict(HTTPS, cidr=['10.20.1.11/32']))
        with self.assertRaisesRegex(ValueError, r'model-upstream-egress-mismatch.*drop every connection.*'
                                                r'--skip-model-probe'):
            probe.preflight(upstream, None, False, None, probe_fn=never, resolve=resolving('10.40.0.1'))

    def test_public_answers_unresolved_names_and_skips_are_not_outside(self):
        # A public IPv4 address is admitted by the public TCP 443 rule.
        self.assertNotIn('egress', self.preflight(['10.20.1.11/32'], resolving('10.20.1.11', '203.0.113.7')))
        self.assertNotIn('egress', self.preflight('', resolving('203.0.113.7', '2001:db8::7')))  # dual-stack public
        self.assertNotIn('egress', self.preflight(['10.20.1.11/32'], resolving()))
        self.assertNotIn('egress', self.preflight(['10.20.1.11/32'], lambda *a: (_ for _ in ()).throw(OSError())))

        def never(*args):
            raise AssertionError('no resolution expected')
        self.assertEqual(self.preflight(['10.20.1.11/32'], never, skip=True)['result'], 'skipped')

    def test_ipv6_answers_outside_the_listed_networks_are_not_admitted(self):
        report = self.preflight(['10.20.1.11/32'], resolving('10.20.1.11', 'fd00::9'))
        self.assertEqual(report['egress'], {'resolved': 2, 'outside': ['fd00::9']})
        with self.assertRaisesRegex(ValueError, 'model-upstream-egress-mismatch'):
            self.preflight(['10.20.1.11/32'], resolving('fd00::9'))
        self.assertNotIn('egress', self.preflight(['10.20.1.11/32', 'fd00::9/128'], resolving('10.20.1.11', 'fd00::9')))

    def test_https_without_cidr_warns_on_private_answers_without_stopping(self):
        # The public rule excludes private ranges: a private answer is dropped.
        report = self.preflight('', resolving('10.40.0.1', 'fd00::5'))
        self.assertEqual(report['egress'], {'resolved': 2, 'outside': ['10.40.0.1', 'fd00::5']})
        self.assertIn('Warning:', probe.egress_warning(report))
        self.assertEqual(report['result'], 'reachable')  # split DNS is possible: no refusal

    def test_the_resolution_has_its_own_deadline(self):
        release = threading.Event()
        self.addCleanup(release.set)

        def hanging(*args):
            release.wait(10)
            return []
        started = time.monotonic()
        self.assertIsNone(probe.egress_check(dict(HTTPS, cidr='10.20.1.11/32'), hanging, seconds=0.2))
        self.assertLess(time.monotonic() - started, 2)


class DoctorTargetTests(unittest.TestCase):
    def test_gateways_differing_on_sampling_are_not_probed_as_one(self):
        def never(*args):
            raise AssertionError('no probe expected')
        base = {'adapter': 'openai', 'url': HTTPS['url'], 'model': 'hosted-model', 'seconds': '300',
                'directAnswers': False, 'credential': False, 'privateCA': False}
        configured = {'ai-sdlc-worker': dict(base, omitSamplingParameters=True),
                      'ai-sdlc-verifier': dict(base, omitSamplingParameters=False)}
        self.assertEqual(install_doctor.host_probe(configured, None, never, None),
                         {'status': 'skipped', 'reason': 'model-upstream-ambiguous'})
        sent = []
        same = {name: dict(base, omitSamplingParameters=True) for name in configured}
        install_doctor.host_probe(same, None, lambda target, credential: sent.append(target) or {'status': 'reachable'},
                                  None)
        self.assertIs(sent[0]['omitSamplingParameters'], True)


if __name__ == '__main__':
    unittest.main()
