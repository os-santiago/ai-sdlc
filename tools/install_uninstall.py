"""Remove one installer-owned kind installation: ./install.sh uninstall.

A dry run by default: it prints what it would delete and changes nothing.
With --yes it deletes exactly the named kind cluster, after checking that the
live cluster is the one the installer created (the ownership record's
cluster UID), and then that cluster's local state directory. It never lists
another cluster for deletion, never touches a Konflux or OpenShift
installation, and makes no remote change: the GitHub merge rule, labels,
issues and pull requests stay, and so does the quickstart working directory
(the reviewed inputs).
"""
import argparse
import json
import os
from pathlib import Path
import shutil
import sys

import install


def cached_tools(cache):
    """The pinned kind and kubectl already in the cache; never downloaded
    by a dry run."""
    import install_doctor
    _, binaries = install_doctor.tools_check(cache)
    return binaries


def verify_identity(run, binaries, state, cluster, ownership):
    """The live cluster's kube-system UID equals the ownership record."""
    if not (state / 'kubeconfig').is_file():
        raise ValueError('The installation kubeconfig of cluster ' + cluster + ' is absent; export it again with '
                         './install.sh local --cluster ' + cluster + ' (same options), then rerun. uninstall never '
                         'deletes a cluster it cannot verify')
    kubectl = [binaries['kubectl'], '--kubeconfig', str(state / 'kubeconfig'), '--context', 'kind-' + cluster,
               '--request-timeout', '20s']
    uid = run(kubectl + ['get', 'namespace', 'kube-system', '-o', 'jsonpath={.metadata.uid}'],
              capture_output=True, check=False)
    if uid.returncode != 0 or not uid.stdout.strip():
        raise ValueError('Cannot read the identity of cluster ' + cluster + ' (is it running?); start its node '
                         'containers and rerun. uninstall never deletes a cluster it cannot verify')
    if uid.stdout.strip() != ownership.get('clusterUID'):
        raise ValueError('Cluster ' + cluster + ' differs from its ownership record (recreated outside the '
                         'installer?); refusing to delete it')


def plan(cluster, run=install.run, binaries=None):
    """What --yes would delete, or a ValueError naming why it refuses."""
    state = install.state_dir(cluster)
    base = state.parent
    if state.is_symlink() or (state.exists() and state.resolve().parent != base.resolve()):
        raise ValueError('The state directory of cluster ' + cluster + ' is not a plain directory; refusing')
    for marker, platform in (('konflux-ownership.json', 'Konflux'), ('openshift-ownership.json', 'OpenShift')):
        if (state / marker).exists():
            raise ValueError('Cluster ' + cluster + ' is a ' + platform + ' installation; uninstall supports kind '
                             'installations only and never removes its custody')
    try:
        ownership = json.loads((state / 'ownership.json').read_text())
    except FileNotFoundError:
        ownership = None
    except (OSError, ValueError):
        raise ValueError('The ownership record of cluster ' + cluster + ' is unreadable; refusing') from None
    if ownership is not None and (not isinstance(ownership, dict) or ownership.get('cluster') != cluster
                                  or ownership.get('provider') not in ('docker', 'podman')):
        raise ValueError('The ownership record of cluster ' + cluster + ' names another cluster or runtime; refusing')
    binaries = cached_tools(install.tool_cache()) if binaries is None else binaries
    result = {'cluster': cluster, 'state': str(state), 'stateExists': state.is_dir(), 'deleteCluster': False,
              'otherClusters': [], 'kept': []}
    if ownership is not None:
        if 'kind' not in binaries or 'kubectl' not in binaries:
            raise ValueError('The pinned kind and kubectl are not cached; run ./install.sh tools, then rerun')
        env = dict(os.environ, KIND_EXPERIMENTAL_PROVIDER=ownership['provider'])
        listed = run([binaries['kind'], 'get', 'clusters'], env=env, capture_output=True, check=False)
        if listed.returncode != 0:
            raise ValueError('kind could not list clusters; start ' + ownership['provider'] + ' and rerun')
        clusters = listed.stdout.split()
        result['otherClusters'] = sorted(name for name in clusters if name != cluster)
        if cluster in clusters:
            verify_identity(run, binaries, state, cluster, ownership)
            result.update(deleteCluster=True, provider=ownership['provider'], clusterUID=ownership['clusterUID'])
    elif state.is_dir():
        # State without a cluster ownership record: never delete a cluster of
        # that name; only the leftover directory.
        result['kept'].append('no ownership record: no kind cluster is deleted')
    try:
        receipt = json.loads((state / 'merge-protection.json').read_text())
        if isinstance(receipt, dict) and type(receipt.get('id')) is int:
            result['kept'].append('GitHub merge ruleset %d on %s (remove it in the repository settings if unwanted)'
                                  % (receipt['id'], receipt.get('repository')))
    except (OSError, ValueError):
        pass
    result['kept'].append('the quickstart working directory, if any (your reviewed inputs)')
    return result


def describe(result):
    lines = []
    if result['deleteCluster']:
        lines.append('delete kind cluster %s (%s, cluster UID %s)' % (result['cluster'], result['provider'], result['clusterUID']))
    else:
        lines.append('no installer-owned kind cluster %s is running' % result['cluster'])
    lines.append(('remove local state %s' % result['state']) if result['stateExists'] else 'no local state to remove')
    if result['otherClusters']:
        lines.append('untouched kind clusters: ' + ', '.join(result['otherClusters']))
    lines += ['kept: ' + item for item in result['kept']]
    return lines


def remove_state(state):
    failures = []

    def failed(function, path, error):
        failures.append(path)
    if sys.version_info >= (3, 12):
        shutil.rmtree(state, onexc=failed)
    else:
        shutil.rmtree(state, onerror=failed)
    if failures:
        raise ValueError('Some state files could not be removed (for example files a rootless container wrote under '
                         'shared/); remove them with podman unshare rm -rf ' + str(state) + ' or as their owner')


def main(argv, run=install.run):
    parser = argparse.ArgumentParser(prog='install.sh uninstall', description=__doc__.splitlines()[0])
    parser.add_argument('--cluster', required=True, help='The installed kind cluster to remove')
    parser.add_argument('--yes', action='store_true', help='Delete; without it this is a dry run')
    args = parser.parse_args(argv)
    result = plan(args.cluster, run)
    if not result['deleteCluster'] and not result['stateExists']:
        print('Nothing to uninstall for cluster ' + args.cluster + '.', file=sys.stderr)
        return 0
    for line in describe(result):
        print(('Would ' if not args.yes and line.startswith(('delete', 'remove')) else '') + line, file=sys.stderr)
    if not args.yes:
        print('Dry run: nothing was deleted. Rerun with --yes to delete.', file=sys.stderr)
        return 0
    state = Path(result['state'])
    if result['deleteCluster']:
        binaries = cached_tools(install.tool_cache())
        env = dict(os.environ, KIND_EXPERIMENTAL_PROVIDER=result['provider'])
        # The kind installer holds no state lock to share, so a concurrent
        # ./install.sh local for this cluster is not excluded (documented);
        # the identity is checked again immediately before the delete.
        verify_identity(run, binaries, state, args.cluster, json.loads((state / 'ownership.json').read_text()))
        run([binaries['kind'], 'delete', 'cluster', '--name', args.cluster, '--kubeconfig', str(state / 'kubeconfig')], env=env)
        remaining = run([binaries['kind'], 'get', 'clusters'], env=env, capture_output=True).stdout.split()
        if args.cluster in remaining:
            raise ValueError('kind still lists cluster ' + args.cluster + '; local state was kept')
    if state.is_dir():
        remove_state(state)
    print('Uninstalled cluster ' + args.cluster + '.', file=sys.stderr)
    return 0
