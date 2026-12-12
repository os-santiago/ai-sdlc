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

A fill that outlasts the wait is not cancelled: it keeps running under its
own one-hour bound and seals the cache for the first verification. The
install reports "warming continues in background" with the run's name and
succeeds, unless --dependency-cache-warm-required asks it to fail. Nothing
here reads a Secret or sends a credential: the fetch is anonymous, and the run
resolves through the repository manager like the verifier's.
"""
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
import tekton_ci_run

# The verifier's run bound (podtransport.DependencyCacheRunSeconds); a wait
# beyond it would only watch a run Tekton has already stopped.
MIN_SECONDS, MAX_SECONDS = 60, 3600
# ./install.sh openshift up's default wait (install.dependencyCacheWarm).
DEFAULT_SECONDS = 1800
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
    if seconds is None:
        if required:
            raise ValueError('--dependency-cache-warm-required requires --dependency-cache-warm-seconds')
        return None
    if not dependency_cache_auto:
        raise ValueError('--dependency-cache-warm-seconds requires --dependency-cache-auto: the warm fill is the run the '
                         'verifier would request')
    if type(seconds) is not int or not MIN_SECONDS <= seconds <= MAX_SECONDS:
        raise ValueError('--dependency-cache-warm-seconds takes %d to %d seconds' % (MIN_SECONDS, MAX_SECONDS))
    return {'seconds': seconds, 'required': bool(required)}


def plan(options, manifest):
    """What local will do after the install, for ./install.sh plan."""
    return {'seconds': options['seconds'], 'required': options['required'],
            'revision': 'the head of ' + str(manifest.get('repository')) + ' ' + str(manifest.get('baseBranch', 'main'))
                        + ' (anonymous shallow fetch)',
            'run': PIPELINE + ' (the run the verifier requests), unless deps-<key> is already sealed',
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
    current = cluster.get('pipelinerun.tekton.dev', name, cache.CI_NAMESPACE)
    if current is None:
        return 'failed', ''
    for condition in (current.get('status') or {}).get('conditions') or []:
        if condition.get('type') == 'Succeeded':
            if condition.get('status') == 'True':
                return 'succeeded', condition.get('reason', '')
            if condition.get('status') == 'False':
                return 'failed', condition.get('reason', '')
    return 'pending', ''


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
    """Request the first fill of the base cache and wait for its seal, at most
    options['seconds']. Returns the report; never raises for a slow or failed
    fill (the caller applies options['required'])."""
    report = {'seconds': options['seconds']}
    # The fetch counts within the wait.
    deadline = clock() + options['seconds']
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
    return report


def require(options, report):
    """--dependency-cache-warm-required: refuse an unsealed cache (after the
    installation is recorded)."""
    if options['required'] and report['state'] != 'sealed':
        raise ValueError('The dependency cache warm fill did not seal the cache within %d s (%s%s); '
                         '--dependency-cache-warm-required' % (options['seconds'], report['state'],
                                                              ': ' + report['note'] if report.get('note') else ''))
