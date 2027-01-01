#!/usr/bin/env python3
"""Install the committed Helm desired state; never advance delivery work."""
import argparse
from contextlib import ExitStack, contextmanager
import base64
import copy
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import platform
import re
import secrets
import shutil
import signal
import subprocess
import sys
import tarfile
import tempfile
import threading
import time
from types import SimpleNamespace
import urllib.request

# The supported installer host is Linux amd64 (docs/quickstart.md#prerequisites).
# This check precedes every installer import that relies on a Unix-only API
# (fcntl locks, inotify), so an unsupported native host — Windows with Git Bash
# included — gets the documented platform diagnostic and remedy instead of a
# ModuleNotFoundError traceback (#1368). install_quickstart.prerequisites
# reports the same platform-unsupported reason on the guided path.
if platform.system() != 'Linux' or platform.machine() not in ('x86_64', 'amd64'):
    print('[fail] platform: %s %s (platform-unsupported)' % (platform.system(), platform.machine()),
          file=sys.stderr)
    print('       remedy: use a Linux amd64 host; other platforms are not yet validated', file=sys.stderr)
    print('       setup: https://github.com/os-santiago/ai-sdlc/blob/main/docs/quickstart.md#prerequisites',
          file=sys.stderr)
    sys.exit(1)

import github_client
import network_probe
import install_config
import install_options
import install_container_run
import project_install
import github_merge_policy
import konflux_runtime_install
import openshift_install
import build_runtime_install
import kind_nodes
import host_resources
import install_model_bridge
import install_model_probe
import install_model_upstream_ca
import tekton_ci_install
import delivery_registry
import storage_options
import console_route_options

ROOT = Path(__file__).resolve().parents[1]
LOCAL = ROOT / 'runtime/k8s/deploy/local'
CHART = ROOT / 'runtime/k8s/deploy/helm/ai-sdlc-k8s-runtime'
# Platform values overlays: the only per-platform chart values, one file per
# --platform (docs/architecture/installation-modes.md#42-one-rendering-path).
PLATFORMS = LOCAL / 'platforms'
# --delivery-approval-timeout-hours: the inclusive range (the option
# registry's bounds, which openshift up and its schema check too).
MIN_APPROVAL_TIMEOUT_HOURS, MAX_APPROVAL_TIMEOUT_HOURS = 1, 168
# The options install.py itself defaults when absent; each value comes from
# the option registry (tools/install_options.py), the images path relative to
# the checkout.
MAIN_DEFAULTS = ('platform', 'cluster', 'provider', 'images', 'repository', 'environment', 'profile')
COMPONENT_NAMES = {'intake': 'intake', 'admissionController': 'admission-controller',
                   'orchestrator': 'orchestrator', 'worker': 'worker',
                   'releaseManager': 'release-manager', 'relay': 'relay'}
COMPONENTS = tuple(COMPONENT_NAMES)
NAMESPACE = 'ai-sdlc-runtime'
ROLES = ('intake', 'admission-controller', 'orchestrator', 'worker', 'verifier', 'release-manager', 'relay', 'deployer')
ALL_ROLES = ROLES + ('build-controller',)
# The optional read-only flow console observer (docs/operations/flow-console.md).
# It is not a workflow component: no identity, only a database login that the
# migrator provisions while passwords.json names it.
CONSOLE_ROLE = 'flow-console'
CONSOLE_SECRET = 'ai-sdlc-flow-console-database'
CONSOLE_SERVICE = 'ai-sdlc-flow-console'
# The optional delivery controller (docs/operations/delivery-controller.md):
# like the console, not a workflow component and without an identity; its
# database login exists while passwords.json names it.
DELIVERY_ROLE = 'delivery-controller'
DELIVERY_SECRET = 'ai-sdlc-delivery-database'
DELIVERY_DEPLOYMENT = 'ai-sdlc-delivery-controller'
# The production namespace the delivery controller deploys to: the same
# Namespace, labels and field manager as the production role
# (deploy/ansible/local-evaluation/roles/production/templates/namespace.yaml.j2,
# kept equal by test_delivery_install).
PRODUCTION_FIELD_MANAGER = 'ai-sdlc-production'
PRODUCTION_NAMESPACE_LABELS = {
    'app.kubernetes.io/part-of': 'ai-sdlc',
    'pod-security.kubernetes.io/enforce': 'restricted',
    'pod-security.kubernetes.io/enforce-version': 'latest',
    'pod-security.kubernetes.io/warn': 'restricted',
    'pod-security.kubernetes.io/audit': 'restricted',
}


# kubectl prints a refused API connection as "The connection to the server
# HOST was refused - did you specify the right host or port?", without the
# "dial tcp ... connection refused" cause (#1402).
REFUSED = 'was refused - did you specify the right host or port'
# Side-effect-free kubectl and helm reads retry these errors: a host resolver
# or network blip, or an API server briefly unavailable (#1243, #1245). Any
# other error, and every command that may change state, fails at once.
TRANSIENT_READ_ERRORS = ('server misbehaving', 'no such host', 'temporary failure in name resolution',
                         'connection refused', REFUSED, 'connection reset', 'i/o timeout', 'tls handshake timeout',
                         'the server is currently unable to handle the request', 'etcdserver: request timed out',
                         'http2: client connection lost', 'context deadline exceeded', 'unexpected eof',
                         'net/http: request canceled', 'no route to host', 'network is unreachable',
                         'unable to connect to the server: eof', 'etcdserver: leader changed', 'too many requests',
                         'service unavailable', 'the server was unable to return a response in the time allotted')
READ_BACKOFF_SECONDS = (2, 5, 10, 20, 30)
READ_RETRY_SECONDS = 90
# A kubectl change is retried only when its request never reached the API
# server: kubectl printed nothing on stdout, where it reports each object it
# changed (#1245), and every error line is a client-side connection error
# (#1405): kubectl could not open a TCP connection (a host resolver blip:
# "dial tcp: lookup ...", or a refusal: "dial tcp ...: connection refused",
# or _REFUSED_LINE, kubectl's rewrite of an unwrapped refusal). One unsent marker is
# not enough: a multi-document apply or create that stored object 1 but lost
# its response ("read: connection reset by peer") and then could not dial
# for object 2 prints both errors, one per line
# (k8s.io/kubectl/pkg/cmd/util/helpers.go, MultipleErrors). _UNSENT_FRAME
# matches the lines of apply's multi-line "error when retrieving current
# configuration of:" message that carry no error of their own (prefixed with
# "error: " when it is kubectl's only error, helpers.go checkErr); any other
# unrecognised line (a warning, a log line) means the change runs once. A
# server's own error ("Error from server ...", which can quote a webhook's
# dial error) is never retried. Only these verbs, without an output format
# (which defers stdout), are retried; streaming, interactive and
# remote-command verbs never are.
#
# Residual cases, where a dial error follows a request the server may have
# processed: client-go re-sends a write after a 429/5xx with Retry-After
# (k8s.io/client-go/rest/request.go); Go's HTTP/2 transport, kubectl's
# default over TLS, re-sends a request after a GOAWAY or REFUSED_STREAM
# (both mean unprocessed) and after a peer's RST_STREAM PROTOCOL_ERROR,
# which does not (golang.org/x/net/http2/transport.go, canRetryError). If
# such a re-send's new dial is refused, kubectl prints "was refused" though
# the first copy may have landed; a retry then re-applies the same state, or
# meets AlreadyExists (create) or NotFound (delete) and fails visibly. Go's
# HTTP/1.1 transport is not a residual case: it re-sends a request that
# failed on a reused keep-alive connection only when nothing was written, or
# when the request is replayable, which a write is not (GET, HEAD, OPTIONS,
# TRACE, or an Idempotency-Key or X-Idempotency-Key header, which client-go
# never sets; net/http
# transport.go shouldRetryRequest and request.go isReplayable, Go 1.25).
# Lines are split on "\n" alone and blank means ASCII whitespace only, as in
# grep (kubectl-read-retry.sh applies the same rule); the refused pattern is
# the wrapper's too: [^ ]+ keeps the match inside kubectl's one message.
_DIAL_TCP = 'dial tcp'
_REFUSED_LINE = re.compile(r'the connection to the server [^ ]+ was refused - did you specify')
_BLANK_LINE = re.compile(r'[ \t\r\f\v]*')
# The frame lines of "error when retrieving current configuration of:\n" +
# resource.Info.String() + "\nfrom server for: ..."
# (k8s.io/kubectl/pkg/cmd/apply/apply.go, k8s.io/cli-runtime/pkg/resource/visitor.go).
_UNSENT_FRAME = re.compile(r'(error: )?error when retrieving current configuration of:|resource: "[^"]*", groupversionkind: "[^"]*"|'
                           r'name: "[^"]*", namespace: "[^"]*"', re.I)
_SERVER_ANSWERED = 'error from server'
_KUBECTL_UNSENT_RETRY = {'apply', 'create', 'patch', 'delete', 'label', 'annotate', 'replace', 'scale', 'set', 'taint'}
_KUBECTL_READS = {'get', 'api-versions', 'api-resources', 'version', 'auth'}
_KUBECTL_AUTH_READS = {'whoami', 'can-i'}
_HELM_READS = {'list', 'ls', 'status', 'get', 'history', 'version'}
# Global flags that take a separate value, skipped to find the verb. Add any
# separate-value global flag used before a verb here; any other flag before
# the verb (boolean ones too) makes the command a non-read, with no retry.
_VALUE_FLAGS = {'--kubeconfig', '--context', '--kube-context', '--request-timeout', '-n', '--namespace', '--as',
                '--cluster', '--user', '-s', '--server', '--kube-apiserver', '--kube-token', '--kube-as-user'}


_CONTAINER_TOOLS = re.compile(r'(podman|docker|nerdctl|ctr)(-[0-9][0-9.]*)?')


def private_output(args):
    """Whether a command's process may print private material on stderr: a
    container it runs or execs into, kubectl exec, a token, a Secret."""
    if not args:
        return False
    tool = os.path.basename(str(args[0]))
    words = [str(a) for a in args[1:] if not str(a).startswith('-')]
    if _CONTAINER_TOOLS.fullmatch(tool):
        # Diagnostic reads print no container output.
        return not (words and words[0] in ('inspect', 'info', 'stats', 'images', 'ps', 'version'))
    if re.fullmatch(r'kubectl(-[0-9][0-9.]*)?|oc', tool):
        return bool({'exec', 'run', 'attach', 'debug', 'token', 'secret', 'secrets'} & set(words)) or any(
            w.startswith(('secret/', 'secrets/')) for w in words)
    return False


def _command_words(args):
    """The positional words of a kubectl or helm command (verb first), or
    None when a flag before the verb is not known to take no separate value
    and so could hide the verb."""
    words, skip = [], False
    for arg in args[1:]:
        if skip:
            skip = False
        elif arg in _VALUE_FLAGS:
            skip = True
        elif arg.startswith('-'):
            if not words and '=' not in arg:
                return None
        else:
            words.append(arg)
    return words


def read_command(args):
    """Whether args is a kubectl or helm command that only reads. Waits
    (kubectl wait, rollout status) are not here: the kind install's waits run
    once with their own timeout. The Ansible wrapper kubectl-read-retry.sh
    deliberately differs and retries an early failure of a read-only wait (#1271)."""
    if not args:
        return False
    tool = os.path.basename(args[0])
    words = _command_words(args)
    if words is None:
        return False
    if re.fullmatch(r'kubectl(-[0-9][0-9.]*)?|oc', tool):
        if not words or words[0] not in _KUBECTL_READS:
            return False
        return words[0] != 'auth' or (len(words) > 1 and words[1] in _KUBECTL_AUTH_READS)
    if re.fullmatch(r'helm(-[0-9][0-9.]*)?', tool):
        return bool(words) and words[0] in _HELM_READS
    return False


def unsent_retry_command(args):
    """Whether args is a kubectl command that may change state and may be
    retried when its request was not sent (see unsent): not a read (reads
    have their own retry), not a streaming or interactive verb, not a wait."""
    if not args or not re.fullmatch(r'kubectl(-[0-9][0-9.]*)?|oc', os.path.basename(args[0])):
        return False
    words = _command_words(args)
    if not words:
        return False
    if any(a in ('-o', '--output') or a.startswith(('-o=', '--output=')) or (a.startswith('-o') and len(a) > 2)
           or a in ('--edit', '--watch', '-w') for a in args[1:]):
        return False
    if words[0] == 'auth':
        return len(words) > 1 and words[1] == 'reconcile'
    return words[0] in _KUBECTL_UNSENT_RETRY and words[1:2] != ['edit-last-applied']


def unsent(result):
    """Whether a failed kubectl result shows its request never reached the
    API server and that it changed nothing: no stdout, no server answer, and
    every non-blank stderr line an unsent connection error or a frame line
    of one, at least one of them an error."""
    stderr = result.stderr.lower() if isinstance(result.stderr, str) else ''
    # Any stdout, even whitespace, may report a changed object.
    if not isinstance(result.stdout, str) or result.stdout or _SERVER_ANSWERED in stderr:
        return False
    errors = 0
    for line in stderr.split('\n'):
        if _DIAL_TCP in line or _REFUSED_LINE.search(line):
            errors += 1
        elif not _BLANK_LINE.fullmatch(line) and not _UNSENT_FRAME.fullmatch(line):
            return False
    return errors > 0


def run(args, sleep=time.sleep, clock=time.monotonic, **kwargs):
    """subprocess.run, text mode, checked by default. A kubectl or helm read
    whose stderr is captured retries a transient connectivity error with
    backoff within READ_RETRY_SECONDS (retry_reads=False turns this off,
    for callers that retry themselves). A kubectl command that may change
    state, with stdout and stderr captured, is retried the same way only
    while its request was not sent (unsent; retry_unsent=False turns this
    off). retry_limit (a clock() value) ends retries earlier. An unsent
    change's retries also start only within the caller's timeout of the
    first attempt (each attempt keeps the full timeout); reads keep the
    READ_RETRY_SECONDS budget, which a short per-attempt timeout is not."""
    check = kwargs.pop('check', True)
    retry = kwargs.pop('retry_reads', True)
    retry_unsent = kwargs.pop('retry_unsent', True)
    retry_limit = kwargs.pop('retry_limit', None)
    # stderr may be shown on failure only when no input was sent (a manifest
    # can echo field values, Secret data included, in validation errors) or
    # the caller vouches for its input (stderr_safe: reviewed, Secret-free).
    # Commands whose processes may print private material (containers run,
    # kubectl exec, tokens, Secrets) are structural-only by default too.
    stderr_safe = kwargs.pop('stderr_safe', kwargs.get('input') is None and not private_output(args))
    args = [str(a) for a in args]
    captured = kwargs.get('capture_output') or kwargs.get('stderr') == subprocess.PIPE
    retry = retry and captured and read_command(args)
    stdout_captured = kwargs.get('capture_output') or kwargs.get('stdout') == subprocess.PIPE
    retry_unsent = retry_unsent and captured and stdout_captured and unsent_retry_command(args)
    start = clock()
    limit = min([start + READ_RETRY_SECONDS] + ([retry_limit] if retry_limit is not None else []))
    change_limit = min([limit] + ([start + kwargs['timeout']] if kwargs.get('timeout') else []))
    for backoff in READ_BACKOFF_SECONDS + (None,):
        result = subprocess.run(args, check=False, text=True, **kwargs)
        error = (result.stderr or '').lower() if isinstance(result.stderr, str) else ''
        if result.returncode == 0 or backoff is None or clock() + backoff > limit:
            break
        if retry and any(marker in error for marker in TRANSIENT_READ_ERRORS):
            what = 'the read'
        elif retry_unsent and unsent(result) and clock() + backoff <= change_limit:
            what = 'the unsent request'
        else:
            break
        shown = ((result.stderr if stderr_safe else _structural_stderr(result.stderr)) or '').strip().splitlines()
        print('transient API error, retrying ' + what + ': ' + (shown[-1] if shown else '(detail withheld)'),
              file=sys.stderr, flush=True)
        sleep(backoff)
    if check and result.returncode != 0:
        error = subprocess.CalledProcessError(result.returncode, args, result.stdout, result.stderr)
        stderr = result.stderr if isinstance(result.stderr, str) else ''
        error.safe_stderr = stderr if stderr_safe else _structural_stderr(stderr)
        raise error
    return result


# For a command fed input, only lines that name fields and reasons, never
# values: a server-side apply conflict (its summary, the conflicting field
# paths and their managers) and the status reason of a server error.
_PATH = r'\.[A-Za-z0-9_./~\-]{1,300}'
_MANAGER = r'conflicts? with "[^"]{1,200}"( using [\w/.-]+)?:'
# One conflict is one line ("...: conflict with "m": .path"); several are a
# summary, a header per manager and one "- .path" line per field.
_CONFLICT = re.compile(r'(error: )?Apply failed with \d+ conflicts?: ' + _MANAGER + '( ' + _PATH + ')?')
_MANAGER_LINE = re.compile(_MANAGER)
_FIELD = re.compile(r'- ' + _PATH)
_SERVER = re.compile(r'Error from server \((Forbidden|NotFound|AlreadyExists|Conflict|Invalid|BadRequest)\)')
# A client-side connection failure names only the API address: kept as the
# reason ("Unable to connect ...: dial tcp: lookup <host> ...: <cause>").
_DIAL = re.compile(r'.*?(dial tcp[^"]{0,200}?: (server misbehaving|no such host|i/o timeout|connection refused|'
                   r'connection timed out|operation timed out|no route to host|network is unreachable|'
                   r'temporary failure in name resolution))', re.I)


def _structural_stderr(stderr):
    kept = []
    for line in (stderr or '').splitlines():
        line = line.strip()
        if _CONFLICT.fullmatch(line) or _MANAGER_LINE.fullmatch(line) or _FIELD.fullmatch(line):
            kept.append(line)
        elif _SERVER.match(line):
            kept.append(_SERVER.match(line).group(0) + ' (detail withheld)')
        elif _DIAL.match(line):
            kept.append('cannot reach the API server: ' + _DIAL.match(line).group(1))
    return '\n'.join(kept) or None


FAILURE_DETAIL_LINES = 10
FAILURE_DETAIL_BYTES = 2048


def failure_message(error):
    """str(error), plus the last lines of a failed command's stderr when
    run marked it safe to show (never stdout, never the input)."""
    text = str(error)
    detail = getattr(error, 'safe_stderr', None)
    if isinstance(detail, str) and detail.strip():
        lines = [line for line in detail.strip().splitlines() if line.strip()][-FAILURE_DETAIL_LINES:]
        while lines and len('\n'.join(lines)) > FAILURE_DETAIL_BYTES:
            lines = lines[1:] if len(lines) > 1 else [lines[0][-FAILURE_DETAIL_BYTES:]]
        text += '\n' + '\n'.join(lines)
    return text


def digest(data):
    return hashlib.sha256(data).hexdigest()


def host_prerequisites(configure=False, proc_root=Path('/proc/sys/fs/inotify')):
    policy = json.loads((LOCAL / 'host-prerequisites.json').read_text())
    limits = policy.get('inotify', {})
    if policy.get('version') != 1 or set(limits) != {'max_user_instances', 'max_user_watches'}:
        raise ValueError('Unsupported host prerequisite policy')
    for name, minimum in limits.items():
        if type(minimum) is not int or not 1 <= minimum <= 2097152:
            raise ValueError('Invalid inotify prerequisite value')
    observed = {name: int((proc_root / name).read_text().strip()) for name in limits}
    for name, minimum in limits.items():
        current = observed[name]
        if current < minimum:
            if not configure:
                raise ValueError('Host inotify limits are below the committed minimum. Run ./install.sh host --configure-host as root, or apply deploy/local/host-prerequisites.json with your host configuration manager.')
            if os.geteuid() != 0:
                raise ValueError('Host prerequisite changes require root; the installer does not invoke sudo')
            # Monotonic, current-boot changes only. Never lower an existing limit
            # or rewrite a host-managed persistent sysctl configuration.
            run(['sysctl', '-w', 'fs.inotify.' + name + '=' + str(minimum)], stdout=subprocess.DEVNULL)
            observed[name] = int((proc_root / name).read_text().strip())
            if observed[name] < minimum:
                raise ValueError('Host prerequisite change was not applied')
    return observed


# Cluster tools every installation needs. cosign is pinned in the same lock but
# fetched only by `./install.sh tools` and the image-lock resolver.
CLUSTER_TOOLS = ('kind', 'helm', 'kubectl')


CLUSTER_NAME = re.compile(r'[a-z][a-z0-9-]{0,35}')


def state_dir(cluster):
    """The installer's local state of one named cluster (kubeconfig,
    ownership record, installation report, merge receipt)."""
    if not CLUSTER_NAME.fullmatch(cluster or ''):
        raise ValueError('Invalid cluster name: use 1-36 lowercase letters, digits or hyphens, starting with a letter')
    return Path(os.environ.get('XDG_STATE_HOME', Path.home() / '.local/state')) / 'ai-sdlc' / cluster


def tool_cache():
    return Path(os.environ.get('XDG_CACHE_HOME', Path.home() / '.cache')) / 'ai-sdlc/tools'


def tools(cache, names=None):
    if platform.system() != 'Linux' or platform.machine() not in ('x86_64', 'amd64'):
        raise ValueError('This release supports Linux amd64. Other platforms are not yet validated.')
    lock = json.loads((ROOT / 'tools/install-tools.lock.json').read_text())
    if names is not None:
        if not set(names) <= set(lock):
            raise ValueError('Requested tool is not pinned in install-tools.lock.json')
        lock = {name: lock[name] for name in names}
    cache.mkdir(parents=True, exist_ok=True)
    binaries = {}
    for name, entry in lock.items():
        target = cache / (name + '-' + entry['version'])
        if not target.exists() or digest(target.read_bytes()) != entry['binarySha256']:
            print('Downloading verified ' + name + ' ' + entry['version'], file=sys.stderr, flush=True)
            with urllib.request.urlopen(entry['url'], timeout=120) as response:
                data = response.read()
            if digest(data) != entry['sha256']:
                raise ValueError('Download integrity check failed: ' + name)
            if entry.get('member'):
                with tempfile.TemporaryFile() as archive:
                    archive.write(data)
                    archive.seek(0)
                    with tarfile.open(fileobj=archive, mode='r:gz') as tar:
                        data = tar.extractfile(entry['member']).read()
            if digest(data) != entry['binarySha256']:
                raise ValueError('Binary integrity check failed: ' + name)
            with tempfile.NamedTemporaryFile(dir=cache, delete=False) as tmp:
                tmp.write(data)
                temporary = Path(tmp.name)
            temporary.chmod(0o755)
            temporary.replace(target)
        binaries[name] = str(target)
    return binaries


def image_lock(path):
    lock = json.loads(path.read_text())
    if not isinstance(lock, dict) or set(lock) != {'image', 'components', 'migrator'}:
        raise ValueError('Image lock requires image, components and migrator')
    if not isinstance(lock['image'], dict) or set(lock['image']) - {'repository', 'tag'}:
        raise ValueError('Image lock cannot override installation configuration')
    if 'tag' in lock['image'] and not re.fullmatch(r'[a-f0-9]{40}', lock['image']['tag']):
        raise ValueError('Image lock tag must record a full source commit SHA')
    if lock.get('image', {}).get('repository') != 'quay.io/os-santiago/ai-sdlc':
        raise ValueError('Unexpected image repository in lock')
    if set(lock.get('components', {})) != set(COMPONENTS):
        raise ValueError('The image lock must contain exactly the declared runtime components')
    for name in COMPONENTS:
        if not isinstance(lock['components'][name], dict) or set(lock['components'][name]) != {'digest'}:
            raise ValueError('Component lock accepts only a digest: ' + name)
        if not re.fullmatch(r'sha256:[a-f0-9]{64}', lock['components'][name].get('digest', '')):
            raise ValueError('Missing published image digest: ' + name)
    if not isinstance(lock['migrator'], dict) or set(lock['migrator']) != {'digest'} or not re.fullmatch(r'sha256:[a-f0-9]{64}', lock['migrator']['digest']):
        raise ValueError('Missing immutable migrator image digest')
    return lock


def check_ownership(marker, cluster, provider, cluster_uid):
    expected = {'cluster': cluster, 'provider': provider, 'clusterUID': cluster_uid}
    if not cluster_uid or not marker.exists() or json.loads(marker.read_text()) != expected:
        raise ValueError('Cluster identity differs from its ownership record; refusing to adopt or modify it.')


def read_resource(kubectl, kind, name):
    result = run(kubectl + ['get', kind, name, '-n', NAMESPACE,
                            '--ignore-not-found', '-o', 'json'], capture_output=True)
    return json.loads(result.stdout) if result.stdout.strip() else None


def owned_secret(kubectl, name, cluster_uid):
    resource = read_resource(kubectl, 'secret', name)
    if resource is None:
        return None
    if (resource.get('type') != 'Opaque'
            or resource.get('metadata', {}).get('annotations', {}).get('ai-sdlc.io/cluster-uid') != cluster_uid):
        raise ValueError('Refusing to adopt a Secret without matching installation ownership: ' + name)
    return {key: base64.b64decode(value, validate=True).decode('utf-8')
            for key, value in resource.get('data', {}).items()}


def create_owned_secret(kubectl, name, values, cluster_uid):
    resource = {'apiVersion': 'v1', 'kind': 'Secret', 'metadata': {
        'name': name, 'namespace': NAMESPACE,
        'labels': {'app.kubernetes.io/part-of': 'ai-sdlc'},
        'annotations': {'ai-sdlc.io/cluster-uid': cluster_uid}},
        'type': 'Opaque', 'stringData': values}
    run(kubectl + ['create', '-f', '-'], input=json.dumps(resource), stdout=subprocess.DEVNULL)



def extend_owned_role_secret(kubectl, cluster_uid, previous, values):
    """Append the reviewed role using Kubernetes UID/resourceVersion CAS."""
    resource = read_resource(kubectl, 'secret', 'ai-sdlc-database-roles')
    meta = (resource or {}).get('metadata', {})
    if (resource is None or resource.get('type') != 'Opaque'
            or meta.get('annotations', {}).get('ai-sdlc.io/cluster-uid') != cluster_uid
            or not meta.get('uid') or not meta.get('resourceVersion')):
        raise ValueError('Migrator credential ownership or version unavailable')
    data = {key: base64.b64decode(value, validate=True).decode('utf-8')
            for key, value in resource.get('data', {}).items()}
    if data != previous:
        raise ValueError('Migrator credentials changed during additive upgrade')
    resource['data'] = {key: base64.b64encode(value.encode()).decode() for key, value in values.items()}
    # Replace, never apply: stale versions fail without overwriting a new owner.
    run(kubectl + ['replace', '-f', '-'], input=json.dumps(resource),
        stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)


def component_uri(role, password):
    if role not in ALL_ROLES or not re.fullmatch(r'[A-Za-z0-9_-]{32,128}', password):
        raise ValueError('Invalid component database credential')
    return ('postgresql://aisdlc_' + role.replace('-', '_') + ':' + password
            + '@ai-sdlc-postgres:5432/ai_sdlc?sslmode=disable')


def console_uri(password):
    if not re.fullmatch(r'[A-Za-z0-9_-]{32,128}', password):
        raise ValueError('Invalid flow console database credential')
    return 'postgresql://aisdlc_flow_console:' + password + '@ai-sdlc-postgres:5432/ai_sdlc?sslmode=disable'


def delivery_uri(password):
    if not re.fullmatch(r'[A-Za-z0-9_-]{32,128}', password):
        raise ValueError('Invalid delivery controller database credential')
    return 'postgresql://aisdlc_delivery_controller:' + password + '@ai-sdlc-postgres:5432/ai_sdlc?sslmode=disable'


def valid_production_url(value):
    """The chart's console.productionUrl grammar (values.schema.json, the
    same pattern as flowconsole.ProductionURLPattern), read from the chart
    so the installer never admits a URL the chart or the console refuses."""
    schema = json.loads((ROOT / 'runtime/k8s/deploy/helm/ai-sdlc-k8s-runtime/values.schema.json').read_text())
    rule = schema['properties']['console']['properties']['productionUrl']
    # The pattern admits ASCII only, so after it characters are bytes.
    return value != '' and re.fullmatch(rule['pattern'], value) is not None and len(value) <= rule['maxLength']


def console_options(args, delivery, production_url=None):
    """Flow console values beyond enabling it: the progress bars count the
    outer loop exactly when the delivery station runs, and the production
    link is shown only when given or derived (production_url). Without
    either the values, and so the render, are unchanged."""
    options = {}
    if delivery:
        options['outerLoop'] = True
    url = args.production_url if args.production_url is not None else production_url
    if url is not None:
        options['productionUrl'] = url
    return options


# The plan reads no cluster: a derived production URL renders with this
# placeholder (TEST-NET-1) and reports the address as unknown.
PRODUCTION_ADDRESS_PLACEHOLDER = '192.0.2.1'


def production_url_source(target_platform, project_manifest):
    """Where a derived production URL comes from, when --delivery and
    --flow-console are set without --production-url: (source, None) with the
    first delivery module that declares a NodePort, reached on the kind
    control-plane node's address; or (None, reason) when nothing can be
    derived, and the console then shows no production link, as before. An
    invalid nodePort is refused; an explicit --production-url always takes
    precedence."""
    source = project_install.delivery_node_port(project_manifest)
    if source is None:
        return None, 'production-url-no-node-port'
    if target_platform != 'kind':
        return None, 'production-url-not-kind'
    return source, None


PRODUCTION_URL_REASONS = {
    'production-url-no-node-port': 'no project manifest delivery.modules[] entry declares a nodePort',
    'production-url-not-kind': 'only a kind cluster exposes production on its node address',
}


def production_url_warning(reason):
    return ('Warning: no production link (' + reason + '): ' + PRODUCTION_URL_REASONS[reason]
            + '; declare the production Service NodePort as delivery.modules[].nodePort or pass --production-url')


def derived_production_url(address, source):
    """http://<address>:<nodePort>/, admitted only by the chart's grammar."""
    url = 'http://' + address + ':' + str(source['nodePort']) + '/'
    if not valid_production_url(url):
        raise ValueError('Cannot derive --production-url (production-url-no-node-address): the control-plane '
                         'address is not usable in a URL; pass --production-url explicitly')
    return url


def control_plane_address(kubectl, cluster, runner=None):
    """The InternalIP of the kind control-plane node (read-only), as an IPv4
    address; kind sets it to the node container's address on its network,
    which the host reaches. Refused when it cannot be read. runner defaults
    to run (the doctor passes its read-only runner)."""
    result = (runner or run)(kubectl + ['get', 'node', cluster + '-control-plane', '--ignore-not-found', '-o',
                                        'jsonpath={.status.addresses[?(@.type=="InternalIP")].address}'],
                             capture_output=True, check=False)
    addresses = (result.stdout or '').split() if result.returncode == 0 else []
    for address in addresses:
        try:
            if isinstance(ipaddress.ip_address(address), ipaddress.IPv4Address):
                return address
        except ValueError:
            continue
    raise ValueError('Cannot derive --production-url (production-url-no-node-address): no IPv4 InternalIP on node '
                     + cluster + '-control-plane; pass --production-url explicitly')


def delivery_images(path, lock, data=None):
    """Read the reviewed delivery controller image pin written by
    install_images.py --include-delivery, from the same signed main run as
    the installation's image lock. data, when given, are the pin's bytes
    already read (the delivery gate hashes the same bytes)."""
    try:
        document = json.loads(data if data is not None else Path(path).read_text())
    except (OSError, ValueError):
        raise ValueError('Delivery needs delivery-images.json beside the image lock (tools/install_images.py --include-delivery) or --delivery-images') from None
    if (not isinstance(document, dict) or set(document) != {'version', 'revision', 'digest'}
            or document['version'] != 'ai-sdlc.delivery-images/v1'
            or not isinstance(document['digest'], str) or not re.fullmatch(r'sha256:[0-9a-f]{64}', document['digest'])):
        raise ValueError('Invalid delivery controller image pin')
    if document['revision'] != lock.get('image', {}).get('tag'):
        raise ValueError('Delivery controller image pin is from a different publication than the image lock')
    return document['digest']


def remove_delivery_credential(kubectl, cluster_uid, installer=None):
    """After the migrator ran without the delivery-controller entry (role set
    to NOLOGIN, privileges revoked), delete the controller's URL Secret."""
    api = installer or SimpleNamespace(read_resource=read_resource, run=run)
    resource = api.read_resource(kubectl, 'secret', DELIVERY_SECRET)
    if resource is None or resource.get('metadata', {}).get('annotations', {}).get('ai-sdlc.io/cluster-uid') != cluster_uid:
        return False
    api.run(kubectl + ['delete', 'secret', DELIVERY_SECRET, '-n', NAMESPACE, '--wait=true'], stdout=subprocess.DEVNULL)
    return True


def production_namespace(name):
    """The production Namespace exactly as the production role declares it."""
    return {'apiVersion': 'v1', 'kind': 'Namespace',
            'metadata': {'name': name, 'labels': dict(PRODUCTION_NAMESPACE_LABELS)}}


NETWORK_PROBE_NAMESPACE = 'ai-sdlc-netcheck'


def prepared_probe_namespace(kubectl, cluster_uid, runner=None):
    """NETWORK_PROBE_NAMESPACE when it exists and this installation owns it:
    ./install.sh openshift up prepares it for its installer service account,
    which may not create namespaces (#1205). Otherwise None: the probe
    creates a namespace of its own, as before."""
    result = (runner or run)(kubectl + ['get', 'namespace', NETWORK_PROBE_NAMESPACE, '--ignore-not-found', '-o', 'json'],
                             capture_output=True, check=False)
    if result.returncode != 0 or not (result.stdout or '').strip():
        return None
    annotations = (json.loads(result.stdout).get('metadata') or {}).get('annotations') or {}
    return NETWORK_PROBE_NAMESPACE if annotations.get('ai-sdlc.io/cluster-uid') == cluster_uid else None


def ensure_production_namespace(kubectl, name, installer=None):
    """Server-side apply the delivery namespace before the chart renders the
    controller's Role and RoleBinding there (issue #946). Idempotent, under
    the production role's field manager so both co-own the same fields; the
    Namespace is never Helm-owned and the installer never deletes it, so an
    install without --delivery or an uninstall leaves production in place."""
    api = installer or SimpleNamespace(run=run)
    api.run(kubectl + ['apply', '--server-side', '--field-manager', PRODUCTION_FIELD_MANAGER, '-f', '-'],
            input=json.dumps(production_namespace(name)), stdout=subprocess.DEVNULL)


def console_images(path, lock):
    """Read the reviewed console image pin written by install_images.py
    --include-console. It must come from the same signed main run (revision)
    as the installation's image lock."""
    try:
        document = json.loads(Path(path).read_text())
    except (OSError, ValueError):
        raise ValueError('Flow console needs console-images.json beside the image lock (tools/install_images.py --include-console) or --console-images') from None
    if (not isinstance(document, dict) or set(document) != {'version', 'revision', 'digest'}
            or document['version'] != 'ai-sdlc.console-images/v1'
            or not isinstance(document['digest'], str) or not re.fullmatch(r'sha256:[0-9a-f]{64}', document['digest'])):
        raise ValueError('Invalid flow console image pin')
    if document['revision'] != lock.get('image', {}).get('tag'):
        raise ValueError('Flow console image pin is from a different publication than the image lock')
    return document['digest']


def remove_console_credential(kubectl, cluster_uid, installer=None):
    """After the migrator ran without the flow-console entry (role set to
    NOLOGIN, privileges revoked), delete the console's URL Secret."""
    api = installer or SimpleNamespace(read_resource=read_resource, run=run)
    resource = api.read_resource(kubectl, 'secret', CONSOLE_SECRET)
    # Delete only this installation's own Secret; leave any other untouched.
    if resource is None or resource.get('metadata', {}).get('annotations', {}).get('ai-sdlc.io/cluster-uid') != cluster_uid:
        return False
    api.run(kubectl + ['delete', 'secret', CONSOLE_SECRET, '-n', NAMESPACE, '--wait=true'], stdout=subprocess.DEVNULL)
    return True


def identity_material(provider, image, repository, environment):
    # Disable the container log driver: private bootstrap stdout must exist only
    # in this captured pipe, never the host journal or container log files.
    result = install_container_run.run(run, [provider, 'run', '--rm', '--network=none', '--log-driver=none',
                                             image, 'bootstrap-identities', '--repository', repository,
                                             '--environment', environment], capture_output=True)
    if len(result.stdout) > 128 * 1024:
        raise ValueError('Identity bootstrap exceeded its output bound')
    return json.loads(result.stdout)


def configure_identities(kubectl, provider, lock, cluster_uid, repository, environment, freeze=None, candidate=False, verification=False, publication=False, merge=False, require_build=False, build=False, installer=None, review=False, project_manifest=None, flow_console=False, external_review=False, delivery_namespace=None, rotation=None):
    """The authority policy and component identities of the installation.

    rotation (install_repository_rotate.Rotation, only under `repository
    rotate`'s --rotation-intent): the one scope change an audited rotation
    makes is accepted, the policy's repository from the intent's source to
    its target and the project binding from the source's digest to the
    intent's filled target manifest. Identities and keys are kept as for any
    existing installation, and an environment change is refused."""
    api = installer or SimpleNamespace(owned_secret=owned_secret, read_resource=read_resource,
        create_owned_secret=create_owned_secret, run=run)
    if build and (not merge or repository != 'os-santiago/saferus' or environment != 'ai-sdlc-production'):
        raise ValueError('Build requires reviewed Saferus merge and test production')
    review = review or publication
    if review and not verification:
        raise ValueError("Independent review requires verification")
    require_build = require_build or build
    if merge and not publication:
        raise ValueError('Merge requires verified publication')
    if publication and (not candidate or not verification or not project_install.reviewed(repository, project_manifest)):
        raise ValueError('Invalid publication authority scope')
    image = lock['image']['repository'] + '@' + lock['migrator']['digest']
    material = identity_material(provider, image, repository, environment)
    supplied_roles = set(material.get('identities', {}))
    if supplied_roles not in (set(ROLES), set(ALL_ROLES)) or (require_build and supplied_roles != set(ALL_ROLES)):
        raise ValueError('Pinned migrator image does not support the required component identity set')
    roles = ALL_ROLES if supplied_roles == set(ALL_ROLES) else ROLES
    reviewed_grants = material['policy']['grants']
    if merge and not any(g.get('operation') == 'merge-publication' for g in reviewed_grants):
        raise ValueError('Pinned migrator image does not support the merge capability')
    if external_review and not (merge and publication and review and verification):
        raise ValueError('External review repair requires verification, independent review, publication and merge')
    if external_review and not any(g.get('operation') == 'repair-external-review' for g in reviewed_grants):
        raise ValueError('Pinned migrator image does not support external review repair')
    pending, passwords = [], {}
    password_upgrade = None
    preserved_inner_policy = None
    for role in roles:
        name = 'ai-sdlc-identity-' + role
        current = api.owned_secret(kubectl, name, cluster_uid)
        if current is not None:
            if set(current) != {'identity.json', 'public-key.json'}:
                raise ValueError('Unexpected identity Secret shape: ' + name)
            identity = json.loads(current['identity.json'])
            public_key = json.loads(current['public-key.json'])
            if (not isinstance(identity, dict) or set(identity) != {'keyId', 'role', 'privateKey'}
                    or not all(isinstance(value, str) and value for value in identity.values())
                    or not isinstance(public_key, dict) or set(public_key) != {'role', 'value'}
                    or identity.get('role') != role or public_key.get('role') != role):
                raise ValueError('Identity Secret belongs to a different component: ' + name)
            material['identities'][role] = identity
            # The generated temporary key is never persisted when a key exists.
            material['policy']['keys'].pop(role + '-1', None)
            material['policy']['keys'][identity['keyId']] = public_key
        else:
            identity = material['identities'][role]
            pending.append((name, {'identity.json': json.dumps(identity, sort_keys=True),
                                   'public-key.json': json.dumps(material['policy']['keys'][identity['keyId']], sort_keys=True)}))
        name = 'ai-sdlc-database-' + role
        current = api.owned_secret(kubectl, name, cluster_uid)
        if current is not None:
            if set(current) != {'uri', 'password'} or current['uri'] != component_uri(role, current['password']):
                raise ValueError('Inconsistent component database Secret: ' + name)
            password = current['password']
        else:
            password = secrets.token_urlsafe(48)
            pending.append((name, {'password': password, 'uri': component_uri(role, password)}))
        passwords[role] = password
    # The flow console's password: same generator, same custody (its own
    # URL Secret plus the same passwords.json entry). Without the option the
    # entry is dropped, and the migrator disables the observer role.
    if flow_console:
        # Only consulted with the option: a foreign Secret of that name never
        # blocks an installation without the console.
        current = api.owned_secret(kubectl, CONSOLE_SECRET, cluster_uid)
        if current is not None:
            if set(current) != {'uri', 'password'} or current['uri'] != console_uri(current['password']):
                raise ValueError('Inconsistent flow console database Secret')
            password = current['password']
        else:
            password = secrets.token_urlsafe(48)
            pending.append((CONSOLE_SECRET, {'password': password, 'uri': console_uri(password)}))
        passwords[CONSOLE_ROLE] = password
    # The delivery controller's password, with the same custody.
    if delivery_namespace is not None:
        current = api.owned_secret(kubectl, DELIVERY_SECRET, cluster_uid)
        if current is not None:
            if set(current) != {'uri', 'password'} or current['uri'] != delivery_uri(current['password']):
                raise ValueError('Inconsistent delivery controller database Secret')
            password = current['password']
        else:
            password = secrets.token_urlsafe(48)
            pending.append((DELIVERY_SECRET, {'password': password, 'uri': delivery_uri(password)}))
        passwords[DELIVERY_ROLE] = password
    if len(set(passwords.values())) != len(passwords):
        raise ValueError('Component database credentials must be distinct')
    current_policy = api.read_resource(kubectl, 'configmap', 'ai-sdlc-authority')
    # The in-cluster unbound gate again (#1757 S5), on the read the
    # identities are configured from: only a connect serves from unbound.
    import install_repository_rotate
    install_repository_rotate.refuse_unbound_cluster(current_policy, rotation)
    # A rotation configures delivery for a non-home target only under the
    # allowlist delivery grant its plan kept (#1757 S3).
    if rotation is not None and not rotation.allows_delivery(delivery_namespace):
        raise ValueError('The rotation\'s plan keeps no delivery grant for ' + repository + '; delivery never crosses '
                         'repositories without one')
    if current_policy is not None:
        if current_policy.get('metadata', {}).get('annotations', {}).get('ai-sdlc.io/cluster-uid') != cluster_uid:
            raise ValueError('Authority policy ownership does not match this installation')
        policy = json.loads(current_policy.get('data', {}).get('policy.json', '{}'))
        if policy.get('repository') != repository or policy.get('environment') != environment:
            if rotation is None or not rotation.allows_scope(policy, repository, environment):
                raise ValueError('Existing authority scope differs; use its reviewed repository and environment')
            if not rotation.allows_project(policy, project_manifest):
                raise ValueError('The rotation\'s project manifest is not the one its intent names')
            # The intent names this exact change; the rest of the policy
            # (keys, grants, environment) stays as installed.
            policy['repository'] = repository
            policy.pop('projectSHA256', None)
        preserved_inner_policy = json.loads(json.dumps(policy))
        for identity in material['identities'].values():
            key_id = identity['keyId']
            # The new role is additive. Existing identities are never rotated.
            if identity['role'] == 'build-controller' and key_id not in policy.get('keys', {}):
                if any(key.get('role') == 'build-controller' for key in policy.get('keys', {}).values()):
                    raise ValueError('Conflicting build-controller authority identity')
                policy['keys'][key_id] = material['policy']['keys'][key_id]
            if policy.get('keys', {}).get(key_id) != material['policy']['keys'][key_id]:
                raise ValueError('Existing authority policy and component identity differ; restore or rotate through reviewed configuration')
        material['policy'] = policy
    # The delivery station acts only in the environment the authority policy
    # is bound to: an existing installation keeps its reviewed environment.
    if delivery_namespace is not None and material['policy'].get('environment') != delivery_namespace:
        raise ValueError('The project manifest delivery.namespace must equal the authority policy environment')
    if freeze is not None:
        if type(freeze) is not bool or material['policy'].get('autonomy') not in ('shadow', 'auto-pr', 'auto-merge-low'):
            raise ValueError('Unsupported installation authority ceiling')
        material['policy']['freeze'] = freeze
        material['policy']['autonomy'] = 'auto-merge-low' if merge else ('auto-pr' if candidate else 'shadow')
        # Candidate mode grants only issue ingress and isolated execution.
        # Candidate authority is restricted to intake, planning and execution.
        if candidate:
            material['policy']['grants'] = [g for g in reviewed_grants
                if g['operation'] in ('admit-issue', 'plan-admission', 'execute-work') or (verification and g['operation'] == 'verify-artifact') or (review and g['operation'] in ('repair-candidate', 'stop-rejected-work')) or (publication and g['operation'] == 'publish-candidate') or (merge and g['operation'] == 'merge-publication') or (external_review and g['operation'] == 'repair-external-review')]
    current_passwords = api.owned_secret(kubectl, 'ai-sdlc-database-roles', cluster_uid)
    if current_passwords is not None:
        if set(current_passwords) != {'passwords.json'}:
            raise ValueError('Migrator credentials differ from the component database Secrets')
        previous = json.loads(current_passwords['passwords.json'])
        if previous != passwords:
            # The console entry may be added or dropped; when kept, it must
            # still match the console's own Secret.
            console_before = previous.get(CONSOLE_ROLE)
            if console_before is not None and CONSOLE_ROLE in passwords and console_before != passwords[CONSOLE_ROLE]:
                raise ValueError('Migrator credentials differ from the flow console database Secret')
            delivery_before = previous.get(DELIVERY_ROLE)
            if delivery_before is not None and DELIVERY_ROLE in passwords and delivery_before != passwords[DELIVERY_ROLE]:
                raise ValueError('Migrator credentials differ from the delivery controller database Secret')
            optional = (CONSOLE_ROLE, DELIVERY_ROLE)
            before = {role: value for role, value in previous.items() if role not in optional}
            after = {role: value for role, value in passwords.items() if role not in optional}
            if before != after and (set(before) != set(roles) - {'build-controller'}
                    or any(before[role] != after[role] for role in before)):
                raise ValueError('Migrator credentials differ from the component database Secrets')
            password_upgrade = (current_passwords, {'passwords.json': json.dumps(passwords, sort_keys=True)})
    else:
        pending.append(('ai-sdlc-database-roles', {'passwords.json': json.dumps(passwords, sort_keys=True)}))
    project_values = None
    if project_manifest is not None:
        # The pinned migrator compiles the manifest; the policy binds its digest.
        compiled = project_install.compile_installation(api.run, provider, image, material['policy'], project_manifest)
        project_values = project_install.bind(material['policy'], compiled)
    elif material['policy'].get('projectSHA256'):
        raise ValueError('Installed authority binds a project manifest; supply it with --project-manifest')
    # Validate all key pairs and policy before creating any of this bootstrap's
    # resources. Neither subprocess output nor private input is printed.
    install_container_run.run(api.run, [provider, 'run', '--rm', '-i', '--network=none', '--log-driver=none', image,
                                        'validate-bootstrap'], input=json.dumps(material), capture_output=True)
    outer_policy = None
    if build:
        outer_policy = dict(material['policy'], autonomy='auto-deploy',
                            keys={key_id: key for key_id, key in material['policy']['keys'].items()
                                  if key['role'] in ('release-manager', 'build-controller', 'verifier', 'deployer', 'relay', 'orchestrator')},
                            grants=[grant for grant in reviewed_grants if grant['operation'] in
                                    ('build-merged', 'verify-built', 'promote-artifact', 'deploy-release', 'record-deployment', 'record-production')])
    # Bootstrap validation uses all public keys only in this private input.
    # The build identity is not added to the inner policy or its revision.
    for key_id, key in list(material['policy']['keys'].items()):
        if key.get('role') == 'build-controller':
            if preserved_inner_policy is not None and key_id in preserved_inner_policy.get('keys', {}):
                raise ValueError('Build identity must not belong to the inner policy')
            del material['policy']['keys'][key_id]
    if installer is not None and (pending or password_upgrade is not None):
        raise ValueError('Prepared configuration requires its original complete identities and database credentials')
    for name, values in pending:
        api.create_owned_secret(kubectl, name, values, cluster_uid)
    if password_upgrade is not None:
        extend_owned_role_secret(kubectl, cluster_uid, *password_upgrade)
    result = {'authority': {'policyJSON': json.dumps(material['policy'], sort_keys=True),
                            'installationUID': cluster_uid}}
    if outer_policy is not None:
        result['build'] = {'outerPolicyJSON': json.dumps(outer_policy, sort_keys=True)}
    if project_values is not None:
        result['project'] = project_values
    return result


def configure_github_client(kubectl, cluster_uid, repository, refresh=False, installer=None):
    secrets_api = installer or SimpleNamespace(owned_secret=owned_secret, read_resource=read_resource,
                                  create_owned_secret=create_owned_secret, run=run)
    return github_client.configure(secrets_api, kubectl, cluster_uid, repository, refresh)


def configure_publication_client(kubectl, cluster_uid, repository, auth, refresh=False, installer=None, project_manifest=None,
                                 external_review=False, admission_feedback=False):
    api = installer or SimpleNamespace(owned_secret=owned_secret, read_resource=read_resource,
        create_owned_secret=create_owned_secret, run=run)
    name = 'ai-sdlc-publication-client'
    if not project_install.reviewed(repository, project_manifest):
        raise ValueError('Publication supports only reviewed Homedir, Saferus or an installed project manifest')
    if api.owned_secret(kubectl, name, cluster_uid) is None and auth != 'gh-cli':
        raise ValueError('Publication needs an explicitly imported client via --github-auth gh-cli')
    # pull_requests write is verified only when external review repair is
    # enabled; otherwise the credential's checks are unchanged.
    # Issue comment write is verified only when admission feedback is enabled.
    github_client.configure(api, kubectl, cluster_uid, repository, refresh, name=name, pull_request_write=external_review,
                            issue_write=admission_feedback)
    resource = api.read_resource(kubectl, 'secret', name)
    revision = (resource or {}).get('metadata', {}).get('resourceVersion', '')
    if not re.fullmatch(r'[0-9]{1,64}', revision):
        raise ValueError('Invalid publication credential resource version')
    return revision


EXTERNAL_REVIEW_LOGIN = re.compile(r'[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})(?:\[bot\])?')


def external_review_policy(actors, resolve_not_applicable=None):
    """The enabled ai-sdlc.external-review/v1 policy with the conservative
    defaults (one round, five threads, 45 minutes) and the reviewed actors."""
    actors = list(actors or [])
    if not 1 <= len(actors) <= 8 or len(set(actors)) != len(actors) or not all(
            isinstance(a, str) and EXTERNAL_REVIEW_LOGIN.fullmatch(a) for a in actors):
        raise ValueError('External review repair requires 1 to 8 distinct reviewer logins (--external-review-actor)')
    return {'version': 'ai-sdlc.external-review/v1', 'enabled': True, 'actors': actors, 'maxThreads': 5,
            'maxRounds': 1, 'deadlineSeconds': 2700, 'resolveNotApplicable': bool(resolve_not_applicable)}


CI_FAILURE_REPAIR_DEADLINE_SECONDS = 2700


def ci_failure_repair_policy():
    """The enabled ai-sdlc.ci-failure-repair/v1 policy with the conservative
    deadline (45 minutes); a publication gets at most one round, which is
    not configurable (docs/operations/ci-failure-repair.md)."""
    return {'version': 'ai-sdlc.ci-failure-repair/v1', 'enabled': True,
            'deadlineSeconds': CI_FAILURE_REPAIR_DEADLINE_SECONDS}


def verify_publication_pull_request_write(kubectl, cluster_uid, repository, installer=None):
    """Verify the existing publication credential's pull_requests write for
    external review repair; never import or replace a credential."""
    api = installer or SimpleNamespace(owned_secret=owned_secret, read_resource=read_resource,
                                       create_owned_secret=create_owned_secret, run=run)
    if api.owned_secret(kubectl, 'ai-sdlc-publication-client', cluster_uid) is None:
        raise ValueError('External review repair needs the publication credential; install publication first')
    return github_client.configure(api, kubectl, cluster_uid, repository, name='ai-sdlc-publication-client',
                                   pull_request_write=True)['pullRequestWriteVerified']


def shadow_intake_config(kubectl, cluster_uid, repository, installer=None):
    api = installer or SimpleNamespace(owned_secret=owned_secret)
    current = api.owned_secret(kubectl, 'ai-sdlc-github-client', cluster_uid)
    if current is None:
        raise ValueError('Shadow intake requires an explicitly imported GitHub client; run credentials --github-auth gh-cli first')
    # Revalidate the existing credential without falling back to ambient gh.
    configure_github_client(kubectl, cluster_uid, repository, installer=installer)
    if api.owned_secret(kubectl, 'ai-sdlc-github-client', cluster_uid) != current:
        raise ValueError('GitHub client changed while deriving intake authorization; retry installation')
    credential = json.loads(current['credential.json'])
    return {'configJSON': intake_config_json(repository, credential['actorID'])}


def intake_config_json(repository, actor_id):
    """The intake configuration of repository: the reviewed intake policy
    with the repository and the GitHub client's account as its authorized
    actor. Deterministic for the same inputs (a repository restore predicts
    it, #1644)."""
    policy = json.loads((LOCAL / 'intake-policy.json').read_text())
    if (set(policy) != {'version', 'baseBranch', 'triggerLabel', 'authorizedActorSource', 'pollSeconds', 'maxPages'}
            or policy.pop('authorizedActorSource') != 'github-client'):
        raise ValueError('Unsupported intake actor source')
    policy.update(repository=repository, authorizedActorIDs=[actor_id])
    return json.dumps(policy, sort_keys=True)


# What each front-door command does to one installation's cluster and local
# state, for the repository rotation gate (#1643). WRITES: refused while a
# rotation is interrupted, and run under the rotation lock (a rotation and
# such a command never overlap). DELEGATES: changes an installation only
# through WRITES commands (in-process or a child ./install.sh), which carry
# the gate, or check the interrupted rotation themselves: quickstart runs
# install local; eval refuses an interrupted rotation before every phase and
# its cluster role before it deletes a cluster (its install phase runs
# install local); openshift checks it before and inside its session lock
# and runs install local as a child; repository is the rotation. READS: no
# change to an installation's cluster or state (local files, the host,
# GitHub or read-only cluster access only). A test
# keeps this table complete over every dispatched and argparse command.
WRITES, DELEGATES, READS = 'writes', 'delegates', 'reads'
ARGPARSE_COMMANDS = ('plan', 'local', 'status', 'tools', 'host', 'credentials', 'sandbox', 'supply-chain',
                     'build-foundation', 'release-target', 'registry-node', 'initial-runtime', 'doctor')
# The argparse commands _main does not dispatch earlier: their cluster is
# known once the configuration is resolved.
PARSED_COMMANDS = ('plan', 'local', 'status', 'tools', 'host', 'credentials', 'sandbox')
COMMAND_EFFECTS = {
    'runtime-upgrade': WRITES, 'upgrade-plan': READS, 'initial-runtime': WRITES, 'release-target': WRITES,
    'prepare': WRITES, 'build-foundation': WRITES, 'registry-node': WRITES, 'supply-chain': WRITES,
    'quickstart': DELEGATES, 'console': READS, 'uninstall': WRITES, 'openshift': DELEGATES, 'doctor': READS,
    'model-upstream': READS, 'init-manifest': READS, 'sample-target': READS, 'first-issue': READS,
    'repository': DELEGATES, 'eval': DELEGATES,
    'plan': READS, 'local': WRITES, 'status': READS, 'tools': READS, 'host': READS, 'credentials': WRITES,
    'sandbox': WRITES,
}

# The WRITES commands that still run while the installation is unbound
# (#1757 S5, install_repository_rotate.refuse_unbound): they never serve a
# repository again. Every other WRITES command is refused while unbound, and
# every READS command runs; openshift down and bridge-sync are the openshift
# front door's, runtime-upgrade status its read-only subcommands.
UNBOUND_SAFE = frozenset({'uninstall', 'openshift down', 'openshift bridge-sync', 'runtime-upgrade status'})


def _main(argv, stack):
    selected = sys.argv[1:] if argv is None else argv
    if selected and COMMAND_EFFECTS.get(selected[0]) == WRITES and selected[0] not in PARSED_COMMANDS:
        # The commands with their own front door name their cluster with a
        # required --cluster; the argparse ones are gated once their
        # configuration is resolved (local_gate below).
        import install_repository_rotate
        install_repository_rotate.front_gate(selected[1:], stack, selected[0])
    if selected and selected[0] == 'runtime-upgrade':
        import runtime_upgrade_pause
        return runtime_upgrade_pause.main(selected[1:])
    if selected and selected[0] == 'upgrade-plan':
        import install_upgrade
        return install_upgrade.main(selected[1:])
    if selected and selected[0] == 'initial-runtime':
        import initial_activation
        return initial_activation.main(selected[1:])
    if selected and selected[0] == 'release-target':
        import release_target_install
        return release_target_install.main(selected[1:])
    if selected and selected[0] == 'prepare':
        import bootstrap_prepare
        return bootstrap_prepare.main(selected[1:])
    if selected and selected[0] == 'build-foundation':
        import build_foundation_install
        return build_foundation_install.main(selected[1:])
    if selected and selected[0] == 'registry-node':
        import registry_node_install
        return registry_node_install.main(selected[1:])
    if selected and selected[0] == 'supply-chain':
        import supply_chain_install
        return supply_chain_install.main(selected[1:])
    if selected and selected[0] == 'quickstart':
        # The guided first install (docs/quickstart.md): prerequisites,
        # reviewed configuration, plan, local, doctor, next steps.
        import install_quickstart
        return install_quickstart.main(selected[1:])
    if selected and selected[0] == 'console':
        # Port-forward the flow console of one installation (docs/quickstart.md#console).
        import install_console
        return install_console.main(selected[1:])
    if selected and selected[0] == 'uninstall':
        # Delete one installer-owned kind cluster and its local state;
        # a dry run unless --yes (docs/quickstart.md#uninstall).
        import install_uninstall
        return install_uninstall.main(selected[1:])
    if selected and selected[0] == 'openshift':
        # The OpenShift beta in one command: up, down, status, bridge-sync --config FILE
        # (docs/operations/openshift.md#quick-start-one-command).
        import openshift_up
        return openshift_up.main(selected[1:])
    if selected and selected[0] == 'doctor':
        # Read-only diagnosis of an existing installation (docs/operations/doctor.md).
        import install_doctor
        return install_doctor.main(selected[1:])
    if selected and selected[0] == 'model-upstream':
        # Model upstream presets: document and credential file (epic #1113 Q4).
        import install_model_presets
        return install_model_presets.main(selected[1:])
    if selected and selected[0] == 'init-manifest':
        # Proposed project manifest from a checkout (epic #1113 Q5).
        import install_init_manifest
        return install_init_manifest.main(selected[1:])
    if selected and selected[0] in ('sample-target', 'first-issue'):
        # A known-good first target and a first issue; dry runs unless --yes
        # (docs/sample-target.md, epic #1113 Q7).
        import install_sample_target
        entry = install_sample_target.main_sample if selected[0] == 'sample-target' else install_sample_target.main_first_issue
        return entry(selected[1:])
    if selected and selected[0] == 'repository':
        # The audited sequential repository rotation (issue #1643):
        # repository rotate --config LOCAL.json --to OWNER/NAME ...
        import install_repository_rotate
        return install_repository_rotate.main(selected[1:])
    if selected and selected[0] == 'eval':
        # The evaluation kit: its front end is standard library, but the run
        # itself drives the local-evaluation Ansible playbooks.
        sys.path.insert(0, str(ROOT / 'tools' / 'evaluation'))
        import kit
        return kit.main(selected[1:])
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('command', choices=ARGPARSE_COMMANDS)
    parser.add_argument('--configure-host', action='store_true', help='Raise inotify limits to committed minima for this boot; requires root')
    parser.add_argument('--config', type=Path, help='Reviewed local installation JSON; credentials remain explicit CLI choices')
    parser.add_argument('--platform', choices=['kind', 'konflux', 'openshift'])
    parser.add_argument('--cluster')
    parser.add_argument('--kubeconfig', type=Path, help='Existing OpenShift cluster kubeconfig; --platform openshift only')
    parser.add_argument('--context', help='Context of --kubeconfig to install into; --platform openshift only')
    parser.add_argument('--provider', choices=['auto', 'docker', 'podman'])
    parser.add_argument('--images', type=Path)
    parser.add_argument('--build-bundle', type=Path, help='Reviewed public build profile, original slots and pinned controller image; Konflux only')
    parser.add_argument('--configure-prepared', action='store_true', help='Configure an empty prepared runtime while retaining both freezes and zero replicas')
    parser.add_argument('--provenance-trust', type=Path, help='Separately approved public provenance trust; prepared configuration only')
    parser.add_argument('--build-images', type=Path, help='Reviewed target controller image pins; prepared configuration only')
    parser.add_argument('--release-target', type=Path, help='Separately approved public Saferus target; prepared configuration only')
    parser.add_argument('--browser-profile', type=Path, help='Installed public browser scope bound to original node, namespace, CA, policies and immutable image')
    parser.add_argument('--release-images', type=Path, help='Reviewed pinned deployer publication; requires release target')
    parser.add_argument('--timeout', default='10m')
    parser.add_argument('--repository')
    parser.add_argument('--environment')
    parser.add_argument('--profile', choices=['maintenance', 'shadow', 'candidate', 'verification'])
    parser.add_argument('--merge', action='store_true', default=None, help='Enable low-risk reviewed-repository merge after authenticated required checks')
    parser.add_argument('--publication', action='store_true', default=None, help='Enable signed verified reviewed-repository PR publication; requires independent review')
    parser.add_argument('--independent-review', action='store_true', default=None, help='Enable isolated read-only review after behavior verification')
    parser.add_argument('--review-verdict-reask', action='store_true', default=None, help='Permit the review broker one bounded re-ask of a reviewer turn whose answer broke only the verdict format (docs/operations/review-model-guard.md); off by default; requires independent review')
    parser.add_argument('--review-repair', action='store_true', default=None, help='Permit one repair using the original remaining generation budget; requires independent review')
    parser.add_argument('--external-review-repair', action='store_true', default=None, help='Verify the publication credential for external review repair (reply to and resolve third-party review threads on published pull requests; docs/operations/external-review-repair.md); off by default; requires publication, merge and independent review')
    parser.add_argument('--ci-failure-repair', action='store_true', default=None, help='Decide a bounded CI-failure repair round when a required check fails on a published pull request, from the check run\'s structured evidence (annotations and output summary, never job logs; docs/operations/ci-failure-repair.md); off by default; requires publication, merge and independent review')
    parser.add_argument('--external-review-actor', action='append', help='Reviewer login whose review threads external review repair may address (for example coderabbitai); repeatable, 1-8; requires --external-review-repair')
    parser.add_argument('--external-review-resolve-not-applicable', action='store_true', default=None, help='Also resolve a listed reviewer\'s thread that external review repair answers as outdated (the forge reports the commented lines changed); every other thread, and every thread by a login not on --external-review-actor, is never resolved and stays for a person (default: resolve none)')
    parser.add_argument('--verification-repair', action='store_true', default=None, help='Derive one bounded repair generation from a "candidate-failed" verification refusal, from the refused candidate\'s failing test names and compiler error locations, or from a "no-test-change" or "no-failing-test" refusal, with fixed feedback to add tests, or from an "out-of-publication-scope" or "delta-too-large" refusal, with fixed feedback naming the manifest\'s publication scope, or from a "module-mismatch" refusal, with fixed feedback naming the module the issue declares, or from a "candidate-analysis" refusal, with the failed analysis commands and their locations in changed files, in its own window of at most 55 minutes with only the original remaining calls and bytes (docs/operations/verification-repair.md); off by default; requires --review-repair and the verification profile, and enables verification failure summaries; needs a project manifest whose verification has a JUnit report')
    parser.add_argument('--repair-budget', help='Repair budget of verification repair (docs/operations/verification-repair.md#repair-budgets): "per-kind" allows one verification repair and one review repair per issue (at most three attempts; a repair never follows a repair of the same kind), "shared" one repair of either kind; requires --verification-repair; default per-kind for a first installation, and an existing installation keeps its recorded budget')
    parser.add_argument('--admission-feedback', action='store_true', default=None, help='Post one fixed-template comment on an issue that admission did not start (for example missing acceptance criteria), once per issue revision, with the publication credential (docs/operations/admission-feedback.md); off by default; requires publication')
    parser.add_argument('--github-auth', choices=['none', 'gh-cli'], default='none')
    parser.add_argument('--refresh-github-credential', action='store_true')
    # Internal: the installer run of `repository rotate` (phases 4 and 5),
    # bound to the live intent file of this installation's state.
    parser.add_argument('--rotation-intent', help=argparse.SUPPRESS)
    parser.add_argument('--codex-auth-file', type=Path, help='Explicit local Codex authentication source for the candidate sidecar Secret; not required with --model-upstream')
    parser.add_argument('--refresh-model-credential', action='store_true', help='Replace the installed Codex authentication or model service credential with the given file')
    parser.add_argument('--model-upstream', type=Path, help='Reviewed OpenAI-compatible model service document: plain HTTP to a private address or HTTPS to a DNS name (see docs/operations/model-gateway-adapters.md)')
    parser.add_argument('--skip-model-probe', action='store_true', default=None, help='Do not probe the --model-upstream from this host before applying the chart (docs/operations/model-gateway-adapters.md#model-upstream-availability); for a host that cannot reach an upstream the cluster can, such as an air-gapped host; local then applies the chart even when the upstream does not answer')
    parser.add_argument('--bridge-config', type=Path, help='Local model service configuration (tools/local_model_service/README.md) that the installer may update: after the kind cluster exists and before the chart, the node addresses are added to its allowedClients (a regular file you own, serving the --model-upstream address and port; docs/quickstart.md#local-model-bridge); requires local with --model-upstream on kind')
    parser.add_argument('--model-upstream-ca-file', type=Path, help='PEM file of the CA certificates (basicConstraints CA:TRUE, no keys, at most 16 and 64 KiB) that issued an https:// --model-upstream certificate from a private CA; it becomes the only trust pool of the model gateways\' upstream connection and of the preflight probe, delivered as the ConfigMap ai-sdlc-model-upstream-ca (docs/operations/bring-your-own-model.md#private-ca-internal-endpoints); requires plan or local with --model-upstream')
    parser.add_argument('--model-credential-file', type=Path, help='File with the model service bearer token (one line); stored in the installer-owned Secret ai-sdlc-model-upstream-credential and sent only by the gateways; requires --model-upstream on a local candidate or verification installation')
    parser.add_argument('--runtime-class', help='Existing sandbox RuntimeClass for executor, reviewer and verification pods (for example kata); --platform openshift with the candidate or verification profile. kind installs and uses ai-sdlc-offline')
    parser.add_argument('--project-manifest', type=Path, help='Reviewed ai-sdlc.project/v1 manifest for a repository that is not a built-in reference')
    parser.add_argument('--delivery', action='store_true', default=None, help='Enable the delivery station for the project manifest\'s delivery section (build, release, deploy and production verification of merged changes; docs/operations/project-manifest-installation.md#delivery); off by default, and omitting it on a later install disables it; requires --project-manifest with a delivery section whose namespace equals --environment, --merge and --tekton-ci')
    parser.add_argument('--delivery-approval', action='store_true', default=None, help='Hold every delivery after its image is built and released, before the production patch, until an operator approves the run (delivery-controller approve-delivery, run in the controller pod; docs/operations/delivery-controller.md#approval-gate); a hold no approval answers is stopped safely after --delivery-approval-timeout-hours; requires --delivery; off by default, and omitting it on a later install disables it')
    parser.add_argument('--delivery-approval-timeout-hours', type=int, help='Hours a delivery waits for its approval before it is stopped safely without a patch (1 to 168, default 24); requires --delivery-approval')
    parser.add_argument('--delivery-registry', choices=delivery_registry.MODES, help='Registry the delivery station pushes release images to and production pulls them from (docs/operations/openshift.md#delivery-registry): zot, the in-cluster registry of the production role (default, unchanged); internal, the OpenShift integrated registry of the delivery namespace (requires --platform openshift); external, --delivery-registry-host with the operator\'s --delivery-registry-push-secret. the Tekton CI install applies the mode\'s push Task and egress, and local refuses internal before any change when the integrated registry redirects blob reads (spec.disableRedirect); requires --delivery')
    parser.add_argument('--delivery-registry-host', help='--delivery-registry external: the registry as host[:port][/path] (no scheme); images are <host>/<module>@sha256:<digest>')
    parser.add_argument('--delivery-registry-push-secret', help='--delivery-registry external: name of the kubernetes.io/dockerconfigjson Secret the operator created in ai-sdlc-ci for the push; the installer references the name only and never reads or creates the Secret')
    parser.add_argument('--delivery-registry-insecure', action='store_true', default=None, help='--delivery-registry external: reach the registry over plain HTTP or unverified TLS (TLS is verified otherwise)')
    parser.add_argument('--delivery-registry-egress-cidr', action='append', help='--delivery-registry external: IPv4 network the registry host resolves to (repeatable, at least one); the push Task and the controller reach the registry only there')
    parser.add_argument('--delivery-images', type=Path, help='Reviewed delivery-images.json from tools/install_images.py --include-delivery; default: beside the image lock')
    parser.add_argument('--flow-console', action='store_true', default=None, help='Enable the read-only flow console (docs/operations/flow-console.md); omitting it on a later install disables it')
    parser.add_argument('--production-url', help='Production address the flow console links from its per-flow view (absolute http or https URL, the chart\'s console.productionUrl grammar); requires --flow-console. With --delivery on kind and unset, derived as http://<control-plane address>:<nodePort>/ from the first project manifest delivery module that declares a nodePort')
    parser.add_argument('--dependency-proxy', help='Deploy the in-cluster dependency proxy for maven, npm or maven,npm (docs/operations/dependency-cache.md); omitting it on a later install removes it')
    parser.add_argument('--repository-manager', help='Deploy the in-cluster repository manager: nexus (Sonatype Nexus Repository Community Edition in ai-sdlc-dependencies, the single controlled egress to Maven Central; docs/operations/repository-manager.md); requires --repository-manager-accept-terms; omitting it on a later install removes it and its cache')
    parser.add_argument('--repository-manager-url', help='Use an existing Nexus or Artifactory Maven group instead of the in-cluster manager (https:// URL ending in /, for example https://nexus.example.com/repository/maven-public/); published to consumers in ai-sdlc-ci/ai-sdlc-maven-settings')
    parser.add_argument('--repository-manager-credential-file', type=Path, help='File with one username:password line for --repository-manager-url; stored in the installer-owned Secret ai-sdlc-repository-manager-credential in ai-sdlc-ci and never printed')
    parser.add_argument('--repository-manager-accept-terms', action='store_true', default=None, help='Accept, on the operator\'s behalf, the Sonatype Nexus Repository Community Edition EULA and acknowledge its mandatory usage telemetry; required by --repository-manager nexus')
    parser.add_argument('--verification-dependency-maintenance', action='store_true', default=None, help='Let a repository-tests candidate pass verification without a test that fails on the base code when it changes no test file, every other change upgrades a dependency to a strictly newer release with a sealed overlay, and the unchanged test suite passes on the base code and on the candidate; the decision carries the reason "dependency-maintenance", which the reviewer and the pull request body name (docs/architecture/generic-inner-loop.md#dependency-maintenance); installation policy, off by default, and omitting it on a later install disables it and invalidates maintenance passes not yet published or merged; requires the verification profile and --independent-review')
    parser.add_argument('--dependency-overlay', action='store_true', default=None, help='Let the verifier request the trusted resolution of a candidate\'s dependency overlay (the releases an accepted dependency version update needs, resolved through the repository manager and sealed read-only; docs/operations/dependency-cache.md#candidate-overlays); requires the verification profile, --project-manifest with verification.dependencies.overlayPath, --tekton-ci and a repository manager option; off by default, and omitting it on a later install disables it')
    parser.add_argument('--dependency-overlay-size', help='Size of each overlay claim (1Gi to 999Gi); default 2Gi')
    parser.add_argument('--dependency-overlay-wait', type=int, help='Seconds a verification waits for its sealed overlay (60-1800); default 1200')
    parser.add_argument('--dependency-cache-auto', action='store_true', default=None, help='Let the verifier fill and seal a missing base dependency cache deps-<key> automatically (the manifest\'s tekton.modules at the verification\'s base revision, through the repository manager; docs/operations/dependency-cache.md#automated-refresh-and-seal) and wait for it instead of stopping with dependencies-unavailable; requires the verification profile, --project-manifest with verification.dependencies and 1-8 tekton.modules, --tekton-ci and an in-cluster or egress-pinned repository manager; off by default, and omitting it on a later install disables it')
    parser.add_argument('--dependency-cache-auto-size', help='Size of each automated cache claim (1Gi to 999Gi); default 8Gi')
    parser.add_argument('--dependency-cache-auto-wait', type=int, help='Seconds a verification waits for its sealed cache (60-3600); default 1200')
    parser.add_argument('--dependency-cache-warm-seconds', type=int, help='After local completes, request the first automated fill of the base dependency cache (the run the verifier would request, for the manifest\'s base-branch head) and wait up to this many seconds (60-3600) for its seal, so the first verification finds it (docs/operations/dependency-cache.md#warm-at-install); requires --dependency-cache-auto; off by default (./install.sh openshift up enables it, install.dependencyCacheWarm). A slower fill keeps running in background and the install still succeeds')
    parser.add_argument('--dependency-cache-warm-ci-seconds', type=int, help='With --dependency-cache-warm-seconds: how long (0-3600, default 3600) to wait, after the seal, for the fill of the repository\'s Tekton CI cache that generator build_test runs read (#1192); runs still unrequested then are requested without waiting')
    parser.add_argument('--dependency-cache-warm-required', action='store_true', default=None, help='Fail the install (after recording it) when the warm fill has not sealed the cache within --dependency-cache-warm-seconds')
    parser.add_argument('--repository-manager-egress-cidr', action='append', help='IPv4 network the repository manager path may reach: with nexus, the upstream\'s public addresses on TCP 443; with --repository-manager-url, the external manager\'s addresses on its port (private networks allowed); repeatable, at most 32; default: any public address')
    parser.add_argument('--tekton-ci', action='store_true', default=None, help='Install the reviewed Maven CI catalog (docs/operations/tekton-ci.md): on kind with pinned upstream Tekton Pipelines; on --platform openshift into the OpenShift Pipelines operator\'s Tekton, which a read-only preflight checks first (docs/operations/openshift.md#tekton-ci-on-openshift)')
    parser.add_argument('--tekton-ci-node-selector', action='append', metavar='KEY=VALUE', help='--platform openshift with --tekton-ci: node label the CI run template may select (repeatable; default none)')
    parser.add_argument('--tekton-ci-pipelines-operator-user', help='--platform openshift with --tekton-ci: the OpenShift Pipelines operator service account user, as system:serviceaccount:NAMESPACE:NAME (default system:serviceaccount:openshift-operators:openshift-pipelines-operator)')
    parser.add_argument('--admin-group', action='append', metavar='NAME', help='--platform openshift with --tekton-ci: an OpenShift Group the CI admission policies exempt as administrator, besides system:masters, kubeadm:cluster-admins and system:cluster-admins, which an identity-provider cluster-admin never carries (repeatable, up to 8; none by default). Every member, and whoever can write that Group, becomes a CI administrator for these policies. local refuses before any change unless the installing identity (kubectl auth whoami) is in one of the administrator groups; ./install.sh openshift up creates, fills and selects its own Group (docs/operations/openshift.md#administrator-group)')
    parser.add_argument('--admin-user', action='append', metavar='USER', help='--platform openshift with --tekton-ci: a service account user (system:serviceaccount:NAMESPACE:NAME) the CI admission policies exempt as administrator by its exact user name (repeatable, up to 4; none by default). ./install.sh openshift up selects its dedicated installer identity, system:serviceaccount:ai-sdlc-system:ai-sdlc-installer, which no OpenShift Group can cover (docs/operations/openshift.md#installer-service-account)')
    parser.add_argument('--configure-openshift-pipelines', action='store_true', default=None, help='local --platform openshift with --tekton-ci: set the reviewed Tekton feature flags in the operator\'s TektonConfig with one idempotent merge patch, after the other preflights and before any change of the installation (off by default: the preflight then names the gaps and prints the patch for the administrator). The patch is cluster-wide: it refuses inline specifications (Pipelines-as-Code), disables the cluster, bundles, git, http and hub resolvers and credential initialization, and makes TaskRun root filesystems read-only; use it only on a cluster dedicated to ai-sdlc. It is not rolled back if a later step fails')
    parser.add_argument('--vulnerability-intake', action='store_true', default=None, help='Apply the vulnerability intake pipeline for --repository into ai-sdlc-vuln-intake after Tekton CI (docs/architecture/vulnerability-intake.md), rendered for the platform; requires plan or local, --tekton-ci and --vulnerability-intake-login; its two operator Secrets are created by the operator, never by the installer')
    parser.add_argument('--vulnerability-intake-login', help='--vulnerability-intake: the account behind the issues credential (de-duplication trusts only its issues)')
    parser.add_argument('--vulnerability-intake-policy', help='--vulnerability-intake: an ai-sdlc.vulnerability-intake-policy/v1 JSON file for the installed pipeline (default: the built-in policy); validated before any change, its intakeLogin must be unset or equal --vulnerability-intake-login')
    parser.add_argument('--tekton-ci-repository', action='append', help='Repository (owner/name) that gets its own Tekton CI Maven cache; repeatable; default: --repository')
    parser.add_argument('--tekton-ci-candidate-pods', type=int, help='Tekton CI candidate-code (build-test) pods that may run at once (1-32, default 1); checked against the node pid budget')
    parser.add_argument('--tekton-ci-fetch-pods', type=int, help='Tekton CI fetch pods that may run at once (1-32, default 1); checked against the node pid budget')
    parser.add_argument('--shared-storage', action='store_true', default=None, help='Create the kind cluster with one host directory shared by every node, served as the ReadWriteMany StorageClass ai-sdlc-shared for the Tekton CI caches and sealed dependency caches, so CI and cached verifications spread over the workers; requires --workers; set at creation (docs/operations/kind-node-resources.md)')
    parser.add_argument('--workers', type=int, help='Worker nodes of a new kind cluster (0-4, default 0: one node as before); sandboxed and CI pods then run only on the workers (docs/operations/kind-node-resources.md)')
    parser.add_argument('--node-pids-limit', type=int, help='Pid limit of each kind node container (default 8192, or a quarter of the host pid_max or threads-max when smaller; without the option a larger limit already set is kept); kind only (docs/operations/kind-node-resources.md)')
    parser.add_argument('--node-memory', help='Optional memory cap of each kind node that runs sandboxed pods (the single node, or each worker), for example 12g; off by default; kind only')
    parser.add_argument('--node-cpus', help='Optional CPU cap of each kind node that runs sandboxed pods (the single node, or each worker), for example 8 or 6.5; off by default; kind only')
    parser.add_argument('--console-images', type=Path, help='Reviewed console-images.json from tools/install_images.py --include-console; default: beside the image lock')
    parser.add_argument('--resource-check', choices=['enforce', 'warn', 'off'], help='Host memory, CPU and disk preflight against the planning peak of the selected options (docs/operations/kind-node-resources.md#host-resource-budget): warn (default) reports a shortfall and continues, enforce refuses a new cluster whose memory or disk the host cannot hold before any effect (opt-in until the figures are calibrated; plan --resource-check enforce is the dry-run check), off skips it; CPUs only warn; kind only')
    parser.add_argument('--resource-margin', type=int, help='Memory kept free on top of the planning peak, in percent of the host memory (0-50, default 5); requires the check')
    parser.add_argument('--generation-seconds', type=int, help='Generation time budget in seconds (600-1800, default 600); candidate or verification only, recorded in the execution configuration')
    parser.add_argument('--generation-steps', type=int, help='Generation SCC tool-step budget (24-64, default 24; above 24 requires --model-upstream); candidate or verification only, recorded in the execution configuration')
    parser.add_argument('--generation-answer-tokens', type=int, help='Requested output tokens per generator model answer (4096-8192, default 4096; above 4096 requires --model-upstream); candidate or verification only, recorded in the execution configuration')
    parser.add_argument('--generation-tool-calls', type=int, help='Let the generator call the project manifest\'s tekton.tools (maven-build-test) up to N times per generation (1-8; off by default); requires --tekton-ci and --project-manifest with a tekton.tools section, recorded in the execution configuration (docs/operations/candidate-runtime.md#generator-tools)')
    parser.add_argument('--generation-tool-seconds', type=int, help='Longest wait for one generator tool call in seconds (120-900, default 300, or 600 within the generation budget on --platform openshift with a kata RuntimeClass; the tool window plus one model call window must fit --generation-seconds, and a warning is reported when two do not); requires --generation-tool-calls')
    parser.add_argument('--storage-class', help='StorageClass of every claim the platform creates: the chart\'s (database, dependency proxy, repository manager, backup), the per-run Tekton workspaces, the Tekton CI caches, the dependency cache and overlay work claims and the vulnerability intake runs (default: the cluster default class); set at first install, claims cannot change class (docs/operations/storage.md)')
    parser.add_argument('--shared-storage-class', help='ReadWriteMany StorageClass for the claims several nodes mount (Tekton CI caches, dependency cache and overlay work claims), for example ODF CephFS, EFS or Azure Files; without it they are ReadWriteOnce and their pods share one node; not on kind, where --shared-storage creates one (docs/operations/storage.md)')
    console_route_options.add_arguments(parser)
    args = parser.parse_args(argv)
    if args.command not in ('plan','local','status','tools','host','credentials','sandbox'):
        raise ValueError('Delegated installer subcommands must be the first argument')
    config_digest = install_config.resolve(args)
    defaults = {key: install_options.value('--' + key) for key in MAIN_DEFAULTS}
    defaults['images'] = ROOT / defaults['images']
    for key, value in defaults.items():
        if getattr(args, key) is None:
            setattr(args, key, value)
    project_manifest = None
    if args.project_manifest is not None:
        # status, credentials and sandbox address the same installed scope.
        if args.command in ('plan', 'local') and args.profile != 'verification':
            raise ValueError('A project manifest requires the verification profile')
        project_manifest = project_install.load(args.project_manifest, args.repository)
        github_merge_policy.register_project(project_manifest)
    if args.build_bundle is not None and (args.command not in ('plan', 'local') or args.platform != 'konflux'
            or args.profile != 'verification' or args.repository != 'os-santiago/saferus'
            or args.environment != 'ai-sdlc-production' or not args.merge or not args.publication or not args.independent_review):
        raise ValueError('Build installation requires explicit Konflux Saferus verification/review/publication/merge scope')
    if args.configure_prepared or args.provenance_trust is not None or args.build_images is not None:
        if (not args.configure_prepared or args.command != 'local' or args.platform != 'konflux'
                or args.build_bundle is None or args.build_images is None or args.provenance_trust is None
                or args.refresh_github_credential or args.refresh_model_credential):
            raise ValueError('Prepared configuration requires explicit local Konflux build bundle, controller pins and approved provenance trust, without credential rotation')
    if args.release_target is not None or args.release_images is not None or args.browser_profile is not None:
        if not args.configure_prepared or args.release_target is None or args.release_images is None or args.browser_profile is None:
            raise ValueError('Release configuration requires prepared mode, approved target, published deployer pins and installed browser profile')
    konflux_runtime_install.validate_options(args)
    openshift_install.validate_options(args)
    tekton_ci_install.validate_options(args)
    node_resources = kind_nodes.validate_options(args)
    kind_nodes.validate_workers(args.workers)
    if args.workers is not None and (args.platform != 'kind' or args.command not in ('plan', 'local', 'sandbox')):
        raise ValueError('--workers requires plan, local or sandbox on the kind platform')
    if args.shared_storage and (args.platform != 'kind' or args.command not in ('plan', 'local')):
        raise ValueError('--shared-storage requires plan or local on the kind platform')
    if args.shared_storage and (args.workers == 0 or (args.command == 'plan' and not args.workers)):
        raise ValueError('--shared-storage needs workers')
    storage_options.validate(args)
    console_route = console_route_options.validate(args, ROOT)
    if (args.resource_check is not None or args.resource_margin is not None) and (
            args.platform != 'kind' or args.command not in ('plan', 'local')):
        raise ValueError('--resource-check and --resource-margin require plan or local on the kind platform')
    resource_mode = host_resources.resolve_mode(args.resource_check, args.command)
    if args.resource_margin is not None and resource_mode == 'off':
        raise ValueError('--resource-margin requires the resource check (not --resource-check off)')
    resource_margin = host_resources.margin_percent(args.resource_margin)
    import repository_manager_install
    repository_manager = repository_manager_install.parse(args)
    in_cluster_manager = bool(repository_manager and repository_manager['mode'] == 'nexus')
    import dependency_overlay_install
    dependency_overlay = dependency_overlay_install.parse(args, project_manifest, repository_manager)
    import dependency_cache_auto_install
    dependency_cache_auto = dependency_cache_auto_install.parse(args, project_manifest, repository_manager)
    import dependency_cache_warm_install as dependency_cache_warm
    dependency_cache_warm_options = dependency_cache_warm.parse(args, dependency_cache_auto)
    repository_manager_memory = None
    if in_cluster_manager and args.platform == 'kind':
        # Before any effect: the host, and a capped single node, must hold it.
        repository_manager_memory = repository_manager_install.memory_budget(
            (node_resources or {}).get('memory'), args.workers or 0)

    def capacity(workers, installed=None, sandboxed=None, limit=None, lowering=False, running=None, shared=None):
        # The nodes must hold their baseline, one verification run when
        # sandboxed execution is installed, and every CI pod the quotas admit.
        # Which quotas: when this run lowers a node limit, both the installed
        # and the requested ones (the installed ones stay until Tekton CI is
        # reapplied, or forever if --tekton-ci is omitted); otherwise the
        # requested ones, or the installed ones when --tekton-ci is omitted.
        shared = bool(args.shared_storage) if shared is None else shared
        quotas = tekton_ci_install.pod_quotas(args.tekton_ci_candidate_pods, args.tekton_ci_fetch_pods,
                                              workers, shared) if args.tekton_ci else None
        installed = installed or {'candidate': 0, 'fetch': 0}
        running = running or {}
        if lowering or quotas is None:
            counted = {k: max(installed[k], (quotas or {}).get(k, 0)) for k in ('candidate', 'fetch')}
        else:
            # Pods already running stay even when the quota is lowered.
            counted = {k: max(running.get(k, 0), quotas[k]) for k in ('candidate', 'fetch')}
        budget = kind_nodes.pid_budget(limit or node_resources['pidsLimit'],
                                       sandbox=args.profile in ('candidate', 'verification') if sandboxed is None else sandboxed,
                                       candidate_pods=counted['candidate'], fetch_pods=counted['fetch'], workers=workers,
                                       shared=shared, service_pods=1 if in_cluster_manager else 0)
        return quotas, budget
    tekton_quotas = tekton_ci_install.pod_quotas(args.tekton_ci_candidate_pods, args.tekton_ci_fetch_pods,
                                                 args.workers or 0, bool(args.shared_storage)) if args.tekton_ci else None
    node_budget = None
    if node_resources is not None and args.command == 'plan':
        # local checks before creating a cluster, and a reinstall checks
        # against the cluster's actual topology and installed quotas.
        tekton_quotas, node_budget = capacity(args.workers or 0)
    if args.runtime_class is not None:
        import candidate_install
        candidate_install.validate_runtime_class(args.runtime_class)
        # On OpenShift the Tekton CI catalog admits the class for build-test
        # pods (tekton_ci_install.openshift_ci_files) in any profile.
        if args.command not in ('plan', 'local') or (args.profile not in ('candidate', 'verification')
                                                      and not (args.tekton_ci and args.platform == 'openshift')):
            raise ValueError('--runtime-class requires plan or local with the candidate or verification profile, '
                             'or --tekton-ci on --platform openshift')
    runtime_class = args.runtime_class or 'ai-sdlc-offline'
    if args.merge and not args.publication:
        raise ValueError('Merge requires explicit verified publication')
    if args.merge is not None and args.command not in ('plan', 'local', 'status', 'credentials', 'sandbox'):
        raise ValueError('Merge option requires an installation scope')
    if args.merge and args.command == 'local' and args.github_auth != 'gh-cli':
        raise ValueError('Merge installation requires gh-cli authentication for native protection')
    if args.publication and (not project_install.reviewed(args.repository, project_manifest) or not args.independent_review or (args.command in ('plan', 'local') and args.profile != 'verification')):
        raise ValueError('Publication requires a reviewed repository, verification and independent review')
    if args.publication is not None and args.command not in ('plan', 'local', 'status', 'credentials', 'sandbox'):
        raise ValueError('Publication option requires an installation scope')
    if (args.flow_console is not None or args.console_images is not None) and args.command not in ('plan', 'local'):
        raise ValueError('--flow-console requires plan or local')
    dependency_proxy = None
    if args.dependency_proxy is not None:
        import dependency_proxy_install
        if args.command not in ('plan', 'local') or args.configure_prepared:
            # The prepared transition renders from its durable intent, which
            # does not record the proxy; refuse rather than silently omit it.
            raise ValueError('--dependency-proxy requires plan or local without --configure-prepared')
        dependency_proxy = dependency_proxy_install.values(dependency_proxy_install.parse(args.dependency_proxy))
    if args.console_images is not None and not args.flow_console:
        raise ValueError('--console-images requires --flow-console')
    if args.flow_console and args.platform == 'konflux':
        raise ValueError('--flow-console is not supported on the Konflux platform yet')
    if args.production_url is not None:
        if not args.flow_console:
            raise ValueError('--production-url requires --flow-console')
        if not valid_production_url(args.production_url):
            raise ValueError('--production-url must be an absolute http or https URL without credentials (at most 512 bytes)')
    if args.external_review_repair and not (args.publication and args.merge and args.independent_review):
        raise ValueError('External review repair requires publication, merge and independent review')
    if args.external_review_repair is not None and args.command not in ('plan', 'local', 'status', 'credentials', 'sandbox'):
        raise ValueError('--external-review-repair requires an installation scope')
    if (args.external_review_actor or args.external_review_resolve_not_applicable) and not args.external_review_repair:
        raise ValueError('External review actors and resolution require --external-review-repair')
    if args.external_review_repair and args.command in ('plan', 'local'):
        external_review_policy(args.external_review_actor, args.external_review_resolve_not_applicable)
    if getattr(args, 'ci_failure_repair', None) and not (args.publication and args.merge and args.independent_review):
        raise ValueError('CI-failure repair requires publication, merge and independent review')
    if getattr(args, 'ci_failure_repair', None) is not None and args.command not in ('plan', 'local', 'status', 'credentials', 'sandbox'):
        raise ValueError('--ci-failure-repair requires an installation scope')
    delivery = None
    if args.delivery and (args.command not in ('plan', 'local') or args.configure_prepared):
        # The prepared transition renders from its durable intent, which does
        # not record the option; refuse rather than silently omit it.
        raise ValueError('--delivery requires plan or local without --configure-prepared')
    if args.delivery_images is not None and not args.delivery:
        raise ValueError('--delivery-images requires --delivery')
    if args.delivery_approval and not args.delivery:
        raise ValueError('--delivery-approval requires --delivery')
    if args.delivery_approval_timeout_hours is not None and not args.delivery_approval:
        raise ValueError('--delivery-approval-timeout-hours requires --delivery-approval')
    if args.delivery_approval_timeout_hours is not None \
            and not MIN_APPROVAL_TIMEOUT_HOURS <= args.delivery_approval_timeout_hours <= MAX_APPROVAL_TIMEOUT_HOURS:
        raise ValueError('--delivery-approval-timeout-hours must be %d to %d'
                         % (MIN_APPROVAL_TIMEOUT_HOURS, MAX_APPROVAL_TIMEOUT_HOURS))
    registry_options = {name: getattr(args, 'delivery_registry' + name, None)
                        for name in ('', '_host', '_push_secret', '_insecure', '_egress_cidr')}
    if any(option is not None for option in registry_options.values()) and not args.delivery:
        raise ValueError('--delivery-registry and its options require --delivery')
    registry_selection = None
    if args.delivery:
        registry_selection = delivery_registry.select(
            registry_options[''], args.platform, args.environment, host=registry_options['_host'],
            push_secret=registry_options['_push_secret'], insecure=bool(registry_options['_insecure']),
            egress_cidrs=registry_options['_egress_cidr'])
        delivery = project_install.delivery_scope(project_manifest, args.environment, registry_selection['registry'])
        if registry_selection['mode'] != 'zot':
            # Only with the option: the zot plan output is unchanged.
            delivery['registry'] = delivery_registry.summary(registry_selection)
        if not args.merge:
            raise ValueError('Delivery acts on merged changes: --delivery requires --merge')
        if not args.tekton_ci:
            raise ValueError('Delivery builds with the reviewed Tekton catalog: --delivery requires --tekton-ci')
        if repository_manager_install.refresh_allowed(repository_manager) and not project_install.poms_protected(project_manifest):
            # The refresh compiles and packages the merged POMs with egress to
            # the repository manager, outside the sandbox: safe only when the
            # manifest's verification refuses a candidate's POM change or
            # bounds it to a dependency version update
            # (docs/operations/delivery-controller.md#dependency-refresh).
            raise ValueError('A delivery dependency refresh requires a project manifest that protects its POMs '
                             'and root .mvn configuration (verification.dependencies keyGlobs or '
                             'verification.harnessGlobs covering pom.xml at every depth and .mvn/** at the root)')
        if args.delivery_approval:
            # An installation setting, never the manifest's: a merged change
            # cannot turn off its own approval gate.
            delivery['approval'] = {'required': True, **({'timeoutHours': args.delivery_approval_timeout_hours}
                                                         if args.delivery_approval_timeout_hours is not None else {})}
    intake_plan = intake_policy = None
    if args.vulnerability_intake or args.vulnerability_intake_login is not None or args.vulnerability_intake_policy is not None:
        # Offline and before any effect: the options and the rendering. The
        # policy file is read once here; install applies this document.
        import vulnerability_intake_install
        intake_plan, intake_policy = vulnerability_intake_install.installer_prepare(args)
    # Derived when the console links production and none was given; refused
    # before any effect when it cannot be.
    production_source = production_reason = None
    if delivery and args.flow_console and args.production_url is None:
        production_source, production_reason = production_url_source(args.platform, project_manifest)
        if production_reason:
            # Backward compatible: the console installs without a link.
            print(production_url_warning(production_reason), file=sys.stderr)
    if getattr(args, 'admission_feedback', None) and not args.publication:
        raise ValueError('Admission feedback requires publication')
    if getattr(args, 'admission_feedback', None) is not None and (args.command not in ('plan', 'local') or args.configure_prepared):
        # The prepared transition renders from its durable intent, which does
        # not record the option; refuse rather than silently omit it.
        raise ValueError('--admission-feedback requires plan or local without --configure-prepared')
    if args.review_repair and not args.independent_review:
        raise ValueError('Review repair requires independent review')
    if getattr(args, 'verification_repair', None) is not None and (args.command not in ('plan', 'local') or args.configure_prepared):
        # The prepared transition renders from its durable intent, which does
        # not record the option; refuse rather than silently omit it.
        raise ValueError('--verification-repair requires plan or local without --configure-prepared')
    if getattr(args, 'verification_repair', None) and not (args.review_repair and args.profile == 'verification'):
        raise ValueError('Verification repair requires --review-repair and the verification profile')
    if getattr(args, 'repair_budget', None) is not None:
        if args.repair_budget not in install_options.REPAIR_BUDGETS:
            raise ValueError('--repair-budget must be one of: ' + ', '.join(install_options.REPAIR_BUDGETS))
        if not getattr(args, 'verification_repair', None):
            raise ValueError('--repair-budget requires --verification-repair')
    if args.command in ('plan', 'local') and project_manifest is not None:
        # Named here, not only as the terminal no-test-report stop after a
        # full generation (#1867).
        repair_warning = project_install.repair_disabled(project_manifest)
        if repair_warning:
            print('Warning: ' + repair_warning + '.', file=sys.stderr)
    if getattr(args, 'verification_dependency_maintenance', None) is not None and (args.command not in ('plan', 'local') or args.configure_prepared):
        # The prepared transition renders from its durable intent, which does
        # not record the option; refuse rather than silently omit it.
        raise ValueError('--verification-dependency-maintenance requires plan or local without --configure-prepared')
    if getattr(args, 'verification_dependency_maintenance', None) and not (args.independent_review and args.profile == 'verification'):
        raise ValueError('Dependency maintenance verification requires --independent-review and the verification profile')
    if args.review_verdict_reask and not args.independent_review:
        raise ValueError('A review verdict re-ask requires independent review')
    if args.review_verdict_reask is not None and args.command not in ('plan', 'local', 'status', 'credentials', 'sandbox'):
        raise ValueError('--review-verdict-reask requires an installation scope')
    if args.review_repair is not None and args.command not in ('plan', 'local', 'status', 'credentials', 'sandbox'):
        raise ValueError('--review-repair requires an installation scope')
    if args.independent_review and args.command in ('plan', 'local') and args.profile != 'verification':
        raise ValueError('Independent review requires the verification profile')
    if args.independent_review is not None and args.command not in ('plan', 'local', 'status', 'credentials', 'sandbox'):
        raise ValueError('Independent review option requires an installation scope')
    if args.profile in ('shadow', 'candidate', 'verification') and args.command not in ('plan', 'local'):
        raise ValueError('--profile shadow/candidate/verification is valid only with plan or local')
    if ((args.codex_auth_file is not None or args.refresh_model_credential or args.model_credential_file is not None)
            and (args.command != 'local' or args.profile not in ('candidate', 'verification'))):
        raise ValueError('Model credentials (--codex-auth-file, --model-credential-file, --refresh-model-credential) '
                         'are accepted only by local with the candidate or verification profile; plan reads no '
                         'credential and sends no model request, so leave the file out of plan')
    if args.model_credential_file is not None and (args.model_upstream is None or args.configure_prepared):
        raise ValueError('--model-credential-file requires --model-upstream (not a prepared configuration)')
    if args.model_upstream_ca_file is not None and (args.model_upstream is None or args.command not in ('plan', 'local')
                                                    or args.configure_prepared):
        raise ValueError('--model-upstream-ca-file requires plan or local with --model-upstream (not a prepared configuration)')
    # Read and validated before any effect, tool download included (#1594).
    model_upstream_ca = (install_model_upstream_ca.read_bundle(args.model_upstream_ca_file)
                         if args.model_upstream_ca_file is not None else None)
    if args.bridge_config is not None and (args.model_upstream is None or args.command != 'local'
                                           or args.platform != 'kind' or args.configure_prepared):
        raise ValueError('--bridge-config requires local with --model-upstream on the kind platform')
    if args.skip_model_probe and (args.model_upstream is None or args.command not in ('plan', 'local') or args.configure_prepared):
        raise ValueError('--skip-model-probe requires plan or local with --model-upstream (not a prepared configuration)')
    if args.generation_seconds is not None or args.generation_steps is not None:
        if args.command not in ('plan', 'local') or args.profile not in ('candidate', 'verification'):
            raise ValueError('A generation budget requires plan or local with the candidate or verification profile')
        import candidate_install
        candidate_install.generation_budget(args.generation_seconds, args.generation_steps, args.model_upstream is not None)
    if args.generation_answer_tokens is not None:
        if args.command not in ('plan', 'local') or args.profile not in ('candidate', 'verification'):
            raise ValueError('A generation answer-token bound requires plan or local with the candidate or verification profile')
        import candidate_install
        candidate_install.answer_tokens(args.generation_answer_tokens, args.model_upstream is not None)
    generation_tools = None
    sandbox_tool_default = False
    repair_budget_report = getattr(args, 'repair_budget', None)
    if args.generation_tool_calls is not None or args.generation_tool_seconds is not None:
        import candidate_install
        generation_tools = candidate_install.tool_options(args.generation_tool_calls, args.generation_tool_seconds)
        if args.command not in ('plan', 'local') or args.profile not in ('candidate', 'verification'):
            raise ValueError('Generator tools require plan or local with the candidate or verification profile')
        if not args.tekton_ci:
            raise ValueError('Generator tools run the reviewed Tekton catalog: --generation-tool-calls requires --tekton-ci')
        # A repository rotation's installer run (--rotation-intent, bound to
        # the live intent by local_gate before any effect) repeats the
        # installed budget for a target whose manifest may offer no tool:
        # the budget stays installed (require_unchanged_tool_budget) and
        # that repository's generations get no tool (#1689).
        if project_manifest is None or (not candidate_install.manifest_tools(project_manifest)
                                        and args.rotation_intent is None):
            raise ValueError('Generator tools come from the project manifest: --generation-tool-calls requires --project-manifest '
                             'with a tekton.tools entry on maven-build-test and its tekton.modules (a project manifest requires '
                             'the verification profile; docs/architecture/tekton-task-integration.md#manifest)')
        if args.repository.lower() not in [r.lower() for r in (args.tekton_ci_repository or [args.repository])]:
            raise ValueError('Generator tools build with the repository\'s Tekton CI Maven cache: include ' + args.repository
                             + ' in --tekton-ci-repository')
    if args.refresh_model_credential and args.codex_auth_file is None and args.model_credential_file is None:
        raise ValueError('Model credential refresh requires an explicit authentication file')
    if args.github_auth != 'none' and args.command not in ('plan', 'local', 'credentials'):
        raise ValueError('--github-auth is valid only with plan, local or credentials')
    if args.command == 'credentials' and args.github_auth != 'gh-cli':
        raise ValueError('Select --github-auth gh-cli explicitly')
    if args.refresh_github_credential and (args.command not in ('local', 'credentials') or args.github_auth != 'gh-cli'):
        raise ValueError('Credential refresh requires local or credentials with --github-auth gh-cli')
    if args.configure_host and args.command not in ('local', 'host'):
        raise ValueError('--configure-host is valid only with local or host')
    if args.command == 'host':
        print(json.dumps({'inotify': host_prerequisites(args.configure_host)}, indent=2))
        return 0
    if not re.fullmatch(r'[a-z][a-z0-9-]{0,35}', args.cluster):
        raise ValueError('Invalid cluster name')
    if not re.fullmatch(r'[1-9][0-9]*(s|m)', args.timeout):
        raise ValueError('Timeout must be positive seconds or minutes')
    if (not re.fullmatch(r'[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+', args.repository)
            or any(part in ('.', '..') for part in args.repository.split('/'))
            or not re.fullmatch(r'[a-z0-9][a-z0-9-]{0,62}', args.environment)):
        raise ValueError('Invalid authority repository or environment scope')
    cache = tool_cache()
    if args.command != 'tools' and str(args.images) == 'auto':
        # The verified lock of this checkout's signed publication (docs/installation.md#automatic-image-lock).
        import install_images_auto
        args.images = install_images_auto.resolve_image_lock(include_console=bool(args.flow_console), include_delivery=delivery is not None)
    if args.command != 'tools':
        image_lock(args.images)
    build_bundle = build_runtime_install.load_bundle(args.build_bundle, image_lock(args.images)) if args.build_bundle is not None and not args.configure_prepared else None
    binaries = tools(cache) if args.command == 'tools' else tools(cache, CLUSTER_TOOLS)
    if args.command == 'tools':
        print(json.dumps(binaries, indent=2))
        return 0
    # The preview renders the same value files, platform overlay included, as local does.
    helm_args = [binaries['helm'], 'template', 'ai-sdlc', CHART, '--namespace', NAMESPACE,
                 *chart_value_files(args.platform, args.profile, args.images)]
    execution_values = None
    if args.profile in ('candidate', 'verification'):
        import candidate_install
        execution_values = candidate_install.desired_values(ROOT, args.images, image_lock(args.images), verification=args.profile == "verification", review=bool(args.independent_review), publication=bool(args.publication), merge=bool(args.merge), repair=bool(args.review_repair),
                                                          generation_seconds=args.generation_seconds, generation_steps=args.generation_steps,
                                                          model_upstream=args.model_upstream is not None, runtime_class=runtime_class,
                                                          generation_answer_tokens=args.generation_answer_tokens, verdict_reask=bool(args.review_verdict_reask),
                                                          verification_repair=bool(getattr(args, 'verification_repair', None)),
                                                          repair_budget=getattr(args, 'repair_budget', None))
        if args.model_upstream is not None:
            candidate_install.apply_model_upstream(
                execution_values, args.model_upstream, credential=args.model_credential_file is not None,
                ca_bundle=model_upstream_ca)
        if generation_tools is not None:
            sandbox_tool_default = (args.generation_tool_seconds is None
                                    and candidate_install.vm_sandbox_runtime(args.platform, runtime_class))
            if sandbox_tool_default:
                # Builds inside a Kata VM need a longer tool window (#1194);
                # an explicit --generation-tool-seconds always wins.
                generation_tools = (generation_tools[0], candidate_install.sandbox_tool_seconds(
                    json.loads(execution_values['candidate']['configJSON'])['profile']))
            # After the model upstream: its call window and call ledger decide
            # whether the tool budget leaves room for model calls.
            candidate_install.apply_generation_tools(execution_values, *generation_tools)
        if args.external_review_repair:
            # Rendered into the merge ConfigMap; absent (the default) keeps
            # the release manager's external review step off.
            execution_values['merge']['externalReviewJSON'] = json.dumps(
                external_review_policy(args.external_review_actor, args.external_review_resolve_not_applicable), sort_keys=True)
        if getattr(args, 'ci_failure_repair', None):
            # Rendered into the merge ConfigMap; absent (the default) keeps
            # the release manager's CI-failure repair step off.
            execution_values['merge']['ciFailureRepairJSON'] = json.dumps(ci_failure_repair_policy(), sort_keys=True)
        if getattr(args, 'admission_feedback', None):
            # Rendered as AI_SDLC_ADMISSION_FEEDBACK for every component and
            # the migrator (journal grants); absent keeps the feature off.
            execution_values['admissionFeedback'] = {'enabled': True}
        if getattr(args, 'verification_dependency_maintenance', None):
            # Rendered as AI_SDLC_VERIFICATION_DEPENDENCY_MAINTENANCE for the
            # verifier only; absent keeps the rule off.
            execution_values['verificationDependencyMaintenance'] = {'enabled': True}
    elif args.model_upstream is not None:
        raise ValueError('A model upstream requires the candidate or verification profile')
    # A local install needs the reviewed console pin before any effect; a plan
    # renders without it when it is not there yet.
    delivery_digest = None
    # An explicit pin is read once: its digest reaches Helm and its bytes
    # are what the delivery gate (#1757 S3) checks against the grant.
    delivery_contents = None
    if delivery:
        pin = args.delivery_images or Path(args.images).with_name('delivery-images.json')
        pin_bytes = None
        if args.delivery_images is not None:
            try:
                pin_bytes = Path(args.delivery_images).read_bytes()
            except OSError:
                pin_bytes = None  # delivery_images refuses it
            delivery_contents = {'--delivery-images': pin_bytes}
        # As for the console: only an absent default pin is tolerated, and
        # only by plan.
        if args.command == 'local' or args.delivery_images is not None or pin.exists():
            delivery_digest = delivery_images(pin, image_lock(args.images), pin_bytes)
    console_digest = None
    if args.flow_console:
        pin = args.console_images or Path(args.images).with_name('console-images.json')
        # Only an absent default pin is tolerated, and only by plan; a pin
        # that exists but is invalid, or an explicit path, always fails.
        if args.command == 'local' or args.console_images is not None or pin.exists():
            console_digest = console_images(pin, image_lock(args.images))
    # The prepared transition renders the original complete state first and its
    # complete target after native policy reconciliation. Its partial selection
    # cannot satisfy the chart's mandatory installed merge-policy input yet.
    if not args.configure_prepared:
        with tempfile.NamedTemporaryFile(mode='w', suffix='.json') as preview:
            preview_values = copy.deepcopy(execution_values or {})
            preview_values.update(storage_options.chart_values(args))
            if args.merge:
                # The native rule is reconciled only by local; the preview needs
                # a placeholder for the chart's mandatory installed policy.
                preview_values.setdefault('merge', {})['configJSON'] = json.dumps({'preview': True})
            if args.publication:
                preview_values['authority'] = {'policyJSON': json.dumps({'repository': args.repository})}
                if project_manifest is not None:
                    # The preview binds this manifest as the policy will after compilation.
                    preview_json = json.dumps(project_manifest, sort_keys=True, separators=(',', ':'))
                    preview_values['project'] = {'manifestJSON': preview_json}
                    preview_values['authority'] = {'policyJSON': json.dumps({'repository': args.repository,
                        'projectSHA256': hashlib.sha256(preview_json.encode()).hexdigest(),
                        # As the installed policy does; the chart checks
                        # delivery.namespace against it.
                        'environment': args.environment})}
            if delivery:
                preview_values['delivery'] = {'enabled': True, **({'digest': delivery_digest} if delivery_digest else {}),
                                              **({'dependencyRefresh': True}
                                                 if repository_manager_install.refresh_allowed(repository_manager) else {}),
                                              **({'approval': delivery['approval']} if 'approval' in delivery else {}),
                                              **({'runtimeClass': runtime_class} if runtime_class != 'ai-sdlc-offline' else {}),
                                              **delivery_registry.chart_values(registry_selection)}
                # Local reads the API server addresses from the cluster
                # (candidate.apiServerCIDRs); the preview needs a placeholder
                # (TEST-NET-1) for the controller's egress rule only.
                if not preview_values.get('candidate', {}).get('apiServerCIDRs'):
                    preview_values['delivery']['apiServerCIDRs'] = ['192.0.2.1/32']
            if dependency_proxy is not None:
                preview_values['dependencyProxy'] = dependency_proxy
            if in_cluster_manager:
                preview_values['repositoryManager'] = repository_manager_install.values(repository_manager)
            if dependency_overlay:
                preview_values['dependencyOverlay'] = dependency_overlay_install.values(dependency_overlay, storage_options.shared_class(args, bool(args.shared_storage)))
                # The chart reads overlayPath from the manifest, which the
                # preview binds above only with publication.
                if 'project' not in preview_values:
                    preview_values['project'] = {'manifestJSON': json.dumps(project_manifest, sort_keys=True, separators=(',', ':'))}
                # Local reads the API server addresses from the cluster; the
                # preview needs a placeholder (TEST-NET-1) for the sealer's
                # egress rule only.
                if not preview_values.get('candidate', {}).get('apiServerCIDRs'):
                    preview_values.setdefault('candidate', {})['apiServerCIDRs'] = ['192.0.2.1/32']
            if dependency_cache_auto:
                preview_values['dependencyCacheAuto'] = dependency_cache_auto_install.values(dependency_cache_auto, storage_options.shared_class(args, bool(args.shared_storage)))
                if 'project' not in preview_values:
                    preview_values['project'] = {'manifestJSON': json.dumps(project_manifest, sort_keys=True, separators=(',', ':'))}
                if not preview_values.get('candidate', {}).get('apiServerCIDRs'):
                    preview_values.setdefault('candidate', {})['apiServerCIDRs'] = ['192.0.2.1/32']
            if args.flow_console:
                preview_values['console'] = {'enabled': True}
                preview_values['console'].update(console_options(
                    args, delivery, derived_production_url(PRODUCTION_ADDRESS_PLACEHOLDER, production_source)
                    if production_source else None))
                if console_digest is not None:
                    preview_values['console']['digest'] = console_digest
                # Only with --console-route: the API addresses that local reads
                # from the cluster render as a placeholder (TEST-NET-1).
                preview_values['console'].update(console_route_options.chart_values(
                    console_route, None if preview_values.get('candidate', {}).get('apiServerCIDRs')
                    else [console_route_options.PREVIEW_API_CIDR]))
            json.dump(generated_values(args.platform, preview_values), preview); preview.flush()
            run(helm_args + ['-f', preview.name], stdout=subprocess.DEVNULL)
    tekton_plan = None
    if args.tekton_ci:
        tekton_plan = (tekton_ci_install.plan('openshift', **tekton_ci_install.installer_openshift_options(args))
                       if args.platform == 'openshift' else tekton_ci_install.plan())
    generator_tools_report = None
    if generation_tools:
        generator_tools_report = {'calls': generation_tools[0], 'seconds': generation_tools[1],
                                  'tools': candidate_install.manifest_tools(project_manifest)}
        warning = candidate_install.tool_room_warning(json.loads(execution_values['candidate']['configJSON'])['profile'],
                                                      generation_tools[1])
        if warning:
            generator_tools_report['warning'] = warning
            print('Warning: ' + warning, file=sys.stderr)
    # The reviewed model upstream the gateways will call (--model-upstream).
    model_gateway = (execution_values or {}).get('modelGateway') if args.model_upstream is not None else None
    resources = None
    if args.platform == 'kind' and args.command in ('plan', 'local') and not args.configure_prepared:
        # The whole selected feature set against the host, before any effect
        # (docs/operations/kind-node-resources.md#host-resource-budget).
        chosen = host_resources.selection(
            profile=args.profile, independent_review=bool(args.independent_review), workers=args.workers or 0,
            tekton_quotas=tekton_quotas, tekton_repositories=len(args.tekton_ci_repository or [args.repository]),
            repository_manager=in_cluster_manager, dependency_proxy=dependency_proxy is not None,
            flow_console=bool(args.flow_console), delivery=bool(delivery),
            dependency_overlay_size=(dependency_overlay or {}).get('storageSize'),
            project_manifest=project_manifest, shared_storage=bool(args.shared_storage))
        node_memory = (node_resources or {}).get('memory')
        resources = {'selection': chosen, 'estimate': host_resources.estimate(chosen, node_memory),
                     'nodeMemory': node_memory}
    if args.command == 'plan':
        resource_budget = None
        if resources is not None:
            state_dir = Path(os.environ.get('XDG_STATE_HOME', Path.home() / '.local/state')) / 'ai-sdlc' / args.cluster
            host = None if resource_mode == 'off' else host_resources.observe(
                {'caches': state_dir / 'shared' if args.shared_storage else None})
            # A plan assumes a new cluster; it reads no container runtime, so
            # the container storage is checked by local.
            checked = host_resources.check(resources['selection'], resources['estimate'], host, resource_mode,
                                           resource_margin, True, resources['nodeMemory'])
            print(host_resources.summary(checked), file=sys.stderr)
            # Deterministic: the host observation goes to standard error only.
            resource_budget = {'check': resource_mode, 'memoryMarginPercent': resource_margin,
                               'estimate': resources['estimate']}
        print(json.dumps({'cluster': args.cluster, 'platform': args.platform, 'namespace': NAMESPACE,
                          'chart': str(CHART.relative_to(ROOT)), 'mode': args.profile,
                          'images': image_lock(args.images), 'deliveryEnabled': False,
                          'independentReviewEnabled': bool(args.independent_review),
                          'publicationEnabled': bool(args.publication),
                          'mergeEnabled': bool(args.merge),
                          'buildEnabled': build_bundle is not None,
                          # Only with the option: default output is unchanged.
                          **({'flowConsoleEnabled': True} if args.flow_console else {}),
                          # Only when the console links production.
                          **({'productionUrl': {'source': 'derived', **production_source,
                                                'url': 'http://<control-plane address>:%d/' % production_source['nodePort']}}
                             if production_source else
                             {'productionUrl': {'source': 'flag', 'url': args.production_url}}
                             if args.production_url is not None else
                             {'productionUrl': {'source': 'none', 'reason': production_reason}}
                             if production_reason else {}),
                          **({'externalReviewRepair': {'enabled': True, 'actors': args.external_review_actor,
                                                       'resolveNotApplicable': bool(args.external_review_resolve_not_applicable)}}
                             if args.external_review_repair else {}),
                          **({'ciFailureRepair': {'enabled': True, 'deadlineSeconds': CI_FAILURE_REPAIR_DEADLINE_SECONDS}}
                             if getattr(args, 'ci_failure_repair', None) else {}),
                          **({'admissionFeedbackEnabled': True} if getattr(args, 'admission_feedback', None) else {}),
                          **({'verificationRepairEnabled': True} if getattr(args, 'verification_repair', None) else {}),
                          # The plan cannot read the installation: an omitted
                          # --repair-budget shows the first-installation
                          # default; local keeps a recorded one.
                          **({'repairBudget': getattr(args, 'repair_budget', None) or candidate_install.DEFAULT_REPAIR_BUDGET}
                             if getattr(args, 'verification_repair', None) else {}),
                          **({'verificationDependencyMaintenanceEnabled': True}
                             if getattr(args, 'verification_dependency_maintenance', None) else {}),
                          **({'deliveryStation': dict(delivery, enabled=True)} if delivery else {}),
                          **({'tektonCI': dict(tekton_plan, podQuotas=tekton_quotas)} if tekton_plan else {}),
                          # Only on OpenShift with the outer loop: what the
                          # administrator installs through OLM beforehand.
                          **({'openshiftPrerequisites': tekton_ci_install.openshift_prerequisites(
                              tekton_ci_install.installer_openshift_options(args)['runtime_class'],
                              kubeconfig=args.kubeconfig, context=args.context)}
                             if tekton_plan and args.platform == 'openshift' else {}),
                          **({'verifierMCS': openshift_install.VERIFIER_MCS_PLAN}
                             if args.platform == 'openshift' and args.profile == 'verification' else {}),
                          **({'vulnerabilityIntake': intake_plan} if intake_plan else {}),
                          **({'generatorTools': generator_tools_report} if generation_tools else {}),
                          # Only with --model-upstream: what local probes
                          # before the chart; the plan sends no request.
                          **({'modelUpstream': install_model_probe.plan_report(execution_values['modelGateway'],
                                                                               bool(args.skip_model_probe))}
                             if model_gateway else {}),
                          **({'repositoryManager': dict(repository_manager_install.plan(repository_manager),
                                                        **({'memoryBudget': repository_manager_memory}
                                                           if repository_manager_memory else {}))}
                             if repository_manager else {}),
                          **({'dependencyOverlay': dependency_overlay_install.values(dependency_overlay, storage_options.shared_class(args, bool(args.shared_storage)))}
                             if dependency_overlay else {}),
                          **({'dependencyCacheAuto': dependency_cache_auto_install.values(dependency_cache_auto, storage_options.shared_class(args, bool(args.shared_storage)))}
                             if dependency_cache_auto else {}),
                          **({'dependencyCacheWarm': dependency_cache_warm.plan(dependency_cache_warm_options, project_manifest)}
                             if dependency_cache_warm_options else {}),
                          **({'nodeResources': dict(node_resources, pidBudget=node_budget,
                                                    **({'workers': args.workers} if args.workers else {}))}
                             if node_resources else {}),
                          **({'resourceBudget': resource_budget} if resource_budget else {}),
                          **storage_options.report(args),
                          **console_route_options.report(console_route),
                          'githubAuth': args.github_auth, 'repository': args.repository,
                          'environment': args.environment, 'configurationDigest': config_digest}, indent=2))
        return 0
    model_probe_report = None
    if model_gateway and args.command == 'local' and not args.configure_prepared:
        # One bounded request from the host before any cluster, Secret or
        # chart effect (#1103): a retired or unreachable model would
        # otherwise surface only as crash-looping gateways at the rollout
        # timeout. Only the operator's --model-credential-file is sent.
        import candidate_install
        if args.platform == 'kind' and not args.skip_model_probe:
            # A bridge address whose interface is gone never answers: name it
            # with its remedy instead of waiting for the probe timeout (#1125).
            install_model_bridge.require_bridge(
                (model_gateway.get('upstream') or {}).get('url'),
                args.provider if args.provider not in (None, 'auto')
                else next((p for p in ('docker', 'podman') if shutil.which(p)), None), run)
        model_probe_report = install_model_probe.preflight(model_gateway, args.model_credential_file,
                                                           bool(args.skip_model_probe),
                                                           candidate_install.read_upstream_credential)
        for warning in (install_model_probe.credential_warning(model_probe_report),
                        install_model_probe.egress_warning(model_probe_report)):
            if warning:
                print(warning, file=sys.stderr)
        print(json.dumps({'modelUpstreamProbe': model_probe_report}), file=sys.stderr, flush=True)
    state = Path(os.environ.get('XDG_STATE_HOME', Path.home() / '.local/state')) / 'ai-sdlc' / args.cluster
    # ai-sdlc/ itself is private too (mkdir applies mode only to the leaf), so
    # the image lock cache beside the cluster states needs no tightening.
    state.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    state.mkdir(exist_ok=True, mode=0o700)
    # Before any effect: a plain local run is refused while a repository
    # rotation is interrupted, and --rotation-intent binds this run to it.
    import install_repository_rotate
    rotation = install_repository_rotate.local_gate(state, args, stack, delivery_contents)
    if args.platform != 'openshift':
        openshift_install.refuse_other_platform(state)
    provider = args.provider
    if args.platform == 'konflux':
        konflux_runtime_install.lock_state(state, stack)
        provider = konflux_runtime_install.select_provider(provider, state, args.cluster)
        if args.configure_prepared:
            import prepared_configuration
            return prepared_configuration.install_prepared(args,state,binaries,provider,execution_values)
        if args.command == 'local' and ((state / 'bootstrap-preparation.json').exists() or (state / 'bootstrap-preparation.json').is_symlink()):
            raise ValueError('Prepared runtime remains paused; use explicit --configure-prepared with reviewed inputs; never delete preparation custody for ordinary reconciliation')
        pause_journal = state / 'runtime-upgrade-pause.json'
        if args.command == 'local' and (pause_journal.exists() or pause_journal.is_symlink()):
            import build_foundation_install
            record = build_foundation_install.bounded_json(pause_journal, 16 * 1024 * 1024)
            if not isinstance(record, dict):
                raise ValueError('Unknown runtime-upgrade pause journal; preserve upgrade custody')
            if record.get('version') != 'ai-sdlc.runtime-upgrade-pause/v1':
                raise ValueError('Unknown runtime-upgrade pause journal; preserve upgrade custody')
            if record.get('phase') != 'paused':
                raise ValueError('Runtime-upgrade pause intent is incomplete; preserve its journal and reconcile through ./install.sh runtime-upgrade')
            # The journal is retained as custody after its recorded transition
            # resumes the runtime; the installation report is the release signal.
            try:
                released = build_foundation_install.bounded_json(state / 'installation.json', 2 * 1024 * 1024).get('runtimePaused') is False
            except (ValueError, OSError):
                released = False
            if not released:
                raise ValueError('Runtime remains paused by a runtime-upgrade journal; resume only through the recorded ./install.sh runtime-upgrade transition or recover-original, never by reapplying local')
    if provider == 'auto':
        provider = next((p for p in ('docker', 'podman') if shutil.which(p)), None)
    if not provider or not shutil.which(provider):
        raise ValueError('Install Docker or Podman, then rerun; the installer does not change host privileges.')
    run([provider, 'info'], stdout=subprocess.DEVNULL)
    resources_report = None
    if resources is not None and args.command == 'local':
        # Before any effect: no throwaway container, host change or cluster yet.
        resources_report = resource_preflight(provider, binaries['kind'], args.cluster, state, resources,
                                              resource_mode, resource_margin)
    if delivery and args.command == 'local':
        # The pinned migrator's strict manifest validation (delivery included)
        # before any cluster, Secret or chart effect, with a throwaway policy
        # for the same scope; nothing it generates is kept or printed.
        lock = image_lock(args.images)
        migrator = lock['image']['repository'] + '@' + lock['migrator']['digest']
        project_install.compile_installation(run, provider, migrator,
                                             identity_material(provider, migrator, args.repository, args.environment)['policy'],
                                             project_manifest)
    openshift = args.platform == 'openshift'
    if args.command == 'local' and not openshift:
        host_prerequisites(args.configure_host)
    env = dict(os.environ, KIND_EXPERIMENTAL_PROVIDER=provider)
    kind = binaries['kind']
    if openshift:
        # An existing cluster: no kind lifecycle, node runtime or kind context.
        kubeconfig, kubectl, cluster_uid, created = openshift_install.connect(run, binaries, state, args)
        kube_context = args.context
    else:
        kubeconfig = state / 'kubeconfig'
        kube_context = 'kind-' + args.cluster
        clusters = run([kind, 'get', 'clusters'], env=env, capture_output=True).stdout.splitlines()
        marker = state / ('konflux-ownership.json' if args.platform == 'konflux' else 'ownership.json')
        if args.platform == 'konflux' and args.cluster not in clusters:
            raise ValueError('Recorded Konflux cluster is absent; refusing recreation')
        if args.cluster in clusters and not marker.exists():
            raise ValueError('Cluster already exists without this installer ownership record; choose a different --cluster.')
        if args.command in ('status', 'credentials', 'sandbox') and args.cluster not in clusters:
            raise ValueError('The requested local cluster does not exist')
        created = args.cluster not in clusters
        if created and args.shared_storage and not args.workers:
            # A new single-node cluster could never gain the mount or workers.
            raise ValueError('--shared-storage needs workers')
        if created and node_resources is not None and args.command == 'local':
            # Refuse an impossible budget before creating anything.
            tekton_quotas, node_budget = capacity(args.workers or 0)
        if created:
            config = LOCAL / 'kind.yaml'
            if args.workers:
                # kind.yaml plus the workers; written beside the kubeconfig.
                shared_dir = None
                if args.shared_storage:
                    import shared_storage
                    # Only the installing user can reach the shared caches on the host.
                    shared_dir = state / 'shared'
                    shared_storage.ensure_host_dir(shared_dir)
                config = state / 'kind-cluster.yaml'
                config.write_text(kind_nodes.cluster_config(args.workers, shared_dir))
            with kind_nodes.create_env(env, provider, node_resources) as create_env:
                run([kind, 'create', 'cluster', '--name', args.cluster, '--config', config,
                     '--kubeconfig', kubeconfig, '--wait', args.timeout], env=create_env)
        run([kind, 'export', 'kubeconfig', '--name', args.cluster, '--kubeconfig', kubeconfig], env=env)
        kubeconfig.chmod(0o600)
        kubectl = [binaries['kubectl'], '--kubeconfig', kubeconfig, '--context', kube_context]
        cluster_uid = run(kubectl + ['get', 'namespace', 'kube-system', '-o', 'jsonpath={.metadata.uid}'], capture_output=True).stdout.strip()
        if created:
            if not cluster_uid:
                raise ValueError('Cannot establish the created cluster identity')
            marker.write_text(json.dumps({'cluster': args.cluster, 'provider': provider, 'clusterUID': cluster_uid}) + '\n')
        elif args.platform == 'konflux':
            konflux_runtime_install.verify_cluster(run, kubectl, state, args.cluster, provider, cluster_uid)
        else:
            check_ownership(marker, args.cluster, provider, cluster_uid)

    # The in-cluster layer of the unbound gate (#1757 S5), before any apply:
    # the authority ConfigMap of an unbound installation refuses every
    # changing run but a connect's (rotation), even when the local served
    # record (local_gate) is lost. configure_identities checks it again.
    reader = None
    if COMMAND_EFFECTS.get(args.command) == WRITES:
        live_authority = read_resource(kubectl, 'configmap', 'ai-sdlc-authority')
        install_repository_rotate.refuse_unbound_cluster(live_authority, rotation)
        reader = SimpleNamespace(
            state=state, run=run, kubectl=kubectl, provider=provider,
            helm=[binaries['helm'], '--kubeconfig', str(kubeconfig), '--kube-context', kube_context],
            database=install_repository_rotate.database(kubectl))
        if rotation is not None:
            # A repository connect's barrier (#1757 S7c V1): its cluster
            # marker and database token, before any apply.
            rotation.barrier(reader, 'identities')
        # The delivery gate's cluster half (#1757 S3), before any apply: a
        # non-home repository's delivery rests on its allowlist entry as the
        # database chain records it, and on no collision in the shared
        # namespace (its offline half ran in local_gate).
        install_repository_rotate.delivery_gate(state, args, rotation, reader, cluster_uid, delivery_contents,
                                                live_authority)

    # The derived production link, read on every install once the cluster is
    # known to be ours: the address changes when the cluster is recreated,
    # so a recorded URL would go stale. Read before any namespace, Secret or
    # identity is configured, so an unreadable address refuses first.
    production_url = None
    if production_source and args.command == 'local':
        production_url = derived_production_url(control_plane_address(kubectl, args.cluster), production_source)
        print(json.dumps({'productionUrl': {'source': 'derived', **production_source, 'url': production_url}}),
              file=sys.stderr)

    nodes = None

    def reconcile_nodes():
        nonlocal nodes, tekton_quotas, node_budget
        # kind cannot add or remove nodes: a reinstall keeps its topology.
        nodes = kind_nodes.topology(run, provider, kind, args.cluster, env)
        if args.workers is not None and len(nodes['workers']) != args.workers:
            raise ValueError('The cluster has %d workers; kind cannot change that, so use another --cluster'
                             % len(nodes['workers']))
        # Shared storage is a mount fixed at creation, like the workers.
        # The host directory comes from the node mounts, not from this run's
        # state path (which follows XDG_STATE_HOME or HOME).
        nodes['sharedSource'] = kind_nodes.shared_source(
            run, provider, [nodes['controlPlane']] + nodes['workers']) if nodes['workers'] else None
        nodes['shared'] = nodes['sharedSource'] is not None
        if args.shared_storage and not nodes['shared']:
            raise ValueError('The cluster was created without --shared-storage; kind cannot add the mount, so use '
                             'another --cluster')
        # The budget covers both the quotas in the cluster and any requested
        # change, so it holds before, during and after this reconciliation,
        # and whether or not this run reapplies Tekton CI. Sandboxed pods are
        # counted when this run installs the offline runtime or it exists.
        installed = tekton_ci_install.installed_pod_quotas(run, kubectl)
        sandboxed = (args.command == 'sandbox' or args.profile in ('candidate', 'verification') or bool(run(
            kubectl + ['get', 'runtimeclass', 'ai-sdlc-offline', '--ignore-not-found', '-o', 'name'],
            capture_output=True).stdout.strip()))
        # A default keeps a larger limit already on a node: budget against
        # the smallest limit the nodes will actually have.
        names = [nodes['controlPlane']] + nodes['workers']
        limit = kind_nodes.effective_limit(run, provider, args.cluster, kind, env, node_resources, names)
        lowering = kind_nodes.lowers_limit(run, provider, names, node_resources)
        running = tekton_ci_install.installed_pod_quotas(run, kubectl, used_only=True)
        quotas, node_budget = capacity(len(nodes['workers']), installed, sandboxed, limit, lowering, running,
                                       nodes['shared'])
        if args.command == 'local':
            tekton_quotas = quotas
        for worker in nodes['workers']:
            current = kind_nodes.inspect(run, provider, worker)['pidsLimit']
            target = kind_nodes.target_limit(current, node_resources)
            if current is None or target < current:
                kind_nodes.admitted_pods_fit(run, kubectl, worker, target)
        # Set on creation and reconciled on every later install: podman's
        # default node pid limit (2048) is too small (#859).
        report = kind_nodes.apply_cluster(run, provider, args.cluster, kind, env, node_resources, nodes)
        if nodes['shared']:
            import shared_storage
            # Re-checked on every run: a loosened host directory is repaired.
            print(json.dumps({'sharedStorageHostDirectory': shared_storage.ensure_host_dir(nodes['sharedSource'])}),
                  file=sys.stderr)
            print(json.dumps({'sharedStorage': shared_storage.configure(run, kubectl, args.timeout)}), file=sys.stderr)
            kind_nodes.schedule(run, kubectl, nodes, shared=True)
        else:
            kind_nodes.schedule(run, kubectl, nodes, kind_nodes.ci_worker(run, kubectl, nodes))
        if nodes['workers']:
            import offline_runtime
            # The scheduler's per-worker pod cap follows each worker's limit
            # on every install, not only after ./install.sh sandbox.
            limits = {r['node']: r['pidsLimit'] for r in report}
            for worker in nodes['workers']:
                offline_runtime.reconcile_max_pods(kubectl, provider, args.cluster, worker, limits[worker])
        addresses = kind_nodes.node_addresses(run, provider, [nodes['controlPlane']] + nodes['workers'],
                                              required=bool(nodes['workers']))
        print(json.dumps({'nodeResources': report}), file=sys.stderr)
        # Pods leave through SNAT to their node's address; a host service that
        # allowlists clients (the local model service) must allow each one.
        print('Kind node addresses to allow in host services that allowlist clients: '
              + ', '.join(str(addresses[n]) + ' (' + n + ')' for n in sorted(addresses)), file=sys.stderr)
        return {'nodes': report, 'addresses': addresses}
    node_report = None
    storage_options.check_reinstall(run, kubectl, NAMESPACE, args, created)
    if args.command == 'local' and not openshift and args.storage_class:
        storage_options.require_classes(run, kubectl, [('--storage-class', args.storage_class)])
    if args.command == 'local' and execution_values is not None:
        candidate_install.require_runtime_class(kubectl, args.runtime_class)
        if getattr(args, 'repair_budget', None) is None:
            # The per-kind default (issue #1876) applies to a first
            # installation; a reconciliation that omits --repair-budget keeps
            # the recorded budget, so its profile digest never changes.
            repair_budget_report = candidate_install.keep_recorded_repair_budget(kubectl, execution_values)
        if sandbox_tool_default:
            # The Kata default (#1194) applies to a first installation; a
            # reconciliation that omits --generation-tool-seconds keeps the
            # recorded window, as every omitted budget field does.
            seconds = candidate_install.keep_recorded_tool_seconds(kubectl, execution_values, generation_tools)
            if seconds != generation_tools[1]:
                generation_tools = (generation_tools[0], seconds)
                generator_tools_report['seconds'] = seconds
                generator_tools_report.pop('warning', None)
                warning = candidate_install.tool_room_warning(
                    json.loads(execution_values['candidate']['configJSON'])['profile'], seconds)
                if warning:
                    generator_tools_report['warning'] = warning
        candidate_install.require_unchanged_tool_budget(kubectl, execution_values)
    if not created and args.platform == 'konflux':
        konflux_runtime_install.namespace(run, kubectl, state, cluster_uid, create=args.command == 'local')
        if args.command != 'status':
            konflux_runtime_install.require_frozen(run, kubectl)
    if args.command == 'status':
        run(kubectl + ['get', 'deployments,statefulsets,pods,pvc', '-n', NAMESPACE])
        config = read_resource(kubectl, 'configmap', 'ai-sdlc-config')
        mode = (config or {}).get('data', {}).get('AI_SDLC_RUNTIME_MODE', 'unknown')
        print('Installation mode: ' + mode + '. Autonomous issue-to-production delivery: unavailable.')
        # The bound repository and the local rotation record (#1644); the
        # database's connection history is ./install.sh repository status.
        import install_repository_rotate
        authority = read_resource(kubectl, 'configmap', 'ai-sdlc-authority') or {}
        try:
            served = json.loads(authority.get('data', {}).get('policy.json', '{}')).get('repository')
        except ValueError:
            served = None
        print(json.dumps({'repository': install_repository_rotate.binding_summary(state, served, authority)}, indent=2))
        if args.tekton_ci:
            observation = (tekton_ci_install.observe_openshift(run, kubectl) if openshift
                           else tekton_ci_install.observe(run, kubectl))
            print(json.dumps({'tektonCI': observation}, indent=2))
            return 0 if observation['ready'] else 1
        return 0
    if args.command == 'credentials':
        policy = read_resource(kubectl, 'configmap', 'ai-sdlc-authority')
        if (policy is None or policy.get('metadata', {}).get('annotations', {}).get('ai-sdlc.io/cluster-uid') != cluster_uid
                or json.loads(policy.get('data', {}).get('policy.json', '{}')).get('repository') != args.repository):
            raise ValueError('Install matching repository authority before configuring credentials')
        report = configure_github_client(kubectl, cluster_uid, args.repository, args.refresh_github_credential)
        if args.external_review_repair:
            report['publicationPullRequestWriteVerified'] = verify_publication_pull_request_write(kubectl, cluster_uid, args.repository)
        print(json.dumps(report, indent=2))
        return 0
    if args.command == 'sandbox':
        import offline_runtime
        policy = read_resource(kubectl, 'configmap', 'ai-sdlc-authority')
        scope = json.loads((policy or {}).get('data', {}).get('policy.json', '{}'))
        if (policy is None or policy.get('metadata', {}).get('annotations', {}).get('ai-sdlc.io/cluster-uid') != cluster_uid
                or scope.get('repository') != args.repository or scope.get('environment') != args.environment):
            raise ValueError('Install matching authority scope before configuring the offline runtime')
        if node_resources is not None:
            reconcile_nodes()
        lock = image_lock(args.images)
        result = offline_runtime.install(kubectl, provider, kind, args.cluster, cluster_uid,
                                         cache / 'offline-runtime',
                                         lock['image']['repository'] + '@' + lock['components']['worker']['digest'])
        (state / 'offline-runtime.json').write_text(json.dumps(result, indent=2) + '\n')
        print(json.dumps(result, indent=2))
        return 0
    # kind's node readiness alone does not establish service networking or
    # dynamic storage. Fail here before consuming the bounded migration window.
    pipelines_configuration = None
    intake_endpoints = None
    if args.vulnerability_intake:
        # Read-only and before any change: the intake namespace is absent or
        # ours, and the scheduler's API endpoints.
        import vulnerability_intake_install
        intake_endpoints = vulnerability_intake_install.preflight(run, kubectl, cluster_uid)
    if openshift:
        openshift_install.preflight(run, kubectl, sandbox=args.profile in ('candidate', 'verification'), runtime_class=runtime_class,
                                    **{k: v for k, v in (('storage_class', args.storage_class),
                                                         ('shared_storage_class', args.shared_storage_class)) if v})
        # Informational (#1168): either answer works, the controller falls
        # back to SPDY when the API server cannot translate WebSocket exec.
        print(json.dumps({'execProtocol': openshift_install.exec_protocol(run, kubectl)}), file=sys.stderr)
        if args.tekton_ci and args.command == 'local':
            # Before any change (#1170): the installer's own writes into
            # ai-sdlc-ci pass the CI admission policies only as an
            # administrator they exempt.
            admin_identity = tekton_ci_install.require_admin_identity(
                run, kubectl, tekton_ci_install.installer_openshift_options(args)['admin_groups'],
                kubeconfig=args.kubeconfig, context=args.context,
                admin_users=tekton_ci_install.installer_openshift_options(args)['admin_users'])
            print(json.dumps({'administratorIdentity': admin_identity}), file=sys.stderr)
        if args.tekton_ci:
            # Before any change of the installation: the catalog's RuntimeClass
            # and placement, then the OpenShift Pipelines operator's Tekton
            # (installed and hardened; the gaps are named). The TektonConfig
            # is patched only with --configure-openshift-pipelines, as the last
            # check, and is not rolled back if a later step fails.
            catalog_options = tekton_ci_install.installer_openshift_options(args)
            tekton_ci_install.openshift_ci_preflight(run, kubectl, catalog_options['runtime_class'],
                                                     catalog_options['node_selector'])
        if registry_selection and registry_selection['mode'] == 'internal':
            # The delivery controller never follows a blob redirect.
            delivery_registry.internal_preflight(run, kubectl)
        if args.tekton_ci:
            if args.configure_openshift_pipelines:
                pipelines_configuration = tekton_ci_install.configure_openshift_pipelines(run, kubectl)
            tekton_ci_install.openshift_pipelines_preflight(run, kubectl, kubeconfig=args.kubeconfig, context=args.context)
        if execution_values is not None:
            # Quota headroom for the class's pod overhead (Kata declares one).
            overhead = openshift_install.pod_overhead(run, kubectl, runtime_class)
            if overhead:
                execution_values.setdefault('sandbox', {'runtimeClassName': runtime_class})['podOverhead'] = overhead
    else:
        run(kubectl + ['wait', '--for=condition=Ready', 'pods', '--all', '-n', 'kube-system',
                       '--timeout', args.timeout])
        run(kubectl + ['rollout', 'status', 'deployment/local-path-provisioner',
                       '-n', 'local-path-storage', '--timeout', args.timeout])
        if node_resources is not None:
            node_report = reconcile_nodes()
    bridge_report = None
    if args.command == 'local' and model_gateway and node_report and not args.configure_prepared:
        # The local bridge service must admit the new node addresses before
        # the gateways start (#1125): update its allowlist when the operator
        # passed --bridge-config, and check from each node either way.
        import candidate_install
        upstream = model_gateway.get('upstream') or {}
        bridge_report = install_model_bridge.reconcile_clients(
            run, provider, node_report['addresses'], upstream.get('url'),
            candidate_install.read_upstream_credential(args.model_credential_file)
            if args.model_credential_file is not None else None,
            args.bridge_config, needs_credential=bool(upstream.get('credentialSecret')))
        if bridge_report is not None:
            print(json.dumps({'modelBridge': bridge_report}), file=sys.stderr, flush=True)
    if args.platform != 'konflux':
        run(kubectl + ['apply', '-f', LOCAL / 'namespace.yaml'])
    repository_manager_report = None
    if in_cluster_manager:
        # The pod mounts its admin Secret, so the namespace (adopted by the
        # chart) and the Secret precede the chart; the scheduler check
        # refuses before either when no node can hold the pod.
        repository_manager_report = {
            'schedule': repository_manager_install.require_schedulable(run, kubectl),
            'namespace': repository_manager_install.ensure_namespace(run, kubectl),
            'adminSecret': repository_manager_install.ensure_admin_secret(run, kubectl, cluster_uid)}
    if build_bundle is not None:
        build_runtime_install.preflight(run, kubectl, provider, args.cluster, image_lock(args.images), build_bundle)
    if args.github_auth == 'gh-cli':
        configure_github_client(kubectl, cluster_uid, args.repository, args.refresh_github_credential)
    intake_values = None
    if args.profile in ('shadow', 'candidate', 'verification'):
        intake_values = shadow_intake_config(kubectl, cluster_uid, args.repository)
    # Bootstrap secret boundary: values refer to a Secret, never its contents.
    # An existing Secret is reused unchanged, including on repeat installs.
    result = run(kubectl + ['get', 'secret', 'ai-sdlc-postgres-app', '-n', NAMESPACE,
                            '--ignore-not-found', '-o', 'name'], capture_output=True)
    if not result.stdout.strip():
        password = secrets.token_urlsafe(48)
        secret = {'apiVersion': 'v1', 'kind': 'Secret', 'metadata': {
            'name': 'ai-sdlc-postgres-app', 'namespace': NAMESPACE,
            'labels': {'app.kubernetes.io/part-of': 'ai-sdlc'}}, 'type': 'Opaque',
            'stringData': {'password': password,
                           'uri': 'postgresql://ai_sdlc:' + password + '@ai-sdlc-postgres:5432/ai_sdlc?sslmode=disable'}}
        run(kubectl + ['create', '-f', '-'], input=json.dumps(secret), stdout=subprocess.DEVNULL)
    if args.merge:
        import github_merge_install
        native_policy = github_merge_install.reconcile(state, args.repository)
        if project_manifest is not None:
            project_install.require_ruleset(project_manifest, native_policy)
        execution_values['merge']['configJSON'] = json.dumps(native_policy, sort_keys=True)
    public_values = configure_identities(kubectl, provider, image_lock(args.images),
                                         cluster_uid, args.repository, args.environment,
                                         freeze=(args.profile == 'maintenance' if rotation is None else rotation.policy_freeze(args.profile == 'maintenance')), candidate=args.profile in ('candidate', 'verification'), verification=args.profile == 'verification', publication=bool(args.publication), merge=bool(args.merge), build=build_bundle is not None, review=bool(args.independent_review),
                                         project_manifest=project_manifest, flow_console=bool(args.flow_console),
                                         # CI-failure repair derives its round through the same
                                         # repair-external-review grant (docs/operations/ci-failure-repair.md).
                                         external_review=bool(args.external_review_repair or getattr(args, 'ci_failure_repair', None)),
                                         delivery_namespace=delivery['namespace'] if delivery else None,
                                         rotation=rotation)
    if rotation is not None:
        # Phase 4 of the rotation is done; the release keeps intake paused
        # until the rotation verifies the new revision (phase 6).
        rotation.identities(public_values['authority']['policyJSON'])
    # Only with --storage-class: default values, and so renders, are unchanged.
    public_values.update(storage_options.chart_values(args))
    if dependency_proxy is not None:
        public_values['dependencyProxy'] = dependency_proxy
    if in_cluster_manager:
        public_values['repositoryManager'] = repository_manager_install.values(repository_manager)
    if dependency_overlay:
        # Only with the option: default values, and so renders, are unchanged.
        public_values['dependencyOverlay'] = dependency_overlay_install.values(dependency_overlay, storage_options.shared_class(args, bool(nodes and nodes.get('shared'))))
    if dependency_cache_auto:
        # Only with the option: default values, and so renders, are unchanged.
        public_values['dependencyCacheAuto'] = dependency_cache_auto_install.values(dependency_cache_auto, storage_options.shared_class(args, bool(nodes and nodes.get('shared'))))
    if delivery:
        # Only with the option: default values, and so renders, are unchanged.
        # Values name the image only; the credential stays in its Secret.
        public_values['delivery'] = {'enabled': True, 'digest': delivery_digest, **delivery_registry.chart_values(registry_selection),
                                     # The image pipeline's build-test runs in the
                                     # class the CI admission policy admits: the
                                     # installation's (#1172); kind keeps the
                                     # chart default, so its renders are unchanged.
                                     **({'runtimeClass': runtime_class} if runtime_class != 'ai-sdlc-offline' else {})}
        if repository_manager_install.refresh_allowed(repository_manager):
            # With a repository manager the controller refreshes the shared
            # Maven cache (maven-dependencies through the manager) before it
            # packages a merge that changed dependency key files. An external
            # manager qualifies only with pinned egress networks.
            public_values['delivery']['dependencyRefresh'] = True
        if 'approval' in delivery:
            # Only with the option: default values, and so renders, are unchanged.
            public_values['delivery']['approval'] = delivery['approval']
    if args.flow_console:
        # Values name the image only; the credential stays in its Secret.
        public_values['console'] = {'enabled': True, 'digest': console_digest,
                                    **console_options(args, delivery, production_url)}
    if intake_values is not None:
        public_values['intake'] = intake_values
    if args.profile in ('candidate', 'verification'):
        import candidate_install
        import offline_runtime
        lock = image_lock(args.images)
        execution_values["candidate"]["credentialRevision"] = candidate_install.model_credentials(
            kubectl, cluster_uid, args.codex_auth_file, args.refresh_model_credential,
            model_upstream=execution_values.get('modelGateway') if args.model_upstream is not None else None,
            upstream_credential_file=args.model_credential_file)
        if args.independent_review:
            candidate_install.review_credentials(kubectl, cluster_uid)
        # Verification and review read source with the installation's
        # repository-scoped read credential when the administrator supplied
        # one; otherwise they stay anonymous (rendering unchanged).
        if args.profile == 'verification':
            candidate_install.apply_source_credential(execution_values, kubectl, cluster_uid, args.repository)
        if args.publication:
            execution_values['publication']['credentialRevision'] = configure_publication_client(kubectl, cluster_uid, args.repository, args.github_auth, args.refresh_github_credential, project_manifest=project_manifest, external_review=bool(args.external_review_repair or getattr(args, 'ci_failure_repair', None)), admission_feedback=bool(getattr(args, 'admission_feedback', None)))
        if not openshift:
            offline_runtime.install(kubectl, provider, kind, args.cluster, cluster_uid, cache,
                                    lock['image']['repository'] + '@' + lock['components']['worker']['digest'])
        execution_values['candidate']['apiServerCIDRs'] = candidate_install.api_cidrs(kubectl)
        public_values.update(execution_values)
    if console_route is not None:
        # Only with --console-route; the cookie Secret is named, never read.
        import candidate_install
        public_values['console'].update(console_route_options.local_values(
            console_route, public_values, lambda: candidate_install.api_cidrs(kubectl)))
    if build_bundle is not None:
        public_values['build'] = build_runtime_install.values(provider, image_lock(args.images), build_bundle, public_values, intake_values)
    def install_tekton_ci():
        if openshift:
            # The OpenShift Pipelines operator provides Tekton: nothing
            # upstream is downloaded or applied (#1141 O10).
            return tekton_ci_install.install_openshift(
                run, kubectl, cluster_uid, args.tekton_ci_repository or [args.repository.lower()], tekton_quotas,
                **tekton_ci_install.installer_openshift_options(args),
                repository_manager=repository_manager_install.task_selection(repository_manager),
                delivery_registry_selection=registry_selection, kubeconfig=args.kubeconfig, context=args.context,
                **({'cache_storage_class': args.shared_storage_class} if args.shared_storage_class else {}),
                **({'workspace_class': args.storage_class} if args.storage_class else {}))
        return tekton_ci_install.install(run, kubectl, cluster_uid, tekton_ci_install.cache_dir(), args.timeout,
                                         args.tekton_ci_repository or [args.repository.lower()],
                                         tekton_quotas,
                                         kind_nodes.tekton_pod_template(nodes['shared']) if nodes and nodes['workers'] else None,
                                         kind_nodes.SHARED_CLASS if nodes and nodes.get('shared') else None,
                                         repository_manager_install.task_selection(repository_manager),
                                         **({'delivery_registry_selection': registry_selection}
                                            if registry_selection and registry_selection['mode'] != 'zot' else {}),
                                         **({'workspace_class': args.storage_class} if args.storage_class else {}))
    tekton_ci = None
    if generation_tools is not None or delivery or dependency_overlay or dependency_cache_auto:
        # The chart grants the execution controller (generator tools), the
        # delivery controller or the verifier and the overlay or cache sealer
        # (the dependency overlay, the automated cache refresh) their Roles
        # in ai-sdlc-ci.
        # Tekton CI, with the namespace, quotas and the admission policies
        # that limit what that Role can create, update or delete, is installed
        # first, so the grant never exists without them; a Tekton failure then
        # stops before the chart changes the runtime.
        tekton_ci = install_tekton_ci()
    if delivery:
        # The chart renders the controller's Role and RoleBinding in the
        # delivery namespace; on a fresh cluster nothing else has created it.
        ensure_production_namespace(kubectl, delivery['namespace'])
    # The chart and value files this run renders, by content (#1757 S7c
    # N-a): stored, never rendered, so a later repository connect can pin
    # the chart the release was installed with.
    public_values['installer'] = {'chartTreeSHA': chart_tree_sha(args.platform, args.profile)}
    if rotation is not None:
        # Intake stays paused until the rotation verifies the new revision;
        # a restore admits only the recorded home binding (#1644).
        rotation.release(public_values)
    # This temporary Helm input contains public verification keys only. Helm
    # owns workloads and the policy ConfigMap; private data stays in Secrets.
    with tempfile.NamedTemporaryFile(mode='w', suffix='.json') as values:
        json.dump(generated_values(args.platform, public_values), values)
        values.flush()
        with explained_rollout(kubectl), gateway_fail_fast(kubectl, binaries['helm']):
            run([binaries['helm'], 'upgrade', '--install', 'ai-sdlc', CHART,
                 '--kubeconfig', kubeconfig, '--kube-context', kube_context,
                 '--namespace', NAMESPACE, *chart_value_files(args.platform, args.profile, args.images),
                 # Poll readiness during recovery rather than failing immediately
                 # on a Deployment's stale ProgressDeadlineExceeded condition.
                 '-f', values.name, '--wait=legacy', '--wait-for-jobs', '--timeout', args.timeout,
                 # An explicit bound (#1757 S7c N-b): a revision a later
                 # connect or rollback needs is pruned only past it.
                 '--history-max', str(HELM_HISTORY_MAX)])
    with explained_rollout(kubectl):
        run(kubectl + ['rollout', 'status', 'statefulset/ai-sdlc-postgres', '-n', NAMESPACE,
                       '--timeout', args.timeout])
        for name in list(COMPONENT_NAMES.values()) + (["verifier"] if args.profile == "verification" else []) + (["build-controller"] if build_bundle is not None else []):
            run(kubectl + ['rollout', 'status', 'deployment/ai-sdlc-' + name, '-n', NAMESPACE,
                           '--timeout', args.timeout])
    if args.flow_console:
        run(kubectl + ['rollout', 'status', 'deployment/' + CONSOLE_SERVICE, '-n', NAMESPACE,
                       '--timeout', args.timeout])
    else:
        # The migrator has run without the console entry: drop its URL Secret.
        remove_console_credential(kubectl, cluster_uid)
    if delivery:
        run(kubectl + ['rollout', 'status', 'deployment/' + DELIVERY_DEPLOYMENT, '-n', NAMESPACE,
                       '--timeout', args.timeout])
    else:
        # The migrator has run without the delivery entry: drop its URL Secret.
        remove_delivery_credential(kubectl, cluster_uid)
    lock = image_lock(args.images)
    network = network_probe.verify(kubectl, lock['image']['repository'] + '@' + lock['components']['worker']['digest'],
                                   namespace=prepared_probe_namespace(kubectl, cluster_uid) if openshift else None)
    worker_network = None
    if nodes and nodes['workers']:
        # The same conformance on the workers, where sandboxed pods run.
        worker_network = network_probe.verify(kubectl, lock['image']['repository'] + '@' + lock['components']['worker']['digest'],
                                              placement={'nodeSelector': {kind_nodes.ROLE_LABEL: kind_nodes.ROLE_SANDBOX},
                                                         'tolerations': [kind_nodes.toleration()]},
                                              # A fresh worker first pulls the probe image.
                                              ready_seconds=300)
    # Without generator tools, after the runtime is ready: a Tekton failure
    # leaves the runtime intact and the owned Tekton state in place for
    # reapplication.
    if args.tekton_ci and tekton_ci is None:
        tekton_ci = install_tekton_ci()
    if pipelines_configuration is not None:
        tekton_ci['openshiftPipelinesConfiguration'] = pipelines_configuration
    vulnerability_intake = None
    if args.vulnerability_intake:
        # After Tekton CI: its Tasks and Pipeline need the Tekton CRDs.
        import vulnerability_intake_install
        # A home that is not the genesis home references repository-scoped
        # Secret names; a repository set-home's run holds the CronJob
        # suspended, labels and journals what it creates (#1757 S8b).
        import install_repository_home
        intake_scope = install_repository_home.intake_scope(rotation, reader, args.repository)
        vulnerability_intake = vulnerability_intake_install.install(run, kubectl, cluster_uid, args.repository,
                                                                    args.vulnerability_intake_login, args.platform,
                                                                    intake_endpoints,
                                                                    **({'storage_class': args.storage_class}
                                                                       if args.storage_class else {}),
                                                                    **({'policy_document': intake_policy}
                                                                       if intake_policy is not None else {}),
                                                                    **intake_scope)
    if repository_manager:
        # After the chart (the Service's cluster IP) and Tekton CI (the
        # consumer namespace).
        url = (repository_manager_install.service_url(run, kubectl) if in_cluster_manager
               else repository_manager['url'])
        repository_manager_report = dict(repository_manager_report or {}, mode=repository_manager['mode'],
                                         consumerContract=repository_manager_install.publish_consumer_contract(
                                             run, kubectl, cluster_uid, repository_manager, url))
        if not in_cluster_manager and previous_repository_manager(state):
            # A switch from the in-cluster manager drops its admin Secret.
            repository_manager_report['removed'] = repository_manager_install.remove(run, kubectl, cluster_uid,
                                                                                     contract=False)
    elif previous_repository_manager(state):
        repository_manager_report = {'removed': repository_manager_install.remove(run, kubectl, cluster_uid)}
    # Last, once the chart (the verifier's cache sealer), Tekton CI (the
    # catalog pipeline) and the repository manager's consumer contract are in
    # place: the verifier namespace's MCS level, then the first fill of the
    # base cache, so the first verification finds it sealed (#1184) and
    # readable (#1200). A slow fill never fails the install unless
    # --dependency-cache-warm-required.
    verifier_mcs, dependency_cache_warm_report = verifier_mcs_then_warm(
        openshift, args.profile, lambda: openshift_install.align_verifier_mcs(run, kubectl),
        (lambda: dependency_cache_warm.after_install(
            run, kubectl, project_manifest, public_values['dependencyCacheAuto'], dependency_cache_warm_options,
            platform=args.platform, storage_class=args.storage_class)) if dependency_cache_warm_options else None)
    # After the warm fill, with Tekton CI: the repository readiness result the
    # doctor reports (#1332), read-only and never a failure of the install.
    repository_readiness = repository_readiness_report(kubectl, kubeconfig, kube_context) if tekton_ci else None
    report = {'cluster': args.cluster, 'platform': args.platform, 'namespace': NAMESPACE, 'provider': provider,
              'repository': args.repository, 'environment': args.environment,
              'configurationDigest': config_digest,
              'projectSHA256': json.loads(public_values['authority']['policyJSON']).get('projectSHA256', ''),
              'mode': args.profile, 'installationReady': True, 'deliveryEnabled': False, 'runtimePaused': False,
              'issueIntakeEnabled': args.profile in ('shadow', 'candidate', 'verification'),
              'candidateExecutionEnabled': args.profile in ('candidate', 'verification'),
              'independentVerificationEnabled': args.profile == 'verification',
              'independentReviewEnabled': bool(args.independent_review),
                          'publicationEnabled': bool(args.publication),
                          'mergeEnabled': bool(args.merge),
                          'buildEnabled': build_bundle is not None,
                          # Only with the option: default output is unchanged.
                          **({'flowConsoleEnabled': True} if args.flow_console else {}),
                          **({'externalReviewRepair': {'enabled': True, 'actors': args.external_review_actor,
                                                       'resolveNotApplicable': bool(args.external_review_resolve_not_applicable)}}
                             if args.external_review_repair else {}),
                          **({'ciFailureRepair': {'enabled': True, 'deadlineSeconds': CI_FAILURE_REPAIR_DEADLINE_SECONDS}}
                             if getattr(args, 'ci_failure_repair', None) else {}),
                          **({'admissionFeedbackEnabled': True} if getattr(args, 'admission_feedback', None) else {}),
                          **({'verificationRepairEnabled': True} if getattr(args, 'verification_repair', None) else {}),
                          **({'repairBudget': repair_budget_report} if repair_budget_report else {}),
                          **({'verificationDependencyMaintenanceEnabled': True}
                             if getattr(args, 'verification_dependency_maintenance', None) else {}),
                          **({'deliveryStation': dict(delivery, enabled=True)} if delivery else {}),
              'networkPolicyVerification': network,
              **({'workerNetworkPolicyVerification': worker_network} if worker_network else {}),
              **({'tektonCI': tekton_ci} if tekton_ci else {}),
              **({'vulnerabilityIntake': vulnerability_intake} if vulnerability_intake else {}),
              **({'generatorTools': generator_tools_report} if generation_tools else {}),
              **({'modelUpstreamProbe': model_probe_report} if model_probe_report else {}),
              # Only with --model-upstream-ca-file: the installed private CA
              # bundle's digest, so a rotation is visible (#1594).
              **({'modelUpstreamCA': install_model_upstream_ca.report(model_gateway['upstream']['caBundle'])}
                 if model_gateway and model_gateway['upstream'].get('caBundle') else {}),
              **({'modelBridge': bridge_report} if bridge_report else {}),
              **({'repositoryManager': repository_manager_report} if repository_manager_report else {}),
              **({'dependencyOverlay': public_values['dependencyOverlay']} if dependency_overlay else {}),
              **({'dependencyCacheAuto': public_values['dependencyCacheAuto']} if dependency_cache_auto else {}),
              **({'dependencyCacheWarm': dependency_cache_warm_report} if dependency_cache_warm_report else {}),
              **({'verifierMCS': verifier_mcs} if verifier_mcs else {}),
              **({'repositoryReadiness': repository_readiness} if repository_readiness else {}),
              **({'nodeResources': {'nodes': node_report['nodes'], 'pidBudget': node_budget,
                                    'controlPlane': nodes['controlPlane'], 'workers': nodes['workers'],
                                    **({'sharedStorage': True} if nodes.get('shared') else {}),
                                    'nodeAddresses': node_report['addresses']}} if node_report else {}),
              **({'hostResources': resources_report} if resources_report else {}),
              'images': image_lock(args.images)}
    (state / 'installation.json').write_text(json.dumps(report, indent=2) + '\n')
    print(json.dumps(report, indent=2))
    if args.flow_console:
        # One line, no credential: the Service is ClusterIP and the policy
        # admits no peer by default, so port-forward is the access path.
        print('Flow console: kubectl --kubeconfig ' + str(kubeconfig) + ' --context ' + str(kube_context)
              + ' -n ' + NAMESPACE + ' port-forward svc/' + CONSOLE_SERVICE + ' 8080:8091  (then open http://127.0.0.1:8080/)', file=sys.stderr)
    if repository_readiness:
        print(repository_readiness_line(repository_readiness), file=sys.stderr)
    if dependency_cache_warm_report:
        # Recorded above: the installation itself is complete.
        dependency_cache_warm.require(dependency_cache_warm_options, dependency_cache_warm_report)
    return 0


READINESS_LATER = ('readiness runs with the first eligible issue or within 30 minutes; run ./install.sh doctor '
                   'later')


def repository_readiness_report(kubectl, kubeconfig, kube_context, runner=None):
    """The doctor's repository-readiness check after an install (#1332):
    the same read-only check through the doctor's guard, as {status, reason,
    detail, remedy}. It never raises for a read failure (a warning instead)."""
    import install_doctor
    result = install_doctor.installed_repository_readiness(runner or run, kubectl, kubeconfig, kube_context)
    if result['reason'] == 'repository-readiness-unknown':
        result = dict(result, remedy=READINESS_LATER)
    return {k: result[k] for k in ('status', 'reason', 'detail', 'remedy')}


def repository_readiness_line(result):
    """One line for the operator: status, reason and the remedy if any."""
    return ('Repository readiness: ' + result['status'] + ' (' + result['reason'] + ')'
            + (': ' + result['remedy'] if result.get('remedy') else ''))


def verifier_mcs_then_warm(openshift, profile, align, warm):
    """The installer's last two cluster steps, in order: on OpenShift with the
    verification profile, give ai-sdlc-verifiers the MCS level of ai-sdlc-ci
    (openshift_install.align_verifier_mcs, #1200), so the sealed caches filled
    there are readable; then the warm fill when requested (warm, or None).
    Returns (verifier MCS report or None, warm report or None)."""
    verifier_mcs = align() if openshift and profile == 'verification' else None
    return verifier_mcs, (warm() if warm is not None else None)


@contextmanager
def explained_rollout(kubectl, runner=None):
    """A failed rollout (helm --wait or kubectl rollout status) is followed by
    the failing pods' waiting and termination reasons, read-only, instead of
    only Helm's "context deadline exceeded"; a model gateway whose startup
    benchmark failed is named (model-upstream-unavailable or
    model-benchmark-failed, #1103)."""
    try:
        yield
    except subprocess.CalledProcessError:
        states, reason = install_model_probe.rollout_failure(runner or run, kubectl, NAMESPACE)
        if states:
            print('Rollout failed; containers not ready in ' + NAMESPACE + ':', file=sys.stderr)
            for line in install_model_probe.rollout_summary(states, reason):
                print(line, file=sys.stderr)
        if reason is not None:
            raise ValueError('Rollout failed (' + reason + '): a model gateway never became ready; see the '
                             'container states above and ' + install_model_probe.DOCS) from None
        raise


GATEWAY_WATCH_SECONDS = 10
HELM_STOP_SECONDS = 60
HELM_RECOVERY_DOCS = 'docs/operations/model-gateway-adapters.md#model-upstream-availability'


def _children(binary, proc=Path('/proc')):
    """PIDs of this process's direct children running binary (read from
    /proc: never a process-name pattern that could match another process)."""
    found = []
    for entry in proc.iterdir() if proc.is_dir() else ():
        if not entry.name.isdigit():
            continue
        try:
            stat = (entry / 'stat').read_text()
            parent = int(stat[stat.rindex(')') + 2:].split()[1])
            argv0 = (entry / 'cmdline').read_bytes().split(b'\0', 1)[0].decode(errors='replace')
        except (OSError, ValueError, IndexError):
            continue
        if parent == os.getpid() and argv0 == str(binary):
            found.append(int(entry.name))
    return found


def stop_helm(binary, children=_children, kill=os.kill, sleep=time.sleep, grace=HELM_STOP_SECONDS):
    """Interrupt the running Helm child like Ctrl-C: Helm cancels the wait and
    records the release as failed, so the rerun upgrades it normally. Killed
    only when it has not exited after grace seconds."""
    pids = children(binary)
    for pid in pids:
        try:
            kill(pid, signal.SIGINT)
        except ProcessLookupError:
            pass
    waited = 0
    while waited < grace and any(pid in children(binary) for pid in pids):
        sleep(1)
        waited += 1
    for pid in pids:
        if pid in children(binary):
            try:
                kill(pid, signal.SIGKILL)
            except ProcessLookupError:
                continue
            print(('Helm did not stop within %d s and was killed: the release may stay pending-upgrade. If the rerun '
                   'reports "another operation (install/upgrade/rollback) is in progress", roll back to the last '
                   'deployed revision first (%s)') % (grace, HELM_RECOVERY_DOCS), file=sys.stderr)
    return pids


@contextmanager
def gateway_fail_fast(kubectl, helm, runner=None, interval=GATEWAY_WATCH_SECONDS, clock=time.time, stop=None):
    """While helm --wait runs, read the pods every interval seconds
    (read-only); when a model gateway terminates with model-upstream-unavailable
    after the wait started, interrupt Helm and report the gateway states at
    once instead of at the rollout deadline (#1125)."""
    since = clock()
    done = threading.Event()
    found = []

    def watch():
        while not done.wait(interval):
            try:
                result = (runner or run)(kubectl + ['get', 'pods', '-n', NAMESPACE, '-o', 'json'],
                                         capture_output=True, check=False, timeout=30)
                pods = (json.loads(result.stdout).get('items', [])
                        if result.returncode == 0 and (result.stdout or '').strip() else [])
            except (OSError, ValueError, AttributeError, subprocess.SubprocessError):
                continue
            failing = install_model_probe.fresh_unavailable(pods, since)
            if failing and not done.is_set():
                found.extend(failing)
                (stop or stop_helm)(helm)
                return

    watcher = threading.Thread(target=watch, name='gateway-fail-fast', daemon=True)
    watcher.start()
    try:
        yield found
    except subprocess.CalledProcessError:
        done.set()
        if not found:
            raise
        states, reason = install_model_probe.rollout_failure(runner or run, kubectl, NAMESPACE)
        print('Rollout stopped early: model gateway ' + ', '.join(sorted(set(found))) + ' cannot call the model ('
              + install_model_probe.REASON + '); containers not ready in ' + NAMESPACE + ':', file=sys.stderr)
        for line in install_model_probe.rollout_summary(states, reason or install_model_probe.REASON):
            print(line, file=sys.stderr)
        raise ValueError('Rollout failed (' + install_model_probe.REASON + '): a model gateway could not call the '
                         'configured model, so the installer stopped waiting; see the container states above and '
                         + install_model_probe.DOCS) from None
    finally:
        done.set()
        watcher.join(interval + 5)


# A DOCKER_HOST or CONTAINER_HOST endpoint on a local socket or descriptor.
LOCAL_RUNTIME_ENDPOINT = ('unix://', 'fd://')


def container_storage(provider, runner=None):
    """The container runtime's storage root, where kind node images and
    node-local volumes live; None when the runtime does not report it, or
    when its endpoint is remote (a DOCKER_HOST or CONTAINER_HOST that is no
    local socket): the reported path is on the daemon's host, not on this
    filesystem. runner defaults to run (the doctor passes its read-only
    runner)."""
    endpoint = os.environ.get('DOCKER_HOST' if provider == 'docker' else 'CONTAINER_HOST', '')
    if endpoint and not endpoint.startswith(LOCAL_RUNTIME_ENDPOINT):
        return None
    template = '{{.Store.GraphRoot}}' if provider == 'podman' else '{{.DockerRootDir}}'
    result = (runner or run)([provider, 'info', '--format', template], capture_output=True, check=False)
    root = result.stdout.strip() if result.returncode == 0 else ''
    return Path(root) if root.startswith('/') else None


def cluster_memory(provider, kind, cluster, env, runner=None):
    """MiB the running cluster's node containers use now, read-only from
    `stats`; None when it cannot be read."""
    run_ = runner or run
    names = run_([kind, 'get', 'nodes', '--name', cluster], env=env, capture_output=True, check=False)
    names = [n for n in names.stdout.split() if n.startswith(cluster + '-')] if names.returncode == 0 else []
    if not names:
        return None
    result = run_([provider, 'stats', '--no-stream', '--format', '{{.MemUsage}}', *names],
                  capture_output=True, check=False, timeout=60)
    lines = [line for line in result.stdout.splitlines() if line.strip()] if result.returncode == 0 else []
    used = [host_resources.parse_usage(line) for line in lines]
    if len(used) != len(names) or None in used:
        return None
    return int(sum(used))


def resource_preflight(provider, kind, cluster, state, resources, mode, margin):
    """The host resource check of local: before any effect; with enforce it
    refuses only a new cluster. A reinstall credits the memory the running
    cluster uses now (docs/operations/kind-node-resources.md)."""
    if mode == 'off':
        return host_resources.check(resources['selection'], resources['estimate'], None, mode, margin)
    env = dict(os.environ, KIND_EXPERIMENTAL_PROVIDER=provider)
    listed = run([kind, 'get', 'clusters'], env=env, capture_output=True, check=False)
    if listed.returncode != 0:
        print('Warning: kind could not list clusters; the host resource check assumes a new installation',
              file=sys.stderr)
        creating = True
    else:
        creating = cluster not in listed.stdout.splitlines()
    shared = resources['selection']['sharedStorage']
    host = host_resources.observe({'containerStorage': container_storage(provider),
                                   'caches': state / 'shared' if shared else None})
    used = None if creating else cluster_memory(provider, kind, cluster, env)
    return host_resources.check(resources['selection'], resources['estimate'], host, mode, margin, creating,
                                resources['nodeMemory'], used)


def previous_repository_manager(state):
    """Whether this cluster's last installation report records a repository
    manager selection, so omitting the option now removes what it created."""
    try:
        report = json.loads((state / 'installation.json').read_text())
    except (OSError, ValueError):
        return False
    return isinstance(report, dict) and isinstance(report.get('repositoryManager'), dict) \
        and 'mode' in report['repositoryManager']


def chart_value_files(platform, profile, images):
    """The committed `-f` value files of every runtime chart render and install,
    in Helm precedence order: the shared base, the profile, the platform values
    overlay and the image lock. Generated values follow them.

    The overlay (runtime/k8s/deploy/local/platforms/<platform>.yaml) is the
    only per-platform input. It replaces `--set openshift.enabled=true` and
    records the same supplied value, so `helm get values` of a release
    installed with either form re-renders identically (#1597 step 4)."""
    return ['-f', LOCAL / 'values.yaml', '-f', LOCAL / 'profiles' / (profile + '.json'),
            '-f', platform_overlay(platform), '-f', images]


# The Helm release history the installer keeps (#1757 S7c N-b).
HELM_HISTORY_MAX = 50


def chart_tree_files(platform, profile):
    """The files a runtime render reads besides the image lock and the
    generated values: the chart directory and the committed value files
    (chart_value_files), as paths relative to the checkout."""
    files = sorted(path for path in CHART.rglob('*') if path.is_file())
    files += [LOCAL / 'values.yaml', LOCAL / 'profiles' / (profile + '.json'), platform_overlay(platform)]
    return [path.relative_to(ROOT) for path in files]


def chart_tree_sha(platform, profile):
    """The SHA-256 over the chart directory and the committed value files a
    render of platform and profile reads: every relative path with the
    SHA-256 of its content, in order (installer.chartTreeSHA, #1757 S7c)."""
    entries = []
    for relative in chart_tree_files(platform, profile):
        entries.append(str(relative) + '\0' + digest((ROOT / relative).read_bytes()) + '\n')
    return digest(''.join(entries).encode())


def generated_values(platform, values):
    """values, refused if they set a key of the platform values overlay. The
    generated values follow the overlay, so such a key would silently override
    the platform's own value."""
    clash = sorted(set(platform_overlay_keys(platform)) & set(values))
    if clash:
        raise ValueError('Generated chart values must not set platform overlay keys: ' + ', '.join(clash))
    return values


def platform_overlay_keys(platform):
    """The top-level keys of a platform values overlay, read without a YAML
    library (the installer uses the standard library only): the unindented
    `key:` lines. A test checks they equal the YAML parser's keys."""
    return [match.group(1) for match in re.finditer(r'^([A-Za-z_][A-Za-z0-9_-]*):', platform_overlay(platform).read_text(), re.M)]


def platform_overlay(platform):
    """The committed platform values overlay of an installer --platform."""
    overlay = PLATFORMS / (platform + '.yaml')
    if not overlay.is_file():
        raise ValueError('No platform values overlay for ' + platform + ': ' + str(overlay))
    return overlay


def main(argv=None):
    with ExitStack() as stack:
        return _main(argv, stack)


if __name__ == '__main__':
    try:
        sys.exit(main())
    except (ValueError, OSError, subprocess.SubprocessError) as error:
        # Do not serialize process input (which can contain a Secret).
        print('Installation failed: ' + failure_message(error), file=sys.stderr)
        sys.exit(1)
