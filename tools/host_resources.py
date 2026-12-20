"""Host memory, CPU and disk preflight of a local kind installation.

A kind cluster shares the host kernel: every node is a container, and unless
--node-memory caps the nodes nothing bounds what the cluster takes from the
host. On 2026-12-07 a recreate was killed by a host out-of-memory condition in
the middle of ./install.sh local (kind nodes, the in-cluster repository
manager, full Maven dependency fills and verification pods at once).

The committed budget table (runtime/k8s/deploy/local/resource-budget.json)
gives a planning peak of memory, CPUs and disk for every feature the options
select, with the source of each number (limit, quota, estimate, measured or
option). The always-on rows (nodes, runtime, controllers and services) are
summed; of the work stations (a verification triple, the Tekton CI pods, a
generation with its review) only the largest counts, because they are not all
at their peak at once. ``estimate`` builds that figure, ``observe`` reads the
host, ``check`` compares the two (--resource-check warn|enforce|off). See
docs/operations/kind-node-resources.md#host-resource-budget.
"""
import json
import math
import os
from pathlib import Path
import re
import shutil
import sys

import repository_manager_install

ROOT = Path(__file__).resolve().parents[1]
POLICY = ROOT / 'runtime/k8s/deploy/local/resource-budget.json'
MODES = ('enforce', 'warn', 'off')
MIB = 1024 ** 2
GIB = 1024 ** 3
FIELDS = {'label', 'node', 'disk', 'station', 'source', 'memoryMiB', 'cpus', 'diskGiB', 'basis'}
SOURCES = ('limit', 'quota', 'estimate', 'measured', 'option')
STATIONS = ('verification', 'ci', 'execution')
COMPONENTS = ('controlPlaneNode', 'runtime', 'workerNode', 'sandboxExecution', 'independentReview', 'verificationRuns',
              'tektonControllers', 'tektonCandidatePod', 'tektonFetchPod', 'tektonCache', 'browserPipelines',
              'repositoryManager', 'dependencyProxy', 'flowConsole', 'delivery', 'dependencyOverlay')
# The repository manager's memory is the constant its own budget check uses
# (repository_manager_install.memory_budget): one number, never repeated.
REPOSITORY_MANAGER_MIB = repository_manager_install.MEMORY_MIB + repository_manager_install.SIDECAR_MIB
NODE_MEMORY_ADVICE = ('--node-memory caps the sandbox nodes, so pods past the cap are killed inside the node '
                      'instead of host processes')


def policy():
    value = json.loads(POLICY.read_text())
    components = value.get('components')
    if (value.get('version') != 1
            or set(value) != {'version', 'memoryMarginPercent', 'diskMarginGiB', 'stations', 'components'}
            or type(value['memoryMarginPercent']) is not int or not 0 <= value['memoryMarginPercent'] <= 50
            or type(value['diskMarginGiB']) is not int or not 0 <= value['diskMarginGiB'] <= 100
            or not isinstance(value['stations'], dict) or tuple(value['stations']) != STATIONS
            or not all(isinstance(v, str) for v in value['stations'].values())
            or not isinstance(components, dict) or tuple(components) != COMPONENTS):
        raise ValueError('Unsupported host resource budget policy')
    for name, row in components.items():
        expected = FIELDS - ({'memoryMiB'} if name == 'repositoryManager' else set())
        expected |= {'toolchainMemoryMiB'} if name == 'sandboxExecution' else set()
        numbers = [row.get(key) for key in expected if key in ('memoryMiB', 'toolchainMemoryMiB', 'cpus', 'diskGiB')]
        if (set(row) != expected or row['node'] not in ('controlPlane', 'sandbox')
                or row['disk'] not in ('containerStorage', 'caches')
                or row['station'] not in (None,) + STATIONS or row['source'] not in SOURCES
                or (row['station'] is not None and row['node'] != 'sandbox')
                or not isinstance(row['label'], str) or not isinstance(row['basis'], str)
                or any(type(n) not in (int, float) or isinstance(n, bool) or n < 0 for n in numbers)):
            raise ValueError('Invalid host resource budget row: ' + name)
    return value


def resolve_mode(mode, command=None):
    """warn by default for plan and local until the planning figures are
    calibrated against measured peaks; enforce is opt-in."""
    if mode is None:
        return 'warn'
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
    """Planning peak of the selected rows: every always-on row plus the
    largest work station (by memory). Memory on nodes that --node-memory caps
    counts at most the caps: past them the node's own pods are killed, not
    the host's processes. Disk sums every row (images and claims persist) and
    splits into the container storage and, with shared storage, the shared
    cache directory."""
    table = policy()['components']
    rows, cpus_always = [], 0.0
    memory = {'controlPlane': 0, 'sandbox': 0}
    stations = {name: {'memoryMiB': 0, 'cpus': 0.0} for name in STATIONS}
    disk = {'containerStorage': 0, 'caches': 0}
    for name in COMPONENTS:
        count = chosen['counts'][name]
        if not count:
            continue
        row = dict(table[name], **chosen['overrides'].get(name, {}))
        row_memory = REPOSITORY_MANAGER_MIB if name == 'repositoryManager' else row['memoryMiB']
        entry = {'component': name, 'label': row['label'], 'count': count, 'memoryMiB': row_memory * count,
                 'cpus': round(row['cpus'] * count, 2), 'diskGiB': row['diskGiB'] * count,
                 'station': row['station'], 'source': row['source']}
        rows.append(entry)
        if row['station'] is None:
            memory[row['node']] += entry['memoryMiB']
            cpus_always += row['cpus'] * count
        else:
            stations[row['station']]['memoryMiB'] += entry['memoryMiB']
            stations[row['station']]['cpus'] += row['cpus'] * count
        location = 'caches' if row['disk'] == 'caches' and chosen['sharedStorage'] else 'containerStorage'
        disk[location] += entry['diskGiB']
    active = {name: s for name, s in stations.items() if s['memoryMiB'] or s['cpus']}
    peak = max(active, key=lambda name: (active[name]['memoryMiB'], -STATIONS.index(name))) if active else None
    for entry in rows:
        entry['counted'] = entry['station'] is None or entry['station'] == peak
    memory['sandbox'] += stations[peak]['memoryMiB'] if peak else 0
    total = memory['controlPlane'] + memory['sandbox']
    result = {'memoryMiB': total, 'cpus': math.ceil(round(cpus_always + (stations[peak]['cpus'] if peak else 0), 2)),
              'diskGiB': disk, 'peakStation': peak,
              'stations': {name: {'memoryMiB': s['memoryMiB'], 'cpus': round(s['cpus'], 2)} for name, s in active.items()},
              'contributors': sorted(rows, key=lambda c: (not c['counted'], -c['memoryMiB'], c['component']))}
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
    """MemTotal and MemAvailable in bytes, or None when the file is missing
    or unreadable (a non-Linux host)."""
    values = {}
    try:
        for line in Path(path).read_text().splitlines():
            name, _, rest = line.partition(':')
            if name in ('MemTotal', 'MemAvailable') and rest.split():
                values[name] = int(rest.split()[0]) * 1024
    except (OSError, ValueError):
        return None
    return values if 'MemTotal' in values else None


def _existing(path):
    """The nearest existing ancestor: walk up only while the path does not
    exist (ENOENT). A path the user cannot stat, for example a storage root
    under a directory they cannot traverse, raises so the caller reports it
    instead of silently substituting a readable ancestor."""
    path = Path(path)
    while path != path.parent:
        try:
            os.stat(path)
            return path
        except FileNotFoundError:
            path = path.parent
    return path


def observe(paths, meminfo=Path('/proc/meminfo'), cpu_count=None, disk_usage=shutil.disk_usage):
    """The host's memory, CPUs and free disk on each named path (the nearest
    existing ancestor of a path that does not exist yet). A None path, a
    path whose disk cannot be read (diskUnreadable), or memory without
    /proc/meminfo, is reported as not observed."""
    memory = read_meminfo(meminfo)
    if cpu_count is None:
        cpu_count = len(os.sched_getaffinity(0)) if hasattr(os, 'sched_getaffinity') else os.cpu_count()
    disks = {}
    unreadable = {}
    for name, path in paths.items():
        if path is None:
            continue
        try:
            existing = _existing(path)
            free = disk_usage(existing).free
            device = os.stat(existing).st_dev
        except OSError:
            # For example a storage root the user cannot read: the check
            # reports it instead of crashing.
            unreadable[name] = str(path)
            continue
        disks[name] = {'path': str(path), 'freeGiB': round(free / GIB, 1), 'device': device}
    host = {'cpus': cpu_count, 'disk': disks}
    if unreadable:
        host['diskUnreadable'] = unreadable
    if memory is None:
        host['memory'] = 'not observed'
    else:
        host['memTotalMiB'] = memory['MemTotal'] // MIB
        # Kernels before 3.14 lack MemAvailable; MemTotal is then the bound.
        host['memAvailableMiB'] = memory.get('MemAvailable', memory['MemTotal']) // MIB
    return host


UNITS = {'b': 1, 'kb': 1000, 'kib': 1024, 'mb': 1000 ** 2, 'mib': MIB, 'gb': 1000 ** 3, 'gib': GIB,
         'tb': 1000 ** 4, 'tib': 1024 ** 4}


def parse_usage(text):
    """The used part of a `podman stats`/`docker stats` MemUsage cell
    ("1.2GiB / 31GiB", "4.064GB / 58.56GB") in MiB, or None."""
    match = re.fullmatch(r'\s*([0-9]+(?:\.[0-9]+)?)\s*([kKmMgGtT]i?[bB]|[bB])\s*(/.*)?', text or '')
    if not match:
        return None
    return float(match.group(1)) * UNITS[match.group(2).lower()] / MIB


def _gib(mib):
    return '%.1f GiB' % (mib / 1024)


def remedies(chosen, kinds, node_memory=None):
    """What the operator can change, for the resources that are short."""
    counts = chosen['counts']
    result = []
    if 'memory' in kinds:
        if node_memory is None:
            result.append('set --node-memory, the real protection against a host out-of-memory kill ('
                          + NODE_MEMORY_ADVICE + ')')
        result.append('stop other workloads on the host to free memory')
        if chosen['workers']:
            result.append('lower --workers (each worker adds its node and, with shared storage, one more of each '
                          'Tekton CI pod)')
        if counts['tektonCandidatePod'] > 1 or counts['tektonFetchPod'] > 1:
            result.append('lower --tekton-ci-candidate-pods and --tekton-ci-fetch-pods')
        if counts['repositoryManager']:
            result.append('use an existing manager with --repository-manager-url instead of --repository-manager '
                          'nexus (%d MiB in the cluster)' % REPOSITORY_MANAGER_MIB)
    if 'disk' in kinds:
        result.append('free space there (for example unused container images) or move the container storage to a '
                      'larger filesystem')
    if 'observation' in kinds:
        result.append('run on a Linux host with /proc/meminfo, or use --resource-check warn or off')
    if 'unreadableDisk' in kinds:
        result.append('make the storage path readable (check its permissions) or use --resource-check warn or off')
    return result


def check(chosen, estimated, host, mode, margin, creating=True, node_memory=None, cluster_memory_mib=None):
    """Compare the estimate with the host and return the report.

    Memory and disk shortfalls warn; with enforce they refuse a run that
    creates the cluster (ValueError). A CPU shortfall only warns: too few CPUs
    slow the work down but kill nothing. On a reinstall the memory the
    running cluster uses now (cluster_memory_mib, read from its node
    containers) is credited to the available memory, since the estimate
    already includes that workload; disk counts only for a new cluster, and a
    reinstall is never refused. Host memory that cannot be observed (no
    /proc/meminfo) is reported; enforce then refuses."""
    report = {'mode': mode, 'estimate': {'memoryMiB': estimated['memoryMiB'], 'cpus': estimated['cpus'],
                                         'diskGiB': estimated['diskGiB'], 'peakStation': estimated['peakStation']}}
    if mode == 'off':
        report['verdict'] = 'skipped'
        return report
    public_host = dict(host, disk={name: {k: v for k, v in d.items() if k != 'device'} for name, d in host['disk'].items()})
    report.update(host=public_host, diskMarginGiB=policy()['diskMarginGiB'], newCluster=creating)
    notes = []
    if 'nodeMemoryCap' in estimated:
        report['nodeMemoryCap'] = estimated['nodeMemoryCap']
        if 'warning' in estimated['nodeMemoryCap']:
            notes.append(estimated['nodeMemoryCap']['warning'])
    unobserved = sorted(set(estimated['diskGiB']) - set(host['disk']))
    if unobserved:
        # plan reads no container runtime; local reads its storage root.
        report['diskNotObserved'] = unobserved
    shortfalls, kinds = [], set()
    if 'memTotalMiB' not in host:
        kinds.add('observation')
        shortfalls.append('memory: the host memory cannot be observed (no readable /proc/meminfo)')
    # Disk counts only for a new cluster, so does a disk that cannot be read.
    for name, path in sorted((host.get('diskUnreadable') or {}).items() if creating else ()):
        kinds.add('unreadableDisk')
        shortfalls.append('disk: the %s path %s cannot be read' % (name, path))
    if 'memTotalMiB' in host:
        margin_mib = host['memTotalMiB'] * margin // 100
        report['memoryMarginMiB'] = margin_mib
        available = host['memAvailableMiB']
        credit = ''
        if not creating:
            if cluster_memory_mib is None:
                report['clusterMemory'] = 'not observed'
            else:
                report['clusterMemoryMiB'] = cluster_memory_mib
                available += cluster_memory_mib
                credit = ' (including the %s the running cluster uses now)' % _gib(cluster_memory_mib)
        report['availableForClusterMiB'] = available
        if estimated['memoryMiB'] + margin_mib > available:
            counted = [c for c in estimated['contributors'] if c['counted'] and c['memoryMiB']]
            largest = ', '.join('%s %s' % (c['label'], _gib(c['memoryMiB'])) for c in counted[:4])
            capped = (' (capped by --node-memory from %s)' % _gib(estimated['nodeMemoryCap']['uncappedMemoryMiB'])
                      if 'nodeMemoryCap' in estimated else '')
            kinds.add('memory')
            shortfalls.append('memory: about %s at the planning peak%s (largest: %s) plus a %s safety margin, but '
                              'the host has %s available%s of %s'
                              % (_gib(estimated['memoryMiB']), capped, largest, _gib(margin_mib), _gib(available),
                                 credit, _gib(host['memTotalMiB'])))
    if estimated['cpus'] > host['cpus']:
        notes.append('the selected options plan %d CPUs and the host has %d: work will be slower; this never refuses'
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
    if notes:
        report['notes'] = notes
        for note in notes:
            print('Warning: ' + note, file=sys.stderr)
    report['verdict'] = 'exceeds' if shortfalls else 'fits'
    if not shortfalls:
        return report
    report['shortfalls'] = shortfalls
    report['remedies'] = remedies(chosen, kinds, node_memory)
    message = ('The host cannot hold this installation at its planning peak: ' + '; '.join(shortfalls)
               + '. Remedies: ' + '; '.join(report['remedies'])
               + '. See docs/operations/kind-node-resources.md#host-resource-budget')
    if mode == 'enforce' and creating:
        raise ValueError(message + '. Nothing was changed; rerun with --resource-check warn to accept the risk.')
    report['warning'] = message + (' (not enforced: --resource-check %s)' % mode if creating
                                   else ' (not enforced: the cluster already exists)')
    print('Warning: ' + report['warning'], file=sys.stderr)
    return report


def summary(report):
    """One line for the plan's standard error."""
    if report['verdict'] == 'skipped':
        return 'Host resources: check off'
    host, estimate = report['host'], report['estimate']
    memory = ('host memory not observed' if 'memTotalMiB' not in host
              else 'host %s available of %s' % (_gib(host['memAvailableMiB']), _gib(host['memTotalMiB'])))
    margin = ' (+%s margin)' % _gib(report['memoryMarginMiB']) if 'memoryMarginMiB' in report else ''
    return ('Host resources: planning peak %s of memory%s (largest station: %s), %d CPUs; %s, %d CPUs: %s'
            % (_gib(estimate['memoryMiB']), margin, estimate['peakStation'] or 'none', estimate['cpus'], memory,
               host['cpus'], report['verdict']))
