"""Tests for tools/ci_install_syft.py (issue #1824). No network, no real waits."""
import hashlib
import http.client
import io
from pathlib import Path
import re
import socket
import stat
import sys
import tarfile
import tempfile
import unittest
from unittest import mock
import urllib.error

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


class Response:
    def __init__(self, data):
        self.data = data

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False

    def read(self, limit=-1):
        if isinstance(self.data, BaseException):
            raise self.data
        return self.data if limit < 0 else self.data[:limit]


def http_error(code):
    return urllib.error.HTTPError(syft.SYFT_URL, code, 'status %d' % code, {}, None)


class Opener:
    """Answers each attempt from the script: an exception to raise, or bytes."""

    def __init__(self, *script):
        self.script, self.calls = list(script), []

    def __call__(self, request, timeout):
        self.calls.append((request.full_url, timeout, request.get_header('User-agent')))
        outcome = self.script.pop(0)
        if isinstance(outcome, BaseException) and not isinstance(outcome, http.client.IncompleteRead):
            raise outcome
        return Response(outcome)


class FetchRetryTests(unittest.TestCase):
    def fetch(self, opener):
        sleeps, logs = [], []
        try:
            return syft.fetch(syft.SYFT_URL, opener=opener, sleep=sleeps.append, log=logs.append), sleeps, logs
        except syft.InstallError as error:
            return error, sleeps, logs

    def test_success_on_the_first_attempt_does_not_wait(self):
        opener = Opener(b'data')
        data, sleeps, _ = self.fetch(opener)
        self.assertEqual(data, b'data')
        self.assertEqual(sleeps, [])
        self.assertEqual(opener.calls, [(syft.SYFT_URL, syft.TIMEOUT, syft.USER_AGENT)])

    def test_each_transient_failure_is_retried_with_the_backoff_ladder(self):
        transient = [http_error(403), http_error(429), http_error(500), http_error(502), http_error(503),
                     http_error(504), http_error(599), urllib.error.URLError(socket.gaierror('dns')),
                     urllib.error.URLError(ConnectionRefusedError('refused')), ConnectionResetError('reset'),
                     TimeoutError('read timed out'), socket.timeout('timed out'),
                     http.client.RemoteDisconnected('closed'), http.client.IncompleteRead(b'partial', 10)]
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
            opener = Opener(b'four', b'ok')
            error, sleeps, _ = self.fetch(opener)
        self.assertIn('larger than 3 bytes', str(error))
        self.assertEqual(len(opener.calls), 1)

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


if __name__ == '__main__':
    unittest.main()
