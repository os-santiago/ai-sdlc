"""Target an existing OpenShift cluster instead of creating a kind cluster.

The installer never creates, deletes or reconfigures the cluster or its nodes.
It records the cluster's identity on first use and refuses a different
cluster later. The administrator provides, beforehand, the sandbox runtime as
a RuntimeClass (the platform's standard class, such as `kata` for OpenShift
sandboxed containers, selected with --runtime-class; `ai-sdlc-offline` by
default) and a default StorageClass. See docs/operations/openshift.md.
"""
import json
import math
import os
import re
import subprocess
import time
from pathlib import Path

MARKER = 'openshift-ownership.json'
# Markers of the kind and Konflux installers, which own their own state.
OTHER_MARKERS = ('ownership.json', 'konflux-ownership.json')


# The context names the installation record may hold: the local-evaluation
# playbooks (roles/common/tasks/openshift-ownership.yml) bind exactly this
# pattern, so a name outside it is refused here, before anything is recorded.
CONTEXT_NAME = re.compile(r'[A-Za-z0-9][A-Za-z0-9_.:/@-]{0,252}')


def validate_options(args):
    runtime_class = getattr(args, 'runtime_class', None)
    if args.platform != 'openshift':
        if args.kubeconfig is not None or args.context is not None:
            raise ValueError('--kubeconfig and --context select an existing OpenShift cluster; use --platform openshift')
        # kind and Konflux install and use their own ai-sdlc-offline class.
        if runtime_class not in (None, 'ai-sdlc-offline'):
            raise ValueError('--runtime-class selects a platform sandbox RuntimeClass; use --platform openshift (kind installs ai-sdlc-offline)')
        return
    if args.kubeconfig is None or args.context is None:
        raise ValueError('OpenShift installation requires an explicit --kubeconfig and --context')
    if args.command not in ('plan', 'local', 'status', 'credentials'):
        raise ValueError('OpenShift installation supports plan, local, status and credentials')
    # plan and local record the context; status and credentials only read an
    # existing installation, whatever its context is named.
    if args.command in ('plan', 'local') and not CONTEXT_NAME.fullmatch(args.context):
        raise ValueError('--context %r is not a supported context name: use letters, digits and _.:/@- (starting with a '
                         'letter or digit, at most 253 characters); rename it with kubectl config rename-context' % args.context)


def refuse_other_platform(state):
    """The kind and Konflux paths call this too: one state directory, one platform."""
    if (state / MARKER).exists():
        raise ValueError('This --cluster state belongs to an OpenShift installation; choose another --cluster')


def private_copy(source, target):
    """Write the kubeconfig as 0600 from the first byte, never following a link."""
    data = source.read_bytes()
    target.unlink(missing_ok=True)
    fd = os.open(target, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
    with os.fdopen(fd, 'wb') as output:
        output.write(data)


def connect(run, binaries, state, args):
    """kubectl bound to the given context, the cluster UID and whether this is the first use."""
    if any((state / name).exists() for name in OTHER_MARKERS):
        raise ValueError('This --cluster state belongs to a kind or Konflux installation; choose another --cluster')
    source = Path(args.kubeconfig).expanduser()
    if not source.is_file():
        raise ValueError('The OpenShift kubeconfig does not exist')
    state.chmod(0o700)
    kubeconfig = state / 'kubeconfig'
    private_copy(source, kubeconfig)
    kubectl = [binaries['kubectl'], '--kubeconfig', str(kubeconfig), '--context', args.context]
    cluster_uid = run(kubectl + ['get', 'namespace', 'kube-system', '-o', 'jsonpath={.metadata.uid}'], capture_output=True).stdout.strip()
    if not cluster_uid:
        raise ValueError('Cannot establish the OpenShift cluster identity')
    # Never record a cluster that is not OpenShift.
    if 'security.openshift.io/v1' not in run(kubectl + ['api-versions'], capture_output=True).stdout.split():
        raise ValueError('The selected cluster is not OpenShift (no security.openshift.io/v1 API)')
    marker = state / MARKER
    expected = {'cluster': args.cluster, 'platform': 'openshift', 'context': args.context, 'clusterUID': cluster_uid}
    if marker.exists():
        # ./install.sh openshift up adds who installed (installedBy, #1205);
        # the identity of the cluster and context is these four fields.
        recorded = json.loads(marker.read_text())
        if not isinstance(recorded, dict) or {key: recorded.get(key) for key in expected} != expected:
            raise ValueError('This installation state belongs to a different OpenShift cluster or context')
        return kubeconfig, kubectl, cluster_uid, False
    if args.command != 'local':
        raise ValueError('No OpenShift installation is recorded for this cluster name')
    marker.write_text(json.dumps(expected) + '\n')
    return kubeconfig, kubectl, cluster_uid, True


def preflight(run, kubectl, sandbox, runtime_class='ai-sdlc-offline', storage_class=None, shared_storage_class=None):
    """Fail before any change when the cluster lacks what the runtime needs.
    Storage: a default StorageClass, or the --storage-class one; a
    --shared-storage-class must exist too (docs/operations/storage.md)."""
    groups = run(kubectl + ['api-versions'], capture_output=True).stdout.split()
    if 'security.openshift.io/v1' not in groups:
        raise ValueError('The selected cluster is not OpenShift (no security.openshift.io/v1 API)')
    classes = json.loads(run(kubectl + ['get', 'storageclass', '-o', 'json'], capture_output=True).stdout).get('items', [])
    names = {c.get('metadata', {}).get('name') for c in classes}
    for option, name in (('--storage-class', storage_class), ('--shared-storage-class', shared_storage_class)):
        if name is not None and name not in names:
            raise ValueError('StorageClass %s (%s) does not exist in the cluster' % (name, option))
    if storage_class is None and not any(
            c.get('metadata', {}).get('annotations', {}).get('storageclass.kubernetes.io/is-default-class') == 'true' for c in classes):
        raise ValueError('OpenShift installation requires a default StorageClass, or one named with --storage-class')
    if sandbox:
        result = run(kubectl + ['get', 'runtimeclass', runtime_class, '-o', 'json'], capture_output=True, check=False)
        if result.returncode != 0:
            raise ValueError('Provide the sandbox runtime as RuntimeClass ' + runtime_class + ' before installing, or select the installed class with --runtime-class (docs/operations/openshift.md)')
        return json.loads(result.stdout).get('handler', '')
    return ''


WEBSOCKET_EXEC_GATE = 'TranslateStreamCloseWebsocketRequests'
EXEC_PROTOCOL_REQUEST_TIMEOUT = '15s'
EXEC_PROTOCOL_COMMAND_TIMEOUT = 30


def exec_protocol(run, kubectl):
    """Informational: how the runtime's pod execs reach the helpers (#1168).
    'websocket' when the API server translates WebSocket exec (the feature
    gate is enabled), 'spdy-fallback' when it is disabled (OpenShift 4.21: the
    controller's API client then falls back to SPDY), 'unknown' when the
    cluster FeatureGate cannot be read within its bound. The protocol is
    inferred from the FeatureGate configuration, not probed. Either way the
    runtime works, so the read never stops the install."""
    try:
        result = run(kubectl + ['get', 'featuregate', 'cluster', '-o', 'json', '--request-timeout=' + EXEC_PROTOCOL_REQUEST_TIMEOUT],
                     capture_output=True, check=False, timeout=EXEC_PROTOCOL_COMMAND_TIMEOUT)
    except (subprocess.SubprocessError, OSError):
        result = None
    gates = []
    if result is not None and result.returncode == 0:
        try:
            document = json.loads(result.stdout)
        except ValueError:
            document = None
        status = document.get('status') if isinstance(document, dict) else None
        listed = status.get('featureGates') if isinstance(status, dict) else None
        if isinstance(listed, list) and all(isinstance(entry, dict) for entry in listed):
            gates = listed

    def named(entry, key):
        values = entry.get(key)
        return isinstance(values, list) and any(isinstance(g, dict) and g.get('name') == WEBSOCKET_EXEC_GATE for g in values)
    if any(named(entry, 'disabled') for entry in gates):
        protocol = 'spdy-fallback'
    elif gates and all(named(entry, 'enabled') for entry in gates):
        protocol = 'websocket'
    else:
        protocol = 'unknown'
    return {'protocol': protocol, 'featureGate': WEBSOCKET_EXEC_GATE}


_QUANTITY = re.compile(r'([0-9]+(?:\.[0-9]+)?)(m|Ki|Mi|Gi|Ti|k|M|G|T)?')
_FACTOR = {None: 1, 'm': 0.001, 'k': 10**3, 'M': 10**6, 'G': 10**9, 'T': 10**12,
           'Ki': 2**10, 'Mi': 2**20, 'Gi': 2**30, 'Ti': 2**40}


def pod_overhead(run, kubectl, runtime_class):
    """The class's overhead.podFixed as chart quota headroom, rounded up to
    whole millicores and Mi; empty when the class declares no overhead."""
    result = run(kubectl + ['get', 'runtimeclass', runtime_class, '-o', 'json'], capture_output=True)
    fixed = ((json.loads(result.stdout).get('overhead') or {}).get('podFixed')) or {}
    if not isinstance(fixed, dict) or set(fixed) - {'cpu', 'memory'}:
        raise ValueError('RuntimeClass ' + runtime_class + ' declares an unsupported pod overhead; only cpu and memory are supported')
    headroom = {}
    for name, value in fixed.items():
        match = _QUANTITY.fullmatch(str(value))
        if not match:
            raise ValueError('RuntimeClass ' + runtime_class + ' declares an unsupported ' + name + ' overhead quantity')
        amount = float(match.group(1)) * _FACTOR[match.group(2)]
        if name == 'cpu':
            headroom['cpu'] = str(math.ceil(round(amount * 1000, 6))) + 'm'
        else:
            headroom['memory'] = str(math.ceil(round(amount / 2**20, 6))) + 'Mi'
    if any(int(v[:-1] if v.endswith('m') else v[:-2]) > 999999 for v in headroom.values()):
        raise ValueError('RuntimeClass ' + runtime_class + ' declares a pod overhead above the supported bound')
    return {k: v for k, v in headroom.items() if v not in ('0m', '0Mi')}


# Verifier dependency caches on OpenShift (#1141): the sealed dependency cache
# and overlay claims (deps-<key>, deps-overlay-<key>) are filled in the CI
# namespace and rebound, read-only, to the verifier namespace. Every pod gets
# its namespace's SELinux MCS level (openshift.io/sa.scc.mcs, enforced by the
# SCC's seLinuxContext MustRunAs), CRI-O labels a read-write volume with the
# writing pod's level, and a read-only volume is never relabelled. With the
# allocator's distinct levels per namespace, the verification pods are denied
# every file of the cache, whatever its mode, under runc and Kata alike.
MCS_ANNOTATION = 'openshift.io/sa.scc.mcs'
CI_NAMESPACE = 'ai-sdlc-ci'
VERIFIER_NAMESPACE = 'ai-sdlc-verifiers'
VERIFIER_MCS_PLAN = ('after the chart and Tekton CI, ' + VERIFIER_NAMESPACE + ' gets the ' + MCS_ANNOTATION
                     + ' level of ' + CI_NAMESPACE + ' (when both exist), so verification pods can read the '
                     'dependency caches filled there')
MCS_LEVEL = re.compile(r's0:c([0-9]{1,4}),c([0-9]{1,4})')
# How long to wait for the namespace security allocator to annotate a
# namespace the install has just created.
MCS_WAIT_ATTEMPTS = 30
MCS_WAIT_SECONDS = 2


def _mcs_categories(level):
    match = MCS_LEVEL.fullmatch(level or '')
    return frozenset(match.groups()) if match and match.group(1) != match.group(2) else None


def _namespace_annotations(run, kubectl, name):
    """The namespace's annotations, or None when it does not exist."""
    out = run(kubectl + ['get', 'namespace', name, '--ignore-not-found', '-o', 'json'], capture_output=True).stdout
    if not out.strip():
        return None
    return json.loads(out).get('metadata', {}).get('annotations') or {}


def align_verifier_mcs(run, kubectl, sleep=time.sleep, attempts=MCS_WAIT_ATTEMPTS):
    """Give the verifier namespace the CI namespace's MCS level, so the
    verification pods can read the dependency caches the CI namespace fills
    (docs/operations/openshift.md#dependency-caches-and-selinux).

    Only the openshift.io/sa.scc.mcs annotation of ai-sdlc-verifiers changes,
    with a test of its current value; no SCC, relabel permission or writable
    attachment of a sealed claim is granted. Pods created afterwards get the
    new level; sealed claims keep their labels and become readable. Idempotent:
    a level that already matches (categories in either order) is left alone.
    Without the CI namespace (no Tekton CI, so no filled cache) nothing
    changes."""
    for attempt in range(attempts):
        ci = _namespace_annotations(run, kubectl, CI_NAMESPACE)
        verifiers = _namespace_annotations(run, kubectl, VERIFIER_NAMESPACE)
        if ci is None or verifiers is None:
            return {'changed': False, 'reason': 'namespace-absent',
                    'namespace': CI_NAMESPACE if ci is None else VERIFIER_NAMESPACE}
        if MCS_ANNOTATION in ci and MCS_ANNOTATION in verifiers:
            break
        if attempt + 1 < attempts:
            sleep(MCS_WAIT_SECONDS)
    else:
        raise ValueError('The namespaces ' + CI_NAMESPACE + ' and ' + VERIFIER_NAMESPACE + ' carry no ' + MCS_ANNOTATION
                         + ' annotation; the OpenShift namespace security allocator has not run')
    level, current = ci[MCS_ANNOTATION], verifiers[MCS_ANNOTATION]
    for name, value in ((CI_NAMESPACE, level), (VERIFIER_NAMESPACE, current)):
        if _mcs_categories(value) is None:
            raise ValueError('Namespace ' + name + ' has an unsupported ' + MCS_ANNOTATION + ' level (expected s0:cN,cM)')
    if _mcs_categories(level) == _mcs_categories(current):
        return {'changed': False, 'level': current}
    path = '/metadata/annotations/' + MCS_ANNOTATION.replace('~', '~0').replace('/', '~1')
    run(kubectl + ['patch', 'namespace', VERIFIER_NAMESPACE, '--type', 'json', '-p',
                   json.dumps([{'op': 'test', 'path': path, 'value': current},
                               {'op': 'replace', 'path': path, 'value': level}])])
    return {'changed': True, 'level': level, 'previous': current}
