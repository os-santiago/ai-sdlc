"""In-cluster check of console.route.oauthCIDRs for ./install.sh openshift up (#1315).

The flow console's oauth-proxy redeems the login code at the OAuth server's
token endpoint, which the API server advertises in
/.well-known/oauth-authorization-server (oauth-openshift.apps.<domain>). The
console NetworkPolicy admits that egress only to console.route.oauthCIDRs. On
a cluster with split-horizon DNS the host resolves to an internal ingress VIP
inside the cluster and to a public load balancer outside it. An operator who
resolves it from a workstation lists the public address, the proxy's
connection to the VIP is dropped, and every login ends in 504 Gateway
Time-out.

With console.route, up resolves the token endpoint's host from inside the
cluster, as the administrator, before the installer runs:

1. it reads the token endpoint from the API server (a read, no Secret);
2. it runs one short-lived pod (`getent ahostsv4 HOST`, the reviewed UBI
   image that the bridge egress probe pins, admitted by restricted-v2) in
   the network probe namespace that up prepares for the installer service
   account (ai-sdlc-netcheck), or, with installerIdentity.mode kubeconfig,
   in a temporary probe namespace of its own, deleted afterwards. A
   namespace whose deletion failed is removed by the bridge probe's stale
   cleanup (a later up in kubeconfig mode or with modelBridge, and down) only
   once it is older than bridge_egress.STALE_SECONDS (6 hours), because a
   younger one may belong to a concurrent run;
3. it compares the IPv4 addresses the pod printed with oauthCIDRs.

It only warns. up never adds the resolved address: every egress network
of the installation is a reviewed value of the configuration file, and an
unauthenticated DNS answer must not widen a NetworkPolicy on its own. A
missing address is not a refusal either: the console Route is optional, the
rest of the installation works, and a closed policy fails closed (the login
fails, nothing more is reachable). The warning names the address to add,
and the check itself failing is also a warning, never a failed up.
"""
import contextlib
import ipaddress
import json
import re
import secrets
import shlex
import subprocess
from urllib.parse import urlsplit

import install_model_probe
import openshift_bridge_egress as bridge_egress
import openshift_installer_identity as installer_identity

DISCOVERY = '/.well-known/oauth-authorization-server'
UNCOVERED = 'console-oauth-cidr-uncovered'
UNCHECKED = 'console-oauth-cidr-unchecked'
DOCS = 'docs/operations/openshift.md#oauth-host-addresses'
POD_PREFIX = 'oauth-resolve-'
RUN_LABEL = 'ai-sdlc.io/oauth-resolve'
# The pod's whole window: creation (with admission retries), the image pull
# and getent's answer.
RESOLVE_SECONDS = 120
POLL_SECONDS = 2
# More in-cluster addresses than this is not a split-horizon VIP: the check
# reports it as unchecked instead of comparing a partial list.
MAX_ADDRESSES = 16
_HOST = re.compile(r'[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?(\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)+')


def token_host(cluster):
    """The host of the OAuth token endpoint the API server advertises (what
    oauth-proxy's openshift provider discovers and posts the code to)."""
    result = cluster.read(cluster.kubectl + ['get', '--raw', DISCOVERY])
    if result.returncode != 0:
        lines = (result.stderr or '').strip().splitlines()
        raise ValueError('cannot read ' + DISCOVERY + ' (kubectl exit %d): %s'
                         % (result.returncode, lines[-1] if lines else 'no detail'))
    document = json.loads(result.stdout or '')
    endpoint = document.get('token_endpoint') if isinstance(document, dict) else None
    parts = urlsplit(endpoint) if isinstance(endpoint, str) else None
    host = (parts.hostname or '') if parts is not None else ''
    if parts is None or parts.scheme != 'https' or not _HOST.fullmatch(host) or len(host) > 253:
        raise ValueError(DISCOVERY + ' advertises no https token URL with a DNS host')
    return host


def resolver_pod(namespace, name, run_id, host, image, seconds):
    """One short-lived pod that prints the IPv4 addresses of host, admitted
    by restricted-v2 unchanged (openshift.io/required-scc: the administrator
    creating it may use every SCC, as for the bridge egress probe)."""
    return {'apiVersion': 'v1', 'kind': 'Pod',
            'metadata': {'name': name, 'namespace': namespace, 'labels': {RUN_LABEL: run_id},
                         'annotations': {bridge_egress.REQUIRED_SCC_ANNOTATION: bridge_egress.REQUIRED_SCC}},
            'spec': {'restartPolicy': 'Never', 'automountServiceAccountToken': False, 'enableServiceLinks': False,
                     'activeDeadlineSeconds': seconds, 'terminationGracePeriodSeconds': 0,
                     'securityContext': {'runAsNonRoot': True, 'seccompProfile': {'type': 'RuntimeDefault'}},
                     'containers': [{'name': 'resolve', 'image': image, 'imagePullPolicy': 'IfNotPresent',
                                     'command': ['getent', 'ahostsv4', host],
                                     'resources': {'requests': {'cpu': '10m', 'memory': '16Mi'},
                                                   'limits': {'cpu': '100m', 'memory': '64Mi'}},
                                     'securityContext': {'allowPrivilegeEscalation': False, 'readOnlyRootFilesystem': True,
                                                         'runAsNonRoot': True, 'capabilities': {'drop': ['ALL']}}}]}}


def parse_addresses(text):
    """The distinct IPv4 addresses of `getent ahostsv4` output (first column
    of each line), sorted, all of them; anything else is ignored."""
    found = set()
    for line in (text or '').splitlines():
        fields = line.split()
        if not fields:
            continue
        try:
            found.add(ipaddress.IPv4Address(fields[0]))
        except ValueError:
            continue
    return [str(address) for address in sorted(found)]


@contextlib.contextmanager
def resolver_namespace(cluster, config, cluster_uid, prepared):
    """Where the pod runs: the prepared network probe namespace (installer
    service account mode, created by the bootstrap tier), or a temporary
    probe namespace that up owns, deleted afterwards."""
    if prepared:
        bridge_egress.wait_namespace_ready(cluster, installer_identity.NETWORK_PROBE_NAMESPACE)
        yield installer_identity.NETWORK_PROBE_NAMESPACE
        return
    bridge_egress.remove_stale_namespaces(cluster, cluster_uid, config['cluster'])
    name = bridge_egress.NAMESPACE + '-' + secrets.token_hex(4)
    cluster.create(bridge_egress.namespace_object(name, cluster_uid, config['cluster']))
    try:
        bridge_egress.wait_namespace_ready(cluster, name)
        yield name
    finally:
        try:
            cluster.delete('namespace', name)
        except (OSError, ValueError, subprocess.SubprocessError):
            pass  # owned and labelled: stale cleanup and down remove it after STALE_SECONDS


def resolve(cluster, namespace, host, image=bridge_egress.PROBE_IMAGE, seconds=RESOLVE_SECONDS):
    """The IPv4 addresses host resolves to from a pod in namespace. The pod
    is deleted afterwards, whatever happened."""
    run_id = secrets.token_hex(4)
    name = POD_PREFIX + run_id
    deadline = cluster.clock() + seconds
    try:
        bridge_egress.create_pod(cluster, resolver_pod(namespace, name, run_id, host, image, seconds), deadline)
        while True:
            item = cluster.get('pods', name, namespace=namespace) or {}
            phase = (item.get('status') or {}).get('phase')
            if phase in ('Succeeded', 'Failed'):
                break
            if cluster.clock() >= deadline:
                raise ValueError('the resolver pod %s/%s did not finish within %d s (last phase: %s)'
                                 % (namespace, name, seconds, phase or 'none'))
            cluster.sleep(POLL_SECONDS)
        if phase == 'Failed':
            # getent exits 2 when the name has no IPv4 address.
            raise ValueError('getent ahostsv4 found no IPv4 address for ' + host + ' inside the cluster')
        logs = cluster.run(cluster.kubectl + ['logs', '-n', namespace, name], capture_output=True, check=False)
        if logs.returncode != 0:
            raise ValueError('cannot read the resolver pod log (kubectl exit %d)' % logs.returncode)
        return parse_addresses(logs.stdout)
    finally:
        try:
            cluster.delete('pod', name, namespace)
        except (OSError, ValueError, subprocess.SubprocessError):
            pass  # its activeDeadlineSeconds stops it; the namespace cleanup removes it


def covered(address, networks):
    ip = ipaddress.IPv4Address(address)
    return any(ip in ipaddress.IPv4Network(network, strict=False) for network in networks)


def manual_check(host, kubeconfig=None, context=None):
    """The manual command, against the same cluster up checked: the path of
    the kubeconfig and the context name, shell-quoted (never the file's
    content)."""
    target = ''.join(' --' + flag + '=' + shlex.quote(str(value))
                     for flag, value in (('kubeconfig', kubeconfig), ('context', context)) if value)
    return ('resolve it from a pod, for example: oc' + target + ' run oauth-resolve -n ai-sdlc-netcheck --rm -i '
            '--restart=Never '
            '--annotations=' + bridge_egress.REQUIRED_SCC_ANNOTATION + '=' + bridge_egress.REQUIRED_SCC
            + ' --image=' + bridge_egress.PROBE_IMAGE + ' -- getent ahostsv4 ' + shlex.quote(host or 'OAUTH_HOST')
            + ', and add each address to console.route.oauthCIDRs (' + DOCS + ')')


def check(cluster, config, cluster_uid, prepared, seconds=RESOLVE_SECONDS):
    """The report of the check: the host, the in-cluster addresses and, when
    one is outside console.route.oauthCIDRs or the check could not run, a
    warning with its detail and remedy. Never raises for a failed check."""
    # Only compared, never echoed: the report names the resolved addresses.
    networks = config['console']['route']['oauthCIDRs']
    host = None
    try:
        host = token_host(cluster)
        if parse_addresses(host) == [host]:
            addresses = [host]  # an address literal: nothing to resolve
        else:
            with resolver_namespace(cluster, config, cluster_uid, prepared) as namespace:
                addresses = resolve(cluster, namespace, host, seconds=seconds)
        if not addresses:
            raise ValueError('getent printed no IPv4 address for ' + host)
        if len(addresses) > MAX_ADDRESSES:
            # Every address must be compared: a partial list could declare
            # coverage while a dropped address is outside the networks.
            raise ValueError('%s resolves to %d IPv4 addresses inside the cluster, more than the %d this check '
                             'compares' % (host, len(addresses), MAX_ADDRESSES))
    except (OSError, ValueError, subprocess.SubprocessError) as error:
        return {'checked': False, **({'host': host} if host else {}), 'warning': UNCHECKED,
                'detail': 'cannot resolve the OAuth host from inside the cluster: '
                          + install_model_probe.sanitize(str(error), limit=400),
                'remedy': 'console logins time out (504) when console.route.oauthCIDRs misses the address the OAuth '
                          'host resolves to inside the cluster; '
                          + manual_check(host, cluster.config.get('kubeconfig'), cluster.config.get('context'))}
    report = {'checked': True, 'host': host, 'resolvedInCluster': addresses}
    uncovered = [address for address in addresses if not covered(address, networks)]
    if uncovered:
        report.update(uncovered=uncovered, warning=UNCOVERED,
                      detail='inside the cluster ' + host + ' resolves to ' + ', '.join(addresses) + ', and '
                             + ', '.join(uncovered) + (' is' if len(uncovered) == 1 else ' are') + ' outside '
                             'console.route.oauthCIDRs: the console NetworkPolicy drops '
                             'the proxy\'s token request, so OpenShift logins end in 504 Gateway Time-out',
                      remedy='add ' + ', '.join('"' + address + '/32"' for address in uncovered) + ' to '
                             'console.route.oauthCIDRs (split-horizon DNS: the address seen from the workstation is '
                             'not the one the proxy reaches) and rerun up (' + DOCS + ')')
    return report


def warning_line(report):
    return report['warning'] + ': ' + report['detail'] + ' (' + report['remedy'] + ')'
