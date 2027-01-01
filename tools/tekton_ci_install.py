#!/usr/bin/env python3
"""Install pinned Tekton Pipelines and the reviewed Maven CI into an owned kind cluster.

Opt-in through `./install.sh local --tekton-ci` (docs/operations/tekton-ci.md).
Desired state lives under runtime/k8s/deploy/tekton-ci/. The upstream release
manifest is downloaded once, bounded and verified against its recorded SHA-256
and image digests before anything is applied. Every applied object carries the
installation's cluster UID; an existing Tekton installation without that mark
is never adopted. Re-application is idempotent server-side apply under one
field manager that never forces ownership conflicts. Omitting the option later
does not uninstall anything: deleting Tekton's CRDs deletes every run, so
removal is a deliberate operator step.

On OpenShift (platform 'openshift', epic #1141) the OpenShift Pipelines
operator provides Tekton: nothing upstream is downloaded or applied, and
openshift_pipelines_preflight only reads that the operator's installation is
present and hardened. The catalog is rendered for OpenShift by
openshift_ci_files (cluster DNS, SCC-assigned identities, the sandbox
RuntimeClass and placement the admission policy admits, OpenShift's
administrator group and CA bundle publishers). `./install.sh local
--platform openshift --tekton-ci` applies that rendering (install_openshift)
after the preflight passes; the operator's configuration is changed only
with --configure-openshift-pipelines (configure_openshift_pipelines, one
idempotent TektonConfig merge patch of the reviewed keys), otherwise the
preflight prints the patch for the administrator. `plan --platform openshift`
stays offline and also reports the OLM prerequisites (openshift_prerequisites)
(docs/operations/openshift.md#tekton-ci-on-openshift).
"""
import copy
import hashlib
import json
import os
from pathlib import Path
import re
import shlex
import subprocess
import tempfile
import sys
import time
import urllib.request

import delivery_registry
import openshift_manifests

ROOT = Path(__file__).resolve().parents[1]
DESIRED = ROOT / 'runtime/k8s/deploy/tekton-ci'
CI_DIR = DESIRED / 'ci'
CI_FILES = ('namespace.yaml', 'serviceaccount.yaml', 'admission-policy.yaml', 'network-policy.yaml', 'resourcequota.yaml',
            'task-source-checkout.yaml', 'task-apply-candidate.yaml', 'task-maven-build-test.yaml', 'task-maven-dependencies.yaml',
            'task-npm-lock-update.yaml', 'task-dependency-audit.yaml', 'task-oci-image-append.yaml', 'pipeline-maven-build-test.yaml',
            'pipeline-maven-dependencies.yaml', 'pipeline-npm-lock-update.yaml', 'pipeline-dependency-audit.yaml',
            'pipeline-maven-image.yaml', 'pipeline-maven-build-test-browser.yaml', 'pipeline-maven-dependencies-browser.yaml',
            'task-maven-dependency-overlay.yaml', 'task-dependency-overlay-claim.yaml', 'pipeline-maven-dependency-overlay.yaml',
            'pipeline-maven-dependency-cache.yaml', 'task-maven-update.yaml', 'pipeline-maven-update.yaml',
            'pipeline-maven-update-browser.yaml', 'task-maven-dependency-disposition.yaml',
            'pipeline-maven-dependency-disposition.yaml')
TASKS = ('source-checkout', 'apply-candidate', 'maven-build-test', 'maven-dependencies', 'npm-lock-update', 'dependency-audit',
         'oci-image-append', 'maven-dependency-overlay', 'dependency-overlay-claim', 'maven-update',
         'maven-dependency-disposition')
# The reviewed catalog pipelines.
PIPELINES = ('ai-sdlc-maven-build-test', 'ai-sdlc-maven-dependencies', 'ai-sdlc-npm-lock-update', 'ai-sdlc-dependency-audit',
             'ai-sdlc-maven-image', 'ai-sdlc-maven-build-test-browser', 'ai-sdlc-maven-dependencies-browser',
             'ai-sdlc-maven-dependency-overlay', 'ai-sdlc-maven-dependency-cache', 'ai-sdlc-maven-update',
             'ai-sdlc-maven-update-browser', 'ai-sdlc-maven-dependency-disposition')
# The maven step of maven-build-test and maven-dependencies runs in the Task's
# step-image parameter: the Maven image by default, or the factory's
# playwright-java toolchain image (JDK 25, Maven and Chromium in
# /ms-playwright for browser UI tests) that the -browser pipelines pin. These
# are the only reviewed values; the admission policy
# ai-sdlc-ci-taskrun-step-images admits exactly these, and ci_manifests
# refuses desired state that disagrees. Switching the browser image changes
# BROWSER_IMAGE, both -browser pipelines and that policy together.
# BROWSER_IMAGE is the signed main publication of
# runtime/k8s/components/playwright-java (containers run 47587693203, main
# a643b452), resolved with tools/install_images.py --include-toolchain; it
# is also the quarkus UI-tests example's verification.image.
MAVEN_IMAGE = 'docker.io/library/maven@sha256:93b8a14ea2f412782e4e842651273b4d903e35cc496284f178fbbe2d67d00976'
BROWSER_IMAGE = 'quay.io/os-santiago/ai-sdlc@sha256:fe07d3e8cf9489245d02854c9830a8b9c5c688005669210512911ba37d2be849'
STEP_IMAGES = (MAVEN_IMAGE, BROWSER_IMAGE)
STEP_IMAGE_REFERENCE = '$(params.step-image)'
STEP_IMAGE_TASKS = ('task-maven-build-test.yaml', 'task-maven-dependencies.yaml', 'task-maven-update.yaml')
BROWSER_PIPELINES = ('pipeline-maven-build-test-browser.yaml', 'pipeline-maven-dependencies-browser.yaml',
                     'pipeline-maven-update-browser.yaml')
# The dependency cache pipeline (issue #1057) pins the browser image on the
# browser fill of each of its module slots.
CACHE_PIPELINE_FILE, CACHE_PIPELINE_SLOTS = 'pipeline-maven-dependency-cache.yaml', 8
# A step-image parameter entry and its value: a Task default or a Pipeline task's value.
STEP_IMAGE_PARAM = re.compile(r'^\s*- name: step-image\n(?:\s+type: string\n)?\s+(default|value): (\S+)\s*$', re.M)
STEP_IMAGE_POLICY = re.compile(r"p\.value in \[([^\]]*)\]")
CI_NAMESPACE = 'ai-sdlc-ci'
FIELD_MANAGER = 'ai-sdlc-tekton-ci'
OWNER_ANNOTATION = 'ai-sdlc.io/cluster-uid'
OWNER_LABEL = 'ai-sdlc.io/tekton-ci'
IMAGE_LINE = re.compile(r'^\s*(?:-\s*)?image:\s*(\S+)\s*$', re.M)
PINNED_IMAGE = re.compile(r'[a-z0-9.-]+(?::[0-9]+)?/[a-z0-9._/-]+(?::[A-Za-z0-9._-]+)?@sha256:[a-f0-9]{64}')
ADMISSION_ATTEMPTS = 30
# Cluster-scoped CI objects (the admission policy) carry this name prefix.
CI_CLUSTER_PREFIX = 'ai-sdlc-ci-'
CACHE_PREFIX = 'ai-sdlc-ci-maven-cache-'
CACHE_SIZE = '8Gi'
REPOSITORY = re.compile(r'[a-z0-9][a-z0-9._-]{0,99}/[a-z0-9][a-z0-9._-]{0,99}')
# The longest repository REPOSITORY admits (owner and name of 100 each).
REPOSITORY_LENGTH = 201
# The candidate and fetch pod quotas of resourcequota.yaml, by object name.
QUOTAS = {'candidate': 'ai-sdlc-ci-candidate-pods', 'fetch': 'ai-sdlc-ci-fetch-pods'}
DEFAULT_PODS = {'candidate': 1, 'fetch': 1}
MAX_PODS = 32


def cache_claim(repository):
    """One Maven cache claim per repository, named from its digest.

    A run can bind only the claim derived from its own repository, and only
    claims the installer created exist, so one repository's dependencies never
    serve another's build. tools/tekton_ci_run.py and internal/tektontasks
    derive the same name."""
    if not REPOSITORY.fullmatch(repository) or any(p in ('.', '..') for p in repository.split('/')):
        raise ValueError('Tekton CI cache repositories must be lowercase owner/name')
    return CACHE_PREFIX + hashlib.sha256(repository.encode()).hexdigest()[:16]


def cache_claims(repositories, storage_class=None, access_mode=None):
    """Node-local ReadWriteOnce claims by default; with a shared
    (ReadWriteMany) class, claims every sandbox node can mount. access_mode
    ReadWriteOnce keeps a named class single-node (--storage-class without a
    shared class, docs/operations/storage.md)."""
    if access_mode not in (None, 'ReadWriteOnce', 'ReadWriteMany') or (access_mode and not storage_class):
        raise ValueError('Tekton CI cache claims take ReadWriteOnce or ReadWriteMany with a StorageClass')
    access_mode = access_mode or ('ReadWriteMany' if storage_class else 'ReadWriteOnce')
    spec = {'accessModes': [access_mode],
            'resources': {'requests': {'storage': CACHE_SIZE}}}
    if storage_class:
        spec['storageClassName'] = storage_class
    return [{'apiVersion': 'v1', 'kind': 'PersistentVolumeClaim',
             'metadata': {'name': cache_claim(r), 'namespace': CI_NAMESPACE,
                          'labels': {'app.kubernetes.io/part-of': 'ai-sdlc'},
                          'annotations': {'ai-sdlc.io/repository': r}},
             'spec': dict(spec)}
            for r in sorted(set(repositories))]


def digest(raw):
    return hashlib.sha256(raw).hexdigest()


def lockfile():
    raw = (DESIRED / 'upstream.lock.json').read_bytes()
    lock = json.loads(raw)
    release = lock.get('release', '')
    keys = {'version', 'release', 'url', 'sha256', 'bytes', 'maxBytes', 'images', 'namespaces',
            'customResourceDefinitions', 'requiredDeployments'}
    if (set(lock) != keys or lock['version'] != 1
            or not re.fullmatch(r'v[0-9]+\.[0-9]+\.[0-9]+', release)
            or lock['url'] != 'https://github.com/tektoncd/pipeline/releases/download/' + release + '/release.yaml'
            or not re.fullmatch(r'[a-f0-9]{64}', lock['sha256'])
            or type(lock['maxBytes']) is not int or not 0 < lock['maxBytes'] <= 8 * 1024 * 1024
            or type(lock['bytes']) is not int or not 0 < lock['bytes'] <= lock['maxBytes']):
        raise ValueError('Unsupported Tekton release lock')
    image = re.compile(r'ghcr\.io/tektoncd/pipeline/[a-z]+-[a-f0-9]{32}:' + re.escape(release) + r'@sha256:[a-f0-9]{64}')
    if not lock['images'] or lock['images'] != sorted(set(lock['images'])) or not all(image.fullmatch(i) for i in lock['images']):
        raise ValueError('Tekton release images must be unique, sorted and pinned by digest')
    for key, pattern in (('namespaces', r'tekton-[a-z-]+'),
                         ('customResourceDefinitions', r'[a-z]+\.(?:resolution\.)?tekton\.dev'),
                         ('requiredDeployments', r'tekton-[a-z-]+/tekton-[a-z-]+')):
        values = lock[key]
        if not values or values != sorted(set(values)) or not all(re.fullmatch(pattern, v) for v in values):
            raise ValueError('Invalid Tekton inventory: ' + key)
    if {d.split('/')[0] for d in lock['requiredDeployments']} - set(lock['namespaces']):
        raise ValueError('Required Tekton deployments must live in owned namespaces')
    return lock, digest(raw)


def configuration():
    raw = (DESIRED / 'configuration.json').read_bytes()
    config = json.loads(raw)
    maps = config.get('configMaps')
    if set(config) != {'version', 'configMaps'} or config['version'] != 1 or not isinstance(maps, dict) or not maps:
        raise ValueError('Unsupported Tekton configuration')
    for name, data in maps.items():
        if (not re.fullmatch(r'tekton-[a-z-]+/[a-z-]+', name) or not isinstance(data, dict) or not data
                or not all(isinstance(k, str) and isinstance(v, str) for k, v in data.items())):
            raise ValueError('Invalid Tekton configuration entry: ' + name)
    flags = maps.get('tekton-pipelines/feature-flags', {})
    # Restricted Pod Security and the read-only root filesystem for Tekton's
    # injected containers, and only installed definitions (no inline specs).
    for key in ('set-security-context', 'set-security-context-read-only-root-filesystem'):
        if flags.get(key) != 'true':
            raise ValueError('Tekton configuration must harden injected containers: ' + key)
    if set(flags.get('disable-inline-spec', '').split(',')) != {'pipeline', 'pipelinerun', 'taskrun'}:
        raise ValueError('Tekton configuration must refuse inline pipeline and task specifications')
    # The catalog's service sidecars exit at once when not selected or when
    # stopped (#1172); Tekton counts a terminated sidecar as ready only with
    # classic sidecars. Native Kubernetes sidecars would restart them.
    if flags.get('enable-kubernetes-sidecar') != 'false':
        raise ValueError('Tekton configuration must keep classic sidecars: enable-kubernetes-sidecar')
    return config, digest(raw)


def ci_manifests(platform='kind', **options):
    """Return the reviewed CI manifest bytes after checking every image is
    pinned. On kind these are the committed bytes; on OpenShift the
    openshift_ci_files rendering of them (options are its keyword arguments)."""
    if sorted(p.name for p in CI_DIR.iterdir()) != sorted(CI_FILES):
        raise ValueError('Unexpected Tekton CI desired-state files')
    raw = {name: (CI_DIR / name).read_bytes() for name in CI_FILES}
    if platform == 'openshift':
        raw = {name: text.encode() for name, text in
               openshift_ci_files({name: data.decode('utf-8') for name, data in raw.items()}, **options).items()}
    elif platform != 'kind' or options:
        raise ValueError('Tekton CI desired state renders for kind or openshift only')
    for name, data in raw.items():
        for image in IMAGE_LINE.findall(data.decode('utf-8')):
            if image == STEP_IMAGE_REFERENCE and name in STEP_IMAGE_TASKS:
                continue
            if not PINNED_IMAGE.fullmatch(image):
                raise ValueError('Tekton CI image must be pinned by digest: ' + name)
    check_step_images({name: data.decode('utf-8') for name, data in raw.items()})
    return raw, digest(b''.join(name.encode() + b'\0' + raw[name] for name in CI_FILES))


def check_step_images(texts):
    """The step-image parameter takes only the reviewed images: each Task that
    uses it defaults to the Maven image, only the -browser pipelines set it
    (to BROWSER_IMAGE), and the TaskRun admission policy admits exactly
    STEP_IMAGES."""
    for name, text in texts.items():
        found = STEP_IMAGE_PARAM.findall(text)
        if text.count('- name: step-image') != len(found):
            raise ValueError('Unreadable step-image parameter: ' + name)
        if name in STEP_IMAGE_TASKS:
            expected = [('default', MAVEN_IMAGE)]
        elif name in BROWSER_PIPELINES:
            expected = [('value', BROWSER_IMAGE)]
        elif name == CACHE_PIPELINE_FILE:
            expected = [('value', BROWSER_IMAGE)] * CACHE_PIPELINE_SLOTS
        else:
            expected = []
        if found != expected:
            raise ValueError('step-image must be the reviewed image: ' + name)
    policy = STEP_IMAGE_POLICY.findall(texts['admission-policy.yaml'])
    if len(policy) != 1 or sorted(re.findall(r"'([^']*)'", policy[0])) != sorted(STEP_IMAGES):
        raise ValueError('The TaskRun admission policy must admit exactly the reviewed step images')


def verify_release(raw, lock):
    if len(raw) != lock['bytes'] or digest(raw) != lock['sha256']:
        raise ValueError('Tekton release integrity check failed')
    text = raw.decode('utf-8')
    found = sorted(set(re.findall(r'ghcr\.io/tektoncd/[^\s"\',]+', text)))
    if found != lock['images']:
        raise ValueError('Tekton release image references differ from the lock')
    for image in IMAGE_LINE.findall(text):
        if not PINNED_IMAGE.fullmatch(image.strip('"\'')):
            raise ValueError('Tekton release container image is not pinned by digest')
    return text


def fetch_release(cache, lock, opener=urllib.request.urlopen):
    """Return verified release bytes from the cache or one bounded download."""
    cache.mkdir(parents=True, exist_ok=True)
    target = cache / ('tekton-pipeline-' + lock['release'] + '.yaml')
    if target.exists():
        raw = target.read_bytes()
        if len(raw) == lock['bytes'] and digest(raw) == lock['sha256']:
            return raw
    with opener(lock['url'], timeout=120) as response:
        raw = response.read(lock['maxBytes'] + 1)
    if len(raw) > lock['maxBytes']:
        raise ValueError('Tekton release exceeds its size bound')
    verify_release(raw, lock)
    with tempfile.NamedTemporaryFile(dir=cache, delete=False) as tmp:
        tmp.write(raw)
        temporary = Path(tmp.name)
    temporary.replace(target)
    return raw


def objects(run, kubectl, raw):
    """Convert manifests to JSON with kubectl's own parser (the installer is stdlib-only)."""
    result = run(kubectl + ['create', '--dry-run=client', '-o', 'json', '-f', '-'],
                 input=raw if isinstance(raw, str) else raw.decode('utf-8'), capture_output=True)
    # kubectl prints one JSON document per object, concatenated.
    decoder, text, position, items = json.JSONDecoder(), result.stdout, 0, []
    while True:
        while position < len(text) and text[position].isspace():
            position += 1
        if position == len(text):
            break
        document, position = decoder.raw_decode(text, position)
        items.extend(document['items'] if isinstance(document, dict) and document.get('kind') == 'List' else [document])
    if not items or any(not isinstance(i, dict) or not i.get('kind') or not i.get('metadata', {}).get('name') for i in items):
        raise ValueError('Unexpected manifest conversion result')
    return items


def key(item):
    meta = item['metadata']
    return item['kind'], meta.get('namespace', ''), meta['name']


def own(items, cluster_uid):
    for item in items:
        meta = item['metadata']
        meta.setdefault('annotations', {})[OWNER_ANNOTATION] = cluster_uid
        meta.setdefault('labels', {})[OWNER_LABEL] = 'owned'
    return items


def desired_tekton(items, lock, config, cluster_uid, pod_template=None):
    names = {key(i) for i in items}
    expected = ({('Namespace', '', n) for n in lock['namespaces']}
                | {('CustomResourceDefinition', '', n) for n in lock['customResourceDefinitions']}
                | {('Deployment',) + tuple(d.split('/')) for d in lock['requiredDeployments']})
    if not expected <= names:
        raise ValueError('Tekton release lacks the locked inventory')
    for item in items:
        kind, namespace, name = key(item)
        if kind == 'Namespace' and name not in lock['namespaces']:
            raise ValueError('Tekton release creates an unlocked namespace')
        if namespace and namespace not in lock['namespaces']:
            raise ValueError('Tekton release writes outside its locked namespaces')
        if kind == 'Deployment':
            pod = item['spec']['template']['spec']
            for container in pod.get('initContainers', []) + pod.get('containers', []):
                if container.get('image') not in lock['images']:
                    raise ValueError('Tekton deployment image differs from the lock')
    by_name = {item['metadata'].get('namespace', '') + '/' + item['metadata']['name']: item
               for item in items if item['kind'] == 'ConfigMap'}
    for name, overrides in config['configMaps'].items():
        target = by_name.get(name)
        if target is None:
            raise ValueError('Tekton configuration targets an unknown ConfigMap: ' + name)
        data = target.setdefault('data', {})
        unknown = set(overrides) - set(data)
        if unknown:
            raise ValueError('Tekton configuration sets unknown keys: ' + ', '.join(sorted(unknown)))
        data.update(overrides)
    if pod_template is not None:
        # On a cluster with workers every task pod runs where build-test pods
        # can follow it (tools/kind_nodes.py tekton_pod_template). Tekton
        # merges a run's own pod template over this default.
        defaults = by_name.get('tekton-pipelines/config-defaults')
        if defaults is None:
            raise ValueError('Tekton release lacks config-defaults for the default pod template')
        defaults.setdefault('data', {})['default-pod-template'] = json.dumps(pod_template, sort_keys=True)
    return own(items, cluster_uid)


def desired_ci(items, cluster_uid):
    for item in items:
        kind, namespace, name = key(item)
        cluster_scoped = kind in ('ValidatingAdmissionPolicy', 'ValidatingAdmissionPolicyBinding', 'PriorityClass')
        if cluster_scoped and (namespace or not name.startswith(CI_CLUSTER_PREFIX)):
            raise ValueError('Cluster-scoped Tekton CI objects must be named ' + CI_CLUSTER_PREFIX + '*')
        if not cluster_scoped and ((kind == 'Namespace' and name != CI_NAMESPACE) or (kind != 'Namespace' and namespace != CI_NAMESPACE)):
            raise ValueError('Tekton CI resources must stay in ' + CI_NAMESPACE)
        if kind in ('Role', 'RoleBinding', 'ClusterRole', 'ClusterRoleBinding', 'Secret'):
            raise ValueError('Tekton CI desired state must not grant API access or carry Secrets')
        if kind == 'ServiceAccount' and item.get('automountServiceAccountToken') is not False:
            raise ValueError('The CI service account must not mount an API token')
    return own(items, cluster_uid)


def pod_quotas(candidate=None, fetch=None, workers=0, shared=False):
    """The reviewed pod quotas, one candidate and one fetch pod by default.
    With node-local caches they do not grow with workers: every CI pod runs
    on the one node that holds them (the single node, or the CI worker).
    With shared (ReadWriteMany) caches CI pods spread over the workers, and
    the defaults are one of each per worker."""
    nodes = max(1, workers) if shared else 1
    quotas = {'candidate': DEFAULT_PODS['candidate'] * nodes if candidate is None else candidate,
              'fetch': DEFAULT_PODS['fetch'] * nodes if fetch is None else fetch}
    if any(type(v) is not int or not 1 <= v <= MAX_PODS for v in quotas.values()):
        raise ValueError('Tekton CI pod quotas must be integers from 1 to %d' % MAX_PODS)
    return quotas


def installed_pod_quotas(run, kubectl, used_only=False):
    """The candidate and fetch pod quotas currently in the cluster (0 when
    Tekton CI is not installed). Omitting --tekton-ci later keeps them, so the
    node pid budget must cover them as well as any requested change. Lowering
    a quota does not stop pods already running, so each counts the larger of
    its hard limit and the pods it currently admits (status.used)."""
    raw = run(kubectl + ['get', 'resourcequota', '-n', CI_NAMESPACE, '--ignore-not-found', '-o', 'json'],
              capture_output=True).stdout
    items = json.loads(raw).get('items', []) if raw.strip() else []
    found = {role: 0 for role in QUOTAS}
    for item in items:
        role = next((r for r, name in QUOTAS.items() if name == item['metadata']['name']), None)
        pods = str(item.get('spec', {}).get('hard', {}).get('pods', '0'))
        used = str((item.get('status', {}).get('used') or {}).get('pods', '0'))
        if role is not None:
            if not pods.isdigit() or not used.isdigit():
                raise ValueError('Unexpected Tekton CI pod quota value')
            found[role] = int(used) if used_only else max(int(pods), int(used))
    return found


def apply_pod_quotas(items, quotas):
    """Set the committed candidate and fetch ResourceQuotas to the configured
    pod counts; the installer checked them against the node pid budget."""
    found = set()
    for item in items:
        if item['kind'] == 'ResourceQuota':
            role = next((r for r, name in QUOTAS.items() if name == item['metadata']['name']), None)
            if role is None or set(item['spec']['hard']) != {'pods'}:
                raise ValueError('Unexpected Tekton CI ResourceQuota')
            item['spec']['hard']['pods'] = str(quotas[role])
            found.add(role)
    if found != set(QUOTAS):
        raise ValueError('The Tekton CI candidate and fetch quotas are missing')
    return items


def require_ownership(run, kubectl, items, cluster_uid):
    """Refuse to adopt any existing namespace or cluster-scoped object this installation did not create.

    This covers the Tekton and CI namespaces, CRDs, ClusterRoles and their
    bindings, webhook configurations and the CI admission policy: every object
    that is not inside a namespace this check has already proven to be ours."""
    roots = [(i['kind'].lower() + '.' + i['apiVersion'].split('/')[0] if '/' in i['apiVersion'] else i['kind'].lower(),
              i['metadata']['name']) for i in items if not i['metadata'].get('namespace')]
    for kind, name in roots:
        result = run(kubectl + ['get', kind, name, '--ignore-not-found', '-o', 'json'], capture_output=True)
        if not result.stdout.strip():
            continue
        annotations = json.loads(result.stdout).get('metadata', {}).get('annotations') or {}
        if annotations.get(OWNER_ANNOTATION) != cluster_uid:
            raise ValueError('Existing ' + kind + ' ' + name + ' is not owned by this installation; refusing to adopt it')


def apply(run, kubectl, items, dry_run=False):
    document = json.dumps({'apiVersion': 'v1', 'kind': 'List', 'items': items})
    return run(kubectl + ['apply', '--server-side', '--field-manager', FIELD_MANAGER,
                          *(['--dry-run=server'] if dry_run else []), '-f', '-'],
               input=document, capture_output=True, check=not dry_run)


def wait_ready(run, kubectl, lock, timeout):
    run(kubectl + ['wait', '--for=condition=Established', '--timeout', timeout]
        + ['customresourcedefinition/' + n for n in lock['customResourceDefinitions']], stdout=subprocess.DEVNULL)
    for name in lock['requiredDeployments']:
        namespace, deployment = name.split('/')
        run(kubectl + ['rollout', 'status', 'deployment/' + deployment, '-n', namespace, '--timeout', timeout],
            stdout=subprocess.DEVNULL)


def wait_admission(run, kubectl, items, sleep=time.sleep):
    """Tekton's webhook may serve before its certificate is trusted: retry a server dry run."""
    detail = ''
    for attempt in range(ADMISSION_ATTEMPTS):
        result = apply(run, kubectl, items, dry_run=True)
        if result.returncode == 0:
            return attempt + 1
        # The reviewed CI objects carry no credential; keep one bounded line.
        lines = (getattr(result, 'stderr', '') or '').strip().splitlines()
        detail = lines[-1][:300] if lines else ''
        sleep(4)
    raise ValueError('Tekton admission did not accept the reviewed CI definitions' + (': ' + detail if detail else ''))


def release_stale_assistants(run, kubectl):
    """Delete affinity-assistant StatefulSets left by finished runs.

    The catalog runs with coschedule: disabled. Assistants that an earlier
    configuration started are not removed by Tekton once the mode changes,
    and each holds one of the CI namespace's two pods, which leaves task pods
    pending. Only assistants whose owning PipelineRun is gone or finished are
    deleted, so a run still using its assistant keeps it.
    """
    listed = run(kubectl + ['get', 'statefulset', '-n', CI_NAMESPACE, '-l', 'app.kubernetes.io/component=affinity-assistant',
                            '-o', 'json'], capture_output=True)
    released = []
    for item in json.loads(listed.stdout or '{"items": []}').get('items', []):
        owners = [o for o in item['metadata'].get('ownerReferences', []) if o.get('kind') == 'PipelineRun']
        finished = True
        for owner in owners:
            found = run(kubectl + ['get', 'pipelinerun.tekton.dev', owner['name'], '-n', CI_NAMESPACE, '--ignore-not-found',
                                   '-o', 'json'], capture_output=True)
            if found.stdout.strip():
                conditions = json.loads(found.stdout).get('status', {}).get('conditions', [])
                state = next((c.get('status') for c in conditions if c.get('type') == 'Succeeded'), 'Unknown')
                finished = finished and state in ('True', 'False')
        if owners and finished:
            run(kubectl + ['delete', 'statefulset', item['metadata']['name'], '-n', CI_NAMESPACE, '--wait=false'],
                stdout=subprocess.DEVNULL)
            released.append(item['metadata']['name'])
    return released


def observe(run, kubectl, lock=None):
    """Fresh, read-only readiness of the owned Tekton installation and CI definitions."""
    lock = lock or lockfile()[0]
    deployments = {}
    for name in lock['requiredDeployments']:
        namespace, deployment = name.split('/')
        result = run(kubectl + ['get', 'deployment', deployment, '-n', namespace, '--ignore-not-found', '-o', 'json'],
                     capture_output=True)
        item = json.loads(result.stdout) if result.stdout.strip() else None
        status, spec = (item or {}).get('status', {}), (item or {}).get('spec', {})
        desired = spec.get('replicas', 0)
        deployments[name] = bool(item and desired > 0
                                 and status.get('observedGeneration') == item['metadata'].get('generation')
                                 and status.get('updatedReplicas') == desired
                                 and status.get('readyReplicas') == desired
                                 and status.get('availableReplicas') == desired)
    flags = run(kubectl + ['get', 'configmap', 'feature-flags', '-n', 'tekton-pipelines', '--ignore-not-found',
                           '-o', 'json'], capture_output=True)
    data = (json.loads(flags.stdout) if flags.stdout.strip() else {}).get('data') or {}
    hardened = all(data.get(k) == v for k, v in configuration()[0]['configMaps']['tekton-pipelines/feature-flags'].items())
    present, present_tasks = _catalog_presence(run, kubectl)
    return {'release': lock['release'], 'deployments': deployments, 'hardenedConfiguration': hardened,
            'pipelines': present, 'tasks': present_tasks,
            'ready': all(deployments.values()) and hardened and present == sorted(PIPELINES) and present_tasks == sorted(TASKS)}


def plan(platform='kind', runtime_class=None, node_selector=None, pipelines_operator_user=None, admin_groups=None,
         admin_users=None):
    """Offline validation of the desired state; no download or cluster access.

    On kind, the pinned upstream release and the committed catalog. On
    OpenShift, the operator installation the cluster must already provide
    (openshift_pipelines_preflight checks it) and the digest of the catalog
    rendered for the platform next to the committed one."""
    lock, lock_digest = lockfile()
    config, config_digest = configuration()
    if platform == 'kind':
        if (runtime_class not in (None, DEFAULT_RUNTIME_CLASS) or node_selector or pipelines_operator_user is not None
                or admin_groups is not None or admin_users):
            raise ValueError('The kind catalog admits the ai-sdlc-offline class and the kind placement only; '
                             'runtime class, placement, operator and administrator group or user options select the '
                             'openshift platform')
        _, ci_digest = ci_manifests()
        return {'release': lock['release'], 'lockSHA256': lock_digest, 'configurationSHA256': config_digest,
                'ciSHA256': ci_digest, 'namespace': CI_NAMESPACE, 'pipelines': list(PIPELINES)}
    if platform != 'openshift':
        raise ValueError('Tekton CI plans the kind or openshift platform only')
    options = openshift_options(runtime_class, node_selector, pipelines_operator_user, admin_groups, admin_users)
    _, committed_digest = ci_manifests()
    _, ci_digest = ci_manifests('openshift', **options)
    return {'platform': 'openshift',
            'tekton': {'provider': 'openshift-pipelines-operator', 'checkedBy': 'openshift_pipelines_preflight (not by this plan)',
                       'controllerNamespace': OPENSHIFT_PIPELINES_NAMESPACE,
                       'requiredDeployments': list(OPENSHIFT_PIPELINES_DEPLOYMENTS),
                       'customResourceDefinitions': lock['customResourceDefinitions'],
                       'configuration': openshift_configuration(config)},
            'configurationSHA256': config_digest, 'committedCiSHA256': committed_digest, 'ciSHA256': ci_digest,
            'namespace': CI_NAMESPACE, 'pipelines': list(PIPELINES),
            'runtimeClass': options['runtime_class'], 'nodeSelector': options['node_selector'],
            'dnsEgress': openshift_manifests.OPENSHIFT_DNS_NAMESPACE + ':' + str(openshift_manifests.OPENSHIFT_DNS_PORT),
            'administratorGroups': list(openshift_admin_groups(options['admin_groups'])),
            'extraAdministratorGroups': list(extra_admin_groups(options['admin_groups'])),
            **({'administratorGroupWarning': ADMIN_GROUP_WARNING} if extra_admin_groups(options['admin_groups']) else {}),
            **({'administratorUsers': options['admin_users']} if options['admin_users'] else {}),
            'pipelinesOperatorUser': options['pipelines_operator_user'],
            'tektonConfigPatch': openshift_tekton_config_patch(config), 'tektonConfigWarning': TEKTON_CONFIG_WARNING,
            'installer': './install.sh local --platform openshift --tekton-ci applies this rendering after '
                         'openshift_pipelines_preflight passes; it never installs or reconfigures the operator unless '
                         '--configure-openshift-pipelines is given'}


def openshift_options(runtime_class=None, node_selector=None, pipelines_operator_user=None, admin_groups=None,
                      admin_users=None):
    """openshift_ci_files keyword arguments with the defaults filled in. An
    explicit empty value is refused by openshift_ci_files, not defaulted."""
    return {'runtime_class': DEFAULT_RUNTIME_CLASS if runtime_class is None else runtime_class,
            'node_selector': {} if node_selector is None else node_selector,
            'pipelines_operator_user': OPENSHIFT_PIPELINES_OPERATOR_USER if pipelines_operator_user is None
            else pipelines_operator_user,
            'admin_groups': list(DEFAULT_OPENSHIFT_EXTRA_ADMIN_GROUPS) if admin_groups is None else list(extra_admin_groups(admin_groups)),
            'admin_users': list(admin_service_accounts(admin_users))}


CI_PLACEMENT = "nodeSelector == {'ai-sdlc.io/ci-node': 'true'}"
SHARED_PLACEMENT = "nodeSelector == {'ai-sdlc.io/node-role': 'sandbox'}"


def shared_placement(items):
    """With shared (ReadWriteMany) caches the run template's placement is
    every sandbox worker, not the CI worker: rewrite the one admitted
    nodeSelector of the committed policy, so each mode admits only its own
    placement and the committed (default) policy keeps its bytes."""
    found = 0
    for item in items:
        if item['kind'] == 'ValidatingAdmissionPolicy' and item['metadata']['name'] == 'ai-sdlc-ci-pipelineruns':
            for validation in item['spec']['validations']:
                if CI_PLACEMENT in validation['expression']:
                    found += validation['expression'].count(CI_PLACEMENT)
                    validation['expression'] = validation['expression'].replace(CI_PLACEMENT, SHARED_PLACEMENT)
    if found != 1:
        raise ValueError('The CI admission policy must admit exactly one run-template placement')
    return items


# The source workspace rule of the committed policy: a run's claim template
# may set access modes and resources only, so the cluster's default class.
WORKSPACE_KEYS = "w.volumeClaimTemplate.spec.all(k, k in ['accessModes', 'resources'])"


def workspace_rule(storage_class):
    """The source workspace rule that admits one StorageClass, or none. The
    Go CEL test (internal/tektontasks) evaluates it from
    testdata/workspace-storage-class.json, which test_tekton_ci_install keeps
    equal to this."""
    import storage_options
    storage_options.check_class(storage_class, '--storage-class')
    return ("w.volumeClaimTemplate.spec.all(k, k in ['accessModes', 'resources', 'storageClassName']) && "
            "(!has(w.volumeClaimTemplate.spec.storageClassName) || w.volumeClaimTemplate.spec.storageClassName == '%s')"
            % storage_class)


def workspace_storage_class(items, storage_class):
    """With --storage-class the controllers set that class on the per-run
    source claims (AI_SDLC_WORKSPACE_STORAGE_CLASS): rewrite the one source
    workspace rule of the committed policy to admit storageClassName equal
    to that class only, so the committed (default) policy keeps its bytes and
    no run can choose another class."""
    admitted = workspace_rule(storage_class)
    found = 0
    for item in items:
        if item['kind'] == 'ValidatingAdmissionPolicy' and item['metadata']['name'] == 'ai-sdlc-ci-pipelineruns':
            for validation in item['spec']['validations']:
                if WORKSPACE_KEYS in validation['expression']:
                    found += validation['expression'].count(WORKSPACE_KEYS)
                    validation['expression'] = validation['expression'].replace(WORKSPACE_KEYS, admitted)
    if found != 1:
        raise ValueError('The CI admission policy must have exactly one source workspace rule')
    return items


# OpenShift (epic #1141). The OpenShift Pipelines operator installs Tekton
# into its controller namespace and owns its configuration (through the
# TektonConfig resource); nothing here writes there.
PLATFORMS = ('kind', 'openshift')
# The fixed runAsUser/runAsGroup lines the committed catalog sets (and the
# OpenShift rendering removes): adding or removing one is a reviewed change.
FIXED_IDENTITY_LINES = 34
DEFAULT_RUNTIME_CLASS = 'ai-sdlc-offline'
OPENSHIFT_PIPELINES_NAMESPACE = 'openshift-pipelines'
OPENSHIFT_PIPELINES_DEPLOYMENTS = ('openshift-pipelines/tekton-pipelines-controller',
                                   'openshift-pipelines/tekton-pipelines-remote-resolvers',
                                   'openshift-pipelines/tekton-pipelines-webhook')
# CA bundle ConfigMaps OpenShift publishes into every namespace, each with
# the identities that create or fill it. Each identity may write (and
# delete) only its own bundle(s) in ai-sdlc-ci; every other ConfigMap rule is
# unchanged. All identities are platform defaults, to confirm on the beta
# cluster (#1141):
# - openshift-service-ca.crt: created by the kube-controller-manager's
#   service CA publisher, filled by the service CA operator;
# - config-service-cabundle: created by the OpenShift Pipelines operator
#   (annotated service.beta.openshift.io/inject-cabundle), filled by the
#   service CA operator;
# - config-trusted-cabundle: created by the OpenShift Pipelines operator
#   (labelled config.openshift.io/inject-trusted-cabundle), filled by the
#   Cluster Network Operator.
# PIPELINES_OPERATOR stands for the configurable operator user.
OPENSHIFT_PIPELINES_OPERATOR_USER = 'system:serviceaccount:openshift-operators:openshift-pipelines-operator'
PIPELINES_OPERATOR = 'pipelines-operator'
SERVICE_CA_PUBLISHER = 'system:serviceaccount:kube-system:service-ca-cert-publisher'
SERVICE_CA_INJECTOR = 'system:serviceaccount:openshift-service-ca:service-ca'
CLUSTER_NETWORK_OPERATOR = 'system:serviceaccount:openshift-network-operator:cluster-network-operator'
OPENSHIFT_CA_BUNDLES = {'config-service-cabundle': (PIPELINES_OPERATOR, SERVICE_CA_INJECTOR),
                        'config-trusted-cabundle': (PIPELINES_OPERATOR, CLUSTER_NETWORK_OPERATOR),
                        'openshift-service-ca.crt': (SERVICE_CA_PUBLISHER, SERVICE_CA_INJECTOR)}
KIND_ADMIN_GROUPS = ('system:masters', 'kubeadm:cluster-admins')
# OpenShift's cluster administrators (kube:admin, system:admin) are members
# of system:cluster-admins.
OPENSHIFT_ADMIN_GROUPS = KIND_ADMIN_GROUPS + ('system:cluster-admins',)
# An identity-provider user who is cluster-admin through a ClusterRoleBinding
# carries none of those groups (only system:authenticated[:oauth] and its
# Group objects), and no Group can be named system:cluster-admins (#1170):
# the OpenShift rendering can also exempt Group objects (--admin-group). None
# by default: whoever can write a named Group (or an identity provider that
# syncs it) becomes a CI administrator, so only an explicit selection adds
# one; ./install.sh openshift up selects the Group it owns (UP_ADMIN_GROUP).
DEFAULT_OPENSHIFT_EXTRA_ADMIN_GROUPS = ()
UP_ADMIN_GROUP = 'ai-sdlc-admins'
ADMIN_GROUP_WARNING = ('Every member of the extra administrator group(s) is a Tekton CI administrator for the ai-sdlc-ci '
                       'admission policies: whoever can create or update groups.user.openshift.io objects of that name, '
                       'an identity provider whose group claims sync into Group objects, or (with external OIDC) a token '
                       'group claim of that name, can grant it. RBAC still applies '
                       '(docs/operations/openshift.md#administrator-group)')
MAX_EXTRA_ADMIN_GROUPS = 8
# A conservative OpenShift Group name: no ':' (so never a system group), no
# quote, backslash or space that could reach a CEL string.
_ADMIN_GROUP = re.compile(r'[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?')
_LABEL_KEY = re.compile(r'(?:[a-z0-9]([-a-z0-9]*[a-z0-9])?(?:\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?'
                        r'[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?')
_LABEL_VALUE = re.compile(r'(?:[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?)?')
_RUNTIME_CLASS = re.compile(r'[a-z0-9]([-a-z0-9]*[a-z0-9])?(?:\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*')
_SERVICE_ACCOUNT_USER = re.compile(r'system:serviceaccount:[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?:'
                                   r'[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?')
# The OpenShift service account user grammar (system:serviceaccount:NAMESPACE:NAME).
SERVICE_ACCOUNT_USER = _SERVICE_ACCOUNT_USER
# The longest user it admits: a 63-character namespace and a 253-character name.
SERVICE_ACCOUNT_USER_LENGTH = len('system:serviceaccount:') + 63 + 1 + 253


def _replace(text, old, new, expected, what):
    if text.count(old) != expected:
        raise ValueError('The CI admission policy does not hold the reviewed ' + what)
    return text.replace(old, new)


def _cel_strings(values):
    return '[' + ', '.join("'" + v + "'" for v in values) + ']'


def extra_admin_groups(groups=None):
    """The validated extra administrator Group names of the OpenShift
    rendering: DEFAULT_OPENSHIFT_EXTRA_ADMIN_GROUPS when groups is None, an
    explicit (possibly empty) list otherwise. Refused before any CEL use."""
    if groups is None:
        return DEFAULT_OPENSHIFT_EXTRA_ADMIN_GROUPS
    if isinstance(groups, str) or not isinstance(groups, (list, tuple)):
        raise ValueError('The administrator groups must be a list of Group names')
    groups = tuple(groups)
    if len(groups) > MAX_EXTRA_ADMIN_GROUPS or len(set(groups)) != len(groups):
        raise ValueError('Name up to %d distinct administrator groups' % MAX_EXTRA_ADMIN_GROUPS)
    for group in groups:
        if not isinstance(group, str) or not _ADMIN_GROUP.fullmatch(group):
            raise ValueError('Invalid administrator group name ' + json.dumps(group) + ': use an OpenShift Group name of '
                             'up to 63 letters, digits, "-", "_" or "." (no ":"), such as ai-sdlc-admins')
    return groups


def openshift_admin_groups(groups=None):
    """Every group the OpenShift rendering exempts as an administrator."""
    return OPENSHIFT_ADMIN_GROUPS + extra_admin_groups(groups)


# Service account users the OpenShift rendering also exempts as
# administrator, by exact user name (#1205): the dedicated installer identity
# of ./install.sh openshift up (system:serviceaccount:ai-sdlc-system:
# ai-sdlc-installer). OpenShift Group objects do not apply to service account
# tokens (their groups come from the token, not from Group objects), so a
# Group cannot exempt it; and its own groups (system:serviceaccounts:<ns>)
# would exempt every service account of that namespace.
MAX_ADMIN_USERS = 4


def admin_service_accounts(users=None):
    """The validated administrator service account users (none by default).
    Only system:serviceaccount:NAMESPACE:NAME names pass, so no quote or
    space can reach a CEL string."""
    if users is None:
        return ()
    if isinstance(users, str) or not isinstance(users, (list, tuple)):
        raise ValueError('The administrator users must be a list of service account user names')
    users = tuple(users)
    if len(users) > MAX_ADMIN_USERS or len(set(users)) != len(users):
        raise ValueError('Name up to %d distinct administrator users' % MAX_ADMIN_USERS)
    for user in users:
        if not isinstance(user, str) or not _SERVICE_ACCOUNT_USER.fullmatch(user):
            raise ValueError('Invalid administrator user ' + json.dumps(user) + ': use a service account user name, '
                             'system:serviceaccount:NAMESPACE:NAME')
    return users


def openshift_ci_files(files, runtime_class=DEFAULT_RUNTIME_CLASS, node_selector=None,
                       pipelines_operator_user=OPENSHIFT_PIPELINES_OPERATOR_USER, admin_groups=None, admin_users=None):
    """Render the committed catalog (file name to text) for OpenShift.

    - every fixed runAsUser and runAsGroup goes, so restricted-v2 assigns
      the namespace's (openshift_manifests.without_fixed_identity);
    - the fetch DNS rule targets openshift-dns on 5353;
    - the PipelineRun policy admits runtime_class (the platform's sandbox
      class, such as kata) instead of ai-sdlc-offline, wherever it admitted
      or required that class;
    - the run template admits exactly node_selector (a label map; empty by
      default, as a sandbox class places its pods through its own
      scheduling) and no tolerations, instead of kind's CI-worker placement;
    - system:cluster-admins counts as a cluster administrator group, and so
      does each admin_groups Group (none by default, #1170); each
      admin_users service account user (none by default, #1205) counts as
      an administrator wherever those groups do;
    - the ConfigMap policies let each of OpenShift's CA bundle publishers
      (OPENSHIFT_CA_BUNDLES, with pipelines_operator_user as the operator)
      write and delete only its own bundle(s).

    Inputs are validated before they reach a CEL expression."""
    node_selector = dict(node_selector or {})
    if not isinstance(runtime_class, str) or len(runtime_class) > 253 or not _RUNTIME_CLASS.fullmatch(runtime_class):
        raise ValueError('Invalid sandbox RuntimeClass name; use a DNS-1123 subdomain such as kata')
    if len(node_selector) > 8 or not all(
            isinstance(k, str) and isinstance(v, str) and len(k) <= 317 and _LABEL_KEY.fullmatch(k)
            and _LABEL_VALUE.fullmatch(v) for k, v in node_selector.items()):
        raise ValueError('The CI node selector takes up to 8 Kubernetes label key=value pairs')
    if not isinstance(pipelines_operator_user, str) or not _SERVICE_ACCOUNT_USER.fullmatch(pipelines_operator_user):
        raise ValueError('The OpenShift Pipelines operator user must be system:serviceaccount:NAMESPACE:NAME')
    administrators = openshift_admin_groups(admin_groups)
    users = admin_service_accounts(admin_users)
    if set(files) != set(CI_FILES):
        raise ValueError('Unexpected Tekton CI desired-state files')
    rendered = openshift_manifests.without_fixed_identities(files, FIXED_IDENTITY_LINES)
    rendered['network-policy.yaml'] = openshift_manifests.openshift_dns(rendered['network-policy.yaml'], 1)
    policy = rendered['admission-policy.yaml']
    # Two admitted lists, one required class and one message: nothing else.
    if policy.count(DEFAULT_RUNTIME_CLASS) != 4:
        raise ValueError('The CI admission policy does not hold the reviewed runtime class')
    policy = _replace(policy, "runtimeClassName in ['ai-sdlc-offline']", "runtimeClassName in ['" + runtime_class + "']",
                      2, 'runtime class')
    policy = _replace(policy, "runtimeClassName == 'ai-sdlc-offline'", "runtimeClassName == '" + runtime_class + "'",
                      1, 'runtime class')
    policy = _replace(policy, 'the ai-sdlc-offline sandbox', 'the ' + runtime_class + ' sandbox', 1, 'runtime class message')
    policy = _replace(policy, 'the offline runtime class', 'the ' + runtime_class + ' runtime class', 1, 'runtime class message')
    selector = ('{' + ', '.join("'%s': '%s'" % item for item in sorted(node_selector.items())) + '}'
                if node_selector else None)
    template = 'object.spec.taskRunTemplate.podTemplate.'
    policy = _replace(policy, template + 'nodeSelector == ' + CI_PLACEMENT.split(' == ', 1)[1],
                      template + ('nodeSelector == ' + selector if selector else 'nodeSelector.size() == 0'), 1, 'placement')
    policy = _replace(policy, template + "tolerations == [{'key': 'ai-sdlc.io/sandbox', 'operator': 'Equal', 'value': 'true', 'effect': 'NoSchedule'}]",
                      template + 'tolerations.size() == 0', 1, 'toleration')
    policy = _replace(policy, "in the run template the CI-worker placement that Tekton's default pod template adds on a cluster with workers",
                      'in the run template ' + ('only the configured node selector' if selector else 'no node placement'),
                      1, 'placement message')
    groups = ' || '.join("g == '%s'" % g for g in administrators)
    policy = _replace(policy, "g == 'system:masters' || g == 'kubeadm:cluster-admins'", groups, 7, 'administrator groups')
    policy = _replace(policy, 'g in ' + _cel_strings(KIND_ADMIN_GROUPS), 'g in ' + _cel_strings(administrators),
                      2, 'administrator groups')
    if users:
        named = 'request.userInfo.username in ' + _cel_strings(users)
        exempt = 'request.userInfo.groups.exists(g, ' + groups + ')'
        policy = _replace(policy, exempt, '(' + exempt + ' || ' + named + ')', 7, 'administrator groups')
        excluded = 'request.userInfo.groups.exists(g, g in ' + _cel_strings(administrators) + ')'
        policy = _replace(policy, '!' + excluded, '!(' + excluded + ' || ' + named + ')', 2, 'administrator groups')
    for subject, indent in (('object', '    '), ('oldObject', '    ')):
        pairs = [indent + '    (' + subject + ".metadata.name == '" + name + "' && request.userInfo.username in "
                 + _cel_strings(pipelines_operator_user if user == PIPELINES_OPERATOR else user for user in users) + ')'
                 for name, users in sorted(OPENSHIFT_CA_BUNDLES.items())]
        condition = (indent + '- name: not-openshift-ca-publisher\n'
                     + indent + '  expression: >-\n'
                     + indent + '    !(\n' + ' ||\n'.join(pairs) + ')\n')
        anchor = ("    - name: not-root-ca-publisher\n" if subject == 'object'
                  else "    - name: not-kube-system-controller\n")
        policy = _replace(policy, anchor, condition + anchor, 1, 'ConfigMap publisher exemption')
    rendered['admission-policy.yaml'] = policy
    return rendered


def openshift_configuration(config):
    """The reviewed Tekton configuration as the operator's ConfigMaps in its
    controller namespace hold it (set through the TektonConfig resource)."""
    return {OPENSHIFT_PIPELINES_NAMESPACE + '/' + name.split('/', 1)[1]: dict(data)
            for name, data in sorted(config['configMaps'].items())}


# The Tekton API versions the catalog applies (Task, Pipeline) and its
# callers create (PipelineRun, and Tekton's TaskRuns): the operator must
# serve them. The other locked CRDs are only required to be established.
SERVED_TEKTON_API = {'pipelineruns.tekton.dev': 'v1', 'pipelines.tekton.dev': 'v1', 'taskruns.tekton.dev': 'v1',
                     'tasks.tekton.dev': 'v1'}


# The Tekton Pipelines release the operator installs, as it publishes it.
PIPELINES_INFO = 'pipelines-info'
# Conservative minimum: set-security-context-read-only-root-filesystem was
# added in August 2024 (tektoncd/pipeline#8186); v0.65 is the first LTS
# release after it. Confirm against the beta cluster's operator.
MINIMUM_TEKTON = (0, 65)


def tekton_version(text):
    match = re.fullmatch(r'v?([0-9]+)\.([0-9]+)\.[0-9]+(?:[-+.][0-9A-Za-z.-]*)?', text or '')
    return (int(match.group(1)), int(match.group(2))) if match else None


def pipelines_version_gap(run, kubectl):
    """Read-only: 'Tekton Pipelines version ...' when the operator's Tekton
    is older than MINIMUM_TEKTON or unknown; None otherwise."""
    result = run(kubectl + ['get', 'configmap', PIPELINES_INFO, '-n', OPENSHIFT_PIPELINES_NAMESPACE, '--ignore-not-found',
                            '-o', 'json'], capture_output=True, check=False)
    version = ((json.loads(result.stdout) if result.returncode == 0 and result.stdout.strip() else {}).get('data') or {}).get('version', '')
    if tekton_version(version) is None or tekton_version(version) < MINIMUM_TEKTON:
        return 'Tekton Pipelines version ' + (version or 'unknown') + ' (needs v%d.%d or later)' % MINIMUM_TEKTON
    return None


def openshift_pipelines_gaps(run, kubectl, lock=None, config=None):
    """Read-only: what the OpenShift Pipelines installation lacks, each gap
    named ('CRD ...', 'deployment ...' or 'configuration ...'); empty when it
    provides the locked Tekton CRDs (established, and serving tekton.dev/v1
    for the kinds the catalog uses), its controller, webhook and resolvers
    are ready, and its configuration carries the reviewed hardening (inline
    specifications refused, remote resolvers off, hardened injected
    containers), and the console pipeline templates addon does not block
    TektonConfig (tekton_config_addon_gap)."""
    lock = lock or lockfile()[0]
    config = config or configuration()[0]
    gaps = []
    for crd in lock['customResourceDefinitions']:
        result = run(kubectl + ['get', 'customresourcedefinition', crd, '--ignore-not-found', '-o', 'json'],
                     capture_output=True, check=False)
        item = json.loads(result.stdout) if result.returncode == 0 and result.stdout.strip() else None
        conditions = (item or {}).get('status', {}).get('conditions', [])
        served = {v.get('name') for v in (item or {}).get('spec', {}).get('versions', []) if v.get('served') is True}
        if not any(c.get('type') == 'Established' and c.get('status') == 'True' for c in conditions):
            gaps.append('CRD ' + crd)
        elif crd in SERVED_TEKTON_API and SERVED_TEKTON_API[crd] not in served:
            gaps.append('CRD ' + crd + ' does not serve ' + SERVED_TEKTON_API[crd])
    for name in OPENSHIFT_PIPELINES_DEPLOYMENTS:
        namespace, deployment = name.split('/')
        result = run(kubectl + ['get', 'deployment', deployment, '-n', namespace, '--ignore-not-found', '-o', 'json'],
                     capture_output=True, check=False)
        item = json.loads(result.stdout) if result.returncode == 0 and result.stdout.strip() else None
        desired = (item or {}).get('spec', {}).get('replicas', 0)
        if not item or desired < 1 or item.get('status', {}).get('readyReplicas') != desired:
            gaps.append('deployment ' + name)
    # The operator writes any configuration key; only a Tekton that knows
    # set-security-context-read-only-root-filesystem honours it.
    version = pipelines_version_gap(run, kubectl)
    if version:
        gaps.append(version)
    for name, expected in openshift_configuration(config).items():
        namespace, configmap = name.split('/')
        result = run(kubectl + ['get', 'configmap', configmap, '-n', namespace, '--ignore-not-found', '-o', 'json'],
                     capture_output=True, check=False)
        data = (json.loads(result.stdout) if result.returncode == 0 and result.stdout.strip() else {}).get('data') or {}
        wrong = sorted(k for k, v in expected.items() if data.get(k) != v)
        if wrong:
            gaps.append('configuration ' + name + ' (' + ', '.join(wrong) + ')')
    gap = tekton_config_addon_gap(run, kubectl)
    if gap:
        gaps.append(gap)
    return gaps


def read_tekton_config(run, kubectl):
    """TektonConfig config, or None when it is absent or cannot be read."""
    result = run(kubectl + ['get', TEKTON_CONFIG, TEKTON_CONFIG_NAME, '--ignore-not-found', '-o', 'json'],
                 capture_output=True, check=False)
    if result.returncode != 0 or not (result.stdout or '').strip():
        return None
    try:
        item = json.loads(result.stdout)
    except ValueError:
        return None
    return item if isinstance(item, dict) else None


def current_addon_params(tekton_config):
    """spec.addon.params of a TektonConfig as the list it holds, or None."""
    params = (((tekton_config or {}).get('spec') or {}).get('addon') or {}).get('params')
    return params if isinstance(params, list) else None


def addon_params(tekton_config):
    """spec.addon.params of a TektonConfig as a name -> value mapping."""
    return {p.get('name'): p.get('value') for p in current_addon_params(tekton_config) or []
            if isinstance(p, dict) and isinstance(p.get('name'), str)}


def _conditions(item):
    return [c for c in ((item or {}).get('status') or {}).get('conditions') or [] if isinstance(c, dict)]


def tekton_config_is_ready(tekton_config):
    return any(c.get('type') == 'Ready' and c.get('status') == 'True' for c in _conditions(tekton_config))


def templates_addon_failing(run, kubectl, tekton_config):
    """Read-only: the deadlock of #1394. TektonConfig config is not Ready
    and a pipelines template TektonInstallerSet (addon-*-pipelinestemplate-*)
    has Ready False with a refusal (TEMPLATES_REFUSAL_MARKERS), such as the
    webhook's "resolver params requires enable-api-fields ... but it is
    stable". A templates installer set that is still installing is not
    failing. TektonInstallerSets are read best effort: an identity that
    cannot list them (the installer service account holds only get on
    TektonConfig) never sees the deadlock."""
    if tekton_config is None or tekton_config_is_ready(tekton_config):
        return False
    result = run(kubectl + ['get', TEKTON_INSTALLER_SET, '-o', 'json'], capture_output=True, check=False)
    if result.returncode != 0 or not (result.stdout or '').strip():
        return False
    try:
        items = json.loads(result.stdout).get('items') or []
    except (ValueError, AttributeError):
        return False
    for item in items:
        name = ((item or {}).get('metadata') or {}).get('name') or ''
        if TEMPLATES_INSTALLER_SET not in name:
            continue
        for c in _conditions(item):
            message = str(c.get('message') or '').lower()
            if c.get('type') == 'Ready' and c.get('status') == 'False' and any(m in message for m in TEMPLATES_REFUSAL_MARKERS):
                return True
    return False


def tekton_config_addon_gap(run, kubectl):
    """Read-only: 'configuration TektonConfig config addon
    (pipelineTemplates)' only when the templates addon is on and actually
    blocks TektonConfig (templates_addon_failing); None otherwise, also when
    TektonConfig cannot be read. An installation whose templates install
    keeps its readiness: the addon is then informational (openshift up
    status)."""
    tekton_config = read_tekton_config(run, kubectl)
    if tekton_config is None or addon_params(tekton_config).get('pipelineTemplates') == 'false':
        return None
    if templates_addon_failing(run, kubectl, tekton_config):
        return 'configuration TektonConfig ' + TEKTON_CONFIG_NAME + ' addon (pipelineTemplates)'
    return None


def openshift_pipelines_preflight(run, kubectl, lock=None, config=None, kubeconfig=None, context=None):
    """Read-only: openshift_pipelines_gaps must be empty. Never installs or
    changes Tekton; raises with every gap named and, for configuration gaps,
    the exact TektonConfig patch that closes them."""
    lock = lock or lockfile()[0]
    config = config or configuration()[0]
    gaps = openshift_pipelines_gaps(run, kubectl, lock, config)
    if gaps:
        fix = ''
        if any(g.startswith('configuration ') for g in gaps):
            addon = current_addon_params(read_tekton_config(run, kubectl))
            fix = ('. Set the reviewed configuration with: ' + tekton_config_command(config, kubeconfig, context, addon)
                   + ' (or rerun with --configure-openshift-pipelines). ' + TEKTON_CONFIG_WARNING)
        raise ValueError('OpenShift Pipelines is missing or not hardened; install the operator and set its '
                         'TektonConfig (docs/operations/openshift.md#tekton-ci-on-openshift): ' + '; '.join(gaps) + fix)
    return {'provider': 'openshift-pipelines-operator', 'controllerNamespace': OPENSHIFT_PIPELINES_NAMESPACE,
            'deployments': list(OPENSHIFT_PIPELINES_DEPLOYMENTS), 'customResourceDefinitions': lock['customResourceDefinitions'],
            'hardenedConfiguration': True}


# The OpenShift Pipelines operator's cluster-scoped configuration resource.
# Its spec.pipeline.options.configMaps sets data keys of the ConfigMaps the
# operator owns in its controller namespace (field available from OpenShift
# Pipelines 1.11; supported minimum is Tekton v0.65, see the version check);
# the reviewed keys are set there and nothing else.
TEKTON_CONFIG = 'tektonconfig.operator.tekton.dev'
TEKTON_CONFIG_NAME = 'config'
CONFIGURE_ATTEMPTS = 30
# spec.addon.params of the reviewed patch (#1394). ai-sdlc does not use the
# console pipeline templates, and from OpenShift Pipelines 1.25 they use
# resolver params, which the reviewed enable-api-fields stable refuses: the
# templates addon then never installs and TektonConfig is never Ready.
TEKTON_INSTALLER_SET = 'tektoninstallersets.operator.tekton.dev'
# The pipelines templates installer set of the addon, and the messages that
# mark it refused rather than still installing (templates_addon_failing).
TEMPLATES_INSTALLER_SET = 'pipelinestemplate'
TEMPLATES_REFUSAL_MARKERS = ('enable-api-fields', 'denied the request')


def sanitized_line(text, limit=300):
    """A kubectl message for an error: printable characters only, whitespace
    collapsed, at most limit characters."""
    text = ' '.join(''.join(ch if ch.isprintable() else ' ' for ch in str(text or '')).split())
    return text if len(text) <= limit else text[:limit - 3] + '...'


def openshift_addon_params(current=None):
    """spec.addon.params for the reviewed patch, read-modify-write: the
    TektonConfig's current list (a JSON merge patch replaces a list
    wholesale) with pipelineTemplates set to "false", or appended, and every
    other entry kept exactly as it is, so a release's own parameters (such
    as clusterTasks on OpenShift Pipelines 1.17, whose webhook refuses
    unknown names) stay valid. Without a current list (absent, or the
    TektonConfig unknown or unreadable): only pipelineTemplates; the
    operator defaults the rest."""
    entries, found = copy.deepcopy(list(current or [])), False
    for entry in entries:
        if isinstance(entry, dict) and entry.get('name') == 'pipelineTemplates':
            entry['value'], found = 'false', True
    if not found:
        entries.append({'name': 'pipelineTemplates', 'value': 'false'})
    return entries


def openshift_tekton_config_patch(config=None, addon=None):
    """The TektonConfig merge patch that sets exactly the reviewed Tekton
    configuration (configuration.json) in the operator's ConfigMaps, and
    turns off the console pipeline templates addon: addon is the
    TektonConfig's current spec.addon.params (openshift_addon_params)."""
    config = config or configuration()[0]
    return {'spec': {'addon': {'params': openshift_addon_params(addon)}, 'pipeline': {'options': {'configMaps': {
        name.split('/', 1)[1]: {'data': dict(data)} for name, data in openshift_configuration(config).items()}}}}}


# The patch is cluster-wide: every Tekton user of the cluster gets it.
TEKTON_CONFIG_WARNING = (
    'The TektonConfig patch is cluster-wide: it refuses inline specifications (Pipelines-as-Code and other inline '
    'PipelineRuns), disables the cluster, bundles, git, http and hub resolvers, disables credential initialization '
    '(git and registry credentials from ServiceAccount-annotated Secrets), makes the root filesystem of every '
    'TaskRun container read-only and turns off the OpenShift console pipeline templates addon (addon.params '
    'pipelineTemplates false; every other addon param is kept). Apply it only on a cluster dedicated to ai-sdlc, '
    'such as a disposable beta cluster.')


def tekton_config_command(config=None, kubeconfig=None, context=None, addon=None):
    """The exact command the administrator runs to apply the patch, against
    the installation's kubeconfig and context (placeholders when unknown).
    addon: the TektonConfig's current spec.addon.params (None offline, or
    when it cannot be read: only pipelineTemplates is written)."""
    patch = json.dumps(openshift_tekton_config_patch(config, addon), sort_keys=True, separators=(',', ':'))
    return ' '.join(['oc', '--kubeconfig', shlex.quote(str(kubeconfig)) if kubeconfig else 'KUBECONFIG',
                     '--context', shlex.quote(context) if context else 'CONTEXT',
                     'patch', TEKTON_CONFIG, TEKTON_CONFIG_NAME, '--type', 'merge', '-p', shlex.quote(patch)])


def configure_openshift_pipelines(run, kubectl, lock=None, config=None, attempts=CONFIGURE_ATTEMPTS, sleep=time.sleep):
    """Only behind --configure-openshift-pipelines: set the reviewed keys in
    the operator's TektonConfig with one merge patch, then wait for the
    operator to reconcile them. Idempotent: nothing is patched when the
    configuration already holds them. The operator itself (CRDs and
    deployments) is never installed here: a missing or unready operator is
    refused before any change. The patch is not rolled back when a later
    step, or the reconcile wait, fails (TEKTON_CONFIG_WARNING)."""
    lock = lock or lockfile()[0]
    config = config or configuration()[0]
    gaps = openshift_pipelines_gaps(run, kubectl, lock, config)
    if not gaps:
        return {'patched': False}
    operator = [g for g in gaps if not g.startswith('configuration ')]
    if operator:
        raise ValueError('OpenShift Pipelines is not installed or not ready; install the operator first '
                         '(docs/operations/openshift.md#olm-prerequisites), nothing was changed: ' + '; '.join(operator))
    found = read_tekton_config(run, kubectl)
    if found is None:
        raise ValueError('The OpenShift Pipelines TektonConfig "' + TEKTON_CONFIG_NAME + '" does not exist or cannot be '
                         'read; nothing was changed')
    # The addon list is computed from this read: the read's resourceVersion
    # makes a concurrent edit fail with 409 Conflict instead of being lost.
    body = openshift_tekton_config_patch(config, current_addon_params(found))
    version = (found.get('metadata') or {}).get('resourceVersion')
    if version:
        body['metadata'] = {'resourceVersion': version}
    result = run(kubectl + ['patch', TEKTON_CONFIG, TEKTON_CONFIG_NAME, '--type', 'merge', '-p',
                            json.dumps(body, sort_keys=True, separators=(',', ':'))], capture_output=True, check=False)
    if result.returncode != 0:
        error = (getattr(result, 'stderr', '') or '').strip()
        lines = error.splitlines()
        reason = sanitized_line(lines[-1] if lines else 'no detail')
        if 'Conflict' in error or 'the object has been modified' in error:
            raise ValueError('TektonConfig "' + TEKTON_CONFIG_NAME + '" changed after it was read (409 Conflict: '
                             + reason + '); nothing was patched, rerun to patch the current object')
        raise ValueError('Cannot patch TektonConfig "' + TEKTON_CONFIG_NAME + '" (kubectl exit %d): %s'
                         % (result.returncode, reason))
    # The addon gap clears as soon as spec holds pipelineTemplates false; the
    # operator's reconcile shows in TektonConfig status, so an addon patch
    # also waits for Ready, within the same attempts, and reports it.
    addon = any(g.startswith('configuration TektonConfig ') for g in gaps)
    for attempt in range(attempts):
        sleep(4)
        gaps = openshift_pipelines_gaps(run, kubectl, lock, config)
        if gaps:
            continue
        if not addon:
            return {'patched': True, 'reconcileChecks': attempt + 1}
        if tekton_config_is_ready(read_tekton_config(run, kubectl)):
            return {'patched': True, 'reconcileChecks': attempt + 1, 'tektonConfigReady': True}
    if not gaps and addon:
        # spec is reconciled into the ConfigMaps, but TektonConfig is not
        # Ready yet: reported, not claimed. openshift up's readiness wait
        # (wait_tekton_config) and status verify it.
        return {'patched': True, 'reconcileChecks': attempts, 'tektonConfigReady': False}
    raise ValueError('The OpenShift Pipelines operator did not reconcile the reviewed configuration: ' + '; '.join(gaps))


def openshift_ci_preflight(run, kubectl, runtime_class, node_selector):
    """Read-only: the RuntimeClass the rendered policy requires for build-test
    pods exists (in any profile), and at least one node carries every label
    of the CI node selector."""
    result = run(kubectl + ['get', 'runtimeclass', runtime_class, '--ignore-not-found', '-o', 'name'],
                 capture_output=True, check=False)
    if result.returncode != 0 or not result.stdout.strip():
        raise ValueError('Tekton CI build-test pods require RuntimeClass ' + runtime_class + '; provide it '
                         '(docs/operations/openshift.md#olm-prerequisites) or select the installed class with --runtime-class')
    if node_selector:
        selector = ','.join(k + '=' + v for k, v in sorted(node_selector.items()))
        nodes = run(kubectl + ['get', 'nodes', '-l', selector, '-o', 'name'], capture_output=True, check=False)
        if nodes.returncode != 0 or not nodes.stdout.strip():
            raise ValueError('No node matches --tekton-ci-node-selector ' + selector + '; CI pods would never schedule')
    return {'runtimeClass': runtime_class, 'nodeSelector': dict(node_selector or {})}


def _catalog_presence(run, kubectl):
    listed = run(kubectl + ['get', 'pipeline.tekton.dev', '-n', CI_NAMESPACE, '-o', 'name'],
                 capture_output=True, check=False)
    names = {line.rsplit('/', 1)[-1] for line in listed.stdout.split()} if listed.returncode == 0 else set()
    tasks = run(kubectl + ['get', 'task.tekton.dev', '-n', CI_NAMESPACE, '-o', 'name'], capture_output=True, check=False)
    task_names = {line.rsplit('/', 1)[-1] for line in tasks.stdout.split()} if tasks.returncode == 0 else set()
    return sorted(set(PIPELINES) & names), sorted(set(TASKS) & task_names)


def observe_openshift(run, kubectl, lock=None, config=None):
    """Fresh, read-only readiness on OpenShift: the operator's installation
    (openshift_pipelines_gaps) and the CI definitions."""
    gaps = openshift_pipelines_gaps(run, kubectl, lock, config)
    present, present_tasks = _catalog_presence(run, kubectl)
    return {'provider': 'openshift-pipelines-operator', 'controllerNamespace': OPENSHIFT_PIPELINES_NAMESPACE,
            'gaps': gaps, 'hardenedConfiguration': not any(g.startswith('configuration ') for g in gaps),
            'pipelines': present, 'tasks': present_tasks,
            'ready': not gaps and present == sorted(PIPELINES) and present_tasks == sorted(TASKS)}


def delivery_catalog(items, selection, openshift):
    """delivery_registry.catalog for a non-zot selection, with the digest of
    the objects it rewrites; None (or zot) leaves the items unchanged."""
    if selection is None or selection['mode'] == 'zot':
        return items, None
    items = delivery_registry.catalog(items, selection, openshift)
    changed = [i for i in items if (i['kind'], i['metadata']['name']) in
               (('Task', delivery_registry.PUSH_TASK), ('NetworkPolicy', delivery_registry.CI_REGISTRY_POLICY))]
    return items, digest(json.dumps(changed, sort_keys=True, separators=(',', ':')).encode())


def install_openshift(run, kubectl, cluster_uid, repositories, quotas=None, runtime_class=None, node_selector=None,
                      pipelines_operator_user=None, repository_manager=None, delivery_registry_selection=None,
                      configure=False, kubeconfig=None, context=None, cache_storage_class=None, workspace_class=None,
                      admin_groups=None, admin_users=None):
    """The catalog on OpenShift, where the OpenShift Pipelines operator
    provides Tekton: nothing upstream is downloaded or applied, and nothing
    is written to the operator's namespace. With configure, the reviewed
    TektonConfig keys are set first (configure_openshift_pipelines); the
    read-only preflight must then pass. The catalog applied is the
    openshift_ci_files rendering (sandbox class, placement, operator user),
    with the repository manager and delivery registry rewrites.
    cache_storage_class names a ReadWriteMany class for the Maven caches
    (--shared-storage-class); workspace_class (--storage-class) is the class
    of the per-run source claims, and of the caches without a shared class
    (ReadWriteOnce). Placement stays the rendering's node selector."""
    quotas = quotas or pod_quotas()
    lock, _ = lockfile()
    config, config_digest = configuration()
    options = openshift_options(runtime_class, node_selector, pipelines_operator_user, admin_groups, admin_users)
    ci_raw, ci_digest = ci_manifests('openshift', **options)
    claims = (cache_claims(repositories, cache_storage_class) if cache_storage_class else
              cache_claims(repositories, workspace_class, 'ReadWriteOnce') if workspace_class else cache_claims(repositories))
    require_cache_claims_unchanged(run, kubectl, claims)
    configured = configure_openshift_pipelines(run, kubectl, lock, config) if configure else None
    tekton = openshift_pipelines_preflight(run, kubectl, lock, config, kubeconfig, context)
    ci = apply_pod_quotas(desired_ci(objects(run, kubectl, b'\n---\n'.join(ci_raw[name] for name in CI_FILES)) + claims,
                                     cluster_uid), quotas)
    ci = repository_manager_task(ci, repository_manager)
    task_digest = None
    if repository_manager is not None:
        task_digest = digest(json.dumps([i for i in ci if i['kind'] == 'Task' and i.get('metadata', {}).get('name') == 'maven-dependencies'],
                                        sort_keys=True, separators=(',', ':')).encode())
    ci, registry_digest = delivery_catalog(ci, delivery_registry_selection, openshift=True)
    policy_digest = None
    if workspace_class:
        ci = workspace_storage_class(ci, workspace_class)
        # The applied policy differs from the rendered bytes in ciSHA256.
        policy_digest = digest(json.dumps([i for i in ci if i['kind'] == 'ValidatingAdmissionPolicy'],
                                          sort_keys=True, separators=(',', ':')).encode())
    require_ownership(run, kubectl, ci, cluster_uid)
    apply(run, kubectl, [i for i in ci if i['kind'] == 'Namespace'])
    namespaced = [i for i in ci if i['kind'] != 'Namespace']
    attempts = wait_admission(run, kubectl, namespaced)
    apply(run, kubectl, namespaced)
    released = release_stale_assistants(run, kubectl)
    observation = observe_openshift(run, kubectl, lock, config)
    if not observation['ready']:
        raise ValueError('Tekton CI is not ready after installation; owned state is retained for reapplication')
    return dict(observation, platform='openshift', tekton=tekton,
                **({'openshiftPipelinesConfiguration': configured} if configured is not None else {}),
                configurationSHA256=config_digest, ciSHA256=ci_digest,
                runtimeClass=options['runtime_class'], nodeSelector=options['node_selector'],
                pipelinesOperatorUser=options['pipelines_operator_user'],
                administratorGroups=list(openshift_admin_groups(options['admin_groups'])),
                **({'administratorUsers': options['admin_users']} if options['admin_users'] else {}),
                admissionAttempts=attempts, releasedAssistants=released, podQuotas=quotas,
                mavenDependencies=({'egress': REPOSITORY_MANAGER_EGRESS, 'settingsConfigMap': CI_NAMESPACE + '/' + MAVEN_SETTINGS_CONFIGMAP,
                                    'credential': repository_manager['credential'], 'appliedTaskSHA256': task_digest}
                                   if repository_manager is not None else {'egress': 'fetch'}),
                **({'deliveryRegistry': {'mode': delivery_registry_selection['mode'], 'appliedCatalogSHA256': registry_digest}}
                   if registry_digest else {}),
                **storage_report(cache_storage_class, workspace_class, policy_digest),
                cacheClaims={r: cache_claim(r) for r in sorted(set(repositories))})


def require_cache_claims_unchanged(run, kubectl, claims):
    """Before any change: an existing Maven cache claim keeps its access mode
    and, when one is named, its StorageClass. Neither can change on a claim,
    so adding, dropping or switching --shared-storage-class (or switching
    --storage-class) is refused here, not halfway through the apply. A cache
    holds only re-fillable dependencies: delete its claims to move it."""
    for claim in claims:
        name = claim['metadata']['name']
        raw = run(kubectl + ['get', 'persistentvolumeclaim', name, '-n', CI_NAMESPACE, '--ignore-not-found', '-o', 'json'],
                  capture_output=True).stdout
        if not raw.strip():
            continue
        current, wanted = json.loads(raw).get('spec') or {}, claim['spec']
        if current.get('accessModes') != wanted['accessModes'] or (
                'storageClassName' in wanted and current.get('storageClassName') != wanted['storageClassName']):
            raise ValueError('Tekton CI cache claim %s/%s is %s on %s; it cannot become %s on %s. Keep the installed '
                             '--shared-storage-class/--storage-class, or delete the cache claims first (kubectl delete pvc -n %s %s; '
                             'the next dependency run fills them again)'
                             % (CI_NAMESPACE, name, ','.join(current.get('accessModes') or []),
                                current.get('storageClassName') or 'the default class', ','.join(wanted['accessModes']),
                                wanted.get('storageClassName') or 'the default class', CI_NAMESPACE, name))


def storage_report(cache_storage_class, workspace_class, policy_digest):
    """What the storage options changed; empty without them."""
    report = {}
    if cache_storage_class:
        report['cacheStorageClass'] = cache_storage_class
    if workspace_class:
        report.update(workspaceStorageClass=workspace_class, appliedAdmissionPolicySHA256=policy_digest)
    return report


SANDBOXED_CONTAINERS_NAMESPACE = 'openshift-sandboxed-containers-operator'
# The KataConfig's node pool (#1178): without a selector the operator labels
# every worker for the kata RuntimeClass, including schedulable control-plane
# nodes that also carry the worker role. Those stay in the master
# MachineConfigPool, never install the runtime, and kata pods placed there
# fail with "failed to find runtime handler kata".
KATA_POOL_SELECTOR = {'matchExpressions': [
    {'key': 'node-role.kubernetes.io/master', 'operator': 'DoesNotExist'},
    {'key': 'node-role.kubernetes.io/control-plane', 'operator': 'DoesNotExist'}]}


def openshift_prerequisites(runtime_class=None, config=None, kubeconfig=None, context=None):
    """What the cluster administrator provides through OLM before the outer
    loop installs on OpenShift, as objects and one command to review and
    apply (offline; the installer never installs operators or changes
    nodes). The channel and catalog names are the Red Hat defaults; confirm
    them on the target cluster (oc get packagemanifest)."""
    runtime_class = DEFAULT_RUNTIME_CLASS if runtime_class is None else runtime_class
    subscription = lambda name, namespace, channel: {
        'apiVersion': 'operators.coreos.com/v1alpha1', 'kind': 'Subscription', 'metadata': {'name': name, 'namespace': namespace},
        'spec': {'channel': channel, 'name': name, 'source': 'redhat-operators', 'sourceNamespace': 'openshift-marketplace'}}
    return {
        'appliedBy': 'the cluster administrator; the installer only checks the result (openshift_pipelines_preflight, '
                     'the RuntimeClass preflight) and never installs operators',
        'pipelinesOperator': {'subscription': subscription('openshift-pipelines-operator-rh', 'openshift-operators', 'latest'),
                              'tektonConfigCommand': tekton_config_command(config, kubeconfig, context),
                              'tektonConfigPatch': openshift_tekton_config_patch(config),
                              'tektonConfigWarning': TEKTON_CONFIG_WARNING},
        'sandbox': {
            'runtimeClass': runtime_class,
            'kata': {'note': 'OpenShift sandboxed containers; the KataConfig creates RuntimeClass kata (select it with '
                             '--runtime-class kata); needs nodes that can run Kata (bare metal or nested virtualization)',
                     'objects': [
                         {'apiVersion': 'v1', 'kind': 'Namespace', 'metadata': {'name': SANDBOXED_CONTAINERS_NAMESPACE}},
                         {'apiVersion': 'operators.coreos.com/v1', 'kind': 'OperatorGroup',
                          'metadata': {'name': 'sandboxed-containers-operator', 'namespace': SANDBOXED_CONTAINERS_NAMESPACE},
                          'spec': {'targetNamespaces': [SANDBOXED_CONTAINERS_NAMESPACE]}},
                         subscription('sandboxed-containers-operator', SANDBOXED_CONTAINERS_NAMESPACE, 'stable'),
                         {'apiVersion': 'kataconfiguration.openshift.io/v1', 'kind': 'KataConfig',
                          'metadata': {'name': 'cluster-kataconfig'},
                          'spec': {'kataConfigPoolSelector': copy.deepcopy(KATA_POOL_SELECTOR)}}]},
            'crunFallback': {'note': 'evaluation only: crun gives no kernel sandbox, candidate code then shares the node kernel. '
                                     + ('Named after --runtime-class, which the rendered admission policy admits.'
                                        if runtime_class != 'kata' else
                                        'Named ' + DEFAULT_RUNTIME_CLASS + ' because kata is the KataConfig\'s class: '
                                        'the policy rendered for kata does not admit it, so plan and install again '
                                        'with --runtime-class ' + DEFAULT_RUNTIME_CLASS + ' to use it.'),
                             'runtimeClassOption': runtime_class if runtime_class != 'kata' else DEFAULT_RUNTIME_CLASS,
                             'object': {'apiVersion': 'node.k8s.io/v1', 'kind': 'RuntimeClass',
                                        'metadata': {'name': runtime_class if runtime_class != 'kata' else DEFAULT_RUNTIME_CLASS},
                                        'handler': 'crun'}}}}


# The repository manager consumer contract (tools/repository_manager_install.py,
# docs/operations/repository-manager.md): the ConfigMap the installer
# publishes in ai-sdlc-ci, the egress label its NetworkPolicies admit, and the
# Secret of an external manager's reader credential.
MAVEN_SETTINGS_CONFIGMAP = 'ai-sdlc-maven-settings'
MAVEN_SETTINGS_DIR = '/etc/ai-sdlc/repository-manager'
REPOSITORY_MANAGER_EGRESS = 'repository-manager'
REPOSITORY_MANAGER_CREDENTIAL = 'ai-sdlc-repository-manager-credential'
EGRESS_LABEL = 'ai-sdlc.io/ci-egress'


def repository_manager_task(items, selection):
    """Rewrite the maven-dependencies Task to resolve through the repository
    manager: its pods carry the repository-manager egress label instead of
    fetch (the in-cluster manager's pods only; for an external manager DNS
    and its port on --repository-manager-egress-cidr networks, or on public
    addresses when none are given), and its maven step
    mounts the consumer settings read-only and names them in
    MAVEN_SETTINGS_FILE, so the script uses them and refuses a mirror URL.
    With an external manager's reader credential (which the installer
    accepts only together with --repository-manager-egress-cidr), the maven
    step reads it from the installer-owned Secret into the two variables the
    settings reference; the Task never holds it. In the verify resolution the
    module's tests run in that step and inherit the variables; in the
    no-tests resolution, which the delivery refresh and
    dependency_cache_install.py refresh use, the test phase is skipped by
    default, but whatever the build binds to compile and package (which can
    include repository code) can read them. selection is None (the committed
    bytes, unchanged) or {'mode': 'nexus'|'external', 'credential': bool}.
    The -browser pipelines use the same Task, so both fills follow."""
    if selection is None:
        return items
    if selection.get('mode') not in ('nexus', 'external') or type(selection.get('credential')) is not bool \
            or (selection['credential'] and selection['mode'] != 'external'):
        raise ValueError('Unsupported repository manager selection for the dependency Task')
    tasks = [i for i in items if i['kind'] == 'Task' and i['metadata']['name'] == 'maven-dependencies']
    if len(tasks) != 1:
        raise ValueError('The catalog must hold exactly one maven-dependencies Task')
    task = tasks[0]
    labels = task['metadata'].get('labels', {})
    spec = task['spec']
    steps = [s for s in spec.get('steps', []) if s.get('name') == 'maven']
    if labels.get(EGRESS_LABEL) != 'fetch' or len(steps) != 1:
        raise ValueError('The maven-dependencies Task is not the reviewed fetch Task')
    step = steps[0]
    env = step.get('env', [])
    settings = [e for e in env if e.get('name') == 'MAVEN_SETTINGS_FILE']
    if len(settings) != 1 or settings[0].get('value', '') != '' or any(
            v.get('name') == 'repository-manager-settings' for v in spec.get('volumes', [])):
        raise ValueError('The maven-dependencies Task lacks the reviewed MAVEN_SETTINGS_FILE variable')
    labels[EGRESS_LABEL] = REPOSITORY_MANAGER_EGRESS
    # optional: a missing ConfigMap (removed contract) leaves the directory
    # empty and the script stops with a named error instead of a pod that
    # never starts.
    spec.setdefault('volumes', []).append({'name': 'repository-manager-settings', 'configMap': {
        'name': MAVEN_SETTINGS_CONFIGMAP, 'optional': True, 'defaultMode': 0o444,
        'items': [{'key': 'settings.xml', 'path': 'settings.xml'}]}})
    step.setdefault('volumeMounts', []).append({'name': 'repository-manager-settings', 'mountPath': MAVEN_SETTINGS_DIR,
                                                'readOnly': True})
    settings[0]['value'] = MAVEN_SETTINGS_DIR + '/settings.xml'
    if selection['credential']:
        for name, key in (('AI_SDLC_REPOSITORY_MANAGER_USERNAME', 'username'),
                          ('AI_SDLC_REPOSITORY_MANAGER_PASSWORD', 'password')):
            env.append({'name': name, 'valueFrom': {'secretKeyRef': {
                'name': REPOSITORY_MANAGER_CREDENTIAL, 'key': key, 'optional': True}}})
    return items


def install(run, kubectl, cluster_uid, cache, timeout, repositories, quotas=None, pod_template=None, cache_storage_class=None,
            repository_manager=None, delivery_registry_selection=None, workspace_class=None):
    quotas = quotas or pod_quotas()
    lock, lock_digest = lockfile()
    config, config_digest = configuration()
    ci_raw, ci_digest = ci_manifests()
    claims = (cache_claims(repositories, cache_storage_class) if cache_storage_class else
              cache_claims(repositories, workspace_class, 'ReadWriteOnce') if workspace_class else cache_claims(repositories))
    raw = fetch_release(cache, lock)
    verify_release(raw, lock)
    tekton = desired_tekton(objects(run, kubectl, raw), lock, config, cluster_uid, pod_template)
    require_ownership(run, kubectl, tekton + [{'apiVersion': 'v1', 'kind': 'Namespace', 'metadata': {'name': CI_NAMESPACE}}], cluster_uid)
    apply(run, kubectl, tekton)
    wait_ready(run, kubectl, lock, timeout)
    # Tekton kinds are only known to kubectl once the CRDs are established.
    ci = apply_pod_quotas(desired_ci(objects(run, kubectl, b'\n---\n'.join(ci_raw[name] for name in CI_FILES)) + claims,
                                     cluster_uid), quotas)
    ci = repository_manager_task(ci, repository_manager)
    task_digest = None
    if repository_manager is not None:
        # The applied Task differs from the committed bytes in ciSHA256.
        task_digest = digest(json.dumps([i for i in ci if i['kind'] == 'Task' and i.get('metadata', {}).get('name') == 'maven-dependencies'],
                                        sort_keys=True, separators=(',', ':')).encode())
    # None or zot: the committed push Task and registry egress, unchanged.
    ci, registry_digest = delivery_catalog(ci, delivery_registry_selection, openshift=False)
    policy_digest = None
    if cache_storage_class:
        ci = shared_placement(ci)
    if workspace_class:
        ci = workspace_storage_class(ci, workspace_class)
    if cache_storage_class or workspace_class:
        # The applied policy differs from the committed bytes in ciSHA256.
        policy_digest = digest(json.dumps([i for i in ci if i['kind'] == 'ValidatingAdmissionPolicy'],
                                          sort_keys=True, separators=(',', ':')).encode())
    require_ownership(run, kubectl, ci, cluster_uid)
    # A server dry run cannot create the namespace its other objects need.
    apply(run, kubectl, [i for i in ci if i['kind'] == 'Namespace'])
    namespaced = [i for i in ci if i['kind'] != 'Namespace']
    attempts = wait_admission(run, kubectl, namespaced)
    apply(run, kubectl, namespaced)
    # The single two-pod quota of an earlier revision is replaced by the
    # candidate and fetch quotas; it would otherwise keep capping both.
    run(kubectl + ['delete', 'resourcequota', 'ai-sdlc-ci-pods', '-n', CI_NAMESPACE, '--ignore-not-found'],
        stdout=subprocess.DEVNULL)
    released = release_stale_assistants(run, kubectl)
    observation = observe(run, kubectl, lock)
    if not observation['ready']:
        raise ValueError('Tekton CI is not ready after installation; owned state is retained for reapplication')
    return dict(observation, lockSHA256=lock_digest, configurationSHA256=config_digest, ciSHA256=ci_digest,
                admissionAttempts=attempts, releasedAssistants=released, podQuotas=quotas,
                **({'defaultPodTemplate': pod_template} if pod_template is not None else {}),
                **({'cacheStorageClass': cache_storage_class, 'admittedPlacement': 'sandbox-workers',
                    'appliedAdmissionPolicySHA256': policy_digest}
                   if cache_storage_class else {}),
                **({'workspaceStorageClass': workspace_class, 'appliedAdmissionPolicySHA256': policy_digest}
                   if workspace_class else {}),
                mavenDependencies=({'egress': REPOSITORY_MANAGER_EGRESS, 'settingsConfigMap': CI_NAMESPACE + '/' + MAVEN_SETTINGS_CONFIGMAP,
                                    'credential': repository_manager['credential'], 'appliedTaskSHA256': task_digest}
                                   if repository_manager is not None else {'egress': 'fetch'}),
                **({'deliveryRegistry': {'mode': delivery_registry_selection['mode'], 'appliedCatalogSHA256': registry_digest}}
                   if registry_digest else {}),
                cacheClaims={r: cache_claim(r) for r in sorted(set(repositories))})


def parse_node_selector(values):
    """KEY=VALUE options as a label map (validated by openshift_ci_files)."""
    selector = {}
    for value in values or []:
        name, sep, item = value.partition('=')
        if not sep or name in selector:
            raise ValueError('--node-selector takes distinct KEY=VALUE pairs')
        selector[name] = item
    return selector


def installer_openshift_options(args):
    """The installer's OpenShift catalog options (openshift_options)."""
    return openshift_options(getattr(args, 'runtime_class', None),
                             parse_node_selector(getattr(args, 'tekton_ci_node_selector', None)),
                             getattr(args, 'tekton_ci_pipelines_operator_user', None),
                             getattr(args, 'admin_group', None), getattr(args, 'admin_user', None))


# Every identity read is bounded so the preflight cannot hang (#1195).
IDENTITY_REQUEST_TIMEOUT = '20s'
IDENTITY_PROCESS_SECONDS = 30


def whoami(run, kubectl):
    """The installing identity's user name and groups (kubectl auth whoami,
    a SelfSubjectReview). Nothing else of the review is kept."""
    try:
        result = run(kubectl + ['auth', 'whoami', '-o', 'json', '--request-timeout=' + IDENTITY_REQUEST_TIMEOUT],
                     capture_output=True, check=False, timeout=IDENTITY_PROCESS_SECONDS)
    except (subprocess.SubprocessError, OSError):
        raise ValueError('Cannot read the installing identity with kubectl auth whoami (SelfSubjectReview); '
                         'nothing was changed') from None
    try:
        info = (json.loads(result.stdout or '') if result.returncode == 0 else {}).get('status', {}).get('userInfo') or {}
        username, groups = info.get('username'), info.get('groups') or []
    except (ValueError, AttributeError, TypeError):
        username, groups = None, []
    if not isinstance(username, str) or not username or not isinstance(groups, list):
        raise ValueError('Cannot read the installing identity with kubectl auth whoami (SelfSubjectReview); '
                         'nothing was changed')
    return username, [g for g in groups if isinstance(g, str)]


def oc_command(kubeconfig=None, context=None):
    """The oc prefix of a remedy, bound to the installation's kubeconfig and
    context (placeholders when unknown), so it targets the same cluster."""
    return ' '.join(['oc', '--kubeconfig', shlex.quote(str(kubeconfig)) if kubeconfig else 'KUBECONFIG',
                     '--context', shlex.quote(str(context)) if context else 'CONTEXT'])


# A Group just created or filled (./install.sh openshift up, #1195) can be
# missing from the review for a while: each kube-apiserver caches the OAuth
# token's groups. When a selected --admin-group Group lists the user, the
# preflight retries this long, this often, until this many consecutive
# reviews show an administrator group (a stale instance can answer next).
ADMIN_IDENTITY_RETRY_SECONDS = 600  # as openshift up's wait (#1246)
# No review has shown the Group after this long: the cluster does not
# resolve Group objects (external OIDC), which never converges, so the
# preflight refuses early, as openshift up does (#1245).
ADMIN_IDENTITY_UNSEEN_SECONDS = 180
ADMIN_IDENTITY_POLL_SECONDS = 5
ADMIN_IDENTITY_CONFIRMATIONS = 3


def _groups_listing(run, kubectl, groups, username):
    """The selected Group objects that list username (read-only; a Group
    that cannot be read counts as not listing it)."""
    listing = []
    for group in groups:
        try:
            result = run(kubectl + ['get', 'groups.user.openshift.io', group, '--ignore-not-found', '-o', 'json',
                                    '--request-timeout=' + IDENTITY_REQUEST_TIMEOUT],
                         capture_output=True, check=False, timeout=IDENTITY_PROCESS_SECONDS)
        except (subprocess.SubprocessError, OSError):
            continue
        try:
            item = json.loads(result.stdout) if result.returncode == 0 and (result.stdout or '').strip() else {}
        except ValueError:
            item = {}
        users = item.get('users') if isinstance(item, dict) else None
        if isinstance(users, list) and username in users:
            listing.append(group)
    return listing


def require_admin_identity(run, kubectl, admin_groups=None, kubeconfig=None, context=None,
                           sleep=None, clock=None, admin_users=None):
    """Read-only, before any change on OpenShift (#1170): the installing
    identity must be one the CI admission policies exempt as an
    administrator, or the installer's own writes into ai-sdlc-ci (such as
    its Maven settings ConfigMap) are denied halfway through. Returns the
    identity and the administrator group(s) that cover it.

    When the review shows none but a selected --admin-group Group exists
    and lists the user (membership the API server does not report yet,
    #1195), the review is retried for a bounded window until
    ADMIN_IDENTITY_CONFIRMATIONS consecutive reviews show it; a review
    that never shows it within ADMIN_IDENTITY_UNSEEN_SECONDS is refused
    early (external OIDC, as openshift up's wait), and otherwise the
    refusal is immediate. A selected administrator service account user
    (--admin-user, #1205) is covered by its user name alone."""
    administrators = openshift_admin_groups(admin_groups)
    username, groups = whoami(run, kubectl)
    if username in admin_service_accounts(admin_users):
        return {'username': username, 'administratorGroups': [], 'administratorUser': username}
    covered = sorted(set(groups) & set(administrators))
    pending = ''
    listing = _groups_listing(run, kubectl, extra_admin_groups(admin_groups), username) if not covered else []
    if listing:
        sleep, clock = sleep or time.sleep, clock or time.monotonic
        started = clock()
        deadline = started + ADMIN_IDENTITY_RETRY_SECONDS
        # As openshift up's wait: no review showing the Group at all within
        # the unseen bound means the cluster does not resolve Group objects
        # (external OIDC), which never converges, so refuse early.
        unseen = started + min(ADMIN_IDENTITY_UNSEEN_SECONDS, ADMIN_IDENTITY_RETRY_SECONDS)
        streak, seen = 0, False
        while streak < ADMIN_IDENTITY_CONFIRMATIONS:
            if clock() >= deadline or (not seen and clock() >= unseen):
                break
            sleep(ADMIN_IDENTITY_POLL_SECONDS)
            username, groups = whoami(run, kubectl)
            covered = sorted(set(groups) & set(administrators))
            seen = seen or bool(covered)
            streak = streak + 1 if covered else 0
        if streak < ADMIN_IDENTITY_CONFIRMATIONS:
            covered = []
            window = ADMIN_IDENTITY_RETRY_SECONDS if seen else min(ADMIN_IDENTITY_UNSEEN_SECONDS,
                                                                   ADMIN_IDENTITY_RETRY_SECONDS)
            pending = (' Group ' + ', '.join(listing) + ' lists ' + json.dumps(username) + ', but %d consecutive reviews '
                       'did not show it within %d s (the cluster may authenticate this identity without OpenShift Group '
                       'objects, such as external OIDC; select a group of its token).' % (
                           ADMIN_IDENTITY_CONFIRMATIONS, window))
    if not covered:
        extra = extra_admin_groups(admin_groups)
        group = extra[0] if extra else UP_ADMIN_GROUP
        oc, user = oc_command(kubeconfig, context), shlex.quote(username)
        raise ValueError('The installing identity ' + json.dumps(username) + ' is in none of the administrator groups the '
                         'Tekton CI admission policies exempt (' + ', '.join(administrators) + '), so they would deny the '
                         "installer's own writes. Nothing was changed." + pending + " Add the user to an administrator Group, for "
                         'example: ' + oc + ' adm groups new ' + group + ' ' + user + ' (or ' + oc + ' adm groups add-users '
                         + group + ' ' + user + ') and select it with --admin-group ' + group + ', or run ./install.sh '
                         'openshift up, which creates and selects its own Group (docs/operations/openshift.md#administrator-group)')
    return {'username': username, 'administratorGroups': covered}


def validate_options(args):
    openshift_only = (getattr(args, 'tekton_ci_node_selector', None) or getattr(args, 'tekton_ci_pipelines_operator_user', None)
                      is not None or getattr(args, 'configure_openshift_pipelines', None)
                      or getattr(args, 'admin_group', None) is not None or getattr(args, 'admin_user', None) is not None)
    if openshift_only and (not getattr(args, 'tekton_ci', None) or getattr(args, 'platform', None) != 'openshift'):
        raise ValueError('--tekton-ci-node-selector, --tekton-ci-pipelines-operator-user, --admin-group, --admin-user and '
                         '--configure-openshift-pipelines require --tekton-ci on --platform openshift')
    if not getattr(args, 'tekton_ci', None):
        if getattr(args, 'tekton_ci_repository', None):
            raise ValueError('--tekton-ci-repository requires --tekton-ci')
        if getattr(args, 'tekton_ci_candidate_pods', None) is not None or getattr(args, 'tekton_ci_fetch_pods', None) is not None:
            raise ValueError('--tekton-ci-candidate-pods and --tekton-ci-fetch-pods require --tekton-ci')
        return
    if args.command not in ('plan', 'local', 'status'):
        raise ValueError('--tekton-ci requires plan, local or status')
    if args.platform not in PLATFORMS:
        raise ValueError('--tekton-ci supports the kind and openshift platforms only; Konflux provides its own Tekton')
    if args.platform == 'openshift':
        if getattr(args, 'configure_openshift_pipelines', None) and args.command != 'local':
            raise ValueError('--configure-openshift-pipelines requires local')
        # Refused before any effect: the rendering validates every option.
        ci_manifests('openshift', **installer_openshift_options(args))
    for repository in getattr(args, 'tekton_ci_repository', None) or []:
        cache_claim(repository)
    pod_quotas(getattr(args, 'tekton_ci_candidate_pods', None), getattr(args, 'tekton_ci_fetch_pods', None))


def cache_dir():
    return Path(os.environ.get('XDG_CACHE_HOME', Path.home() / '.cache')) / 'ai-sdlc/tekton'


def main(argv=None):
    """Offline plan and rendering; installation goes through ./install.sh."""
    import argparse
    parser = argparse.ArgumentParser(description='Plan or render the reviewed Tekton CI catalog offline (no cluster access).')
    parser.add_argument('command', choices=['plan', 'render'])
    parser.add_argument('--platform', choices=PLATFORMS, default='kind')
    parser.add_argument('--runtime-class', help='sandbox RuntimeClass the admission policy admits; openshift only (default ai-sdlc-offline)')
    parser.add_argument('--node-selector', action='append', default=[], metavar='KEY=VALUE',
                        help='node label the CI run template may select; openshift only (repeat; default none)')
    parser.add_argument('--pipelines-operator-user', help='OpenShift Pipelines operator service account user; openshift only')
    parser.add_argument('--admin-group', action='append', metavar='NAME',
                        help='extra OpenShift Group exempted as administrator; openshift only (repeat; default none)')
    parser.add_argument('--admin-user', action='append', metavar='USER',
                        help='service account user (system:serviceaccount:NS:NAME) exempted as administrator; openshift only '
                             '(repeat; default none)')
    args = parser.parse_args(argv)
    try:
        selector = parse_node_selector(args.node_selector)
        options = {'runtime_class': args.runtime_class, 'node_selector': selector,
                   'pipelines_operator_user': args.pipelines_operator_user, 'admin_groups': args.admin_group,
                   'admin_users': args.admin_user}
        if args.command == 'plan':
            sys.stdout.write(json.dumps(plan(args.platform, **options), indent=1, sort_keys=True) + '\n')
            return 0
        if args.platform == 'kind':
            plan('kind', **options)  # refuses openshift-only options
            raw, _ = ci_manifests()
        else:
            raw, _ = ci_manifests('openshift', **{k: v for k, v in options.items() if v is not None})
        sys.stdout.write('---\n'.join(raw[name].decode('utf-8').strip() + '\n' for name in CI_FILES))
        return 0
    except ValueError as error:
        print('error: ' + str(error), file=sys.stderr)
        return 1


if __name__ == '__main__':
    sys.exit(main())
