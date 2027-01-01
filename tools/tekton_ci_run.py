#!/usr/bin/env python3
"""Create a PipelineRun of one reviewed Tekton catalog pipeline and read its bounded results.

Pipelines (installed by `./install.sh local --tekton-ci`, docs/operations/tekton-ci.md):

  maven-build-test    offline build and tests of one module at a commit; the
                      pull-request CI and the build/test tool
  maven-dependencies  fill the shared Maven cache; current base-branch head only
  npm-lock-update     update an npm lockfile with scripts disabled
  maven-update        apply a deterministic Maven update plan (an intake
                      issue's maven-update marker, --marker-file or --plan) to
                      the current base-branch head and verify it with
                      mvn -B verify through the repository manager (cluster
                      administrators; needs --repository-manager); a
                      "browser": true module runs its -browser pipeline
  maven-dependency-disposition
                      decide a dependency advisory (an issue body,
                      --issue-file) against one catalog module's dependency
                      listing on the current base-branch head (#1732 stage 2):
                      not_affected, affected or undetermined, through the
                      repository manager (cluster administrators; needs
                      --repository-manager)
  dependency-audit    known vulnerabilities of an npm lockfile or Maven module
  maven-image         package one module offline and push its runtime image to
                      the delivery registry by digest (cluster administrators);
                      --module names the catalog module (its directory, "."
                      for a root module), --image the image repository

A catalog module with "browser": true runs maven-build-test in its -browser
pipeline, whose maven step uses the pinned Playwright Java image (Chromium for
UI tests). Its maven-dependencies fills the cache twice, with --wait: the plain
pipeline (the Maven image that maven-image packages with), then the -browser
pipeline, so the cache holds both Mavens' default lifecycle plugins.

Inputs are validated before any cluster access, and each PipelineRun
references an installed pipeline (Tekton refuses inline specifications).

With --platform openshift (an installation of ./install.sh local --platform
openshift --tekton-ci) the run's pods set no fixed UID, GID or fsGroup (the
restricted-v2 SCC assigns the namespace's), the build-test pod takes the
installation's --runtime-class (for example kata, which the rendered
admission policy admits), and the kind node checks are skipped. There,
maven-image also takes --delivery-registry internal: the base image and the
pushed image are in the OpenShift integrated registry under
--delivery-namespace, and registry-address is that registry's host, as the
installation's rewritten push Task requires (tools/delivery_registry.py).
"""
import argparse
import datetime
import ipaddress
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import time

import delivery_registry
import maven_update
import tekton_ci_install
import vuln_disposition

ROOT = Path(__file__).resolve().parents[1]
PROJECTS = tekton_ci_install.DESIRED / 'projects'
SERVICES = ('none', 'postgres', 'mongodb')
SERVICE_ACCOUNT = 'ai-sdlc-ci-runner'
SANDBOX = 'ai-sdlc-offline'
REPOSITORY = re.compile(r'[A-Za-z0-9][A-Za-z0-9_.-]{0,99}/[A-Za-z0-9_.-]{1,100}')
REVISION = re.compile(r'[0-9a-f]{40}')
PATH = re.compile(r'[A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)*')
MIRROR = re.compile(r'https?://[A-Za-z0-9.-]+(?::[0-9]{1,5})?(?:/[A-Za-z0-9._~/-]*)?')
# The delivery registry (deploy/ansible/local-evaluation/roles/production):
# images are named by its Service DNS name, which the production node
# resolves through containerd's hosts.toml; CI pods reach it by cluster IP.
DELIVERY_REGISTRY = 'registry.ai-sdlc-delivery.svc.cluster.local:5000'
IMAGE_NAME = r'[a-z0-9]+(?:[._-][a-z0-9]+)*'
IMAGE_MODULE = re.compile(IMAGE_NAME)
BASE_IMAGE = re.compile(re.escape(DELIVERY_REGISTRY) + '/' + IMAGE_NAME + '(?:/' + IMAGE_NAME + r')*@sha256:[0-9a-f]{64}')
# maven-image registries: zot (the default, kind) or the OpenShift integrated
# registry of the delivery namespace (--platform openshift only).
IMAGE_REGISTRIES = ('zot', 'internal')
MAVEN_ARG = re.compile(r'-[A-Za-z][A-Za-z0-9_.:=,!*/@+-]{0,199}')
# npm update takes package names only and stays within package.json ranges.
NPM_PACKAGE = re.compile(r'(?:@[a-z0-9][a-z0-9._-]{0,100}/)?[a-z0-9][a-z0-9._-]{0,100}')
# The pipeline task that runs untrusted candidate code offline runs under the
# sandbox runtime class (gVisor, installed by ./install.sh sandbox, which also
# raises the node's per-scope task limit that gVisor pods need; admission
# refuses a build-test run without it). The class has
# network=none, so fetch tasks (trusted base inputs, or npm with scripts
# disabled) always use the default runtime.
SANDBOXED_TASKS = {'ai-sdlc-maven-build-test': 'build-test', 'ai-sdlc-maven-build-test-browser': 'build-test',
                   'ai-sdlc-maven-image': 'build-test'}
# Candidate-code pods carry this class; a ResourceQuota allows one at a time.
CANDIDATE_PRIORITY = 'ai-sdlc-ci-candidate'
# Loopback-only name resolution of the sandboxed build-test pod, as the
# controller renders it (tektontasks.SandboxedPodTemplate, issue 1198):
# every lookup fails at once instead of waiting on the cluster resolver,
# which the CI namespace's default-deny policy drops under a sandbox with a
# pod network (Kata on OpenShift).
SANDBOX_DNS = {'dnsPolicy': 'None', 'dnsConfig': {'nameservers': ['127.0.0.1']}}
POD_SECURITY = {'runAsNonRoot': True, 'runAsUser': 65532, 'runAsGroup': 65532, 'fsGroup': 65532,
                'seccompProfile': {'type': 'RuntimeDefault'}}
PLATFORMS = ('kind', 'openshift')
FIXED_IDENTITY = ('runAsUser', 'runAsGroup', 'fsGroup')


def for_platform(rendered, platform):
    """The rendered PipelineRun for the platform: kind returns it unchanged;
    openshift returns a copy whose pod templates carry no fixed identity
    (runAsNonRoot and the seccomp profile stay)."""
    if platform == 'kind':
        return rendered
    if platform != 'openshift':
        raise ValueError('Tekton CI runs target the kind or openshift platform only')
    rendered = json.loads(json.dumps(rendered))
    spec = rendered['spec']
    templates = [spec['taskRunTemplate']['podTemplate']] + [t['podTemplate'] for t in spec.get('taskRunSpecs', [])]
    for template in templates:
        template['securityContext'] = {k: v for k, v in template['securityContext'].items() if k not in FIXED_IDENTITY}
    return rendered


def run(args, **kwargs):
    return subprocess.run([str(a) for a in args], check=kwargs.pop('check', True), text=True, **kwargs)


def validate_repository(value):
    if not REPOSITORY.fullmatch(value) or any(part in ('.', '..') for part in value.split('/')):
        raise ValueError('Repository must be owner/name')
    return value


def validate_revision(value):
    if not REVISION.fullmatch(value):
        raise ValueError('Revision must be a full lowercase 40-character commit SHA')
    return value


def validate_path(value, what='Module', allow_root=True):
    if (value == '.' and allow_root) or (PATH.fullmatch(value) and not any(p in ('.', '..') for p in value.split('/'))):
        return value
    raise ValueError(what + ' must be a relative directory without dot segments')


def validate_services(values):
    if not values or any(v not in SERVICES for v in values) or len(set(values)) != len(values) or ('none' in values and len(values) > 1):
        raise ValueError('Services must be none or a subset of: ' + ', '.join(SERVICES[1:]))
    return ','.join(values)


def validate_maven_args(values):
    # Operator-reviewed switches only: no goals, files or shell syntax. Each
    # value reaches Maven as one argv entry, never through a shell.
    if len(values) > 32 or any(not MAVEN_ARG.fullmatch(v) for v in values):
        raise ValueError('Maven arguments must be at most 32 simple -D/-P style switches')
    if any(v.startswith(('-s', '-gs', '-f', '-o', '-Dmaven.repo.local', '--settings', '--file', '--offline')) for v in values):
        raise ValueError('Maven arguments must not change settings, POM, offline mode or local repository')
    return list(values)


# maven-update's verdict is Maven's exit code, so its Maven arguments are an
# allowlist: the catalog's reviewed Surefire/Failsafe split
# (docs/operations/tekton-ci.md), under which Surefire runs every unit test and
# Failsafe every *IT. Everything else (settings, POM, offline, local
# repository, profiles, reactor selection, fail-never, test selection, reruns,
# extensions) is refused; task-maven-update.yaml applies the same allowlist.
SPLIT_SWITCHES = ('-Dtest=!*IT', '-Dsurefire.failIfNoSpecifiedTests=false', '-Dfailsafe.failIfNoSpecifiedTests=false')


def validate_update_maven_args(values):
    values = validate_maven_args(values)
    refused = [v for v in values if v not in SPLIT_SWITCHES]
    if refused or len(set(values)) != len(values):
        raise ValueError('maven-update accepts only the catalog Surefire/Failsafe split as Maven arguments ('
                         + ', '.join(SPLIT_SWITCHES) + '); refused: ' + ', '.join(refused[:3]))
    return values


def update_plan(plan=None, marker_file=None):
    """The canonical plan JSON of a maven-update marker: --plan (the marker's
    JSON object, exactly as the marker carries it) or --marker-file (a file
    such as an issue body holding the one marker line). Parsed strictly by
    maven_update.parse_marker, as the task parses it again."""
    if (plan is None) == (marker_file is None):
        raise ValueError('maven-update takes exactly one of --plan and --marker-file')
    try:
        if plan is not None:
            if len(plan) > maven_update.MAX_MARKER_BYTES or any(not ' ' <= c <= '~' for c in plan):
                raise maven_update.MarkerError('the plan must be printable ASCII of at most 4 KiB')
            parsed = maven_update.parse_marker(maven_update.MARKER_PREFIX + plan + maven_update.MARKER_SUFFIX)
        else:
            raw = Path(marker_file).read_bytes()[:maven_update.MAX_BODY_BYTES + 1]
            if len(raw) > maven_update.MAX_BODY_BYTES:
                raise maven_update.MarkerError('the marker file exceeds its size bound')
            parsed = maven_update.parse_marker(raw.decode('utf-8', 'strict'))
    except UnicodeDecodeError as error:
        raise ValueError('Invalid maven-update marker: the marker file is not UTF-8') from error
    except maven_update.MarkerError as error:
        raise ValueError('Invalid maven-update marker: ' + str(error)) from error
    return json.dumps(parsed, separators=(',', ':'), ensure_ascii=True)


def validate_packages(mode, packages):
    if mode not in ('update', 'audit-fix'):
        raise ValueError('npm mode must be update or audit-fix')
    if len(packages) > 16 or any(not NPM_PACKAGE.fullmatch(p) for p in packages):
        raise ValueError('npm packages must be at most 16 package names (npm update takes no versions)')
    if (mode == 'update') != bool(packages):
        raise ValueError('update needs packages; audit-fix takes none')
    return list(packages)


def load_project(path):
    project = json.loads(Path(path).read_text())
    if set(project) - {'npmDirectories'} != {'version', 'repository', 'baseBranch', 'modules'} or project['version'] != 1:
        raise ValueError('Unsupported Tekton CI project catalog')
    validate_repository(project['repository'])
    if not re.fullmatch(r'[A-Za-z0-9._/-]{1,100}', project['baseBranch']):
        raise ValueError('Invalid base branch')
    if not isinstance(project['modules'], dict) or not project['modules']:
        raise ValueError('A project catalog lists at least one module')
    for name, module in project['modules'].items():
        validate_path(name)
        # browser (optional): run build-test and the cache fill in the
        # -browser pipelines, with Chromium for UI tests.
        if (set(module) - {'browser'} != {'status', 'services', 'mavenArgs', 'note'}
                or module['status'] not in ('supported', 'unverified', 'pending')
                or not isinstance(module['services'], list) or not isinstance(module['mavenArgs'], list)
                or not isinstance(module['note'], str) or type(module.get('browser', False)) is not bool):
            raise ValueError('Invalid module entry: ' + name)
        validate_maven_args(module['mavenArgs'])
        if module['status'] != 'pending':
            validate_services(module['services'])
    directories = project.get('npmDirectories', [])
    if not isinstance(directories, list) or len(directories) > 16:
        raise ValueError('npmDirectories lists at most 16 directories')
    for directory in directories:
        validate_path(directory, 'npm directory', allow_root=False)
    return project


def label(value):
    value = re.sub(r'[^A-Za-z0-9_.-]', '.', value)[:63].strip('._-')
    return value or 'none'


def pipeline_run(pipeline, repository, revision, params, workspaces, target, runtime_class=None):
    """Render a PipelineRun of an installed pipeline with restricted, token-free pods."""
    if pipeline not in tekton_ci_install.PIPELINES:
        raise ValueError('Pipeline is not in the reviewed catalog')
    pod = {'automountServiceAccountToken': False, 'securityContext': POD_SECURITY}
    spec = {
        'pipelineRef': {'name': pipeline},
        'params': [{'name': 'repository', 'value': validate_repository(repository)},
                   {'name': 'revision', 'value': validate_revision(revision)}] + params,
        'timeouts': {'pipeline': '1h0m0s'},
        'taskRunTemplate': {'serviceAccountName': SERVICE_ACCOUNT, 'podTemplate': pod},
        'workspaces': [{'name': 'source', 'volumeClaimTemplate': {'spec': {
            'accessModes': ['ReadWriteOnce'], 'resources': {'requests': {'storage': '4Gi'}}}}}] + workspaces}
    if runtime_class and pipeline in SANDBOXED_TASKS:
        if not re.fullmatch(r'[a-z0-9]([a-z0-9.-]{0,61}[a-z0-9])?', runtime_class):
            raise ValueError('Invalid runtime class name')
        spec['taskRunSpecs'] = [{'pipelineTaskName': SANDBOXED_TASKS[pipeline],
                                 'podTemplate': dict(pod, runtimeClassName=runtime_class,
                                                     priorityClassName=CANDIDATE_PRIORITY,
                                                     **json.loads(json.dumps(SANDBOX_DNS)))}]
    return {'apiVersion': 'tekton.dev/v1', 'kind': 'PipelineRun',
            'metadata': {'generateName': pipeline.removeprefix('ai-sdlc-') + '-', 'namespace': tekton_ci_install.CI_NAMESPACE,
                         'labels': {'app.kubernetes.io/part-of': 'ai-sdlc', 'ai-sdlc.io/pipeline': pipeline,
                                    'ai-sdlc.io/repository': label(repository), 'ai-sdlc.io/revision': revision,
                                    'ai-sdlc.io/target': label(target)},
                         'annotations': {'ai-sdlc.io/repository': repository, 'ai-sdlc.io/target': target}},
            'spec': spec}


def browser_pipeline(pipeline, browser):
    """The reviewed pipeline for a module: its -browser variant runs the maven
    step in the pinned Playwright Java image (tekton_ci_install.BROWSER_IMAGE)."""
    if browser is not True and browser is not False:
        raise ValueError('browser must be true or false')
    return pipeline + '-browser' if browser else pipeline


def maven_build_test(repository, revision, module, services, maven_args, runtime_class=None, browser=False):
    return pipeline_run(browser_pipeline('ai-sdlc-maven-build-test', browser), repository, revision,
                        [{'name': 'module', 'value': validate_path(module)},
                         {'name': 'services', 'value': validate_services(services)},
                         {'name': 'maven-args', 'value': validate_maven_args(maven_args)}],
                        [{'name': 'maven-cache', 'persistentVolumeClaim': {'claimName': tekton_ci_install.cache_claim(repository.lower()), 'readOnly': True}}],
                        module, runtime_class)


def validate_registry_address(value):
    host, _, port = value.rpartition(':')
    try:
        address = ipaddress.IPv4Address(host)
    except ValueError:
        address = None
    if address is None or not re.fullmatch(r'[1-9][0-9]{0,4}', port) or int(port) > 65535:
        raise ValueError('Registry address must be the registry Service cluster IP and port (IPv4:port)')
    return value


def image_selection(mode='zot', namespace='ai-sdlc-production', platform='kind'):
    """The maven-image registry selection (tools/delivery_registry.py): zot,
    or the integrated registry of the delivery namespace on openshift."""
    if mode not in IMAGE_REGISTRIES:
        raise ValueError('maven-image --delivery-registry must be zot or internal')
    return delivery_registry.select(mode, platform=platform, namespace=namespace)


def maven_image(repository, revision, module, base_image, registry_address, runtime_class=None, selection=None, path=None):
    """module is the image repository name; path the module directory it is
    built from (None: module), "." for a root module. selection None is zot:
    a base image there and the registry Service's IPv4:port. internal: a base
    image under the delivery namespace's integrated registry and
    registry-address equal to its host."""
    if not IMAGE_MODULE.fullmatch(module):
        raise ValueError('maven-image modules are one lowercase path segment (the image repository name)')
    path = validate_path(module if path is None else path)
    if selection is None or selection['mode'] == 'zot':
        if not BASE_IMAGE.fullmatch(base_image):
            raise ValueError('Base image must be a delivery registry image pinned by digest: ' + DELIVERY_REGISTRY + '/<name>@sha256:<digest>')
        address = validate_registry_address(registry_address)
    elif selection['mode'] == 'internal':
        registry = selection['registry']
        if not re.fullmatch(re.escape(registry) + '/' + IMAGE_NAME + '(?:/' + IMAGE_NAME + r')*@sha256:[0-9a-f]{64}', base_image):
            raise ValueError('Base image must be an image of the delivery registry pinned by digest: ' + registry
                             + '/<name>@sha256:<digest>')
        if registry_address != selection['host']:
            raise ValueError('Registry address must be the integrated registry host ' + selection['host'])
        address = registry_address
    else:
        raise ValueError('maven-image pushes to the zot or the internal registry only')
    return pipeline_run('ai-sdlc-maven-image', repository, revision,
                        [{'name': 'module', 'value': module},
                         {'name': 'path', 'value': path},
                         {'name': 'base-image', 'value': base_image},
                         {'name': 'registry-address', 'value': address}],
                        [{'name': 'maven-cache', 'persistentVolumeClaim': {'claimName': tekton_ci_install.cache_claim(repository.lower()), 'readOnly': True}}],
                        module, runtime_class)


# A verifier cache work claim (tools/dependency_cache_install.py refresh):
# the catalog admission admits it for maven-dependencies, for administrators.
WORK_CLAIM = re.compile(r'deps-[0-9a-f]{64}')


RESOLUTIONS = ('verify', 'no-tests')


def maven_dependencies(repository, revision, module, services, maven_args, mirror_url='', browser=False, claim=None,
                       resolution='verify'):
    """The cache fill; claim, when set, is a deps-<key> verifier cache work
    claim instead of the repository's shared cache. resolution verify runs
    the module's tests (failures ignored); no-tests skips the test phase by
    default and resolves the test-time artifacts explicitly; what the build
    binds to compile and package still runs (task-maven-dependencies.yaml)."""
    if resolution not in RESOLUTIONS:
        raise ValueError('resolution must be verify or no-tests')
    if mirror_url and not MIRROR.fullmatch(mirror_url):
        raise ValueError('Invalid Maven mirror URL')
    if claim is not None and not WORK_CLAIM.fullmatch(claim):
        raise ValueError('The cache claim must be a deps-<key> work claim')
    return pipeline_run(browser_pipeline('ai-sdlc-maven-dependencies', browser), repository, revision,
                        [{'name': 'module', 'value': validate_path(module)},
                         {'name': 'services', 'value': validate_services(services)},
                         {'name': 'maven-args', 'value': validate_maven_args(maven_args)},
                         {'name': 'maven-mirror-url', 'value': mirror_url},
                         {'name': 'resolution', 'value': resolution},
                         # A deps-<key> verifier cache is read as the Maven
                         # repository itself (maven.repo.local.tail=<claim
                         # root>); the shared CI cache keeps repository/.
                         {'name': 'cache-layout', 'value': 'flat' if claim else 'nested'}],
                        [{'name': 'maven-cache', 'persistentVolumeClaim': {
                            'claimName': claim or tekton_ci_install.cache_claim(repository.lower())}}],
                        module)


def npm_lock_update(repository, revision, directory, mode, packages, registry_url=''):
    if registry_url and not MIRROR.fullmatch(registry_url):
        raise ValueError('Invalid npm registry URL')
    return pipeline_run('ai-sdlc-npm-lock-update', repository, revision,
                        [{'name': 'directory', 'value': validate_path(directory, 'npm directory', allow_root=False)},
                         {'name': 'mode', 'value': mode},
                         {'name': 'packages', 'value': validate_packages(mode, packages)},
                         {'name': 'registry-url', 'value': registry_url}],
                        [], directory)


def maven_update_run(repository, revision, plan, services, maven_args, browser=False):
    """plan is the canonical plan JSON (update_plan); its module is the
    module the task edits and verifies. The repository's shared cache is a
    read-only tail; resolution goes through the repository manager settings."""
    module = json.loads(plan)['module']
    if update_plan(plan=plan) != plan:
        raise ValueError('The maven-update plan is not canonical')
    return pipeline_run(browser_pipeline('ai-sdlc-maven-update', browser), repository, revision,
                        [{'name': 'module', 'value': validate_path(module)},
                         {'name': 'plan', 'value': plan},
                         {'name': 'services', 'value': validate_services(services)},
                         {'name': 'maven-args', 'value': validate_update_maven_args(maven_args)}],
                        [{'name': 'maven-cache', 'persistentVolumeClaim': {
                            'claimName': tekton_ci_install.cache_claim(repository.lower()), 'readOnly': True}},
                         {'name': 'maven-settings', 'configMap': {'name': tekton_ci_install.MAVEN_SETTINGS_CONFIGMAP}}],
                        module)


# The issue body a disposition run carries as a parameter: admission admits at
# most 16384 characters (task-maven-dependency-disposition.yaml reads at most
# 64 KiB of UTF-8, and a pod's environment holds it).
MAX_ISSUE_CHARACTERS = 16384


def disposition_issue(issue_file):
    """The issue body and the advisory it names (vuln_disposition.parse_advisory, as the
    task parses it again), checked before any cluster access."""
    try:
        raw = Path(issue_file).read_bytes()[:4 * MAX_ISSUE_CHARACTERS + 1]
        text = raw.decode('utf-8', 'strict')
    except UnicodeDecodeError as error:
        raise ValueError('The issue file is not UTF-8') from error
    if not text or len(text) > MAX_ISSUE_CHARACTERS:
        raise ValueError('The issue body must hold 1 to %d characters' % MAX_ISSUE_CHARACTERS)
    try:
        advisory, _ = vuln_disposition.parse_advisory(text)
    except vuln_disposition.AdvisoryError as error:
        raise ValueError('The issue names no valid dependency advisory: ' + str(error)) from error
    if advisory is None:
        raise ValueError('The issue names no dependency advisory')
    return text, advisory


def disposition_timestamp(clock=None):
    now = clock() if clock else datetime.datetime.now(datetime.timezone.utc)
    return now.astimezone(datetime.timezone.utc).strftime('%Y-%m-%dT%H:%M:%SZ')


def maven_dependency_disposition_run(repository, revision, module, issue, timestamp):
    """The disposition run: one module, the issue body that names its advisory, and the
    VEX timestamp. The advisory must name the module (the task's check refuses another
    module as module-mismatch). The repository's shared cache is a read-only tail;
    resolution goes through the repository manager settings."""
    if not re.fullmatch(r'[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z', timestamp or ''):
        raise ValueError('The timestamp must be RFC 3339 UTC (YYYY-MM-DDTHH:MM:SSZ)')
    if not isinstance(issue, str) or not issue or len(issue) > MAX_ISSUE_CHARACTERS:
        raise ValueError('The issue body must hold 1 to %d characters' % MAX_ISSUE_CHARACTERS)
    return pipeline_run('ai-sdlc-maven-dependency-disposition', repository, revision,
                        [{'name': 'module', 'value': validate_path(module)},
                         {'name': 'issue', 'value': issue},
                         {'name': 'timestamp', 'value': timestamp}],
                        [{'name': 'maven-cache', 'persistentVolumeClaim': {
                            'claimName': tekton_ci_install.cache_claim(repository.lower()), 'readOnly': True}},
                         {'name': 'maven-settings', 'configMap': {'name': tekton_ci_install.MAVEN_SETTINGS_CONFIGMAP}}],
                        module)


def require_repository_manager(kubectl):
    """maven-update resolves only through the repository manager: its consumer
    settings ConfigMap must exist in the CI namespace before a run is created
    (without it the task pod could not start)."""
    if run(kubectl + ['get', 'configmap', tekton_ci_install.MAVEN_SETTINGS_CONFIGMAP, '-n', tekton_ci_install.CI_NAMESPACE,
                      '-o', 'name'], capture_output=True, check=False, timeout=60).returncode != 0:
        raise ValueError('maven-update and maven-dependency-disposition resolve through the repository manager, and ConfigMap '
                         + tekton_ci_install.CI_NAMESPACE + '/' + tekton_ci_install.MAVEN_SETTINGS_CONFIGMAP
                         + ' is absent; install with --repository-manager nexus or --repository-manager-url')


# Registries an audit may send dependency lists to: the public ones, or the
# in-cluster dependency proxy by cluster IP.
AUDIT_NPM_REGISTRY = re.compile(r'https://registry\.npmjs\.org/|http://[0-9]{1,3}(?:\.[0-9]{1,3}){3}:8081/')
AUDIT_MAVEN_REGISTRY = re.compile(r'https://repo\.maven\.apache\.org/maven2|http://[0-9]{1,3}(?:\.[0-9]{1,3}){3}:8080/maven2')


def dependency_audit(repository, revision, ecosystem, target, registry_url='', maven_registry_url=''):
    if ecosystem not in ('npm', 'maven'):
        raise ValueError('ecosystem must be npm or maven')
    if registry_url and (ecosystem != 'npm' or not AUDIT_NPM_REGISTRY.fullmatch(registry_url)):
        raise ValueError('registry-url must be the public npm registry or the dependency proxy')
    if maven_registry_url and (ecosystem != 'maven' or not AUDIT_MAVEN_REGISTRY.fullmatch(maven_registry_url)):
        raise ValueError('maven-registry-url must be Maven Central or the dependency proxy')
    return pipeline_run('ai-sdlc-dependency-audit', repository, revision,
                        [{'name': 'ecosystem', 'value': ecosystem},
                         {'name': 'target', 'value': validate_path(target, 'Audit target', allow_root=ecosystem == 'maven')},
                         {'name': 'registry-url', 'value': registry_url},
                         {'name': 'maven-registry-url', 'value': maven_registry_url}],
                        [], target)


def base_head(repository, branch):
    """Read the public base-branch head without credentials."""
    result = run(['git', 'ls-remote', '--', 'https://github.com/' + repository + '.git', 'refs/heads/' + branch],
                 capture_output=True, timeout=60, env=dict(os.environ, GIT_TERMINAL_PROMPT='0'))
    lines = result.stdout.split()
    if len(lines) != 2 or not REVISION.fullmatch(lines[0]):
        raise ValueError('Cannot read the base branch head')
    return lines[0]


def passed(observed, revision, registry=DELIVERY_REGISTRY, image_name=None):
    """A run passes only when the pipeline succeeded, checked out the requested
    commit and its tool reported exit code 0. The tasks publish a summary even
    when the tool fails, so the pipeline's own verdict is not enough. An image
    run must report its module's image in registry (the zot by default):
    image_name, the requested image repository, or else the module the build
    summary names."""
    summary = observed.get('summary') or {}
    if 'image' in observed:
        # An image run passes only with the pushed image of its own module.
        module = summary.get('module') if image_name is None else image_name
        image = observed.get('image')
        built = (type(module) is str and IMAGE_MODULE.fullmatch(module) is not None and isinstance(image, str)
                 and re.fullmatch(re.escape(registry + '/' + module) + r'@sha256:[0-9a-f]{64}', image) is not None)
        code = summary.get('mavenExitCode')
        return (observed.get('succeeded') is True and observed.get('commit') == revision and built
                and type(code) is int and code == 0)
    if 'listingVerified' in summary:
        # A disposition run passes only when it decided: Maven exited 0, the
        # listing's sentinel matched and the outcome is not_affected or
        # affected. An undetermined or missing outcome fails the run.
        code = summary.get('mavenExitCode')
        return (observed.get('succeeded') is True and observed.get('commit') == revision
                and type(code) is int and code == 0 and summary.get('listingVerified') is True
                and summary.get('outcome') in ('not_affected', 'affected'))
    if 'applied' in summary:
        # maven-update passes only when the plan applied and Maven verified it
        # with tests: exit code 0, at least one test report and test, no
        # failure or error, and a complete report scan (reportsTruncated; a
        # trimmed edits echo is bound by diffSHA256 and does not matter). A
        # pom-level testFailureIgnore or skipTests exits 0, so the code alone
        # is not enough.
        code = summary.get('mavenExitCode')
        counts = {k: summary.get(k) for k in ('reports', 'tests', 'failures', 'errors')}
        return (observed.get('succeeded') is True and observed.get('commit') == revision and summary.get('applied') is True
                and type(code) is int and code == 0 and all(type(v) is int for v in counts.values())
                and counts['reports'] > 0 and counts['tests'] > 0 and counts['failures'] == 0 and counts['errors'] == 0
                and summary.get('reportsTruncated') is False)
    if 'complete' in summary:
        # An audit passes when it completed; findings are its output, not a failure.
        return observed.get('succeeded') is True and observed.get('commit') == revision and summary.get('complete') is True
    code = summary.get('mavenExitCode', summary.get('npmExitCode'))
    return observed.get('succeeded') is True and observed.get('commit') == revision and type(code) is int and code == 0


def summarize(pipeline_run_object):
    status = pipeline_run_object.get('status', {})
    condition = next((c for c in status.get('conditions', []) if c.get('type') == 'Succeeded'), {})
    results = {r.get('name'): r.get('value') for r in status.get('results', [])}
    summary = None
    if isinstance(results.get('summary'), str) and len(results['summary']) <= 4096:
        try:
            summary = json.loads(results['summary'])
        except ValueError:
            summary = None
    meta = pipeline_run_object.get('metadata', {})
    observed = {'pipelineRun': meta.get('namespace', '') + '/' + meta.get('name', ''), 'uid': meta.get('uid'),
                'succeeded': {'True': True, 'False': False}.get(condition.get('status')),
                'reason': condition.get('reason'), 'commit': results.get('commit'), 'summary': summary}
    if meta.get('labels', {}).get('ai-sdlc.io/pipeline') == 'ai-sdlc-maven-image':
        image = results.get('image')
        observed['image'] = image if isinstance(image, str) and len(image) <= 300 else None
        observed['sbom'] = sbom_results(results)
    return observed


def sbom_results(results):
    """The image run's CycloneDX SBOM facts (oci-image-append sbom and attach
    steps): the referrer, the document's SHA-256 and its component count, or
    None when any of them is absent or malformed (runs before the SBOM step)."""
    reference, sha256, components = (results.get(k) for k in ('sbom', 'sbom-sha256', 'sbom-components'))
    if not (isinstance(reference, str) and len(reference) <= 300 and re.fullmatch(r'[^@\s]+@sha256:[0-9a-f]{64}', reference)
            and isinstance(sha256, str) and re.fullmatch('sha256:[0-9a-f]{64}', sha256)
            and isinstance(components, str) and re.fullmatch('0|[1-9][0-9]{0,8}', components)):
        return None
    return {'reference': reference, 'sha256': sha256, 'components': int(components)}


def cancel(kubectl, name):
    """Ask Tekton to stop a run; report whether the request was accepted."""
    try:
        result = run(kubectl + ['patch', 'pipelinerun.tekton.dev', name, '-n', tekton_ci_install.CI_NAMESPACE,
                                '--type', 'merge', '-p', '{"spec":{"status":"Cancelled"}}'],
                     capture_output=True, check=False, timeout=60)
    except subprocess.SubprocessError:
        return False
    return result.returncode == 0


def wait(kubectl, name, seconds, poll=10, sleep=time.sleep, clock=time.monotonic):
    deadline = clock() + seconds
    while True:
        try:
            result = run(kubectl + ['get', 'pipelinerun.tekton.dev', name, '-n', tekton_ci_install.CI_NAMESPACE, '-o', 'json'],
                         capture_output=True, check=False, timeout=60)
        except subprocess.TimeoutExpired:
            result = None  # A slow read is retried within the deadline.
        if result is not None and result.returncode == 0:
            observed = summarize(json.loads(result.stdout))
            if observed['succeeded'] is not None:
                return observed
        if clock() >= deadline:
            # Stop the run rather than leave candidate code running unobserved.
            if cancel(kubectl, name):
                raise ValueError('PipelineRun did not finish within the wait bound and was cancelled: ' + name)
            raise ValueError('PipelineRun did not finish within the wait bound; cancellation is NOT confirmed, '
                             'cancel it manually: ' + name)
        sleep(poll)


def connect(cluster, platform='kind'):
    """Kubectl for the owned cluster; refuses a cluster whose identity differs from its record."""
    import install
    state = Path(os.environ.get('XDG_STATE_HOME', Path.home() / '.local/state')) / 'ai-sdlc' / cluster
    if platform == 'openshift':
        import openshift_install
        marker = json.loads((state / openshift_install.MARKER).read_text())
        if marker.get('platform') != 'openshift' or marker.get('cluster') != cluster:
            raise ValueError('The OpenShift installation record does not match --cluster')
        kubectl = [install.tools(install.tool_cache(), ['kubectl'])['kubectl'], '--kubeconfig', state / 'kubeconfig',
                   '--context', marker['context']]
        uid = run(kubectl + ['get', 'namespace', 'kube-system', '-o', 'jsonpath={.metadata.uid}'], capture_output=True).stdout.strip()
        if not uid or uid != marker.get('clusterUID'):
            raise ValueError('The selected OpenShift cluster differs from the installation record')
        return kubectl
    marker = json.loads((state / 'ownership.json').read_text())
    kubectl = [install.tools(install.tool_cache(), ['kubectl'])['kubectl'], '--kubeconfig', state / 'kubeconfig',
               '--context', 'kind-' + cluster]
    uid = run(kubectl + ['get', 'namespace', 'kube-system', '-o', 'jsonpath={.metadata.uid}'], capture_output=True).stdout.strip()
    install.check_ownership(state / 'ownership.json', cluster, marker.get('provider'), uid)
    return kubectl


def sandbox_ready(cluster, minimum, run=run, kubectl=None):
    """Evidence that ./install.sh sandbox raised each node's per-scope task limit.

    A RuntimeClass from an earlier install leaves scopes at 307 tasks, where
    sandboxed Tekton pods die; the systemd default of every node that runs
    sandboxed pods (labelled ready by the installer; the single node of an
    older install without the label) must be at least the pod limit (or
    unlimited).
    """
    state = Path(os.environ.get('XDG_STATE_HOME', Path.home() / '.local/state')) / 'ai-sdlc' / cluster
    provider = json.loads((state / 'ownership.json').read_text()).get('provider')
    if provider not in ('docker', 'podman'):
        raise ValueError('Unknown kind provider in the ownership record')
    nodes = []
    if kubectl is not None:
        listed = run(kubectl + ['get', 'nodes', '-l', 'ai-sdlc.io/offline-runtime=ready', '-o', 'name'],
                     capture_output=True, timeout=60).stdout.split()
        nodes = [name.removeprefix('node/') for name in listed]
        if any(not re.fullmatch(re.escape(cluster) + r'-(control-plane|worker([2-9][0-9]*)?)', n) for n in nodes):
            raise ValueError('A node labelled ready is not a node of this kind cluster')
    for node in nodes or [cluster + '-control-plane']:
        shown = run([provider, 'exec', node, 'systemctl', 'show', '-p', 'DefaultTasksMax', '--value'],
                    capture_output=True, timeout=60).stdout.strip()
        if shown != 'infinity' and (not shown.isdigit() or int(shown) < minimum):
            raise ValueError('The kind node ' + node + ' still caps container scopes at ' + shown
                             + ' tasks; re-run ./install.sh sandbox')


def require_runtime_class(kubectl, name):
    if run(kubectl + ['get', 'runtimeclass', name, '-o', 'name'], capture_output=True, check=False).returncode != 0:
        raise ValueError('RuntimeClass ' + name + ' is absent; install it with ./install.sh sandbox (kind) or provide it '
                         'as the cluster administrator (OpenShift)')


def module_entry(project, module, allow_unverified):
    entry = project['modules'].get(module)
    if entry is None:
        raise ValueError('Module is not in the project catalog')
    if entry['status'] == 'pending':
        raise ValueError('Module is pending: ' + entry['note'])
    if entry['status'] == 'unverified' and not allow_unverified:
        raise ValueError('Module is unverified; pass --allow-unverified to run it: ' + entry['note'])
    return entry


def render_from_args(args, project, browser=None):
    """Render the run the arguments name; browser, when not None, overrides
    the catalog's choice of the -browser variant (render_runs uses it)."""
    repository = args.repository or (project or {}).get('repository')
    if not repository:
        raise ValueError('Name --repository or a --project catalog')
    if project and repository != project['repository']:
        raise ValueError('Repository differs from the project catalog')
    runtime_class = args.runtime_class
    if args.pipeline == 'npm-lock-update':
        if project and args.directory not in project.get('npmDirectories', []):
            raise ValueError('npm directory is not in the project catalog')
        return npm_lock_update(repository, args.revision, args.directory, args.mode, args.package or [],
                               args.registry_url)
    if args.pipeline == 'dependency-audit':
        declared = (project.get('npmDirectories', []) if args.ecosystem == 'npm' else list(project['modules'])) if project else []
        if project and args.directory not in declared:
            raise ValueError('Audit target is not a catalog ' + ('npm directory' if args.ecosystem == 'npm' else 'Maven module'))
        return dependency_audit(repository, args.revision, args.ecosystem, args.directory, args.registry_url,
                                args.maven_mirror_url)
    if args.pipeline == 'maven-update':
        if project is None:
            raise ValueError('maven-update needs the project catalog (its module services and Maven arguments)')
        plan = update_plan(args.plan, args.marker_file)
        module = json.loads(plan)['module']
        if args.module not in ('.', module):
            raise ValueError('--module differs from the module the plan names')
        entry = module_entry(project, module, args.allow_unverified)
        services = args.services.split(',') if args.services else entry['services']
        maven_args = args.maven_arg if args.maven_arg is not None else entry['mavenArgs']
        return maven_update_run(repository, args.revision, plan, services, maven_args, bool(entry.get('browser', False)))
    if args.pipeline == 'maven-dependency-disposition':
        if project is None:
            raise ValueError('maven-dependency-disposition needs the project catalog (its modules and base branch)')
        issue, advisory = disposition_issue(args.issue_file)
        module = advisory['module']
        if args.module not in ('.', module):
            raise ValueError('--module differs from the module the advisory names')
        module_entry(project, module, args.allow_unverified)
        return maven_dependency_disposition_run(repository, args.revision, module, issue, disposition_timestamp())
    entry = module_entry(project, args.module, args.allow_unverified) if project else None
    services = args.services.split(',') if args.services else (entry['services'] if entry else ['none'])
    maven_args = args.maven_arg if args.maven_arg is not None else (entry['mavenArgs'] if entry else [])
    if browser is None:
        browser = bool(entry and entry.get('browser', False))
    if args.pipeline == 'maven-build-test':
        return maven_build_test(repository, args.revision, args.module, services, maven_args, runtime_class, browser)
    if args.pipeline == 'maven-image':
        if args.services or args.maven_arg is not None:
            raise ValueError('maven-image packages with fixed arguments and no services')
        selection = image_selection(getattr(args, 'delivery_registry', 'zot'),
                                    getattr(args, 'delivery_namespace', 'ai-sdlc-production'), getattr(args, 'platform', 'kind'))
        address = args.registry_address
        if address is None and selection['mode'] == 'internal':
            address = selection['host']
        return maven_image(repository, args.revision, image_name(args), args.base_image or '', address or '',
                           runtime_class, selection, args.module)
    return maven_dependencies(repository, args.revision, args.module, services, maven_args, args.maven_mirror_url, browser,
                              resolution=getattr(args, 'resolution', 'verify'))


def render_runs(args, project):
    """The runs to create, in order. A browser module's cache fill is two
    runs: the plain fill (Maven image), then the browser fill (Playwright
    image). Each image's Maven resolves its own default lifecycle plugins
    (jar, install, clean) into the shared cache: build-test of the module runs
    in the Playwright image, while maven-image packages it offline in the
    Maven image, so the cache must hold both sets."""
    if args.pipeline == 'maven-dependencies' and project is not None:
        entry = module_entry(project, args.module, args.allow_unverified)
        if entry.get('browser', False):
            return [render_from_args(args, project, browser=False), render_from_args(args, project, browser=True)]
    return [render_from_args(args, project)]


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument('pipeline', choices=['maven-build-test', 'maven-dependencies', 'npm-lock-update', 'dependency-audit', 'maven-image',
                                             'maven-update', 'maven-dependency-disposition'])
    parser.add_argument('--cluster', default='ai-sdlc')
    parser.add_argument('--project', type=Path, help='Catalog, for example ' + str((PROJECTS / 'quarkus-super-heroes.json').relative_to(ROOT)))
    parser.add_argument('--repository', help='owner/name; defaults to the catalog repository')
    parser.add_argument('--revision', help='Full 40-character commit SHA; maven-dependencies, maven-update, maven-dependency-disposition and maven-image default to the base-branch head')
    parser.add_argument('--module', default='.')
    parser.add_argument('--services', help='Comma-separated services; defaults to the catalog entry or none')
    parser.add_argument('--maven-arg', action='append', default=None, help='Extra Maven switch; replaces the catalog arguments')
    parser.add_argument('--maven-mirror-url', default='', help='maven-dependencies: Maven proxy URL; dependency-audit (maven): Maven registry, Central or the proxy')
    parser.add_argument('--resolution', choices=RESOLUTIONS, default='verify',
                        help='maven-dependencies: verify runs the module tests (failures ignored); no-tests skips the '
                             'test phase by default and resolves test-time artifacts explicitly (compile and package '
                             'still run the build plugins the POM binds)')
    parser.add_argument('--directory', help='npm-lock-update: directory with package-lock.json; dependency-audit: the target directory or module')
    parser.add_argument('--ecosystem', choices=['npm', 'maven'], help='dependency-audit: npm or maven')
    parser.add_argument('--mode', default='update', choices=['update', 'audit-fix'])
    parser.add_argument('--package', action='append', help='npm-lock-update update mode: a package name (npm update takes no versions)')
    parser.add_argument('--registry-url', default='', help='npm-lock-update: registry or proxy URL')
    parser.add_argument('--plan', help='maven-update: the JSON object of a maven-update marker, exactly as the marker carries it')
    parser.add_argument('--marker-file', help='maven-update: a file, such as an intake issue body, holding the one maven-update marker line')
    parser.add_argument('--issue-file', help='maven-dependency-disposition: the issue body (UTF-8, at most 16384 characters) '
                                             'that names the dependency advisory and its module')
    parser.add_argument('--allow-unverified', action='store_true', help='Run a catalog module whose status is unverified')
    parser.add_argument('--image', help='maven-image: the image repository name, one lowercase path segment; '
                                        'defaults to --module, and is required for a root module (--module .)')
    parser.add_argument('--base-image', help='maven-image: runtime base, ' + DELIVERY_REGISTRY + '/<name>@sha256:<digest>')
    parser.add_argument('--registry-address', help='maven-image: delivery registry Service cluster IP and port (IPv4:port); '
                                                   'internal: the integrated registry host (the default)')
    parser.add_argument('--delivery-registry', choices=IMAGE_REGISTRIES, default='zot',
                        help='maven-image: zot (default) or internal, the OpenShift integrated registry (--platform openshift)')
    parser.add_argument('--delivery-namespace', default='ai-sdlc-production',
                        help='maven-image internal: the delivery namespace whose integrated registry repositories hold the images')
    parser.add_argument('--runtime-class', default=SANDBOX, help='maven-build-test, maven-image: sandbox RuntimeClass (default ai-sdlc-offline; on openshift the installation\'s --runtime-class)')
    parser.add_argument('--platform', choices=PLATFORMS, default='kind', help='kind (default) or openshift: an installation of ./install.sh local --platform openshift --tekton-ci')
    parser.add_argument('--wait', type=int, default=0, metavar='SECONDS', help='Wait up to SECONDS for completion (0: do not wait)')
    args = parser.parse_args(argv)
    if not re.fullmatch(r'[a-z][a-z0-9-]{0,35}', args.cluster) or not 0 <= args.wait <= 7200:
        raise ValueError('Invalid cluster name or wait bound')
    project = load_project(args.project) if args.project else None
    if args.pipeline != 'maven-update' and (args.plan is not None or args.marker_file is not None):
        raise ValueError('--plan and --marker-file apply to maven-update only')
    if args.pipeline != 'maven-dependency-disposition' and args.issue_file is not None:
        raise ValueError('--issue-file applies to maven-dependency-disposition only')
    if args.pipeline == 'maven-dependency-disposition' and args.issue_file is None:
        raise ValueError('maven-dependency-disposition needs --issue-file')
    if args.pipeline in ('maven-dependencies', 'maven-update', 'maven-dependency-disposition'):
        # maven-dependencies writes the shared cache; maven-update and
        # maven-dependency-disposition run the module's build extensions with
        # the repository manager's egress: trusted inputs only.
        if project is None:
            raise ValueError(args.pipeline + ' needs the project catalog to name its base branch')
        if args.pipeline == 'maven-update':
            # Refuse a malformed plan before reading GitHub.
            update_plan(args.plan, args.marker_file)
        if args.pipeline == 'maven-dependency-disposition':
            disposition_issue(args.issue_file)
        head = base_head(project['repository'], project['baseBranch'])
        args.revision = args.revision or head
        if args.revision != head:
            raise ValueError(args.pipeline + ' must use the current base-branch head')
    if args.pipeline != 'maven-image' and (args.delivery_registry != 'zot' or args.delivery_namespace != 'ai-sdlc-production'
                                           or args.image is not None):
        raise ValueError('--image, --delivery-registry and --delivery-namespace apply to maven-image only')
    if args.pipeline == 'maven-image' and not args.revision:
        if project is None:
            raise ValueError('maven-image needs --revision or the project catalog to name its base branch')
        args.revision = base_head(project['repository'], project['baseBranch'])
    if not args.revision:
        raise ValueError('--revision is required')
    if args.pipeline in ('npm-lock-update', 'dependency-audit') and not args.directory:
        raise ValueError('--directory is required')
    if args.pipeline == 'dependency-audit' and not args.ecosystem:
        raise ValueError('--ecosystem is required')
    runs = [for_platform(r, args.platform) for r in render_runs(args, project)]
    if len(runs) > 1 and not args.wait:
        # The fills write one cache: the second starts only after the first passed.
        raise ValueError('A browser module fills the cache twice (plain, then browser); pass --wait')
    kubectl = connect(args.cluster, args.platform) if args.platform != 'kind' else connect(args.cluster)
    if args.pipeline in ('maven-update', 'maven-dependency-disposition'):
        require_repository_manager(kubectl)
    if 'taskRunSpecs' in runs[0]['spec']:
        require_runtime_class(kubectl, args.runtime_class)
        if args.platform == 'kind':
            # The scope limit must reach the pod limit, so the pod bound is what holds.
            pods = json.loads((ROOT / 'runtime/k8s/deploy/local/offline-runtime/kubelet-pods.json').read_text())
            sandbox_ready(args.cluster, pods['podPidsLimit'], kubectl=kubectl)
    # The installation's --storage-class (docs/operations/storage.md): the
    # source claims take it, as the controllers' runs do, so a cluster
    # without a default StorageClass still binds them.
    import install
    import storage_options
    runs = [storage_options.with_workspace_class(r, storage_options.installed_class(run, kubectl, install.NAMESPACE))
            for r in runs]
    if len(runs) == 1:
        return create_and_report(kubectl, runs[0], args)
    observations = []
    for rendered in runs:
        observed = create_and_wait(kubectl, rendered, args)
        observations.append(observed)
        if not observed['passed']:
            break
    ok = len(observations) == len(runs) and all(o['passed'] for o in observations)
    print(json.dumps({'runs': observations, 'passed': ok}, indent=2))
    return 0 if ok else 1


def create(kubectl, rendered):
    result = run(kubectl + ['create', '-o', 'json', '-f', '-'], input=json.dumps(rendered), capture_output=True, check=False)
    if result.returncode != 0:
        # The rendered run carries no credential; show the API's reason (for
        # example an admission denial), bounded to one line.
        lines = result.stderr.strip().splitlines()
        raise ValueError('PipelineRun creation refused: ' + (lines[-1][:300] if lines else 'no reason given'))
    created = json.loads(result.stdout)
    print('Created ' + tekton_ci_install.CI_NAMESPACE + '/' + created['metadata']['name'], file=sys.stderr)
    return created


def image_name(args):
    """maven-image: the image repository, --image or else the module."""
    return getattr(args, 'image', None) or args.module


def image_registry(args):
    """The registry an image run must report its image in."""
    if getattr(args, 'pipeline', None) != 'maven-image':
        return DELIVERY_REGISTRY
    return image_selection(getattr(args, 'delivery_registry', 'zot'), getattr(args, 'delivery_namespace', 'ai-sdlc-production'),
                           getattr(args, 'platform', 'kind'))['registry']


def create_and_wait(kubectl, rendered, args):
    observed = wait(kubectl, create(kubectl, rendered)['metadata']['name'], args.wait)
    observed['passed'] = passed(observed, args.revision, image_registry(args),
                                image_name(args) if getattr(args, 'pipeline', None) == 'maven-image' else None)
    return observed


def create_and_report(kubectl, rendered, args):
    if not args.wait:
        print(json.dumps(summarize(create(kubectl, rendered)), indent=2))
        return 0
    observed = create_and_wait(kubectl, rendered, args)
    print(json.dumps(observed, indent=2))
    return 0 if observed['passed'] else 1


if __name__ == '__main__':
    try:
        sys.exit(main())
    except (ValueError, OSError, subprocess.SubprocessError) as error:
        print('Tekton CI run failed: ' + str(error), file=sys.stderr)
        sys.exit(1)
