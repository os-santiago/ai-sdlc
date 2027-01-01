"""Real offline-runtime checks with native positive controls, never live work."""
import json
from pathlib import Path
import re
import secrets
import subprocess
import sys
import time

import network_probe

SCRIPT = Path(__file__).with_suffix('.js').read_text() + '\nmodule.exports.run();\n'
NETWORK_KEYS = {'tcp4', 'tcp6Mapped', 'udp4', 'udp6Mapped'}
LOCAL_KEYS = {'gvisor', 'loopback4', 'loopback6', 'nonRoot', 'capabilitiesDropped',
              'credentialMountsAbsent', 'rootReadOnly', 'workspaceWritable', 'externalInterfacesAbsent'}
# A whole probe is retried in a fresh namespace, at most ATTEMPTS times, and
# only while every failure is a launch failure: no denial was inferred.
ATTEMPTS = 3
BACKOFF_SECONDS = 10
FAILURE_CLASSES = ('timeout', 'pull', 'start', 'exit')
PULL_REASONS = {'ErrImagePull', 'ImagePullBackOff'}
START_REASONS = {'CreateContainerError', 'CreateContainerConfigError', 'RunContainerError',
                 'CrashLoopBackOff', 'ContainerCannotRun'}
START_EVENTS = {'FailedCreatePodSandBox', 'FailedCreatePodContainer', 'FailedKillPod', 'Failed'}
START_STDERR = ('container not found', 'is not running', 'unable to upgrade connection',
                'does not have a host assigned', 'cannot exec into a container')
EXIT_STDERR = re.compile(r'command terminated with exit code (\d+)')
# The fixture exits CONTROL_FAILED when a positive control (a check expecting
# 'reachable') cannot establish its verdict: retrying can never hide a denial.
CONTROL_FAILED = 3
PART_OF_LABEL = 'ai-sdlc-offline-conformance'


class ProbeLaunchError(ValueError):
    """A probe command failed before any denial could be inferred.

    Only this error is retried. Its class is one of FAILURE_CLASSES; command
    output is never copied into the message."""

    def __init__(self, summary, failure_class, exit_code=None, attempts=None):
        if failure_class not in FAILURE_CLASSES:
            raise AssertionError('Unbounded probe failure class')
        self.summary, self.failure_class, self.exit_code, self.attempts = summary, failure_class, exit_code, attempts
        detail = failure_class + ('' if exit_code is None else ' ' + str(exit_code))
        super().__init__(summary + '; no denial inferred (class: ' + detail
                         + ('' if attempts is None else '; attempts: ' + str(attempts)) + ')')

    def label(self):
        return self.failure_class + ('' if self.exit_code is None else ':' + str(self.exit_code))


def command_failure(stderr, returncode):
    """The bounded class of a failed kubectl call, from its exit and stderr.

    A command run inside a probe pod that exits by itself (code below 128)
    is a check that failed, for example the fixture refusing a writable root:
    a denial, never retried — unless the fixture marked it CONTROL_FAILED, a
    positive control whose failure can never hide a denial. A signal exit
    (128 and above) is a launch failure."""
    text = (stderr or '').lower()
    exited = EXIT_STDERR.search(text)
    if exited:
        code = int(exited.group(1))
        if code == CONTROL_FAILED:
            return 'exit', code
        if code < 128:
            raise ValueError('Offline runtime probe check failed inside the probe pod (exit code %d)' % code)
        return 'exit', code
    if 'timed out' in text or 'deadline exceeded' in text:
        return 'timeout', None
    if any(marker in text for marker in START_STDERR):
        return 'start', None
    return 'exit', returncode


def pod_failure(pods, events):
    """Refine a failed readiness wait from the probe pods' observed state."""
    reasons = set()
    for item in pods.get('items', []):
        status = item.get('status', {})
        if status.get('phase') == 'Failed':
            reasons.add('Failed')
        for container in status.get('containerStatuses', []) + status.get('initContainerStatuses', []):
            state = container.get('state', {})
            reason = state.get('waiting', {}).get('reason')
            if reason:
                reasons.add(reason)
            if state.get('terminated'):
                reasons.add('Terminated')
    if reasons & PULL_REASONS:
        return 'pull'
    if reasons & (START_REASONS | {'Failed', 'Terminated'}):
        return 'start'
    if any(event.get('reason') in START_EVENTS for event in events.get('items', [])):
        return 'start'
    return None


def kubectl_call(kubectl, timeout, summary):
    def call(args, value=None):
        try:
            result = subprocess.run([str(v) for v in kubectl] + args, text=True,
                                    input=json.dumps(value) if value is not None else None,
                                    capture_output=True, timeout=timeout)
        except subprocess.TimeoutExpired:
            # The context is kept: a timeout during cleanup after a denial
            # must still lead denial() to that denial.
            raise ProbeLaunchError(summary, 'timeout')
        if result.returncode:
            raise ProbeLaunchError(summary, *command_failure(result.stderr, result.returncode))
        return result.stdout
    return call


def wait_ready(call, namespace, timeout):
    """Wait for every probe pod; a failure is classified as pull, start or timeout."""
    try:
        call(['-n', namespace, 'wait', '--for=condition=Ready', 'pods', '--all', '--timeout=' + timeout])
    except ProbeLaunchError as error:
        try:
            refined = pod_failure(json.loads(call(['-n', namespace, 'get', 'pods', '-o', 'json'])),
                                  json.loads(call(['-n', namespace, 'get', 'events', '-o', 'json'])))
        except Exception:  # Best effort: the launch failure stands unrefined.
            refined = None
        if refined is None:
            raise
        raise ProbeLaunchError(error.summary, refined) from error


def denial(error):
    """The first non-launch exception in error's chain, if any.

    A cleanup command failing after a denial must not turn the denial into a
    retryable launch failure."""
    seen = set()
    while error is not None and id(error) not in seen:
        seen.add(id(error))
        if not isinstance(error, (ProbeLaunchError, subprocess.TimeoutExpired)):
            return error
        if error.__cause__ is not None:
            error = error.__cause__
        else:
            error = None if error.__suppress_context__ else error.__context__
    return None


def cleanup_call(call):
    """call() for cleanup. A failed cleanup stops verification rather than
    being retried, so that a later attempt cannot hide leftover resources."""
    def cleanup(args, value=None):
        try:
            return call(args, value)
        except ProbeLaunchError as error:
            denied = denial(error)
            if denied is not None:
                raise ValueError(str(denied) + '; probe cleanup also failed') from error
            raise ValueError('Offline runtime probe cleanup failed; temporary resources may remain (class: '
                             + error.label() + ')') from error
    return cleanup


def retried(attempt, attempts=ATTEMPTS, backoff=BACKOFF_SECONDS, sleep=time.sleep):
    """Run attempt() until it returns, a denial is inferred or attempts end.

    Returns the result and the failure labels of earlier attempts."""
    failures = []

    def message(error):
        # The denial message stands on its own; earlier classes stay recorded
        # so that a retried positive-control failure is never lost (#995).
        return str(error) + ('' if not failures else
                             '; earlier probe attempts failed (' + ', '.join(failures) + ')')

    for number in range(1, attempts + 1):
        try:
            return attempt(), failures
        except ProbeLaunchError as error:
            denied = denial(error)
            if denied is not None:
                raise ValueError(message(denied)) from error
            failures.append(error.label())
            if number == attempts:
                raise ProbeLaunchError(error.summary, error.failure_class, error.exit_code, attempts) from error
            delay = backoff * 2 ** (number - 1)
            print('Offline runtime probe attempt %d/%d failed (%s); no denial inferred, retrying in %ds'
                  % (number, attempts, error.label(), delay), file=sys.stderr, flush=True)
            sleep(delay)
        except ValueError as error:
            if failures:
                raise ValueError(message(error)) from error
            raise


def adopted_uid(call, args, name):
    """The uid of a probe resource whose create failed but may have committed.

    Looked up by name --ignore-not-found and adopted only when it carries the
    conformance label, so a retry never leaks it and a foreign namesake is
    never deleted. None confirms the resource is absent or not ours; a lookup
    that cannot answer raises instead, so an unconfirmed create stops
    verification rather than retrying over a possibly committed resource."""
    try:
        found = json.loads(call(args))
    except ProbeLaunchError as error:
        raise ValueError('Offline runtime probe create could not be confirmed; temporary resources may remain '
                         '(class: ' + error.label() + ')') from error
    except ValueError:
        return None
    metadata = found.get('metadata') if isinstance(found, dict) else None
    if not isinstance(metadata, dict) or metadata.get('name') != name:
        return None
    labels = metadata.get('labels')
    if not isinstance(labels, dict) or labels.get('app.kubernetes.io/part-of') != PART_OF_LABEL:
        return None
    uid = metadata.get('uid')
    return uid if isinstance(uid, str) and uid else None


def pod(namespace, name, image, runtime_class=None):
    value = network_probe.pod(namespace, name, image)
    spec = value['spec']
    spec.update(enableServiceLinks=False, activeDeadlineSeconds=300,
                volumes=[{'name': 'workspace', 'emptyDir': {'sizeLimit': '64Mi'}}])
    spec['securityContext']['fsGroup'] = 1000
    container = spec['containers'][0]
    container['resources']['limits'] = {'memory': '768Mi', 'cpu': '1', 'ephemeral-storage': '128Mi'}
    container['volumeMounts'] = [{'name': 'workspace', 'mountPath': '/workspaces'}]
    if name == 'server-a':
        container['command'] = ['node', '-e', SCRIPT, 'serve']
    if runtime_class:
        spec['runtimeClassName'] = runtime_class
    return value


def checked_network(raw, expected):
    result = json.loads(raw)
    if not isinstance(result, dict) or set(result) != NETWORK_KEYS or any(value != expected for value in result.values()):
        raise ValueError('Offline network probe did not establish the expected outcome')
    return result


def checked_local(raw):
    result = json.loads(raw)
    if not isinstance(result, dict) or set(result) != LOCAL_KEYS or any(value is not True for value in result.values()):
        raise ValueError('Offline sandbox local checks failed')
    return result


def verify(kubectl, image, runtime_class, attempts=ATTEMPTS, sleep=time.sleep):
    """verify_once(), retried only on launch failures with no denial inferred."""
    result, failures = retried(lambda: verify_once(kubectl, image, runtime_class), attempts, sleep=sleep)
    return dict(result, probeAttempts=len(failures) + 1, retriedFailureClasses=failures)


def verify_once(kubectl, image, runtime_class):
    namespace = 'ai-sdlc-offlinecheck-' + secrets.token_hex(6)
    uid = None
    observed_uid = None
    missing_class = 'ai-sdlc-missing-' + secrets.token_hex(6)
    missing_uid = None

    call = kubectl_call(kubectl, 110, 'Offline runtime probe command failed')

    def probe(name, mode, *args):
        return call(['-n', namespace, 'exec', name, '--', 'node', '-e', SCRIPT, mode, *args])

    try:
        try:
            created = json.loads(call(['create', '-f', '-', '-o', 'json'], {
                'apiVersion': 'v1', 'kind': 'Namespace', 'metadata': {'name': namespace,
                'labels': {'app.kubernetes.io/part-of': PART_OF_LABEL,
                           'pod-security.kubernetes.io/enforce': 'restricted'}}}))
            uid = created['metadata']['uid']
        except ProbeLaunchError:
            # A timed-out create may still have committed server-side: adopt
            # the namespace by name and label so the retry cannot leak it.
            uid = adopted_uid(call, ['get', 'namespace', namespace, '--ignore-not-found', '-o', 'json'], namespace)
            raise
        # Deliberately no NetworkPolicy: native connectivity is the positive
        # control, while the offline runtime must enforce its own boundary.
        for name in ('server-a', 'client', 'offline'):
            call(['create', '-f', '-'], pod(namespace, name, image, runtime_class if name == 'offline' else None))
        wait_ready(call, namespace, '90s')
        target = call(['-n', namespace, 'get', 'pod', 'server-a', '-o', 'jsonpath={.status.podIP}']).strip()
        checked_network(probe('client', 'network', target, 'reachable'), 'reachable')
        local = checked_local(probe('offline', 'local'))
        checked_network(probe('offline', 'network', target), 'unreachable')
        # Positive recheck prevents a dead server from being counted as a deny.
        checked_network(probe('client', 'network', target, 'reachable'), 'reachable')
        scc = call(['-n', namespace, 'exec', 'offline', '--', 'scc', '--version']).strip()
        if scc != '0.4.2':
            raise ValueError('Unexpected SCC version inside offline runtime')
        observed_uid = call(['-n', namespace, 'get', 'pod', 'offline', '-o', 'jsonpath={.metadata.uid}']).strip()
        if not observed_uid:
            raise ValueError('Offline probe Pod identity missing')
        try:
            missing = json.loads(call(['create', '-f', '-', '-o', 'json'], {
                'apiVersion': 'node.k8s.io/v1', 'kind': 'RuntimeClass',
                'metadata': {'name': missing_class,
                             'labels': {'app.kubernetes.io/part-of': PART_OF_LABEL}},
                'handler': missing_class}))
            missing_uid = missing['metadata']['uid']
        except ProbeLaunchError:
            # Same adoption as the namespace: a cluster-scoped RuntimeClass
            # committed before its timeout must not survive the retry.
            missing_uid = adopted_uid(call, ['get', 'runtimeclass', missing_class, '--ignore-not-found', '-o', 'json'],
                                      missing_class)
            raise
        call(['create', '-f', '-'], pod(namespace, 'missing-handler', image, missing_class))
        deadline = time.monotonic() + 30
        while True:
            missing_pod = json.loads(call(['-n', namespace, 'get', 'pod', 'missing-handler', '-o', 'json']))
            status = missing_pod.get('status', {})
            if status.get('phase') == 'Running' or any(
                    item.get('containerID') or item.get('state', {}).get('running')
                    or item.get('state', {}).get('terminated') for item in status.get('containerStatuses', [])):
                raise ValueError('Missing runtime unexpectedly started a container')
            events = json.loads(call(['-n', namespace, 'get', 'events',
                '--field-selector', 'involvedObject.uid=' + missing_pod['metadata']['uid'], '-o', 'json']))
            if any('no runtime for' in event.get('message', '') and missing_class in event.get('message', '')
                   for event in events['items']):
                break
            if time.monotonic() >= deadline:
                raise ValueError('Missing-handler fail-closed behavior was not established')
            time.sleep(1)
    finally:
        cleanup = cleanup_call(call)
        try:
            removed = network_probe.cleanup_namespace(cleanup, namespace, uid) if uid else False
        finally:
            if missing_uid:
                cleanup(['delete', '--raw', '/apis/node.k8s.io/v1/runtimeclasses/' + missing_class, '-f', '-'],
                     {'apiVersion': 'v1', 'kind': 'DeleteOptions', 'preconditions': {'uid': missing_uid}})
    return dict(local, nativePositiveControls=True, tcp4Blocked=True, udp4Blocked=True,
                tcp6MappedBlocked=True, udp6MappedBlocked=True, sccVersion=scc,
                observedPodUID=observed_uid, temporaryResourcesRemoved=removed,
                noNetworkPolicyRequired=True, missingHandlerFailsClosed=True)


def verify_nodes(kubectl, image, runtime_class, nodes, attempts=ATTEMPTS, sleep=time.sleep):
    """verify_nodes_once(), retried only on launch failures with no denial inferred."""
    result, failures = retried(lambda: verify_nodes_once(kubectl, image, runtime_class, nodes), attempts, sleep=sleep)
    return {'nodes': result, 'probeAttempts': len(failures) + 1, 'retriedFailureClasses': failures}


def verify_nodes_once(kubectl, image, runtime_class, nodes):
    """Run the sandbox's local checks once on each prepared node.

    verify() proves the network boundary with native positive controls once;
    this proves that every node can start a sandboxed pod: one offline pod
    pinned to each node by its hostname label, the same local checks, and the
    node the scheduler actually used."""
    namespace = 'ai-sdlc-offlinenodes-' + secrets.token_hex(6)
    uid = None

    call = kubectl_call(kubectl, 150, 'Offline runtime node probe command failed')

    results = {}
    try:
        try:
            created = json.loads(call(['create', '-f', '-', '-o', 'json'], {
                'apiVersion': 'v1', 'kind': 'Namespace', 'metadata': {'name': namespace,
                'labels': {'app.kubernetes.io/part-of': PART_OF_LABEL,
                           'pod-security.kubernetes.io/enforce': 'restricted'}}}))
            uid = created['metadata']['uid']
        except ProbeLaunchError:
            uid = adopted_uid(call, ['get', 'namespace', namespace, '--ignore-not-found', '-o', 'json'], namespace)
            raise
        names = {}
        for index, node in enumerate(nodes):
            name = 'offline-' + str(index)
            value = pod(namespace, name, image, runtime_class)
            value['spec']['nodeSelector'] = {'kubernetes.io/hostname': node}
            call(['create', '-f', '-'], value)
            names[node] = name
        wait_ready(call, namespace, '120s')
        for node, name in names.items():
            scheduled = call(['-n', namespace, 'get', 'pod', name, '-o', 'jsonpath={.spec.nodeName}']).strip()
            if scheduled != node:
                raise ValueError('Offline node probe ran on an unexpected node')
            checked_local(call(['-n', namespace, 'exec', name, '--', 'node', '-e', SCRIPT, 'local']))
            results[node] = {'scheduledOn': scheduled, 'gvisor': True, 'localChecks': True}
    finally:
        if uid:
            network_probe.cleanup_namespace(cleanup_call(call), namespace, uid)
    return results
