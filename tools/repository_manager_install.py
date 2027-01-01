"""Installer support for the repository manager (docs/operations/repository-manager.md).

Two exclusive choices with ``plan`` and ``local``:

- ``--repository-manager nexus`` renders the chart's ``repositoryManager``
  section: Sonatype Nexus Repository Community Edition in
  ai-sdlc-dependencies, provisioned by its sidecar. The installer checks the
  memory and pid budget first, creates the namespace (with this release's
  ownership metadata, so Helm adopts it) and the admin Secret before the
  chart, because the pod mounts the Secret.
- ``--repository-manager-url URL`` uses an existing Nexus or Artifactory
  Maven group; nothing runs in the cluster for it. An optional
  ``--repository-manager-credential-file`` (one ``username:password`` line)
  becomes the owned Secret ai-sdlc-repository-manager-credential in the
  consumer namespace, and the owned NetworkPolicy
  ai-sdlc-ci-repository-manager-external gives labelled consumers DNS and
  the manager's port.

Either way the installer publishes the consumer contract, the ConfigMap
ai-sdlc-maven-settings (a Maven settings.xml mirroring everything to the
group), in the consumer namespace ai-sdlc-ci once that namespace exists.
Omitting both options on a later install removes what an earlier one
created. No credential is ever printed, logged or decoded: the admin password
goes from the generator straight into the Secret, and Secrets are inspected by
metadata and key names only.
"""
import ipaddress
import json
from pathlib import Path
import re
import secrets
import subprocess
from xml.sax.saxutils import escape

import kind_nodes

NAMESPACE = 'ai-sdlc-dependencies'
CI_NAMESPACE = 'ai-sdlc-ci'
RELEASE, RELEASE_NAMESPACE = 'ai-sdlc', 'ai-sdlc-runtime'
ADMIN_SECRET = 'repository-manager-admin'
CREDENTIAL_SECRET = 'ai-sdlc-repository-manager-credential'
SETTINGS = 'ai-sdlc-maven-settings'
SERVICE, PORT = 'repository-manager', 8081
GROUP_PATH = '/repository/maven-public/'
MIRROR_ID = 'ai-sdlc-repository-manager'
CONSUMER_LABEL = {'ai-sdlc.io/ci-egress': 'repository-manager'}
OWNER = 'ai-sdlc.io/cluster-uid'
# The chart's Namespace labels (templates/dependencies-namespace.yaml).
NAMESPACE_LABELS = {'app.kubernetes.io/part-of': 'ai-sdlc', 'pod-security.kubernetes.io/enforce': 'restricted'}
# The bounded JVM and container (chart values; test_repository_manager_install
# keeps them equal to values.yaml). Measured on Nexus 3.99.0 with these
# settings: about 1.2 GB resident and 115 threads when idle.
HEAP_MIB, DIRECT_MIB, MEMORY_MIB = 768, 512, 2048
SIDECAR_MIB = 64
MIB = 1024 ** 2
URL = re.compile(r'https://(?P<host>[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+'
                 r'|(?:[0-9]{1,3}\.){3}[0-9]{1,3})(?::(?P<port>[0-9]{1,5}))?(?P<path>(/[A-Za-z0-9._~-]+)*/)')
CREDENTIAL = re.compile(r'([A-Za-z0-9._@+-]{1,128}):([\x21-\x7e]{1,512})')
PRIVATE = [ipaddress.ip_network(n) for n in ('0.0.0.0/8', '10.0.0.0/8', '100.64.0.0/10', '127.0.0.0/8',
                                             '169.254.0.0/16', '172.16.0.0/12', '192.168.0.0/16', '224.0.0.0/4')]
# Never reachable by any repository manager path.
NEVER = [ipaddress.ip_network(n) for n in ('0.0.0.0/8', '127.0.0.0/8', '169.254.0.0/16', '224.0.0.0/4')]
# The public-address rule of the dependency proxy and the CI fetch policy.
PUBLIC_EXCEPT = ['0.0.0.0/8', '10.0.0.0/8', '100.64.0.0/10', '127.0.0.0/8', '169.254.0.0/16', '172.16.0.0/12',
                 '192.0.0.0/24', '192.0.2.0/24', '192.168.0.0/16', '198.18.0.0/15', '198.51.100.0/24',
                 '203.0.113.0/24', '224.0.0.0/4', '240.0.0.0/4']
EXTERNAL_POLICY = 'ai-sdlc-ci-repository-manager-external'
OPTIONS = ('repository_manager', 'repository_manager_url', 'repository_manager_credential_file',
           'repository_manager_accept_terms', 'repository_manager_egress_cidr')


def selected(args):
    return any(getattr(args, name, None) not in (None, False, []) for name in OPTIONS)


def valid_url(value):
    """An external repository group: HTTPS, a DNS name or IPv4 address, an
    optional port, a path ending in "/", no credentials, query or fragment.
    The character set keeps it literal in settings.xml."""
    if not isinstance(value, str) or len(value) > 512:
        return False
    match = URL.fullmatch(value)
    if not match:
        return False
    if match.group('port') is not None and not 1 <= int(match.group('port')) <= 65535:
        return False
    host = match.group('host')
    if re.fullmatch(r'[0-9.]+', host):
        try:
            address = ipaddress.ip_address(host)
        except ValueError:
            return False
        if address.is_loopback or address.is_link_local or address.is_unspecified:
            return False
    return True


def egress_cidrs(values, public=True):
    """Validated IPv4 networks; public only for the in-cluster manager's
    upstream, which must never reach cluster, node or private addresses. An
    external manager is often on a private network, but never loopback,
    link-local or multicast."""
    result = []
    for value in values or []:
        try:
            network = ipaddress.IPv4Network(value, strict=True)
        except ValueError:
            raise ValueError('--repository-manager-egress-cidr takes IPv4 networks such as 151.101.0.0/16') from None
        if any(network.overlaps(p) for p in (PRIVATE if public else NEVER)):
            raise ValueError('--repository-manager-egress-cidr must be a public network for --repository-manager nexus, '
                             'and never loopback, link-local, multicast or 0.0.0.0/8')
        result.append(str(network))
    if len(result) > 32 or len(set(result)) != len(result):
        raise ValueError('--repository-manager-egress-cidr takes at most 32 distinct networks')
    return result


def parse(args):
    """The validated selection, or None. Raises before any effect."""
    if not selected(args):
        return None
    if args.command not in ('plan', 'local') or getattr(args, 'configure_prepared', False):
        # The prepared transition renders from its durable intent, which does
        # not record the option; refuse rather than silently omit it.
        raise ValueError('--repository-manager options require plan or local without --configure-prepared')
    if getattr(args, 'platform', 'kind') == 'konflux':
        raise ValueError('The repository manager is not supported on the Konflux platform yet')
    mode, url = args.repository_manager, args.repository_manager_url
    if (mode is None) == (url is None):
        raise ValueError('Choose one of --repository-manager nexus and --repository-manager-url')
    if mode is not None:
        if mode != 'nexus':
            raise ValueError('--repository-manager takes nexus')
        if args.repository_manager_credential_file is not None:
            raise ValueError('--repository-manager-credential-file is for --repository-manager-url; the in-cluster '
                             'manager serves consumers read-only without a credential')
        if not args.repository_manager_accept_terms:
            raise ValueError('--repository-manager nexus runs Sonatype Nexus Repository Community Edition, whose EULA '
                             'and mandatory usage telemetry provisioning would accept: review them and add '
                             '--repository-manager-accept-terms')
        return {'mode': 'nexus', 'upstreamCIDRs': egress_cidrs(args.repository_manager_egress_cidr)}
    if args.repository_manager_accept_terms:
        raise ValueError('--repository-manager-accept-terms is for --repository-manager nexus')
    if not valid_url(url):
        raise ValueError('--repository-manager-url must be an https:// URL of a Maven group, without credentials, '
                         'query or fragment, whose path ends in / (for example '
                         'https://nexus.example.com/repository/maven-public/)')
    selection = {'mode': 'external', 'url': url, 'port': url_port(url),
                 'egressCIDRs': egress_cidrs(args.repository_manager_egress_cidr, public=False)}
    if args.repository_manager_credential_file is not None:
        # The trusted dependency stage reads the credential into its maven
        # step; its egress must then be pinned to the manager's networks,
        # never every public address on the manager's port.
        if not selection['egressCIDRs']:
            raise ValueError('--repository-manager-credential-file requires --repository-manager-egress-cidr: the '
                             'dependency stage that reads the credential may reach only the manager\'s networks')
        # Read and checked now, before any effect; kept only in memory.
        selection['credential'] = read_credential(args.repository_manager_credential_file)
    return selection


def url_port(url):
    match = URL.fullmatch(url)
    return int(match.group('port') or 443)


def read_credential(path):
    """One "username:password" line (HTTP basic user-pass). Errors never
    quote the file's content."""
    try:
        raw = Path(path).read_bytes()
    except OSError:
        raise ValueError('Cannot read --repository-manager-credential-file') from None
    if len(raw) > 1024:
        raise ValueError('--repository-manager-credential-file exceeds 1 KiB')
    try:
        text = raw.decode('ascii')
    except UnicodeDecodeError:
        raise ValueError('--repository-manager-credential-file must be ASCII') from None
    text = text[:-1] if text.endswith('\n') else text
    match = CREDENTIAL.fullmatch(text)
    if not match:
        raise ValueError('--repository-manager-credential-file must hold one username:password line')
    return {'username': match.group(1), 'password': match.group(2)}


def values(selection):
    """Chart values for the in-cluster manager; None for an external one."""
    if selection is None or selection['mode'] != 'nexus':
        return None
    return {'enabled': True, 'acceptTerms': True, 'heapMiB': HEAP_MIB, 'directMemoryMiB': DIRECT_MIB,
            'memoryMiB': MEMORY_MIB, 'upstreamCIDRs': selection['upstreamCIDRs']}


def refresh_allowed(selection):
    """Whether the delivery controller may refresh the CI cache through this
    manager: always with the in-cluster manager (its consumers reach only its
    pods), and with an external one only when --repository-manager-egress-cidr
    pins the consumers' egress to its networks (otherwise they may reach any
    public address on its port)."""
    return selection is not None and (selection['mode'] == 'nexus' or bool(selection.get('egressCIDRs')))


def task_selection(selection):
    """What the Tekton CI installer needs to apply the maven-dependencies Task
    in repository manager mode (tekton_ci_install.repository_manager_task):
    the mode and whether a reader credential exists, never the credential."""
    if selection is None:
        return None
    return {'mode': selection['mode'], 'credential': 'credential' in selection}


def plan(selection):
    if selection is None:
        return None
    if selection['mode'] == 'external':
        return {'mode': 'external', 'url': selection['url'], 'credential': 'credential' in selection,
                'consumerSettings': CI_NAMESPACE + '/' + SETTINGS, 'consumerLabel': CONSUMER_LABEL,
                'dependencyTask': 'maven-dependencies resolves through the manager (egress label repository-manager)',
                'deliveryRefresh': ('allowed' if selection['egressCIDRs'] else
                                    'off: an external manager needs --repository-manager-egress-cidr'),
                'consumerEgress': {'port': selection['port'], 'cidrs': selection['egressCIDRs'] or 'public'}}
    return {'mode': 'nexus', 'namespace': NAMESPACE, 'service': SERVICE + ':' + str(PORT),
            'group': GROUP_PATH, 'memoryMiB': MEMORY_MIB + SIDECAR_MIB, 'heapMiB': HEAP_MIB,
            'directMemoryMiB': DIRECT_MIB, 'upstreamCIDRs': selection['upstreamCIDRs'] or 'public',
            'consumerSettings': CI_NAMESPACE + '/' + SETTINGS, 'consumerLabel': CONSUMER_LABEL,
            'dependencyTask': 'maven-dependencies resolves through the manager (egress label repository-manager)'}


def host_memory(meminfo=Path('/proc/meminfo')):
    try:
        for line in meminfo.read_text().splitlines():
            name, _, rest = line.partition(':')
            if name == 'MemTotal':
                return int(rest.split()[0]) * 1024
    except (OSError, ValueError, IndexError):
        pass
    return None


def memory_budget(node_memory=None, workers=0, meminfo=Path('/proc/meminfo')):
    """Refuse a host or capped node that cannot hold the manager next to the
    smallest node the installer accepts (kind_nodes.MIN_MEMORY). Without
    workers the manager shares the single node, so a --node-memory cap must
    hold both; with workers it runs on the uncapped control plane."""
    need = (MEMORY_MIB + SIDECAR_MIB) * MIB
    required = kind_nodes.MIN_MEMORY + need
    report = {'repositoryManagerBytes': need, 'requiredBytes': required}
    if node_memory is not None and not workers:
        report['nodeMemory'] = node_memory
        if node_memory < required:
            raise ValueError('--node-memory %d MiB cannot hold the repository manager (%d MiB: a %d MiB heap, %d MiB '
                             'direct memory and JVM overhead, plus its provisioner) next to the %d MiB a node needs; '
                             'raise --node-memory to at least %d MiB, or add --workers so it runs on the control plane'
                             % (node_memory // MIB, need // MIB, HEAP_MIB, DIRECT_MIB, kind_nodes.MIN_MEMORY // MIB,
                                required // MIB))
    total = host_memory(meminfo)
    if total is not None:
        report['hostMemory'] = total
        if total < required:
            raise ValueError('The host has %d MiB of memory; the repository manager needs %d MiB next to the %d MiB '
                             'a node needs; use --repository-manager-url with an existing repository manager instead'
                             % (total // MIB, need // MIB, kind_nodes.MIN_MEMORY // MIB))
    return report


def quantity(value):
    """Kubernetes memory quantity to bytes (the forms nodes and pods report)."""
    units = {'Ki': 1024, 'Mi': MIB, 'Gi': 1024 ** 3, 'Ti': 1024 ** 4, 'k': 1000, 'M': 1000 ** 2, 'G': 1000 ** 3,
             'T': 1000 ** 4, '': 1}
    match = re.fullmatch(r'([0-9]+)(Ki|Mi|Gi|Ti|k|M|G|T|)', str(value))
    if not match:
        if re.fullmatch(r'[0-9]+(\.[0-9]+)?e[0-9]+', str(value)):
            return int(float(value))
        raise ValueError('Unreadable memory quantity')
    return int(match.group(1)) * units[match.group(2)]


def require_schedulable(run, kubectl):
    """The scheduler's view before the chart: some node without a NoSchedule
    or NoExecute taint (the pod tolerates none) must have the manager's
    memory request unreserved. A reinstall does not count the running
    manager against itself."""
    nodes = json.loads(run(kubectl + ['get', 'nodes', '-o', 'json'], capture_output=True).stdout)['items']
    pods = json.loads(run(kubectl + ['get', 'pods', '--all-namespaces', '-o', 'json'], capture_output=True).stdout)['items']
    need = (MEMORY_MIB + SIDECAR_MIB) * MIB
    free = {}
    for node in nodes:
        if node.get('spec', {}).get('unschedulable') or any(
                t.get('effect') in ('NoSchedule', 'NoExecute') for t in node.get('spec', {}).get('taints', []) or []):
            continue
        free[node['metadata']['name']] = quantity(node['status']['allocatable']['memory'])
    for pod in pods:
        meta, spec = pod['metadata'], pod.get('spec', {})
        if (spec.get('nodeName') not in free or pod.get('status', {}).get('phase') in ('Succeeded', 'Failed')
                or (meta.get('namespace') == NAMESPACE
                    and meta.get('labels', {}).get('app.kubernetes.io/component') == SERVICE)):
            continue
        for container in spec.get('containers', []):
            request = container.get('resources', {}).get('requests', {}).get('memory')
            if request:
                free[spec['nodeName']] -= quantity(request)
    best = max(free.values()) if free else 0
    if best < need:
        raise ValueError('No schedulable node has %d MiB of unreserved memory for the repository manager (largest: %d '
                         'MiB); free memory, add --node-memory headroom, or use --repository-manager-url'
                         % (need // MIB, max(best, 0) // MIB))
    return {'requestBytes': need, 'largestUnreservedBytes': best}


def _get(run, kubectl, kind, name, namespace, template):
    """One field set of an object through a Go template, or None when absent:
    never the object's data."""
    result = run(kubectl + ['get', kind, name, '-n', namespace, '--ignore-not-found', '-o', 'go-template=' + template],
                 capture_output=True)
    return result.stdout if result.stdout.strip() else None


def namespace_exists(run, kubectl, name):
    return bool(run(kubectl + ['get', 'namespace', name, '--ignore-not-found', '-o', 'name'],
                    capture_output=True).stdout.strip())


def ensure_namespace(run, kubectl):
    """Create ai-sdlc-dependencies with the chart's labels and this release's
    ownership metadata, so Helm adopts it, when it does not exist yet. An
    existing namespace (the dependency proxy's, or an earlier install's) is
    left to Helm."""
    if namespace_exists(run, kubectl, NAMESPACE):
        return 'kept'
    namespace = {'apiVersion': 'v1', 'kind': 'Namespace', 'metadata': {
        'name': NAMESPACE, 'labels': dict(NAMESPACE_LABELS, **{'app.kubernetes.io/managed-by': 'Helm'}),
        'annotations': {'meta.helm.sh/release-name': RELEASE, 'meta.helm.sh/release-namespace': RELEASE_NAMESPACE}}}
    run(kubectl + ['create', '-f', '-'], input=json.dumps(namespace), stdout=subprocess.DEVNULL)
    return 'created'


OWNER_TEMPLATE = '{{with .metadata.annotations}}{{index . "' + OWNER + '"}}{{end}}'
SECRET_TEMPLATE = '{{.type}}|' + OWNER_TEMPLATE + '|{{with .data}}{{range $k, $v := .}}{{$k}},{{end}}{{end}}'


def secret_state(run, kubectl, name, namespace, cluster_uid, keys):
    """'absent', 'owned', or a refusal: by type, owner annotation and key
    names only."""
    found = _get(run, kubectl, 'secret', name, namespace, SECRET_TEMPLATE)
    if found is None:
        return 'absent'
    kind, owner, names = found.strip().split('|', 2)
    if kind != 'Opaque' or owner != cluster_uid or sorted(filter(None, names.split(','))) != sorted(keys):
        raise ValueError('Refusing to adopt a Secret without matching installation ownership: ' + namespace + '/' + name)
    return 'owned'


def owned_secret(name, namespace, cluster_uid, data, component):
    return {'apiVersion': 'v1', 'kind': 'Secret', 'type': 'Opaque', 'metadata': {
        'name': name, 'namespace': namespace,
        'labels': {'app.kubernetes.io/part-of': 'ai-sdlc', 'app.kubernetes.io/component': component},
        'annotations': {OWNER: cluster_uid}}, 'stringData': data}


def ensure_admin_secret(run, kubectl, cluster_uid):
    """The admin password Secret the provisioner sets; generated once and
    kept, so a reinstall never changes the password Nexus holds. Created with
    kubectl create (never apply, which would copy it into an annotation)."""
    if secret_state(run, kubectl, ADMIN_SECRET, NAMESPACE, cluster_uid, ['password']) == 'owned':
        return 'kept'
    secret = owned_secret(ADMIN_SECRET, NAMESPACE, cluster_uid, {'password': secrets.token_urlsafe(32)},
                          'repository-manager')
    run(kubectl + ['create', '-f', '-'], input=json.dumps(secret), stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL)
    return 'created'


def service_url(run, kubectl):
    """The in-cluster group URL by cluster IP: consumers have no DNS egress."""
    address = run(kubectl + ['get', 'service', SERVICE, '-n', NAMESPACE, '-o', 'jsonpath={.spec.clusterIP}'],
                  capture_output=True).stdout.strip()
    try:
        ipaddress.IPv4Address(address)
    except ValueError:
        raise ValueError('The repository manager Service has no IPv4 cluster IP') from None
    return 'http://%s:%d%s' % (address, PORT, GROUP_PATH)


def settings_xml(url, credential=False):
    """Maven settings for consumers: every repository mirrored to the group.
    With a credential, the server entry reads it from the environment of the
    trusted stage that mounts the credential Secret; the file never holds it."""
    server = ''
    if credential:
        server = ('  <servers>\n    <server>\n      <id>%s</id>\n'
                  '      <username>${env.AI_SDLC_REPOSITORY_MANAGER_USERNAME}</username>\n'
                  '      <password>${env.AI_SDLC_REPOSITORY_MANAGER_PASSWORD}</password>\n'
                  '    </server>\n  </servers>\n' % MIRROR_ID)
    return ('<?xml version="1.0" encoding="UTF-8"?>\n'
            '<!-- ai-sdlc repository manager consumer settings (docs/operations/repository-manager.md). -->\n'
            '<settings xmlns="http://maven.apache.org/SETTINGS/1.2.0"\n'
            '          xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"\n'
            '          xsi:schemaLocation="http://maven.apache.org/SETTINGS/1.2.0 '
            'https://maven.apache.org/xsd/settings-1.2.0.xsd">\n'
            + server +
            '  <mirrors>\n    <mirror>\n      <id>%s</id>\n      <name>ai-sdlc repository manager</name>\n'
            '      <url>%s</url>\n      <mirrorOf>*</mirrorOf>\n    </mirror>\n  </mirrors>\n</settings>\n'
            % (MIRROR_ID, escape(url)))


def settings_configmap(url, mode, credential, cluster_uid):
    return {'apiVersion': 'v1', 'kind': 'ConfigMap', 'metadata': {
        'name': SETTINGS, 'namespace': CI_NAMESPACE,
        'labels': {'app.kubernetes.io/part-of': 'ai-sdlc', 'app.kubernetes.io/component': 'repository-manager'},
        'annotations': {OWNER: cluster_uid}},
        'data': {'settings.xml': settings_xml(url, credential), 'url': url, 'mode': mode,
                 'consumer-label': 'ai-sdlc.io/ci-egress=repository-manager'}}


def external_policy(selection, cluster_uid):
    """Egress of labelled consumers to an external manager: DNS (its host is
    a name) and its port on the given networks or, by default, public
    addresses. The in-cluster manager needs none of this: the catalog's
    ai-sdlc-ci-repository-manager policy admits exactly its pods."""
    if selection['egressCIDRs']:
        peers = [{'ipBlock': {'cidr': cidr}} for cidr in selection['egressCIDRs']]
    else:
        peers = [{'ipBlock': {'cidr': '0.0.0.0/0', 'except': PUBLIC_EXCEPT}}]
    return {'apiVersion': 'networking.k8s.io/v1', 'kind': 'NetworkPolicy', 'metadata': {
        'name': EXTERNAL_POLICY, 'namespace': CI_NAMESPACE,
        'labels': {'app.kubernetes.io/part-of': 'ai-sdlc', 'app.kubernetes.io/component': 'repository-manager'},
        'annotations': {OWNER: cluster_uid}},
        'spec': {'podSelector': {'matchLabels': dict(CONSUMER_LABEL)}, 'policyTypes': ['Egress'], 'egress': [
            {'to': [{'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'kube-system'}},
                     'podSelector': {'matchLabels': {'k8s-app': 'kube-dns'}}}],
             'ports': [{'protocol': 'UDP', 'port': 53}, {'protocol': 'TCP', 'port': 53}]},
            {'to': peers, 'ports': [{'protocol': 'TCP', 'port': selection['port']}]}]}}


def _owned(run, kubectl, kind, name, namespace, cluster_uid):
    owner = _get(run, kubectl, kind, name, namespace, 'found|' + OWNER_TEMPLATE)
    if owner is None:
        return None
    if owner.strip().split('|', 1)[1] != cluster_uid:
        raise ValueError('Refusing to modify %s %s/%s without matching installation ownership' % (kind, namespace, name))
    return True


def publish_consumer_contract(run, kubectl, cluster_uid, selection, url):
    """The ConfigMap (and, for an external manager with a credential, the
    credential Secret) in the consumer namespace; skipped until Tekton CI
    has created that namespace."""
    if not namespace_exists(run, kubectl, CI_NAMESPACE):
        return {'published': False, 'reason': CI_NAMESPACE + ' does not exist yet; install with --tekton-ci'}
    credential = selection.get('credential')
    _owned(run, kubectl, 'configmap', SETTINGS, CI_NAMESPACE, cluster_uid)
    configmap = settings_configmap(url, selection['mode'], credential is not None, cluster_uid)
    apply = kubectl + ['apply', '--server-side', '--field-manager', 'ai-sdlc-repository-manager', '-f', '-']
    run(apply, input=json.dumps(configmap), stdout=subprocess.DEVNULL)
    external = _owned(run, kubectl, 'networkpolicy', EXTERNAL_POLICY, CI_NAMESPACE, cluster_uid)
    if selection['mode'] == 'external':
        run(apply, input=json.dumps(external_policy(selection, cluster_uid)), stdout=subprocess.DEVNULL)
    elif external:
        run(kubectl + ['delete', 'networkpolicy', EXTERNAL_POLICY, '-n', CI_NAMESPACE, '--wait=true'],
            stdout=subprocess.DEVNULL)
    state = secret_state(run, kubectl, CREDENTIAL_SECRET, CI_NAMESPACE, cluster_uid, ['username', 'password'])
    if credential is not None:
        secret = owned_secret(CREDENTIAL_SECRET, CI_NAMESPACE, cluster_uid, credential, 'repository-manager')
        # The file is the source of truth: replace (never apply) the Secret.
        run(kubectl + ['replace' if state == 'owned' else 'create', '-f', '-'], input=json.dumps(secret),
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    elif state == 'owned':
        run(kubectl + ['delete', 'secret', CREDENTIAL_SECRET, '-n', CI_NAMESPACE, '--wait=true'],
            stdout=subprocess.DEVNULL)
    return {'published': True, 'configMap': CI_NAMESPACE + '/' + SETTINGS, 'url': url,
            **({'networkPolicy': CI_NAMESPACE + '/' + EXTERNAL_POLICY} if selection['mode'] == 'external' else {}),
            **({'credentialSecret': CI_NAMESPACE + '/' + CREDENTIAL_SECRET} if credential is not None else {})}


def remove(run, kubectl, cluster_uid, contract=True):
    """Delete what an earlier selection created and this installation owns:
    the consumer contract (unless contract is False, when an external manager
    replaces the in-cluster one and has just republished it) and the admin
    Secret. Run after the chart, which removes the manager itself (and the
    namespace when the dependency proxy is not installed either)."""
    removed = []
    if contract and namespace_exists(run, kubectl, CI_NAMESPACE):
        if _owned(run, kubectl, 'configmap', SETTINGS, CI_NAMESPACE, cluster_uid):
            run(kubectl + ['delete', 'configmap', SETTINGS, '-n', CI_NAMESPACE, '--wait=true'], stdout=subprocess.DEVNULL)
            removed.append(CI_NAMESPACE + '/' + SETTINGS)
        if _owned(run, kubectl, 'networkpolicy', EXTERNAL_POLICY, CI_NAMESPACE, cluster_uid):
            run(kubectl + ['delete', 'networkpolicy', EXTERNAL_POLICY, '-n', CI_NAMESPACE, '--wait=true'],
                stdout=subprocess.DEVNULL)
            removed.append(CI_NAMESPACE + '/' + EXTERNAL_POLICY)
        if secret_state(run, kubectl, CREDENTIAL_SECRET, CI_NAMESPACE, cluster_uid, ['username', 'password']) == 'owned':
            run(kubectl + ['delete', 'secret', CREDENTIAL_SECRET, '-n', CI_NAMESPACE, '--wait=true'],
                stdout=subprocess.DEVNULL)
            removed.append(CI_NAMESPACE + '/' + CREDENTIAL_SECRET)
    if namespace_exists(run, kubectl, NAMESPACE) and secret_state(
            run, kubectl, ADMIN_SECRET, NAMESPACE, cluster_uid, ['password']) == 'owned':
        run(kubectl + ['delete', 'secret', ADMIN_SECRET, '-n', NAMESPACE, '--wait=true'], stdout=subprocess.DEVNULL)
        removed.append(NAMESPACE + '/' + ADMIN_SECRET)
    return removed
