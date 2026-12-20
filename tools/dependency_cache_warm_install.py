#!/usr/bin/env python3
"""Warm the automated dependency cache at install time (issue #1184).

With --dependency-cache-auto the verifier fills and seals a missing base
cache deps-<key> on demand, but the first fill of a target (a strict chain of
checkout and per-module fills, about 19 tasks for a multi-module Maven
project) can outlast the first verification's wait, which then stops with
dependencies-unavailable (live beta, epic #1141). On kind the Ansible role
seeds the cache at install time (ai_sdlc_dependency_cache_seed_from_tekton);
--dependency-cache-warm-seconds does the same after ./install.sh local
completes, on any platform (./install.sh openshift up enables it by default,
install.dependencyCacheWarm):

1. read the manifest's base-branch head anonymously, with a shallow fetch of
   that one commit into a temporary directory, and compute its dependency key
   from the forge archive's key files exactly as
   tools/dependency_cache_install.py key does (revision_key);
2. when the verifier namespace already holds the sealed deps-<key>, report it;
3. otherwise create the same PipelineRun the verifier requests
   (podtransport.DependencyCacheRun: the catalog pipeline
   ai-sdlc-maven-dependency-cache, the manifest's tekton.modules in name order,
   the installation's claim settings), and wait, bounded, until the cache is
   sealed. A run whose task failed is requested again, at most three runs, as
   the verifier does (#1178).

4. then, within the same wait, fill the repository's Tekton CI cache
   (ai-sdlc-ci-maven-cache-<digest>) at the same revision with the reviewed
   maven-dependencies runs (ci_fill, #1192). Generator build_test runs and
   maven-image read that claim offline, not deps-<key>; on kind the Ansible
   role fills or restores it, on OpenShift nothing else did, so every
   build_test of a fresh installation failed with missing managed versions.

A fill that outlasts the wait is not cancelled: it keeps running under its
own one-hour bound and seals the cache for the first verification. The
install reports "warming continues in background" with the run's name and
succeeds, unless --dependency-cache-warm-required asks it to fail. Nothing
here reads a Secret or sends a credential: the fetch is anonymous, and the run
resolves through the repository manager like the verifier's.
"""
import datetime
import json
import os
import re
import secrets
import shutil
import subprocess
import sys
import tempfile
import time

import dependency_cache_install as cache
import tekton_ci_install
import tekton_ci_run

# The verifier's run bound (podtransport.DependencyCacheRunSeconds); a wait
# beyond it would only watch a run Tekton has already stopped.
MIN_SECONDS, MAX_SECONDS = 60, 3600
# ./install.sh openshift up's default wait (install.dependencyCacheWarm).
DEFAULT_SECONDS = 1800
# The Tekton CI cache fill's own wait (--dependency-cache-warm-ci-seconds,
# install.dependencyCacheWarm.ciSeconds): one or two runs per module, one
# after the other (about 12 minutes for two browser modules on the beta). 0
# requests every run without waiting.
MIN_CI_SECONDS, MAX_CI_SECONDS, DEFAULT_CI_SECONDS = 0, 3600, 3600
# The pipelines that write the shared CI cache (tekton_ci_install.PIPELINES).
CI_WRITERS = ('ai-sdlc-maven-dependencies', 'ai-sdlc-maven-dependencies-browser')
PIPELINE = 'ai-sdlc-maven-dependency-cache'
SEALER_ACCOUNT = 'ai-sdlc-ci-cache-sealer'
RUN_SECONDS = 3600
SOURCE_SIZE = '4Gi'
MAX_MODULES = 8
POLL_SECONDS = 10
# verificationflow.cacheFillAttempts and cacheFillBackoff (30 s, then 60 s).
ATTEMPTS = 3
FETCH_SECONDS = 600
RUN_NAME = re.compile(r'deps-cache-[a-f0-9]{32}-[a-f0-9]{6}')
# The Tekton CI cache fill (#1192): the maven-dependencies runs
# tools/tekton_ci_run.py renders, with the delivery controller's refresh
# resolution (deliveryflow.resolutionNoTests).
CI_RESOLUTION = 'no-tests'
CI_RUN_NAME = re.compile(r'maven-dependencies(-browser)?-[a-f0-9]{12}-[a-f0-9]{6}')
# The fill chain identity (#1511): every maven-dependencies run of one CI
# fill carries the same random id, so the readiness worker counts only the
# runs of one fill of the current claim and never combines them with an
# earlier fill's (a claim recreated in between) or another writer's.
CHAIN_ANNOTATION = 'ai-sdlc.io/fill-chain'
CHAIN = re.compile(r'[0-9a-f]{16}')
CI_MANUAL = ('fill the cache with python3 tools/tekton_ci_run.py maven-dependencies --resolution no-tests for each tekton.modules '
             'entry (docs/operations/dependency-cache.md#warm-at-install); until then generator build_test runs find '
             'no dependencies')
# podtransport.cacheRepository: the repository the verifier's runs name.
REPOSITORY = re.compile(r'[A-Za-z0-9][A-Za-z0-9._-]{0,99}/[A-Za-z0-9][A-Za-z0-9._-]{0,99}')
# Every kubectl request is bounded, on the API server and as a process.
REQUEST_TIMEOUT = '30s'
KUBECTL_SECONDS = 60
# The fetch is anonymous whatever the operator's git configuration says: no
# global or system configuration (insteadOf, http.extraHeader, credential
# helpers), no askpass program, no prompt, and https only.
GIT_ENVIRONMENT = {'GIT_TERMINAL_PROMPT': '0', 'GIT_ASKPASS': '/bin/false', 'GIT_CONFIG_GLOBAL': os.devnull,
                   'GIT_CONFIG_NOSYSTEM': '1'}
GIT_DROPPED = ('SSH_ASKPASS', 'GIT_CONFIG', 'GIT_CONFIG_PARAMETERS', 'GIT_CONFIG_COUNT')
GIT_ANONYMOUS = ['-c', 'credential.helper=', '-c', 'core.askPass=', '-c', 'protocol.allow=never',
                 '-c', 'protocol.https.allow=always']


def parse(args, dependency_cache_auto):
    """The validated warm options ({'seconds', 'required'}), or None when the
    install does not warm the cache. Checked before any effect."""
    seconds = getattr(args, 'dependency_cache_warm_seconds', None)
    required = getattr(args, 'dependency_cache_warm_required', None)
    ci_seconds = getattr(args, 'dependency_cache_warm_ci_seconds', None)
    if seconds is None:
        if required:
            raise ValueError('--dependency-cache-warm-required requires --dependency-cache-warm-seconds')
        if ci_seconds is not None:
            raise ValueError('--dependency-cache-warm-ci-seconds requires --dependency-cache-warm-seconds')
        return None
    if not dependency_cache_auto:
        raise ValueError('--dependency-cache-warm-seconds requires --dependency-cache-auto: the warm fill is the run the '
                         'verifier would request')
    if type(seconds) is not int or not MIN_SECONDS <= seconds <= MAX_SECONDS:
        raise ValueError('--dependency-cache-warm-seconds takes %d to %d seconds' % (MIN_SECONDS, MAX_SECONDS))
    if ci_seconds is None:
        ci_seconds = DEFAULT_CI_SECONDS
    if type(ci_seconds) is not int or not MIN_CI_SECONDS <= ci_seconds <= MAX_CI_SECONDS:
        raise ValueError('--dependency-cache-warm-ci-seconds takes %d to %d seconds' % (MIN_CI_SECONDS, MAX_CI_SECONDS))
    return {'seconds': seconds, 'required': bool(required), 'ciSeconds': ci_seconds}


def plan(options, manifest):
    """What local will do after the install, for ./install.sh plan."""
    return {'seconds': options['seconds'], 'required': options['required'],
            'revision': 'the head of ' + str(manifest.get('repository')) + ' ' + str(manifest.get('baseBranch', 'main'))
                        + ' (anonymous shallow fetch)',
            'run': PIPELINE + ' (the run the verifier requests), unless deps-<key> is already sealed',
            'ciCache': 'then ai-sdlc-maven-dependencies (no-tests) per tekton.modules entry at the same revision into '
                       'the repository\'s Tekton CI cache, which generator build_test runs read, unless an earlier '
                       'run of the revision into that claim succeeded; waits up to %d s, then requests the remaining '
                       'runs without waiting (rerun the install when the report is not filled)'
                       % options.get('ciSeconds', DEFAULT_CI_SECONDS),
            'onTimeout': 'fail the install' if options['required'] else
                         'report the run name; warming continues in background'}


def modules(manifest):
    """The manifest's tekton.modules in name order, as the verifier and the
    chart's admission policy order them."""
    entries = ((manifest.get('tekton') or {}).get('modules') or {})
    if not isinstance(entries, dict) or not 1 <= len(entries) <= MAX_MODULES:
        raise ValueError('the manifest needs 1 to %d tekton.modules' % MAX_MODULES)
    return [dict(name=name, services=list(entries[name].get('services') or []),
                 mavenArgs=list(entries[name].get('mavenArgs') or []), browser=entries[name].get('browser') is True)
            for name in sorted(entries)]


def fill_run(key, repository, revision, module_list, settings, name, platform='kind', workspace_class=''):
    """podtransport.DependencyCacheRun in Python: the PipelineRun the
    verifier creates for the same request, so the same admission rules and
    the sealer's claim policy admit it (testdata/dependency-cache-run.json
    holds both renderings)."""
    if not cache.KEY.fullmatch(key) or not cache.REVISION.fullmatch(revision) or not RUN_NAME.fullmatch(name) \
            or name[len('deps-cache-'):len('deps-cache-') + 32] != key[:32]:
        raise ValueError('Invalid dependency cache fill request')
    security = {k: v for k, v in tekton_ci_run.POD_SECURITY.items()
                if platform != 'openshift' or k not in tekton_ci_run.FIXED_IDENTITY}
    params = [{'name': 'cache-key', 'value': key}, {'name': 'repository', 'value': repository},
              {'name': 'revision', 'value': revision}, {'name': 'claim-size', 'value': settings['storageSize']},
              {'name': 'storage-class', 'value': settings.get('storageClass') or ''},
              {'name': 'access-mode', 'value': settings['accessMode']}]
    for slot, module in enumerate(module_list, 1):
        params += [{'name': 'module-%d' % slot, 'value': module['name']},
                   {'name': 'services-%d' % slot, 'value': ','.join(module['services'])},
                   {'name': 'maven-args-%d' % slot, 'value': list(module['mavenArgs'])},
                   {'name': 'browser-%d' % slot, 'value': 'true' if module['browser'] else 'false'}]
    source = {'accessModes': ['ReadWriteOnce'], 'resources': {'requests': {'storage': SOURCE_SIZE}}}
    if workspace_class:
        source['storageClassName'] = workspace_class
    sealer = lambda task: {'pipelineTaskName': task, 'serviceAccountName': SEALER_ACCOUNT,
                           'podTemplate': {'automountServiceAccountToken': True}}
    return {'apiVersion': 'tekton.dev/v1', 'kind': 'PipelineRun',
            'metadata': {'name': name, 'namespace': cache.CI_NAMESPACE},
            'spec': {'pipelineRef': {'name': PIPELINE}, 'params': params, 'timeouts': {'pipeline': '1h0m0s'},
                     'taskRunTemplate': {'serviceAccountName': tekton_ci_run.SERVICE_ACCOUNT,
                                         'podTemplate': {'automountServiceAccountToken': False,
                                                         'securityContext': security}},
                     'taskRunSpecs': [sealer('prepare'), sealer('seal')],
                     'workspaces': [{'name': 'source', 'volumeClaimTemplate': {'spec': source}},
                                    {'name': 'maven-cache', 'persistentVolumeClaim': {'claimName': cache.claim_name(key)}}]}}


def git_environment(base=None):
    """The process environment for git: the caller's, without anything that
    could add a credential or rewrite the URL (GIT_ENVIRONMENT)."""
    environment = {k: v for k, v in (os.environ if base is None else base).items()
                   if k not in GIT_DROPPED and not k.startswith('GIT_CONFIG_KEY_') and not k.startswith('GIT_CONFIG_VALUE_')}
    environment.update(GIT_ENVIRONMENT)
    return environment


def base_key(git, manifest, directory, seconds=FETCH_SECONDS):
    """(revision, key): the base-branch head of the manifest's repository,
    fetched anonymously (one commit, no credential, no prompt) into
    directory, and its dependency key (dependency_cache_install.revision_key,
    from the archive's key files as the runtime reads them)."""
    repository = str(manifest.get('repository', ''))
    branch = str(manifest.get('baseBranch', 'main'))
    if not REPOSITORY.fullmatch(repository) or not re.fullmatch(r'[A-Za-z0-9._/-]{1,100}', branch):
        raise ValueError('the manifest names no valid repository and base branch')
    environment = git_environment()
    git(['git', 'init', '--quiet', '--bare', directory], capture_output=True, check=True, env=environment, timeout=60)
    git(['git', '-C', directory, *GIT_ANONYMOUS, 'fetch', '--quiet', '--depth', '1', '--no-tags', '--',
         'https://github.com/' + repository + '.git', 'refs/heads/' + branch],
        capture_output=True, check=True, env=environment, timeout=max(1, min(FETCH_SECONDS, seconds)))
    revision = git(['git', '-C', directory, 'rev-parse', '--verify', 'FETCH_HEAD^{commit}'],
                   capture_output=True, check=True, env=environment, timeout=60).stdout
    revision = (revision.decode() if isinstance(revision, bytes) else revision).strip()
    if not cache.REVISION.fullmatch(revision):
        raise ValueError('cannot read the base revision')
    return revision, cache.revision_key(git, manifest, directory, revision)


class Cluster:
    """The few kubectl reads and the one create the warm fill needs."""

    def __init__(self, run, kubectl):
        self.run, self.kubectl = run, list(kubectl) + ['--request-timeout', REQUEST_TIMEOUT]

    def get(self, resource, name, namespace):
        """One object, or with name None the items of the namespace's list."""
        result = self.run(self.kubectl + ['get', resource] + ([name] if name else []) + ['-n', namespace,
                          '--ignore-not-found', '-o', 'json'], capture_output=True, check=False, timeout=KUBECTL_SECONDS)
        if result.returncode != 0:
            raise ValueError('cannot read %s %s/%s' % (resource, namespace, name or ''))
        document = json.loads(result.stdout) if (result.stdout or '').strip() else None
        return document if name else (document or {}).get('items', [])

    def list(self, resource, namespace, selector):
        """The items of the namespace's list that match a label selector."""
        result = self.run(self.kubectl + ['get', resource, '-n', namespace, '-l', selector, '-o', 'json'],
                          capture_output=True, check=False, timeout=KUBECTL_SECONDS)
        if result.returncode != 0:
            raise ValueError('cannot list %s in %s' % (resource, namespace))
        return (json.loads(result.stdout) if (result.stdout or '').strip() else {}).get('items', [])

    def create(self, item):
        result = self.run(self.kubectl + ['create', '-f', '-'], input=json.dumps(item), capture_output=True, check=False,
                          timeout=KUBECTL_SECONDS)
        if result.returncode != 0:
            detail = (result.stderr or '').strip().splitlines()
            raise ValueError('the fill run was refused: ' + (detail[-1] if detail else 'kubectl exit %d' % result.returncode))


def sealed(cluster, key):
    """podtransport.checkSealedClaim: the verifier namespace holds deps-<key>
    bound, sealed, annotated with the key and not being deleted."""
    claim = cluster.get('pvc', cache.claim_name(key), cache.VERIFIER_NAMESPACE) or {}
    meta = claim.get('metadata') or {}
    return bool(claim and not meta.get('deletionTimestamp') and (claim.get('status') or {}).get('phase') == 'Bound'
                and (claim.get('spec') or {}).get('volumeName')
                and (meta.get('annotations') or {}).get(cache.KEY_ANNOTATION) == key
                and (meta.get('labels') or {}).get(cache.STATE_LABEL) == 'sealed')


def run_state(cluster, name):
    """('pending'|'succeeded'|'failed', reason) as podtransport reads it: a run
    that no longer exists is failed."""
    return run_outcome(cluster, name)[:2]


def run_outcome(cluster, name):
    """run_state plus the run's duration in whole seconds (status startTime
    to completionTime), or None when Tekton has not recorded both."""
    current = cluster.get('pipelinerun.tekton.dev', name, cache.CI_NAMESPACE)
    if current is None:
        return 'failed', '', None
    status = current.get('status') or {}
    for condition in status.get('conditions') or []:
        if condition.get('type') == 'Succeeded':
            if condition.get('status') == 'True':
                return 'succeeded', condition.get('reason', ''), run_seconds(status)
            if condition.get('status') == 'False':
                return 'failed', condition.get('reason', ''), None
    return 'pending', '', None


def run_seconds(status):
    """Whole seconds from status.startTime to status.completionTime (RFC 3339
    UTC, as Tekton writes them), or None."""
    try:
        start, end = (datetime.datetime.strptime(status[k], '%Y-%m-%dT%H:%M:%SZ') for k in ('startTime', 'completionTime'))
    except (KeyError, TypeError, ValueError):
        return None
    seconds = int((end - start).total_seconds())
    return seconds if 0 <= seconds <= 86400 else None


# installation.json hint next to the measured CI fill runs (#1194). Advisory
# only: nothing changes --generation-tool-seconds automatically.
CI_SECONDS_HINT = ('seconds each maven-dependencies run took (verify -DskipTests plus go-offline, with a cold cache); '
                   'a generator build_test also runs the tests and their services, so a --generation-tool-seconds '
                   'well above the longest is needed (docs/operations/candidate-runtime.md#generator-tools)')


def other_fill_running(cluster, key, own):
    """Whether another run of the key, which the yielded run deferred to, is
    still unfinished."""
    prefix = 'deps-cache-' + key[:32] + '-'
    for item in cluster.get('pipelinerun.tekton.dev', None, cache.CI_NAMESPACE):
        name = (item.get('metadata') or {}).get('name', '')
        if name.startswith(prefix) and name not in own and not any(
                c.get('type') == 'Succeeded' and c.get('status') in ('True', 'False')
                for c in (item.get('status') or {}).get('conditions') or []):
            return True
    return False


def request(cluster, key, manifest, revision, settings, platform, workspace_class):
    name = 'deps-cache-' + key[:32] + '-' + secrets.token_hex(3)
    cluster.create(fill_run(key, manifest['repository'], revision, modules(manifest), settings, name, platform,
                            workspace_class))
    return name


def warm(run, kubectl, manifest, settings, options, platform='kind', workspace_class='', git=subprocess.run,
         sleep=time.sleep, clock=time.monotonic):
    """Request the first fill of the base cache and wait for its seal, then
    fill the repository's Tekton CI cache at the same revision (ci_fill),
    within options['seconds'] and then options['ciSeconds']. Returns the report; never raises for a slow or
    failed fill (the caller applies options['required'], to the seal only)."""
    # The fetch counts within the wait.
    deadline = clock() + options['seconds']
    report = seal(run, kubectl, manifest, settings, options, deadline, platform, workspace_class, git, sleep, clock)
    if 'revision' in report:
        # Its own wait: the seal alone can use most of options['seconds'].
        report['ciCache'] = ci_fill(Cluster(run, kubectl), manifest, report['revision'],
                                    clock() + options.get('ciSeconds', DEFAULT_CI_SECONDS), platform, workspace_class,
                                    sleep, clock)
    return report


def seal(run, kubectl, manifest, settings, options, deadline, platform, workspace_class, git, sleep, clock):
    """The verifier cache half of warm: deps-<key> sealed in the verifier
    namespace."""
    report = {'seconds': options['seconds']}
    directory = tempfile.mkdtemp(prefix='ai-sdlc-warm-')
    try:
        try:
            revision, key = base_key(git, manifest, directory, options['seconds'])
        except (ValueError, OSError, subprocess.SubprocessError) as error:
            return dict(report, state='skipped', reason='cannot compute the base dependency key: '
                        + (str(error) if isinstance(error, ValueError) else 'git failed (' + type(error).__name__ + ')'))
    finally:
        shutil.rmtree(directory, ignore_errors=True)
    report.update(revision=revision, claim=cache.VERIFIER_NAMESPACE + '/' + cache.claim_name(key))
    cluster = Cluster(run, kubectl)
    runs = []
    try:
        if sealed(cluster, key):
            return dict(report, state='sealed', note='already sealed; nothing requested')
        runs.append(request(cluster, key, manifest, revision, settings, platform, workspace_class))
        while True:
            if sealed(cluster, key):
                return dict(report, state='sealed', runs=runs)
            state, reason = run_state(cluster, runs[-1])
            if state == 'failed':
                pause = 30 << (len(runs) - 1)
                if reason != 'Failed' or len(runs) >= ATTEMPTS or clock() + pause >= deadline:
                    return dict(report, state='failed', runs=runs, reason=reason or 'the run no longer exists',
                                note='the first verification requests a new fill')
                sleep(pause)
                if sealed(cluster, key):
                    return dict(report, state='sealed', runs=runs)
                runs.append(request(cluster, key, manifest, revision, settings, platform, workspace_class))
                continue
            if state == 'succeeded':
                # It yielded to an older run of the key, which holds the work
                # claim and alone can seal it. Wait while that run is
                # unfinished; when it ended without sealing, nothing will.
                if sealed(cluster, key):
                    return dict(report, state='sealed', runs=runs)
                if not other_fill_running(cluster, key, runs):
                    return dict(report, state='failed', runs=runs, reason='the run yielded to an older fill of the key, '
                                'which ended without sealing', note='the first verification requests a new fill')
                if clock() >= deadline:
                    return dict(report, state='unknown', runs=runs,
                                note='the run yielded to an older fill of the key that is still running; it may seal '
                                     'the cache, otherwise the first verification requests a new fill')
            elif clock() >= deadline:
                return dict(report, state='warming', runs=runs,
                            note='warming continues in background: PipelineRun ' + cache.CI_NAMESPACE + '/' + runs[-1]
                                 + ' seals the cache when it finishes (bounded to %d s)' % RUN_SECONDS)
            sleep(POLL_SECONDS)
    except (ValueError, OSError, subprocess.SubprocessError) as error:
        # Never raised: the installation is recorded whatever happens here.
        return dict(report, state='failed', reason=str(error) if isinstance(error, ValueError)
                    else 'kubectl failed (' + type(error).__name__ + ')', **({'runs': runs} if runs else {}))


def ci_runs(manifest, revision, platform='kind', workspace_class='', chain=''):
    """The runs that fill the repository's Tekton CI cache at revision: for
    each tekton.modules entry in name order, the maven-dependencies run
    tools/tekton_ci_run.py renders (no-tests, the shared cache in its nested
    layout, no mirror URL so the installed Task's repository-manager settings
    apply), then its -browser variant for a browser module (render_runs'
    order). Each is named from the revision so a rerun finds it, and carries
    chain, when set, as its fill chain identity (CHAIN_ANNOTATION)."""
    if chain and not CHAIN.fullmatch(chain):
        raise ValueError('Invalid CI cache fill chain')
    runs = []
    for module in modules(manifest):
        for browser in (False, True) if module['browser'] else (False,):
            item = tekton_ci_run.for_platform(tekton_ci_run.maven_dependencies(
                manifest['repository'], revision, module['name'], module['services'], module['mavenArgs'],
                browser=browser, resolution=CI_RESOLUTION), platform)
            meta = item['metadata']
            meta['name'] = meta.pop('generateName') + revision[:12] + '-' + secrets.token_hex(3)
            if not CI_RUN_NAME.fullmatch(meta['name']):
                raise ValueError('Invalid CI cache fill run name')
            if workspace_class:
                item['spec']['workspaces'][0]['volumeClaimTemplate']['spec']['storageClassName'] = workspace_class
            if chain:
                meta['annotations'][CHAIN_ANNOTATION] = chain
            runs.append(item)
    return runs


def claim_of(run):
    """The claim bound as a PipelineRun's maven-cache workspace, or ''."""
    for workspace in ((run.get('spec') or {}).get('workspaces') or []):
        if workspace.get('name') == 'maven-cache':
            return (workspace.get('persistentVolumeClaim') or {}).get('claimName', '')
    return ''


def finished(run):
    """'succeeded', 'failed' or 'pending' from a PipelineRun's status."""
    for condition in (run.get('status') or {}).get('conditions') or []:
        if condition.get('type') == 'Succeeded' and condition.get('status') in ('True', 'False'):
            return 'succeeded' if condition['status'] == 'True' else 'failed'
    return 'pending'


def ci_previous(cluster, item, claim, since):
    """(name, state, chain) of an earlier run of the same pipeline, repository,
    revision and module into the same CI claim (a rerun of the install),
    preferring one that succeeded, then one still pending; None when there is
    none to reuse. A run into another claim (the verifier's deps-<key> work
    claim) or one that succeeded before the claim existed (a claim deleted
    and recreated since) filled nothing this claim holds."""
    labels, annotations = item['metadata']['labels'], item['metadata']['annotations']
    selector = ','.join(k + '=' + labels[k] for k in ('ai-sdlc.io/pipeline', 'ai-sdlc.io/repository',
                                                        'ai-sdlc.io/revision', 'ai-sdlc.io/target'))
    found, chains = {}, {}
    for previous in cluster.list('pipelinerun.tekton.dev', cache.CI_NAMESPACE, selector):
        meta = previous.get('metadata') or {}
        theirs = meta.get('annotations') or {}
        if meta.get('deletionTimestamp') or claim_of(previous) != claim or \
                (previous.get('spec') or {}).get('pipelineRef', {}).get('name') != item['spec']['pipelineRef']['name'] or \
                any(theirs.get(k) != annotations[k] for k in ('ai-sdlc.io/repository', 'ai-sdlc.io/target')):
            continue
        state = finished(previous)
        if state == 'succeeded' and since and (meta.get('creationTimestamp') or '') < since:
            continue
        if state in ('succeeded', 'pending') and not found.get(state):
            found[state] = meta.get('name', '')
            chain = theirs.get(CHAIN_ANNOTATION, '')
            chains[state] = chain if CHAIN.fullmatch(chain or '') else ''
    for state in ('succeeded', 'pending'):
        if found.get(state):
            return found[state], state, chains[state]
    return None


def chain_for(previous):
    """The fill chain identity of this fill: the chain of the runs it reuses
    when they all carry the same one (a rerun continues that fill; ci_previous
    reuses only runs into the current claim), otherwise a new one. A fill that
    reuses runs of no chain or of several chains gets a new identity, so the
    readiness worker never reads it as one fill."""
    chains = {p[2] for p in previous if p}
    if len(chains) == 1:
        (chain,) = chains
        if chain:
            return chain
    return secrets.token_hex(8)


def other_writers(cluster, claim, own):
    """Unfinished maven-dependencies runs bound to the CI claim that this fill
    did not create or adopt (an operator's tekton_ci_run.py fill, the delivery
    controller's refresh)."""
    return sorted((run.get('metadata') or {}).get('name', '')
                  for run in cluster.get('pipelinerun.tekton.dev', None, cache.CI_NAMESPACE)
                  if (run.get('spec') or {}).get('pipelineRef', {}).get('name') in CI_WRITERS
                  and claim_of(run) == claim and (run.get('metadata') or {}).get('name') not in own
                  and not (run.get('metadata') or {}).get('deletionTimestamp') and finished(run) == 'pending')


def ci_fill(cluster, manifest, revision, deadline, platform='kind', workspace_class='', sleep=time.sleep,
            clock=time.monotonic):
    """Fill the repository's Tekton CI cache (tekton_ci_install.cache_claim)
    at the base revision, one run after the other, waiting until deadline
    (#1192).

    Generator build_test runs (tektontasks.Request.PipelineRun) and
    maven-image read that claim offline; the verifier's sealed deps-<key>
    lives in another namespace and serves only verification. On kind the
    Ansible role fills or restores the CI cache; nothing else does at install
    time, so without this every build_test of a fresh installation fails
    with missing managed versions.

    Before each run it waits for other unfinished writers of the claim, so
    two Maven processes never write it at once. Once the wait ends it stops
    waiting and requests every remaining run at once: the CI namespace's
    one-pod fetch quota runs their pods one at a time, and nothing is
    cancelled. Never raises."""
    claim = tekton_ci_install.cache_claim(str(manifest.get('repository', '')).lower())
    report = {'claim': cache.CI_NAMESPACE + '/' + claim}
    runs, reused, failed, pending = [], [], [], []
    durations = {}
    waiting = True
    try:
        current = cluster.get('pvc', claim, cache.CI_NAMESPACE)
        if not current:
            return dict(report, state='skipped', reason='the installation has no Tekton CI cache claim')
        since = (current.get('metadata') or {}).get('creationTimestamp') or ''
        items = ci_runs(manifest, revision, platform, workspace_class)
        # Every earlier run is looked up once, before the first request: the
        # chain identity depends on what this fill reuses.
        previous_runs = [ci_previous(cluster, item, claim, since) for item in items]
        chain = chain_for(previous_runs)
        for item, previous in zip(items, previous_runs):
            item['metadata']['annotations'][CHAIN_ANNOTATION] = chain
            if previous and previous[1] == 'succeeded':
                reused.append(previous[0])
                continue
            if previous:
                name = previous[0]
            else:
                while waiting and other_writers(cluster, claim, runs):
                    if clock() >= deadline:
                        waiting = False
                    else:
                        sleep(POLL_SECONDS)
                name = item['metadata']['name']
                cluster.create(item)
            runs.append(name)
            while waiting:
                state, reason, seconds = run_outcome(cluster, name)
                if state == 'succeeded':
                    if seconds is not None:
                        durations[name] = seconds
                    break
                if state == 'failed':
                    failed.append(name + (' (' + reason + ')' if reason else ''))
                    break
                if clock() >= deadline:
                    waiting = False
                    break
                sleep(POLL_SECONDS)
            if not waiting:
                pending.append(name)
    except (ValueError, OSError, subprocess.SubprocessError) as error:
        return dict(report, state='failed', reason=str(error) if isinstance(error, ValueError)
                    else 'kubectl failed (' + type(error).__name__ + ')',
                    **{k: v for k, v in (('runs', runs), ('pending', pending)) if v}, note=CI_MANUAL)
    extra = {k: v for k, v in (('runs', runs), ('reused', reused), ('pending', pending)) if v}
    if durations:
        extra.update(runSeconds=durations, runSecondsHint=CI_SECONDS_HINT)
    if failed:
        return dict(report, state='failed', failed=failed, note=CI_MANUAL, **extra)
    if pending:
        return dict(report, state='pending', note='the wait ended; PipelineRuns ' + ', '.join(
            cache.CI_NAMESPACE + '/' + name for name in pending) + ' keep running one pod at a time; rerun the '
            'install to confirm the fill (it reuses them), or ' + CI_MANUAL, **extra)
    return dict(report, state='filled', **extra)


def after_install(run, kubectl, manifest, auto_values, options, platform='kind', storage_class=None, out=None, **kwargs):
    """./install.sh local's last step with --dependency-cache-warm-seconds:
    the warm fill with the installation's claim settings (the chart's
    dependencyCacheAuto values; an empty class falls back to
    --storage-class, as the chart's storageClass helper does) and one line
    on stderr. Returns the report for installation.json."""
    settings = dict(auto_values, storageClass=auto_values.get('storageClass') or storage_class or '')
    report = warm(run, kubectl, manifest, settings, options, platform='openshift' if platform == 'openshift' else 'kind',
                  workspace_class=storage_class or '', **kwargs)
    detail = report.get('note') or report.get('reason')
    print('Dependency cache warm: ' + report['state'] + (' (' + detail + ')' if detail else ''),
          file=out or sys.stderr)
    if 'ciCache' in report:
        ci = report['ciCache']
        detail = ci.get('note') or ci.get('reason')
        print('Tekton CI cache fill: ' + ci['state'] + (' (' + detail + ')' if detail else ''), file=out or sys.stderr)
    return report


def require(options, report):
    """--dependency-cache-warm-required: refuse an unsealed cache (after the
    installation is recorded)."""
    if options['required'] and report['state'] != 'sealed':
        raise ValueError('The dependency cache warm fill did not seal the cache within %d s (%s%s); '
                         '--dependency-cache-warm-required' % (options['seconds'], report['state'],
                                                              ': ' + report['note'] if report.get('note') else ''))
