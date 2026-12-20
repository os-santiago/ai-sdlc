"""Delivery registry selection: where the ai-sdlc-maven-image pipeline pushes
release images and from where the production namespace pulls them
(docs/operations/openshift.md#delivery-registry).

One installer option (--delivery-registry) and one chart value
(delivery.registryMode) select the mode:

- zot (default): the in-cluster zot registry the production Ansible role
  runs in ai-sdlc-delivery, plain HTTP, push with the installer-generated
  ai-sdlc-registry-push credential. The chart values, the rendered chart and
  the Tekton catalog are byte-identical to an installation without the
  option.
- internal: the OpenShift integrated registry,
  image-registry.openshift-image-registry.svc:5000/<production namespace>.
  The push Task alone authenticates as the dedicated ai-sdlc-delivery-pusher
  ServiceAccount (the chart creates it in ai-sdlc-ci and binds it to
  system:image-builder in the production namespace): it mounts that
  account's token from the service-account-token Secret
  ai-sdlc-delivery-pusher-token, which the chart renders without data and the
  cluster's token controller fills; it is mounted by name only. The CI runner, which runs candidate code,
  gets no registry grant, and Tekton's credential initialization stays
  disabled. The production namespace's ServiceAccounts (and the delivery
  controller, which reads image facts) pull through system:image-puller.
  TLS is verified against the cluster's service CA.
- external: an operator-chosen registry (host[:port][/path]) and the name of
  a push Secret the operator created in ai-sdlc-ci. The installer only
  references that name: it never reads, creates or prints the Secret.
  TLS is verified unless --delivery-registry-insecure is given explicitly
  (which requires an explicit port). A private CA is not supported yet.

Nothing here reads a credential: every function takes and returns names,
references and object manifests only.
"""
import copy
import hashlib
import ipaddress
import json
import re

MODES = ('zot', 'internal', 'external')
DEFAULT_MODE = 'zot'
# The pinned in-cluster zot registry (deploy/ansible production role).
ZOT_REGISTRY = 'registry.ai-sdlc-delivery.svc.cluster.local:5000'
ZOT_PUSH_SECRET = 'ai-sdlc-registry-push'
# The OpenShift integrated registry Service, as image references name it.
OPENSHIFT_REGISTRY = 'image-registry.openshift-image-registry.svc:5000'
OPENSHIFT_REGISTRY_NAMESPACE = 'openshift-image-registry'
OPENSHIFT_REGISTRY_POD_LABELS = {'docker-registry': 'default'}
# The service CA bundle OpenShift publishes in every namespace.
OPENSHIFT_SERVICE_CA_CONFIGMAP = 'openshift-service-ca.crt'
OPENSHIFT_SERVICE_CA_KEY = 'service-ca.crt'
CI_NAMESPACE = 'ai-sdlc-ci'
CI_RUNNER = 'ai-sdlc-ci-runner'
# The dedicated push identity of the internal registry (never the runner).
PUSHER = 'ai-sdlc-delivery-pusher'
PUSHER_TOKEN_SECRET = 'ai-sdlc-delivery-pusher-token'
REGISTRY_TOKEN_DIR = '/registry-token'
# crane's and oras's docker config (holding the token) lives in memory, push
# and attach steps only.
REGISTRY_CONFIG_DIR = '/registry-config'
CONTROLLER_NAMESPACE = 'ai-sdlc-runtime'
CONTROLLER = 'ai-sdlc-delivery-controller'
IMAGE_BUILDER_BINDING = 'ai-sdlc-delivery-image-builder'
IMAGE_PULLER_BINDING = 'ai-sdlc-delivery-image-puller'
PUSH_TASK = 'oci-image-append'
REGISTRY_CA_DIR = '/etc/ai-sdlc/registry-ca'

_LABEL = r'[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?'
_HOST = _LABEL + r'(\.' + _LABEL + r')*'
_PORT = r'[1-9][0-9]{0,4}'
_PATH = r'[a-z0-9]+([._-][a-z0-9]+)*'
EXTERNAL_REGISTRY = re.compile('(' + _HOST + ')(:' + _PORT + ')?(/' + _PATH + ')*')
SECRET_NAME = re.compile(_LABEL)
NAMESPACE = re.compile(_LABEL)
# Registries an external selection must not name: the other modes' Services,
# in every DNS form (name.namespace, .svc, .svc.cluster.local).
RESERVED_SERVICES = ('registry.ai-sdlc-delivery', 'image-registry.openshift-image-registry')


def _port_ok(registry):
    host = registry.split('/', 1)[0]
    return ':' not in host or 1 <= int(host.rsplit(':', 1)[1]) <= 65535


def _reserved(name):
    return any(name == s or name.startswith(s + '.') for s in RESERVED_SERVICES)


def _address_ok(name):
    """A host whose last label is numeric is an address, never a DNS name
    (as project.ValidRegistry reads it): it must be a dotted-decimal IPv4
    address without leading zeros that is not loopback, link-local,
    unspecified, multicast or reserved."""
    if not name.rsplit('.', 1)[-1].isdigit():
        return True
    try:
        address = ipaddress.IPv4Address(name)
    except ValueError:
        return False
    return not (address.is_loopback or address.is_link_local or address.is_unspecified or address.is_multicast
                or address.is_reserved)


def select(mode=None, platform='kind', namespace='ai-sdlc-production', host=None, push_secret=None, insecure=False,
           egress_cidrs=None):
    """The validated delivery registry selection.

    mode None is the default (zot). Options of another mode are refused, so a
    selection is never silently different from what the operator asked for.
    """
    mode = DEFAULT_MODE if mode is None else mode
    if mode not in MODES:
        raise ValueError('--delivery-registry must be one of ' + ', '.join(MODES))
    if not isinstance(namespace, str) or NAMESPACE.fullmatch(namespace) is None:
        raise ValueError('The delivery namespace must be a Kubernetes namespace name')
    if type(insecure) is not bool:
        raise ValueError('--delivery-registry-insecure is a switch')
    if mode != 'external' and (host is not None or push_secret is not None or insecure or egress_cidrs):
        raise ValueError('--delivery-registry-host, --delivery-registry-push-secret, --delivery-registry-insecure and '
                         '--delivery-registry-egress-cidr require --delivery-registry external')
    if mode == 'zot':
        # Today's registry, unchanged: plain HTTP inside the cluster.
        return {'mode': 'zot', 'registry': ZOT_REGISTRY, 'host': ZOT_REGISTRY,
                'push': {'secret': ZOT_PUSH_SECRET}, 'tls': 'plain-http'}
    if mode == 'internal':
        if platform != 'openshift':
            raise ValueError('--delivery-registry internal requires --platform openshift (the integrated registry)')
        return {'mode': 'internal', 'registry': OPENSHIFT_REGISTRY + '/' + namespace, 'host': OPENSHIFT_REGISTRY,
                'push': {'serviceAccount': CI_NAMESPACE + '/' + PUSHER, 'secret': PUSHER_TOKEN_SECRET,
                         'clusterRole': 'system:image-builder'},
                'pull': {'clusterRole': 'system:image-puller'}, 'tls': 'service-ca'}
    if not isinstance(host, str) or EXTERNAL_REGISTRY.fullmatch(host) is None or len(host) > 255 or not _port_ok(host):
        raise ValueError('--delivery-registry external requires --delivery-registry-host as host[:port][/path] '
                         '(lowercase, no scheme, no tag or digest)')
    name = host.split('/', 1)[0].split(':', 1)[0]
    if _reserved(name):
        raise ValueError('--delivery-registry-host must not name the zot or the OpenShift integrated registry; '
                         'select --delivery-registry zot or internal')
    if name == 'localhost' or name.endswith('.localhost'):
        raise ValueError('--delivery-registry-host must not be localhost (the delivery controller refuses it)')
    if not _address_ok(name):
        raise ValueError('--delivery-registry-host with a numeric last label must be a routable IPv4 address in dotted decimal')
    if insecure and ':' not in host.split('/', 1)[0]:
        # Plain HTTP on the implied TLS port would be a silent mismatch.
        raise ValueError('--delivery-registry-insecure requires an explicit port in --delivery-registry-host')
    if not isinstance(push_secret, str) or SECRET_NAME.fullmatch(push_secret) is None:
        raise ValueError('--delivery-registry external requires --delivery-registry-push-secret, the name of a '
                         'kubernetes.io/dockerconfigjson Secret the operator created in ' + CI_NAMESPACE)
    if push_secret in (ZOT_PUSH_SECRET, PUSHER_TOKEN_SECRET):
        raise ValueError('--delivery-registry-push-secret must not be ' + push_secret + ', which another mode uses')
    cidrs = []
    for cidr in egress_cidrs or []:
        try:
            network = ipaddress.IPv4Network(cidr, strict=True)
        except (ValueError, TypeError):
            network = None
        if network is None or str(network) != cidr or network.prefixlen == 0:
            raise ValueError('--delivery-registry-egress-cidr must be an IPv4 network in canonical form, not 0.0.0.0/0')
        cidrs.append(cidr)
    if not cidrs:
        # The push Task and the controller reach the registry only on these
        # networks: an external registry is never reachable at any address.
        raise ValueError('--delivery-registry external requires at least one --delivery-registry-egress-cidr '
                         '(the networks the registry host resolves to)')
    return {'mode': 'external', 'registry': host, 'host': host.split('/', 1)[0],
            'push': {'secret': push_secret, 'namespace': CI_NAMESPACE}, 'tls': 'insecure' if insecure else 'verified',
            'egressCIDRs': sorted(set(cidrs))}


def port(selection):
    """The TCP port the registry host listens on (443 for an external host
    without one)."""
    host = selection['host']
    return int(host.rsplit(':', 1)[1]) if ':' in host else 443


def image_repository(selection, module):
    return selection['registry'] + '/' + module


def image_reference(selection, module, digest):
    if re.fullmatch('sha256:[0-9a-f]{64}', digest or '') is None:
        raise ValueError('An image digest is sha256:<64 hex>')
    return image_repository(selection, module) + '@' + digest


def chart_values(selection):
    """The chart's delivery values for the selection: none for zot (so the
    values, and the render, are unchanged), else the mode and its references."""
    if selection['mode'] == 'zot':
        return {}
    values = {'registryMode': selection['mode'], 'registry': selection['registry']}
    if selection['mode'] == 'external':
        values['registryPushSecret'] = selection['push']['secret']
        values['registryInsecure'] = selection['tls'] == 'insecure'
        values['registryEgressCIDRs'] = list(selection['egressCIDRs'])
    return values


def role_bindings(selection, namespace, labels=None):
    """RoleBindings the mode needs in the production namespace (the chart
    renders exactly these; test_delivery_registry_install compares them).
    Only the internal registry is authorized through RBAC: image pushes and
    pulls there are imagestream permissions of the namespace."""
    if selection['mode'] != 'internal':
        return []
    metadata = lambda name: {'name': name, 'namespace': namespace, **({'labels': labels} if labels else {})}
    return [
        {'apiVersion': 'rbac.authorization.k8s.io/v1', 'kind': 'RoleBinding', 'metadata': metadata(IMAGE_BUILDER_BINDING),
         'subjects': [{'kind': 'ServiceAccount', 'name': PUSHER, 'namespace': CI_NAMESPACE}],
         'roleRef': {'apiGroup': 'rbac.authorization.k8s.io', 'kind': 'ClusterRole', 'name': 'system:image-builder'}},
        {'apiVersion': 'rbac.authorization.k8s.io/v1', 'kind': 'RoleBinding', 'metadata': metadata(IMAGE_PULLER_BINDING),
         'subjects': [{'apiGroup': 'rbac.authorization.k8s.io', 'kind': 'Group', 'name': 'system:serviceaccounts:' + namespace},
                      {'kind': 'ServiceAccount', 'name': CONTROLLER, 'namespace': CONTROLLER_NAMESPACE}],
         'roleRef': {'apiGroup': 'rbac.authorization.k8s.io', 'kind': 'ClusterRole', 'name': 'system:image-puller'}},
    ]


def push_identity(selection, labels=None):
    """The ServiceAccount the internal registry's push authenticates as and
    its token Secret (the chart renders exactly these, #1207). The Secret is
    a kubernetes.io/service-account-token request annotated with the account
    and without data: the cluster's token controller fills it. Nothing here
    reads it."""
    if selection['mode'] != 'internal':
        return []
    extra = {'labels': labels} if labels else {}
    return [{'apiVersion': 'v1', 'kind': 'ServiceAccount',
             'metadata': {'name': PUSHER, 'namespace': CI_NAMESPACE, **extra},
             'automountServiceAccountToken': False},
            {'apiVersion': 'v1', 'kind': 'Secret', 'type': 'kubernetes.io/service-account-token',
             'metadata': {'name': PUSHER_TOKEN_SECRET, 'namespace': CI_NAMESPACE, **extra,
                          'annotations': {'kubernetes.io/service-account.name': PUSHER}}}]


# The committed push Task's mode-specific lines (runtime/k8s/deploy/tekton-ci/
# ci/task-oci-image-append.yaml); push_task refuses a Task without them.
_LAYER_REGISTRY = "registry='registry\\.ai-sdlc-delivery\\.svc\\.cluster\\.local:5000'"
_LAYER_ADDRESS = ('matches "$REGISTRY_ADDRESS" \'((25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])\\.){3}'
                  '(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9]):[1-9][0-9]{0,4}\' \\\n'
                  '  || { echo \'registry-address must be IPv4:port\' >&2; exit 2; }')
_PUSH_HOST = 'host=registry.ai-sdlc-delivery.svc.cluster.local:5000'
_PUSH_BASE = 'base="$REGISTRY_ADDRESS/${BASE_IMAGE#"$host"/}"'
_PUSH_TARGET = 'target="$REGISTRY_ADDRESS/$MODULE:$REVISION"'
# The pushed image by digest: read back (crane config) and pulled for the SBOM.
_PUSH_IMAGE = '"$REGISTRY_ADDRESS/$MODULE@$digest"'
# The sbom step names the SBOM's subject after the registry.
_SBOM_HOST = _PUSH_HOST
# The attach step (oras): the image, the referrer, and the plain-HTTP client
# of the zot registry.
_ATTACH_HOST = _PUSH_HOST
_ATTACH_IMAGE = 'image="$REGISTRY_ADDRESS/$MODULE@$digest"'
_ATTACH_REFERRER = '"$REGISTRY_ADDRESS/$MODULE@$referrer"'
_ATTACH_CLIENT = ('# The registry speaks plain HTTP inside the cluster.\n'
                  'registry() { oras "$@" --plain-http --registry-config "$DOCKER_CONFIG/config.json"; }\n')
# The steps the reviewed Task holds, in order: only push and attach mount the
# push credential.
PUSH_TASK_STEPS = ('layer', 'push', 'sbom', 'attach')
CREDENTIAL_STEPS = ('push', 'attach')
REVIEWED_AUTH_MOUNT = {'name': 'registry-auth', 'mountPath': '/registry-auth', 'readOnly': True}
REVIEWED_DOCKER_CONFIG = {'name': 'DOCKER_CONFIG', 'value': '/registry-auth'}


def _replace_once(text, old, new):
    return _replace_count(text, old, new, 1)


def _replace_count(text, old, new, count):
    if text.count(old) != count:
        raise ValueError('The ' + PUSH_TASK + ' Task is not the reviewed push Task')
    return text.replace(old, new)


def _attach_client(selection):
    """The attach step's oras invocation for the selection: verified TLS
    (internal: against the service CA in SSL_CERT_FILE), or, explicitly
    insecure, crane --insecure's behavior: HTTPS without certificate
    verification, and plain HTTP only when the registry answers HTTPS with
    HTTP."""
    config = '--registry-config "$DOCKER_CONFIG/config.json"'
    if selection['tls'] != 'insecure':
        return ('# The registry is reached over verified TLS.\n'
                'registry() { oras "$@" ' + config + '; }\n')
    return ('# The operator chose an insecure registry: HTTPS without certificate\n'
            '# verification, or plain HTTP when it answers HTTPS with HTTP (as\n'
            '# crane --insecure does).\n'
            'registry() {\n'
            '  oras "$@" --insecure ' + config + ' 2> /work/oras.err && return\n'
            "  grep -Fq 'server gave HTTP response to HTTPS client' /work/oras.err || { cat /work/oras.err >&2; return 1; }\n"
            '  oras "$@" --plain-http ' + config + '\n'
            '}\n')


def tekton_params(selection, registry_address=None):
    """The registry-address parameter the image pipeline receives. zot: the
    registry Service's IPv4:port (CI pods have no DNS for it), unchanged.
    internal and external: the registry host itself, which the rewritten
    push Task requires exactly."""
    if selection['mode'] == 'zot':
        return [{'name': 'registry-address', 'value': registry_address}]
    return [{'name': 'registry-address', 'value': selection['host']}]


def push_task(items, selection):
    """The catalog objects with the push Task for the selection.

    zot returns items unchanged (the committed bytes). internal and external
    return a copy whose oci-image-append Task:
    - accepts base images and pushes only under the selected registry, by
      name (registry-address must equal the registry host), and names the
      SBOM and its referrer after it;
    - internal: only the push and attach steps mount the token of the
      dedicated ai-sdlc-delivery-pusher ServiceAccount (key token of the
      chart's ai-sdlc-delivery-pusher-token Secret, by name; Tekton's
      credential initialization stays disabled and the runner holds no
      registry grant), log crane and oras in with it on standard input into
      a docker config on a memory-backed emptyDir that only those two steps
      mount (the token never lands on node disk), and verify TLS against
      the namespace's openshift-service-ca.crt ConfigMap;
    - external: mounts the operator's push Secret by name (never read here)
      and verifies TLS unless the selection is explicitly insecure.
    The sbom step never holds a credential in any mode.
    """
    if selection['mode'] == 'zot':
        return items
    items = copy.deepcopy(items)
    tasks = [i for i in items if i.get('kind') == 'Task' and i.get('metadata', {}).get('name') == PUSH_TASK]
    if len(tasks) != 1:
        raise ValueError('The catalog must hold exactly one ' + PUSH_TASK + ' Task')
    spec = tasks[0]['spec']
    steps = {s.get('name'): s for s in spec.get('steps', [])}
    volumes = [v for v in spec.get('volumes', []) if v.get('name') == 'registry-auth']
    if tuple(s.get('name') for s in spec.get('steps', [])) != PUSH_TASK_STEPS or len(volumes) != 1 or volumes[0].get('secret', {}).get('secretName') != ZOT_PUSH_SECRET:
        raise ValueError('The ' + PUSH_TASK + ' Task is not the reviewed push Task')
    registry, host = selection['registry'], selection['host']
    layer = steps['layer']['script']
    # An ERE: the registry grammar's only metacharacter is '.'.
    layer = _replace_once(layer, _LAYER_REGISTRY, "registry='" + registry.replace('.', '\\.') + "'")
    layer = _replace_once(layer, _LAYER_ADDRESS,
                          '[ "$REGISTRY_ADDRESS" = \'' + host + '\' ] \\\n'
                          '  || { echo \'registry-address must be the delivery registry host\' >&2; exit 2; }')
    steps['layer']['script'] = layer
    push = steps['push']
    script = push['script']
    script = _replace_once(script, _PUSH_HOST, 'host=' + registry)
    script = _replace_once(script, _PUSH_BASE, 'base="$BASE_IMAGE"')
    script = _replace_once(script, _PUSH_TARGET, 'target="$host/$MODULE:$REVISION"')
    script = _replace_count(script, _PUSH_IMAGE, '"$host/$MODULE@$digest"', 2)
    # mutate, digest, config and pull: the same four calls in every mode.
    if script.count('crane --insecure ') != 4:
        raise ValueError('The ' + PUSH_TASK + ' Task is not the reviewed push Task')
    if selection['tls'] != 'insecure':
        script = script.replace('crane --insecure ', 'crane ')
        script = script.replace('# registry speaks plain HTTP inside the cluster (--insecure).', '# registry is reached over verified TLS.')
    push['script'] = script
    steps['sbom']['script'] = _replace_once(steps['sbom']['script'], _SBOM_HOST, 'host=' + registry)
    attach = steps['attach']
    script = _replace_once(attach['script'], _ATTACH_HOST, 'host=' + registry)
    script = _replace_once(script, _ATTACH_IMAGE, 'image="$host/$MODULE@$digest"')
    script = _replace_once(script, _ATTACH_REFERRER, '"$host/$MODULE@$referrer"')
    script = _replace_once(script, _ATTACH_CLIENT, _attach_client(selection))
    if script.count('--plain-http') != (1 if selection['tls'] == 'insecure' else 0):
        raise ValueError('The ' + PUSH_TASK + ' Task is not the reviewed push Task')
    attach['script'] = script
    # Only the credential steps mount the push Secret, each once, exactly as
    # reviewed, and read their docker config from that mount.
    for name, step in steps.items():
        mounts = [m for m in step.get('volumeMounts', []) if m.get('name') == 'registry-auth']
        expected = [REVIEWED_AUTH_MOUNT] if name in CREDENTIAL_STEPS else []
        if mounts != expected:
            raise ValueError('The ' + PUSH_TASK + ' Task is not the reviewed push Task')
    if any(m.get('name') == 'registry-auth' for m in spec.get('stepTemplate', {}).get('volumeMounts', [])):
        raise ValueError('The ' + PUSH_TASK + ' Task is not the reviewed push Task')
    env = [e for e in push.get('env', []) if e.get('name') == 'DOCKER_CONFIG']
    attach_env = [e for e in attach.get('env', []) if e.get('name') == 'DOCKER_CONFIG']
    if env != [REVIEWED_DOCKER_CONFIG] or attach_env != [REVIEWED_DOCKER_CONFIG]:
        raise ValueError('The ' + PUSH_TASK + ' Task is not the reviewed push Task')
    if selection['mode'] == 'internal':
        volumes[0]['secret']['secretName'] = PUSHER_TOKEN_SECRET
        volumes[0]['secret']['items'] = [{'key': 'token', 'path': 'token'}]
        spec['volumes'].append({'name': 'registry-ca', 'configMap': {
            'name': OPENSHIFT_SERVICE_CA_CONFIGMAP, 'defaultMode': 0o444,
            'items': [{'key': OPENSHIFT_SERVICE_CA_KEY, 'path': 'ca.crt'}]}})
        mounts = [m for m in push.get('volumeMounts', []) if m.get('name') == 'registry-auth']
        if len(mounts) != 1:
            raise ValueError('The ' + PUSH_TASK + ' Task is not the reviewed push Task')
        mounts[0]['mountPath'] = REGISTRY_TOKEN_DIR
        spec['volumes'].append({'name': 'registry-config', 'emptyDir': {'medium': 'Memory', 'sizeLimit': '1Mi'}})
        push['volumeMounts'].append({'name': 'registry-ca', 'mountPath': REGISTRY_CA_DIR, 'readOnly': True})
        push['volumeMounts'].append({'name': 'registry-config', 'mountPath': REGISTRY_CONFIG_DIR})
        env[0]['value'] = REGISTRY_CONFIG_DIR
        push['env'].append({'name': 'SSL_CERT_FILE', 'value': REGISTRY_CA_DIR + '/ca.crt'})
        push['script'] = _replace_once(push['script'], 'host=' + registry + '\n', 'host=' + registry + '\n'
                                       '# The pusher token goes to crane on standard input, never as an argument.\n'
                                       'mkdir -p "$DOCKER_CONFIG"\n'
                                       "crane auth login '" + host + "' --username " + PUSHER + ' --password-stdin \\\n'
                                       '  < ' + REGISTRY_TOKEN_DIR + '/token > /dev/null\n')
        # The attach step logs oras in the same way, into the same in-memory
        # docker config: the token never lands on node disk.
        [attach_mount] = [m for m in attach['volumeMounts'] if m.get('name') == 'registry-auth']
        attach_mount['mountPath'] = REGISTRY_TOKEN_DIR
        attach['volumeMounts'].append({'name': 'registry-ca', 'mountPath': REGISTRY_CA_DIR, 'readOnly': True})
        attach['volumeMounts'].append({'name': 'registry-config', 'mountPath': REGISTRY_CONFIG_DIR})
        attach_env[0]['value'] = REGISTRY_CONFIG_DIR
        attach['env'].append({'name': 'SSL_CERT_FILE', 'value': REGISTRY_CA_DIR + '/ca.crt'})
        attach['script'] = _replace_once(attach['script'], 'host=' + registry + '\n', 'host=' + registry + '\n'
                                         '# The pusher token goes to oras on standard input, never as an argument.\n'
                                         'mkdir -p "$DOCKER_CONFIG"\n'
                                         "oras login '" + host + "' --username " + PUSHER + ' --password-stdin \\\n'
                                         '  --registry-config "$DOCKER_CONFIG/config.json" < ' + REGISTRY_TOKEN_DIR
                                         + '/token > /dev/null\n')
    else:
        volumes[0]['secret']['secretName'] = selection['push']['secret']
    return items


def network_policy(selection, openshift=True):
    """The replacement egress of the ai-sdlc-ci-registry NetworkPolicy (the
    push Task's pods) for the selection, or None for zot (the committed
    policy). Non-zot modes resolve the registry by name, so DNS is added."""
    if selection['mode'] == 'zot':
        return None
    dns = ({'to': [{'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'openshift-dns'}},
                    'podSelector': {'matchLabels': {'dns.operator.openshift.io/daemonset-dns': 'default'}}}],
            'ports': [{'protocol': 'UDP', 'port': 5353}, {'protocol': 'TCP', 'port': 5353}]} if openshift else
           {'to': [{'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'kube-system'}}}],
            'ports': [{'protocol': 'UDP', 'port': 53}, {'protocol': 'TCP', 'port': 53}]})
    if selection['mode'] == 'internal':
        registry = {'to': [{'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': OPENSHIFT_REGISTRY_NAMESPACE}},
                            'podSelector': {'matchLabels': dict(OPENSHIFT_REGISTRY_POD_LABELS)}}],
                    'ports': [{'protocol': 'TCP', 'port': port(selection)}]}
    else:
        registry = {'to': [{'ipBlock': {'cidr': c}} for c in selection['egressCIDRs']], 'ports': [{'protocol': 'TCP', 'port': port(selection)}]}
    return [dns, registry]


CI_REGISTRY_POLICY = 'ai-sdlc-ci-registry'


def catalog(items, selection, openshift=True):
    """The CI catalog objects for the selection: push_task, and the
    ai-sdlc-ci-registry NetworkPolicy's egress replaced by network_policy.
    zot returns items unchanged."""
    if selection['mode'] == 'zot':
        return items
    items = push_task(items, selection)
    policies = [i for i in items if i.get('kind') == 'NetworkPolicy' and i.get('metadata', {}).get('name') == CI_REGISTRY_POLICY]
    if len(policies) > 1:
        raise ValueError('The catalog must hold at most one ' + CI_REGISTRY_POLICY + ' NetworkPolicy')
    for policy in policies:
        if policy['spec'].get('podSelector') != {'matchLabels': {'ai-sdlc.io/ci-egress': 'registry'}}:
            raise ValueError('The ' + CI_REGISTRY_POLICY + ' NetworkPolicy is not the reviewed registry egress')
        policy['spec']['egress'] = network_policy(selection, openshift)
    return items


def summary(selection, catalog_items=None, openshift=True):
    """What plan reports: the mode and its references, never credential
    contents (there are none to report: only names are known)."""
    result = {'mode': selection['mode'], 'registry': selection['registry'], 'tls': selection['tls'], 'push': selection['push']}
    for key in ('pull', 'egressCIDRs'):
        if key in selection:
            result[key] = selection[key]
    if selection['mode'] == 'internal':
        result['roleBindings'] = [IMAGE_BUILDER_BINDING, IMAGE_PULLER_BINDING]
    if selection['mode'] != 'zot':
        if catalog_items is not None:
            applied = [i for i in catalog(catalog_items, selection, openshift)
                       if (i.get('kind'), i['metadata']['name']) in (('Task', PUSH_TASK), ('NetworkPolicy', CI_REGISTRY_POLICY))]
            result['appliedCatalogSHA256'] = hashlib.sha256(json.dumps(applied, sort_keys=True, separators=(',', ':')).encode()).hexdigest()
    return result


# The integrated registry's operator configuration (cluster-scoped).
IMAGE_REGISTRY_CONFIG = 'configs.imageregistry.operator.openshift.io'
# Storage backends that serve blobs through a redirect to a presigned URL
# unless spec.disableRedirect is true.
REDIRECTING_STORAGE = ('s3', 'gcs', 'azure', 'swift', 'ibmcos', 'oss')


def internal_preflight(run, kubectl):
    """Read-only, before any change: the integrated registry serves blobs
    itself. With object storage and spec.disableRedirect not true it answers
    blob reads with a redirect the delivery controller never follows, so
    every delivery would stop as registry-unavailable. Reads only the
    operator configuration's management state, storage type and
    disableRedirect."""
    found = run(kubectl + ['get', IMAGE_REGISTRY_CONFIG, 'cluster', '-o', 'json'], capture_output=True, check=False)
    if found.returncode != 0 or not found.stdout.strip():
        raise ValueError('--delivery-registry internal requires the OpenShift integrated registry '
                         '(' + IMAGE_REGISTRY_CONFIG + '/cluster not readable)')
    spec = json.loads(found.stdout).get('spec') or {}
    if spec.get('managementState') == 'Removed':
        raise ValueError('--delivery-registry internal requires the OpenShift integrated registry, but its operator '
                         'managementState is Removed (the bare-metal default). Enable it with storage first: '
                         "oc patch " + IMAGE_REGISTRY_CONFIG + "/cluster --type merge -p '{\"spec\":{\"managementState\":\"Managed\"}}' "
                         '(docs/operations/openshift.md#delivery-registry)')
    storage = sorted(k for k in (spec.get('storage') or {}) if k in REDIRECTING_STORAGE)
    if storage and spec.get('disableRedirect') is not True:
        raise ValueError('The integrated registry uses ' + storage[0] + ' storage with redirects on; the delivery controller '
                         'never follows them. Turn them off once per cluster: oc patch ' + IMAGE_REGISTRY_CONFIG + '/cluster '
                         "--type merge -p '{\"spec\":{\"disableRedirect\":true}}' (docs/operations/openshift.md#delivery-registry)")
    return {'storage': storage[0] if storage else 'non-redirecting', 'disableRedirect': spec.get('disableRedirect') is True}
