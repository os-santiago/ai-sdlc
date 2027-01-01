#!/usr/bin/env python3
"""Route the CI runner's Docker Hub pulls through a public pull-through mirror.

Issue #1175: a Docker Hub outage or anonymous rate limit (HTTP 429,
"authentication required") must not block CI. This script adds
``https://mirror.gcr.io`` to ``registry-mirrors`` in the Docker daemon
configuration, reloads the daemon with SIGHUP (``registry-mirrors`` is a
live-reloadable option, so running service containers are not restarted) and
waits until ``docker info`` reports the mirror.

The Docker daemon applies ``registry-mirrors`` only to docker.io references and
falls back to Docker Hub when the mirror does not have the content. Every
reference keeps its ``@sha256:`` digest, and a digest names content, so the
mirror cannot change what is pulled: it can only serve the same bytes or fail.

The mirror is a shared public service with its own per-minute quota, so
neither source alone is reliable. ``--pull`` (and ``--pull-buildkit`` for the
BuildKit image of buildx builders) then pre-pulls references through the
configured daemon, mirror first and Docker Hub as fallback, with a bounded
retry and backoff when both fail.

Deterministic CI configuration: no credentials, no model, bounded waits.
Run it on a GitHub-hosted runner after checkout and before any Docker step:

    python3 tools/ci_docker_hub_mirror.py [--pull-buildkit] [--pull REFERENCE ...]
"""
import argparse
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import time

MIRROR = 'https://mirror.gcr.io'
DAEMON_CONFIG = Path('/etc/docker/daemon.json')
RELOAD_TIMEOUT_SECONDS = 60
# moby/buildkit v0.35.2 (= buildx-stable-1 on 2026-12-16): the same digest on
# docker.io and mirror.gcr.io. Builders name it as a Docker Hub reference so the
# daemon pulls it through the mirror with Docker Hub as fallback.
BUILDKIT_IMAGE = 'moby/buildkit:v0.35.2@sha256:806a47f64ca083ba5729962932a9a5221cce2caf09948e20e671161835091f0c'
DIGEST = re.compile(r'@sha256:[0-9a-f]{64}$')
# Seconds to wait after each failed pull; one more attempt than delays.
PULL_DELAYS = (10, 30, 60)
PULL_TIMEOUT_SECONDS = 300
# docker pull errors that a retry cannot fix (#1363 item 5), matched narrowly on
# docker's own wording. Everything else (quota, throttling, network, server
# errors, a proxy's 404 page, anything unrecognised) keeps the bounded retry.
PERMANENT_PULL_ERRORS = re.compile(r'manifest unknown|invalid reference format|pull access denied'
                                   r'|repository does not exist|manifest for \S+ not found'
                                   r'|failed to resolve reference [^\n]*: not found$', re.I | re.M)


def merged_config(existing, mirror=MIRROR):
    """The daemon configuration with the mirror first in registry-mirrors.

    Every other key is preserved; an existing mirror list keeps its other
    entries after this one.
    """
    if not isinstance(existing, dict):
        raise ValueError('the Docker daemon configuration must be a JSON object')
    mirrors = existing.get('registry-mirrors', [])
    if not isinstance(mirrors, list) or not all(isinstance(item, str) for item in mirrors):
        raise ValueError('registry-mirrors must be a list of URLs')
    config = dict(existing)
    config['registry-mirrors'] = [mirror] + [item for item in mirrors if item.rstrip('/') != mirror.rstrip('/')]
    return config


def reported(mirrors, mirror=MIRROR):
    """Whether ``docker info``'s mirror list contains the mirror."""
    return any(item.rstrip('/') == mirror.rstrip('/') for item in mirrors or [])


def read_config(path):
    if not path.exists():
        return {}
    text = path.read_text().strip()
    return json.loads(text) if text else {}


def write_config(path, config, sudo):
    with tempfile.NamedTemporaryFile('w', suffix='.json', delete=False) as handle:
        json.dump(config, handle, indent=2, sort_keys=True)
        handle.write('\n')
        candidate = handle.name
    try:
        prefix = ['sudo', '-n'] if sudo else []
        subprocess.run(prefix + ['install', '-D', '-m', '0644', candidate, str(path)], check=True, timeout=30)
    finally:
        os.unlink(candidate)


def reload_daemon(sudo):
    prefix = ['sudo', '-n'] if sudo else []
    result = subprocess.run(prefix + ['systemctl', 'reload', 'docker'], timeout=30)
    if result.returncode != 0:
        # Without systemd, SIGHUP is the daemon's documented reload signal.
        subprocess.run(prefix + ['pkill', '-HUP', '-x', 'dockerd'], check=True, timeout=30)


def daemon_mirrors():
    result = subprocess.run(['docker', 'info', '--format', '{{json .RegistryConfig.Mirrors}}'],
                            capture_output=True, text=True, timeout=30)
    if result.returncode != 0:
        return []
    return json.loads(result.stdout.strip() or 'null') or []


def pull(reference, delays=PULL_DELAYS, sleep=time.sleep):
    """Pull a digest-pinned reference, retrying with backoff; the attempt count."""
    if not DIGEST.search(reference):
        raise SystemExit('refusing to pull %s: pre-pulled references must be pinned by @sha256 digest' % reference)
    for attempt, delay in enumerate(tuple(delays) + (None,), 1):
        try:
            result = subprocess.run(['docker', 'pull', '--quiet', reference], timeout=PULL_TIMEOUT_SECONDS,
                                    capture_output=True, text=True, errors='replace')
            if result.returncode == 0:
                print('pulled %s on attempt %d' % (reference, attempt), flush=True)
                return attempt
            # docker's own error stays visible in the CI log on every failed attempt.
            if result.stderr:
                print(result.stderr.rstrip(), file=sys.stderr, flush=True)
            # A missing manifest, a bad reference or refused access will not heal
            # within the retry window (about 21 minutes worst case): stop now.
            if PERMANENT_PULL_ERRORS.search(result.stderr):
                raise SystemExit('could not pull %s: permanent error, not retried' % reference)
        except subprocess.TimeoutExpired as timeout:
            partial = timeout.stderr.decode(errors='replace') if isinstance(timeout.stderr, bytes) else timeout.stderr
            if partial:
                print(partial.rstrip(), file=sys.stderr, flush=True)
        if delay is None:
            raise SystemExit('could not pull %s after %d attempts' % (reference, attempt))
        print('pull of %s failed (attempt %d); retrying in %ds' % (reference, attempt, delay), flush=True)
        sleep(delay)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.split('\n', 1)[0])
    parser.add_argument('--config', type=Path, default=DAEMON_CONFIG, help='Docker daemon configuration file')
    parser.add_argument('--mirror', default=MIRROR, help='pull-through mirror for docker.io')
    parser.add_argument('--no-sudo', action='store_true', help='write and reload without sudo')
    parser.add_argument('--pull', action='append', default=[], metavar='REFERENCE',
                        help='digest-pinned image to pre-pull with bounded retries (repeatable)')
    parser.add_argument('--pull-buildkit', action='store_true', help='pre-pull ' + BUILDKIT_IMAGE)
    args = parser.parse_args(argv)
    if not args.mirror.startswith('https://'):
        raise SystemExit('the mirror must be an https:// URL')
    sudo = not args.no_sudo
    config = merged_config(read_config(args.config), args.mirror)
    write_config(args.config, config, sudo)
    reload_daemon(sudo)
    deadline = time.monotonic() + RELOAD_TIMEOUT_SECONDS
    while True:
        mirrors = daemon_mirrors()
        if reported(mirrors, args.mirror):
            break
        if time.monotonic() >= deadline:
            raise SystemExit('the Docker daemon did not report registry mirror %s within %ds (reported: %s)'
                             % (args.mirror, RELOAD_TIMEOUT_SECONDS, json.dumps(mirrors)))
        time.sleep(2)
    print('docker.io pulls use registry mirror %s; Docker Hub remains the fallback (daemon reports %s)'
          % (args.mirror, json.dumps(mirrors)), flush=True)
    for reference in ([BUILDKIT_IMAGE] if args.pull_buildkit else []) + args.pull:
        pull(reference)
    return 0


if __name__ == '__main__':
    sys.exit(main())
