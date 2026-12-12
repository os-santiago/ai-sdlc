"""Throwaway container runs of the installer: one retry on a runtime start failure.

The installer runs the pinned migrator image as short-lived `docker run --rm`
or `podman run --rm` containers (identity bootstrap, bootstrap validation,
project installation compile). Exit status 125 is the container runtime's own
failure to create or start the container (a daemon or storage hiccup), not the
migrator's: a transient one should not fail an install (#1118). Such a run is
retried exactly once, after a short pause, with the named reason
container-runtime-start-failed and the runtime's own error line on standard
error. Any other exit status, and a second 125, are not retried.
"""
import re
import subprocess
import sys
import time

REASON = 'container-runtime-start-failed'
START_FAILED = 125
RETRY_DELAY_SECONDS = 3
ERROR_LINE_LIMIT = 300
PROVIDERS = ('docker', 'podman')


def error_line(provider, stderr):
    """The runtime's own error line from a failed run's standard error: the
    last line that starts with `Error` or `<provider>:`. Nothing else is
    echoed, so output of the container itself never reaches the log."""
    if isinstance(stderr, bytes):
        stderr = stderr.decode('utf-8', 'replace')
    for line in reversed((stderr or '').splitlines()):
        line = re.sub(r'[\x00-\x1f\x7f]', ' ', line).strip()
        if line.startswith('Error') or line.startswith(provider + ':'):
            return line[:ERROR_LINE_LIMIT]
    return 'no runtime error line captured'


def run(runner, args, sleep=None, **kwargs):
    """runner(args, **kwargs) for a `<provider> run --rm` of a throwaway
    container, retried once when the runtime could not start it (exit 125)."""
    provider = str(args[0])
    if provider not in PROVIDERS or str(args[1]) != 'run' or '--rm' not in [str(a) for a in args]:
        raise ValueError('Only a throwaway docker or podman run is retried')
    try:
        return runner(args, **kwargs)
    except subprocess.CalledProcessError as error:
        if error.returncode != START_FAILED:
            raise
        print('Warning: ' + provider + ' could not start a throwaway container (' + REASON + ', exit 125): '
              + error_line(provider, error.stderr) + '; retrying once in %ds' % RETRY_DELAY_SECONDS,
              file=sys.stderr, flush=True)
    (sleep or time.sleep)(RETRY_DELAY_SECONDS)
    try:
        return runner(args, **kwargs)
    except subprocess.CalledProcessError as error:
        if error.returncode != START_FAILED:
            raise
        raise ValueError(provider + ' could not start a throwaway container twice (' + REASON + ', exit 125): '
                         + error_line(provider, error.stderr) + '; check the container runtime (' + provider
                         + ' info) and rerun the same command') from None
