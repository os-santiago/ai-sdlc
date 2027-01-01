"""Tests for tools/ci_install_syft.py (issue #1824). No network, no real waits."""
import hashlib
import http.client
import io
from pathlib import Path
import re
import socket
import ssl
import stat
import sys
import tarfile
import tempfile
import threading
import time
import unittest
from unittest import mock
import urllib.error
import urllib.request

sys.path.insert(0, str(Path(__file__).resolve().parent))
import ci_install_syft as syft  # noqa: E402

BINARY = b'\x7fELF fake syft binary'


def archive(members=(('syft', BINARY),), symlink=False):
    buffer = io.BytesIO()
    with tarfile.open(fileobj=buffer, mode='w:gz') as tar:
        for name, data in members:
            info = tarfile.TarInfo(name)
            if symlink and name == 'syft':
                info.type, info.linkname = tarfile.SYMTYPE, '/bin/sh'
                tar.addfile(info)
                continue
            info.size = len(data)
            tar.addfile(info, io.BytesIO(data))
    return buffer.getvalue()


def sha(data):
    return hashlib.sha256(data).hexdigest()


class Clock:
    """A fake monotonic clock; sleeping and reading advance it."""

    def __init__(self, now=1000.0):
        self.now = now
        self.sleeps = []

    def __call__(self):
        return self.now

    def sleep(self, seconds):
        self.sleeps.append(seconds)
        self.now += seconds


class Response:
    """Behaves like http.client.HTTPResponse for the body: read1 returns at most
    one chunk, and a body cut short by the server ends with b'' and no
    exception. length is the Content-Length header (None: no header)."""

    def __init__(self, data, length='auto', chunk=1 << 20, clock=None, per_read=0.0, error=None):
        self.stream = io.BytesIO(data)
        self.headers = {} if length is None else {'Content-Length': str(len(data) if length == 'auto' else length)}
        self.chunk, self.clock, self.per_read, self.error, self.reads = chunk, clock, per_read, error, 0

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False

    def read1(self, limit=-1):
        self.reads += 1
        if self.clock is not None:
            self.clock.now += self.per_read
        if self.error is not None:
            raise self.error
        return self.stream.read(min(limit, self.chunk) if limit >= 0 else self.chunk)


def http_error(code):
    return urllib.error.HTTPError(syft.SYFT_URL, code, 'status %d' % code, {}, None)


class Opener:
    """Answers each attempt from the script: an exception to raise, a Response,
    or bytes. IncompleteRead is raised by the read, as http.client does for a
    chunked body cut short."""

    def __init__(self, *script, clock=None, per_call=0.0):
        self.script, self.calls, self.clock, self.per_call = list(script), [], clock, per_call

    def __call__(self, request, timeout):
        self.calls.append((request.full_url, timeout, request.get_header('User-agent')))
        if self.clock is not None:
            self.clock.now += self.per_call
        outcome = self.script.pop(0)
        if isinstance(outcome, http.client.IncompleteRead):
            return Response(b'', error=outcome)
        if isinstance(outcome, BaseException):
            raise outcome
        return outcome if isinstance(outcome, Response) else Response(outcome)


class FetchRetryTests(unittest.TestCase):
    def fetch(self, opener, clock=None):
        clock = clock or Clock()
        logs = []
        try:
            data = syft.fetch(syft.SYFT_URL, opener=opener, sleep=clock.sleep, log=logs.append, clock=clock)
            return data, clock.sleeps, logs
        except syft.InstallError as error:
            return error, clock.sleeps, logs

    def test_success_on_the_first_attempt_does_not_wait(self):
        opener = Opener(b'data')
        data, sleeps, _ = self.fetch(opener)
        self.assertEqual(data, b'data')
        self.assertEqual(sleeps, [])
        self.assertEqual(opener.calls, [(syft.SYFT_URL, syft.TIMEOUT, syft.USER_AGENT)])
        self.assertEqual(syft.TIMEOUT, 30)

    def test_each_transient_failure_is_retried_with_the_backoff_ladder(self):
        transient = [http_error(403), http_error(408), http_error(429), http_error(500), http_error(502),
                     http_error(503),
                     http_error(504), http_error(599), urllib.error.URLError(socket.gaierror('dns')),
                     urllib.error.URLError(ConnectionRefusedError('refused')), ConnectionResetError('reset'),
                     TimeoutError('read timed out'), socket.timeout('timed out'),
                     http.client.RemoteDisconnected('closed'), http.client.IncompleteRead(b'partial', 10),
                     ssl.SSLError('decryption failed or bad record mac'), ssl.SSLEOFError('EOF in violation'),
                     urllib.error.URLError(ssl.SSLError('handshake failure')),
                     Response(b'a' * 5000, length=100000), Response(b'abc', length='1e3')]
        for failure in transient:
            with self.subTest(failure=repr(failure)):
                opener = Opener(failure, b'data')
                data, sleeps, logs = self.fetch(opener)
                self.assertEqual(data, b'data')
                self.assertEqual(sleeps, [syft.BACKOFF[0]])
                self.assertEqual(len(opener.calls), 2)
                self.assertIn('attempt 1/%d' % syft.ATTEMPTS, logs[0])

    def test_a_permanent_failure_is_not_retried_and_is_named(self):
        for code in (400, 401, 404, 410, 418, 451, 499, 600):
            with self.subTest(code=code):
                opener = Opener(http_error(code), b'data')
                error, sleeps, _ = self.fetch(opener)
                self.assertIsInstance(error, syft.InstallError)
                self.assertIn('HTTP %d' % code, str(error))
                self.assertIn('not retried', str(error))
                self.assertEqual(sleeps, [])
                self.assertEqual(len(opener.calls), 1)

    def test_the_positive_twin_of_a_refusal_succeeds(self):
        # The same 404 position answered by data: the request itself is fine.
        opener = Opener(b'data')
        self.assertEqual(self.fetch(opener)[0], b'data')

    def test_the_retry_is_bounded_and_the_last_cause_is_named(self):
        opener = Opener(*[http_error(503)] * (syft.ATTEMPTS - 1), http_error(429), b'never read')
        error, sleeps, logs = self.fetch(opener)
        self.assertIsInstance(error, syft.InstallError)
        self.assertEqual(len(opener.calls), syft.ATTEMPTS)
        self.assertEqual(sleeps, list(syft.BACKOFF[:syft.ATTEMPTS - 1]))
        self.assertLessEqual(sum(sleeps), 120)
        self.assertEqual(len(logs), syft.ATTEMPTS - 1)
        self.assertIn('failed %d times' % syft.ATTEMPTS, str(error))
        self.assertIn('HTTP 429', str(error))
        self.assertEqual(len(syft.BACKOFF), syft.ATTEMPTS - 1)
        self.assertTrue(all(0 < delay <= 60 for delay in syft.BACKOFF))

    def test_a_connection_error_that_persists_is_named(self):
        opener = Opener(*[urllib.error.URLError(ConnectionRefusedError('refused'))] * syft.ATTEMPTS)
        error = self.fetch(opener)[0]
        self.assertIsInstance(error, syft.InstallError)
        self.assertIn('connection error', str(error))
        self.assertIn('refused', str(error))

    def test_a_retry_then_a_permanent_failure_stops_at_once(self):
        opener = Opener(http_error(503), http_error(404), b'never read')
        error, sleeps, _ = self.fetch(opener)
        self.assertIn('HTTP 404', str(error))
        self.assertEqual(sleeps, [syft.BACKOFF[0]])
        self.assertEqual(len(opener.calls), 2)

    def test_an_oversized_download_is_refused_without_retry(self):
        with mock.patch.object(syft, 'MAX_ARCHIVE_BYTES', 3):
            for oversized in (Response(b'four'), Response(b'four', length=None), Response(b'ab', length=4)):
                with self.subTest(headers=oversized.headers):
                    opener = Opener(oversized, b'ok')
                    error = self.fetch(opener)[0]
                    self.assertIn('larger than 3 bytes', str(error))
                    self.assertEqual(len(opener.calls), 1)

    def test_a_body_cut_short_without_an_error_is_retried_and_named(self):
        # The server closes cleanly after 5000 of 100000 bytes: the read ends
        # with short data and no exception, as http.client behaves.
        short = Response(b'a' * 5000, length=100000)
        opener = Opener(short, b'data')
        data, sleeps, logs = self.fetch(opener)
        self.assertEqual(data, b'data')
        self.assertEqual(short.reads, 2)
        self.assertEqual(sleeps, [syft.BACKOFF[0]])
        self.assertIn('a truncated body (5000 of 100000 bytes)', logs[0])
        opener = Opener(*[Response(b'a' * 5000, length=100000) for _ in range(syft.ATTEMPTS)])
        error = self.fetch(opener)[0]
        self.assertIn('the last failure was a truncated body (5000 of 100000 bytes)', str(error))
        self.assertNotIn('checksum', str(error))

    def test_the_positive_twin_of_a_short_body_is_a_complete_one(self):
        whole = Response(b'a' * 5000, length=5000, chunk=1000)
        self.assertEqual(self.fetch(Opener(whole))[0], b'a' * 5000)
        self.assertEqual(whole.reads, 6)
        self.assertEqual(self.fetch(Opener(Response(b'abc', length=None)))[0], b'abc')
        too_long = Opener(*[Response(b'abcd', length=3) for _ in range(syft.ATTEMPTS)])
        self.assertIn('too long', str(self.fetch(too_long)[0]))

    def test_a_trickling_body_is_stopped_at_the_total_deadline(self):
        clock = Clock()
        trickle = Response(b'a' * 1000, chunk=1, clock=clock, per_read=10.0)
        opener = Opener(trickle, b'never read')
        error, sleeps, _ = self.fetch(opener, clock)
        self.assertIsInstance(error, syft.InstallError)
        self.assertIn('passed the %d s total deadline during attempt 1' % syft.DEADLINE, str(error))
        self.assertEqual(len(opener.calls), 1)
        self.assertEqual(sleeps, [])
        self.assertLessEqual(trickle.reads * 10.0, syft.DEADLINE + 10.0)

    def test_no_attempt_starts_after_the_total_deadline(self):
        clock = Clock()
        opener = Opener(*[http_error(503)] * syft.ATTEMPTS, clock=clock, per_call=110.0)
        error, sleeps, logs = self.fetch(opener, clock)
        # 110 s (fail), wait 5, 225 s (fail), wait 10, the third call gets the
        # 5 s left as its socket timeout, fails at 345 s; a 20 s wait would
        # start after the deadline, so it stops and names both.
        self.assertEqual(len(opener.calls), 3)
        self.assertEqual(sleeps, [5, 10])
        self.assertEqual(opener.calls[2][1], 5.0)
        self.assertIn('stopped after 3 attempts', str(error))
        self.assertIn('%d s total deadline; the last failure was HTTP 503' % syft.DEADLINE, str(error))
        self.assertEqual(len(logs), 2)

    def test_an_overslept_backoff_stops_before_the_next_attempt(self):
        clock = Clock()
        opener = Opener(http_error(503), b'never read')
        oversleep = lambda seconds: setattr(clock, 'now', clock.now + syft.DEADLINE)  # noqa: E731
        with self.assertRaisesRegex(syft.InstallError, 'deadline before attempt 2'):
            syft.fetch(syft.SYFT_URL, opener=opener, sleep=oversleep, log=lambda _: None, clock=clock)
        self.assertEqual(len(opener.calls), 1)

    def test_the_total_time_fits_the_install_step_timeout(self):
        # Worst case: the deadline plus one socket timeout for the read in
        # flight and one for the connect, under the workflows' 7 minutes.
        self.assertEqual(syft.DEADLINE, 240)
        self.assertLess(syft.DEADLINE + 2 * syft.TIMEOUT, 7 * 60)
        self.assertLess(sum(syft.BACKOFF), syft.DEADLINE)

    def test_a_non_https_url_or_redirect_is_refused(self):
        with self.assertRaisesRegex(syft.InstallError, 'non-HTTPS'):
            syft.fetch('http://github.com/anchore/syft', opener=Opener(b'x'), sleep=lambda _: None)
        handler = syft._HttpsOnlyRedirects()
        request = mock.Mock(full_url=syft.SYFT_URL)
        with self.assertRaisesRegex(syft.InstallError, 'non-HTTPS'):
            handler.redirect_request(request, None, 302, 'Found', {}, 'http://example.invalid/syft.tgz')
        with mock.patch('urllib.request.HTTPRedirectHandler.redirect_request', return_value='next') as parent:
            self.assertEqual(handler.redirect_request(request, None, 302, 'Found', {}, 'https://objects.example/x'),
                             'next')
        parent.assert_called_once()


class ExtractTests(unittest.TestCase):
    def test_a_matching_archive_yields_the_binary(self):
        data = archive((('README.md', b'readme'), ('syft', BINARY)))
        self.assertEqual(syft.extract(data, sha(data), sha(BINARY)), BINARY)

    def test_an_archive_checksum_mismatch_fails_before_extraction(self):
        data = archive()
        with mock.patch.object(syft.tarfile, 'open') as opened, \
                self.assertRaisesRegex(syft.InstallError, 'archive checksum does not match: expected 0{64}, got '):
            syft.extract(data, '0' * 64, sha(BINARY))
        opened.assert_not_called()

    def test_each_digest_is_compared_in_full(self):
        data = archive()
        for wrong_archive, wrong_binary in ((sha(data)[:-1] + ('0' if sha(data)[-1] != '0' else '1'), sha(BINARY)),
                                            (sha(data), sha(BINARY)[:-1] + ('0' if sha(BINARY)[-1] != '0' else '1'))):
            with self.subTest(archive=wrong_archive[-4:], binary=wrong_binary[-4:]), \
                    self.assertRaisesRegex(syft.InstallError, 'checksum does not match'):
                syft.extract(data, wrong_archive, wrong_binary)

    def test_a_binary_checksum_mismatch_fails(self):
        data = archive((('syft', BINARY + b'tampered'),))
        with self.assertRaisesRegex(syft.InstallError, 'binary checksum does not match'):
            syft.extract(data, sha(data), sha(BINARY))

    def test_a_missing_or_non_regular_member_fails(self):
        for data, message in ((archive((('other', BINARY),)), 'no syft member'),
                              (archive(symlink=True), 'not a regular file'),
                              (b'not a gzip archive', 'cannot be read')):
            with self.subTest(message=message), self.assertRaisesRegex(syft.InstallError, message):
                syft.extract(data, sha(data), sha(BINARY))

    def test_the_default_digests_are_the_pins(self):
        data = archive()
        with self.assertRaisesRegex(syft.InstallError, 'expected ' + syft.SYFT_SHA256):
            syft.extract(data)


class InstallTests(unittest.TestCase):
    def setUp(self):
        self.temp = Path(tempfile.mkdtemp())
        self.addCleanup(lambda: __import__('shutil').rmtree(self.temp))
        self.data = archive()
        patcher = mock.patch.multiple(syft, SYFT_SHA256=sha(self.data), SYFT_BINARY_SHA256=sha(BINARY))
        patcher.start()
        self.addCleanup(patcher.stop)

    def test_install_writes_an_executable_and_puts_its_directory_on_path(self):
        github_path = self.temp / 'github_path'
        github_path.write_text('/existing\n')
        urls = []
        target = syft.install({'RUNNER_TEMP': str(self.temp), 'GITHUB_PATH': str(github_path)},
                              fetcher=lambda url: urls.append(url) or self.data)
        self.assertEqual(urls, [syft.SYFT_URL])
        self.assertEqual(target, self.temp / 'bin' / 'syft')
        self.assertEqual(target.read_bytes(), BINARY)
        self.assertEqual(stat.S_IMODE(target.stat().st_mode), 0o755)
        self.assertEqual(github_path.read_text(), '/existing\n%s\n' % (self.temp / 'bin'))
        self.assertEqual(sorted(path.name for path in (self.temp / 'bin').iterdir()), ['syft'])

    def test_a_tampered_download_writes_nothing(self):
        github_path = self.temp / 'github_path'
        with self.assertRaises(syft.InstallError):
            syft.install({'RUNNER_TEMP': str(self.temp), 'GITHUB_PATH': str(github_path)},
                         fetcher=lambda url: self.data + b'x')
        self.assertFalse((self.temp / 'bin').exists())
        self.assertFalse(github_path.exists())

    def test_a_failed_write_leaves_no_partial_binary(self):
        with mock.patch.object(syft.os, 'replace', side_effect=OSError('disk full')), self.assertRaises(OSError):
            syft.write_binary(self.temp / 'bin', BINARY)
        self.assertEqual(list((self.temp / 'bin').iterdir()), [])

    def test_the_temporary_file_is_written_in_the_bin_directory(self):
        replaced = []
        real_replace = syft.os.replace
        with mock.patch.object(syft.os, 'replace', side_effect=lambda src, dst: replaced.append((src, dst))
                               or real_replace(src, dst)):
            target = syft.write_binary(self.temp / 'bin', BINARY)
        self.assertEqual(len(replaced), 1)
        self.assertEqual(Path(replaced[0][0]).parent, self.temp / 'bin')
        self.assertEqual(Path(replaced[0][1]), target)

    def test_runner_temp_is_required(self):
        with self.assertRaisesRegex(syft.InstallError, 'RUNNER_TEMP'):
            syft.install({}, fetcher=lambda url: self.fail('fetched without RUNNER_TEMP'))

    def test_main_names_the_cause_as_an_error_annotation(self):
        stderr = io.StringIO()
        with mock.patch.object(syft, 'install', side_effect=syft.InstallError('HTTP 404, which is not retried')), \
                mock.patch.object(syft.sys, 'stderr', stderr):
            self.assertEqual(syft.main(), 1)
        self.assertIn('::error::Syft %s was not installed: HTTP 404' % syft.SYFT_VERSION, stderr.getvalue())
        with mock.patch.object(syft, 'install', return_value=self.temp / 'bin/syft'), \
                mock.patch('builtins.print') as printed:
            self.assertEqual(syft.main(), 0)
        self.assertIn('Installed Syft', printed.call_args.args[0])


class PinTests(unittest.TestCase):
    def test_the_pin_is_the_release_asset_of_its_version(self):
        self.assertRegex(syft.SYFT_VERSION, r'^\d+\.\d+\.\d+$')
        self.assertEqual(syft.SYFT_URL, 'https://github.com/anchore/syft/releases/download/v%s/syft_%s_linux_amd64'
                         '.tar.gz' % (syft.SYFT_VERSION, syft.SYFT_VERSION))
        self.assertRegex(syft.SYFT_SHA256, '^[0-9a-f]{64}$')
        self.assertRegex(syft.SYFT_BINARY_SHA256, '^[0-9a-f]{64}$')
        self.assertNotEqual(syft.SYFT_SHA256, syft.SYFT_BINARY_SHA256)

    def test_the_installer_downloads_no_script(self):
        source = (Path(__file__).resolve().parent / 'ci_install_syft.py').read_text()
        self.assertNotRegex(source, r'install\.sh|get\.anchore\.io|subprocess|os\.system|/releases/latest')
        self.assertEqual(re.findall(r'https://\S+/releases/download/\S+', source), [syft.SYFT_URL + "'"])


class RealHttpClientTests(unittest.TestCase):
    """The fake's short-read behaviour checked against http.client itself, over
    a loopback socket: a server that closes after part of its Content-Length."""

    def serve(self, head, body):
        server = socket.socket()
        server.bind(('127.0.0.1', 0))
        server.listen(1)
        self.addCleanup(server.close)

        def answer():
            connection, _ = server.accept()
            with connection:
                connection.recv(65536)
                connection.sendall(head + body)

        thread = threading.Thread(target=answer, daemon=True)
        thread.start()
        self.addCleanup(thread.join, 5)
        client = http.client.HTTPConnection('127.0.0.1', server.getsockname()[1], timeout=5)
        self.addCleanup(client.close)
        client.request('GET', '/syft.tar.gz')
        return client.getresponse()

    def test_a_clean_close_before_content_length_is_a_named_transient_failure(self):
        response = self.serve(b'HTTP/1.1 200 OK\r\nContent-Length: 100000\r\nConnection: close\r\n\r\n', b'a' * 5000)
        with self.assertRaisesRegex(syft._Transient, r'a truncated body \(5000 of 100000 bytes\)'):
            syft._read_body(response, 'https://example.invalid/x', lambda: 0.0, 1.0)

    def test_the_complete_body_is_returned(self):
        response = self.serve(b'HTTP/1.1 200 OK\r\nContent-Length: 5000\r\nConnection: close\r\n\r\n', b'a' * 5000)
        self.assertEqual(syft._read_body(response, 'https://example.invalid/x', lambda: 0.0, 1.0), b'a' * 5000)


class WholeRequestDeadlineTests(unittest.TestCase):
    """Audit round 2: the deadline bounds connect, TLS, headers and redirects
    too, not only the body. Real threads, failure-bound waits only."""

    def test_a_request_that_never_answers_is_abandoned_at_the_deadline(self):
        release = threading.Event()
        self.addCleanup(release.set)

        def opener(request, timeout):
            release.wait(10)  # failure-bound: the deadline must end the attempt first
            return Response(b'late')

        started = time.monotonic()
        with mock.patch.object(syft, 'DEADLINE', 0.3), \
                self.assertRaisesRegex(syft.InstallError, 'total deadline during attempt 1'):
            syft.fetch(syft.SYFT_URL, opener=opener, sleep=lambda _: None, log=lambda _: None)
        self.assertLess(time.monotonic() - started, 5)

    def test_a_header_trickle_from_a_loopback_server_is_abandoned_at_the_deadline(self):
        stop = threading.Event()
        server = socket.socket()
        server.bind(('127.0.0.1', 0))
        server.listen(1)
        self.addCleanup(server.close)

        def trickle():
            connection, _ = server.accept()
            with connection:
                connection.recv(65536)
                connection.sendall(b'HTTP/1.1 200 OK\r\n')
                for _ in range(200):  # one header byte per 50 ms for 10 s
                    if stop.wait(0.05):
                        return
                    try:
                        connection.sendall(b'X')
                    except OSError:
                        return

        thread = threading.Thread(target=trickle, daemon=True)
        thread.start()
        self.addCleanup(thread.join, 5)
        self.addCleanup(stop.set)
        port = server.getsockname()[1]
        url = 'http://127.0.0.1:%d/' % port
        opener = lambda request, timeout: urllib.request.urlopen(url, timeout=timeout)  # noqa: E731
        started = time.monotonic()
        with mock.patch.object(syft, 'DEADLINE', 0.5), \
                self.assertRaisesRegex(syft.InstallError, 'total deadline during attempt 1'):
            syft.fetch(syft.SYFT_URL, opener=opener, sleep=lambda _: None, log=lambda _: None)
        # The socket timeout (0.5 s) never fires: each byte resets it.
        self.assertLess(time.monotonic() - started, 5)

    def test_within_returns_or_reraises_the_attempt_outcome(self):
        self.assertEqual(syft._within(lambda: b'ok', 5), b'ok')
        with self.assertRaises(urllib.error.URLError):
            syft._within(lambda: (_ for _ in ()).throw(urllib.error.URLError('x')), 5)
        with self.assertRaisesRegex(syft.InstallError, 'non-HTTPS'):
            syft._within(lambda: (_ for _ in ()).throw(syft.InstallError('refused a redirect to a non-HTTPS URL')), 5)


if __name__ == '__main__':
    unittest.main()
