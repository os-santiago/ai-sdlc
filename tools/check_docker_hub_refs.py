#!/usr/bin/env python3
"""Fail when CI would pull from Docker Hub without the public mirror (issue #1175).

Docker Hub's anonymous rate limit (HTTP 429) and auth outages used to fail
whole CI runs. CI now routes Docker Hub pulls through ``mirror.gcr.io``:

* tools/ci_docker_hub_mirror.py, run before the first Docker step of every job
  that uses Docker, gives the daemon ``registry-mirrors``: mirror first, Docker
  Hub as fallback. Its ``--pull``/``--pull-buildkit`` pre-pulls add a bounded
  retry, because the shared mirror has its own per-minute quota;
* the runner pulls ``services:``/``container:`` images before any step, with
  neither the mirror fallback nor a retry, so CI starts such containers from a
  step instead (tools/ci_postgres_service.py);
* every BuildKit builder runs the digest-pinned BuildKit image, pre-pulled by
  the mirror step, and uses .github/buildkitd.toml, which mirrors docker.io
  base images.

This check enforces those rules on .github/workflows and .github/actions:

1. ``image:``/``container:`` values are not Docker Hub references; a
   mirror.gcr.io reference carries an ``@sha256:`` digest.
2. An explicit Docker Hub reference (``docker.io/...``, ``kindest/node``)
   appears only in a job's steps from its mirror step on.
3. A job that uses Docker runs tools/ci_docker_hub_mirror.py before its first
   Docker step.
4. ``docker/setup-buildx-action`` and ``docker buildx create`` use the pinned
   BuildKit image and .github/buildkitd.toml, and the job's mirror step passes
   ``--pull-buildkit``.
5. No ``uses: docker://`` action (pulled during "Set up job", before any
   step) and no ``podman run``/``pull``/``create`` (podman ignores the daemon's
   ``registry-mirrors``).
6. A workflow with ``jobs:`` must yield jobs: jobs indented by anything but 2
   spaces are reported instead of passing unread.

Exceptions live in .github/docker-hub-allowlist.txt, one per line, with a
reason after ``#``: ``<file>:<job>`` exempts a job from rule 3, and
``<file>:<image reference>`` exempts a reference from rules 1 and 2,
``<file>:docker://<image>`` and ``<file>:podman`` from rule 5. An entry
that no longer matches anything is itself an error, so the list stays exact.

Standard library only; no network access. Exit status 1 lists every finding.
"""
import argparse
from pathlib import Path
import re
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
from ci_docker_hub_mirror import BUILDKIT_IMAGE  # noqa: E402

ROOT = Path(__file__).resolve().parents[1]
ALLOWLIST = Path('.github/docker-hub-allowlist.txt')
MIRROR_HOST = 'mirror.gcr.io'
MIRROR_STEP = 'tools/ci_docker_hub_mirror.py'
BUILDKITD_CONFIG = '.github/buildkitd.toml'
# Dependabot watches this file, so a new BuildKit release opens a pull request (#1363).
BUILDKIT_PIN = '.github/buildkit/Containerfile'
DOCKER_HUB_HOSTS = {'docker.io', 'index.docker.io', 'registry-1.docker.io', 'registry.hub.docker.com'}
DIGEST = re.compile(r'@sha256:[0-9a-f]{64}$')
EXPLICIT_HUB = re.compile(r'(?<![\w.-])(?:(?:index\.|registry-1\.)?docker\.io/[\w./-]+(?:[:@][\w.:-]+)?'
                          r'|(?<![/\w.-])kindest/node(?:[:@][\w.:-]+)?)')
IMAGE_KEY = re.compile(r'^\s*(?:-\s+)?(?:image|container):\s*["\']?([^\s"\'#]+)')
IMAGE_OPT = re.compile(r'(?<![\w.-])image=(\$\{\{[^}]*\}\}|[\w.:/@-]+)(?=[\s"\',]|$)')
DOCKER_ACTION = re.compile(r'\buses:\s*["\']?docker://([^\s"\']+)')
PODMAN_PULL = re.compile(r'\bpodman\s+(?:(?:image|container)\s+)?(?:run|pull|create)\b')
USES_DOCKER = re.compile(r'\bdocker\b|\bkind\b|install\.sh"? +(?:local|host|sandbox)\b')


def registry(reference):
    """The registry host of an image reference; Docker Hub when none is named."""
    first, sep, _ = reference.partition('/')
    if sep and ('.' in first or ':' in first or first == 'localhost'):
        return first
    return 'docker.io'


def is_docker_hub(reference):
    return registry(reference) in DOCKER_HUB_HOSTS


def reference_problem(reference):
    """Why a pre-step or BuildKit image reference is not acceptable, or None."""
    if reference.startswith('${{'):
        return None
    if is_docker_hub(reference):
        return 'pulls from Docker Hub; use %s/<repository>@sha256:<digest>' % MIRROR_HOST
    if registry(reference) == MIRROR_HOST and not DIGEST.search(reference):
        return 'a %s reference must be pinned by @sha256 digest' % MIRROR_HOST
    return None


def jobs(lines):
    """(job name, first line index, last line index) for each job under ``jobs:``."""
    found, start = [], None
    for index, line in enumerate(lines):
        if line.rstrip() == 'jobs:':
            start = index
            continue
        if start is None:
            continue
        match = re.match(r'^  ([A-Za-z0-9_-]+):\s*$', line)
        if match:
            if found:
                found[-1][2] = index - 1
            found.append([match.group(1), index, len(lines) - 1])
        elif line.strip() and not line.startswith(' ') and not line.startswith('#'):
            if found:
                found[-1][2] = index - 1
            start = None
    return [tuple(job) for job in found]


def steps(lines, first, last):
    """(first line index, text) for each step of the job between the indexes."""
    found, inside, indent = [], False, None
    for index in range(first, last + 1):
        line = lines[index]
        if re.match(r'^\s+steps:\s*$', line):
            inside, indent = True, None
            continue
        if not inside:
            continue
        match = re.match(r'^(\s*)- ', line)
        if match and (indent is None or len(match.group(1)) == indent):
            indent = len(match.group(1))
            found.append([index, line])
        elif found:
            found[-1][1] += '\n' + line
    return [tuple(step) for step in found]


def composite_steps(lines):
    """A composite action is one job named ``composite``."""
    return [('composite', 0, len(lines) - 1)] if any(l.rstrip() == 'runs:' for l in lines) else []


def check_file(path, root, allowed):
    """Findings (path, line, message) for one workflow or action file."""
    relative = path.relative_to(root).as_posix()
    text = path.read_text()
    lines = text.splitlines()
    findings = []

    def exempt(key):
        entry = relative + ':' + key
        if entry in allowed:
            allowed[entry] = True
            return True
        return False

    def report(index, message):
        findings.append((relative, index + 1, message))

    # Lines from each job's mirror step to the job's end: the daemon mirror
    # covers explicit Docker Hub references there.
    mirrored = set()
    job_list = jobs(lines) or composite_steps(lines)
    # A workflow whose jobs are not indented by 2 spaces yields no jobs, and
    # the check would pass without reading them.
    if relative.startswith('.github/workflows/') and not job_list:
        top = next((i for i, line in enumerate(lines) if re.match(r'jobs:\s*(?:#.*)?$', line)), None)
        if top is not None:
            report(top, 'no jobs found under jobs:; indent workflow jobs with 2 spaces so this check can read them')

    for name, first, last in job_list:
        job_steps = steps(lines, first, last)
        mirror = next((i for i, (_, body) in enumerate(job_steps) if MIRROR_STEP in body), None)
        if mirror is not None:
            mirrored.update(range(job_steps[mirror][0], last + 1))

    for index, line in enumerate(lines):
        code = '' if line.lstrip().startswith('#') else re.split(r'\s#', line, maxsplit=1)[0]
        # docker:// actions are pulled during "Set up job", before any step,
        # and podman ignores the daemon's registry-mirrors (#1363).
        action = DOCKER_ACTION.search(code)
        if action and not exempt('docker://' + action.group(1)):
            report(index, 'docker://%s actions are pulled during Set up job, before %s; run a pinned mirror image '
                   'in a run step instead' % (action.group(1), MIRROR_STEP))
        if PODMAN_PULL.search(code) and not exempt('podman'):
            report(index, 'podman ignores the daemon registry mirror set by %s; use docker' % MIRROR_STEP)
        match = IMAGE_KEY.match(code)
        if match and match.group(1) not in ('', '|', '>'):
            reference = match.group(1)
            problem = reference_problem(reference)
            if problem and not exempt(reference):
                report(index, '%s %s' % (reference, problem))
        for reference in IMAGE_OPT.findall(code):
            if not reference.startswith('${{') and reference != BUILDKIT_IMAGE and not exempt(reference):
                report(index, 'BuildKit image %s must be %s' % (reference, BUILDKIT_IMAGE))
        if index in mirrored or IMAGE_KEY.match(code):
            continue
        for reference in EXPLICIT_HUB.findall(code):
            if not exempt(reference):
                report(index, '%s is an explicit Docker Hub reference outside the steps after %s'
                       % (reference, MIRROR_STEP))

    for name, first, last in job_list:
        job_steps = steps(lines, first, last)
        mirror = next((i for i, (_, body) in enumerate(job_steps) if MIRROR_STEP in body), None)
        docker = next((i for i, (_, body) in enumerate(job_steps)
                       if MIRROR_STEP not in body and USES_DOCKER.search(body)), None)
        if docker is not None and (mirror is None or mirror > docker) and not exempt(name):
            report(job_steps[docker][0], 'job %s uses Docker before running %s' % (name, MIRROR_STEP))
        builders = False
        for start, body in job_steps:
            if 'docker/setup-buildx-action@' in body:
                builders = True
                if 'image=' + BUILDKIT_IMAGE not in body:
                    report(start, 'docker/setup-buildx-action must set driver-opts: image=' + BUILDKIT_IMAGE)
                if not re.search(r'buildkitd-config:\s*' + re.escape(BUILDKITD_CONFIG) + r'\s*$', body, re.M):
                    report(start, 'docker/setup-buildx-action must set buildkitd-config: ' + BUILDKITD_CONFIG)
            for command in re.findall(r'docker buildx create(?:[^\n]*\\\n)*[^\n]*', body):
                builders = True
                if '--driver-opt image=' + BUILDKIT_IMAGE not in command:
                    report(start, 'docker buildx create must pass --driver-opt image=' + BUILDKIT_IMAGE)
                if '--buildkitd-config ' + BUILDKITD_CONFIG not in command:
                    report(start, 'docker buildx create must pass --buildkitd-config ' + BUILDKITD_CONFIG)
        if builders and mirror is not None and '--pull-buildkit' not in job_steps[mirror][1]:
            report(job_steps[mirror][0], 'job %s builds with BuildKit: its mirror step must pass --pull-buildkit'
                   % name)
    return findings


def read_allowlist(path):
    entries = {}
    if path.is_file():
        for number, line in enumerate(path.read_text().splitlines(), 1):
            entry = line.split('#', 1)[0].strip()
            if not entry:
                continue
            if '#' not in line or not line.split('#', 1)[1].strip():
                raise ValueError('%s:%d: an allowlist entry needs a reason after #' % (path, number))
            if ':' not in entry:
                raise ValueError('%s:%d: expected <file>:<job or image reference>' % (path, number))
            entries[entry] = False
    return entries


def check(root):
    root = Path(root)
    allowed = read_allowlist(root / ALLOWLIST)
    files = sorted((root / '.github/workflows').glob('*.y*ml'))
    files += sorted((root / '.github/actions').glob('**/action.y*ml'))
    findings = []
    for path in files:
        findings.extend(check_file(path, root, allowed))
    config = root / BUILDKITD_CONFIG
    if not config.is_file() or not re.search(
            r'^\[registry\."docker\.io"\]\s*\n\s*mirrors\s*=\s*\["' + re.escape(MIRROR_HOST) + r'"\]',
            config.read_text(), re.M):
        findings.append((BUILDKITD_CONFIG, 1, 'must mirror docker.io through ' + MIRROR_HOST))
    pin = root / BUILDKIT_PIN
    if not pin.is_file() or not re.search(r'^FROM\s+' + re.escape(BUILDKIT_IMAGE) + r'\s*$', pin.read_text(), re.M):
        findings.append((BUILDKIT_PIN, 1, 'must be FROM %s, the BuildKit image the builders use; when Dependabot '
                         'updates it, update BUILDKIT_IMAGE in tools/ci_docker_hub_mirror.py and the workflows '
                         'to match' % BUILDKIT_IMAGE))
    for entry, used in allowed.items():
        if not used:
            findings.append((ALLOWLIST.as_posix(), 1, 'unused allowlist entry ' + entry))
    return findings


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.split('\n', 1)[0])
    parser.add_argument('--root', type=Path, default=ROOT, help='repository root')
    args = parser.parse_args(argv)
    findings = check(args.root)
    for path, line, message in findings:
        print('%s:%d: %s' % (path, line, message))
    if findings:
        print('%d Docker Hub finding(s); see tools/check_docker_hub_refs.py (issue #1175)' % len(findings),
              file=sys.stderr)
        return 1
    print('No unmirrored Docker Hub pull in CI workflows')
    return 0


if __name__ == '__main__':
    sys.exit(main())
