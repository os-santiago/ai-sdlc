"""Reach the flow console of one installation: ./install.sh console.

The console Service is ClusterIP and its NetworkPolicy admits no peer by
default, so a loopback port-forward is the access path
(docs/operations/flow-console.md#reach-it). This command runs it with the
installation's own kubeconfig and context (never ~/.kube/config), on a free
local port, and prints the URL. On OpenShift, when the chart exposes the
console through its authenticated Route (console.route,
docs/operations/openshift.md#flow-console-route), it prints the Route's
https URL instead and starts no port-forward. It reads no Secret and changes
nothing in the cluster.
"""
import argparse
import json
import re
import socket
import subprocess
import sys

import install

CONSOLE_PORT = 8091


def free_port(preferred=8080, address='127.0.0.1'):
    """preferred when free, otherwise a free port the kernel assigns."""
    for port in (preferred, 0):
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as probe:
            try:
                probe.bind((address, port))
            except OSError:
                continue
            return probe.getsockname()[1]
    raise ValueError('No free local port on ' + address)


def target(cluster):
    """kubeconfig and context of one recorded installation with the console."""
    state = install.state_dir(cluster)
    try:
        record = json.loads((state / 'installation.json').read_text())
    except FileNotFoundError:
        raise ValueError('No installation is recorded for cluster ' + cluster
                         + '; install it (./install.sh quickstart) or pass the --cluster you installed') from None
    except (OSError, ValueError):
        raise ValueError('The installation report of cluster ' + cluster + ' is unreadable; rerun ./install.sh local') from None
    if not isinstance(record, dict) or record.get('cluster') != cluster:
        raise ValueError('The installation report names another cluster; rerun ./install.sh local')
    if not record.get('flowConsoleEnabled'):
        raise ValueError('The flow console is not installed on cluster ' + cluster
                         + '; rerun the installation with --flow-console (docs/operations/flow-console.md)')
    kubeconfig = state / 'kubeconfig'
    if not kubeconfig.is_file():
        raise ValueError('The installation kubeconfig is absent; rerun ./install.sh local (it exports it again)')
    if record.get('platform') == 'openshift':
        try:
            context = json.loads((state / 'openshift-ownership.json').read_text())['context']
        except (OSError, ValueError, KeyError, TypeError):
            raise ValueError('The OpenShift installation record has no context; rerun ./install.sh local') from None
    else:
        context = 'kind-' + cluster
    return kubeconfig, context


# A DNS name as the router admits it in spec.host.
ROUTE_HOST = re.compile(r'[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?(\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)+')


def route_command(kubectl, kubeconfig, context):
    """Read-only: the console's Route as JSON (empty output when absent)."""
    return [kubectl, '--kubeconfig', str(kubeconfig), '--context', context, '-n', install.NAMESPACE,
            'get', 'route.route.openshift.io', install.CONSOLE_SERVICE, '--ignore-not-found', '-o', 'json']


def route_url(kubectl, kubeconfig, context, run):
    """https://<host>/ of the console's authenticated Route, or None when the
    installation has no console Route (the port-forward is then the access
    path). The Route always terminates TLS and the proxy behind it always
    requires an OpenShift login, so the URL is never an unauthenticated one."""
    result = run(route_command(kubectl, kubeconfig, context), capture_output=True, text=True, check=False)
    if result.returncode != 0:
        raise ValueError('Cannot read the flow console Route (exit status %d): check ./install.sh doctor'
                         % result.returncode)
    text = (result.stdout or '').strip()
    if not text:
        return None
    try:
        route = json.loads(text)
    except ValueError:
        raise ValueError('The flow console Route is unreadable') from None
    host = admitted_host(route, 'flow console Route')
    # Only a host a router admitted serves the console.
    if host is None:
        raise ValueError('No router has admitted the flow console Route (status.ingress Admitted); '
                         'check oc describe route ' + install.CONSOLE_SERVICE + ' -n ' + install.NAMESPACE)
    return 'https://' + host + '/'


def admitted_host(route, what='Route'):
    """The host a router admitted (status.ingress[] with Admitted=True) for
    the Route's current spec.host, or None when no router admitted it. A
    status left from an earlier host (spec.host just changed) never counts.
    Shared with ./install.sh openshift up and status."""
    try:
        ingresses = (route.get('status') or {}).get('ingress') or []
        spec_host = (route.get('spec') or {}).get('host')
        admitted = [i for i in ingresses if isinstance(i, dict) and (not spec_host or i.get('host') == spec_host) and any(
            isinstance(c, dict) and c.get('type') == 'Admitted' and c.get('status') == 'True' for c in i.get('conditions') or [])]
    except (AttributeError, TypeError):
        raise ValueError('The ' + what + ' is unreadable') from None
    if not admitted:
        return None
    host = admitted[0].get('host')
    if not isinstance(host, str) or len(host) > 253 or not ROUTE_HOST.fullmatch(host):
        raise ValueError('The ' + what + ' has an invalid host')
    return host


def openshift(cluster):
    """Whether the recorded installation (already checked by target) is on OpenShift."""
    return json.loads((install.state_dir(cluster) / 'installation.json').read_text()).get('platform') == 'openshift'


def command(kubectl, kubeconfig, context, port, address='127.0.0.1'):
    return [kubectl, '--kubeconfig', str(kubeconfig), '--context', context, '-n', install.NAMESPACE,
            'port-forward', '--address', address, 'svc/' + install.CONSOLE_SERVICE, '%d:%d' % (port, CONSOLE_PORT)]


def main(argv, run=subprocess.run):
    parser = argparse.ArgumentParser(prog='install.sh console', description=__doc__.splitlines()[0])
    parser.add_argument('--cluster', default='ai-sdlc', help='The installed cluster (default ai-sdlc)')
    parser.add_argument('--port', type=int, help='Local port (default 8080, or a free one when it is busy)')
    parser.add_argument('--print', dest='print_only', action='store_true',
                        help='Print the port-forward command and URL without running it (on OpenShift, a console Route prints only its URL)')
    args = parser.parse_args(argv)
    kubeconfig, context = target(args.cluster)
    if openshift(args.cluster):
        # OpenShift: the authenticated Route, when the chart renders it.
        url = route_url(install.tools(install.tool_cache(), ['kubectl'])['kubectl'], kubeconfig, context, run)
        if url is not None:
            print(url)
            print('Flow console of cluster %s: %s  (OpenShift login; members of console.route.group only)'
                  % (args.cluster, url), file=sys.stderr, flush=True)
            return 0
    if args.port is not None:
        if not 1024 <= args.port <= 65535:
            raise ValueError('--port must be 1024 to 65535')
        port = args.port
    else:
        port = free_port()
    if args.print_only:
        kubectl = 'kubectl'
    else:
        kubectl = install.tools(install.tool_cache(), ['kubectl'])['kubectl']
    line = command(kubectl, kubeconfig, context, port)
    url = 'http://127.0.0.1:%d/' % port
    if args.print_only:
        print(' '.join(line))
        print(url)
        return 0
    print('Flow console of cluster %s: %s  (Ctrl-C stops the port-forward)' % (args.cluster, url), file=sys.stderr, flush=True)
    try:
        result = run(line, check=False)
    except KeyboardInterrupt:
        return 0
    if result.returncode not in (0, 130, -2):
        raise ValueError('The port-forward stopped (exit status %d): check ./install.sh doctor --cluster %s'
                         % (result.returncode, args.cluster))
    return 0
