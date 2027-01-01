"""Read-only diagnosis of an existing local installation: ./install.sh doctor.

The doctor inspects what `./install.sh local` recorded and what the cluster
reports, and prints one JSON document of checks, each with a stable reason
code and, when it is not ok, a remedy. It never changes the host or the
cluster: every command passes a guard that admits only `kubectl get`, one
argument-pinned `kubectl logs` each of the intake and the worker, `kind get`, the container
runtime's `info` and `stats`, one argument-pinned `inspect` of each of the
cluster's own node containers' network addresses, and two argument-pinned
egress probes (getent and curl) in those containers, and refuses any Secret, so no
cluster credential is ever read (docs/operations/doctor.md).
Only the opt-in --probe-model-upstream sends one bounded completion request
to the model upstream, with the operator's --model-credential-file if any.
The exit status is 1 when any check fails, otherwise 0.
"""
import argparse
import json
import os
from pathlib import Path
import platform
import re
import shutil
import subprocess
import urllib.parse

import host_resources
import install
import install_model_probe
import kind_nodes
import project_install
import repository_manager_install
import tekton_ci_install

VERSION = 'ai-sdlc.doctor/v1'
STATUSES = ('ok', 'warn', 'fail')
VERIFIERS_NAMESPACE = 'ai-sdlc-verifiers'
SEALED_LABEL = 'ai-sdlc.io/dependency-state'
CONSOLE_DEPLOYMENT = install.CONSOLE_SERVICE
PRODUCTION_URL_ENV = 'AI_SDLC_FLOW_CONSOLE_PRODUCTION_URL'
REQUEST_TIMEOUT = '20s'
COMMAND_TIMEOUT = 60
LOCAL_REMEDY = 'rerun ./install.sh local with the same options (docs/installation.md)'


class NotReadOnly(ValueError):
    """A command the doctor must never run."""


PROVIDERS = ('docker', 'podman')
# kubectl options that would redirect a read to another cluster, identity or
# raw API path; the doctor injects its own --kubeconfig and --context once.
REFUSED_KUBECTL_OPTIONS = ('--raw', '--kubeconfig', '--context', '--cluster', '--user', '--server', '-s', '--token',
                           '--as', '--username', '--password', '--client-key', '--client-certificate',
                           '--certificate-authority', '--insecure-skip-tls-verify')


# The intake's own log, read for the intake-cursor check: the newest lines of
# one fixed Deployment in the runtime namespace, never another workload's log
# (the intake logs bounded scan steps only, never a URL, credential or issue
# content).
INTAKE_DEPLOYMENT = 'ai-sdlc-intake'
INTAKE_LOG_TAIL = 300
INTAKE_LOG_READ = ('logs', '-n', install.NAMESPACE, '--tail=%d' % INTAKE_LOG_TAIL, '--timestamps',
                   'deployment/' + INTAKE_DEPLOYMENT)
# The worker's own log, read for the repository-readiness check: the newest
# lines of one fixed Deployment in the runtime namespace (the worker logs one
# bounded line per readiness attempt: repository, base revision, result,
# cause and test names, never a URL, credential or issue content).
WORKER_DEPLOYMENT = 'ai-sdlc-worker'
WORKER_LOG_TAIL = 1000
WORKER_LOG_READ = ('logs', '-n', install.NAMESPACE, '--tail=%d' % WORKER_LOG_TAIL, '--timestamps',
                   'deployment/' + WORKER_DEPLOYMENT)
# A restarted model gateway's current log, read only to find the event it
# writes once its startup benchmark passed (#1126): the beginning of the
# model-gateway container of one runtime pod, never its content in a report.
GATEWAY_LOG_BYTES = 65536
GATEWAY_POD = re.compile(r'ai-sdlc-[a-z0-9]([-a-z0-9]{0,100}[a-z0-9])?')


def gateway_log_read(pod):
    return ('logs', '-n', install.NAMESPACE, 'pod/' + pod, '-c', install_model_probe.GATEWAY_CONTAINER,
            '--limit-bytes=%d' % GATEWAY_LOG_BYTES)


# The cluster-egress probes, run in each of the cluster's own kind node
# containers: resolve the forge's API host, then one bounded HTTPS request to
# a public, unauthenticated endpoint whose body is discarded. Nothing else
# may run through the runtime's exec.
EGRESS_HOST = 'api.github.com'
EGRESS_URL = 'https://api.github.com/zen'
EGRESS_DNS = ('getent', 'hosts', EGRESS_HOST)
EGRESS_HTTPS = ('curl', '-sS', '-o', '/dev/null', '-w', '%{http_code}', '--max-time', '10', EGRESS_URL)


def node_container(cluster, name):
    """True for a kind node container name of this cluster only."""
    return bool(cluster) and re.fullmatch(re.escape(cluster) + r'-(control-plane|worker[0-9]{0,2})', name) is not None


def node_networks_read(provider, node):
    """The pinned read of one node container's network addresses (the same
    read the installer recorded them with, kind_nodes.node_addresses)."""
    return [provider, 'inspect', '--format', kind_nodes.NETWORKS_FORMAT, node]


def readonly(run, kubectl_prefix, kind, provider, cluster=None):
    """run, restricted to read-only commands: kubectl get (never a Secret, a
    raw API path or another cluster or identity), the pinned intake and worker
    log reads,
    the pinned beginning of one runtime pod's model-gateway log,
    kind get clusters and kind get nodes, the container runtime's info and
    stats, and, with cluster, the pinned network-address inspect of and the
    two pinned egress probes in that cluster's node containers."""
    def guarded(args, **kwargs):
        args = [str(a) for a in args]
        if kubectl_prefix and args[:len(kubectl_prefix)] == [str(a) for a in kubectl_prefix]:
            rest = args[len(kubectl_prefix):]
            if tuple(rest) in (INTAKE_LOG_READ, WORKER_LOG_READ) or (
                    len(rest) == 7 and rest[3].startswith('pod/') and GATEWAY_POD.fullmatch(rest[3][4:])
                    and tuple(rest) == gateway_log_read(rest[3][4:])):
                kwargs.setdefault('timeout', COMMAND_TIMEOUT)
                return run(args, **kwargs)
            if not rest or rest[0] != 'get':
                raise NotReadOnly('The doctor runs only kubectl get')
            for token in rest[1:]:
                if 'secret' in token.lower():
                    raise NotReadOnly('The doctor never reads Secrets')
                if token.split('=', 1)[0] in REFUSED_KUBECTL_OPTIONS:
                    raise NotReadOnly('The doctor reads only through its own kubeconfig and context')
        elif kind and (args == [str(kind), 'get', 'clusters']
                       or (len(args) == 5 and args[:4] == [str(kind), 'get', 'nodes', '--name'])):
            pass
        elif provider in PROVIDERS and args[:1] == [provider] and args[1:2] in (['info'], ['stats']):
            pass
        elif (provider in PROVIDERS and len(args) > 3 and args[:2] == [provider, 'exec']
              and node_container(cluster, args[2]) and tuple(args[3:]) in (EGRESS_DNS, EGRESS_HTTPS)):
            pass
        elif (provider in PROVIDERS and len(args) == 5 and node_container(cluster, args[4])
              and args == node_networks_read(provider, args[4])):
            pass
        else:
            raise NotReadOnly('The doctor runs only read-only commands')
        kwargs.setdefault('timeout', COMMAND_TIMEOUT)
        return run(args, **kwargs)
    return guarded


def check(id, status, reason, detail, remedy=None):
    assert status in STATUSES
    return {'id': id, 'status': status, 'reason': reason, 'detail': detail, 'remedy': remedy}


def failure_detail(error):
    """A message that names no command line (paths and arguments stay out)."""
    if isinstance(error, subprocess.TimeoutExpired):
        return 'a read-only command timed out'
    if isinstance(error, subprocess.CalledProcessError):
        return 'a read-only command failed with exit status %d' % error.returncode
    return str(error)


def read_record(state):
    try:
        record = json.loads((state / 'installation.json').read_text())
    except FileNotFoundError:
        return None, 'missing'
    except (OSError, ValueError):
        return None, 'invalid'
    return (record, None) if isinstance(record, dict) else (None, 'invalid')


def record_check(record, problem, cluster):
    if problem == 'missing':
        return check('installation-record', 'fail', 'installation-record-missing',
                     'no installation report for cluster ' + cluster,
                     'install with ./install.sh local --cluster ' + cluster + ', or pass the --cluster you installed')
    if problem == 'invalid' or record.get('cluster') != cluster:
        return check('installation-record', 'fail', 'installation-record-invalid',
                     'the installation report is unreadable or names another cluster', LOCAL_REMEDY)
    return check('installation-record', 'ok', 'installation-recorded',
                 {k: record.get(k) for k in ('platform', 'provider', 'mode', 'repository', 'environment')})


TOOLS_LOCK = install.ROOT / 'tools/install-tools.lock.json'


def tools_check(cache, lock_path=TOOLS_LOCK):
    """The pinned cluster tools in the installer's cache, by digest; never downloaded."""
    if platform.system() != 'Linux' or platform.machine() not in ('x86_64', 'amd64'):
        return check('host-tools', 'fail', 'platform-unsupported', 'this release supports Linux amd64',
                     'use a Linux amd64 host'), {}
    lock = json.loads(Path(lock_path).read_text())
    binaries, missing, mismatched = {}, [], []
    for name in install.CLUSTER_TOOLS:
        entry = lock[name]
        target = cache / (name + '-' + entry['version'])
        if not target.is_file():
            missing.append(name + ' ' + entry['version'])
        elif install.digest(target.read_bytes()) != entry['binarySha256']:
            mismatched.append(name + ' ' + entry['version'])
        else:
            binaries[name] = str(target)
    versions = {name: lock[name]['version'] for name in install.CLUSTER_TOOLS}
    if mismatched:
        return check('host-tools', 'fail', 'tool-digest-mismatch',
                     {'mismatched': mismatched, 'pinned': versions},
                     'run ./install.sh tools to replace them with the verified pinned binaries'), binaries
    if missing:
        return check('host-tools', 'fail', 'tool-missing', {'missing': missing, 'pinned': versions},
                     'run ./install.sh tools to fetch the verified pinned binaries'), binaries
    return check('host-tools', 'ok', 'tools-pinned', {'pinned': versions}), binaries


def runtime_check(run, provider):
    if provider is not None and provider not in PROVIDERS:
        return check('container-runtime', 'fail', 'container-runtime-unrecognized',
                     'the recorded container runtime is neither docker nor podman', LOCAL_REMEDY), False
    if not provider or not shutil.which(provider):
        return check('container-runtime', 'fail', 'container-runtime-missing',
                     'the recorded container runtime is not on PATH: ' + str(provider),
                     'install or expose ' + str(provider or 'Docker or Podman') + ' and rerun'), False
    result = run([provider, 'info'], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False)
    if result.returncode != 0:
        return check('container-runtime', 'fail', 'container-runtime-unavailable',
                     provider + ' info failed', 'start the ' + provider + ' service or socket and rerun'), False
    return check('container-runtime', 'ok', 'container-runtime-ready', {'provider': provider}), True


def resources_check(record, observed, cluster_mib):
    """The host now against the planning peak the installation recorded."""
    estimate = ((record or {}).get('hostResources') or {}).get('estimate')
    detail = {'host': {k: v for k, v in observed.items() if k != 'disk'},
              'disk': {n: {'path': d['path'], 'freeGiB': d['freeGiB']} for n, d in observed['disk'].items()}}
    if 'memTotalMiB' not in observed:
        return check('host-resources', 'warn', 'host-memory-not-observed', detail,
                     'the host memory cannot be read from /proc/meminfo')
    if not isinstance(estimate, dict):
        return check('host-resources', 'ok', 'host-resources-no-estimate', detail)
    margin_gib = host_resources.policy()['diskMarginGiB']
    available = observed['memAvailableMiB'] + (cluster_mib or 0)
    detail.update(estimate={k: estimate.get(k) for k in ('memoryMiB', 'cpus', 'peakStation')},
                  availableForClusterMiB=available, diskMarginGiB=margin_gib)
    if cluster_mib is None:
        detail['clusterMemory'] = 'not observed'
    margin_mib = observed['memTotalMiB'] * host_resources.margin_percent(None) // 100
    if estimate.get('memoryMiB', 0) + margin_mib > available:
        return check('host-resources', 'warn', 'host-memory-short', detail,
                     'free host memory or cap the sandbox nodes '
                     '(docs/operations/kind-node-resources.md#host-resource-budget)')
    low = sorted(n for n, d in observed['disk'].items() if d['freeGiB'] < margin_gib)
    if low:
        detail['lowDisk'] = low
        return check('host-resources', 'warn', 'host-disk-low', detail,
                     'free disk space on ' + ', '.join(observed['disk'][n]['path'] for n in low))
    if estimate.get('cpus', 0) > observed['cpus']:
        return check('host-resources', 'warn', 'host-cpus-short', detail,
                     'work will be slower; use a host with more CPUs')
    return check('host-resources', 'ok', 'host-resources-fit', detail)


def get_json(run, kubectl, *args):
    result = run(kubectl + ['get', *args, '-o', 'json'], capture_output=True, check=False)
    if result.returncode != 0:
        raise ValueError('the Kubernetes API did not answer a read-only request')
    return json.loads(result.stdout) if result.stdout.strip() else {}


def workload_ready(item):
    """A Deployment or StatefulSet whose desired replicas are all ready and
    available at the current generation; zero desired replicas count as ready."""
    spec, status = item.get('spec', {}), item.get('status', {})
    desired = spec.get('replicas', 1)
    if desired == 0:
        return True
    available = status.get('availableReplicas', status.get('readyReplicas') if item.get('kind') == 'StatefulSet' else None)
    return (status.get('observedGeneration') == item.get('metadata', {}).get('generation')
            and status.get('readyReplicas') == desired and available == desired)


def workloads_check(items, namespace):
    if not items:
        return check('runtime-workloads', 'fail', 'runtime-not-installed',
                     'no Deployment or StatefulSet in ' + namespace, LOCAL_REMEDY)
    unavailable = sorted(i['metadata']['name'] for i in items if not workload_ready(i))
    scaled = sorted(i['metadata']['name'] for i in items if i.get('spec', {}).get('replicas', 1) == 0)
    detail = {'namespace': namespace, 'workloads': len(items), **({'scaledToZero': scaled} if scaled else {})}
    if unavailable:
        detail['unavailable'] = unavailable
        return check('runtime-workloads', 'fail', 'runtime-workloads-unavailable', detail,
                     'inspect them with kubectl describe -n ' + namespace + ' and their pod events; then ' + LOCAL_REMEDY)
    return check('runtime-workloads', 'ok', 'runtime-workloads-available', detail)


def images_check(record, deployments):
    """Each runtime component runs the digest of the recorded image lock."""
    lock = (record or {}).get('images') or {}
    repository = (lock.get('image') or {}).get('repository')
    components = lock.get('components') or {}
    if not repository or set(components) != set(install.COMPONENTS):
        return check('runtime-images', 'warn', 'image-lock-not-recorded',
                     'the installation report records no complete image lock', LOCAL_REMEDY)
    drift = {}
    for key, name in install.COMPONENT_NAMES.items():
        expected = repository + '@' + components[key]['digest']
        item = deployments.get('ai-sdlc-' + name)
        if item is None:
            drift[name] = 'absent'
            continue
        images = [c.get('image') for c in item.get('spec', {}).get('template', {}).get('spec', {}).get('containers', [])]
        if expected not in images:
            drift[name] = 'runs another image'
    detail = {'imageTag': (lock.get('image') or {}).get('tag'), 'components': len(install.COMPONENT_NAMES)}
    if drift:
        detail['drift'] = drift
        return check('runtime-images', 'fail', 'image-digest-drift', detail,
                     'the cluster no longer runs the recorded image lock; ' + LOCAL_REMEDY)
    return check('runtime-images', 'ok', 'image-digests-match', detail)


def ready_endpoints(run, kubectl, namespace, service):
    slices = get_json(run, kubectl, 'endpointslices', '-n', namespace, '-l', 'kubernetes.io/service-name=' + service)
    return sum(1 for s in slices.get('items', []) for e in s.get('endpoints') or []
               if (e.get('conditions') or {}).get('ready', True))


def console_check(run, kubectl, record, deployments):
    if not (record or {}).get('flowConsoleEnabled'):
        return check('flow-console', 'ok', 'console-not-enabled', 'the flow console is not installed')
    item = deployments.get(CONSOLE_DEPLOYMENT)
    if item is None:
        return check('flow-console', 'fail', 'console-missing', 'Deployment ' + CONSOLE_DEPLOYMENT + ' is absent',
                     LOCAL_REMEDY + ' and --flow-console')
    if not workload_ready(item):
        return check('flow-console', 'fail', 'console-not-ready', 'Deployment ' + CONSOLE_DEPLOYMENT + ' is not available',
                     'inspect kubectl describe deployment ' + CONSOLE_DEPLOYMENT + ' -n ' + install.NAMESPACE)
    endpoints = ready_endpoints(run, kubectl, install.NAMESPACE, install.CONSOLE_SERVICE)
    if not endpoints:
        return check('flow-console', 'fail', 'console-no-endpoints',
                     'Service ' + install.CONSOLE_SERVICE + ' has no ready endpoint in the cluster',
                     'check the console pod readiness probe and Service selector')
    return check('flow-console', 'ok', 'console-serving',
                 {'service': install.NAMESPACE + '/' + install.CONSOLE_SERVICE, 'readyEndpoints': endpoints})


def tekton_check(run, kubectl, record):
    if not (record or {}).get('tektonCI'):
        return check('tekton-ci', 'ok', 'tekton-not-enabled', 'Tekton CI is not installed')
    observation = tekton_ci_install.observe(run, kubectl)
    if observation['ready']:
        return check('tekton-ci', 'ok', 'tekton-ready',
                     {'release': observation['release'], 'pipelines': len(observation['pipelines']),
                      'tasks': len(observation['tasks'])})
    detail = {'release': observation['release'],
              'unavailable': sorted(n for n, ready in observation['deployments'].items() if not ready),
              'hardenedConfiguration': observation['hardenedConfiguration'],
              'missingPipelines': sorted(set(tekton_ci_install.PIPELINES) - set(observation['pipelines'])),
              'missingTasks': sorted(set(tekton_ci_install.TASKS) - set(observation['tasks']))}
    return check('tekton-ci', 'fail', 'tekton-not-ready', detail, LOCAL_REMEDY + ' and --tekton-ci')


def manager_check(run, kubectl, record):
    mode = ((record or {}).get('repositoryManager') or {}).get('mode')
    if mode is None:
        return check('repository-manager', 'ok', 'repository-manager-not-enabled', 'no repository manager is configured')
    contract = repository_manager_install.CI_NAMESPACE + '/' + repository_manager_install.SETTINGS
    detail = {'mode': mode, 'consumerContract': contract}
    if mode == 'nexus':
        item = get_json(run, kubectl, 'deployment', repository_manager_install.SERVICE, '-n',
                        repository_manager_install.NAMESPACE, '--ignore-not-found')
        if not item:
            return check('repository-manager', 'fail', 'repository-manager-missing', detail,
                         LOCAL_REMEDY + ' and --repository-manager nexus')
        if not workload_ready(item):
            return check('repository-manager', 'fail', 'repository-manager-not-ready', detail,
                         'inspect kubectl describe deployment ' + repository_manager_install.SERVICE + ' -n '
                         + repository_manager_install.NAMESPACE)
    published = run(kubectl + ['get', 'configmap', repository_manager_install.SETTINGS, '-n',
                               repository_manager_install.CI_NAMESPACE, '--ignore-not-found', '-o', 'name'],
                    capture_output=True, check=False)
    if published.returncode != 0 or not published.stdout.strip():
        return check('repository-manager', 'fail', 'repository-manager-contract-missing', detail, LOCAL_REMEDY)
    return check('repository-manager', 'ok', 'repository-manager-ready', detail)


def caches_check(run, kubectl, record):
    """Sealed verifier dependency caches deps-<key>: names, labels and phase only."""
    auto = bool(((record or {}).get('dependencyCacheAuto') or {}).get('enabled'))
    claims = [c for c in get_json(run, kubectl, 'pvc', '-n', VERIFIERS_NAMESPACE).get('items', [])
              if c['metadata']['name'].startswith('deps-') and not c['metadata']['name'].startswith('deps-fill-')]
    if not auto and not claims:
        return check('dependency-caches', 'ok', 'dependency-cache-not-enabled', 'no verifier dependency cache is used')
    sealed = [c for c in claims if (c['metadata'].get('labels') or {}).get(SEALED_LABEL) == 'sealed'
              and c.get('status', {}).get('phase') == 'Bound']
    unsealed = sorted(c['metadata']['name'] for c in claims if c not in sealed)
    detail = {'namespace': VERIFIERS_NAMESPACE, 'sealed': len(sealed), 'automatedFill': auto,
              **({'unsealed': unsealed} if unsealed else {})}
    if unsealed:
        return check('dependency-caches', 'warn', 'dependency-cache-unsealed', detail,
                     'a fill may still be running; otherwise delete the unsealed claim and let it refill '
                     '(docs/operations/dependency-cache.md)')
    if not sealed:
        return check('dependency-caches', 'warn', 'dependency-cache-none-sealed', detail,
                     'the first verification fills it with --dependency-cache-auto; otherwise seal one '
                     '(docs/operations/dependency-cache.md)')
    return check('dependency-caches', 'ok', 'dependency-cache-sealed', detail)


def delivery_check(run, kubectl, record):
    station = (record or {}).get('deliveryStation') or {}
    if not station.get('enabled'):
        return check('delivery', 'ok', 'delivery-not-enabled', 'the delivery station is not installed')
    namespace = station.get('namespace') or record.get('environment')
    if not isinstance(namespace, str) or not re.fullmatch(r'[a-z0-9][a-z0-9-]{0,62}', namespace):
        return check('delivery', 'fail', 'delivery-namespace-unknown',
                     'the installation report names no valid delivery namespace', LOCAL_REMEDY)
    items = get_json(run, kubectl, 'deployments,statefulsets', '-n', namespace).get('items', [])
    if not items:
        return check('delivery', 'warn', 'production-not-deployed', {'namespace': namespace},
                     'nothing is deployed to production yet; the first merged change deploys it')
    unavailable = sorted(i['metadata']['name'] for i in items if not workload_ready(i))
    detail = {'namespace': namespace, 'workloads': len(items)}
    if unavailable:
        detail['unavailable'] = unavailable
        return check('delivery', 'fail', 'production-workloads-unavailable', detail,
                     'inspect kubectl describe -n ' + namespace + ' and the delivery controller run records '
                     '(docs/operations/delivery-controller.md)')
    return check('delivery', 'ok', 'production-workloads-available', detail)


def configured_production_url(item):
    for container in (item or {}).get('spec', {}).get('template', {}).get('spec', {}).get('containers', []):
        for variable in container.get('env') or []:
            if variable.get('name') == PRODUCTION_URL_ENV and variable.get('value'):
                return variable['value']
    return None


def production_url_check(run, kubectl, record, deployments, manifest, cluster):
    """The flow console's production link: configured, derivable (the
    installer's A6 rule), or not available, with its reason code."""
    station = (record or {}).get('deliveryStation') or {}
    if not station.get('enabled') or not record.get('flowConsoleEnabled'):
        return check('production-url', 'ok', 'production-url-not-applicable',
                     'the production link needs the delivery station and the flow console')
    url = configured_production_url(deployments.get(CONSOLE_DEPLOYMENT))
    if url is not None:
        return check('production-url', 'ok', 'production-url-configured', {'url': url})
    if manifest is None:
        return check('production-url', 'warn', 'production-url-unset',
                     'the console shows no production link; pass --project-manifest to check whether it can be derived',
                     'declare delivery.modules[].nodePort in the project manifest, or pass --production-url, and '
                     + LOCAL_REMEDY)
    source, reason = install.production_url_source(record.get('platform'), manifest)
    if reason:
        return check('production-url', 'warn', reason, install.PRODUCTION_URL_REASONS[reason],
                     'declare delivery.modules[].nodePort in the project manifest, or pass --production-url, and '
                     + LOCAL_REMEDY)
    derived = install.derived_production_url(install.control_plane_address(kubectl, cluster, run), source)
    return check('production-url', 'warn', 'production-url-derivable', dict(source, url=derived),
                 'the console was installed without it; ' + LOCAL_REMEDY + ' to configure it')


GATEWAY_ENV = ('AI_SDLC_MODEL_ADAPTER', 'AI_SDLC_MODEL_UPSTREAM_URL', 'AI_SDLC_MODEL_UPSTREAM_MODEL',
               'AI_SDLC_MODEL_UPSTREAM_SECONDS')
CREDENTIAL_FILE_ENV = 'AI_SDLC_MODEL_UPSTREAM_CREDENTIAL_FILE'
MODEL_REMEDY = ('fix the model upstream or select another model (' + install_model_probe.DOCS + '); the gateways '
                'retry on restart, or ' + LOCAL_REMEDY)


def gateway_configuration(deployments):
    """The model gateway containers' public configuration, from the
    Deployment templates (plain env values only, never a Secret reference's
    target): {deployment: {adapter, url, model, seconds, credential}}."""
    configured = {}
    for name, item in sorted(deployments.items()):
        for container in item.get('spec', {}).get('template', {}).get('spec', {}).get('containers', []):
            if container.get('name') != install_model_probe.GATEWAY_CONTAINER:
                continue
            env = {v.get('name'): v.get('value') for v in container.get('env') or [] if 'value' in v}
            if 'AI_SDLC_MODEL_UPSTREAM_URL' not in env:
                # A private CA flag is kept even without a URL (drift): any
                # gateway declaring one skips the host probe (#1594).
                configured[name] = dict({'adapter': 'agent-cli'},
                                        **({'privateCA': True} if PRIVATE_CA_ENV in env else {}))
                continue
            configured[name] = {'adapter': env.get('AI_SDLC_MODEL_ADAPTER'), 'url': env.get('AI_SDLC_MODEL_UPSTREAM_URL'),
                                'model': env.get('AI_SDLC_MODEL_UPSTREAM_MODEL'),
                                'seconds': env.get('AI_SDLC_MODEL_UPSTREAM_SECONDS'),
                                'directAnswers': env.get('AI_SDLC_MODEL_UPSTREAM_DIRECT_ANSWERS') == 'true',
                                # omitSamplingParameters (#1603): the host probe sends what the gateways send.
                                'omitSamplingParameters': env.get(OMIT_SAMPLING_ENV) == 'true',
                                'credential': CREDENTIAL_FILE_ENV in env,
                                # A private CA bundle (#1594) the doctor does not read.
                                'privateCA': PRIVATE_CA_ENV in env}
    return configured


PRIVATE_CA_ENV = 'AI_SDLC_MODEL_UPSTREAM_CA_FILE'
OMIT_SAMPLING_ENV = 'AI_SDLC_MODEL_UPSTREAM_OMIT_SAMPLING'
PRIVATE_CA = 'model-upstream-private-ca'
TARGET_MISMATCH = 'model-upstream-target-mismatch'
TARGET_UNSAFE = 'model-upstream-target-unsafe'
SKIP_REMEDIES = {
    install_model_probe.CREDENTIAL_UNAVAILABLE: 'pass --model-credential-file to probe it from the host',
    PRIVATE_CA: ('the gateways trust only the installation\'s private CA bundle (ConfigMap '
                 'ai-sdlc-model-upstream-ca), which the doctor does not read, so a host probe would not test the same '
                 'trust; the gateways\' startup benchmark checks the endpoint from the cluster'),
    TARGET_MISMATCH: ('the gateways call another url or model than the installation recorded; review the worker and '
                      'verifier Deployments, then ' + LOCAL_REMEDY),
    TARGET_UNSAFE: ('the gateways call an endpoint outside the reviewed forms (HTTPS to a DNS name, or plain HTTP to '
                    'a private address); review the worker and verifier Deployments, then ' + LOCAL_REMEDY),
}


def recorded_upstream(record):
    """The url and model the reviewed installation recorded (its
    modelUpstreamProbe report), or None."""
    report = (record or {}).get('modelUpstreamProbe')
    if isinstance(report, dict) and isinstance(report.get('url'), str) and isinstance(report.get('model'), str):
        return report['url'], report['model']
    return None


def host_probe(configured, credential_file, probe, read_credential, record=None):
    """The opt-in probe from the host (--probe-model-upstream) of the one
    upstream the gateways use, or a skip reason. The target comes from the
    live Deployment, which someone able to patch it could redirect: it must
    be one of the reviewed endpoint forms (TARGET_UNSAFE otherwise), and the
    operator's credential is sent only when url and model also equal the
    installation record (TARGET_MISMATCH otherwise). A private CA bundle,
    recorded by the installation (modelUpstreamCA) or declared by ANY live
    gateway, skips the probe before anything is read or sent: the host
    would probe with its system trust, not the reviewed bundle, and a live
    gateway missing the CA flag (drift) must not make it look public."""
    if (record or {}).get('modelUpstreamCA') or any(c.get('privateCA') for c in configured.values()):
        return {'status': 'skipped', 'reason': PRIVATE_CA}
    # Gateways that share url and model but differ on omitSamplingParameters
    # send different requests: one probe cannot stand for both (#1603).
    upstreams = {(c['url'], c['model'], bool(c.get('omitSamplingParameters'))): c
                 for c in configured.values() if c.get('url')}
    if not upstreams:
        return {'status': 'skipped', 'reason': 'model-upstream-not-configured'}
    if len(upstreams) != 1:
        return {'status': 'skipped', 'reason': 'model-upstream-ambiguous'}
    [upstream] = upstreams.values()
    seconds = upstream.get('seconds')
    target = {'url': upstream['url'], 'model': upstream['model'],
              'seconds': int(seconds) if isinstance(seconds, str) and seconds.isdigit() else None,
              'directAnswers': bool(upstream.get('directAnswers'))}
    if upstream.get('omitSamplingParameters'):
        # The gateways never send temperature (#1603): neither does the probe.
        target['omitSamplingParameters'] = True
    if not install_model_probe.safe_target(target['url']):
        return {'status': 'skipped', 'reason': TARGET_UNSAFE}
    credential = None
    if upstream.get('credential'):
        if credential_file is None:
            # The token is only in the cluster Secret; the doctor never reads it.
            return {'status': 'skipped', 'reason': install_model_probe.CREDENTIAL_UNAVAILABLE}
        if recorded_upstream(record) != (target['url'], target['model']):
            # Never send the operator's token where the reviewed install did not.
            return {'status': 'skipped', 'reason': TARGET_MISMATCH}
        credential = read_credential(credential_file)
    return probe(target, credential)


def benchmark_passed(run, kubectl, pod):
    """Whether the current model-gateway container of pod logged its passed
    startup benchmark (the model-benchmark event with its profile). Only that
    event is looked for; nothing from the log is reported."""
    if not isinstance(pod, str) or not GATEWAY_POD.fullmatch(pod):
        return False
    try:
        result = run(kubectl + list(gateway_log_read(pod)), capture_output=True, check=False)
    except (OSError, subprocess.SubprocessError, NotReadOnly):
        return False
    if result.returncode != 0:
        return False
    passed = False
    for line in (result.stdout or '').splitlines():
        try:
            event = json.loads(line)
        except ValueError:
            continue
        if not isinstance(event, dict):
            continue
        if event.get('event') == 'model-benchmark':
            passed = True
        elif event.get('event') == 'model-benchmark-recheck-failed':
            # A later recheck that failed: not shown recovered (conservative).
            passed = False
    return passed


def model_upstream_check(run, kubectl, deployments, probe_upstream=False, credential_file=None,
                         probe=install_model_probe.probe, read_credential=None, record=None):
    """Whether the model gateways can call the configured model (#1103):
    their containers' state and termination messages in pod status, and,
    with --probe-model-upstream, one bounded request from the host."""
    configured = gateway_configuration(deployments)
    if not configured:
        return check('model-upstream', 'ok', 'model-gateway-not-installed',
                     'no model gateway is installed (maintenance or shadow profile)')
    pods = get_json(run, kubectl, 'pods', '-n', install.NAMESPACE).get('items', [])
    states = install_model_probe.gateway_states(pods)
    first = next(iter(configured.values()))
    detail = {'adapter': first.get('adapter'), **{k: first[k] for k in ('url', 'model') if first.get(k)},
              'gateways': sorted(configured)}
    if states:
        detail['containers'] = states
    hosted = None
    if probe_upstream:
        if read_credential is None:
            import candidate_install
            read_credential = candidate_install.read_upstream_credential
        hosted = host_probe(configured, credential_file, probe, read_credential, record)
        detail['hostProbe'] = hosted
    failing = [s for s in states if not s['ready']]
    reasons = {s.get('reason') for s in failing}
    if install_model_probe.REASON in reasons:
        remedy = MODEL_REMEDY
        if hosted is not None and hosted['status'] == 'reachable':
            remedy = ('the host reaches the upstream but the gateways do not: check the upstream document\'s cidr and '
                      'port (the gateway egress rule); ' + LOCAL_REMEDY)
        return check('model-upstream', 'fail', install_model_probe.REASON, detail, remedy)
    if hosted is not None and hosted['status'] == 'unavailable':
        return check('model-upstream', 'fail', install_model_probe.REASON, detail, MODEL_REMEDY)
    if install_model_probe.BENCHMARK_REASON in reasons:
        return check('model-upstream', 'fail', install_model_probe.BENCHMARK_REASON, detail,
                     'the model answers but fails the gateway benchmark (too slow or no valid tool call); see '
                     + install_model_probe.DOCS)
    desired = sum(deployments[name].get('spec', {}).get('replicas', 1) for name in configured)
    observed = install_model_probe.gateway_pods(pods)
    if observed < desired:
        # A Pending pod has no container status: no gateway has started.
        detail['gatewayPods'] = {'desired': desired, 'started': observed}
    if failing or observed < desired:
        return check('model-upstream', 'fail', 'model-gateway-not-ready', detail,
                     'inspect kubectl describe pod -n ' + install.NAMESPACE + ' for the model-gateway container')
    if hosted is not None and hosted['status'] == 'reachable':
        # Every gateway runs and the model answers: earlier restarts are history.
        return check('model-upstream', 'ok', 'model-upstream-reachable', detail)
    if hosted is not None and hosted['status'] == 'skipped':
        # A target the review did not install is drift, not a missing input.
        return check('model-upstream', 'fail' if hosted['reason'] in (TARGET_MISMATCH, TARGET_UNSAFE) else 'warn',
                     hosted['reason'], detail, SKIP_REMEDIES.get(hosted['reason']))
    if states and all(s.get('startedAfterExit') for s in states) and all(
            benchmark_passed(run, kubectl, s['pod']) for s in states):
        # Every restarted gateway started after its last exit and its current
        # log shows a passed startup benchmark: information, not a warning (#1126).
        for state in states:
            state['recovered'] = True
        return check('model-upstream', 'ok', 'model-gateway-recovered', detail)
    if states:
        # Running again after an earlier exit: it may still be benchmarking.
        return check('model-upstream', 'warn', 'model-gateway-restarted', detail,
                     'the gateway restarted (see its last termination); if it keeps restarting, ' + MODEL_REMEDY)
    return check('model-upstream', 'ok', 'model-gateway-running', detail)


INTAKE_INCOMPLETE = re.compile(r'intake scan incomplete at ([a-z0-9-]{1,80}); cursor retained'
                               r'(?: \(failures ([0-9]{1,2}), next scan in ([0-9hms.]{1,20})\))?$')
INTAKE_CLEARED = 'intake scan complete; backoff cleared'


def reset_command(kubeconfig, cluster):
    """The reset, bound to this installation's kubeconfig and context (the
    operator's default context may select another cluster)."""
    return ('kubectl --kubeconfig ' + str(kubeconfig) + ' --context kind-' + cluster + ' -n ' + install.NAMESPACE
            + ' exec deploy/' + INTAKE_DEPLOYMENT + ' -- /component reset-backoff --actor <you> --note "<why the cause is fixed>"')


def intake_cursor_check(run, kubectl, deployments, kubeconfig, cluster):
    """The intake cursor's backoff, read from the intake's own newest log
    lines (the doctor never execs into a pod or reads the database)."""
    item = deployments.get(INTAKE_DEPLOYMENT)
    if item is None:
        return check('intake-cursor', 'warn', 'intake-not-installed', 'the intake Deployment is absent', LOCAL_REMEDY)
    if not item.get('spec', {}).get('replicas', 1):
        return check('intake-cursor', 'ok', 'intake-inactive', 'the intake is scaled to zero')
    result = run(kubectl + list(INTAKE_LOG_READ), capture_output=True, check=False)
    if result.returncode != 0:
        return check('intake-cursor', 'warn', 'intake-log-unavailable', 'the intake log could not be read',
                     'check the intake pod with kubectl -n ' + install.NAMESPACE + ' get pods')
    latest = None
    for line in result.stdout.splitlines():
        stamp, _, message = line.partition(' ')
        if message.endswith(INTAKE_CLEARED):
            latest = None
            continue
        match = INTAKE_INCOMPLETE.search(message)
        if match:
            latest = (stamp, match)
    if latest is None:
        return check('intake-cursor', 'ok', 'intake-scanning',
                     'no incomplete scan since the newest complete one in the last %d log lines' % INTAKE_LOG_TAIL)
    stamp, match = latest
    detail = {'step': match.group(1), 'lastIncompleteScanAt': stamp}
    if match.group(2) is not None:
        detail.update(failures=int(match.group(2)), nextScanIn=match.group(3))
    cause = ('the cluster has no egress to GitHub (see the cluster-egress check); '
             if re.search(r'-(dns|transport)(-timeout)?$', match.group(1)) else '')
    return check('intake-cursor', 'warn', 'intake-backing-off', detail,
                 cause + 'fix the cause the step names, then make the next scan due now with: '
                 + reset_command(kubeconfig, cluster)
                 + ' (docs/operations/intake-backoff.md)')


READINESS_NAME = r'[A-Za-z0-9_.$#-]{1,100}'
READINESS_LINE = re.compile(r'repository readiness ([A-Za-z0-9_.-]{1,100}/[A-Za-z0-9_.-]{1,100}) ([0-9a-f]{40}): '
                            r'(ready|repository-not-ready|retrying|error) attempt=([0-9]{1,2})/([0-9]{1,2})'
                            r'(?: cause=([a-z-]{1,40}))?(?: effective=([a-z-]{1,40}))?(?: failingTests=([0-9]{1,6}))?'
                            r'(?: flakyTests=([0-9]{1,6})(?: flaky=(' + READINESS_NAME + r'(?:,' + READINESS_NAME
                            + r'){0,99}))?)?$')
READINESS_DOCS = ' (docs/operations/repository-readiness.md)'
READINESS_REMEDIES = {
    'baseline-red': 'fix the failing build, build check or tests on the base branch',
    'cache-incomplete': 'refill the CI dependency cache (docs/operations/dependency-cache.md; rerun the install or '
                        'the fill)',
    'verification-unrunnable': 'make the build run offline in the sandbox',
}


READINESS_INHERITED_LINE = re.compile(r'intake recorded issue #[0-9]{1,9}: readiness-inherited from base revision [0-9a-f]{40} '
                                      r'\(base revision [0-9a-f]{40} is still checked\)$')


def readiness_inherited_count(run, kubectl):
    """How many issues the newest intake log lines recorded on inherited
    readiness (readiness-inherited), or None when the log cannot be read.
    The metric ai_sdlc_intake_readiness_inherited_total counts them over the
    intake's lifetime; this is the doctor's recent window."""
    try:
        result = run(kubectl + list(INTAKE_LOG_READ), capture_output=True, check=False)
    except (OSError, subprocess.SubprocessError):
        # An optional count never hides the worker's readiness result.
        return None
    if result.returncode != 0:
        return None
    return sum(1 for line in result.stdout.splitlines() if READINESS_INHERITED_LINE.search(line.partition(' ')[2]))


def recheck_command(kubeconfig, context):
    """The readiness re-check, bound to this installation's kubeconfig and
    context (the operator's default context may select another cluster)."""
    return ('kubectl --kubeconfig ' + str(kubeconfig) + ' --context ' + context + ' -n ' + install.NAMESPACE
            + ' exec deploy/' + INTAKE_DEPLOYMENT
            + ' -- /component recheck-readiness --actor <you> --note "<why the cause is fixed>"')


def repository_readiness_check(run, kubectl, deployments, kubeconfig, context):
    """The newest repository readiness result, read from the worker's own
    newest log lines (the doctor never execs into a pod or reads the
    database). Shared with the installer's post-install report."""
    item = deployments.get(WORKER_DEPLOYMENT)
    if item is None:
        return check('repository-readiness', 'warn', 'worker-not-installed', 'the worker Deployment is absent',
                     LOCAL_REMEDY)
    if not item.get('spec', {}).get('replicas', 1):
        return check('repository-readiness', 'ok', 'worker-inactive', 'the worker is scaled to zero')
    result = run(kubectl + list(WORKER_LOG_READ), capture_output=True, check=False)
    if result.returncode != 0:
        return check('repository-readiness', 'warn', 'worker-log-unavailable', 'the worker log could not be read',
                     'check the worker pod with kubectl -n ' + install.NAMESPACE + ' get pods')
    latest = None
    for line in result.stdout.splitlines():
        stamp, _, message = line.partition(' ')
        match = READINESS_LINE.search(message)
        if match:
            latest = (stamp, match)
    if latest is None:
        return check('repository-readiness', 'ok', 'repository-readiness-unknown',
                     'no repository readiness attempt in the last %d worker log lines (readiness does not apply to a '
                     'manifest without a maven-build-test tool, or no attempt ran yet)' % WORKER_LOG_TAIL)
    stamp, match = latest
    repository, revision, result, attempt, attempts, cause, effective, failing, flaky_count, flaky = match.groups()
    detail = {'repository': repository, 'baseRevision': revision, 'attempt': int(attempt), 'attempts': int(attempts),
              'checkedAt': stamp}
    inherited = readiness_inherited_count(run, kubectl) if INTAKE_DEPLOYMENT in deployments else None
    if inherited:
        # Issues recorded on an earlier base revision's ready result while
        # their own base revision was checked (last INTAKE_LOG_TAIL lines).
        detail.update(inheritedIssues=inherited, inheritedWindow='last %d intake log lines' % INTAKE_LOG_TAIL)
    recheck = ', then re-check with: ' + recheck_command(kubeconfig, context) + READINESS_DOCS
    if result == 'ready':
        if flaky_count:
            # Known-flaky tests are reported, never held on (issue #1339).
            detail.update(flakyTests=flaky.split(',') if flaky else [], flakyTestCount=int(flaky_count))
            return check('repository-readiness', 'warn', 'repository-ready-flaky-tests', detail,
                         'the repository is ready; fix or quarantine the named flaky tests on the base branch (issues '
                         'are not held on them, but a flaky failure in a candidate\'s runs can still refuse it)'
                         + READINESS_DOCS)
        return check('repository-readiness', 'ok', 'repository-ready', detail)
    if result == 'repository-not-ready':
        detail.update(cause=cause, failingTests=int(failing or 0))
        if flaky:
            detail['flakyTests'] = flaky.split(',')
        elif flaky_count:
            detail['flakyTests'] = []
        if flaky_count:
            detail['flakyTestCount'] = int(flaky_count)
        remedy = READINESS_REMEDIES.get(cause, 'fix the cause on the base branch')
        if cause == 'verification-unrunnable':
            remedy += READINESS_DOCS
        return check('repository-readiness', 'fail', 'repository-not-ready', detail, remedy + recheck)
    detail['cause'] = cause
    # A retry or an error that kept the base revision's earlier not-ready
    # cause (its effective result): issues stay held under that cause.
    held = ''
    if effective:
        detail['heldUnder'] = effective
        held = ('; issues stay held under the previous cause %s until a result is recorded' % effective
                + (' (it is re-checked automatically by time, within the bound)' if effective == 'cache-incomplete' else ''))
    if result == 'retrying':
        return check('repository-readiness', 'warn', 'repository-readiness-retrying', detail,
                     'an infrastructure error; the worker retries with backoff' + held + '. If it persists, check '
                     'Tekton CI (the tekton-ci check)' + recheck)
    if effective:
        return check('repository-readiness', 'fail', 'repository-readiness-error-held', detail,
                     'every attempt failed for an infrastructure reason' + held + '; check Tekton CI (the tekton-ci '
                     'check)' + recheck)
    return check('repository-readiness', 'warn', 'repository-readiness-error', detail,
                 'every attempt failed for an infrastructure reason, so issues proceed with a warning; check Tekton '
                 'CI (the tekton-ci check)' + recheck)


def installed_repository_readiness(run, kubectl, kubeconfig, context):
    """The repository-readiness check for the installer's post-install
    report: the same read-only check through the same guard; any read error is
    a warning, never a failure of the install."""
    guarded = readonly(run, kubectl, None, None)
    try:
        items = get_json(guarded, kubectl, 'deployments,statefulsets', '-n', install.NAMESPACE).get('items', [])
        deployments = {i['metadata']['name']: i for i in items if i.get('kind', 'Deployment') == 'Deployment'}
        return repository_readiness_check(guarded, kubectl, deployments, kubeconfig, context)
    except (ValueError, OSError, KeyError, TypeError, subprocess.SubprocessError) as error:
        return check('repository-readiness', 'warn', 'check-error', failure_detail(error),
                     'run ./install.sh doctor later')


def egress_remedy(provider, nodes):
    if provider == 'podman':
        return ('restore the kind network\'s forwarding rules with: sudo podman network reload ' + ' '.join(nodes)
                + '; a firewalld reload (for example on a VPN connect) drops them: add the kind network\'s bridge '
                '(podman network inspect kind) to a firewalld zone, e.g. sudo firewall-cmd --permanent '
                '--zone=trusted --add-interface=<bridge> && sudo firewall-cmd --reload '
                '(docs/operations/local-evaluation-troubleshooting.md)')
    return ('restore the kind network\'s forwarding rules by restarting the Docker daemon, and check the host '
            'firewall and VPN (docs/operations/local-evaluation-troubleshooting.md)')


def cluster_egress_check(run, kind, provider, cluster, env):
    """DNS and HTTPS from each kind node container to the forge's API host:
    a host firewall reload can leave the host online and the nodes cut off."""
    listed = run([kind, 'get', 'nodes', '--name', cluster], env=env, capture_output=True, check=False)
    nodes = sorted(n for n in listed.stdout.split() if node_container(cluster, n)) if listed.returncode == 0 else []
    if not nodes:
        return check('cluster-egress', 'warn', 'egress-not-checked', 'kind listed no node container of the cluster',
                     'check the kind node containers with ' + provider + ' ps')
    dns_failed, blocked = [], []
    for node in nodes:
        resolved = run([provider, 'exec', node, *EGRESS_DNS], capture_output=True, check=False)
        if resolved.returncode != 0 or not resolved.stdout.strip():
            dns_failed.append(node)
            continue
        answered = run([provider, 'exec', node, *EGRESS_HTTPS], capture_output=True, check=False)
        code = answered.stdout.strip()
        # Any HTTP answer (even a rate limit) proves egress; 000 is none.
        if answered.returncode != 0 or not re.fullmatch(r'[1-5][0-9]{2}', code):
            blocked.append(node)
    detail = {'host': EGRESS_HOST, 'nodes': nodes}
    if dns_failed:
        return check('cluster-egress', 'fail', 'egress-dns-failed', dict(detail, dnsFailed=dns_failed, blocked=blocked),
                     egress_remedy(provider, nodes))
    if blocked:
        return check('cluster-egress', 'fail', 'egress-blocked', dict(detail, blocked=blocked),
                     egress_remedy(provider, nodes))
    return check('cluster-egress', 'ok', 'egress-ok', detail)


NODE_ADDRESSES_REMEDY = ('the kind node containers restarted with new addresses (for example after a stop or pause); '
                         'rerun ./install.sh local with the same options, or ./install.sh quickstart --config with the '
                         'same file, to reconcile the runtime and record them; add the new addresses to the local model '
                         'service allowedClients (--bridge-config) and recheck the production link '
                         '(docs/operations/local-evaluation-troubleshooting.md#kind-node-addresses-changed)')


def recorded_node_addresses(record):
    recorded = (((record or {}).get('nodeResources') or {}).get('nodeAddresses'))
    return recorded if isinstance(recorded, dict) and recorded else None


def node_addresses_check(run, kind, provider, cluster, env, record, deployments):
    """The kind node containers' network addresses now against those the
    installation recorded: a node restarted with a new address leaves the
    local model service allowlist and a derived production link stale (#1129)."""
    recorded = recorded_node_addresses(record)
    if recorded is None:
        return check('node-addresses', 'warn', 'node-addresses-not-recorded',
                     'the installation report records no kind node addresses',
                     LOCAL_REMEDY + ' (it records them)')
    listed = run([kind, 'get', 'nodes', '--name', cluster], env=env, capture_output=True, check=False)
    if listed.returncode != 0:
        raise ValueError('kind could not list the cluster nodes')
    names = sorted(n for n in listed.stdout.split() if node_container(cluster, n))
    current = {}
    for name in names:
        result = run(node_networks_read(provider, name), capture_output=True, check=False)
        current[name] = kind_nodes.network_address(provider, result.stdout) if result.returncode == 0 else None
    # A node recorded without an address (a single node off kind's network)
    # cannot be compared; a node added or gone since install has changed.
    changed = {name: {'recorded': recorded.get(name), 'current': current.get(name)}
               for name in sorted(set(recorded) | set(current))
               if recorded.get(name) != current.get(name) and not (name in recorded and recorded[name] is None)}
    detail = {'nodes': {name: current[name] for name in names}}
    if not changed:
        return check('node-addresses', 'ok', 'node-addresses-match', detail)
    stale = {entry['recorded'] for entry in changed.values() if entry['recorded']}
    affected = []
    if (record or {}).get('modelBridge'):
        affected.append('model-bridge-allowlist')
    url = configured_production_url((deployments or {}).get(CONSOLE_DEPLOYMENT))
    if url and urllib.parse.urlsplit(url).hostname in stale:
        affected.append('production-url')
    detail.update(changed=changed, affected=affected)
    # Only a warning when nothing the installer configured depends on them.
    return check('node-addresses', 'fail' if affected else 'warn', 'node-addresses-changed', detail,
                 NODE_ADDRESSES_REMEDY)


def not_checked(ids, why):
    return [check(i, 'warn', 'not-checked', why, 'resolve the failed check first') for i in ids]


CLUSTER_CHECKS = ('nodes', 'node-addresses', 'cluster-egress', 'runtime-workloads', 'runtime-images', 'model-upstream', 'flow-console', 'tekton-ci',
                  'repository-manager', 'dependency-caches', 'delivery', 'production-url', 'intake-cursor',
                  'repository-readiness')


def diagnose(cluster, state, cache, run=install.run, manifest=None, observe=host_resources.observe,
             tools_lock=TOOLS_LOCK, model_probe=None):
    """The report for one installation; every command goes through readonly()."""
    checks = []
    record, problem = read_record(state)
    checks.append(record_check(record, problem, cluster))
    if checks[-1]['status'] != 'ok':
        # Never inspect with another cluster's (or an unreadable) report.
        record = None
    try:
        ownership = json.loads((state / 'ownership.json').read_text())
    except (OSError, ValueError):
        ownership = None
    if not isinstance(ownership, dict) or ownership.get('cluster') != cluster:
        ownership = None
    tools_result, binaries = tools_check(cache, tools_lock)
    checks.append(tools_result)
    provider = (record or {}).get('provider') or (ownership or {}).get('provider')
    if provider is None:
        provider = next((p for p in ('docker', 'podman') if shutil.which(p)), None)
    kubeconfig = state / 'kubeconfig'
    kubectl = ([binaries['kubectl'], '--kubeconfig', kubeconfig, '--context', 'kind-' + cluster,
                '--request-timeout', REQUEST_TIMEOUT] if 'kubectl' in binaries else None)
    guarded = readonly(run, kubectl, binaries.get('kind'), provider, cluster)
    runtime_result, runtime_ready = runtime_check(guarded, provider)
    checks.append(runtime_result)

    def attempt(id, function, *args):
        try:
            return function(*args)
        except (ValueError, OSError, KeyError, subprocess.SubprocessError) as error:
            if isinstance(error, NotReadOnly):
                raise
            return check(id, 'fail', 'check-error', failure_detail(error), 'rerun the doctor; report it if it persists')

    env = dict(os.environ, KIND_EXPERIMENTAL_PROVIDER=provider or '')

    def host():
        storage = cluster_mib = None
        if runtime_ready:
            storage = install.container_storage(provider, guarded)
            if 'kind' in binaries:
                cluster_mib = install.cluster_memory(provider, binaries['kind'], cluster, env, guarded)
        return resources_check(record, observe({'containerStorage': storage, 'state': state}), cluster_mib)
    checks.append(attempt('host-resources', host))
    if manifest is not None:
        checks.append(verification_repair_check(manifest, record))

    if (record or {}).get('platform', 'kind') != 'kind':
        checks.append(check('kind-cluster', 'warn', 'platform-not-supported',
                            'the doctor inspects kind installations; this one is ' + str(record.get('platform')),
                            'use ./install.sh status for this platform'))
        checks += not_checked(CLUSTER_CHECKS, 'the platform is not inspected yet')
        return report(cluster, checks, inspected=False)
    cluster_result = attempt('kind-cluster', cluster_check, guarded, binaries, provider, runtime_ready, cluster,
                             kubeconfig, kubectl, ownership, env)
    checks.append(cluster_result)
    if cluster_result['status'] != 'ok':
        checks += not_checked(CLUSTER_CHECKS, 'the cluster could not be inspected')
        return report(cluster, checks)
    checks.append(attempt('nodes', nodes_check, guarded, kubectl))
    addresses_at = len(checks)
    checks.append(attempt('cluster-egress', cluster_egress_check, guarded, binaries['kind'], provider, cluster, env))
    workloads = None
    try:
        workloads = get_json(guarded, kubectl, 'deployments,statefulsets', '-n', install.NAMESPACE).get('items', [])
    except (ValueError, subprocess.SubprocessError) as error:
        checks.append(check('runtime-workloads', 'fail', 'check-error', failure_detail(error),
                            'rerun the doctor; report it if it persists'))
    deployments = {i['metadata']['name']: i for i in workloads or [] if i.get('kind', 'Deployment') == 'Deployment'}
    # Reported after nodes; read here, where the console's production link is known.
    checks.insert(addresses_at, attempt('node-addresses', node_addresses_check, guarded, binaries['kind'], provider,
                                        cluster, env, record, deployments))
    if workloads is None:
        checks += not_checked(CLUSTER_CHECKS[4:], 'the runtime namespace could not be read')
        return report(cluster, checks)
    checks.append(workloads_check(workloads, install.NAMESPACE))
    checks.append(images_check(record, deployments))
    # model_probe: None, or {'credential_file': ..., 'probe': ...} with
    # --probe-model-upstream (the only request the doctor sends outside the
    # guard: one completion to the model upstream, never to the cluster).
    checks.append(attempt('model-upstream', model_upstream_check, guarded, kubectl, deployments,
                          model_probe is not None, (model_probe or {}).get('credential_file'),
                          (model_probe or {}).get('probe', install_model_probe.probe), None, record))
    checks.append(attempt('flow-console', console_check, guarded, kubectl, record, deployments))
    checks.append(attempt('tekton-ci', tekton_check, guarded, kubectl, record))
    checks.append(attempt('repository-manager', manager_check, guarded, kubectl, record))
    checks.append(attempt('dependency-caches', caches_check, guarded, kubectl, record))
    checks.append(attempt('delivery', delivery_check, guarded, kubectl, record))
    checks.append(attempt('production-url', production_url_check, guarded, kubectl, record, deployments, manifest,
                          cluster))
    checks.append(attempt('intake-cursor', intake_cursor_check, guarded, kubectl, deployments, kubeconfig, cluster))
    checks.append(attempt('repository-readiness', repository_readiness_check, guarded, kubectl, deployments,
                          kubeconfig, 'kind-' + cluster))
    return report(cluster, checks)


def verification_repair_check(manifest, record):
    """Whether verification repair can run for the installed project
    manifest: it needs verification.result.junitPath, or every failing
    candidate ends as no-test-report (#1867). Read from the manifest alone."""
    detail = {'verificationRepairEnabled': bool((record or {}).get('verificationRepairEnabled'))}
    warning = project_install.repair_disabled(manifest)
    if warning:
        return check('verification-repair', 'warn', 'verification-repair-no-test-report',
                     dict(detail, reason=warning),
                     'set verification.result.junitPath in the project manifest and reinstall it through reviewed '
                     'configuration')
    return check('verification-repair', 'ok', 'verification-repair-test-report',
                 dict(detail, junitPath=manifest['verification']['result']['junitPath']))


def cluster_check(run, binaries, provider, runtime_ready, cluster, kubeconfig, kubectl, ownership, env):
    if 'kind' not in binaries or kubectl is None or not runtime_ready:
        return check('kind-cluster', 'fail', 'cluster-not-inspectable',
                     'the pinned kind and kubectl and a ready container runtime are needed',
                     'resolve the host-tools and container-runtime checks')
    listed = run([binaries['kind'], 'get', 'clusters'], env=env, capture_output=True, check=False)
    if listed.returncode != 0:
        return check('kind-cluster', 'fail', 'cluster-unreachable', 'kind could not list clusters',
                     'check the ' + provider + ' runtime')
    if cluster not in listed.stdout.split():
        return check('kind-cluster', 'fail', 'cluster-missing', 'kind has no cluster ' + cluster,
                     'install with ./install.sh local --cluster ' + cluster)
    if not kubeconfig.is_file():
        return check('kind-cluster', 'fail', 'kubeconfig-missing', 'the installation kubeconfig is absent',
                     LOCAL_REMEDY + ' (it exports the kubeconfig again)')
    result = run(kubectl + ['get', 'namespace', 'kube-system', '-o', 'jsonpath={.metadata.uid}'],
                 capture_output=True, check=False)
    uid = result.stdout.strip() if result.returncode == 0 else ''
    if not uid:
        return check('kind-cluster', 'fail', 'cluster-unreachable', 'the Kubernetes API did not answer',
                     'check the kind node containers with ' + provider + ' ps')
    if ownership is None or ownership.get('clusterUID') != uid or ownership.get('cluster') != cluster:
        return check('kind-cluster', 'fail', 'cluster-ownership-mismatch',
                     'the cluster identity differs from its ownership record (recreated outside the installer?)',
                     'use another --cluster; the installer refuses to adopt it')
    return check('kind-cluster', 'ok', 'cluster-owned', {'cluster': cluster, 'provider': provider})


def nodes_check(run, kubectl):
    nodes = get_json(run, kubectl, 'nodes').get('items', [])
    if not nodes:
        return check('nodes', 'fail', 'nodes-not-ready', 'the cluster reports no node', LOCAL_REMEDY)
    not_ready = sorted(n['metadata']['name'] for n in nodes
                       if not any(c.get('type') == 'Ready' and c.get('status') == 'True'
                                  for c in n.get('status', {}).get('conditions', [])))
    if not_ready:
        return check('nodes', 'fail', 'nodes-not-ready', {'nodes': len(nodes), 'notReady': not_ready},
                     'inspect kubectl describe node and the node container logs')
    return check('nodes', 'ok', 'nodes-ready', {'nodes': len(nodes)})


def report(cluster, checks, inspected=True):
    """healthy only when the installation was inspected and no check failed:
    a platform the doctor cannot inspect is never reported healthy."""
    counts = {s: sum(1 for c in checks if c['status'] == s) for s in STATUSES}
    return {'version': VERSION, 'cluster': cluster, 'inspected': inspected,
            'healthy': inspected and counts['fail'] == 0, 'summary': counts, 'checks': checks}


def main(argv):
    parser = argparse.ArgumentParser(prog='install.sh doctor', description=__doc__.splitlines()[0])
    parser.add_argument('--cluster', default='ai-sdlc', help='The installed cluster to inspect (default ai-sdlc)')
    parser.add_argument('--project-manifest', type=Path,
                        help='The installed project manifest, to tell whether a missing production link can be derived '
                             'and whether verification repair has the JUnit report it needs')
    parser.add_argument('--repository', help='The manifest repository (default: the installation report\'s)')
    parser.add_argument('--probe-model-upstream', action='store_true',
                        help='Also send one bounded completion request from this host to the model upstream the '
                             'gateways use (the model-upstream check); off by default')
    parser.add_argument('--model-credential-file', type=Path,
                        help='The model service bearer token file, sent only by --probe-model-upstream when the '
                             'gateways use a credential; the doctor never reads the cluster Secret')
    args = parser.parse_args(argv)
    if args.model_credential_file is not None and not args.probe_model_upstream:
        raise ValueError('--model-credential-file requires --probe-model-upstream')
    if not re.fullmatch(r'[a-z][a-z0-9-]{0,35}', args.cluster):
        raise ValueError('Invalid cluster name')
    state = Path(os.environ.get('XDG_STATE_HOME', Path.home() / '.local/state')) / 'ai-sdlc' / args.cluster
    manifest = None
    if args.project_manifest is not None:
        record, _ = read_record(state)
        manifest = project_install.load(args.project_manifest, args.repository or (record or {}).get('repository'))
    result = diagnose(args.cluster, state, install.tool_cache(), manifest=manifest,
                      model_probe={'credential_file': args.model_credential_file} if args.probe_model_upstream else None)
    print(json.dumps(result, indent=2))
    return 0 if result['healthy'] else 1
