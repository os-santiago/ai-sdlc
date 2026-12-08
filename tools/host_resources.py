"""Host memory, CPU and disk preflight of a local kind installation.

A kind cluster shares the host kernel: every node is a container, and unless
--node-memory caps the nodes nothing bounds what the cluster takes from the
host. On 2026-12-07 a recreate was killed by a host out-of-memory condition in
the middle of ./install.sh local (kind nodes, the in-cluster repository
manager, full Maven dependency fills and verification pods at once).

The committed budget table (runtime/k8s/deploy/local/resource-budget.json)
gives a planning peak of memory, CPUs and disk for every feature the options
select. ``estimate`` sums the selected rows; ``observe`` reads the host
(/proc/meminfo, the CPU count, free disk); ``check`` compares the two and
refuses, warns or does nothing (--resource-check enforce|warn|off). See
docs/operations/kind-node-resources.md#host-resource-budget.
"""
import json
import math
import os
from pathlib import Path
import shutil
import sys

import repository_manager_install

ROOT = Path(__file__).resolve().parents[1]
POLICY = ROOT / 'runtime/k8s/deploy/local/resource-budget.json'
MODES = ('enforce', 'warn', 'off')
MIB = 1024 ** 2
GIB = 1024 ** 3
FIELDS = {'label', 'node', 'disk', 'memoryMiB', 'cpus', 'diskGiB', 'basis'}
COMPONENTS = ('controlPlaneNode', 'runtime', 'workerNode', 'sandboxExecution', 'independentReview', 'verificationRuns',
              'tektonControllers', 'tektonCandidatePod', 'tektonFetchPod', 'tektonCache', 'browserPipelines',
              'repositoryManager', 'dependencyProxy', 'flowConsole', 'delivery', 'dependencyOverlay')
# The repository manager's memory is the constant its own budget check uses
# (repository_manager_install.memory_budget): one number, never repeated.
REPOSITORY_MANAGER_MIB = repository_manager_install.MEMORY_MIB + repository_manager_install.SIDECAR_MIB


def policy():
    value = json.loads(POLICY.read_text())
    components = value.get('components')
    if (value.get('version') != 1
            or set(value) != {'version', 'memoryMarginPercent', 'diskMarginGiB', 'components'}
            or type(value['memoryMarginPercent']) is not int or not 0 <= value['memoryMarginPercent'] <= 50
            or type(value['diskMarginGiB']) is not int or not 0 <= value['diskMarginGiB'] <= 100
            or not isinstance(components, dict) or tuple(components) != COMPONENTS):
        raise ValueError('Unsupported host resource budget policy')
    for name, row in components.items():
        expected = FIELDS - ({'memoryMiB'} if name == 'repositoryManager' else set())
        expected |= {'toolchainMemoryMiB'} if name == 'sandboxExecution' else set()
        numbers = [row.get(key) for key in expected if key in ('memoryMiB', 'toolchainMemoryMiB', 'cpus', 'diskGiB')]
        if (set(row) != expected or row['node'] not in ('controlPlane', 'sandbox')
                or row['disk'] not in ('containerStorage', 'caches')
                or not isinstance(row['label'], str) or not isinstance(row['basis'], str)
                or any(type(n) not in (int, float) or isinstance(n, bool) or n < 0 for n in numbers)):
            raise ValueError('Invalid host resource budget row: ' + name)
    return value


def resolve_mode(mode, command):
    """enforce by default for local, warn for plan (a plan is often reviewed
    on another machine; plan --resource-check enforce is the dry-run check)."""
    if mode is None:
        return 'enforce' if command == 'local' else 'warn'
    if mode not in MODES:
        raise ValueError('--resource-check takes enforce, warn or off')
    return mode


def margin_percent(value):
    if value is None:
        return policy()['memoryMarginPercent']
    if type(value) is not int or not 0 <= value <= 50:
        raise ValueError('--resource-margin takes a whole percentage of host memory from 0 to 50')
    return value


def _memory_mib(quantity):
    return repository_manager_install.quantity(quantity) / MIB


def verification_memory_mib(manifest, runs):
    """Memory of the manifest's concurrent verification runs: each run's
    container plus its service containers, as the migrator sizes the
    verifier quota; None without a manifest verification section."""
    verification = (manifest or {}).get('verification')
    if not isinstance(verification, dict) or 'memory' not in verification:
        return None
    per_run = _memory_mib(verification['memory']) + sum(
        _memory_mib(service['memory']) for service in verification.get('services', []) if 'memory' in service)
    return math.ceil(runs * per_run)


def browser_modules(manifest):
    modules = ((manifest or {}).get('tekton') or {}).get('modules') or {}
    return sorted(name for name, module in modules.items() if isinstance(module, dict) and module.get('browser') is True)


def selection(profile='maintenance', independent_review=False, workers=0, tekton_quotas=None, tekton_repositories=0,
              repository_manager=False, dependency_proxy=False, flow_console=False, delivery=False,
              dependency_overlay_size=None, project_manifest=None, shared_storage=False, verification_runs=3):
    """The count of every budget row the options select."""
    sandboxed = profile in ('candidate', 'verification')
    toolchain = isinstance(((project_manifest or {}).get('generation') or {}).get('toolchain'), dict)
    counts = {'controlPlaneNode': 1, 'runtime': 1, 'workerNode': workers,
              'sandboxExecution': 1 if sandboxed else 0,
              'independentReview': 1 if independent_review else 0,
              'verificationRuns': 1 if profile == 'verification' else 0,
              'tektonControllers': 1 if tekton_quotas is not None else 0,
              'tektonCandidatePod': (tekton_quotas or {}).get('candidate', 0),
              'tektonFetchPod': (tekton_quotas or {}).get('fetch', 0),
              'tektonCache': tekton_repositories if tekton_quotas is not None else 0,
              'browserPipelines': 1 if tekton_quotas is not None and browser_modules(project_manifest) else 0,
              'repositoryManager': 1 if repository_manager else 0,
              'dependencyProxy': 1 if dependency_proxy else 0,
              'flowConsole': 1 if flow_console else 0,
              'delivery': 1 if delivery else 0,
              'dependencyOverlay': 1 if dependency_overlay_size else 0}
    overrides = {}
    if toolchain and sandboxed:
        overrides['sandboxExecution'] = {'memoryMiB': policy()['components']['sandboxExecution']['toolchainMemoryMiB']}
    manifest_memory = verification_memory_mib(project_manifest, verification_runs)
    if manifest_memory is not None and counts['verificationRuns']:
        overrides['verificationRuns'] = {'memoryMiB': manifest_memory}
    if dependency_overlay_size:
        overrides['dependencyOverlay'] = {'diskGiB': int(str(dependency_overlay_size).removesuffix('Gi'))}
    return {'counts': counts, 'overrides': overrides, 'workers': workers, 'sharedStorage': bool(shared_storage)}


def estimate(chosen, node_memory=None):
    """Planning peak of the selected rows. Memory on nodes that --node-memory
    caps counts at most the caps: past them the node's own pods are killed,
    not the host's processes. Disk splits into the container storage (node
    images and node-local volumes) and the shared cache directory when the
    cluster has shared storage."""
    table = policy()['components']
    contributors, memory = [], {'controlPlane': 0, 'sandbox': 0}
    cpus, disk = 0.0, {'containerStorage': 0, 'caches': 0}
    for name in COMPONENTS:
        count = chosen['counts'][name]
        if not count:
            continue
        row = dict(table[name], **chosen['overrides'].get(name, {}))
        row_memory = REPOSITORY_MANAGER_MIB if name == 'repositoryManager' else row['memoryMiB']
        entry = {'component': name, 'label': row['label'], 'count': count, 'memoryMiB': row_memory * count,
                 'cpus': round(row['cpus'] * count, 2), 'diskGiB': row['diskGiB'] * count}
        contributors.append(entry)
        memory[row['node']] += entry['memoryMiB']
        cpus += row['cpus'] * count
        location = 'caches' if row['disk'] == 'caches' and chosen['sharedStorage'] else 'containerStorage'
        disk[location] += entry['diskGiB']
    total = memory['controlPlane'] + memory['sandbox']
    result = {'memoryMiB': total, 'cpus': math.ceil(round(cpus, 2)), 'diskGiB': disk,
              'contributors': sorted(contributors, key=lambda c: (-c['memoryMiB'], c['component']))}
    if node_memory is not None:
        cap_mib = node_memory // MIB
        workers = chosen['workers']
        # The single node holds everything; with workers the control plane
        # stays uncapped and each worker is capped.
        capped = total if not workers else memory['sandbox']
        bound = cap_mib * (workers or 1)
        result['memoryMiB'] = total - capped + min(capped, bound)
        result['nodeMemoryCap'] = {'capMiB': cap_mib, 'cappedNodes': workers or 1, 'cappedLoadMiB': capped,
                                   'uncappedMemoryMiB': total}
        if capped > bound:
            result['nodeMemoryCap']['warning'] = (
                'the capped nodes hold %d MiB at the planning peak but are capped at %d MiB in total: pods there may '
                'be OOM-killed inside the node (the host stays protected); raise --node-memory or lower the load'
                % (capped, bound))
    if not disk['caches']:
        del disk['caches']
    return result


def read_meminfo(path=Path('/proc/meminfo')):
    values = {}
    for line in Path(path).read_text().splitlines():
        name, _, rest = line.partition(':')
        if name in ('MemTotal', 'MemAvailable') and rest.split():
            values[name] = int(rest.split()[0]) * 1024
    if 'MemTotal' not in values:
        raise ValueError('Cannot read the host memory from ' + str(path))
    return values


def _existing(path):
    path = Path(path)
    while not path.exists() and path != path.parent:
        path = path.parent
    return path


def observe(paths, meminfo=Path('/proc/meminfo'), cpu_count=None, disk_usage=shutil.disk_usage):
    """The host's memory, CPUs and free disk on each named path (the nearest
    existing ancestor of a path that does not exist yet). A None path is
    reported as not observed."""
    memory = read_meminfo(meminfo)
    if cpu_count is None:
        cpu_count = len(os.sched_getaffinity(0)) if hasattr(os, 'sched_getaffinity') else os.cpu_count()
    disks = {}
    for name, path in paths.items():
        if path is None:
            continue
        existing = _existing(path)
        disks[name] = {'path': str(path), 'freeGiB': round(disk_usage(existing).free / GIB, 1),
                       'device': os.stat(existing).st_dev}
    return {'memTotalMiB': memory['MemTotal'] // MIB,
            # Kernels before 3.14 lack MemAvailable; MemTotal is then the bound.
            'memAvailableMiB': memory.get('MemAvailable', memory['MemTotal']) // MIB,
            'cpus': cpu_count, 'disk': disks}


def _gib(mib):
    return '%.1f GiB' % (mib / 1024)


def remedies(chosen, kinds, node_memory=None):
    """What the operator can change, for the resources that are short."""
    counts = chosen['counts']
    result = []
    if 'memory' in kinds:
        result.append('stop other workloads on the host to free memory')
        if chosen['workers']:
            result.append('lower --workers (each worker adds its node and, with shared storage, one more of each '
                          'Tekton CI pod)')
        if counts['tektonCandidatePod'] > 1 or counts['tektonFetchPod'] > 1:
            result.append('lower --tekton-ci-candidate-pods and --tekton-ci-fetch-pods')
        if counts['repositoryManager']:
            result.append('use an existing manager with --repository-manager-url instead of --repository-manager '
                          'nexus (%d MiB in the cluster)' % REPOSITORY_MANAGER_MIB)
        if node_memory is None:
            result.append('cap the sandbox nodes with --node-memory, so the cluster cannot take more than the caps '
                          'from the host')
    if 'cpu' in kinds:
        result.append('use a host with more CPUs, or select fewer features')
    if 'disk' in kinds:
        result.append('free space there (for example unused container images) or move the container storage to a '
                      'larger filesystem')
    result.append('or accept the risk with --resource-check warn')
    return result


def check(chosen, estimated, host, mode, margin, creating=True, node_memory=None):
    """Compare the estimate with the host. Returns the report; raises
    ValueError when mode is enforce, the run creates the cluster and the host
    is short. A reinstall only warns: the cluster already runs its workload,
    so refusing would not lower it. Disk counts only for a new cluster, whose
    images and volumes do not exist yet."""
    report = {'mode': mode, 'estimate': {'memoryMiB': estimated['memoryMiB'], 'cpus': estimated['cpus'],
                                         'diskGiB': estimated['diskGiB']}}
    if mode == 'off':
        report['verdict'] = 'skipped'
        return report
    margin_mib = host['memTotalMiB'] * margin // 100
    public_host = dict(host, disk={name: {k: v for k, v in d.items() if k != 'device'} for name, d in host['disk'].items()})
    report.update(host=public_host, memoryMarginMiB=margin_mib, diskMarginGiB=policy()['diskMarginGiB'],
                  newCluster=creating)
    if 'nodeMemoryCap' in estimated:
        report['nodeMemoryCap'] = estimated['nodeMemoryCap']
        if 'warning' in estimated['nodeMemoryCap']:
            print('Warning: ' + estimated['nodeMemoryCap']['warning'], file=sys.stderr)
    unobserved = sorted(set(estimated['diskGiB']) - set(host['disk']))
    if unobserved:
        # plan reads no container runtime; local reads its storage root.
        report['diskNotObserved'] = unobserved
    shortfalls, kinds = [], set()
    need = estimated['memoryMiB'] + margin_mib
    if need > host['memAvailableMiB']:
        largest = ', '.join('%s %s' % (c['label'], _gib(c['memoryMiB']))
                            for c in estimated['contributors'][:4] if c['memoryMiB'])
        capped = (' (capped by --node-memory from %s)' % _gib(estimated['nodeMemoryCap']['uncappedMemoryMiB'])
                  if 'nodeMemoryCap' in estimated else '')
        kinds.add('memory')
        shortfalls.append('memory: about %s at the planning peak%s (largest: %s) plus a %s safety margin, but the host '
                          'has %s available of %s'
                          % (_gib(estimated['memoryMiB']), capped, largest, _gib(margin_mib),
                             _gib(host['memAvailableMiB']), _gib(host['memTotalMiB'])))
    if estimated['cpus'] > host['cpus']:
        kinds.add('cpu')
        shortfalls.append('CPUs: the selected options need at least %d, the host has %d'
                          % (estimated['cpus'], host['cpus']))
    if creating:
        # Paths on one filesystem share its free space.
        devices = {}
        for name, need_gib in estimated['diskGiB'].items():
            observed = host['disk'].get(name)
            if observed is None or not need_gib:
                continue
            entry = devices.setdefault(observed['device'], {'need': 0, 'free': observed['freeGiB'], 'paths': []})
            entry['need'] += need_gib
            entry['paths'].append(observed['path'])
        for entry in devices.values():
            if entry['need'] + report['diskMarginGiB'] > entry['free']:
                kinds.add('disk')
                shortfalls.append('disk: the new cluster needs about %d GiB plus a %d GiB margin on %s, which has '
                                  '%.1f GiB free' % (entry['need'], report['diskMarginGiB'], ' and '.join(entry['paths']),
                                                     entry['free']))
    report['verdict'] = 'exceeds' if shortfalls else 'fits'
    if not shortfalls:
        return report
    report['shortfalls'] = shortfalls
    report['remedies'] = remedies(chosen, kinds, node_memory)
    message = ('The host cannot hold this installation at its planning peak: ' + '; '.join(shortfalls)
               + '. Remedies: ' + '; '.join(report['remedies'])
               + '. See docs/operations/kind-node-resources.md#host-resource-budget')
    if mode == 'enforce' and creating:
        raise ValueError(message + '. Nothing was changed.')
    report['warning'] = message if creating else message + ' (not enforced: the cluster already exists)'
    print('Warning: ' + report['warning'], file=sys.stderr)
    return report


def summary(report):
    """One line for the plan's standard error."""
    if report['verdict'] == 'skipped':
        return 'Host resources: check off'
    host = report['host']
    return ('Host resources: planning peak %s of memory (+%s margin), %d CPUs; host %s available of %s, %d CPUs: %s'
            % (_gib(report['estimate']['memoryMiB']), _gib(report['memoryMarginMiB']), report['estimate']['cpus'],
               _gib(host['memAvailableMiB']), _gib(host['memTotalMiB']), host['cpus'], report['verdict']))
