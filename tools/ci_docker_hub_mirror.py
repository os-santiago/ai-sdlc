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

Deterministic CI configuration: no credentials, no model, bounded waits.
Run it on a GitHub-hosted runner after checkout and before any Docker step:

    python3 tools/ci_docker_hub_mirror.py
"""
import argparse
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import time

MIRROR = 'https://mirror.gcr.io'
DAEMON_CONFIG = Path('/etc/docker/daemon.json')
RELOAD_TIMEOUT_SECONDS = 60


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


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.split('\n', 1)[0])
    parser.add_argument('--config', type=Path, default=DAEMON_CONFIG, help='Docker daemon configuration file')
    parser.add_argument('--mirror', default=MIRROR, help='pull-through mirror for docker.io')
    parser.add_argument('--no-sudo', action='store_true', help='write and reload without sudo')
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
          % (args.mirror, json.dumps(mirrors)))
    return 0


if __name__ == '__main__':
    sys.exit(main())
