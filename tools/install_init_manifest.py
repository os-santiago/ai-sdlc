"""Propose a project manifest from a repository checkout (epic #1113, Q5).

`./install.sh init-manifest --repository OWNER/REPO [--path CHECKOUT]`
inspects a local checkout (or a shallow clone it makes) and writes a proposed
`ai-sdlc.project/v1` manifest plus a review notes file. It only reads files:
no build tool, script or test of the repository runs.

What it detects: the build tool (Maven, Gradle, npm/pnpm/yarn, Python, Go),
the test-bearing modules, the offline test command, the test and harness
globs, a merged JUnit report where the build writes one (or Vitest's built-in
reporter can), backing services the tests expect (PostgreSQL from Quarkus or
default-profile Spring datasources and from a docker-compose file), and the
CI job to require for merge: the pull request job that runs the tests, with
one check per matrix combination, described in the notes (its commands and
toolchain version) so verification can be made to match it. Maven tests that
start containers, which the offline verifier cannot, are excluded by name,
skipped with -DskipITs or replaced by a failing placeholder, each with a
WARNING note (_docker_plan), and a static test count near or over the
runner's 8192-case report bound is noted (_test_cases; for Python,
_python_test_cases). When those tests pull
container images and the required CI job's workflow sets no image-name
override and runs no registry login, a WARNING note advises on anonymous
Docker Hub pulls (_anonymous_pull_note).

The proposal never weakens the manifest defaults: network stays `none`, the
exit code is always required, the merge section requires strict checks,
resolved threads and zero human approvals, harness globs cover every build,
dependency and test configuration file of the ecosystem, publication allows
only source directories, and service credentials are generated throwaway
values. The installer's manifest format is strict (unknown fields are
refused), so the "REVIEW BEFORE USE" notes go to a sibling
`<manifest>.review.md` file and to standard error, never into the JSON.

The proposal is checked by a Python mirror of the runtime's manifest rules
(runtime/k8s/internal/project/manifest.go) and the installer's own loader
(project_install.load); the golden proposals are also parsed by the Go
validator in runtime/k8s/internal/project/initmanifest_golden_test.go.

Functions for the quickstart wizard (Q1):

    inspect_repository(root) -> dict
    propose_manifest(repository, root, ecosystem=None, modules=None, check=None) -> (manifest, notes)
    validate_manifest(manifest) -> manifest
    write_manifest(path, manifest, notes, force=False) -> (Path, Path)
    checkout(repository, path=None) -> context manager yielding a Path
    init_manifest(repository, path=None, output=None, force=False, ecosystem=None,
                  modules=None, check=None) -> dict
    write_proposal(repository, output, path=None, force=False, keep_existing_form=False) -> Path
    prepare_proposal(...) -> deferred writer (quickstart seam)
    issue_form(repository, modules=()) -> str      (the target repository's issue form, #1340)

Beside the manifest it also writes `<manifest>.issue-form.yml`, a GitHub
issue form for the target repository (`--no-issue-form` skips it). The
operator reviews it and commits it there as `.github/ISSUE_TEMPLATE/ai-sdlc.yml`:
this tool never writes to, pushes to or opens anything in the target
repository. An issue filed with the form renders the section headings
admission reads (`### Acceptance criteria` above all) and asks for what the
admission readiness rules check: a module, observable criteria, examples and
what is out of scope.
"""
import argparse
from contextlib import contextmanager
import fnmatch
from functools import partial
import json
import os
from pathlib import Path, PurePosixPath
import re
import shlex
import subprocess
import sys
import tempfile
import unicodedata
import xml.etree.ElementTree as ElementTree

import ci_text
import project_install

VERSION = 'ai-sdlc.project/v1'
ECOSYSTEMS = ('maven', 'gradle', 'go', 'node', 'python')
# Pinned toolchain images already reviewed elsewhere in this repository
# (examples/*.project.json, the Tekton catalog and the Playwright toolchain).
IMAGES = {
    'maven': 'docker.io/library/maven@sha256:93b8a14ea2f412782e4e842651273b4d903e35cc496284f178fbbe2d67d00976',
    'gradle': 'docker.io/library/eclipse-temurin@sha256:e1a6ad3d4280bd8c0e501c240b51c85534caf2322a2ae9156fc64ed263f3892f',
    'go': 'docker.io/library/golang@sha256:36cfc34f83827376c65008785f9be4be7928cfc9ac6c211f891b5380c15e4f5c',
    'node': 'docker.io/library/node@sha256:116b800c3754b440ee0aa3ed2f20f5bf3d99a554bfd9adeea09ea8017f6e85f5',
    'python': 'docker.io/library/python@sha256:191083cdf6c7bda8c76158983163ead5d5cf7b77cf3033e805bb0f5296f51b4b',
}
POSTGRES_IMAGE = 'docker.io/library/postgres@sha256:87c8b42f423b45d5247e6aa8fdb2e7762fec164c68a50fe3eb07e7bfcaf4dbcf'
# The GitHub Actions app: the check source of a workflow job.
GITHUB_ACTIONS_APP_ID = 15368
# A placeholder: the installer prints the real ID on the first run (see
# docs/operations/project-manifest-installation.md#2-install).
RULESET_PLACEHOLDER = 1
JUNIT_REPORT = 'ai-sdlc-junit.xml'
DEPENDENCY_CACHE = '/deps'
# Throwaway service credentials: service values are visible in the pod spec.
SERVICE_USER = 'test'
SERVICE_PASSWORD = 'test'
PUBLICATION_LIMITS = {'maxChangedFiles': 8, 'maxChangedBytes': 65536, 'maxFileBytes': 32768}
MERGE_FLOOR = {'strictChecks': True, 'resolveThreads': True, 'humanApprovals': 0}

SKIP_DIRS = {'.git', 'node_modules', 'target', 'build', 'dist', 'out', '.venv', 'venv', '.tox', '.gradle',
             '.idea', '.mvn', '__pycache__', 'vendor', '.next', 'coverage'}
MAX_READ = 256 * 1024
# How deep a reusable workflow's own local calls are followed (bounds cycles).
MAX_CALL_DEPTH = 3
# How many called jobs one run analyses in all: each (file, remaining depth)
# is analysed once, and past this bound a call is treated as uncovered.
MAX_CALLED_JOBS = 256
# package-lock.json is read whole to check every package's resolved/integrity.
MAX_LOCKFILE = 32 * 1024 * 1024
MAX_ENTRIES = 20000
MAX_DEPTH = 4
MAX_MODULES = 8
MAX_SERVICES = 6
MAX_WORKFLOWS = 64
MAX_WORKFLOW_BYTES = 2 * 1024 * 1024
MAX_COMMAND_ARG = 1024
# Matrix checks of one job, run commands and their length kept for the review notes.
MAX_CHECKS = 16
MAX_RUNS = 12
MAX_RUN_TEXT = 200

HARNESS = {
    'maven': ['pom.xml', '**/pom.xml', '.mvn/**', 'mvnw', 'mvnw.cmd', '**/src/test/resources/**',
              '**/src/main/resources/application*'],
    'gradle': ['build.gradle', 'build.gradle.kts', '**/build.gradle', '**/build.gradle.kts', 'settings.gradle',
               'settings.gradle.kts', 'gradle.properties', '**/gradle.properties', 'gradle/**', 'gradlew',
               'gradlew.bat', '**/src/test/resources/**', '**/src/main/resources/application*',
               # Convention plugins and nested builds change how every test runs.
               'buildSrc/**', 'build-logic/**', '**/settings.gradle', '**/settings.gradle.kts', '**/*.gradle',
               '**/*.gradle.kts'],
    'go': ['go.mod', 'go.sum', '**/go.mod', '**/go.sum', 'go.work', 'go.work.sum', 'vendor/**', '**/testdata/**',
           '.golangci.yml', '.golangci.yaml'],
    'node': ['package.json', '**/package.json', 'package-lock.json', 'npm-shrinkwrap.json', 'pnpm-lock.yaml',
             'pnpm-workspace.yaml', 'yarn.lock', '.yarnrc', '.yarnrc.yml', '.npmrc', '.nvmrc', 'tsconfig*.json',
             '**/tsconfig*.json', 'jest.config.*', 'vitest.config.*', 'vite.config.*', 'babel.config.*',
             '.babelrc*', '.mocharc*', 'karma.conf.*', 'playwright.config.*', 'cypress.config.*',
             '**/__fixtures__/**', '**/__snapshots__/**', '**/testdata/**', '**/test/fixtures/**'],
    'python': ['pyproject.toml', 'setup.cfg', 'setup.py', 'requirements*.txt', '**/requirements*.txt', 'tox.ini',
               'pytest.ini', 'noxfile.py', '.coveragerc', '**/conftest.py', '**/testdata/**', '**/fixtures/**'],
}
TEST_GLOBS = {
    'go': ['**/*_test.go'],
    # Exactly what `unittest discover -p 'test_*.py'` runs.
    'python': ['**/test_*.py'],
    # pytest's default discovery (python_files = test_*.py *_test.py).
    'pytest': ['**/test_*.py', '**/*_test.py'],
    'node': ['**/*.test.*', '**/*.spec.*', '**/__tests__/**', 'test/**', 'tests/**'],
}
NODE_SOURCE_DIRS = ('src', 'lib', 'app', 'test', 'tests', '__tests__')
NODE_SOURCE_FALLBACK = ['**/*.js', '**/*.jsx', '**/*.mjs', '**/*.cjs', '**/*.ts', '**/*.tsx']


# ---------------------------------------------------------------- reading ---

def _direct(path):
    """Whether no component of path is a symbolic link. Callers build paths
    from the resolved checkout root, so a link anywhere below it (a linked
    .github/workflows directory, a linked module) makes the real path differ
    and is refused: a checkout may point anywhere."""
    return os.path.realpath(path) == os.path.abspath(path)


def _read(path):
    """Bounded text of a regular file inside the checkout, or ''. No
    component of the path may be a symbolic link."""
    try:
        if not _direct(path) or not path.is_file():
            return ''
        with path.open('rb') as stream:
            return stream.read(MAX_READ).decode('utf-8', 'replace')
    except OSError:
        return ''


def _walk(root):
    """Repository-relative POSIX paths of regular files, bounded in depth and
    count, skipping dependency and build output directories."""
    found, stack, inspected = [], [(root, 0)], 0
    while stack and inspected < MAX_ENTRIES:
        directory, depth = stack.pop()
        entries = []
        try:
            with os.scandir(directory) as scan:
                for entry in scan:
                    inspected += 1
                    entries.append(entry)
                    if inspected >= MAX_ENTRIES:
                        break
        except OSError:
            continue
        for entry in sorted(entries, key=lambda e: e.name):
            if entry.is_symlink():
                continue
            if entry.is_dir():
                if depth < MAX_DEPTH and entry.name not in SKIP_DIRS:
                    stack.append((Path(entry.path), depth + 1))
            elif entry.is_file():
                found.append(Path(entry.path).relative_to(root).as_posix())
    return sorted(found)


def _xml(text):
    """The namespace-free element tree of a bounded XML text, or None."""
    if not text or '<!DOCTYPE' in text or '<!ENTITY' in text:
        return None
    try:
        tree = ElementTree.fromstring(text)
    except ElementTree.ParseError:
        return None
    for element in tree.iter():
        if isinstance(element.tag, str) and '}' in element.tag:
            element.tag = element.tag.split('}', 1)[1]
    return tree


def _properties(text):
    """key=value pairs of a .properties file (last one wins)."""
    values = {}
    for line in text.splitlines():
        line = line.strip()
        if not line or line[0] in '#!':
            continue
        match = re.match(r'([^=:\s]+)\s*[=:]\s*(.*)', line)
        if match:
            values[match.group(1)] = match.group(2).strip()
    return values


def _clean_module(path):
    """A module directory as a clean relative path ('.' for the root), or None."""
    path = PurePosixPath(path.strip().replace('\\', '/'))
    if path.is_absolute() or any(p in ('..', '.git') for p in path.parts):
        return None
    text = path.as_posix()
    if text in ('', '.'):
        return '.'
    if not re.fullmatch(r'[A-Za-z0-9._@+/-]+', text):
        return None
    return text


def _prefix(module):
    return '' if module == '.' else module + '/'


# -------------------------------------------------------------- detection ---

def _maven_modules(root, files):
    pom = _xml(_read(root / 'pom.xml'))
    candidates = []
    if pom is not None:
        declared = dict.fromkeys(_clean_module(m.text) for m in pom.iter('module') if m.text)
        for module in list(declared)[:4 * MAX_MODULES]:
            if module is None:
                continue
            nested = _xml(_read(root / module / 'pom.xml'))
            children = list(dict.fromkeys(m.text for m in nested.iter('module') if m.text))[:4 * MAX_MODULES] \
                if nested is not None else []
            if children:
                candidates += [_clean_module(module + '/' + c) for c in children]
            candidates.append(module)
        candidates.append('.')
    else:
        candidates = [f.rsplit('/', 1)[0] for f in files if f.endswith('/pom.xml') and f.count('/') <= 2]
    modules = []
    for module in candidates:
        if module and module not in modules and (root / module / 'pom.xml').is_file() \
                and (root / _prefix(module) / 'src' / 'test').is_dir():
            modules.append(module)
    return modules


# Build files that mark a module directory (_repository_modules).
MODULE_BUILD_FILES = ('pom.xml', 'build.gradle', 'build.gradle.kts', 'package.json', 'go.mod', 'pyproject.toml',
                      'setup.py', 'Cargo.toml')
MAX_OUT_OF_SCOPE = 64
# Bytes of one publication.outOfScopeModules entry (the Go manifest bound).
MAX_OUT_OF_SCOPE_BYTES = 256


def _repository_modules(root, files):
    """Every module directory the checkout declares, tests or not: the Maven
    root pom's modules, the Gradle settings' includes, and any directory up
    to two levels deep with a build file of its own (MODULE_BUILD_FILES).
    Sorted; never the root."""
    found = set()
    pom = _xml(_read(root / 'pom.xml'))
    if pom is not None:
        for module in list(dict.fromkeys(m.text for m in pom.iter('module') if m.text))[:4 * MAX_MODULES]:
            module = _clean_module(module)
            if module and module != '.' and (root / module).is_dir():
                found.add(module)
    text = _strip_block_comments(_read(root / 'settings.gradle') or _read(root / 'settings.gradle.kts'))
    text = re.sub(r'(^|\s)//[^\n]*', r'\1', text)
    for call in re.findall(r'include\s*\(?([^)\n]*)', text):
        for name in re.findall(r'["\']([^"\']+)["\']', call):
            module = _clean_module(name.lstrip(':').replace(':', '/'))
            if module and module != '.' and (root / module).is_dir():
                found.add(module)
    for f in files:
        directory, _, name = f.rpartition('/')
        if directory and directory.count('/') <= 1 and name in MODULE_BUILD_FILES:
            found.add(directory)
    return sorted(found)


def _glob_covers(pattern, directory):
    """Whether a glob and a directory are one inside the other: their common
    leading segments match, or the glob reaches '**' (the runtime's
    scopefit.globCovers)."""
    for glob_part, dir_part in zip(pattern.split('/'), directory.split('/')):
        if glob_part == '**':
            return True
        if not fnmatch.fnmatchcase(dir_part, glob_part):
            return False
    return True


def _out_of_scope_modules(root, files, allow):
    """The repository's modules that no publication allow glob reaches
    (publication.outOfScopeModules, issue #1353), without documentation or
    test directories and modules nested in another listed one, at most
    MAX_OUT_OF_SCOPE. A module path longer than MAX_OUT_OF_SCOPE_BYTES is
    skipped."""
    out = []
    for module in _repository_modules(root, files):
        parts = module.lower().split('/')
        if parts[0] in ('docs', 'doc') or any(p in ('test', 'tests', '__tests__', 'testdata', 'e2e', 'spec', 'it')
                                              for p in parts):
            continue
        # A path the manifest could not hold is skipped, never fatal.
        if (not _path_ok(module) or len(module.encode()) > MAX_OUT_OF_SCOPE_BYTES or any(c in module for c in '*?')
                or any(_glob_covers(g, module) for g in allow)):
            continue
        if any(module.startswith(o + '/') for o in out):
            continue
        out.append(module)
    return out[:MAX_OUT_OF_SCOPE]


# Bytes kept free in a proposed manifest for replacing the rulesetID
# placeholder with a real ruleset ID (at most 10 digits) by hand.
RULESET_HEADROOM = 32


def serialize_manifest(manifest):
    """The exact bytes write_manifest writes, which validate_manifest and the
    installer's loaders (project_install.load, the Go loader) bound."""
    return (json.dumps(manifest, indent=2) + '\n').encode()


def _fit_out_of_scope(manifest, outside):
    """Keep the longest leading part of the sorted out-of-scope modules that
    fits the written manifest (serialize_manifest) within its byte bound
    (project_install.MAX_BYTES) with RULESET_HEADROOM to spare, and drop the
    field when none fits. Returns the modules kept."""
    publication = manifest['publication']
    kept = list(outside)
    while kept:
        publication['outOfScopeModules'] = kept
        if len(serialize_manifest(manifest)) + RULESET_HEADROOM <= project_install.MAX_BYTES:
            return kept
        kept = kept[:-1]
    publication.pop('outOfScopeModules', None)
    return kept


def _strip_block_comments(text):
    """text without its closed /* ... */ comments (an unclosed /* is kept),
    by searching for the delimiters: linear on any input."""
    kept, at = [], 0
    while True:
        start = text.find('/*', at)
        end = text.find('*/', start + 2) if start >= 0 else -1
        if end < 0:
            kept.append(text[at:])
            return ''.join(kept)
        kept.append(text[at:start])
        at = end + 2


def _gradle_modules(root):
    text = _read(root / 'settings.gradle') or _read(root / 'settings.gradle.kts')
    # Commented-out includes declare no project.
    text = _strip_block_comments(text)
    text = re.sub(r'(^|\s)//[^\n]*', r'\1', text)
    candidates = []
    for call in re.findall(r'include\s*\(?([^)\n]*)', text):
        for name in re.findall(r'["\']([^"\']+)["\']', call):
            module = _clean_module(name.lstrip(':').replace(':', '/'))
            if module:
                candidates.append(module)
    candidates.append('.')
    return [m for m in dict.fromkeys(candidates) if (root / _prefix(m) / 'src' / 'test').is_dir()]


def _node_manager(root):
    if (root / 'pnpm-lock.yaml').is_file():
        return 'pnpm'
    if (root / 'yarn.lock').is_file():
        return 'yarn'
    return 'npm'


def inspect_repository(root, *, require_job_syntax=False):
    """What the checkout declares, without running anything:

        {'ecosystems': [...in preference order...], 'modules': {ecosystem: [...]},
         'files': count, 'workflowChecks': [...], 'compose': [...service images...]}
    """
    root = Path(root).resolve()
    files = _walk(root)
    names = set(files)
    found = []
    if 'pom.xml' in names or any(f.endswith('/pom.xml') and f.count('/') <= 2 for f in files):
        found.append('maven')
    if names & {'build.gradle', 'build.gradle.kts', 'settings.gradle', 'settings.gradle.kts'}:
        found.append('gradle')
    if 'go.mod' in names:
        found.append('go')
    if 'package.json' in names:
        found.append('node')
    if names & {'pyproject.toml', 'setup.py', 'setup.cfg', 'requirements.txt'} or \
            any(re.search(r'(^|/)test_[^/]*\.py$', f) for f in files):
        found.append('python')
    modules = {}
    if 'maven' in found:
        modules['maven'] = _maven_modules(root, files)
    if 'gradle' in found:
        modules['gradle'] = _gradle_modules(root)
    jobs = _workflow_jobs(root, require_job_syntax=require_job_syntax)
    return {'ecosystems': found, 'modules': modules, 'files': len(files),
            'workflowChecks': [c for job in jobs for c in job['contexts']], 'workflowJobs': jobs,
            'compose': _compose_images(root), 'defaultBranch': _checkout_branch(root)}


def _checkout_branch(root):
    """The branch the checkout's HEAD names (a fresh clone's is the default
    branch), or None (detached, a worktree's .git file, unreadable)."""
    match = re.fullmatch(r'ref: refs/heads/([A-Za-z0-9._/-]{1,255})\s*', _read(root / '.git' / 'HEAD'))
    return match.group(1) if match else None


def _workflow_checks(root):
    """Check contexts of the repository's pull request jobs, in workflow order
    (see _workflow_jobs)."""
    return [context for job in _workflow_jobs(root) for context in job['contexts']]


def _workflow_jobs(root, *, require_job_syntax=False):
    """The GitHub Actions jobs that run on pull requests, read with an
    indentation scan (no YAML library is needed), in workflow file order:

        {'id', 'workflow', 'contexts': [...check contexts...], 'runs': [...run commands...],
         'versions': {'java': ..., 'node': ...}, 'filtered': None or why,
         'unsupported': syntax that requires an explicit check even without a matrix,
         'hasMatrix': whether a matrix is possible, 'runners': {context: runs-on},
         'matrix': 'none'|'expanded'|'unresolved', 'unresolved': None or why,
         'reusable': whether the job calls a reusable workflow,
         'uses': the reusable workflow a `uses` job calls, or None,
         'name': the job's `name:` scalar, or None,
         'pullOverrides': None when the job's image pulls are covered by a
         registry login or a *_HUB_IMAGE_NAME_PREFIX; otherwise the distinct
         *_DEVSERVICES_IMAGE_NAME variables it defines,
         'calledPullOverrides': for a job calling a readable local reusable
         workflow, each called job's own pullOverrides keyed by its id and by
         its name (the "<caller> / <called job>" context names one); else {}}

    A job reports one check per matrix combination: "<name> (<values>)", or
    its name with ${{ matrix.<axis> }} replaced when the name uses them. When
    the scan cannot know the exact names GitHub reports (a computed or
    include/exclude matrix, a YAML value GitHub renders differently, an
    expression in the name, colliding names, a reusable workflow, a name with
    characters the notes cannot show faithfully), the job keeps its id as the
    context and says why in 'unresolved'. 'filtered' says why the workflow
    does not report on every pull request into main (a paths filter, or a
    branches filter that leaves main out). Workflow and file names are
    repository text: the caller shows them through _visible."""
    jobs = []
    directory = root / '.github' / 'workflows'
    if not _direct(directory):
        return jobs
    try:
        workflows = []
        for entry in directory.iterdir():
            if entry.suffix in ('.yml', '.yaml'):
                workflows.append(entry)
            if len(workflows) > MAX_WORKFLOWS:
                break
    except OSError:
        return jobs
    budget = MAX_WORKFLOW_BYTES
    # Called workflows are read for advice only (the anonymous-pull note):
    # their own budget and a per-file cache keep those reads from ever
    # hiding a workflow from discovery, so they cannot change the required
    # check (#1516).
    called = _CalledWorkflows(root)
    for workflow in sorted(workflows)[:MAX_WORKFLOWS]:
        text = _read_workflow(workflow)[:budget]
        budget -= len(text)
        if budget <= 0:
            break
        runs, filtered = _pull_request_trigger(text)
        if not runs:
            # A push-only workflow never reports a check on a pull request.
            continue
        blocks, complete = _job_blocks(text)
        if not complete and require_job_syntax:
            raise ValueError(
                'Cannot determine the checks for %s: unsupported job syntax. '
                'Run init-manifest --check <context> with the exact name shown on a pull request. '
                'For quickstart, review the proposal and pass --project-manifest FILE.'
                % _visible(workflow.name))
        environment = _child(text.splitlines(), 'env', raw=True)
        for job_id, block in blocks:
            job = _job(job_id, block)
            job.update(workflow=workflow.name, filtered=filtered)
            uses = job['uses'] or ''
            if uses:
                # A job that calls a reusable workflow has no steps of its
                # own, and the caller's environment does not reach the call:
                # the pulls happen inside the called workflow. A local
                # `uses: ./path` is read inside the checkout; a call
                # elsewhere cannot be read here, and the block alone proves
                # no coverage (only its per-service variables count).
                result = called.pull_overrides(uses)
                if result is not None:
                    job['pullOverrides'], job['calledPullOverrides'], _ = result
                else:
                    # The caller's own block proves no coverage of pulls
                    # that run on the called jobs' runners (fail closed).
                    job['pullOverrides'], job['calledPullOverrides'] = _anonymous_pulls(block.raw) or set(), {}
            else:
                job['pullOverrides'], job['calledPullOverrides'] = _anonymous_pulls(
                    environment, block.raw, posix=ci_text.posix_shells(text.splitlines())), {}
            jobs.append(job)
    return jobs


def _read_workflow(path):
    """Bounded text of a workflow file, as _read, without one leading UTF-8
    byte order mark: in YAML it is an encoding mark, never part of the first
    key, so both the trigger scan and the job scan must not see it (#1483).
    Other checkout files keep _read's text unchanged."""
    return _read(path).removeprefix('\ufeff')


class _CalledWorkflowBudget(Exception):
    """The run analysed MAX_CALLED_JOBS called jobs: the call is uncovered."""


class _CalledWorkflows:
    """The local reusable workflows a run's `uses` jobs call, read for advice
    only (the anonymous-pull note). Each file is read once (keyed by its real
    path) and charged to its own byte budget, separate from discovery's, so
    these reads never hide a workflow from discovery nor change the required
    check (#1516). Each analysis is memoized per (real path, remaining depth),
    and the called jobs analysed in all are bounded by MAX_CALLED_JOBS: a
    call the bound cuts short is treated as uncovered (fail closed)."""

    def __init__(self, root):
        self.root = root
        self.texts, self.results = {}, {}
        self.budget = MAX_WORKFLOW_BYTES
        self.jobs = 0

    def read(self, uses):
        """(real path, text) of the local reusable workflow a job-level
        `uses: ./path` names, or None (a call outside the checkout, an
        unreadable file, one larger than MAX_READ or the remaining budget: a
        cut text would hide the jobs after the cut)."""
        if not uses or not uses.startswith('./'):
            return None
        target = os.path.realpath(self.root / uses[2:].split('@', 1)[0])
        if not target.startswith(os.path.realpath(self.root) + os.sep):
            return None
        if target not in self.texts:
            try:
                whole = os.stat(target).st_size <= MAX_READ
            except OSError:
                whole = False
            text = _read_workflow(Path(target)) if whole and self.budget > 0 else None
            if text is not None:
                if len(text) > self.budget:
                    text = None
                self.budget -= min(len(text or ''), self.budget)
            self.texts[target] = text
        text = self.texts[target]
        return None if text is None else (target, text)

    def pull_overrides(self, uses):
        """_called_pull_overrides of the workflow a caller's `uses` names, or
        None when it cannot be read. Past MAX_CALLED_JOBS the call is
        uncovered (fail closed): no override and no per-job keys, so every
        check it reports keeps the warning."""
        called = self.read(uses)
        if called is None:
            return None
        try:
            return self.analyse(*called, MAX_CALL_DEPTH)
        except _CalledWorkflowBudget:
            return set(), {}, True

    def analyse(self, target, text, remaining):
        key = (target, remaining)
        if key not in self.results:
            self.results[key] = _called_pull_overrides(text, self, remaining)
        return self.results[key]

    def count_job(self):
        self.jobs += 1
        if self.jobs > MAX_CALLED_JOBS:
            raise _CalledWorkflowBudget()


def _called_pull_overrides(text, called, remaining):
    """(pullOverrides (see _anonymous_pulls) of a call to the reusable
    workflow text, each called job's own pullOverrides keyed by the contexts
    it reports then its name and id, whether any called job runs tests).
    Every called job runs on its own runner with the called workflow's env
    and its own block, so each is judged separately; for the call as a whole
    the jobs that run tests decide (every job when none visibly does), and
    it is covered only as far as all of them are. A called job that itself
    calls a local workflow is judged inside it (while remaining levels of
    MAX_CALL_DEPTH are left, through the same _CalledWorkflows); one that
    cannot be read stays uncovered, and so does a call whose job section the
    scan cannot read completely."""
    lines = text.splitlines()
    environment = _child(lines, 'env', raw=True)
    judged, aliases = [], []
    blocks, complete = _job_blocks(text)
    for job_id, block in blocks:
        called.count_job()
        job = _job(job_id, block)
        tests = max((_test_score(job, ecosystem) for ecosystem in set(_BUILD_TOOLS) | set(_TEST_STEP)), default=0)
        nested = called.read(job['uses']) if job['uses'] and remaining > 0 else None
        if nested is not None:
            overrides, _, nested_tests = called.analyse(*nested, remaining - 1)
            tests = tests or nested_tests
        elif job['uses']:
            # A call this scan cannot read: its jobs run on their own
            # runners, so the caller's block proves no coverage, and the
            # call may run the tests.
            overrides, tests = _anonymous_pulls(block.raw) or set(), 1
        else:
            overrides = _anonymous_pulls(environment, block.raw, posix=ci_text.posix_shells(text.splitlines()))
        judged.append((tests > 0, overrides))
        aliases.append((job, overrides))
    # The contexts a called job reports (its name or id, each matrix
    # combination) are keyed first, so an id alias never shadows another
    # job's real context; the ids and names come after, as fallbacks.
    by_called = {}
    for job, overrides in aliases:
        for key in job['contexts']:
            by_called.setdefault(key, overrides)
    for job, overrides in aliases:
        for key in (job['name'], job['id']):
            if key is not None:
                by_called.setdefault(key, overrides)
    # A job the scan could not read (#1483) may run tests and pull
    # anonymously: an incomplete scan never proves the call covered, not
    # even for one service, and counts as possibly running tests.
    runs_tests = any(t for t, _ in judged) or not complete
    relevant = [o for t, o in judged if t] or [o for _, o in judged]
    uncovered = [o for o in relevant if o is not None]
    if not relevant or not complete:
        return set(), by_called, runs_tests
    if not uncovered:
        return None, by_called, runs_tests
    return set.intersection(*uncovered), by_called, runs_tests


def _significant(lines):
    """(indent, text) of the non-blank, non-comment lines."""
    for line in lines:
        # Trailing whitespace is dropped here, so the line patterns need no
        # trailing \s* after a lazy group (quadratic on long blank runs).
        line = line.rstrip()
        if line.strip() and not line.lstrip().startswith('#'):
            yield len(line) - len(line.lstrip(' ')), line


# One-line implicit mapping keys as YAML reads them: plain, 'single' or
# "double" quoted, with optional blanks before the colon (#1483).
_PLAIN_KEY = re.compile(r'''([^\s'"#?&!*{}\[\],|>%@`-][^\s:#]*(?:[ \t]+[^\s:#]+)*)[ \t]*:(?:[ \t]+(.*)|$)''')
_SINGLE_KEY = re.compile(r"""'((?:[^']|'')*)'[ \t]*:(?:[ \t]+(.*)|$)""")
_DOUBLE_KEY = re.compile(r'''"((?:[^"\\]|\\.)*)"[ \t]*:(?:[ \t]+(.*)|$)''')
_DOUBLE_ESCAPES = {'0': '\0', 'a': '\a', 'b': '\b', 't': '\t', '\t': '\t', 'n': '\n', 'v': '\v', 'f': '\f',
                   'r': '\r', 'e': '\x1b', ' ': ' ', '"': '"', '/': '/', '\\': '\\', 'N': '\x85',
                   '_': '\xa0', 'L': ' ', 'P': ' '}
_DOUBLE_ESCAPE = re.compile(r'\\(x[0-9A-Fa-f]{2}|u[0-9A-Fa-f]{4}|U[0-9A-Fa-f]{8}|.)')


def _mapping_key(line):
    """(key, value text) of a one-line `key: value` entry, the key decoded as
    YAML would (quotes and escapes), or None for any other syntax."""
    match = _PLAIN_KEY.fullmatch(line)
    if match:
        return match[1], match[2] or ''
    match = _SINGLE_KEY.fullmatch(line)
    if match:
        return match[1].replace("''", "'"), match[2] or ''
    match = _DOUBLE_KEY.fullmatch(line)
    if not match:
        return None
    escape = match[1]
    if any(len(code) > 1 and not 0 <= int(code[1:], 16) <= 0x10FFFF or len(code) == 1 and code not in _DOUBLE_ESCAPES
           for code in _DOUBLE_ESCAPE.findall(escape)):
        return None
    key = _DOUBLE_ESCAPE.sub(lambda m: chr(int(m[1][1:], 16)) if len(m[1]) > 1 else _DOUBLE_ESCAPES[m[1]], escape)
    return key, match[2] or ''


def _job_blocks(text):
    """(job blocks, complete): the (job id, body lines) of each job this scan
    reads, and whether it read every job. A top-level line or job entry it
    cannot read as a plain mapping key may hide or rename jobs: that job, or
    the rest of the jobs section, is skipped and the scan is incomplete, so a
    caller that must choose a check refuses the workflow instead of choosing
    from a partial list (#1483)."""
    blocks = []
    complete = True
    in_jobs = seen_jobs = False
    job_indent = current = None
    lines = text.splitlines()

    def close():
        # A job id with no block body is not a job this scan can read.
        nonlocal complete, current
        if current == []:
            blocks.pop()
            complete = False
        current = None

    for index, line in enumerate(lines):
        line = line.rstrip()
        if not line.strip() or line.lstrip().startswith('#'):
            continue  # what _significant skips; the raw lines keep it
        indent = len(line) - len(line.lstrip(' '))
        if indent == 0:
            close()
            if in_jobs and job_indent is None:
                complete = False  # an empty jobs section
            in_jobs, job_indent = False, None
            entry = None if line[0].isspace() else _mapping_key(line)
            if entry is None:
                # A document marker, or a flow scalar or collection running on
                # from the previous key, defines no key; anything else could.
                if line[0].isspace() or not (re.fullmatch(r'(---|\.\.\.)([ \t]+#.*)?', line)
                                             or ':' not in line and line[0] not in '?&!'):
                    complete = False
            elif entry[0] == 'jobs':
                if seen_jobs or entry[1] and not entry[1].startswith('#'):
                    # A repeated jobs key replaces the jobs read so far.
                    complete = False
                    blocks.clear()
                else:
                    in_jobs = True
                seen_jobs = True
            continue
        if not in_jobs:
            continue
        if job_indent is None:
            job_indent = indent
        if indent < job_indent:
            close()
            complete = in_jobs = False
        elif indent == job_indent:
            close()
            entry = _mapping_key(line[indent:])
            if (entry is None or not re.fullmatch(r'[A-Za-z_][A-Za-z0-9_-]*', entry[0])
                    or entry[1] and not entry[1].startswith('#') or entry[0] in (job for job, _ in blocks)):
                complete = False
                continue
            current = _JobBlock()
            current.raw = range(index + 1, index + 1)
            blocks.append((entry[0], current))
        elif current is not None:
            # The first child must start a block mapping, even after comments.
            if not current and _mapping_key(line[indent:]) is None:
                blocks.pop()
                complete, current = False, None
                continue
            current.append(line)
            current.raw = range(current.raw.start, index + 1)
    close()
    if in_jobs and job_indent is None:
        complete = False
    for _, block in blocks:
        block.raw = lines[block.raw.start:block.raw.stop]
    return blocks, complete


class _JobBlock(list):
    """A job's significant lines (what _significant yields), with .raw: its
    lines as written, blank and comment lines included, which a YAML scalar
    needs to be decoded (a folded scalar's blank line is a line break)."""


def _uncomment(value):
    """value without a trailing ` # comment`, stripped. One linear search:
    a `\\s+#` substitution is quadratic on a long run of blanks."""
    match = re.search(r'(?:^|(?<=\s))#', value)
    return (value[:match.start()] if match else value).strip()


def _escaped(value):
    """Whether a quoted YAML scalar uses an escape this scan does not decode
    (a backslash in double quotes, a doubled quote in single quotes)."""
    value = value.strip()
    return (value[:1] == '"' and '\\' in value) or (value[:1] == "'" and "''" in value)


def _scalar(value):
    """A plain or quoted YAML scalar without its quotes and trailing comment."""
    value = value.strip()
    if value[:1] in ('"', "'"):
        end = value.find(value[0], 1)
        return value[1:end] if end > 0 else value[1:]
    return _uncomment(value)


def _flow_has_matrix(value):
    """Whether an inline `strategy:` flow mapping has a top-level `matrix` key:
    True, False, or None when the text can't be read with certainty (an
    unclosed quote, expression or bracket, or a mapping continued on later
    lines). Quoted scalars (with their escapes) and `${{ }}` expressions are
    skipped, so text such as `fail-fast: "${{ contains(x, 'matrix:') }}"` is
    not mistaken for a key. Comments count only outside quotes."""
    depth, key, i, n = 0, None, 0, len(value)
    while i < n:
        char = value[i]
        if value.startswith('${{', i):
            end = value.find('}}', i + 3)
            if end < 0:
                return None
            if key is not None:
                key += value[i:end + 2]
            i = end + 2
            continue
        if char in ('"', "'"):
            j = i + 1
            while j < n:
                if char == '"' and value[j] == '\\':
                    j += 2
                    continue
                if value[j] == char:
                    if char == "'" and value[j + 1:j + 2] == "'":
                        j += 2
                        continue
                    break
                j += 1
            if j >= n:
                return None
            if depth == 1 and key is not None and not key.strip():
                key = value[i + 1:j].replace("''", "'") if char == "'" else value[i + 1:j]
                if char == '"' and '\\' in key:
                    return None  # an escape this scan does not decode
                if key == 'matrix' and value[j + 1:].lstrip().startswith(':'):
                    return True
                key = 'quoted'
            i = j + 1
            continue
        if char == '#' and (i == 0 or value[i - 1].isspace()):
            break
        if char in '{[':
            depth += 1
            key = '' if depth == 1 and char == '{' else (key if depth > 1 else None)
        elif char in '}]':
            depth -= 1
            if depth < 0:
                return None
        elif depth == 1 and char == ',':
            key = ''
        elif depth == 1 and char == ':' and key is not None:
            if key.strip() == 'matrix':
                return True
            key = None
        elif depth == 1 and key is not None:
            if char == '?' and not key.strip():
                return None  # an explicit key indicator
            if char in '&*!' and not key.strip():
                return None  # a node property can decorate or rename the key
            key += char
        i += 1
    return False if depth == 0 else None


def _level(block):
    """The indentation of a block's top-level keys."""
    return min((indent for indent, _ in _significant(block)), default=0)


def _child(block, key, raw=False):
    """The lines of the mapping under `key:` at the block's top level (a key
    of the same name deeper down, such as a step's `with:`, is not it), or [].
    raw keeps the blank and comment lines among them, as written."""
    level = _level(block)
    for index, line in enumerate(block):
        indent = len(line) - len(line.lstrip(' '))
        if indent != level or not re.fullmatch(r'\s*%s:\s*(#.*)?' % re.escape(key), line):
            continue
        body = []
        if raw:
            for item in block[index + 1:]:
                if (item.strip() and not item.lstrip().startswith('#')
                        and len(item) - len(item.lstrip(' ')) <= indent):
                    break
                body.append(item)
            return body
        for deeper, item in _significant(block[index + 1:]):
            if deeper <= indent:
                break
            body.append(item)
        return body
    return []


# YAML scalars that GitHub renders differently from how they are written in
# a matrix (1.20 -> 1.2, 010 -> 8, 1e3 -> 1000, yes -> true, ~ -> null).
# Plain decimal integers render as written.
_YAML_NUMBER = re.compile(r'[-+]?(\.[0-9]+|[0-9][0-9_]*(\.[0-9_]*)?)([eE][-+]?[0-9]+)?|0[xX][0-9a-fA-F_]+|0[oO]?[0-7_]+'
                          r'|[-+]?\.(inf|Inf|INF)|\.(nan|NaN|NAN)|[0-9]+(:[0-5]?[0-9])+')
_YAML_SPECIAL = {'~', 'null', 'true', 'false', 'yes', 'no', 'on', 'off', 'y', 'n'}


def _matrix_value(raw):
    """The check text of one matrix value, or None when GitHub may render it
    differently (a number other than a plain integer, a boolean or null, a
    mapping or a sequence, a quoted value with a comma)."""
    raw = _uncomment(raw)
    if not raw or raw[0] in '{[&*!|>' or '${{' in raw:
        return None
    if raw[0] in ('"', "'"):
        if len(raw) < 2 or raw[-1] != raw[0] or ',' in raw or _escaped(raw):
            return None
        return raw[1:-1]
    if ': ' in raw or raw.endswith(':') or raw.lower() in _YAML_SPECIAL:
        return None
    if _YAML_NUMBER.fullmatch(raw) and not re.fullmatch(r'0|[1-9][0-9]*', raw):
        return None
    return raw


def _inline_list(value):
    """The raw items of a one-line [a, b] list, split at commas outside
    quotes, or None when the list nests, a quote is unbalanced, or a quoted
    item contains a comma (GitHub's value and the scan's could differ)."""
    items, current, quote, started = [], [], None, False
    for c in value[1:-1]:
        if quote:
            if c == ',':
                return None
            if c == quote:
                quote = None
        elif c in ('"', "'") and not started:
            quote = c
        elif c in '[]{}':
            return None
        elif c == ',':
            items.append(''.join(current))
            current, started = [], False
            continue
        current.append(c)
        started = started or not c.isspace()
    if quote:
        return None
    items.append(''.join(current))
    return [v for v in items if v.strip()]


def _matrix(block):
    """([(axis, [values])], None), (None, None) when the job has no matrix, or
    (None, why) when the scan cannot expand it."""
    strategy = _child(block, 'strategy')
    if not strategy:
        level = _level(block)
        for indent, line in _significant(block):
            if indent == level and line.lstrip().startswith('strategy:'):
                value = line.lstrip()[len('strategy:'):]
                if _flow_has_matrix(value) is not False:
                    return None, 'a strategy written on one line'
        return None, None
    # _child also returns flow mappings that start after a line break.
    if strategy[0].lstrip().startswith('{'):
        return None, 'a flow mapping under strategy'
    matrix = _child(strategy, 'matrix')
    if not matrix:
        inline = [l for l in strategy if re.match(r'\s*matrix:\s*\S', l)]
        return (None, 'a computed matrix') if inline else (None, None)
    if matrix[0].lstrip().startswith('{'):
        return None, 'a flow mapping under matrix'
    lines = list(_significant(matrix))
    axis_indent = lines[0][0]
    axes, current = [], None
    for indent, line in lines:
        if indent == axis_indent:
            match = re.fullmatch(r'\s*([A-Za-z0-9_-]+):\s*(.*)', line)
            if not match or match.group(1) in ('include', 'exclude') or '${{' in line:
                return None, 'a matrix with include/exclude or a computed value'
            value = _uncomment(match.group(2))
            if value.startswith('['):
                items = _inline_list(value) if value.endswith(']') else None
                values = [_matrix_value(v) for v in items or []]
                if items is None or None in values:
                    return None, 'a matrix value GitHub may render differently (quote it as a string)'
                axes.append((match.group(1), values))
                current = None
            elif value:
                return None, 'a matrix this scan cannot read'
            else:
                item_indent = None
                current = (match.group(1), [])
                axes.append(current)
        elif current is not None and re.match(r'\s*-\s+\S', line) and indent > axis_indent:
            if item_indent is not None and indent != item_indent:
                return None, 'inconsistent list indentation in a matrix axis'
            item_indent = indent
            value = _matrix_value(re.sub(r'^\s*-\s+', '', line))
            if value is None:
                return None, 'a matrix value GitHub may render differently (quote it as a string)'
            current[1].append(value)
        else:
            return None, 'a matrix this scan cannot read'
    if not axes or any(not values for _, values in axes):
        return None, 'a matrix this scan cannot read'
    return axes, None


def _check_text_ok(text):
    """Whether a check name can be required and shown as GitHub reports it:
    no control or format characters, no backtick (it would end the notes'
    code spans), and within the manifest's 128 bytes."""
    return bool(text) and _visible(text) == text.strip() and len(text.encode()) <= 128


def _runner(block):
    """Best-effort display label only. Never affect check expansion."""
    level = _level(block)
    lines = list(_significant(block))
    for index, (indent, line) in enumerate(lines):
        match = re.fullmatch(r'\s*runs-on:\s*(.*)', line)
        if indent != level or not match:
            continue
        value = match.group(1)
        if _uncomment(value):
            if index + 1 < len(lines) and lines[index + 1][0] > level:
                return ''
            return '' if _escaped(value) else _scalar(value)
        labels = _child(block, 'runs-on')
        if all(item.strip().startswith('- ') for item in labels):
            return ', '.join(_scalar(item.strip()[2:]) for item in labels)
    return ''


def _unsupported_check_syntax(block):
    """Guard the keys used to derive contexts at their own mapping level.
    Step names, script text and nested action inputs are unrelated."""
    for lines, keys in ((block, ('strategy', 'name')), (_child(block, 'strategy'), ('matrix',))):
        level = _level(lines)
        for index, line in enumerate(lines):
            if len(line) - len(line.lstrip(' ')) != level:
                continue
            if re.match(r'\s*\?(?:\s|$)', line):
                return 'an explicit mapping key in the job or strategy'
            if line.lstrip().startswith(('&', '*', '!')):
                # A node property on any key at this level can rename or
                # decorate name, strategy or matrix; never guess past it.
                return 'a YAML anchor, alias or tag on a job or strategy key'
            raw, colon, value = line.lstrip().partition(':')
            key = raw.rstrip()
            if len(key) >= 2 and key[0] in ('"', "'") and key[-1] == key[0]:
                key = key[1:-1]
                # Only ASCII escapes can spell one of the three keys.
                if raw.startswith('"') and '\\' in key:
                    key = re.sub(r'\\(?:x|u00|U000000)([0-7][0-9a-fA-F])',
                                 lambda m: chr(int(m[1], 16)), key)
            if not colon or key not in keys:
                continue
            if raw != key:
                return 'a quoted or spaced %s key' % key
            if value.lstrip().startswith(('&', '*', '!')):
                return 'a YAML anchor, alias or tag on the %s key' % key
            if key == 'name':
                # Job blocks already omit blank lines and comments.
                following = lines[index + 1] if index + 1 < len(lines) else ''
                if value.lstrip().startswith(('>', '|')) or len(following) - len(following.lstrip(' ')) > level:
                    return 'a multiline job name (plain or block scalar)'
    # Matrix values are expanded into contexts: node properties there change
    # the resolved values, so refuse them at any depth.
    for line in _child(_child(block, 'strategy'), 'matrix'):
        body = line.strip()
        while body.startswith('- '):
            body = body[2:].lstrip()
        # Only a real mapping entry (`key: value`, colon followed by a space
        # or the end) has a value to check; `a:!b` or a quoted item is one
        # scalar whose text may legitimately contain these characters.
        entry = re.match(r'''([^'"\s][^:]*?):(?:\s+(.*)|$)''', body)
        for token in (body, entry and entry[2] or ''):
            if token.lstrip().startswith(('&', '*', '!')):
                return 'a YAML anchor, alias or tag in the matrix'
    return None


def _job(job_id, block):
    level = _level(block)
    name, reusable, escaped_name = None, False, False
    uses = None
    for indent, line in _significant(block):
        if indent != level:
            continue
        match = re.fullmatch(r'\s*name:\s*(.+)', line)
        if match and name is None:
            name = _scalar(match.group(1)) or None
            if _escaped(match.group(1)):
                escaped_name = True
        match = re.fullmatch(r'\s*uses:\s*(\S.*)', line)
        if match:
            reusable = True
            uses = _scalar(match.group(1))
    axes, why = _matrix(block)
    unsupported = _unsupported_check_syntax(block)
    # The scanner flags every inline strategy, even one with only fail-fast.
    # Keep its contexts and diagnostics, but reserve refusal for matrices.
    has_matrix = bool(axes or why)
    if why and not _child(block, 'strategy'):
        has_matrix = any(
            indent == level and line.lstrip().startswith('strategy:')
            and _flow_has_matrix(line.lstrip()[len('strategy:'):]) is not False
            for indent, line in _significant(block))
    runner = _runner(block)
    runner_axis = re.fullmatch(r'\$\{\{\s*matrix\.([A-Za-z0-9_-]+)\s*\}\}', runner)
    runners = {}
    contexts, state = [], 'expanded' if axes else ('unresolved' if why else 'none')
    if unsupported:
        why = unsupported
    elif escaped_name:
        why = 'its name uses a YAML escape'
    elif reusable:
        why = 'it calls a reusable workflow, whose checks GitHub reports as "<caller> / <called job>"'
    elif axes:
        combinations = [[]]
        for axis, values in axes:
            combinations = [c + [(axis, v)] for c in combinations for v in values][:MAX_CHECKS + 1]
        for combination in combinations:
            values = dict(combination)
            if name and '${{' in name:
                expanded = re.sub(r'\$\{\{\s*matrix\.([A-Za-z0-9_-]+)\s*\}\}',
                                  lambda m: values.get(m.group(1), m.group(0)), name)
                if '${{' in expanded:
                    why = 'its name uses an expression other than a matrix value'
                    break
                contexts.append(expanded)
            else:
                contexts.append('%s (%s)' % (name or job_id, ', '.join(v for _, v in combination)))
            runners[contexts[-1]] = values.get(runner_axis.group(1), '') if runner_axis else runner
        if not why and len(contexts) > MAX_CHECKS:
            why = 'its matrix has more than %d combinations' % MAX_CHECKS
        elif not why and len(set(contexts)) < len(contexts):
            # A name that uses only some axes, or a repeated value: GitHub
            # reports several checks under one name.
            why = 'several of its matrix combinations report the same check name'
    elif not why:
        if name and '${{' in name:
            why = 'its name uses an expression'
        else:
            contexts = [name or job_id]
    if not why and not all(_check_text_ok(c) for c in contexts):
        why = 'its check name has characters or a length this proposal does not copy'
    if why:
        contexts, state = [job_id], 'unresolved'
    runs, versions = [], {}
    lines = list(_significant(block))
    for index, (indent, line) in enumerate(lines):
        match = re.fullmatch(r'(\s*(?:-\s+)?)run:\s*(.*)', line)
        if match:
            value = match.group(2)
            key_indent = len(match.group(1))
            if re.fullmatch(r'[|>][-+]?', value):
                for deeper, item in lines[index + 1:]:
                    if deeper <= key_indent:
                        break
                    runs.append(item.strip())
            elif value:
                runs.append(_scalar(value))
        match = re.fullmatch(r'\s*(java|node|go|python)-version:\s*(.+)', line)
        if match and match.group(1) not in versions:
            value = match.group(2)
            axis = re.fullmatch(r'["\']?\$\{\{\s*matrix\.([A-Za-z0-9_-]+)\s*\}\}["\']?', value)
            if value.startswith('['):
                # The matrix axis itself (for example node-version: [20, 22]).
                versions[match.group(1)] = ', '.join(_scalar(v) for v in value.strip('[]').split(',') if v.strip())
            elif axis and axes and axis.group(1) in dict(axes):
                versions[match.group(1)] = ', '.join(dict(axes)[axis.group(1)])
            elif '${{' not in value:
                versions[match.group(1)] = _scalar(value)
    # Workflow text is repository content shown on a terminal and in the
    # review file: control and format characters (escape sequences,
    # bidirectional overrides) are dropped, and backticks, which would end
    # the notes' code spans, become quotes.
    # Scoring reads every command in full (bounded by the workflow budget);
    # only the notes are cut to MAX_RUNS commands of MAX_RUN_TEXT.
    commands = runs
    runs = [_visible(r)[:MAX_RUN_TEXT] for r in runs if _visible(r)][:MAX_RUNS]
    versions = {k: _visible(v)[:64] for k, v in versions.items() if _visible(v)}
    return {'id': job_id, 'contexts': contexts, 'runs': runs, 'commands': commands, 'versions': versions,
            'matrix': state, 'hasMatrix': has_matrix, 'unsupported': unsupported,
            'runners': runners if state == 'expanded' else {contexts[0]: runner},
            'unresolved': why, 'reusable': reusable, 'uses': uses, 'name': name}


def _visible(text):
    return ''.join(c for c in text if unicodedata.category(c) not in ('Cc', 'Cf')).replace('`', "'").strip()


# What keeps a CI job's container image pulls off anonymous Docker Hub
# (issue #1376): a registry login step in the job itself, Testcontainers'
# prefix in the environment that reaches it (which covers every pull), or a
# *_DEVSERVICES_IMAGE_NAME variable — one service's pulls each, so the
# caller matches each variable's service with the services the tests pull.
_HUB_IMAGE_NAME_PREFIX = re.compile(r'\b[A-Z][A-Z0-9_]*_HUB_IMAGE_NAME_PREFIX\b')
_DEVSERVICES_IMAGE_NAME = re.compile(r'\b[A-Z][A-Z0-9_]*_DEVSERVICES_IMAGE_NAME\b')
# The service a framework's per-service image variable renames: a Quarkus
# Dev Services variable covers only the pulls of that service's identity.
_DEVSERVICES_IDENTITY = ((re.compile(r'QUARKUS_DATASOURCE(?:_[A-Z0-9_]+)?_DEVSERVICES_IMAGE_NAME'), 'datasource'),
                         (re.compile(r'QUARKUS_KAFKA_DEVSERVICES_IMAGE_NAME'), 'kafka'),
                         (re.compile(r'QUARKUS_MONGODB_DEVSERVICES_IMAGE_NAME'), 'mongodb'))
# The identity of each Quarkus Dev Services pull the module scan reports.
_SERVICE_IDENTITY = {'Quarkus Dev Services': 'datasource', 'a MySQL service': 'datasource',
                     'a MariaDB service': 'datasource', 'a Kafka service': 'kafka', 'a MongoDB service': 'mongodb'}
_LOGIN_ACTION = re.compile(r'docker/login-action(?:@|$)')


def _anonymous_pulls(*groups, posix=True):
    """How the line groups (a job's raw block, and the raw env block that
    reaches it) cover container image pulls: None when a registry login or a
    *_HUB_IMAGE_NAME_PREFIX covers every pull; otherwise the set of the
    distinct per-service *_DEVSERVICES_IMAGE_NAME variables they define,
    possibly empty — each one covers only its own service's pulls.

    Only what the runner receives counts (#1516). Each group's YAML is
    decoded first (ci_text.decode_yaml: quotes, escapes, comments, literal
    and folded scalars), then the shell reads each value: a login is a
    `docker login` command the allowlist of ci_text.runs proves every
    successful run runs, in a step's own `run:` value, so `run: "echo # docker login"`, `run: echo "docker"
    "login"`, `name: docker login` and a `run:` key under `env:` or `with:`
    log nothing in; or a step's own `uses: docker/login-action`. A node outside the decoder's strict subset
    proves nothing, so it never silences the warning (fail closed). A
    `shell:` other than bash or sh (a step's, or `defaults.run.shell` of the
    job or, through posix, of the workflow; ci_text.posix_shells) leaves
    every `run:` value without credit: it may not run the script as written
    (`bash -n {0}`). A step with `if:` or `continue-on-error:` may be
    skipped or fail on: its login counts for nothing (#1516 round 11)."""
    texts, login = [], False
    posix = posix and ci_text.posix_shells([line for lines in groups for line in lines])
    for lines in groups:
        steps = []  # per step, its own (key, value) nodes
        for node in ci_text.decode_yaml(lines):
            if node.path == ('steps', '-'):
                if node.raw and node.raw[0].lstrip().startswith('-') or not steps:
                    steps.append([])
                steps[-1].append(node)
            if node.value is not None:
                texts.append('%s: %s' % (node.key or '', ci_text.strip_shell_comments(node.value)))
        for step in steps:
            # Only a step's own `run:` or `uses:` runs (a job block's steps
            # sit at ('steps', '-')); the same key under `env:` or `with:`
            # is data.
            keys = {node.key for node in step}
            if keys & {'if', 'continue-on-error'}:
                continue
            for node in step:
                if node.value is None:
                    continue
                login = (login or node.key == 'uses' and bool(_LOGIN_ACTION.match(node.value.strip()))
                         or posix and node.key == 'run' and ci_text.runs(node.value, ('docker', 'login')))
    text = '\n'.join(texts)
    if login or _HUB_IMAGE_NAME_PREFIX.search(text):
        return None
    return set(_DEVSERVICES_IMAGE_NAME.findall(text))


def _runs_on_pull_requests(text):
    """Whether a workflow's top-level `on` names pull_request (or
    pull_request_target / merge_group) events."""
    return _pull_request_trigger(text)[0]


def _branch_list(value, following):
    """Branch patterns of an inline [a, b] or scalar value, or of the block
    list in following."""
    value = _uncomment(value)
    if value.startswith('['):
        return [_scalar(v) for v in value.strip('[]').split(',') if v.strip()]
    if value:
        return [_scalar(value)]
    return [_scalar(re.sub(r'^\s*-\s+', '', l)) for l in following if re.match(r'\s*-\s+\S', l)]


def _actions_pattern(pattern):
    """A compiled regex for a GitHub Actions branch filter pattern, or None
    when the pattern uses syntax this scan does not translate. `**` matches
    any characters, `*` any but `/`, `?` and `+` repeat the preceding
    character zero-or-one and one-or-more times, `[...]` is a character
    class, and a backslash escapes the next character."""
    out, index = [], 0
    while index < len(pattern):
        c = pattern[index]
        if pattern.startswith('**', index):
            out.append('.*')
            index += 2
            continue
        if c == '*':
            out.append('[^/]*')
        elif c in '?+':
            if not out or out[-1].endswith(('*', '?', '+')):
                return None
            out[-1] += c
        elif c == '[':
            end = pattern.find(']', index + 1)
            if end < 0 or not re.fullmatch(r'[A-Za-z0-9._/-]+', pattern[index + 1:end]):
                return None
            out.append('[' + pattern[index + 1:end].replace('\\', '\\\\') + ']')
            index = end
        elif c == '\\':
            if index + 1 == len(pattern):
                return None
            index += 1
            out.append(re.escape(pattern[index]))
        else:
            out.append(re.escape(c))
        index += 1
    try:
        return re.compile(''.join(out) + r'\Z')
    except re.error:
        return None


def _main_selected(branches, ignored):
    """Whether a pull_request branches / branches-ignore filter admits main,
    or None when a pattern cannot be evaluated."""
    def matches(pattern):
        compiled = _actions_pattern(pattern)
        return None if compiled is None else bool(compiled.match('main'))
    if branches is not None:
        # Patterns apply in order; a later !pattern excludes again.
        admitted = False
        for pattern in branches:
            if pattern.startswith('!') and '**/' in pattern:
                # Exclusions fail closed where the translation is least sure.
                return None
            hit = matches(pattern[1:] if pattern.startswith('!') else pattern)
            if hit is None:
                return None
            if pattern.startswith('!'):
                admitted = admitted and not hit
            elif hit:
                admitted = True
        if not admitted:
            return False
    for pattern in ignored or []:
        hit = None if '**/' in pattern else matches(pattern)
        if hit is None:
            return None
        if hit:
            return False
    return True


# Activity types that run a pull_request workflow on every new commit of an
# open pull request; GitHub's default (opened, synchronize, reopened)
# includes synchronize.
_PR_UPDATE_TYPES = {'synchronize'}


class _Trigger:
    """The filters of the pull_request triggers of one workflow."""

    def __init__(self):
        self.paths = self.unreadable = self.types_skip = False
        self.branches, self.ignored = None, None

    def flow(self, body):
        """Read a one-line {key: value, ...} trigger body."""
        if re.search(r'[{}]|["\'][\w-]+["\']\s*:|:\s*[&*]', body):
            # Nested mappings, quoted keys, anchors or aliases.
            self.unreadable = True
            return
        if re.search(r'\bpaths(-ignore)?\s*:', body):
            self.paths = True
        for key, value in re.findall(r'\b(branches(?:-ignore)?|types)\s*:\s*(\[[^\]]*\]|[^,\[]+)', body):
            self.set(key, _branch_list(value, []))

    def set(self, key, values):
        if key == 'branches':
            self.branches = values
        elif key == 'branches-ignore':
            self.ignored = values
        elif not _PR_UPDATE_TYPES & set(values):
            self.types_skip = True

    def why(self):
        if self.unreadable:
            return 'a pull_request trigger this scan cannot read'
        if self.paths:
            return 'a paths filter'
        if self.types_skip:
            return 'activity types without synchronize, so it does not run on new commits'
        if self.branches is not None or self.ignored:
            selected = _main_selected(self.branches, self.ignored)
            if selected is None:
                return 'a branches filter this scan cannot evaluate'
            if not selected:
                return 'a branches filter that leaves out main'
        return None


def _pull_request_trigger(text):
    """(runs on pull requests, why it does not report on every pull request
    into main or None): whether a workflow's top-level `on` names
    pull_request (or pull_request_target / merge_group) events, and whether
    its pull_request trigger only reports on some of them: a paths filter,
    activity types without synchronize, or a branches filter that leaves main
    out. A trigger written in a form this scan cannot read is reported as
    such, never as unfiltered."""
    block, inside = [], False
    for line in text.splitlines():
        if line and not line[0].isspace() and not line.startswith('#'):
            inside = bool(re.match(r'["\']?(on|true)["\']?\s*:', line))
        if inside:
            block.append(line)
    runs = bool(re.search(r'\b(pull_request|pull_request_target|merge_group)\b', '\n'.join(block)))
    trigger_state = _Trigger()
    if block:
        # The `on:` line itself: a list or a scalar names events only; a
        # one-line mapping may carry the filters.
        head = _uncomment(block[0].split(':', 1)[1])
        if head.startswith('{'):
            pr = re.search(r'\bpull_request(_target)?\s*:\s*(\{[^{}]*\}|[^,{}]*)', head)
            rest = head[pr.end():].lstrip() if pr else ''
            if pr and pr.group(2).strip().startswith('{'):
                trigger_state.flow(pr.group(2).strip()[1:-1])
            elif pr and (pr.group(2).strip() not in ('', 'null', '~') or rest.startswith(('{', '['))):
                # A value this scan does not read (nested mappings, lists).
                trigger_state.unreadable = True
            elif re.search(r'\bpull_request(_target)?\b', head) and not pr:
                trigger_state.unreadable = True
    trigger = None
    lines = list(_significant(block[1:]))
    for index, (indent, line) in enumerate(lines):
        if trigger is not None and indent <= trigger:
            trigger = None
        key = re.fullmatch(r'\s*(["\']?)(pull_request|pull_request_target)\1\s*:(.*)', line)
        if key:
            value = _uncomment(key.group(3))
            if key.group(1):
                trigger_state.unreadable = True
            elif not value:
                trigger = indent
            elif value.startswith('{') and value.endswith('}'):
                trigger_state.flow(value[1:-1])
            elif value not in ('null', '~'):
                # An anchor, an alias or any other value this scan does not read.
                trigger_state.unreadable = True
            continue
        if trigger is None:
            continue
        if re.match(r'\s*["\']', line):
            # A quoted key ("branches": ...) may be a filter the scan would miss.
            trigger_state.unreadable = True
            continue
        if re.match(r'\s*paths(-ignore)?:', line):
            trigger_state.paths = True
        match = re.fullmatch(r'\s*(branches(?:-ignore)?|types):\s*(.*)', line)
        if match:
            if match.group(2).startswith(('&', '*')):
                trigger_state.unreadable = True
                continue
            following = [] if match.group(2) else list(_take_deeper(lines[index + 1:], indent))
            trigger_state.set(match.group(1), _branch_list(match.group(2), following))
    return runs, trigger_state.why() if runs else None


def _take_deeper(lines, indent):
    for deeper, line in lines:
        if deeper <= indent:
            return
        yield line


def _compose_images(root):
    images = []
    for name in ('docker-compose.yml', 'docker-compose.yaml', 'compose.yml', 'compose.yaml'):
        images += re.findall(r'^[ \t]*image:[ \t]*["\']?([^\s"\']+)', _read(root / name), re.M)
    return images


# The test commands a CI step runs, scored by how surely they are the
# repository's test phase or script (3 surely, 2 likely). A step that skips
# the tests (-DskipTests, -x test), installs a test tool, or runs a narrower
# script (test:e2e) scores 0.
_SKIPS_TESTS = re.compile(r'-D(skipTests|maven\.test\.skip|skipUTs)(=true)?(?![=\w.])|(^|\s)-x\s+\S*test\b'
                          r'|--exclude-task[ =]\S*test\b|\b(pip3?|uv\s+pip|poetry|pipx)\s+(install|add)\b'
                          r'|\bpython3?\s+-m\s+pip\b|\b(npm|pnpm|yarn)\s+(i|ci|install|add)(?![\w-])')
# Maven and Gradle steps are read as words: the tool, then its goals or
# tasks (a Gradle task may carry its project path, :app:test). Whole words
# only, so test-compile, -Dtest=... and testClasses are not the test phase.
_BUILD_TOOLS = {
    'maven': (('mvn', 'mvnw', 'mvnw.cmd'), [(3, {'verify', 'test'}), (2, {'install', 'package'})]),
    'gradle': (('gradle', 'gradlew'), [(3, {'test', 'check'}), (2, {'build'})]),
}
_TEST_STEP = {
    'go': [(3, r'\bgo\s+test\b')],
    'node': [(3, r'\b(npm|pnpm|yarn)\s+(run\s+)?test(?![\w:-])|\bnpm\s+(t|it|cit|install-test|install-ci-test)(?![\w-])'),
             (2, r'\b(npm|pnpm|yarn)\s+(run\s+)?test:(unit|ci|coverage|run|all|node)(?![\w:-])'
                 r'|^\s*(npx\s+)?(vitest|jest|mocha)\b(?!\s+(bench|--ui|--watch))')],
    'python': [(3, r'\b(pytest|py\.test)\b|\bpython3?\s+-m\s+(pytest|unittest)\b|\b(tox|nox)\b')],
}
# Scoring bounds: the commands of one job and the text of each command read.
MAX_SCORED_COMMANDS = 256
MAX_SCORED_TEXT = 4096


def _build_tool_score(ecosystem, command):
    tools, goals = _BUILD_TOOLS[ecosystem]
    words = command.split()
    for index, word in enumerate(words):
        if word.rsplit('/', 1)[-1] in tools:
            later = {w.rsplit(':', 1)[-1] for w in words[index + 1:]}
            return max((score for score, names in goals if later & names), default=0)
    return 0


# The runtime of the pinned images, to compare with the CI toolchain.
IMAGE_RUNTIME = {'maven': ('java', 'JDK 25 (Maven 3.9)'), 'gradle': ('java', 'JDK 25'), 'node': ('node', 'Node.js 24')}


def _test_score(job, ecosystem):
    """How surely a job runs the ecosystem's tests: the best score of its
    steps (see _TEST_STEP), 0 when none does."""
    best = 0
    for run in job.get('commands', job['runs'])[:MAX_SCORED_COMMANDS]:
        # Each command of a step on its own: `npm ci && npm test` runs the
        # tests, `mvn -DskipTests package && docker build .` does not. Each
        # step is read up to MAX_SCORED_TEXT characters.
        for command in re.split(r'&&|\|\||;', run[:MAX_SCORED_TEXT]):
            if _SKIPS_TESTS.search(command):
                continue
            if ecosystem in _BUILD_TOOLS:
                best = max(best, _build_tool_score(ecosystem, command))
            for score, pattern in _TEST_STEP.get(ecosystem, []):
                if score > best and re.search(pattern, command):
                    best = score
    return best


def _choose_job(jobs, ecosystem, notes):
    """The pull request job to require, or None: the job whose steps most
    surely run the ecosystem's tests (first in workflow order on a tie), else
    the first whose name says test, build, ci or verify, else the first. A
    workflow that does not report on every pull request into main (a paths or
    branches filter) is chosen only when nothing else runs."""
    every = [j for j in jobs if not j['filtered']]
    filtered = [j for j in jobs if j['filtered']]
    for why in sorted({j['filtered'] for j in filtered}):
        notes.append('Workflow(s) %s do not report on every pull request into main (%s), so their checks are not '
                     'proposed as required%s.'
                     % (', '.join(sorted({_visible(j['workflow']) for j in filtered if j['filtered'] == why})), why,
                        '' if every else ': no other pull request job was found, check that the proposed check '
                        'reports on every pull request'))
    candidates = every or filtered
    scored = [(_test_score(job, ecosystem), -index, job) for index, job in enumerate(candidates)]
    best = max(scored, key=lambda s: s[:2], default=None)
    if best and best[0] > 0:
        return best[2]
    for word in ('test', 'build', 'ci', 'verify'):
        for job in candidates:
            if any(word in context.lower() for context in job['contexts']):
                return job
    return candidates[0] if candidates else None


PARITY_WARNING = (
    'WARNING: OS parity gap possible. The runner OS could not be determined as Linux. Please confirm OS parity. '
    'Keep native CI as a merge requirement. For the kind baseline, set verification.image to a compatible '
    'Linux image and verification.command to run the portable tests offline. Confirm they pass on the base branch.')


def _linux_runner(runner):
    return re.fullmatch(r'ubuntu-(?:latest|[0-9]{2}\.[0-9]{2})(?:-arm)?', runner, re.I)


def _matrix_choice(job, jobs):
    message = ('Cannot determine the checks for %s (%s): %s. '
               'Run init-manifest --check <context> with the exact name shown on a pull request. '
               'For quickstart, review the proposal and pass --project-manifest FILE.'
               % (job['id'], _visible(job['workflow']), job['unresolved']))
    if not all(_linux_runner(runner) for runner in job['runners'].values()):
        message += ' ' + PARITY_WARNING
    choices = []
    for candidate in jobs:
        if candidate['unresolved'] or candidate['filtered']:
            continue
        for context, runner in candidate['runners'].items():
            label = _visible(runner)[:128] if runner and '${{' not in runner else 'runner unknown'
            choices.append('%s (%s, %s)' % (context, _visible(candidate['workflow']), label))
    if choices:
        message += '\nChecks derived from pull request workflows:\n  ' + '\n  '.join(choices)
    return ValueError(message)


def _runner_notes(jobs, contexts, notes):
    # A job without a matrix keeps its single context even when its inline
    # strategy is flagged, so its runner is still evidence.
    matches = [(context, job, runner) for job in jobs if not job['unresolved'] or not job['hasMatrix']
               for context, runner in job['runners'].items() if context in contexts]
    if not matches:
        notes.append(PARITY_WARNING)
        return
    for context, job, runner in matches:
        if not _linux_runner(runner):
            label = _visible(runner)[:128] if runner and '${{' not in runner else 'runner unknown'
            notes.append('%s (%s, %s). %s' % (_visible(context), _visible(job['workflow']), label, PARITY_WARNING))


def _required_checks(found, ecosystem, notes):
    """The check contexts of the chosen CI job, and review notes that state
    what that job runs, so verification can be compared with it."""
    job = _choose_job(found['workflowJobs'], ecosystem, notes)
    if job is None:
        notes.append('No GitHub Actions job that runs on pull requests was found. merge.required names the check '
                     'context "test": add a pull_request CI job with that name (or pass --check) before installing.')
        return ['test'], None
    workflow = _visible(job['workflow'])
    if job['matrix'] == 'expanded' and len(job['contexts']) > 1:
        notes.append('The CI job %s (%s) is a matrix: it reports one check per combination, and every one is '
                     'required. Keep only those your branch rules require.' % (job['id'], workflow))
    elif job['unresolved']:
        notes.append('WARNING: the check names of the CI job %s (%s) cannot be derived exactly (%s), so '
                     'merge.required names its id "%s" as a placeholder. Replace it with the exact check names a '
                     'pull request shows, or pass --check.' % (job['id'], workflow, job['unresolved'], job['id']))
    if job['runs']:
        notes.append('Verification must run the tests of the required CI job. %s (%s) runs: %s. Compare '
                     'verification.command with it (same goal or script, no excluded tests), and run the other '
                     'checks it makes (lint, type check, build) as verification.analysis commands.'
                     % (job['id'], workflow, '; '.join('`%s`' % r for r in job['runs'])))
    runtime = IMAGE_RUNTIME.get(ecosystem)
    if runtime and runtime[0] in job['versions']:
        notes.append('CI sets up %s %s; the proposed image provides %s. Use an image with the CI version when '
                     'they differ in a way the tests notice.' % (runtime[0], job['versions'][runtime[0]], runtime[1]))
    return job['contexts'], job


def _check_job(jobs, check):
    """The scanned job an explicit --check context names, or None: a job
    that reports exactly that context first, then a job with that id, then a
    job calling a reusable workflow whose "<caller> / <called job>" context
    it is (the caller being the job's name, or its id). A caller match
    carries the named called job's own pullOverrides when that job is known:
    only its runner reports the check."""
    exact = next((j for j in jobs if check in j['contexts']), None)
    if exact is not None:
        return exact
    by_id = next((j for j in jobs if check == j['id']), None)
    if by_id is not None:
        return by_id
    if ' / ' not in check:
        # A plain context that no job reports names no reusable caller: an
        # unnamed caller's name (None) must not match it.
        return None
    # The caller's own context is its name (which may contain " / ") or,
    # without one, its id. A prefix whose remainder is a called context that
    # caller knows wins, effective names before ids; otherwise the longest
    # matching prefix keeps that caller's aggregate.
    callers = [j for j in jobs if j['uses']]
    keyings = ((lambda j: j['name'] or j['id']), (lambda j: j['id']))
    for key_of in keyings:
        for job in callers:
            key = key_of(job)
            if check.startswith(key + ' / ') and check[len(key) + 3:] in job.get('calledPullOverrides', {}):
                return dict(job, pullOverrides=job['calledPullOverrides'][check[len(key) + 3:]])
    for key_of in keyings:
        matching = [(len(key_of(j)), j) for j in callers if check.startswith(key_of(j) + ' / ')]
        if matching:
            return max(matching, key=lambda item: item[0])[1]
    return None


def _anonymous_pull_note(job, containers, notes):
    """A review note (issue #1376) when the required CI job's tests likely
    pull container images from Docker Hub anonymously: a verified module's
    tests start containers or use a framework's container services, and the
    job's workflow names no image-name override that covers them and runs no
    registry login. Each containers entry is (text, service identities,
    other pulls) for one module: a *_DEVSERVICES_IMAGE_NAME variable covers
    only the pulls of its own service (_DEVSERVICES_IDENTITY), so every
    module's service identities need a variable each, matched by identity
    rather than counted; a service of unknown identity (None) and the pulls
    no variable can reach (Testcontainers, a container image build) stay
    uncovered. It is advice only: the manifest is still proposed, and the
    merge controller's infrastructure retry still applies."""
    if not containers or job is None:
        return
    overrides = job['pullOverrides']
    if overrides is None:
        return
    provided = {}
    for variable in overrides:
        for pattern, identity in _DEVSERVICES_IDENTITY:
            if pattern.fullmatch(variable):
                provided[identity] = provided.get(identity, 0) + 1

    def covered(services, other):
        if other or None in services:
            return False
        return all(services.count(identity) <= provided.get(identity, 0) for identity in set(services))

    if all(covered(item[1], item[2]) for item in containers):
        return
    if overrides:
        missing = ('names only the per-service override%s %s, which do not cover every pull'
                   % ('s' if len(overrides) > 1 else '', ', '.join(sorted(overrides))))
    else:
        missing = 'names no image-name override'
    notes.append('WARNING: the required CI job %s (%s) runs tests that pull container images (%s), and the workflow '
                 '%s (a *_DEVSERVICES_IMAGE_NAME variable covers one service each; '
                 'TESTCONTAINERS_HUB_IMAGE_NAME_PREFIX covers them all) and has no registry login step '
                 '(docker/login-action or docker login), so it pulls from '
                 'Docker Hub anonymously. On a shared GitHub-hosted runner anonymous pulls can hit Docker Hub\'s '
                 'per-IP rate limit and fail the check with 429 Too Many Requests before the candidate\'s code '
                 'runs. Point the job at a mirror or log in: '
                 'docs/bring-your-own-repository.md#avoid-anonymous-docker-hub-pulls-in-required-ci'
                 % (_visible(job['id']), _visible(job['workflow']),
                    ', '.join(item[0] for item in containers), missing))


# ------------------------------------------------------------- ecosystems ---

def _datasource(module_root, pom_text):
    """(kind, database, framework) of a PostgreSQL datasource the module's
    tests need, or None. kind is 'jdbc' or 'reactive'."""
    quarkus = 'io.quarkus' in pom_text
    spring = 'spring-boot' in pom_text
    reactive = 'quarkus-reactive-pg-client' in pom_text
    jdbc = 'quarkus-jdbc-postgresql' in pom_text or (spring and 'org.postgresql' in pom_text)
    if not (reactive or jdbc) or not (quarkus or spring):
        return None
    resources = module_root / 'src' / 'main' / 'resources'
    props = _properties(_read(resources / 'application.properties'))
    database = None
    for key in ('quarkus.datasource.reactive.url', '%prod.quarkus.datasource.reactive.url',
                'quarkus.datasource.jdbc.url', '%prod.quarkus.datasource.jdbc.url', 'spring.datasource.url'):
        match = re.search(r'postgresql://[^/\s]+/([A-Za-z0-9_]+)', props.get(key, ''))
        if match:
            database = match.group(1)
            break
    if not quarkus:
        # Spring Boot has no Dev Services default: the tests use the default
        # profile's spring.datasource.url. A PostgreSQL driver alone (for
        # example only for an application-postgres profile, with H2 as the
        # default) needs no service, and pointing the default profile at one
        # breaks its schema initialization. application.properties takes
        # precedence over application.yml, whatever database it names.
        url = props.get('spring.datasource.url')
        if url is None:
            yaml = _read(resources / 'application.yml') or _read(resources / 'application.yaml')
            url = _spring_yaml_datasource_url(yaml)
        match = re.search(r'jdbc:postgresql://[^/\s]+/([A-Za-z0-9_]+)', url or '')
        if not match:
            return None
        database = match.group(1)
    return ('reactive' if reactive and not jdbc else 'jdbc', database, 'quarkus' if quarkus else 'spring')


def _yaml_paths(document):
    """(dotted key path, scalar value) of the `key: value` lines of a
    block-style YAML document, with nesting from indentation and flat dotted
    keys kept as written (spring.datasource.url: x and the nested form both
    give spring.datasource.url). Lists and flow collections are skipped."""
    stack, pairs = [], []
    for indent, line in _significant(document.splitlines()):
        match = re.fullmatch(r'([ ]*)([A-Za-z0-9_.\-]+)[ \t]*:(?:[ \t]+(.*))?', line)
        if not match:
            continue
        while stack and stack[-1][0] >= indent:
            stack.pop()
        path = '.'.join([k for _, k in stack] + [match.group(2)])
        value = match.group(3)
        if value is None or value.startswith('#'):
            stack.append((indent, match.group(2)))
        else:
            pairs.append((path, _scalar(value)))
    return pairs


def _spring_yaml_datasource_url(yaml):
    """spring.datasource.url of the default profile in an application.yml:
    the last value among documents without a profile condition
    (spring.config.activate.on-profile, or the legacy spring.profiles with a
    value; spring.profiles.active is not one), or None."""
    url = None
    for document in re.split(r'^---[^\n]*$', yaml, flags=re.M):
        pairs = _yaml_paths(document)
        if any(path in ('spring.config.activate.on-profile', 'spring.profiles') and value
               for path, value in pairs):
            continue
        for path, value in pairs:
            if path == 'spring.datasource.url':
                url = value
    return url


def _service_name(module, taken):
    base = re.sub(r'[^a-z0-9]', '', module.lower().rsplit('/', 1)[-1].rsplit('-', 1)[-1])[:12] or 'app'
    if not base[0].isalpha():
        base = ('s' + base)[:12]
    name, index = base + '-db', 2
    while name in taken:
        name, index = '%s%d-db' % (base[:11], index), index + 1
    return name


def _postgres(name, database, port):
    service = {'name': name, 'image': POSTGRES_IMAGE,
               'env': {'POSTGRES_USER': SERVICE_USER, 'POSTGRES_PASSWORD': SERVICE_PASSWORD,
                       'POSTGRES_DB': database, 'PGDATA': '/var/lib/postgresql/data/pgdata'},
               'user': 999, 'port': port, 'readySeconds': 120,
               'writablePaths': ['/var/lib/postgresql/data', '/var/run/postgresql', '/tmp'],
               'cpu': '500m', 'memory': '512Mi', 'ephemeralStorage': '512Mi'}
    if port != 5432:
        service['args'] = ['-p', str(port)]
    return service


# ------------------------------------------------- Docker-dependent tests ---
#
# The verifier has no container engine (Kata/gVisor, network none), while a
# hosted CI runner has Docker. A Maven module whose tests start containers
# would fail every verification run, so the proposal finds them in the
# repository files and handles each module explicitly (_docker_plan).

# Test sources read per module, and the bytes read for all modules.
MAX_TEST_FILES = 2000
MAX_TEST_BYTES = 16 * 1024 * 1024
MAX_TEST_DEPTH = 16
# Integration tests excluded by name in one module before the proposal skips
# the module's integration tests instead.
MAX_DOCKER_EXCLUSIONS = 8
TEST_SUFFIXES = ('.java', '.kt', '.groovy', '.scala')
# A test that starts a container itself.
_DOCKER_SOURCE = re.compile(r'\borg\.testcontainers\b|@Testcontainers\b|\bGenericContainer\b|'
                            r'\bDockerComposeContainer\b|\bComposeContainer\b|\bDockerClientFactory\b|'
                            r'spring\.docker\.compose\.skip\.in-tests\s*=\s*false')
# A test that skips itself without Docker: it is a gap, not a failure. The
# class-level forms are JUnit extensions that subclasses inherit, so they
# gate in any class (a gated abstract base gates its tests); a call to
# isDockerAvailable() gates only a test class, since a helper making the call
# may still start containers for the tests that use it.
_DOCKER_CLASS_GATE = re.compile(r'disabledWithoutDocker\s*=\s*true|@EnabledIfDockerAvailable\b|'
                                r'@DisabledIfDockerUnavailable\b')
_DOCKER_CALL_GATE = re.compile(r'\bisDockerAvailable\s*\(')
# Failsafe's and Surefire's default includes: the classes each plugin of a
# `mvn verify` runs when the POM selects nothing else. A name can match both
# (ITEMRepositoryTest): Surefire then runs it in the test phase.
_FAILSAFE_NAME = re.compile(r'(IT[A-Za-z0-9_]*|[A-Za-z0-9_]*IT|[A-Za-z0-9_]*ITCase)\Z')
_SUREFIRE_NAME = re.compile(r'(Test[A-Za-z0-9_]*|[A-Za-z0-9_]*Test|[A-Za-z0-9_]*Tests|[A-Za-z0-9_]*TestCase)\Z')
_IDENTIFIER = re.compile(r'[A-Za-z_][A-Za-z0-9_]*')
# Plugin configuration that changes the classes a plugin runs: -Dit.test
# would replace any of Failsafe's; for Surefire only an inclusion can add a
# class to its default names (excludes keep the default includes).
_SELECTION_TAGS = {'maven-failsafe-plugin': {'includes', 'excludes', 'includesFile', 'excludesFile', 'test'},
                   'maven-surefire-plugin': {'includes', 'includesFile', 'test'}}
_CLASS_NAME = re.compile(r'[A-Za-z_][A-Za-z0-9_]{0,127}\Z')
# Build plugins that run Docker when one of their goals is bound to the build.
_DOCKER_PLUGINS = {('io.fabric8', 'docker-maven-plugin'), ('com.spotify', 'docker-maven-plugin'),
                   ('com.spotify', 'dockerfile-maven-plugin'), ('com.dkanejs.maven.plugins', 'docker-compose-maven-plugin'),
                   ('io.brachu', 'docker-compose-maven-plugin')}
_QUARKUS_IMAGE_EXTENSIONS = ('quarkus-container-image-docker', 'quarkus-container-image-podman',
                             'quarkus-container-image-jib', 'quarkus-container-image-buildpack')
# The note's marker for a module that cannot run offline as proposed.
DOCKER_PLACEHOLDER = 'AI-SDLC-REVIEW-DOCKER'


def _children(element, name):
    child = element.find(name) if element is not None else None
    return list(child) if child is not None else []


def _text(element, name):
    child = element.find(name) if element is not None else None
    return (child.text or '').strip() if child is not None else ''


def _selects_tests(poms, artifact):
    """Whether any POM configures which classes the plugin artifact runs
    (_SELECTION_TAGS), in its build plugins or plugin management, in the
    main build or any profile, executions included."""
    for pom in poms:
        builds = [pom.find('build') if pom is not None else None]
        # Every profile counts, active by default or not: CI may activate one.
        builds += [profile.find('build') for profile in _children(pom, 'profiles')]
        plugins = []
        for build in builds:
            plugins += _children(build, 'plugins') + \
                _children(build.find('pluginManagement') if build is not None else None, 'plugins')
        for plugin in plugins:
            if _text(plugin, 'artifactId') == artifact and \
                    any(e.tag in _SELECTION_TAGS[artifact] for e in plugin.iter() if isinstance(e.tag, str)):
                return True
    return False


# Phases a `mvn verify` does not reach: an execution bound there (or to
# none) does not run.
_PHASES_AFTER_VERIFY = {'install', 'deploy', 'none'}


def _bound_goals(plugin):
    """The goals of the plugin's executions that a `mvn verify` may run: an
    execution with at least one goal, whose phase is not after verify. An
    execution without a phase runs at its goal's default phase, which this
    scan cannot know, so it counts."""
    goals = []
    for execution in _children(plugin, 'executions'):
        phase = _text(execution, 'phase')
        if phase in _PHASES_AFTER_VERIFY:
            continue
        goals += [g.text.strip() for g in _children(execution, 'goals') if g.text and g.text.strip()]
    return goals


def _pom_parts(pom):
    """(dependency coordinates, build plugins) a POM declares for every build:
    project/dependencies and project/build/plugins, not dependencyManagement,
    pluginManagement or profiles."""
    if pom is None:
        return [], []
    dependencies = [(_text(d, 'groupId'), _text(d, 'artifactId')) for d in _children(pom, 'dependencies')]
    return dependencies, _children(pom.find('build'), 'plugins')


def _inherits_from(pom, parent):
    """Whether pom names parent (the root POM) as its <parent>."""
    declared = pom.find('parent') if pom is not None else None
    return declared is not None and parent is not None and _text(declared, 'artifactId') != '' \
        and _text(declared, 'artifactId') == _text(parent, 'artifactId')


def _test_sources(module_root, budget):
    """({relative path: text} of the module's test sources, complete). The
    scan is bounded in depth, file count and bytes (budget is a one-item list
    of bytes left, shared by every module); complete is False when a bound
    stopped it. Links are not followed."""
    start = module_root / 'src' / 'test'
    found, stack, complete = {}, [(start, 0)], True
    if not start.is_dir() or not _direct(start):
        return found, True
    while stack:
        directory, depth = stack.pop()
        try:
            with os.scandir(directory) as scan:
                entries = sorted(scan, key=lambda e: e.name)
        except OSError:
            continue
        for entry in entries:
            if entry.is_symlink():
                continue
            if entry.is_dir():
                if depth < MAX_TEST_DEPTH:
                    stack.append((Path(entry.path), depth + 1))
                else:
                    complete = False
            elif entry.is_file() and entry.name.endswith(TEST_SUFFIXES):
                if len(found) >= MAX_TEST_FILES or budget[0] <= 0:
                    return found, False
                text = _read(Path(entry.path))
                budget[0] -= len(text)
                found[Path(entry.path).relative_to(module_root).as_posix()] = text
                try:
                    # _read keeps the first MAX_READ bytes: the rest is unread.
                    complete = complete and entry.stat(follow_symlinks=False).st_size <= MAX_READ
                except OSError:
                    complete = False
    return found, complete


def _stem(path):
    return path.rsplit('/', 1)[-1].rsplit('.', 1)[0]


def _docker_evidence(root, module, sources):
    """What makes the module's tests need Docker, from its POM (and the root
    POM it inherits from) and its test sources:

        {'dependency': [...], 'excludable': [class...], 'phase': [reason...],
         'unsafe': [reason...], 'gated': [class...]}

    excludable: Failsafe integration tests that start containers themselves
    and that no other test source names, so excluding them by name leaves
    every other test running. phase: Docker needed only by integration tests
    that cannot be singled out (skipping Failsafe avoids it). unsafe: Docker
    needed by unit tests, shared test code or a build plugin bound to the
    build, which no test selection avoids. gated: tests that skip themselves
    without Docker."""
    pom = _xml(_read(root / _prefix(module) / 'pom.xml'))
    parent = _xml(_read(root / 'pom.xml')) if module != '.' else None
    dependencies, plugins = _pom_parts(pom)
    if _inherits_from(pom, parent):
        inherited_dependencies, inherited_plugins = _pom_parts(parent)
        dependencies, plugins = dependencies + inherited_dependencies, plugins + inherited_plugins
    evidence = {'dependency': sorted({'%s:%s' % d for d in dependencies
                                      if d[0] == 'org.testcontainers' or 'testcontainers' in d[1]}),
                'excludable': [], 'phase': [], 'unsafe': [], 'gated': []}
    for plugin in plugins:
        coordinates = (_text(plugin, 'groupId') or 'org.apache.maven.plugins', _text(plugin, 'artifactId'))
        if coordinates in _DOCKER_PLUGINS and _bound_goals(plugin):
            evidence['unsafe'].append('the build plugin %s:%s has goals bound to the build (%s)'
                                      % (coordinates + (', '.join(_bound_goals(plugin)[:4]),)))
        if coordinates[1] == 'maven-failsafe-plugin' and \
                re.search(r'docker|testcontainers', ElementTree.tostring(plugin, encoding='unicode'), re.I):
            evidence['phase'].append('the Failsafe plugin configuration names Docker or Testcontainers')
    poms = [pom] + ([parent] if _inherits_from(pom, parent) else [])
    surefire_selects = _selects_tests(poms, 'maven-surefire-plugin')
    failsafe_selects = _selects_tests(poms, 'maven-failsafe-plugin')
    names = {path: _stem(path) for path in sources}
    stems = list(names.values())
    # Each file is tokenized once; a class's referrers are the other files
    # with its name as an identifier, so the scan is linear in the sources.
    users = {}
    for path, text in sources.items():
        for token in set(_IDENTIFIER.findall(text)):
            users.setdefault(token, []).append(path)
    pom_text = ElementTree.tostring(pom, encoding='unicode') if pom is not None else ''
    properties = _properties(_read(root / _prefix(module) / 'src' / 'main' / 'resources' / 'application.properties'))
    image_build = properties.get('quarkus.container-image.build', '').lower() == 'true' or \
        bool(re.search(r'<quarkus\.container-image\.build>\s*true\s*<', pom_text))
    if image_build and any(e in pom_text for e in _QUARKUS_IMAGE_EXTENSIONS):
        # The image is built in the package phase, before Failsafe, and the
        # Docker, Podman and Jib (without push) builders need an engine; a
        # push needs the network. -DskipITs does not stop it.
        evidence['unsafe'].append('the build makes a container image in the package phase '
                                  '(quarkus.container-image.build=true), which needs a container engine; '
                                  '-Dquarkus.container-image.build=false builds the jar instead, and '
                                  '@QuarkusIntegrationTest then tests the jar, not the image')

    def surefire_runs(path):
        # A concrete class that Surefire's selection may pick: a default
        # Surefire name, or any class when the POM selects Surefire's tests.
        return not _ABSTRACT.search(sources[path]) and (surefire_selects or bool(_SUREFIRE_NAME.fullmatch(names[path])))

    for path, text in sources.items():
        if not _DOCKER_SOURCE.search(text):
            continue
        name = names[path]
        if _DOCKER_CLASS_GATE.search(text) or (_DOCKER_CALL_GATE.search(text) and _TEST_ANNOTATION.search(text)):
            evidence['gated'].append(name)
            continue
        referrers = sorted({names[p] for p in users.get(name, []) if p != path})
        referring = [p for p in users.get(name, []) if p != path]
        integration = _FAILSAFE_NAME.fullmatch(name)
        if surefire_runs(path) or any(surefire_runs(p) or not _FAILSAFE_NAME.fullmatch(names[p]) for p in referring):
            evidence['unsafe'].append('%s starts containers %s' % (
                name, 'and is used by %s' % ', '.join(referrers[:4]) if referrers and not surefire_runs(path)
                else 'and runs as a unit test (Surefire)' + (', used by %s' % ', '.join(referrers[:4]) if referrers
                                                             else '')))
        elif integration and not referrers and stems.count(name) == 1 and _CLASS_NAME.fullmatch(name) \
                and not failsafe_selects:
            evidence['excludable'].append(name)
        elif integration or referrers:
            evidence['phase'].append('%s starts containers%s' % (
                name, ' and only integration tests use it (%s)' % ', '.join(referrers[:4]) if referrers
                else ' and the POM configures Failsafe\'s includes or excludes, which -Dit.test would replace'
                if failsafe_selects else ' and has a namesake in the module'))
        else:
            evidence['unsafe'].append('%s starts containers and Surefire or Failsafe may run it' % name)
    for key in ('excludable', 'gated'):
        evidence[key] = sorted(set(evidence[key]))
    if len(evidence['excludable']) > MAX_DOCKER_EXCLUSIONS:
        evidence['phase'].append('%d integration tests start containers' % len(evidence['excludable']))
        evidence['excludable'] = []
    return evidence


# Failsafe's default includes as -Dit.test patterns. An -Dit.test with only
# exclusions (!Name) makes Failsafe run every test class, unit tests
# included (measured on quarkus-super-heroes, #1303), so the includes are
# stated with the exclusions.
FAILSAFE_INCLUDES = 'IT*,*IT,*ITCase'


def _exclusion(classes):
    """The Failsafe switches that run every integration test but classes."""
    return '-Dit.test=%s,%s -Dfailsafe.failIfNoSpecifiedTests=false' % (FAILSAFE_INCLUDES,
                                                                        ','.join('!' + c for c in classes))


def _skip_its_note(shown, reasons):
    return ('WARNING: %s runs with -DskipITs, so verification runs none of its integration tests and CI runs them '
            'all: %s, and the offline verifier has no Docker. A candidate that breaks only an integration test then '
            'passes verification and fails CI. Exclude only the tests that need Docker '
            '(-Dit.test=IT*,*IT,*ITCase,!Name, if the POM selects no Failsafe includes), or give them a reviewed '
            'verification.services entry, if you can.' % (shown, '; '.join(_visible(r) for r in reasons[:4])))


def _docker_plan(root, modules, detected=None):
    """(plan, notes, sources) of the Maven modules:

        plan:    {module: ('exclude', [classes]) | ('skip-its', None) | ('placeholder', None)}
                 for the modules whose tests need Docker;
        notes:   {module: [review notes]}, one for each such module and for every gap;
        sources: {module: {path: text}}, the test sources read.

    detected, when a dict, gets {module: what} for every module whose tests
    use containers (any evidence: a Testcontainers dependency, tests that
    start containers, a container image build).

    Nothing changes silently: each command change has a WARNING note that
    names it."""
    plan, every, read, budget = {}, {}, {}, [MAX_TEST_BYTES]
    for module in modules:
        notes = every.setdefault(module, [])
        sources, complete = _test_sources(root / _prefix(module), budget)
        read[module] = sources
        evidence = _docker_evidence(root, module, sources)
        if detected is not None:
            what = []
            if evidence['dependency']:
                what.append('the Testcontainers dependencies ' +
                            ', '.join(_visible(d) for d in evidence['dependency'][:3]))
            if any(evidence[key] for key in ('excludable', 'phase', 'unsafe', 'gated')):
                what.append('tests that start containers')
            if what:
                detected[module] = '; '.join(what)
        shown = _visible(module)
        if not complete:
            notes.append('WARNING: %s has more test sources than init-manifest reads (%d files per module, %d MiB in '
                         'all, %d KiB per file, %d directory levels), so tests that need Docker may be missed. Check the integration tests the required CI '
                         'check runs before installing.' % (shown, MAX_TEST_FILES, MAX_TEST_BYTES // (1024 * 1024), MAX_READ // 1024,
                            MAX_TEST_DEPTH))
        if evidence['gated']:
            notes.append('%s has tests that skip themselves without Docker (%s): CI, which has Docker, runs them, and '
                         'verification skips them. Check the skipped tests in the first JUnit report; where a test '
                         'only needs a database, configure a reviewed verification.services entry instead, and accept '
                         'the rest as a known gap.' % (shown, ', '.join(_visible(c) for c in evidence['gated'][:8])))
        if evidence['unsafe']:
            plan[module] = ('placeholder', None)
            notes.append('WARNING: %s needs Docker, which the offline verifier does not have: %s. No test selection '
                         'avoids it, so verification.command does not build this module: it prints %s and fails '
                         'until you edit it. Choose one: give those tests a reviewed verification.services entry and '
                         'configure them to use it; exclude them with -Dtest=!Name (unit tests) or '
                         '-Dit.test=IT*,*IT,*ITCase,!Name (integration tests: an -Dit.test with only exclusions runs '
                         'every class); skip a Docker build plugin with its own switch; or leave the module '
                         'out (--module). CI still runs what you exclude.'
                         % (shown, '; '.join(_visible(r) for r in evidence['unsafe'][:4]), DOCKER_PLACEHOLDER))
        elif evidence['phase']:
            plan[module] = ('skip-its', None)
            notes.append(_skip_its_note(shown, evidence['phase']))
        elif evidence['excludable']:
            plan[module] = ('exclude', evidence['excludable'])
            notes.append('WARNING: %s excludes the integration tests %s (-Dit.test), because they start containers and '
                         'the offline verifier has no Docker. CI still runs them, so a candidate that breaks only '
                         'those tests passes verification and fails CI. Give them a reviewed verification.services '
                         'entry instead if you can.' % (shown, ', '.join(evidence['excludable'])))
        elif evidence['dependency'] and not evidence['gated']:
            notes.append('WARNING: %s depends on %s, but no test source that starts a container was found. If a test '
                         'starts one through shared code or a library, it fails offline: run the command locally '
                         '(docs/bring-your-own-repository.md#4-check-it-locally-before-installing) before installing.'
                         % (shown, ', '.join(_visible(d) for d in evidence['dependency'][:4])))
    return plan, every, read


# The runner's bound on the cases of one JUnit report
# (repositorytests.MaxTests in runtime/k8s/internal/repositorytests/decide.go,
# raised from 512 by #1868).
MAX_REPORT_CASES = 8192
# The share of that bound from which the proposal notes the count.
NEAR_REPORT_CASES = MAX_REPORT_CASES * 3 // 4
_TEST_ANNOTATION = re.compile(r'@(Test|ParameterizedTest|RepeatedTest|TestFactory|TestTemplate)\b')
_EXTENDS = re.compile(r'\bclass\s+[A-Za-z_][A-Za-z0-9_]*\s*(?:<[^>{]{0,200}>)?\s+extends\s+([A-Za-z_][A-Za-z0-9_]*)')
_ABSTRACT = re.compile(r'\babstract\s+class\b')


def _test_cases(sources):
    """A lower bound on the JUnit cases the test sources report: one per test
    annotation (JUnit 4 and 5, TestNG's @Test) in each concrete class, plus
    the annotated methods a test class inherits from a test class of the
    same module (one level, as UIResourceIT extends UIResourceTests).
    Parameterized, repeated and dynamic tests report more cases than this."""
    own = {}
    for path, text in sources.items():
        own[_stem(path)] = own.get(_stem(path), 0) + len(_TEST_ANNOTATION.findall(text))
    total = 0
    for path, text in sources.items():
        if _ABSTRACT.search(text):
            continue
        total += len(_TEST_ANNOTATION.findall(text))
        base = _EXTENDS.search(text)
        if base and base.group(1) != _stem(path):
            total += own.get(base.group(1), 0)
    return total


def _planned_cases(sources, planned):
    """_test_cases of the sources a module's Docker plan entry still runs:
    without the integration tests it skips (Failsafe names that are not also
    Surefire names) or the classes it excludes."""
    action, classes = planned or (None, None)
    if action == 'skip-its':
        sources = {p: t for p, t in sources.items()
                   if not _FAILSAFE_NAME.fullmatch(_stem(p)) or _SUREFIRE_NAME.fullmatch(_stem(p))}
    elif action == 'exclude':
        sources = {p: t for p, t in sources.items() if _stem(p) not in classes}
    return _test_cases(sources)


# pytest's default discovery: test_*.py and *_test.py files, and in them the
# functions and methods whose name starts with "test" (#1868).
_PYTEST_FILE = re.compile(r'(^|/)(test_[^/]*|[^/]*_test)\.py$')
_PYTEST_FUNCTION = re.compile(r'^[ \t]*(?:async[ \t]+)?def[ \t]+test\w*[ \t]*\(', re.M)


def _python_test_cases(root, files):
    """A static estimate of the test functions pytest's default discovery
    finds: one per "def test..." (or "async def test...") in a test_*.py or
    *_test.py file. It is not a bound either way: a parametrized test reports
    one case per parameter set (context-peer counts about 620 statically and
    reports about 880), a helper named test... that is not collected is
    counted, files deeper than MAX_DEPTH directories are not seen, and each
    file is read only up to MAX_READ bytes."""
    return sum(len(_PYTEST_FUNCTION.findall(_read(root / f))) for f in files if _PYTEST_FILE.search(f))


# How the static count is limited, stated in each note on it.
_PYTEST_COUNT_LIMITS = ('a static count of "def test" (parametrized tests report one case per parameter set, so a run '
                        'reports more; files over %d KiB or more than %d directories deep are not fully counted)'
                        % (MAX_READ // 1024, MAX_DEPTH))


def _python_case_notes(cases, notes):
    """Review notes on the report's case bound for a pytest proposal, which
    writes a JUnit report: the count when the static count finds any test
    function, a WARNING above the bound (#1868 item 2)."""
    if cases > MAX_REPORT_CASES:
        notes.append('WARNING: the test files define about %d test functions by %s, more than the %d cases the '
                     'verifier reads from one JUnit report. A report over that bound is refused, and then no '
                     'verification can decide: count the cases with "pytest --collect-only -q" and narrow '
                     'verification.command if it is over.' % (cases, _PYTEST_COUNT_LIMITS, MAX_REPORT_CASES))
    elif cases:
        notes.append('The test files define about %d test functions by %s; the verifier reads at most %d cases from '
                     'one JUnit report. %sCount them with "pytest --collect-only -q".'
                     % (cases, _PYTEST_COUNT_LIMITS, MAX_REPORT_CASES,
                        'That is close to the bound. ' if cases > NEAR_REPORT_CASES else ''))


def _case_notes(cases, modules, notes):
    """Review notes on the report's case bound for a lower bound of cases."""
    if cases > MAX_REPORT_CASES:
        notes.append('WARNING: the verified modules have at least %d test cases by a static count of test annotations '
                     '(integration tests the proposal skips or excludes are not counted), more than the %d cases the '
                     'verifier reads from one JUnit report. A report over that bound is refused, and then no '
                     'verification can decide: count the cases of a local run, and verify fewer modules (--module), '
                     'one installation per group, if it is over.' % (cases, MAX_REPORT_CASES))
    elif cases > NEAR_REPORT_CASES:
        notes.append('The verified modules (%s) have at least %d test cases (a static count; parameterized and '
                     'dynamic tests add more), close to the %d cases the verifier reads from one JUnit report. Count '
                     'the cases of the first local run; above the bound, verify fewer modules (--module).'
                     % (', '.join(_visible(m) for m in modules), cases, MAX_REPORT_CASES))


def _docker_arms(plan):
    """The case arms that set a module's extra Maven switches (x), or skip a
    placeholder module with a failure."""
    arms = []
    for module, (action, classes) in plan.items():
        if action == 'exclude':
            arms.append("%s) x='%s';;" % (module, _exclusion(classes)))
        elif action == 'skip-its':
            arms.append('%s) x=-DskipITs;;' % module)
        else:
            arms.append("%s) echo '%s: %s needs Docker; edit verification.command' >&2; s=1; continue;;"
                        % (module, DOCKER_PLACEHOLDER, module))
    return ' '.join(arms)


def _jvm_script(ecosystem, root, modules, reports, plan=None):
    """One sh -c script that runs every module's tests (Maven: one
    `mvn -f <module>/pom.xml verify` each, since a reactor selection is refused
    with a dependency cache; Gradle: one wrapper run of the selected test
    tasks), fails when any module fails, and merges the JUnit reports of every
    directory in reports into one file.

    Maven runs `verify`, not `test`, so Failsafe's integration tests run as a
    typical required CI check (`mvn verify`) runs them, and their reports are
    merged next to Surefire's: the decision rules then see them too.

    plan (_docker_plan) gives the modules whose tests need Docker their own
    switches, or a placeholder that fails; without one the script is
    unchanged. Globbing is off while the switches are expanded unquoted."""
    listed = ' '.join(modules)
    plan = {m: plan[m] for m in modules if plan and m in plan}
    if ecosystem == 'maven' and plan:
        run = ('s=0; set -f; for m in $M; do x=; case $m in %s esac; mvn -B -o -C -Dmaven.repo.local=/tmp/m2 '
               '-Dmaven.repo.local.tail=%s -f "$m/pom.xml" verify $x || s=1; done; set +f'
               % (_docker_arms(plan), DEPENDENCY_CACHE))
    elif ecosystem == 'maven':
        run = ('s=0; for m in $M; do mvn -B -o -C -Dmaven.repo.local=/tmp/m2 -Dmaven.repo.local.tail=%s '
               '-f "$m/pom.xml" verify || s=1; done' % DEPENDENCY_CACHE)
    else:
        tasks = ' '.join(':test' if m == '.' else ':' + m.replace('/', ':') + ':test' for m in modules)
        run = 's=0; sh ./gradlew --offline --no-daemon %s || s=1' % tasks
    files = ' '.join('"$m"/%s/TEST-*.xml' % report for report in reports)
    merge = ("{ echo '<testsuites>'; for m in $M; do for f in %s; do [ -f \"$f\" ] && "
             "sed -e '1{/^<?xml/d}' -- \"$f\"; done; done; echo '</testsuites>'; } > %s" % (files, JUNIT_REPORT))
    return "M='%s'; %s; %s; exit $s" % (listed, run, merge)


def _reports(ecosystem):
    """The JUnit report directories, relative to a module, that the script
    merges: Surefire's and Failsafe's for Maven, the test task's for Gradle."""
    return ['target/surefire-reports', 'target/failsafe-reports'] if ecosystem == 'maven' else ['build/test-results/test']


def _fit_modules(ecosystem, root, modules, notes, plan=None):
    """The leading modules whose script fits one command argument."""
    reports = _reports(ecosystem)
    kept = list(modules)
    while len(kept) > 1 and len(_jvm_script(ecosystem, root, kept, reports, plan).encode()) > MAX_COMMAND_ARG:
        kept.pop()
    if len(kept) < len(modules):
        notes.append('Only %d of %d modules fit one verification command; pass --module to choose.'
                     % (len(kept), len(modules)))
    return kept


def _jvm(ecosystem, root, modules, notes, containers=None):
    """verification, publication and testGlobs of a Maven or Gradle
    repository. containers, when a list, receives ('<module> (<what>)',
    service identities, other pulls) for each verified module whose tests
    pull container images in CI: the Docker scan's findings, a framework's
    container services (Quarkus Dev Services) and the service backends the
    proposal declares no service for. The identities (None when unknown) let
    the anonymous-pull note match the per-service image variables that cover
    them; the other pulls no such variable can reach."""
    detected = {}
    if ecosystem == 'maven':
        plan, docker_notes, sources = _docker_plan(root, modules, detected)
    else:
        budget = [MAX_TEST_BYTES]
        plan, docker_notes, sources = {}, {}, {m: _test_sources(root / _prefix(m), budget)[0] for m in modules}
    modules = _fit_modules(ecosystem, root, modules, notes, plan)
    # One module can still overflow the command argument with a long
    # exclusion list: skip those modules' integration tests instead, longest
    # list first, each with its own WARNING.
    while len(_jvm_script(ecosystem, root, modules, _reports(ecosystem), plan).encode()) > MAX_COMMAND_ARG:
        excluding = [m for m in modules if plan.get(m, (None,))[0] == 'exclude']
        if not excluding:
            break
        module = max(excluding, key=lambda m: len(_exclusion(plan[m][1])))
        classes, shown = plan[module][1], _visible(module)
        plan[module] = ('skip-its', None)
        docker_notes[module] = [n for n in docker_notes[module] if not n.startswith('WARNING: %s excludes ' % shown)]
        docker_notes[module].append(_skip_its_note(shown, ['excluding %s does not fit the %d-byte command'
                                                           % (', '.join(classes), MAX_COMMAND_ARG)]))
    env, services, taken = {}, [], set()
    reports = _reports(ecosystem)
    harness = list(HARNESS[ecosystem])
    quarkus = False
    verified = []
    marks = {}
    quarkus_modules = set()
    for module in modules:
        verified.append(module)
        build = 'pom.xml' if ecosystem == 'maven' else ('build.gradle.kts' if (root / _prefix(module) / 'build.gradle.kts').is_file() else 'build.gradle')
        text = _read(root / _prefix(module) / build)
        if 'io.quarkus' in text:
            quarkus = True
            quarkus_modules.add(module)
            if 'quarkus-opentelemetry' in text:
                env['QUARKUS_OTEL_SDK_DISABLED'] = 'true'
        for marker, what in (('quarkus-jdbc-mysql', 'MySQL'), ('quarkus-jdbc-mariadb', 'MariaDB'),
                             ('mongodb', 'MongoDB'), ('kafka', 'Kafka')):
            if marker in text:
                notes.append('%s uses %s: the offline verifier has no container engine and the proposal declares no '
                             'service for it. Add a reviewed verification.services entry (pinned image, throwaway '
                             'credentials) or exclude those tests.' % (module, what))
                marks.setdefault(module, []).append('a %s service' % what)
        # Maven modules get the detailed Docker plan (_docker_plan) instead.
        docker = [what for marker, what in (('testcontainers', 'Testcontainers'),
                                            ('spring-boot-docker-compose', 'Spring Boot Docker Compose'))
                  if marker in text and (ecosystem == 'gradle' or marker != 'testcontainers')]
        if docker:
            notes.append('%s uses %s: the offline verifier has no container engine, so tests that start containers '
                         'fail, or are skipped when they are disabled without Docker (disabledWithoutDocker, '
                         'assumeTrue on Docker). A hosted CI runner has Docker and runs them, so verification then '
                         'runs fewer tests than CI. Check the skipped tests in the first JUnit report; where a test '
                         'can use a reviewed verification.services entry instead, configure it, and accept the rest '
                         'as a known gap.' % (module, ' and '.join(docker)))
            marks.setdefault(module, []).append(' and '.join(docker))
        source = _datasource(root / _prefix(module), text)
        if source is not None and source[2] == 'quarkus':
            marks.setdefault(module, []).append('Quarkus Dev Services')
        if source is None and 'io.quarkus' not in text and 'spring-boot' in text and 'postgresql' in text:
            embedded = [what for marker, what in (('h2database', 'H2'), ('hsqldb', 'HSQLDB')) if marker in text]
            notes.append('%s has a PostgreSQL driver, but its default profile sets no PostgreSQL datasource URL%s, so '
                         'no PostgreSQL service is proposed: the tests use the default profile. If the required CI '
                         'check runs them against PostgreSQL (a profile or SPRING_DATASOURCE_URL), add a reviewed '
                         'verification.services entry and the same settings in verification.env.'
                         % (module, ' (%s is on the classpath)' % ' and '.join(embedded) if embedded else ''))
        if source is None:
            continue
        if len(services) == MAX_SERVICES:
            notes.append('%s also needs PostgreSQL, but a manifest declares at most %d services: verify fewer modules '
                         '(--module) or share one database.' % (module, MAX_SERVICES))
            continue
        kind, database, framework = source
        name = _service_name(module, taken)
        port = 5432 + len(services)
        database = database or re.sub(r'[^a-z0-9_]', '_', name[:-3]) + '_test'
        if framework == 'quarkus':
            wanted = {'QUARKUS_DEVSERVICES_ENABLED': 'false', 'QUARKUS_DATASOURCE_USERNAME': SERVICE_USER,
                      'QUARKUS_DATASOURCE_PASSWORD': SERVICE_PASSWORD}
            if kind == 'jdbc':
                wanted['QUARKUS_DATASOURCE_JDBC_URL'] = 'jdbc:postgresql://localhost:%d/%s' % (port, database)
            else:
                wanted['QUARKUS_DATASOURCE_REACTIVE_URL'] = 'postgresql://localhost:%d/%s' % (port, database)
        else:
            wanted = {'SPRING_DATASOURCE_URL': 'jdbc:postgresql://localhost:%d/%s' % (port, database),
                      'SPRING_DATASOURCE_USERNAME': SERVICE_USER, 'SPRING_DATASOURCE_PASSWORD': SERVICE_PASSWORD}
        clash = sorted(k for k, v in wanted.items() if env.get(k, v) != v)
        if clash:
            # One environment serves every module: a second datasource on the
            # same variable would point this module at another module's
            # database, so the module is left out instead.
            verified.pop()
            notes.append('%s is not verified: it needs its own %s, which another verified module already sets. '
                         'Verify it separately (--module %s) in another installation, or give it a per-module '
                         'setting.' % (module, ', '.join(clash), module))
            continue
        env.update(wanted)
        taken.add(name)
        services.append(_postgres(name, database, port))
        notes.append('%s: PostgreSQL sidecar %s on localhost:%d (database %s, generated throwaway credentials in '
                     'verification.env and the service env) replaces %s. Check the database name and that the schema '
                     'is created at startup.' % (module, name, port, database,
                                                 'Dev Services' if framework == 'quarkus' else 'the datasource'))
    modules = verified
    if containers is not None:
        for module in modules:
            found = ([detected[module]] if module in detected else []) + marks.get(module, [])
            if found:
                # Only Quarkus Dev Services pulls have a per-service image
                # variable; a service of another framework has no known
                # identity, so no such variable covers it.
                identities = [_SERVICE_IDENTITY.get(item) if module in quarkus_modules else None
                              for item in found if item in _SERVICE_IDENTITY or item.endswith(' service')]
                containers.append(('%s (%s)' % (_visible(module), '; '.join(found)),
                                   identities, len(found) - len(identities)))
    for module in modules:
        notes.extend(docker_notes.get(module, []))
    _case_notes(sum(_planned_cases(sources[m], plan.get(m)) for m in modules), modules, notes)
    if quarkus:
        harness.append('**/src/main/resources/import.sql')
    script = _jvm_script(ecosystem, root, modules, reports, plan)
    if ecosystem == 'maven':
        notes.append('Verification runs `mvn verify` for each module, so Failsafe integration tests run with the unit '
                     'tests, offline and against the declared services only, and both report directories are merged. '
                     'Make it run the same tests as the required CI check: if that check runs another goal or '
                     'excludes integration tests, edit verification.command to match.')
    notes.append('verification.memory is 3Gi, measured for two Quarkus modules with integration and browser tests '
                 '(2.09 GB anonymous peak). Size it from a local run by its anonymous memory, not memory.peak, which '
                 'counts the page cache up to the limit; raise it above about 80% use or after a '
                 'verification-out-of-memory stop (docs/bring-your-own-repository.md#memory).')
    if ecosystem == 'gradle':
        if not (root / 'gradlew').is_file():
            notes.append('No Gradle wrapper (gradlew) was found: the command needs one, or a toolchain image with '
                         'Gradle; edit verification.command.')
        notes.append('Gradle runs offline: the Gradle distribution and every dependency must already be in the '
                     'toolchain image (for example a GRADLE_USER_HOME baked into it, set in verification.env). '
                     'The pinned eclipse-temurin image has only the JDK. The dependency cache supports Maven and npm.')
    verification = {'image': IMAGES[ecosystem], 'command': ['sh', '-c', script], 'timeoutSeconds': 600,
                    'cpu': '2', 'memory': '3Gi', 'ephemeralStorage': '2Gi', 'network': 'none',
                    'result': {'exitCode': True, 'junitPath': JUNIT_REPORT}, 'repeat': 1,
                    'testGlobs': [_prefix(m) + 'src/test/**' for m in modules],
                    'harnessGlobs': harness}
    if env:
        verification['env'] = env
    if ecosystem == 'maven':
        verification['dependencies'] = {'cachePath': DEPENDENCY_CACHE,
                                        'keyGlobs': ['**/pom.xml', '.mvn/**', 'mvnw', 'mvnw.cmd']}
        notes.append('Maven runs offline from the sealed dependency cache at /deps: fill it with the dependency '
                     'proxy or repository manager (docs/operations/dependency-cache.md), or enable '
                     '--dependency-cache-auto. Each module runs as "mvn -f <module>/pom.xml" because a reactor '
                     'selection (-pl) is refused with a dependency cache.')
    if services:
        verification['services'] = services
    allow = []
    for module in modules:
        for language in ('java', 'kotlin', 'scala', 'groovy'):
            for kind in ('main', 'test'):
                if (root / _prefix(module) / 'src' / kind / language).is_dir():
                    allow.append(_prefix(module) + 'src/%s/%s/**' % (kind, language))
    if not allow:
        allow = [_prefix(m) + 'src/main/java/**' for m in modules] + [_prefix(m) + 'src/test/java/**' for m in modules]
    return verification, {'allow': allow}


def _go(root, notes):
    env = {'GOTOOLCHAIN': 'local'}
    if (root / 'go.work').is_file():
        # Workspace mode refuses -mod=mod; it resolves modules from go.work.
        notes.append('go.work puts Go in workspace mode: GOFLAGS is left unset; check that every workspace module '
                     'resolves offline.')
    else:
        env['GOFLAGS'] = '-mod=vendor' if (root / 'vendor' / 'modules.txt').is_file() else '-mod=mod'
    if env.get('GOFLAGS') == '-mod=mod' and re.search(r'^require\b', _read(root / 'go.mod'), re.M):
        notes.append('go.mod requires external modules but there is no vendor directory: tests run offline, so '
                     'vendor them (go mod vendor) or use a toolchain image with a populated module cache.')
    verification = {'image': IMAGES['go'], 'command': ['go', 'test', './...'], 'timeoutSeconds': 120, 'cpu': '500m',
                    'memory': '512Mi', 'ephemeralStorage': '1Gi', 'network': 'none', 'result': {'exitCode': True},
                    'repeat': 2, 'testGlobs': list(TEST_GLOBS['go']), 'harnessGlobs': list(HARNESS['go']),
                    'env': env, 'analysis': {'commands': [['go', 'vet', './...']], 'timeoutSeconds': 120}}
    notes.append('Go test output is not JUnit, so decisions are weak (the reviewer judges them); a JUnit converter in '
                 'the toolchain image would make them strong.')
    return verification, {'allow': ['**/*.go'], 'deny': ['vendor/**']}


def _node(root, notes):
    manager = _node_manager(root)
    try:
        package = json.loads(_read(root / 'package.json') or '{}')
    except json.JSONDecodeError:
        package = {}
    scripts = package.get('scripts') if isinstance(package, dict) else None
    test = scripts.get('test') if isinstance(scripts, dict) else None
    if not isinstance(test, str) or 'no test specified' in test:
        notes.append('package.json has no usable "test" script; add one or edit verification.command.')
    if isinstance(package, dict) and package.get('workspaces'):
        notes.append('package.json declares workspaces: check that the root "test" script runs every workspace.')
    verification = {'image': IMAGES['node'], 'timeoutSeconds': 300, 'cpu': '1', 'memory': '1Gi',
                    'ephemeralStorage': '2Gi', 'network': 'none', 'result': {'exitCode': True}, 'repeat': 2,
                    'testGlobs': list(TEST_GLOBS['node']), 'harnessGlobs': list(HARNESS['node'])}
    junit = _node_junit(test if isinstance(test, str) else '') if manager == 'npm' else None
    if manager == 'npm':
        missing = _lockfile_without_integrity(root)
        if missing is None:
            cache = '/tmp/npm-cache'
            install = 'mkdir -p %s && cp -R %s/. %s/ && npm ci --offline --ignore-scripts --cache %s' % (
                cache, DEPENDENCY_CACHE, cache, cache)
            notes.append('package-lock.json could not be inspected (larger than %d MiB, not JSON, or a lockfile '
                         'version without a "packages" map), so the command installs from a pod-local copy of /deps '
                         'in /tmp, which works whether or not npm needs to write the cache index. If every package '
                         'has "resolved" and "integrity", installing straight from /deps (npm ci --offline '
                         '--ignore-scripts --cache /deps) saves the copy.' % (MAX_LOCKFILE // (1024 * 1024)))
        elif missing:
            # npm records in the cache index every package it resolves from a
            # cached packument; a read-only cache makes that a miss
            # (ENOTCACHED). A pod-local copy keeps the sealed cache read-only.
            cache = '/tmp/npm-cache'
            install = 'mkdir -p %s && cp -R %s/. %s/ && npm ci --offline --ignore-scripts --cache %s' % (
                cache, DEPENDENCY_CACHE, cache, cache)
            notes.append('package-lock.json has %d package(s) without "resolved" and "integrity" (for example %s). npm '
                         'resolves them from cached registry metadata and writes the cache index while doing so, '
                         'which a read-only cache refuses (ENOTCACHED), so the command installs from a pod-local copy '
                         'of /deps in /tmp (it counts against verification.ephemeralStorage). A lockfile with both '
                         'fields for every package installs straight from /deps.' % (len(missing), _visible(missing[0])))
        else:
            install = 'npm ci --offline --ignore-scripts --cache %s' % DEPENDENCY_CACHE
        verification['command'] = ['sh', '-c', '%s && npm test%s' % (install, junit[0] if junit else '')]
        verification['dependencies'] = {'cachePath': DEPENDENCY_CACHE,
                                        'keyGlobs': ['package.json', 'package-lock.json', 'npm-shrinkwrap.json', '.npmrc']}
        notes.append('npm installs offline from the sealed cache at /deps (npm ci --offline --ignore-scripts). '
                     'The automated cache refresh covers Maven only: fill the npm cache on the base revision with '
                     '`npm ci --ignore-scripts --cache <cache>` in verification.image (the same platform, so the '
                     'same optional native packages), and seal it, as in docs/operations/dependency-cache.md, before '
                     'the first verification.')
    else:
        verification['command'] = ['sh', '-c', '%s install --offline --frozen-lockfile --ignore-scripts && %s test'
                                   % (manager, manager)]
        notes.append('%s is not in the pinned Node.js image and has no dependency cache support: use a toolchain image '
                     'that provides %s and its offline store, or the command fails on the base revision.'
                     % (manager, manager))
    if junit:
        verification['result']['junitPath'] = JUNIT_REPORT
        notes.append(junit[1])
    else:
        notes.append('No JUnit report is configured, so decisions are weak; configure a JUnit reporter (for example '
                     'Vitest\'s built-in junit reporter, or jest-junit) writing one file and set '
                     'verification.result.junitPath.')
    allow = [d + '/**' for d in NODE_SOURCE_DIRS if (root / d).is_dir()] or list(NODE_SOURCE_FALLBACK)
    return verification, {'allow': allow}


def _node_junit(test):
    """(arguments appended to `npm test`, review note) that make the test
    script's runner write JUnit to JUNIT_REPORT, or None. Only a script that
    is Vitest itself is extended (its junit reporter is built in); other
    runners need a reporter package the project chooses."""
    words = test.split()
    # Any shell operator or expansion, spaced or not (`vitest run&&echo`),
    # would send the added arguments to another program.
    if re.search(r'[;&|<>`$()#\\\n]', test):
        return None
    if words[:1] == ['vitest'] and not set(words) & {'--ui', '--watch', 'bench'}:
        run = '' if 'run' in words[1:2] or '--run' in words else ' --run'
        return (' --%s --reporter=default --reporter=junit --outputFile.junit=%s' % (run, JUNIT_REPORT),
                'The test script runs Vitest, so the command adds its built-in junit reporter (with the default '
                'console reporter) writing %s, and decisions are strong (per test).' % JUNIT_REPORT)
    return None


def _lockfile_without_integrity(root):
    """Registry packages of package-lock.json (v2/v3) that lack a resolved URL
    or an integrity hash, in lockfile order; [] when there is no lockfile or
    every package has both; None when the lockfile was not inspected (over
    MAX_LOCKFILE bytes, unreadable, not JSON, or a format without a
    `packages` map), so the caller cannot rely on a direct install."""
    path = root / 'package-lock.json'
    try:
        if not _direct(path) or not path.is_file():
            return []
        with path.open('rb') as stream:
            raw = stream.read(MAX_LOCKFILE + 1)
    except OSError:
        return None
    if len(raw) > MAX_LOCKFILE:
        return None
    try:
        lock = json.loads(raw.decode('utf-8'))
    except (UnicodeError, json.JSONDecodeError, RecursionError):
        return None
    if not isinstance(lock, dict):
        return None
    packages = lock.get('packages')
    if packages is None and lock.get('lockfileVersion') in (2, 3):
        return []
    if not isinstance(packages, dict):
        return None
    return [name.rsplit('node_modules/', 1)[-1] for name, entry in packages.items()
            if name and isinstance(entry, dict) and not entry.get('link') and not entry.get('inBundle')
            and 'node_modules/' in name and not (entry.get('resolved') and entry.get('integrity'))]


def _package_path(root, directory):
    """Whether every directory from the root down to directory is a package."""
    parts = directory.split('/')
    return all((root / '/'.join(parts[:i + 1]) / '__init__.py').is_file() for i in range(len(parts)))


# The pytest command: isolated (-I keeps a root pytest.py and PYTHON* variables
# out), no cache directory in the checkout, and one JUnit report (#1867).
PYTEST_COMMAND = ['python3', '-I', '-B', '-m', 'pytest', '-p', 'no:cacheprovider', '--junitxml=' + JUNIT_REPORT]


def _uses_pytest(root, text):
    return 'pytest' in text or any((root / n).is_file() for n in ('conftest.py', 'pytest.ini'))


def _python(root, notes):
    text = ' '.join(_read(root / n) for n in ('pyproject.toml', 'setup.cfg', 'requirements.txt', 'tox.ini'))
    pytest = _uses_pytest(root, text)
    if re.search(r'^[ \t]*(dependencies|install_requires)[ \t]*=', text, re.M) or _read(root / 'requirements.txt').strip():
        notes.append('The project declares dependencies: tests run offline, so they must be in the toolchain image.')
    verification = {'image': IMAGES['python'],
                    'command': ['python3', '-I', '-B', '-m', 'unittest', 'discover', '-s', '.', '-t', '.', '-p', 'test_*.py'],
                    'timeoutSeconds': 120, 'cpu': '500m', 'memory': '512Mi', 'ephemeralStorage': '1Gi',
                    'network': 'none', 'result': {'exitCode': True}, 'repeat': 2,
                    'testGlobs': list(TEST_GLOBS['python']), 'harnessGlobs': list(HARNESS['python'])}
    files = _walk(root)
    if pytest:
        verification['command'] = list(PYTEST_COMMAND)
        verification['result']['junitPath'] = JUNIT_REPORT
        verification['testGlobs'] = list(TEST_GLOBS['pytest'])
        notes.append('WARNING: the repository uses pytest, which is not in the pinned Python image: replace '
                     'verification.image with a toolchain image that has pytest and the test dependencies before '
                     'installing, or every verification fails.')
        notes.append('The command runs pytest and writes its JUnit report to %s (--junitxml), set as '
                     'verification.result.junitPath, so decisions are strong (per test) and verification repair '
                     'reads the failing test names. -I keeps the repository root off sys.path: a root conftest.py '
                     'or pytest\'s pythonpath setting puts it back if the tests import from the root.' % JUNIT_REPORT)
        _python_case_notes(_python_test_cases(root, files), notes)
        # Root-level modules could shadow the test runner (see the Python example).
        return verification, {'allow': ['**/*.py'], 'deny': ['*.py']}
    hidden = sorted({f.rsplit('/', 1)[0] for f in files if re.search(r'(^|/)test_[^/]*\.py$', f) and '/' in f
                     and not _package_path(root, f.rsplit('/', 1)[0])})
    if hidden:
        notes.append('WARNING: unittest discovery enters only packages, so the tests in %s (no __init__.py on the '
                     'path) are counted by testGlobs but never run. Add __init__.py files, or change '
                     'verification.command to run them, before installing.' % ', '.join(hidden[:8]))
    if any(re.search(r'(^|/)[^/]+_test\.py$', f) for f in files):
        notes.append('Files named *_test.py are not run by unittest discovery (test_*.py) and are not counted as '
                     'tests; rename them or change verification.command and testGlobs together.')
    notes.append('unittest output is not JUnit, so decisions are weak (the reviewer judges them). With pytest in a '
                 'toolchain image, run "%s" and set verification.result.junitPath to %s.'
                 % (' '.join(PYTEST_COMMAND), JUNIT_REPORT))
    # Root-level modules could shadow the test runner (see the Python example).
    return verification, {'allow': ['**/*.py'], 'deny': ['*.py']}


def _compose_notes(images, services, notes):
    for image in (_visible(i) for i in images):
        name = image.rsplit('/', 1)[-1].split(':', 1)[0].split('@', 1)[0]
        if name in ('postgres', 'postgresql') and not services:
            notes.append('docker-compose uses %s; if the tests need it, add a PostgreSQL entry to '
                         'verification.services (see docs/operations/project-manifest-installation.md).' % image)
        elif name not in ('postgres', 'postgresql'):
            notes.append('docker-compose uses %s: declare it in verification.services only if the tests need it.'
                         % image)


def propose_manifest(repository, root, ecosystem=None, modules=None, check=None, *, require_choice=False):
    """(manifest, notes) for the checkout at root. ecosystem forces one of
    ECOSYSTEMS; modules restricts Maven/Gradle modules (paths relative to
    the root, '.' for the root); check names the required CI check.
    In-memory previews may show placeholders. Require a choice before writing."""
    repository = repository.lower()
    if not project_install.REPOSITORY.fullmatch(repository) or repository in project_install.REFERENCES:
        raise ValueError('A project manifest needs OWNER/REPO that is not a built-in reference')
    root = Path(root).resolve()
    found = inspect_repository(root, require_job_syntax=require_choice and not check)
    notes = []
    containers = []
    if ecosystem is None:
        if not found['ecosystems']:
            raise ValueError('No supported build tool found (Maven, Gradle, Go, npm/pnpm/yarn, Python)')
        ecosystem = found['ecosystems'][0]
        if len(found['ecosystems']) > 1:
            notes.append('Several build tools were found (%s); the proposal uses %s. Pass --ecosystem to choose.'
                         % (', '.join(found['ecosystems']), ecosystem))
    elif ecosystem not in ECOSYSTEMS:
        raise ValueError('Unknown ecosystem; choose one of ' + ', '.join(ECOSYSTEMS))
    if ecosystem in ('maven', 'gradle'):
        detected = found['modules'].get(ecosystem) or (_maven_modules(root, _walk(root)) if ecosystem == 'maven'
                                                       else _gradle_modules(root))
        if modules:
            selected = [_clean_module(m) for m in modules]
            if any(m is None or m not in detected for m in selected):
                raise ValueError('Unknown module; detected test-bearing modules: '
                                 + (', '.join(_visible(d) for d in detected) or 'none'))
        else:
            selected = detected
        if not selected:
            raise ValueError('No %s module with src/test was found' % ecosystem)
        if len(selected) > MAX_MODULES:
            notes.append('Only the first %d of %d modules are proposed; pass --module to choose.'
                         % (MAX_MODULES, len(selected)))
            selected = selected[:MAX_MODULES]
        # A root aggregator with modules is built per module; the root alone only when it has its own tests.
        if not modules and len(selected) > 1 and '.' in selected and ecosystem == 'maven':
            selected.remove('.')
        verification, publication = _jvm(ecosystem, root, selected, notes, containers)
    else:
        verification, publication = {'go': _go, 'node': _node, 'python': _python}[ecosystem](root, notes)
    repair_warning = project_install.repair_disabled({'verification': verification})
    if repair_warning:
        notes.append(repair_warning[0].upper() + repair_warning[1:] + '.')
    _compose_notes(found['compose'], verification.get('services'), notes)
    publication.update(PUBLICATION_LIMITS)
    outside = _out_of_scope_modules(root, _walk(root), publication['allow'])
    if outside:
        publication['outOfScopeModules'] = outside
    outside_note = len(notes)
    if check:
        contexts = [check]
        # Attribute the job an explicit --check names so its pull overrides
        # are judged like any required check's; an unknown name cannot be.
        job = _check_job(found['workflowJobs'], check)
        _runner_notes(found['workflowJobs'], contexts, notes)
    else:
        contexts, job = _required_checks(found, ecosystem, notes)
        if job:
            if require_choice and job['unresolved'] and (job['hasMatrix'] or job['unsupported']):
                raise _matrix_choice(job, found['workflowJobs'])
            _runner_notes([job], contexts, notes)
    _anonymous_pull_note(job, containers, notes)
    manifest = {'version': VERSION, 'repository': repository, 'baseBranch': 'main', 'verification': verification,
                'publication': publication,
                'merge': dict({'rulesetID': RULESET_PLACEHOLDER,
                               'required': [{'context': c, 'appID': GITHUB_ACTIONS_APP_ID} for c in contexts]},
                              **MERGE_FLOOR)}
    if outside:
        kept = _fit_out_of_scope(manifest, outside)
        if kept:
            dropped = len(outside) - len(kept)
            notes.insert(outside_note, 'publication.outOfScopeModules lists the repository\'s other modules (%s): '
                         'publication never takes them, and admission refuses an issue that declares only these '
                         'modules instead of generating a change elsewhere. To deliver to one of them, add its source '
                         'globs to publication.allow (and its tests to verification) and remove it from this list.%s'
                         % (', '.join(_visible(m) for m in kept),
                            (' %d more module%s (%s) %s left out to keep the manifest within its 16 KiB bound.'
                             % (dropped, 's' if dropped > 1 else '', ', '.join(_visible(m) for m in outside[len(kept):]),
                                'were' if dropped > 1 else 'was')) if dropped else ''))
        else:
            notes.insert(outside_note, 'publication.outOfScopeModules is left out: the repository\'s other modules '
                         'do not fit within the manifest\'s 16 KiB bound.')
    notes.insert(0, 'merge.rulesetID is a placeholder (%d): the first installation creates the merge rule, prints its '
                 'ID and stops; set it and run the same command again.' % RULESET_PLACEHOLDER)
    notes.insert(1, 'merge.required names the check%s %s from the GitHub Actions app (%d): confirm %s the '
                 'check%s that must pass on every pull request.'
                 % ('s' if len(contexts) > 1 else '', ', '.join('"%s"' % c for c in contexts), GITHUB_ACTIONS_APP_ID,
                    'they are' if len(contexts) > 1 else 'it is', 's' if len(contexts) > 1 else ''))
    branch = found.get('defaultBranch')
    if branch and branch != 'main':
        notes.insert(2, 'WARNING: the checkout is on branch "%s", but ai-sdlc delivers only to main (baseBranch). '
                     'If "%s" is the default branch, rename it to main before installing.' % (branch, branch))
    notes.append('The toolchain image is pinned by digest from this repository\'s reviewed examples; replace it with '
                 'the image your tests need (same JDK/runtime version as CI).')
    notes.append('Check publication.allow: it lists only source directories a candidate may change.')
    # Defense in depth: no note carries a control or format character, so
    # repository text cannot reach the terminal as an escape sequence.
    notes = [''.join(c for c in n if unicodedata.category(c) not in ('Cc', 'Cf')) for n in notes]
    return validate_manifest(manifest), notes


# ------------------------------------------------------------- validation ---

_PINNED = re.compile(r'[a-z0-9.-]+(:[0-9]{1,5})?(/[a-z0-9._-]+)+@sha256:[a-f0-9]{64}\Z')
_CPU = re.compile(r'([1-9][0-9]{0,3}m|[1-8])\Z')
_BYTES = re.compile(r'([1-9][0-9]{0,4}Mi|([1-9]|[1-5][0-9]|6[0-4])Gi)\Z')
_GLOB = re.compile(r'[A-Za-z0-9._@+/*?-]+\Z')
_PATH = re.compile(r'[A-Za-z0-9._@+/-]+\Z')
_ENV = re.compile(r'[A-Z][A-Z0-9_]{0,63}\Z')
_SERVICE = re.compile(r'[a-z]([a-z0-9-]{0,13}[a-z0-9])?\Z')
_RESERVED_ENV = {'HOME', 'TMPDIR', 'CI', 'LC_ALL', 'TZ'}
_TOP = {'version', 'repository', 'baseBranch', 'verification', 'publication', 'merge'}
_VERIFICATION = {'image', 'command', 'timeoutSeconds', 'cpu', 'memory', 'ephemeralStorage', 'network', 'result',
                 'repeat', 'testGlobs', 'harnessGlobs', 'env', 'analysis', 'dependencies', 'services'}
_SERVICE_KEYS = {'name', 'image', 'args', 'env', 'user', 'port', 'readySeconds', 'writablePaths', 'cpu', 'memory',
                 'ephemeralStorage'}


def _glob_ok(glob):
    if not isinstance(glob, str) or not 0 < len(glob) <= 256 or not _GLOB.fullmatch(glob) or glob[0] == '/' \
            or glob[-1] == '/':
        return False
    parts, doubles = glob.split('/'), 0
    for index, part in enumerate(parts):
        if part in ('', '.', '..') or part.lower() == '.git' or ('**' in part and part != '**') \
                or (part == '**' and index and parts[index - 1] == '**'):
            return False
        doubles += part == '**'
    return doubles <= 4


def _path_ok(path):
    return (isinstance(path, str) and 0 < len(path) <= 1024 and bool(_PATH.fullmatch(path)) and path[0] != '/'
            and path[-1] != '/' and all(p not in ('', '.', '..') and p.lower() != '.git' for p in path.split('/')))


def _hidden(value):
    """Control and format characters (bidirectional overrides, zero-width
    characters), which would make a reviewed value read differently."""
    return any(unicodedata.category(c) in ('Cc', 'Cf') for c in value)


def _env_ok(env, reserved=True, dollar=False):
    return isinstance(env, dict) and len(env) <= 16 and all(
        isinstance(k, str) and _ENV.fullmatch(k) and not (reserved and k in _RESERVED_ENV) and not k.startswith('LD_')
        and isinstance(v, str) and 0 < len(v) <= 1024 and not _hidden(v) and (dollar or '$' not in v)
        for k, v in env.items())


def validate_manifest(manifest):
    """The proposal against the runtime's manifest rules, for the fields this
    generator writes, and then the installer's own loader. Raises ValueError
    naming the failed rule; returns the manifest."""
    def require(condition, rule):
        if not condition:
            raise ValueError('Proposed manifest violates ' + rule)
    require(isinstance(manifest, dict) and set(manifest) == _TOP, 'its top-level fields')
    require(manifest['version'] == VERSION and manifest['baseBranch'] == 'main', 'version/baseBranch')
    v = manifest['verification']
    require(isinstance(v, dict) and set(v) <= _VERIFICATION, 'verification fields')
    require(isinstance(v['image'], str) and bool(_PINNED.fullmatch(v['image'])), 'verification.image (pinned digest)')
    require(isinstance(v['command'], list) and 0 < len(v['command']) <= 32 and all(
        isinstance(a, str) and 0 < len(a.encode()) <= 1024 and not _hidden(a) for a in v['command']),
        'verification.command')
    require(type(v['timeoutSeconds']) is int and 30 <= v['timeoutSeconds'] <= 600, 'verification.timeoutSeconds')
    require(isinstance(v['cpu'], str) and bool(_CPU.fullmatch(v['cpu'])) and all(
        isinstance(v[k], str) and _BYTES.fullmatch(v[k]) for k in ('memory', 'ephemeralStorage')), 'verification resources')
    require(v['network'] == 'none', 'verification.network (none)')
    result = v['result']
    require(isinstance(result, dict) and result.get('exitCode') is True and set(result) <= {'exitCode', 'junitPath'}
            and ('junitPath' not in result or _path_ok(result['junitPath'])), 'verification.result')
    require(type(v['repeat']) is int and 1 <= v['repeat'] <= 3, 'verification.repeat')
    require(isinstance(v['testGlobs'], list) and 0 < len(v['testGlobs']) <= 32 and all(map(_glob_ok, v['testGlobs'])),
            'verification.testGlobs')
    require(isinstance(v.get('harnessGlobs', []), list) and len(v.get('harnessGlobs', [])) <= 64
            and all(map(_glob_ok, v.get('harnessGlobs', []))), 'verification.harnessGlobs')
    require('env' not in v or _env_ok(v['env'], dollar=True), 'verification.env')
    if 'analysis' in v:
        a = v['analysis']
        require(isinstance(a, dict) and set(a) == {'commands', 'timeoutSeconds'} and 0 < len(a['commands']) <= 4
                and 10 <= a['timeoutSeconds'] <= 300 and len(a['commands']) * a['timeoutSeconds'] <= 600,
                'verification.analysis')
    if 'dependencies' in v:
        d = v['dependencies']
        require(isinstance(d, dict) and set(d) == {'cachePath', 'keyGlobs'} and d['cachePath'] == DEPENDENCY_CACHE
                and 0 < len(d['keyGlobs']) <= 32 and len(set(d['keyGlobs'])) == len(d['keyGlobs'])
                and all(map(_glob_ok, d['keyGlobs'])), 'verification.dependencies')
        require(not any(a in ('-pl', '--projects') or a.startswith(('-pl=', '--projects='))
                        for a in ' '.join(v['command']).split()), 'verification.dependencies (no reactor selection)')
    services = v.get('services', [])
    require(isinstance(services, list) and len(services) <= 6, 'verification.services count')
    names, ports = set(), set()
    for s in services:
        require(isinstance(s, dict) and set(s) <= _SERVICE_KEYS and bool(_SERVICE.fullmatch(s['name']))
                and s['name'] not in names and bool(_PINNED.fullmatch(s['image'])) and type(s['user']) is int
                and s['user'] >= 1 and type(s['port']) is int and 1024 <= s['port'] <= 65535 and s['port'] not in ports
                and 1 <= s['readySeconds'] <= 180 and _CPU.fullmatch(s['cpu']) and _BYTES.fullmatch(s['memory'])
                and _BYTES.fullmatch(s['ephemeralStorage']) and _env_ok(s.get('env', {}), reserved=False)
                and all(isinstance(x, str) and x and '$' not in x for x in s.get('args', []))
                and len(s.get('writablePaths', [])) <= 8, 'verification.services entry')
        names.add(s['name'])
        ports.add(s['port'])
    if services:
        longest = 600 + max(s['readySeconds'] for s in services) + v['repeat'] * v['timeoutSeconds'] + (
            len(v['analysis']['commands']) * v['analysis']['timeoutSeconds'] if 'analysis' in v else 0)
        require(longest <= 1800, 'the 1800 s verification budget with services')
    p = manifest['publication']
    outside = p.get('outOfScopeModules', []) if isinstance(p, dict) else None
    require(isinstance(p, dict) and set(p) <= {'allow', 'deny', 'maxChangedFiles', 'maxChangedBytes', 'maxFileBytes',
                                               'outOfScopeModules'}
            and isinstance(outside, list) and len(outside) <= MAX_OUT_OF_SCOPE and len(set(outside)) == len(outside)
            and all(_path_ok(m) and len(m.encode()) <= MAX_OUT_OF_SCOPE_BYTES and '*' not in m and '?' not in m for m in outside)
            and 0 < len(p['allow']) <= 64 and len(p.get('deny', [])) <= 64
            and all(map(_glob_ok, p['allow'] + p.get('deny', [])))
            and 1 <= p['maxChangedFiles'] <= 200 and 1 <= p['maxChangedBytes'] <= 4 * 1024 * 1024
            and 1 <= p['maxFileBytes'] <= p['maxChangedBytes'], 'publication')
    m = manifest['merge']
    require(isinstance(m.get('required'), list) and 0 < len(m['required']) <= 16 and all(
        isinstance(c, dict) and set(c) == {'context', 'appID'} and isinstance(c['context'], str)
        and 0 < len(c['context'].encode()) <= 128 and not _hidden(c['context'])
        and type(c['appID']) is int and c['appID'] >= 1 for c in m['required'])
        and len({c['context'] for c in m['required']}) == len(m['required']), 'merge.required')
    require(isinstance(m, dict) and set(m) == {'rulesetID', 'required', 'strictChecks', 'resolveThreads', 'humanApprovals'}
            and m['strictChecks'] is True and m['resolveThreads'] is True and m['humanApprovals'] == 0,
            'the merge floor (strict checks, resolved threads, zero human approvals)')
    # The written form (serialize_manifest) is what the loaders bound.
    raw = serialize_manifest(manifest)
    require(len(raw) <= project_install.MAX_BYTES, 'the 16 KiB manifest bound')
    with tempfile.TemporaryDirectory() as directory:
        path = Path(directory, 'manifest.json')
        path.write_bytes(raw)
        project_install.load(path, manifest['repository'])
    return manifest


# ----------------------------------------------------------------- output ---

def render_notes(manifest, notes):
    lines = ['# REVIEW BEFORE USE: proposed AI-SDLC project manifest for ' + manifest['repository'], '',
             'Generated by `./install.sh init-manifest` from the repository files only (nothing was run).',
             'Review every item below, edit the manifest, and only then pass it to',
             '`./install.sh local ... --project-manifest`. The manifest itself is strict JSON,',
             'so these notes live here and not in it.', '']
    lines += ['- ' + note for note in notes]
    lines += ['', 'Reference: docs/operations/project-manifest-installation.md', '']
    return '\n'.join(lines)


def write_manifest(path, manifest, notes, force=False):
    """Write the manifest and its `<path>.review.md` notes; refuse to replace
    either unless force. Returns both paths."""
    path = Path(path)
    review = path.with_name(path.name + '.review.md')
    for target in (path, review):
        if target.is_symlink() or (target.exists() and not target.is_file()):
            raise ValueError('Refusing to write ' + str(target) + ': not a regular file')
        if target.exists() and not force:
            raise ValueError('Refusing to overwrite ' + str(target) + '; add --force')
    path.parent.mkdir(parents=True, exist_ok=True)
    # Both files are written in full first, then published notes first and
    # manifest last: a manifest on disk always has its notes beside it.
    staged = []
    try:
        for target, text in ((review, render_notes(manifest, notes)), (path, serialize_manifest(manifest).decode())):
            descriptor, name = tempfile.mkstemp(dir=path.parent, prefix='.' + target.name + '.')
            staged.append(Path(name))
            with os.fdopen(descriptor, 'w') as stream:
                stream.write(text)
        for source, target in zip(staged, (review, path)):
            os.replace(source, target)
    finally:
        for source in staged:
            source.unlink(missing_ok=True)
    return path, review


# ------------------------------------------------------------ issue form ---

# Where the operator commits the form in the target repository.
ISSUE_FORM_TARGET = '.github/ISSUE_TEMPLATE/ai-sdlc.yml'
# The field labels become the rendered issue's `### <label>` headings. Admission
# reads "Acceptance criteria" (normalizedevent canonicalHeading) and "Module or
# component" (the readiness module rule); keep both labels exactly.
ISSUE_FORM_CRITERIA = 'Acceptance criteria'
ISSUE_FORM_MODULE = 'Module or component'
_FORM_MODULE = re.compile(r'^[A-Za-z0-9][A-Za-z0-9_./-]{0,63}$')


def issue_form_path(manifest_path):
    """The proposed issue form beside a manifest: `<manifest>.issue-form.yml`."""
    manifest_path = Path(manifest_path)
    return manifest_path.with_name(manifest_path.name + '.issue-form.yml')


def _yaml_text(value):
    """A double-quoted YAML scalar (JSON strings are valid YAML)."""
    return json.dumps(value, ensure_ascii=False)


def _block(text, indent):
    pad = ' ' * indent
    return '|\n' + '\n'.join((pad + line) if line else '' for line in text.split('\n'))


def issue_form(repository, modules=()):
    """The GitHub issue form (YAML text) for repository's ai-sdlc issues.

    It applies no label: the trigger label must come from a maintainer the
    installation authorizes, never from whoever files the form. Detected
    module directories only appear as a placeholder example."""
    if not isinstance(repository, str) or not project_install.REPOSITORY.fullmatch(repository.lower()):
        raise ValueError('Repository must be OWNER/REPO')
    shown = [m for m in modules if isinstance(m, str) and m not in ('', '.') and _FORM_MODULE.fullmatch(m)][:4]
    placeholder = ('for example: ' + ', '.join(shown)) if shown else 'for example: the api module, src/orders/, GET /api/orders'
    intro = ('ai-sdlc reads this issue before any work starts. It starts only when the issue has at least one '
             'acceptance criterion, and it works best on one small change in one module, with criteria a test or '
             'reviewer can check.\n\n'
             'Filing the issue starts nothing: a maintainer applies the installation\'s trigger label. '
             'Format: https://github.com/os-santiago/ai-sdlc/blob/main/docs/try-it.md#issue-format')
    criteria_help = ('One observable criterion per line, each line starting with `- `. Name what a test can check: '
                     'a status code, field, file, message, command output, endpoint, UI element or test name. '
                     'Use 1 to 8 criteria; more usually means more than one issue. Do not repeat what ai-sdlc '
                     'enforces anyway (independent review, required checks, deployment).')
    criteria_placeholder = ('- `POST /api/orders` with an empty `name` returns `400`.\n'
                            '- A `name` of exactly 255 characters is accepted.\n'
                            '- Tests cover an empty, a 255-character and a 256-character `name`.')
    fields = [
        ('input', 'module', ISSUE_FORM_MODULE,
         'Where the change lives: a module, component, file or endpoint.', placeholder, True),
        ('textarea', 'current', 'Current behaviour',
         'What happens today, with the input and what you observe (status code, message, output).', None, False),
        ('textarea', 'expected', 'Expected behaviour', 'What should happen instead.', None, True),
        ('textarea', 'acceptance', ISSUE_FORM_CRITERIA, criteria_help, criteria_placeholder, True),
        ('textarea', 'examples', 'Example inputs and outputs',
         'Concrete requests, commands or values and the result each must give.', None, False),
        ('textarea', 'out-of-scope', 'Out of scope',
         'What this issue must not change, so the change stays small.', None, False),
    ]
    lines = [
        '# ai-sdlc issue form for %s, proposed by ./install.sh init-manifest.' % repository,
        '# Review it, then commit it to that repository as %s.' % ISSUE_FORM_TARGET,
        '# It applies no label on purpose: an authorized maintainer adds the trigger label.',
        'name: ai-sdlc change',
        'description: ' + _yaml_text('One small change ai-sdlc can deliver: a module, observable acceptance criteria.'),
        'body:',
        '  - type: markdown',
        '    attributes:',
        '      value: ' + _block(intro, 8),
    ]
    for kind, field_id, label, description, hint, required in fields:
        lines += ['  - type: ' + kind, '    id: ' + field_id, '    attributes:',
                  '      label: ' + _yaml_text(label), '      description: ' + _yaml_text(description)]
        if hint:
            lines.append('      placeholder: ' + (_block(hint, 8) if '\n' in hint else _yaml_text(hint)))
        lines += ['    validations:', '      required: ' + ('true' if required else 'false')]
    return '\n'.join(lines) + '\n'


def _check_target(target, force):
    if target.is_symlink() or (target.exists() and not target.is_file()):
        raise ValueError('Refusing to write ' + str(target) + ': not a regular file')
    if target.exists() and not force:
        raise ValueError('Refusing to overwrite ' + str(target) + '; add --force')


def write_issue_form(path, text, force=False):
    """Write the issue form atomically; refuse to replace it unless force."""
    path = Path(path)
    _check_target(path, force)
    path.parent.mkdir(parents=True, exist_ok=True)
    descriptor, name = tempfile.mkstemp(dir=path.parent, prefix='.' + path.name + '.')
    try:
        with os.fdopen(descriptor, 'w') as stream:
            stream.write(text)
        os.replace(name, path)
    finally:
        Path(name).unlink(missing_ok=True)
    return path


def issue_form_instructions(repository, form, checkout_path=None):
    """How to adopt the proposed form: lines for the operator, nothing run."""
    lines = ['Issue form: ' + str(form) + ' is a GitHub issue form for ' + repository + '. Review it, then commit it to '
             'that repository as ' + ISSUE_FORM_TARGET + ' (nothing was written to the repository):']
    destination = (str(Path(checkout_path) / ISSUE_FORM_TARGET) if checkout_path else ISSUE_FORM_TARGET)
    # Git runs in the target checkout, wherever the command is run from.
    git = 'git -C ' + shlex.quote(str(checkout_path)) if checkout_path else 'git'
    lines += ['  mkdir -p ' + shlex.quote(str(Path(destination).parent)),
              '  cp ' + shlex.quote(str(form)) + ' ' + shlex.quote(destination),
              '  ' + git + ' add ' + shlex.quote(ISSUE_FORM_TARGET) + ' && ' + git + ' commit -m "Add the ai-sdlc issue form"',
              'Its fields render as the headings admission reads, including "### ' + ISSUE_FORM_CRITERIA + '"; '
              'see docs/bring-your-own-repository.md#issue-form.']
    return lines


# The only variables a public clone needs: no provider keys or tokens reach git.
CLONE_ENV_KEEP = ('PATH', 'LANG', 'LC_ALL', 'LC_CTYPE', 'TMPDIR', 'TZ', 'HTTPS_PROXY', 'https_proxy', 'HTTP_PROXY',
                  'http_proxy', 'NO_PROXY', 'no_proxy', 'ALL_PROXY', 'all_proxy', 'SSL_CERT_FILE', 'SSL_CERT_DIR',
                  'GIT_SSL_CAINFO', 'GIT_SSL_CAPATH')


def clone_environment(home, environ=None):
    """A minimal environment for the anonymous clone: no credential helper,
    askpass or prompt can run (a private or missing repository fails instead
    of asking), and no user or system Git configuration (credential helpers,
    url.insteadOf rewrites) applies."""
    environ = os.environ if environ is None else environ
    environment = {name: environ[name] for name in CLONE_ENV_KEEP if name in environ}
    environment.update(HOME=str(home), GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_GLOBAL=os.devnull,
                       GIT_TERMINAL_PROMPT='0', GIT_ASKPASS='true', SSH_ASKPASS='true', GIT_LFS_SKIP_SMUDGE='1')
    return environment


@contextmanager
def checkout(repository, path=None):
    """The checkout to inspect: path itself, or a temporary shallow clone of
    https://github.com/OWNER/REPO (no tags, no submodules, no hooks run, no
    prompt or credential helper, minimal environment), removed afterwards."""
    if path is not None:
        path = Path(path)
        if not path.is_dir():
            raise ValueError('Checkout path is not a directory: ' + str(path))
        yield path
        return
    if not project_install.REPOSITORY.fullmatch(repository.lower()):
        raise ValueError('Repository must be OWNER/REPO')
    with tempfile.TemporaryDirectory(prefix='ai-sdlc-init-manifest-') as directory:
        target = Path(directory, 'checkout')
        subprocess.run(['git', '-c', 'core.hooksPath=/dev/null', '-c', 'protocol.file.allow=never',
                        '-c', 'credential.helper=', 'clone',
                        '--depth', '1', '--single-branch', '--no-tags', '--',
                        'https://github.com/%s.git' % repository, str(target)],
                       check=True, env=clone_environment(directory), stdout=subprocess.DEVNULL, timeout=300)
        yield target


def init_manifest(repository, path=None, output=None, force=False, ecosystem=None, modules=None, check=None,
                  issue_form_file=True, keep_existing_form=False):
    """Inspect, propose, validate and write. Returns
    {'manifest': path, 'review': path, 'notes': [...], 'document': manifest,
     'issueForm': path or None, 'issueFormInstructions': [...]}."""
    write = _prepare_manifest(repository, path, output, force, ecosystem, modules, check,
                              issue_form_file, keep_existing_form)
    return write()


def _prepare_manifest(repository, path, output, force, ecosystem, modules, check, issue_form_file, keep_existing_form):
    """Inspect once and defer publication until quickstart's other generators succeed."""
    if not isinstance(repository, str) or not project_install.REPOSITORY.fullmatch(repository.lower()):
        raise ValueError('Repository must be OWNER/REPO')
    output = Path(output) if output else Path(repository.lower().split('/', 1)[1] + '.project.json')
    form_path = issue_form_path(output) if issue_form_file else None
    # An existing form is kept as it is (its edits included) when asked to.
    keep_form = form_path is not None and keep_existing_form and form_path.is_file() and not form_path.is_symlink()
    if form_path is not None and not keep_form:
        # Checked before anything is written, so a refusal writes nothing.
        _check_target(form_path, force)
    with checkout(repository, path) as root:
        manifest, notes = propose_manifest(repository, root, ecosystem=ecosystem, modules=modules, check=check,
                                           require_choice=True)
        found = inspect_repository(root)['modules'] if form_path is not None and not keep_form else {}

    detected = modules or [m for ecosystem_modules in found.values() for m in ecosystem_modules]
    return partial(_publish_manifest, manifest, notes, output, force, form_path, keep_form, detected, path)


def _publish_manifest(manifest, notes, output, force, form_path, keep_form, detected, path):
    # The form is written before the manifest is published: a manifest on
    # disk (which quickstart reuses without a new review stop) always has its
    # form beside it. A form this run created is removed if the manifest
    # cannot be written, so a retry starts clean.
    created_form = False
    if form_path is not None and not keep_form:
        for target in (output, output.with_name(output.name + '.review.md')):
            _check_target(target, force)
        existed = form_path.exists()
        write_issue_form(form_path, issue_form(manifest['repository'], detected), force=force)
        created_form = not existed
    try:
        manifest_path, review = write_manifest(output, manifest, notes, force=force)
    except BaseException:
        if created_form:
            form_path.unlink(missing_ok=True)
        raise
    summary = {'manifest': str(manifest_path), 'review': str(review), 'notes': notes, 'document': manifest,
               'issueForm': None, 'issueFormInstructions': []}
    if form_path is not None:
        summary['issueForm'] = str(form_path)
        summary['issueFormInstructions'] = issue_form_instructions(manifest['repository'], form_path, path)
    return summary


def write_proposal(repository, output, path=None, force=False, keep_existing_form=False):
    """The quickstart seam (Q1): write the proposal for repository (a shallow
    clone unless path names a checkout) to output, print its REVIEW BEFORE
    USE notes on standard error, and return the manifest path. With
    keep_existing_form, an issue form already beside output is kept."""
    return prepare_proposal(repository, output, path, force, keep_existing_form)()


def prepare_proposal(repository, output, path=None, force=False, keep_existing_form=False):
    """Return a writer bound to the validated proposal, without writing any files."""
    write = _prepare_manifest(repository, path, output, force, None, None, None, True, keep_existing_form)
    return lambda: _review_proposal(write())


def _review_proposal(summary):
    review = Path(summary['review'])
    print('REVIEW BEFORE USE: ' + summary['manifest'] + ' is a proposal; read ' + str(review), file=sys.stderr)
    print(review.read_text(), file=sys.stderr)
    for line in summary['issueFormInstructions']:
        print(line, file=sys.stderr)
    return Path(summary['manifest'])


def main(argv=None):
    parser = argparse.ArgumentParser(prog='install.sh init-manifest',
                                     description='Propose a reviewed project manifest from a repository checkout.')
    parser.add_argument('--repository', required=True, help='OWNER/REPO the manifest is for')
    parser.add_argument('--path', type=Path, help='Local checkout to inspect (default: a temporary shallow clone)')
    parser.add_argument('--output', type=Path, help='Manifest path (default: REPO.project.json)')
    parser.add_argument('--ecosystem', choices=ECOSYSTEMS, help='Build tool to use when several are present')
    parser.add_argument('--module', action='append', dest='modules',
                        help='Maven/Gradle module directory to verify (repeatable; default: every module with tests)')
    parser.add_argument('--check', help='Required CI check context (default: detected from .github/workflows)')
    parser.add_argument('--force', action='store_true', help='Replace existing output files')
    parser.add_argument('--no-issue-form', dest='issue_form', action='store_false',
                        help='Do not write the proposed issue form (MANIFEST.issue-form.yml) for the repository')
    args = parser.parse_args(argv)
    summary = init_manifest(args.repository, path=args.path, output=args.output, force=args.force,
                            ecosystem=args.ecosystem, modules=args.modules, check=args.check,
                            issue_form_file=args.issue_form)
    # The notes are printed from the written review file; service values
    # (throwaway credentials) stay in the manifest and are not echoed.
    review = Path(summary['review'])
    print('REVIEW BEFORE USE: ' + summary['manifest'] + ' is a proposal; read ' + str(review), file=sys.stderr)
    print(review.read_text(), file=sys.stderr)
    for line in summary['issueFormInstructions']:
        print(line, file=sys.stderr)
    result = {'manifest': summary['manifest'], 'review': str(review)}
    if summary['issueForm']:
        result['issueForm'] = summary['issueForm']
    print(json.dumps(result, indent=2))
    return 0


if __name__ == '__main__':
    try:
        sys.exit(main())
    except (ValueError, OSError, subprocess.SubprocessError) as error:
        print('init-manifest failed: ' + str(error), file=sys.stderr)
        sys.exit(1)
