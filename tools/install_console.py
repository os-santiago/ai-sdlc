"""Reach the flow console of one installation: ./install.sh console.

The console Service is ClusterIP and its NetworkPolicy admits no peer by
default, so a loopback port-forward is the access path
(docs/operations/flow-console.md#reach-it). This command runs it with the
installation's own kubeconfig and context (never ~/.kube/config), on a free
local port, and prints the URL. It reads no Secret and changes nothing in
the cluster.
"""
import argparse
import json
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


def command(kubectl, kubeconfig, context, port, address='127.0.0.1'):
    return [kubectl, '--kubeconfig', str(kubeconfig), '--context', context, '-n', install.NAMESPACE,
            'port-forward', '--address', address, 'svc/' + install.CONSOLE_SERVICE, '%d:%d' % (port, CONSOLE_PORT)]


def main(argv, run=subprocess.run):
    parser = argparse.ArgumentParser(prog='install.sh console', description=__doc__.splitlines()[0])
    parser.add_argument('--cluster', default='ai-sdlc', help='The installed cluster (default ai-sdlc)')
    parser.add_argument('--port', type=int, help='Local port (default 8080, or a free one when it is busy)')
    parser.add_argument('--print', dest='print_only', action='store_true',
                        help='Print the port-forward command and URL without running it')
    args = parser.parse_args(argv)
    kubeconfig, context = target(args.cluster)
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
