"""Disposable network conformance probe; never touches runtime workflow state."""
import json
import os
import re
import secrets
import subprocess
import sys
import time

# A host resolver or network blip while the probe talks to the API (#1245).
# Its commands are idempotent (apply, delete --ignore-not-found, wait, get)
# and retry these errors with backoff within RETRY_SECONDS; the namespace
# create, and the client's exec, retry only when nothing reached the server.
BACKOFF_SECONDS = (2, 5, 10, 20, 30)
RETRY_SECONDS = 90
IDEMPOTENT = {'apply', 'delete', 'wait', 'get'}


def transient(result):
    import install
    stderr = getattr(result, 'stderr', None)
    error = stderr.lower() if isinstance(stderr, str) else ''
    return any(marker in error for marker in install.TRANSIENT_READ_ERRORS)


def unsent(result):
    import install
    return install.unsent(subprocess.CompletedProcess([], result.returncode, getattr(result, 'stdout', None),
                                                      getattr(result, 'stderr', None)))


def completed(code, out, err):
    return subprocess.CompletedProcess([], code, out, err)


def detail(result):
    """The reason of a failed probe command: its last stderr line, bounded.
    The probe's manifests and output hold no Secret data."""
    lines = [line.strip() for line in (getattr(result, 'stderr', None) or '').splitlines() if line.strip()]
    return (lines[-1][:300] if lines else 'exit %d' % result.returncode)


def connection_result(result):
    if (result.returncode, result.stdout.strip()) not in ((0, 'probe:allowed'), (3, 'probe:denied')):
        raise ValueError('Network probe did not execute successfully')
    return result.returncode == 0


# Namespace teardown in a busy cluster runs finalizers and pod termination
# first and can outlast a minute (#1364). The wait is bounded in slices short
# enough for every caller's subprocess timeout; past the total bound a
# namespace that is still terminating is reported, not failed. A caller with
# its own outer budget passes a smaller timeout that fits inside it.
CLEANUP_SECONDS = 180
CLEANUP_SLICE_SECONDS = 20
CLEANUP_PAUSE_SECONDS = 2
# RFC 1123 label, the Kubernetes namespace name format.
NAMESPACE_NAME = re.compile(r'[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?')


def output_text(output):
    """A call's stdout as text: callers run kubectl with or without text=True."""
    if isinstance(output, (bytes, bytearray)):
        return bytes(output).decode('utf-8', 'replace')
    return output or ''


def report_leftover(namespace, waited):
    """Warn about a namespace whose accepted deletion is still in progress,
    in the log and, under GitHub Actions, in the job summary."""
    if not NAMESPACE_NAME.fullmatch(namespace):
        raise ValueError('Refusing to report an invalid namespace name')
    message = ('Namespace %s is still terminating after %ds; its deletion was accepted and '
               'continues in the background' % (namespace, waited))
    prefix = '::warning title=Slow namespace cleanup::' if os.environ.get('GITHUB_ACTIONS') == 'true' else 'warning: '
    print(prefix + message, file=sys.stderr, flush=True)
    summary = os.environ.get('GITHUB_STEP_SUMMARY')
    if summary:
        try:
            with open(summary, 'a', encoding='utf-8') as handle:
                handle.write('- Leftover namespace `%s`: still terminating after %ds\n' % (namespace, waited))
        except OSError as error:
            print('warning: job summary not written: %s' % error.strerror, file=sys.stderr, flush=True)


def cleanup_namespace(call, namespace, uid, timeout=CLEANUP_SECONDS, clock=time.monotonic, sleep=time.sleep):
    """Delete the namespace with this UID and wait up to timeout seconds
    after the delete is accepted.

    Returns True once it is gone, False when it is still terminating at the
    bound (warned and reported, never an error). Report the result, never
    a hard-coded removal. A failed delete, such as forbidden or a different
    UID, a namespace that cannot be read afterwards, and a wait that fails
    before spending its slice while the namespace remains still raise."""
    if not NAMESPACE_NAME.fullmatch(namespace):
        raise ValueError('Refusing cleanup of an invalid namespace name')
    # The API evaluates the UID with the deletion atomically. A replacement
    # namespace must survive even if it appears between our reads and DELETE.
    call(['delete', '--raw', '/api/v1/namespaces/' + namespace, '-f', '-'],
         {'apiVersion': 'v1', 'kind': 'DeleteOptions', 'preconditions': {'uid': uid}})
    start = clock()
    while True:
        seconds = max(1, min(CLEANUP_SLICE_SECONDS, int(timeout - (clock() - start))))
        began = clock()
        try:
            call(['wait', '--for=delete', 'namespace/' + namespace, '--timeout=%ds' % seconds])
            return True
        except (ValueError, subprocess.SubprocessError) as error:
            # Measured before the read below, which may itself be slow.
            spent = clock() - began
            # Reading the namespace fails loudly on errors such as forbidden.
            current = output_text(call(['get', 'namespace', namespace, '--ignore-not-found',
                                        '-o', 'jsonpath={.metadata.uid}'])).strip()
            if current != uid:
                # Gone, or a replacement that the UID precondition protected.
                return True
            # Still ours: slowness only if the wait spent its slice or its
            # process timed out. A wait that failed early (a forbidden
            # watch, for example) is an error.
            if not isinstance(error, subprocess.TimeoutExpired) and spent < seconds - 1:
                raise
        waited = clock() - start
        if waited + CLEANUP_PAUSE_SECONDS >= timeout:
            report_leftover(namespace, int(waited))
            return False
        sleep(CLEANUP_PAUSE_SECONDS)


PODS = ('server-a', 'server-b', 'client')
POLICIES = ('client-egress', 'server-ingress')


def pod(namespace, name, image, assigned_uid=False):
    """assigned_uid leaves runAsUser to the platform: on OpenShift the
    restricted-v2 SCC assigns a UID from the namespace's range, and refuses
    a fixed one outside it, to a requester without nonroot-v2 or anyuid."""
    server = name.startswith('server')
    code = ("require('http').createServer((q,s)=>s.end('network-probe')).listen(8080,'0.0.0.0')"
            if server else 'setInterval(()=>{},1000)')
    container = {'name': 'probe', 'image': image, 'command': ['node', '-e', code],
                 'resources': {'requests': {'cpu': '10m', 'memory': '32Mi'},
                               'limits': {'cpu': '100m', 'memory': '128Mi'}},
                 'securityContext': {'runAsNonRoot': True, 'runAsUser': 1000,
                                     'readOnlyRootFilesystem': True, 'allowPrivilegeEscalation': False,
                                     'capabilities': {'drop': ['ALL']}}}
    if assigned_uid:
        del container['securityContext']['runAsUser']
    if server:
        container['readinessProbe'] = {'tcpSocket': {'port': 8080}, 'periodSeconds': 1}
    return {'apiVersion': 'v1', 'kind': 'Pod',
            'metadata': {'name': name, 'namespace': namespace, 'labels': {'probe': name}},
            'spec': {'automountServiceAccountToken': False, 'restartPolicy': 'Never',
                     'activeDeadlineSeconds': 240, 'terminationGracePeriodSeconds': 1,
                     'securityContext': {'seccompProfile': {'type': 'RuntimeDefault'}},
                     'containers': [container]}}


def policy(namespace, name, selector, direction, rules):
    return {'apiVersion': 'networking.k8s.io/v1', 'kind': 'NetworkPolicy',
            'metadata': {'name': name, 'namespace': namespace},
            'spec': {'podSelector': {'matchLabels': {'probe': selector}},
                     'policyTypes': [direction], direction.lower(): rules}}


def verify(kubectl, image, runner=None, placement=None, ready_seconds=90, namespace=None, sleep=time.sleep,
           clock=time.monotonic):
    """placement (nodeSelector and tolerations) runs the probe pods on
    chosen nodes, for example the workers of a multi-node kind cluster.
    ready_seconds bounds the wait for the probe pods, which on a fresh node
    includes pulling the probe image.

    namespace: an existing namespace prepared for the probe (the OpenShift
    installer service account's, #1205, which may not create namespaces).
    The probe then creates and removes only its own pods and policies there,
    and leaves runAsUser to the platform (pod). Without it, the probe creates
    and deletes a namespace of its own."""
    runner = runner or subprocess.run
    prepared = namespace is not None
    namespace = namespace or 'ai-sdlc-netcheck-' + secrets.token_hex(6)
    uid = None
    removed = False

    def retried(command, retryable, gone_is_done=False, until=None, **options):
        limit = clock() + RETRY_SECONDS if until is None else min(clock() + RETRY_SECONDS, until)
        for attempt, backoff in enumerate(BACKOFF_SECONDS + (None,)):
            result = runner(command, **options)
            # A delete whose response was lost may have succeeded: NotFound
            # on its retry means done.
            if (gone_is_done and attempt and result.returncode
                    and 'Error from server (NotFound)' in (getattr(result, 'stderr', None) or '')):
                return completed(0, '', '')
            if (result.returncode == 0 or backoff is None or clock() + backoff > limit
                    or not retryable(result)):
                return result
            sleep(backoff)
        return result

    def call(args, value=None, until=None):
        verb = next((a for a in args if not a.startswith('-') and a != namespace), '')
        retryable = (transient if verb in IDEMPOTENT
                     else unsent if verb == 'create' else (lambda result: False))
        result = retried([str(v) for v in kubectl] + args, retryable, gone_is_done=verb == 'delete', until=until,
                         text=True,
                         input=json.dumps(value) if value is not None else None,
                         capture_output=True, timeout=max(100, ready_seconds + 10))
        if result.returncode:
            raise ValueError('Network-policy conformance command failed: kubectl ' + verb + ' (' + detail(result) + ')')
        return result.stdout

    def apply(value):
        call(['apply', '-f', '-'], value)

    def connected(target):
        code = ("const end=(c,m)=>{console.log(m);process.exit(c)};"
                "const q=require('http').get({host:process.argv[1],port:8080,path:'/',timeout:1500},"
                "r=>{let b='';r.on('data',c=>b+=c);r.on('end',()=>end(b==='network-probe'?0:2,'probe:allowed'))});"
                "q.on('timeout',()=>end(3,'probe:denied'));q.on('error',()=>end(3,'probe:denied'));")
        # An exec that could not reach the API ran nothing: retried.
        result = retried([str(v) for v in kubectl] + ['-n', namespace, 'exec', 'client', '--', 'node', '-e', code, target],
                         unsent,
                         capture_output=True, text=True, timeout=15)
        # Only the probe's own connection failure proves denial. An exec/API
        # failure or a dead client must never be mistaken for network isolation.
        return connection_result(result)

    def expect(target, allowed):
        successes = 0
        for _ in range(12):
            successes = successes + 1 if connected(target) == allowed else 0
            if successes == 2:
                return
            sleep(1)
        raise ValueError('Network policy is not enforcing the expected connectivity')

    def remove_own():
        call(['-n', namespace, 'delete', 'networkpolicy', *POLICIES, '--ignore-not-found'])
        call(['-n', namespace, 'delete', 'pod', *PODS, '--ignore-not-found', '--wait=true', '--timeout=60s'])

    try:
        if prepared:
            # What a killed earlier probe left in the prepared namespace.
            remove_own()
        else:
            created = json.loads(call(['create', '-f', '-', '-o', 'json'], {
                'apiVersion': 'v1', 'kind': 'Namespace', 'metadata': {'name': namespace,
                'labels': {'app.kubernetes.io/part-of': 'ai-sdlc-network-conformance',
                           'pod-security.kubernetes.io/enforce': 'restricted'}}}))
            uid = created['metadata']['uid']
        for name in PODS:
            value = pod(namespace, name, image, assigned_uid=prepared)
            # The deadline counts from the start, before any image pull, and
            # must outlast the readiness wait plus the connectivity checks.
            value['spec']['activeDeadlineSeconds'] = max(240, ready_seconds + 150)
            if placement:
                value['spec'].update(placement)
            apply(value)
        call(['-n', namespace, 'wait', '--for=condition=Ready', 'pods', '--all', '--timeout=%ds' % ready_seconds])
        servers = [call(['-n', namespace, 'get', 'pod', name, '-o', 'jsonpath={.status.podIP}']).strip()
                   for name in ('server-a', 'server-b')]
        if not all(servers):
            raise ValueError('Network probe addresses are unavailable')
        for target in servers:
            expect(target, True)
        apply(policy(namespace, 'client-egress', 'client', 'Egress', []))
        for target in servers:
            expect(target, False)
        apply(policy(namespace, 'client-egress', 'client', 'Egress', [
            {'to': [{'podSelector': {'matchLabels': {'probe': 'server-a'}}}],
             'ports': [{'protocol': 'TCP', 'port': 8080}]}]))
        expect(servers[0], True)
        expect(servers[1], False)
        apply(policy(namespace, 'client-egress', 'client', 'Egress', [{}]))
        # Establish both reachable with unrestricted egress before testing
        # ingress. Otherwise a stale egress deny can masquerade as ingress.
        for target in servers:
            expect(target, True)
        apply(policy(namespace, 'server-ingress', 'server-b', 'Ingress', []))
        expect(servers[0], True)
        expect(servers[1], False)
        # Remove the deny rule and prove the server still works. A dead server
        # cannot yield a successful denial result.
        call(['-n', namespace, 'delete', 'networkpolicy', 'server-ingress'])
        expect(servers[1], True)
    finally:
        if prepared:
            remove_own()
            removed = True
        elif uid:
            # Retries inside cleanup stop at its bound: no retry starts after
            # it, so the total stays within the bound plus one slice.
            until = clock() + CLEANUP_SECONDS
            removed = cleanup_namespace(lambda args, value=None: call(args, value, until=until),
                                        namespace, uid, clock=clock, sleep=sleep)
    return {'egressDeny': True, 'selectiveEgress': True, 'ingressDeny': True,
            'positiveControls': True, 'temporaryResourcesRemoved': removed}
