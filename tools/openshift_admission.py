"""Emulate OpenShift's restricted-v2 admission for rendered manifests (#1141 O11).

kind CI has no Security Context Constraints, so an OpenShift-only regression
(a fixed UID in a namespace without nonroot-v2, a missing seccomp profile, a
kube-dns egress rule) would pass every kind test and fail only on a cluster.
This module checks the OpenShift renderings offline, and can replay their pod
templates against a kind API server as server-side dry runs:

- ``violations`` checks every pod template (workload controllers, CronJobs,
  Tekton Tasks with the pod security of their OpenShift PipelineRuns) against
  the restricted-v2 SCC and the Pod Security ``restricted`` level: no host
  namespaces, ports or hostPath volumes, no privileged containers,
  ``allowPrivilegeEscalation: false``, ``capabilities.drop: [ALL]`` and no
  added capability, ``runAsNonRoot``, the ``RuntimeDefault`` seccomp profile,
  and no fixed ``runAsUser``, ``runAsGroup`` or ``fsGroup`` outside
  ``NONROOT_V2`` (whose pods must run as a ServiceAccount the rendering binds
  to the nonroot-v2 SCC). NetworkPolicy DNS egress must target the
  ``dns-default`` pods in ``openshift-dns`` on 5353, never kube-dns or 53.
- ``emulate`` creates a dedicated namespace with the Pod Security
  ``restricted`` level enforced and a ValidatingAdmissionPolicy that denies a
  fixed UID, GID or fsGroup unless the pod is labelled as a nonroot-v2 pod,
  then submits every pod as ``kubectl create --dry-run=server``. Negative
  controls prove both layers deny before any rendered pod is judged, and
  everything it created is deleted afterwards. Nothing is persisted by the
  dry runs, and no existing namespace is touched.

The pods that the controllers compile at runtime (executor, verification,
review and browser pods) are not rendered by the chart, so neither check sees
them; their OpenShift form is covered by the Go transport tests.
"""
import copy
import json
import secrets
import subprocess
import time

OPENSHIFT_DNS_NAMESPACE = 'openshift-dns'
OPENSHIFT_DNS_PORT = 5353
NONROOT_V2_ROLE = 'system:openshift:scc:nonroot-v2'
FIXED_IDENTITY = ('runAsUser', 'runAsGroup', 'fsGroup')
# restricted-v2 (and Pod Security restricted) volume types.
ALLOWED_VOLUMES = {'configMap', 'csi', 'downwardAPI', 'emptyDir', 'ephemeral', 'persistentVolumeClaim', 'projected',
                   'secret'}
# Capabilities a container may add, with the reason. restricted-v2 would
# admit NET_BIND_SERVICE; no ai-sdlc container needs it, so none is allowed.
ALLOWED_CAPABILITY_ADDS = {}
# Pod-level fields of a PipelineRun pod template are judged on a pod with this
# one container, which sets nothing the pod level could provide.
PROBE_CONTAINER = {'name': 'step-probe', 'image': 'registry.invalid/placeholder:latest',
                   'securityContext': {'allowPrivilegeEscalation': False, 'capabilities': {'drop': ['ALL']}}}
# Tekton fields whose content this check cannot see: inline specifications,
# StepActions and remote (resolver or bundle) Task references.
OPAQUE_TEKTON = ('taskSpec', 'pipelineSpec', 'resolver', 'bundle')
WORKLOAD_TEMPLATES = {'Deployment': ('spec', 'template'), 'StatefulSet': ('spec', 'template'),
                      'DaemonSet': ('spec', 'template'), 'ReplicaSet': ('spec', 'template'), 'Job': ('spec', 'template'),
                      'CronJob': ('spec', 'jobTemplate', 'spec', 'template')}

_RELEASE = 'release-namespace component; the chart binds nonroot-v2 to every ServiceAccount of the release namespace'
_UID_1000 = {'runAsUser': 1000, 'runAsGroup': 1000, 'fsGroup': 1000}
# Workloads that run with a fixed identity under OpenShift, admitted by the
# nonroot-v2 SCC (docs/operations/openshift.md#the-profile): (namespace, kind,
# name) -> the exact fixed values each may set, and why. Every other pod
# template must leave its identity to restricted-v2, which assigns the UID and
# fsGroup from the namespace's range. An entry no rendering uses fails the
# test, so the list cannot outlive the workload it admits.
NONROOT_V2 = {
    ('ai-sdlc-runtime', 'Deployment', 'ai-sdlc-verifier'): (
        _UID_1000, _RELEASE + '; it creates the verification and review pods as UID 1000, and its model gateway '
        'sidecar runs as 1000:1000'),
    ('ai-sdlc-runtime', 'Deployment', 'ai-sdlc-worker'): (
        _UID_1000, _RELEASE + '; it creates the executor pods as UID 1000, and its model gateway sidecar runs as '
        '1000:1000'),
    ('ai-sdlc-runtime', 'Deployment', 'ai-sdlc-build-controller'): (
        _UID_1000, _RELEASE + '; the build controller runs as 1000:1000 with fsGroup 1000'),
    ('ai-sdlc-runtime', 'Deployment', 'ai-sdlc-provenance-verifier'): (
        _UID_1000, _RELEASE + '; the provenance verifier (verifier image) runs as 1000:1000 with fsGroup 1000'),
    ('ai-sdlc-runtime', 'Deployment', 'ai-sdlc-deployer'): (
        _UID_1000, _RELEASE + '; the release deployer runs as 1000:1000 with fsGroup 1000'),
    ('ai-sdlc-runtime', 'Deployment', 'ai-sdlc-admission-controller'): (
        {'fsGroup': 1000}, _RELEASE + '; fsGroup 1000 keeps its writable volume owned by the image user 1000'),
    ('ai-sdlc-runtime', 'Deployment', 'ai-sdlc-intake'): (
        {'fsGroup': 1000}, _RELEASE + '; fsGroup 1000 keeps its writable volume owned by the image user 1000'),
    ('ai-sdlc-runtime', 'Deployment', 'ai-sdlc-orchestrator'): (
        {'fsGroup': 1000}, _RELEASE + '; fsGroup 1000 keeps its writable volume owned by the image user 1000'),
    ('ai-sdlc-runtime', 'Deployment', 'ai-sdlc-relay'): (
        {'fsGroup': 1000}, _RELEASE + '; fsGroup 1000 keeps its writable volume owned by the image user 1000'),
    ('ai-sdlc-runtime', 'Deployment', 'ai-sdlc-release-manager'): (
        {'fsGroup': 1000}, _RELEASE + '; fsGroup 1000 keeps its writable volume owned by the image user 1000'),
    ('ai-sdlc-runtime', 'Job', 'ai-sdlc-migrate-1'): (
        {'fsGroup': 1000}, _RELEASE + '; the migrator Job keeps fsGroup 1000 like the components it migrates for'),
    ('ai-sdlc-runtime', 'StatefulSet', 'ai-sdlc-postgres'): (
        {'runAsUser': 70, 'runAsGroup': 70, 'fsGroup': 70}, _RELEASE + '; the bundled postgres:17-alpine image runs '
        'as its postgres user 70, which owns the data directory (OpenShift installs normally use CloudNativePG)'),
}


def _get(document, path):
    for key in path:
        document = (document or {}).get(key)
    return document


def _ref(document):
    metadata = document.get('metadata', {})
    return '%s/%s/%s' % (document['kind'], metadata.get('namespace', '-'), metadata.get('name', metadata.get('generateName')))


def _clean_resources(resources):
    return None if resources is None or '$(' in json.dumps(resources) else resources


def task_pod(task, pod_security):
    """The pod a TaskRun of task gets on OpenShift, as far as security goes:
    each step merged with the stepTemplate (step fields win, as in Tekton),
    the sidecars as they are, the Task's volumes, and pod_security from the
    run's pod template. Tekton's own injected containers are not modelled."""
    spec = task['spec']
    template = spec.get('stepTemplate') or {}
    volumes = copy.deepcopy(spec.get('volumes') or [])
    names = {v['name'] for v in volumes}
    containers = []

    def container(name, source):
        merged = dict(source)
        if name.startswith('step-'):
            security = dict(template.get('securityContext') or {})
            security.update(merged.get('securityContext') or {})
            merged['securityContext'] = security
            for key in ('env', 'volumeMounts'):
                if template.get(key):
                    seen = {item.get('name') if key == 'env' else item.get('mountPath') for item in merged.get(key) or []}
                    merged[key] = (merged.get(key) or []) + [i for i in template[key]
                                                             if (i.get('name') if key == 'env' else i.get('mountPath')) not in seen]
            for key in ('image', 'computeResources'):
                if key not in merged and key in template:
                    merged[key] = template[key]
        image = merged.get('image') or ''
        result = {'name': name[:63], 'image': image if image and '$(' not in image else 'registry.invalid/placeholder:latest'}
        if 'script' in merged:
            result['command'] = ['/bin/sh', '-c', 'true']
        for key in ('command', 'args', 'workingDir'):
            if key in merged and '$(' not in json.dumps(merged[key]):
                result[key] = merged[key]
        resources = _clean_resources(merged.get('computeResources', merged.get('resources')))
        if resources:
            result['resources'] = resources
        mounts = [m for m in merged.get('volumeMounts') or [] if m.get('name') in names and '$(' not in json.dumps(m)]
        if mounts:
            result['volumeMounts'] = mounts
        if merged.get('securityContext'):
            result['securityContext'] = merged['securityContext']
        return result

    for step in spec.get('steps') or []:
        containers.append(container('step-' + step['name'], step))
    for sidecar in spec.get('sidecars') or []:
        containers.append(container('sidecar-' + sidecar['name'], sidecar))
    pod = {'containers': containers, 'securityContext': copy.deepcopy(pod_security)}
    if volumes:
        pod['volumes'] = volumes
    return pod


class PerTask(dict):
    """Task name -> [(label, pod securityContext)]: the pod security each
    pipeline task that references the Task runs with."""


def run_pod_security(pipelines, runs):
    """PerTask from Pipelines and their PipelineRuns: every pipeline task is
    judged with its own run's pod template (a taskRunSpecs entry for that
    pipeline task wins over the taskRunTemplate, as in Tekton)."""
    by_pipeline = {p['metadata']['name']: p for p in pipelines if p.get('kind') == 'Pipeline'}
    result = PerTask()
    for run in runs:
        spec = run['spec']
        pipeline = by_pipeline.get(_get(spec, ('pipelineRef', 'name')))
        if pipeline is None:
            raise ValueError('PipelineRun of an unknown pipeline: ' + _ref(run))
        default = _get(spec, ('taskRunTemplate', 'podTemplate')) or {}
        specific = {t['pipelineTaskName']: t.get('podTemplate') or {} for t in spec.get('taskRunSpecs') or []}
        for task in (pipeline['spec'].get('tasks') or []) + (pipeline['spec'].get('finally') or []):
            template = specific.get(task['name'], default)
            security = template.get('securityContext', default.get('securityContext')) or {}
            label = '%s/%s' % (pipeline['metadata']['name'], task['name'])
            result.setdefault(_get(task, ('taskRef', 'name')), []).append((label, security))
    # One pod per distinct pod security; the label names the first pipeline task.
    for name, entries in result.items():
        distinct = {}
        for label, security in entries:
            distinct.setdefault(json.dumps(security, sort_keys=True), []).append(label)
        result[name] = [(labels[0] + (' (+%d)' % (len(labels) - 1) if len(labels) > 1 else ''), json.loads(key))
                        for key, labels in distinct.items()]
    return result


def _refuse_opaque_tekton(document):
    def walk(value):
        if isinstance(value, dict):
            for key, item in value.items():
                if key in OPAQUE_TEKTON:
                    raise ValueError('%s is not checked: %s' % (key, _ref(document)))
                if key == 'ref' and isinstance(item, dict):
                    raise ValueError('StepAction references are not checked: ' + _ref(document))
                walk(item)
        elif isinstance(value, list):
            for item in value:
                walk(item)
    walk(document.get('spec', {}))


def pod_templates(documents, task_pod_security=None):
    """(reference, kind, namespace, name, pod spec) for every pod template in
    documents. Tasks are expanded with task_pod, with one securityContext
    for every Task or a PerTask; PipelineRun pod templates are judged on a
    pod with PROBE_CONTAINER. Inline specifications, StepActions, remote
    Task references and any other object that carries containers, steps or
    an image are refused, so they cannot escape the check."""
    found = []
    for document in documents:
        kind, metadata = document.get('kind'), document.get('metadata', {})
        namespace, name = metadata.get('namespace'), metadata.get('name', metadata.get('generateName'))
        if kind in WORKLOAD_TEMPLATES:
            found.append((_ref(document), kind, namespace, name, _get(document, WORKLOAD_TEMPLATES[kind])['spec']))
        elif kind == 'Pod':
            found.append((_ref(document), kind, namespace, name, document['spec']))
        elif kind == 'Task':
            _refuse_opaque_tekton(document)
            if isinstance(task_pod_security, PerTask):
                runs = task_pod_security.get(name)
                if not runs:
                    raise ValueError('No pipeline of the given runs uses Task ' + _ref(document))
            elif task_pod_security is None:
                raise ValueError('Tasks need the pod security of their OpenShift runs: ' + _ref(document))
            else:
                runs = [(None, task_pod_security)]
            for label, security in runs:
                found.append((_ref(document) + ('@' + label if label else ''), kind, namespace, name,
                              task_pod(document, security)))
        elif kind in ('PipelineRun', 'TaskRun'):
            _refuse_opaque_tekton(document)
            spec = document['spec']
            templates = [_get(spec, ('taskRunTemplate', 'podTemplate')), spec.get('podTemplate')]
            templates += [t.get('podTemplate') for t in spec.get('taskRunSpecs') or []]
            for index, template in enumerate(t for t in templates if t):
                found.append((_ref(document) + '#podTemplate%d' % index, kind, namespace, name,
                              dict(template, containers=[copy.deepcopy(PROBE_CONTAINER)])))
        elif kind == 'Pipeline':
            _refuse_opaque_tekton(document)
        else:
            text = json.dumps(document.get('spec', {}))
            if kind == 'StepAction' or any('"%s"' % key in text for key in ('containers', 'steps', 'image')):
                raise ValueError('Unrecognised pod template location: ' + _ref(document))
    return found


def _service_account_bound(documents, namespace, account):
    for document in documents:
        if document.get('kind') != 'RoleBinding' or document['metadata'].get('namespace') != namespace:
            continue
        if document.get('roleRef', {}).get('name') != NONROOT_V2_ROLE or \
                document.get('roleRef', {}).get('kind') != 'ClusterRole':
            continue
        for subject in document.get('subjects') or []:
            if subject.get('kind') == 'Group' and subject.get('name') == 'system:serviceaccounts:' + namespace:
                return True
            if subject.get('kind') == 'ServiceAccount' and subject.get('name') == account and \
                    subject.get('namespace', namespace) == namespace:
                return True
    return False


def pod_violations(ref, pod, allowed=None):
    """restricted-v2 / Pod Security restricted violations of one pod spec.
    allowed: the fixed identity values a NONROOT_V2 entry admits."""
    problems = []
    pod_security = pod.get('securityContext') or {}
    for field in ('hostNetwork', 'hostPID', 'hostIPC'):
        if pod.get(field):
            problems.append('%s: %s' % (ref, field))
    if pod.get('hostUsers') is True:
        problems.append('%s: hostUsers' % ref)
    for volume in pod.get('volumes') or []:
        kinds = set(volume) - {'name'}
        if not kinds <= ALLOWED_VOLUMES:
            problems.append('%s: volume %s uses %s' % (ref, volume.get('name'), ', '.join(sorted(kinds - ALLOWED_VOLUMES))))
    if pod_security.get('sysctls'):
        problems.append('%s: sysctls' % ref)

    def identity(where, context):
        for field in FIXED_IDENTITY:
            if field not in context:
                continue
            value = context[field]
            if value == 0:
                problems.append('%s: %s %s is root' % (where, field, value))
            elif allowed is None or allowed.get(field) != value:
                # SCCs have no runAsGroup strategy: a fixed group is treated as
                # forbidden too, unless allowlisted.
                why = 'no SCC strategy admits it' if field == 'runAsGroup' else 'restricted-v2 assigns it'
                problems.append('%s: fixed %s %s (%s; not in NONROOT_V2)' % (where, field, value, why))

    identity(ref + ' pod', {k: v for k, v in pod_security.items() if k in FIXED_IDENTITY})
    containers = [('container', c) for c in pod.get('containers') or []]
    containers += [('initContainer', c) for c in pod.get('initContainers') or []]
    containers += [('ephemeralContainer', c) for c in pod.get('ephemeralContainers') or []]
    for role, container in containers:
        where = '%s %s %s' % (ref, role, container.get('name'))
        security = container.get('securityContext') or {}
        identity(where, {k: v for k, v in security.items() if k in ('runAsUser', 'runAsGroup')})
        if security.get('privileged'):
            problems.append(where + ': privileged')
        if security.get('allowPrivilegeEscalation') is not False:
            problems.append(where + ': allowPrivilegeEscalation is not false')
        capabilities = security.get('capabilities') or {}
        if 'ALL' not in (capabilities.get('drop') or []):
            problems.append(where + ': capabilities do not drop ALL')
        for capability in capabilities.get('add') or []:
            if capability not in ALLOWED_CAPABILITY_ADDS:
                problems.append(where + ': adds capability ' + capability)
        if security.get('procMount') not in (None, 'Default'):
            problems.append(where + ': procMount ' + security['procMount'])
        if (security.get('windowsOptions') or {}).get('hostProcess'):
            problems.append(where + ': hostProcess')
        non_root = security.get('runAsNonRoot', pod_security.get('runAsNonRoot'))
        if non_root is not True:
            problems.append(where + ': runAsNonRoot is not true')
        seccomp = security.get('seccompProfile', pod_security.get('seccompProfile')) or {}
        if seccomp.get('type') != 'RuntimeDefault':
            problems.append(where + ': seccomp profile is not RuntimeDefault')
        # restricted-v2 assigns the namespace's MCS level (MustRunAs); any
        # set option, a hard-coded level included, is denied.
        for context in (pod_security, security):
            if context.get('seLinuxOptions'):
                problems.append(where + ': seLinuxOptions sets ' + ', '.join(sorted(context['seLinuxOptions'])))
                break
        apparmor = security.get('appArmorProfile', pod_security.get('appArmorProfile')) or {}
        if apparmor and apparmor.get('type') != 'RuntimeDefault':
            problems.append(where + ': appArmorProfile is ' + str(apparmor.get('type')))
        for port in container.get('ports') or []:
            if port.get('hostPort'):
                problems.append('%s: hostPort %s' % (where, port['hostPort']))
    return problems


def _dns_problems(document):
    problems = []
    ref = _ref(document)
    for rule in document.get('spec', {}).get('egress') or []:
        ports = {p.get('port') for p in rule.get('ports') or []}
        text = json.dumps(rule.get('to') or [])
        if 53 in ports or 'kube-dns' in text or '"kube-system"' in text:
            problems.append(ref + ': DNS egress targets kube-dns or port 53, not openshift-dns on 5353')
        elif OPENSHIFT_DNS_PORT in ports:
            peers = rule.get('to') or []
            if not peers or any(_get(p, ('namespaceSelector', 'matchLabels', 'kubernetes.io/metadata.name'))
                                != OPENSHIFT_DNS_NAMESPACE for p in peers):
                problems.append(ref + ': port 5353 egress must target only the openshift-dns namespace')
    return problems


def violations(documents, task_pod_security=None, allowlist=None, used=None):
    """Every restricted-v2 problem of the OpenShift rendering documents.
    used, when given, collects the NONROOT_V2 keys that admitted a pod."""
    allowlist = NONROOT_V2 if allowlist is None else allowlist
    problems = []
    for ref, kind, namespace, name, pod in pod_templates(documents, task_pod_security):
        entry = allowlist.get((namespace, kind, name))
        allowed = None
        if entry is not None:
            account = pod.get('serviceAccountName') or 'default'
            if _service_account_bound(documents, namespace, account):
                allowed = entry[0]
                if used is not None:
                    used.add((namespace, kind, name))
            else:
                problems.append('%s: in NONROOT_V2 but ServiceAccount %s/%s is not bound to %s in this rendering'
                                % (ref, namespace, account, NONROOT_V2_ROLE))
        problems += pod_violations(ref, pod, allowed)
    for document in documents:
        if document.get('kind') == 'NetworkPolicy':
            problems += _dns_problems(document)
    return problems


# ---------------------------------------------------------------- server dry run

EMULATION_LABEL = 'ai-sdlc.io/openshift-admission-emulation'
SCC_LABEL = 'ai-sdlc.io/openshift-scc'
POD_SPEC_DROPPED = ('serviceAccountName', 'serviceAccount', 'runtimeClassName', 'priorityClassName', 'nodeName')


def _no_fixed_identity(prefix):
    return ('(!has(%s.securityContext) || (!has(%s.securityContext.runAsUser) && !has(%s.securityContext.runAsGroup)))'
            % (prefix, prefix, prefix))


def emulation_objects(run_id):
    """The namespace, policy and binding of one emulation run. The namespace
    enforces Pod Security restricted; the policy denies a fixed UID, GID or
    fsGroup, as restricted-v2 does, unless the pod is labelled nonroot-v2."""
    name = 'ai-sdlc-openshift-emulation-' + run_id
    labels = {EMULATION_LABEL: run_id, 'app.kubernetes.io/part-of': 'ai-sdlc'}
    containers = ' && '.join('(!has(object.spec.%s) || object.spec.%s.all(c, %s))' % (f, f, _no_fixed_identity('c'))
                             for f in ('initContainers', 'ephemeralContainers'))
    restricted_v2 = (
        "(has(object.metadata.labels) && '%s' in object.metadata.labels && object.metadata.labels['%s'] == 'nonroot-v2') || "
        '((!has(object.spec.securityContext) || (!has(object.spec.securityContext.runAsUser) && '
        '!has(object.spec.securityContext.runAsGroup) && !has(object.spec.securityContext.fsGroup))) && '
        'object.spec.containers.all(c, %s) && %s)' % (SCC_LABEL, SCC_LABEL, _no_fixed_identity('c'), containers))
    namespace = {'apiVersion': 'v1', 'kind': 'Namespace', 'metadata': {'name': name, 'labels': dict(labels, **{
        'pod-security.kubernetes.io/enforce': 'restricted', 'pod-security.kubernetes.io/enforce-version': 'latest',
        'pod-security.kubernetes.io/warn': 'restricted', 'pod-security.kubernetes.io/warn-version': 'latest'})}}
    selector = {'matchLabels': {EMULATION_LABEL: run_id}}
    policy = {'apiVersion': 'admissionregistration.k8s.io/v1', 'kind': 'ValidatingAdmissionPolicy',
              'metadata': {'name': name, 'labels': labels},
              'spec': {'failurePolicy': 'Fail',
                       'matchConstraints': {'namespaceSelector': selector, 'resourceRules': [{
                           'apiGroups': [''], 'apiVersions': ['v1'], 'operations': ['CREATE', 'UPDATE'],
                           'resources': ['pods']}]},
                       'validations': [{'expression': restricted_v2, 'reason': 'Forbidden',
                                        'message': 'restricted-v2 emulation: fixed runAsUser, runAsGroup or fsGroup '
                                                   'outside the nonroot-v2 allowlist'}]}}
    binding = {'apiVersion': 'admissionregistration.k8s.io/v1', 'kind': 'ValidatingAdmissionPolicyBinding',
               'metadata': {'name': name, 'labels': labels},
               'spec': {'policyName': name, 'validationActions': ['Deny'],
                        'matchResources': {'namespaceSelector': selector}}}
    return namespace, policy, binding


def dry_run_pod(namespace, name, pod, nonroot_v2):
    """A Pod for the dry run: the template's spec without references to
    objects that exist only in the target cluster (ServiceAccount,
    RuntimeClass, PriorityClass), and StatefulSet claims as plain claims."""
    spec = {k: copy.deepcopy(v) for k, v in pod.items() if k not in POD_SPEC_DROPPED}
    spec['automountServiceAccountToken'] = False
    labels = {'app.kubernetes.io/part-of': 'ai-sdlc'}
    if nonroot_v2:
        labels[SCC_LABEL] = 'nonroot-v2'
    return {'apiVersion': 'v1', 'kind': 'Pod', 'metadata': {'name': name, 'namespace': namespace, 'labels': labels},
            'spec': spec}


def dry_run_pods(documents, task_pod_security, namespace, allowlist=None):
    """(reference, Pod) for every pod template in documents."""
    allowlist = NONROOT_V2 if allowlist is None else allowlist
    pods = []
    claims = {}
    for document in documents:
        if document.get('kind') == 'StatefulSet':
            claims[_ref(document)] = [c['metadata']['name'] for c in document['spec'].get('volumeClaimTemplates') or []]
    for index, (ref, kind, ns, name, pod) in enumerate(pod_templates(documents, task_pod_security)):
        pod = copy.deepcopy(pod)
        for claim in claims.get(ref.split('#')[0], []):
            if claim not in {v['name'] for v in pod.get('volumes') or []}:
                pod.setdefault('volumes', []).append({'name': claim, 'persistentVolumeClaim': {'claimName': claim}})
        nonroot = (ns, kind, name) in allowlist and _service_account_bound(
            documents, ns, pod.get('serviceAccountName') or 'default')
        pods.append((ref, dry_run_pod(namespace, 'emulated-%03d' % index, pod, nonroot)))
    return pods


def control_pods(namespace):
    """Pods both layers must deny: a fixed UID without the nonroot-v2 label
    (the policy) and a container that may escalate privileges (Pod Security)."""
    base = {'containers': [{'name': 'probe', 'image': 'registry.invalid/placeholder:latest', 'securityContext': {
        'allowPrivilegeEscalation': False, 'capabilities': {'drop': ['ALL']}}}],
        'securityContext': {'runAsNonRoot': True, 'seccompProfile': {'type': 'RuntimeDefault'}}}
    fixed = copy.deepcopy(base)
    fixed['securityContext']['runAsUser'] = 1000
    escalating = copy.deepcopy(base)
    escalating['containers'][0]['securityContext']['allowPrivilegeEscalation'] = True
    return {'restricted-v2 policy': (dry_run_pod(namespace, 'control-fixed-uid', fixed, False), 'restricted-v2 emulation'),
            'Pod Security restricted': (dry_run_pod(namespace, 'control-escalation', escalating, False),
                                        'violates PodSecurity')}


def emulate(kubectl, pods_by_source, run=subprocess.run, sleep=time.sleep, log=print, run_id=None,
            ready_seconds=60):
    """Create the emulation namespace and policy, dry-run every pod, delete
    them again. pods_by_source: name -> callable(namespace) returning
    (reference, Pod) pairs. Returns the list of denials."""
    run_id = run_id or secrets.token_hex(4)
    namespace, policy, binding = emulation_objects(run_id)
    name = namespace['metadata']['name']

    def call(args, document=None, check=True):
        result = run(list(kubectl) + args, input=json.dumps(document) if document is not None else None,
                     capture_output=True, text=True, timeout=60)
        if check and result.returncode != 0:
            raise RuntimeError('kubectl %s failed: %s' % (' '.join(args[:2]), result.stderr.strip()[-500:]))
        return result

    denials = []
    try:
        for document in (namespace, policy, binding):
            call(['create', '-f', '-'], document)
        deadline = ready_seconds
        # The namespace's default ServiceAccount and the policy's compiled
        # form appear asynchronously: wait until each control is denied.
        pending = dict(control_pods(name))
        while pending:
            for label, (pod, expected) in list(pending.items()):
                result = call(['create', '--dry-run=server', '-o', 'name', '-f', '-'], pod, check=False)
                if result.returncode != 0 and expected in result.stderr:
                    log('control denied by %s' % label)
                    del pending[label]
            if pending:
                if deadline <= 0:
                    raise RuntimeError('emulation not active; these controls were admitted or failed otherwise: '
                                       + ', '.join(sorted(pending)))
                sleep(2)
                deadline -= 2
        for source, pods in pods_by_source.items():
            for ref, pod in pods(name):
                result = call(['create', '--dry-run=server', '-o', 'name', '-f', '-'], pod, check=False)
                if result.returncode != 0 or 'Warning' in result.stderr:
                    denials.append('%s %s: %s' % (source, ref, result.stderr.strip()))
                else:
                    log('admitted %s %s' % (source, ref))
    finally:
        call(['delete', 'validatingadmissionpolicybinding', name, '--ignore-not-found', '--wait=false'], check=False)
        call(['delete', 'validatingadmissionpolicy', name, '--ignore-not-found', '--wait=false'], check=False)
        call(['delete', 'namespace', name, '--ignore-not-found', '--wait=false'], check=False)
    return denials
