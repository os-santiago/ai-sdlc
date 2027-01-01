#!/usr/bin/env python3
"""Start the disposable CI PostgreSQL after the Docker Hub mirror is configured.

A ``services:`` container is pulled by the runner before any step, so it can
use neither the daemon's registry mirror (tools/ci_docker_hub_mirror.py) nor a
retry: one Docker Hub 429 or one mirror quota error fails the job (issue
#1175). This step starts the same container from a normal step instead: the
image is pre-pulled through the mirror with Docker Hub as fallback and a
bounded retry, then run with the former service's settings, published on
127.0.0.1:5432, and awaited until its health check passes.

The image is the digest the Helm chart ships for its local database
(tools/test_check_docker_hub_refs.py keeps them equal). The password is a
fixed, CI-only value for a throwaway database reachable only from the runner.

    python3 tools/ci_postgres_service.py
"""
import argparse
import subprocess
import sys
import time

import ci_docker_hub_mirror

IMAGE = 'postgres:17-alpine@sha256:005c5c37db96c1e6652a79ea31f9886402fba81ac95dc2db897739121dd7f8f2'
NAME = 'ai-sdlc-ci-postgres'
ENVIRONMENT = {'POSTGRES_USER': 'postgres', 'POSTGRES_PASSWORD': 'local-ci-only', 'POSTGRES_DB': 'ai_sdlc_test'}
HEALTH_TIMEOUT_SECONDS = 120


def run_command(image=IMAGE, name=NAME, port=5432):
    command = ['docker', 'run', '--detach', '--name', name, '--publish', '127.0.0.1:%d:5432' % port,
               '--health-cmd', 'pg_isready -U postgres', '--health-interval', '2s',
               '--health-timeout', '5s', '--health-retries', '30']
    for key, value in ENVIRONMENT.items():
        command += ['--env', key + '=' + value]
    return command + [image]


def health(name):
    result = subprocess.run(['docker', 'inspect', '--format', '{{.State.Health.Status}}', name],
                            capture_output=True, text=True, timeout=30)
    return result.stdout.strip() if result.returncode == 0 else 'missing'


def main(argv=None, sleep=time.sleep, clock=time.monotonic):
    parser = argparse.ArgumentParser(description=__doc__.split('\n', 1)[0])
    parser.add_argument('--port', type=int, default=5432, help='host port on 127.0.0.1')
    args = parser.parse_args(argv)
    ci_docker_hub_mirror.pull(IMAGE)
    subprocess.run(run_command(port=args.port), check=True, timeout=60, stdout=subprocess.DEVNULL)
    deadline = clock() + HEALTH_TIMEOUT_SECONDS
    while True:
        status = health(NAME)
        if status == 'healthy':
            print('PostgreSQL %s is healthy on 127.0.0.1:%d' % (IMAGE, args.port), flush=True)
            return 0
        if status in ('unhealthy', 'missing') or clock() >= deadline:
            subprocess.run(['docker', 'logs', '--tail', '50', NAME], timeout=30)
            raise SystemExit('PostgreSQL did not become healthy (status: %s)' % status)
        sleep(2)


if __name__ == '__main__':
    sys.exit(main())
