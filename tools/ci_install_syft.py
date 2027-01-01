#!/usr/bin/env python3
"""Install the checksum-pinned Syft for a CI job (issue #1824).

``anchore/sbom-action`` downloaded the Syft installer script and then the
release from github.com on every run. GitHub release endpoints answer 403 or
503 now and then, and each such answer failed an image build or the sbom job.
CI now runs this script instead, the way it installs cosign
(release-bootstrap.yml): one pinned HTTPS URL, a SHA-256 check, and
``$RUNNER_TEMP/bin`` added to ``PATH`` through ``GITHUB_PATH``.

* No installer script and no tag lookup: the URL is the release asset of a
  fixed tag. A redirect that leaves HTTPS is refused.
* A transient failure is retried: HTTP 403, 408, 429 or 5xx; a
  connection-level error (DNS, refused or reset connection, TLS error,
  timeout); a body shorter than its Content-Length (a server that closes
  early returns short data without an error). There are at most ATTEMPTS
  attempts, BACKOFF seconds apart, all within DEADLINE seconds in total
  (each attempt runs in a worker thread that is abandoned at the deadline,
  so connect, TLS, headers, redirects and a trickling body are all bounded;
  each socket operation also has TIMEOUT). Any other failure (404, 401, ...) fails at once. The final
  error names the cause, including a passed deadline.
* The archive's SHA-256 is checked before anything is extracted. Only the
  ``syft`` member is read, and its SHA-256 is checked as well. Nothing is
  written unless both match. The binary is written beside its final path and
  renamed into place.

This file is the only Syft pin in .github: tools/check_syft_pins.py refuses
any other Syft download, ``anchore/sbom-action`` and any ``syft`` run that no
earlier installer step in the same job covers.

To move the pin: take the new tag's ``syft_<v>_checksums.txt`` from
https://github.com/anchore/syft/releases/tag/v<v> and verify its Sigstore
bundle (``syft_<v>_checksums.txt.sigstore.json``) with cosign verify-blob,
``--certificate-identity
https://github.com/anchore/syft/.github/workflows/release.yaml@refs/heads/main``
and ``--certificate-oidc-issuer https://token.actions.githubusercontent.com``. Then set SYFT_VERSION,
SYFT_URL, SYFT_SHA256 (the ``linux_amd64.tar.gz`` line) and
SYFT_BINARY_SHA256 (``sha256sum`` of the extracted ``syft``) together.
tools/test_ci_install_syft.py checks that the URL matches the version.

Standard library only. Linux amd64 runners only.
"""
import hashlib
import http.client
import io
import os
import re
from pathlib import Path
import sys
import tarfile
import tempfile
import threading
import time
import urllib.error
import urllib.request

SYFT_VERSION = '1.54.0'
SYFT_URL = 'https://github.com/anchore/syft/releases/download/v1.54.0/syft_1.54.0_linux_amd64.tar.gz'
# From syft_1.54.0_checksums.txt of the v1.54.0 release (its Sigstore bundle
# verified with cosign 3.1.6 on 2026-12-27, identity
# https://github.com/anchore/syft/.github/workflows/release.yaml@refs/heads/main,
# issuer https://token.actions.githubusercontent.com), the line for
# syft_1.54.0_linux_amd64.tar.gz.
SYFT_SHA256 = '54a87372498168b2d033e876fd41fa4e8035b872699e525a57046e1f2f09c860'
# sha256sum of the syft member of that archive, measured on 2026-12-27.
SYFT_BINARY_SHA256 = 'd46a9a61a6ae3d367f0a03748c5e9c59253e586c4388ab26ddcacebc2efa0d92'
SYFT_MEMBER = 'syft'

ATTEMPTS = 5
BACKOFF = (5, 10, 20, 40)  # seconds before attempts 2..5: at most 75 s of waiting
DEADLINE = 240  # seconds for all attempts and waits together
TIMEOUT = 30  # seconds per socket operation (connect, each read)
CHUNK = 1024 * 1024
MAX_ARCHIVE_BYTES = 256 * 1024 * 1024
MAX_BINARY_BYTES = 512 * 1024 * 1024
USER_AGENT = 'ai-sdlc-ci-install-syft'


class InstallError(Exception):
    """The install failed; the message names the cause."""


class _Transient(Exception):
    """A failure of one attempt that another attempt may not repeat."""


class _DeadlinePassed(Exception):
    """The total deadline passed while an attempt was reading."""


def retryable_status(code):
    """Whether an HTTP status is a transient failure worth another attempt."""
    return code in (403, 408, 429) or 500 <= code <= 599


class _HttpsOnlyRedirects(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        if not newurl.startswith('https://'):
            raise InstallError('refused a redirect from %s to a non-HTTPS URL' % req.full_url)
        return super().redirect_request(req, fp, code, msg, headers, newurl)


def _open(request, timeout):
    return urllib.request.build_opener(_HttpsOnlyRedirects).open(request, timeout=timeout)


def _read_body(response, url, clock, deadline):
    """The whole body, checked against Content-Length.

    A server that closes the connection early ends a read with short data
    and no exception, so the byte count is compared with Content-Length and
    a shortfall is a transient failure, not a checksum mismatch. Each read
    returns after at most one socket read (read1), so the deadline is checked
    at least every TIMEOUT seconds even when the body trickles in.
    """
    headers = getattr(response, 'headers', None)
    length = headers.get('Content-Length') if headers is not None else None
    expected = None
    if length is not None:
        if not re.fullmatch(r'[0-9]{1,15}', length.strip()):
            raise _Transient('an unreadable Content-Length %r' % length[:40])
        expected = int(length.strip())
        if expected > MAX_ARCHIVE_BYTES:
            raise InstallError('the download of %s is larger than %d bytes' % (url, MAX_ARCHIVE_BYTES))
    read = getattr(response, 'read1', None) or response.read
    chunks, total = [], 0
    while True:
        if clock() >= deadline:
            raise _DeadlinePassed()
        chunk = read(CHUNK)
        if not chunk:
            break
        total += len(chunk)
        if total > MAX_ARCHIVE_BYTES:
            raise InstallError('the download of %s is larger than %d bytes' % (url, MAX_ARCHIVE_BYTES))
        chunks.append(chunk)
    if expected is not None and total != expected:
        shape = 'truncated' if total < expected else 'too long'
        raise _Transient('a %s body (%d of %d bytes)' % (shape, total, expected))
    return b''.join(chunks)


def _attempt(opener, request, timeout, url, clock, deadline):
    with opener(request, timeout) as response:
        return _read_body(response, url, clock, deadline)


def _within(call, seconds):
    """call() in a worker thread, abandoned after seconds: the deadline then
    also bounds connect, TLS, the status line, headers and redirects, where
    no socket timeout bounds the total (a header trickle resets it on every
    byte). The abandoned daemon thread holds only its own socket; the step
    fails right after."""
    outcome = {}

    def target():
        try:
            outcome['value'] = call()
        except BaseException as error:  # handed back to the caller below
            outcome['error'] = error

    worker = threading.Thread(target=target, name='syft-download', daemon=True)
    worker.start()
    worker.join(max(0.0, seconds))
    if worker.is_alive():
        raise _DeadlinePassed()
    if 'error' in outcome:
        raise outcome['error']
    return outcome['value']


def fetch(url, opener=_open, sleep=time.sleep, log=None, clock=time.monotonic, within=_within):
    """The bytes at url, retrying transient failures within ATTEMPTS and DEADLINE."""
    log = log or (lambda message: print(message, file=sys.stderr, flush=True))
    if not url.startswith('https://'):
        raise InstallError('refused a non-HTTPS URL: %s' % url)
    deadline = clock() + DEADLINE
    for attempt in range(1, ATTEMPTS + 1):
        remaining = deadline - clock()
        if remaining <= 0:
            raise InstallError('downloading %s passed the %d s total deadline before attempt %d'
                               % (url, DEADLINE, attempt))
        try:
            request = urllib.request.Request(url, headers={'User-Agent': USER_AGENT})
            return within(lambda: _attempt(opener, request, min(TIMEOUT, remaining), url, clock, deadline),
                          remaining)
        except _DeadlinePassed:
            raise InstallError('downloading %s passed the %d s total deadline during attempt %d'
                               % (url, DEADLINE, attempt)) from None
        except _Transient as error:
            cause, retry = str(error), True
        except urllib.error.HTTPError as error:
            error.close()
            cause, retry = 'HTTP %d' % error.code, retryable_status(error.code)
        except (urllib.error.URLError, http.client.HTTPException, OSError) as error:
            # HTTPError is a URLError and is handled above; what remains failed
            # below HTTP: DNS, refused/reset connections, TLS errors (ssl.SSLError
            # is an OSError), timeouts and chunked bodies cut short. Only network
            # calls run in this block.
            reason = getattr(error, 'reason', None) or error
            cause, retry = 'connection error (%s: %s)' % (type(error).__name__, reason), True
        if not retry:
            raise InstallError('downloading %s failed with %s, which is not retried' % (url, cause))
        if attempt == ATTEMPTS:
            raise InstallError('downloading %s failed %d times; the last failure was %s' % (url, ATTEMPTS, cause))
        delay = BACKOFF[attempt - 1]
        if clock() + delay >= deadline:
            raise InstallError('downloading %s stopped after %d attempts: the next one would start after the %d s '
                               'total deadline; the last failure was %s' % (url, attempt, DEADLINE, cause))
        log('attempt %d/%d to download %s failed with %s; retrying in %d s' % (attempt, ATTEMPTS, url, cause, delay))
        sleep(delay)
    raise AssertionError('unreachable')


def _sha256(data):
    return hashlib.sha256(data).hexdigest()


def extract(archive, archive_sha256=None, binary_sha256=None):
    """The verified syft binary from the archive bytes."""
    archive_sha256 = archive_sha256 or SYFT_SHA256
    binary_sha256 = binary_sha256 or SYFT_BINARY_SHA256
    actual = _sha256(archive)
    if actual != archive_sha256:
        raise InstallError('the Syft archive checksum does not match: expected %s, got %s (an altered download; '
                           'do not re-pin without the release\'s signed checksums file)' % (archive_sha256, actual))
    try:
        with tarfile.open(fileobj=io.BytesIO(archive), mode='r:gz') as tar:
            try:
                member = tar.getmember(SYFT_MEMBER)
            except KeyError:
                raise InstallError('the Syft archive has no %s member' % SYFT_MEMBER) from None
            if not member.isreg():
                raise InstallError('the %s member of the Syft archive is not a regular file' % SYFT_MEMBER)
            if member.size > MAX_BINARY_BYTES:
                raise InstallError('the %s member of the Syft archive is too large' % SYFT_MEMBER)
            binary = tar.extractfile(member).read()
    except (tarfile.TarError, OSError, EOFError) as error:
        raise InstallError('the Syft archive cannot be read: %s' % error) from None
    actual = _sha256(binary)
    if actual != binary_sha256:
        raise InstallError('the Syft binary checksum does not match: expected %s, got %s' % (binary_sha256, actual))
    return binary


def write_binary(bin_dir, binary):
    """Write the binary as bin_dir/syft (mode 0755), renamed into place."""
    bin_dir.mkdir(parents=True, exist_ok=True)
    target = bin_dir / 'syft'
    descriptor, temporary = tempfile.mkstemp(dir=bin_dir, prefix='.syft-')
    try:
        with os.fdopen(descriptor, 'wb') as handle:
            handle.write(binary)
        os.chmod(temporary, 0o755)
        os.replace(temporary, target)
    except BaseException:
        Path(temporary).unlink(missing_ok=True)
        raise
    return target


def install(environ=None, fetcher=fetch):
    environ = os.environ if environ is None else environ
    runner_temp = environ.get('RUNNER_TEMP')
    if not runner_temp:
        raise InstallError('RUNNER_TEMP is not set; this installs Syft for a GitHub Actions job')
    bin_dir = Path(runner_temp) / 'bin'
    target = write_binary(bin_dir, extract(fetcher(SYFT_URL)))
    github_path = environ.get('GITHUB_PATH')
    if github_path:
        with open(github_path, 'a') as handle:
            handle.write(str(bin_dir) + '\n')
    return target


def main():
    try:
        target = install()
    except InstallError as error:
        print('::error::Syft %s was not installed: %s' % (SYFT_VERSION, error), file=sys.stderr)
        return 1
    print('Installed Syft %s (sha256 %s) at %s' % (SYFT_VERSION, SYFT_BINARY_SHA256, target))
    return 0


if __name__ == '__main__':
    sys.exit(main())
