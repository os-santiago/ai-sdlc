"""Stubbed kubectl, helm, podman and gh for the repository rotation tests
(tools/test_install_repository_rotate.py).

One script, linked under each tool's name. Every call is served from one
JSON document (ROTATION_FAKE_STATE): the cluster's ConfigMaps, Secrets,
Deployments and release values, the database's quiescence and connection
rows, and the forge's account and rulesets. Each call's argv (never its
stdin, which may carry a connection) is appended to the document's log, so a
test can check that no Secret value ever reaches an argument.
"""
import base64
import copy
import fcntl
import hashlib
import json
import os
import re
import sys
import time
from pathlib import Path

STATE = Path(os.environ['ROTATION_FAKE_STATE'])
NAMESPACE = 'ai-sdlc-runtime'
CLASSES = ('outbox', 'authorizedOutbox', 'executions', 'verifications', 'reviews', 'publications', 'merges',
           'deliveryRuns', 'deliveryRequests', 'terminalRequests', 'strandingIntents', 'retiredBranchDeletions',
           'uncertainEffects', 'externalReviewRounds', 'externalReviewReplies', 'feedbackIntents',
           'verificationHandoffs', 'pendingHandoffs', 'pendingRepairs', 'releaseHandoffs', 'cleanups', 'awaitingMerge')


def strip(args, flags):
    result, skip = [], False
    for arg in args:
        if skip:
            skip = False
        elif arg in flags:
            skip = True
        else:
            result.append(arg)
    return result


# The namespaced stores of other namespaces are keyed by the singular kind
# (state['namespaces'][ns][kind][name]); a request may name the plural and
# its API group (cronjobs.batch, #1757 S8b).
SINGULAR = {'cronjobs': 'cronjob', 'configmaps': 'configmap', 'tasks': 'task', 'pipelines': 'pipeline',
            'networkpolicies': 'networkpolicy', 'serviceaccounts': 'serviceaccount', 'roles': 'role',
            'rolebindings': 'rolebinding'}


def store_kind(word):
    word = word.split('.')[0]
    return SINGULAR.get(word, word)


def kubectl(state, args):
    args = strip(args, {'--kubeconfig', '--context', '--request-timeout'})
    if args[:2] == ['get', 'namespace'] and 'kube-system' in args:
        return state['uid']
    if args[:2] == ['get', 'namespace']:
        resource = state.get('namespaceObjects', {}).get(args[2])
        return json.dumps(resource) if resource is not None else ''
    if args[:2] == ['delete', '--raw']:
        # A UID-preconditioned delete (#1757 S8b): /api(s)/.../namespaces/NS/PLURAL/NAME or /api/v1/namespaces/NAME.
        path = args[2]
        body = json.loads(sys.stdin.read())
        wanted = (body.get('preconditions') or {}).get('uid')  # the real API deletes without one
        parts = path.strip('/').split('/')
        if parts[-2] == 'namespaces':
            found = state.get('namespaceObjects', {}).get(parts[-1])
            container, key = state.get('namespaceObjects', {}), parts[-1]
        else:
            namespace, plural, name = parts[-3], parts[-2], parts[-1]
            container = state.get('namespaces', {}).get(namespace, {}).get(store_kind(plural), {})
            found, key = container.get(name), name
        state.setdefault('deletes', []).append(path)
        if found is None:
            sys.stderr.write('Error from server (NotFound): not found\n')
            raise SystemExit(1)
        if wanted is not None and found['metadata'].get('uid') != wanted:
            sys.stderr.write('Error from server (Conflict): Precondition failed: UID in precondition\n')
            raise SystemExit(1)
        del container[key]
        if parts[-2] == 'namespaces':
            # Kubernetes cascades a Namespace's deletion to everything in it,
            # labelled, journaled or not.
            state.get('namespaces', {}).pop(key, None)
        return ''
    if args[0] == 'get' and '-l' in args:
        namespace = args[args.index('-n') + 1]
        key, value = args[args.index('-l') + 1].split('=', 1)
        words = [a for a in strip(args, {'-n', '-o', '-l'}) if a != '--ignore-not-found']
        items = [item for item in state.get('namespaces', {}).get(namespace, {}).get(store_kind(words[1]), {}).values()
                 if (item['metadata'].get('labels') or {}).get(key) == value]
        return json.dumps({'items': items})
    if args[0] == 'get':
        namespace = args[args.index('-n') + 1] if '-n' in args else NAMESPACE
        words = [a for a in strip(args, {'-n', '-o'}) if a != '--ignore-not-found']
        if len(words) == 2:
            # A list (repository disconnect's scale-down wait, #1757 S6).
            store = {'deployments': 'deployments', 'pods': 'pods'}[words[1]]
            return json.dumps({'items': list(state[store].values())})
        kind, name = words[1], words[2]
        if namespace != NAMESPACE:
            resource = state.get('namespaces', {}).get(namespace, {}).get(store_kind(kind), {}).get(name)
            return json.dumps(resource) if resource is not None else ''
        store = {'configmap': 'configmaps', 'secret': 'secrets', 'deployment': 'deployments', 'pod': 'pods'}[kind]
        resource = state[store].get(name)
        return json.dumps(resource) if resource is not None else ''
    if args[:2] == ['replace', '-f']:
        resource = json.loads(sys.stdin.read())
        current = state['secrets'].get(resource['metadata']['name'])
        if current is None or current['metadata']['resourceVersion'] != resource['metadata']['resourceVersion']:
            sys.stderr.write('Error from server (Conflict): the object has been modified\n')
            raise SystemExit(1)
        data = {key: base64.b64encode(value.encode()).decode() for key, value in resource.pop('stringData').items()}
        resource['data'] = data
        resource['metadata']['resourceVersion'] = str(int(current['metadata']['resourceVersion']) + 1)
        state['secrets'][resource['metadata']['name']] = resource
        return ''
    if args[0] == 'annotate':
        overwrite = '--overwrite' in args
        expected = next((a.split('=', 1)[1] for a in args if a.startswith('--resource-version=')), None)
        words = [a for a in args[1:] if a != '--overwrite' and not a.startswith('--resource-version=')]
        words = strip(words, {'-n'})
        kind, name, pairs = words[0], words[1], words[2:]
        resource = state['configmaps'][name]
        current = resource['metadata'].get('resourceVersion', '1')
        if expected is not None:
            # kubectl annotate --resource-version (#1757 S7c): a precondition
            # on the object's version, and without --overwrite an existing
            # key with another value is refused (create-only).
            if expected != current:
                sys.stderr.write('Error from server (Conflict): the object has been modified\n')
                raise SystemExit(1)
            annotations = resource['metadata'].get('annotations', {})
            for pair in pairs:
                if '=' in pair and not overwrite:
                    key, value = pair.split('=', 1)
                    if key in annotations and annotations[key] != value:
                        sys.stderr.write("error: --overwrite is false but found the following declared annotation(s): '"
                                         + key + "' already has a value\n")
                        raise SystemExit(1)
        resource['metadata']['resourceVersion'] = str(int(current) + 1)
        for pair in pairs:
            if '=' not in pair and pair.endswith('-'):
                # kubectl annotate KEY-: the annotation is removed.
                resource['metadata'].setdefault('annotations', {}).pop(pair[:-1], None)
                continue
            key, value = pair.split('=', 1)
            resource['metadata'].setdefault('annotations', {})[key] = value
        return ''
    if args[0] == 'port-forward':
        print('Forwarding from 127.0.0.1:15432 -> 5432', flush=True)
        time.sleep(30)
        return ''
    raise SystemExit('unexpected kubectl call: ' + ' '.join(args))


def helm(state, args):
    args = strip(args, {'--kubeconfig', '--kube-context'})
    if args[:3] == ['get', 'values', 'ai-sdlc'] and '--revision' in args:
        wanted = int(args[args.index('--revision') + 1])
        history = revisions(state)
        if not 1 <= wanted <= len(history) or wanted in state.get('prunedRevisions', []):
            sys.stderr.write('Error: release: not found\n')
            raise SystemExit(1)
        return json.dumps(history[wanted - 1]['values'])
    if args[:3] == ['get', 'values', 'ai-sdlc']:
        return json.dumps(state['release'])
    if args[:2] == ['history', 'ai-sdlc']:
        history = revisions(state)
        return json.dumps([{'revision': number, 'status': 'deployed' if number == len(history) else 'superseded'}
                           for number in range(1, len(history) + 1) if number not in state.get('prunedRevisions', [])])
    if args[:3] == ['get', 'manifest', 'ai-sdlc']:
        history = revisions(state)
        wanted = int(args[args.index('--revision') + 1]) if '--revision' in args else len(history)
        return render(history[wanted - 1]['values'], history[wanted - 1]['chart'], wanted)
    if args[:2] == ['template', 'ai-sdlc']:
        values = json.loads(Path(args[args.index('-f') + 1]).read_text())
        return render(values, state.get('checkoutChart', 'chart-1'), 1)
    if args[:2] == ['upgrade', 'ai-sdlc']:
        values = json.loads(Path(args[args.index('-f') + 1]).read_text())
        revisions(state)
        state['revisions'].append({'values': values, 'chart': state.get('checkoutChart', 'chart-1')})
        state['release'] = values
        if values.get('authority', {}).get('policyJSON'):
            # The chart installs the release's authority policy.
            state['configmaps']['ai-sdlc-authority']['data']['policy.json'] = values['authority']['policyJSON']
        if values.get('intake', {}).get('configJSON'):
            # And its intake configuration and project manifest ConfigMaps
            # (a connect's rollback re-applies the snapshot's, #1757 S7c).
            state['configmaps']['ai-sdlc-intake']['data']['config.json'] = values['intake']['configJSON']
        project = values.get('project', {}).get('manifestJSON')
        if project:
            name = 'ai-sdlc-project-' + hashlib.sha256(project.encode()).hexdigest()[:12]
            state['configmaps'].setdefault(name, {'metadata': {'name': name}, 'data': {'manifest.json': project}})
        if values.get('runtime', {}).get('unbound'):
            unbind(state)
            return ''
        bind(state)
        intake = state['deployments']['ai-sdlc-intake']
        replicas = 0 if values.get('runtime', {}).get('intakePaused') else 1
        intake['spec']['replicas'] = replicas
        intake['status'].update(updatedReplicas=replicas, availableReplicas=replicas)
        return ''
    raise SystemExit('unexpected helm call: ' + ' '.join(args))


def bind(state):
    """A bound release (#1757 S6 rollback): a Deployment an unbound release
    left at zero runs again (intake follows intakePaused below), unless it
    is named in keptAtZero (it stays at zero), or in stuckRollout, whose
    status lags its new generation."""
    kept = state.get('keptDeployments', ['ai-sdlc-flow-console'])
    for name, deployment in state['deployments'].items():
        if (name in kept or name == 'ai-sdlc-intake' or deployment['spec'].get('replicas', 1) != 0
                or name in state.get('keptAtZero', [])):
            continue
        deployment['metadata']['generation'] = deployment['metadata'].get('generation', 1) + 1
        deployment['spec']['replicas'] = 1
        if name in state.get('stuckRollout', []):
            continue
        deployment['status'].update(observedGeneration=deployment['metadata']['generation'], updatedReplicas=1,
                                    availableReplicas=1, replicas=1)


def unbind(state):
    """runtime.unbound (#1757 S4): every Deployment but the kept ones
    renders 0 replicas; its Pods go, but a Pod named in stuckPods stays
    terminating, and a Deployment named in lagging still reports replicas."""
    kept = state.get('keptDeployments', ['ai-sdlc-flow-console'])
    zeroed = []
    for name, deployment in state['deployments'].items():
        if name in kept:
            continue
        deployment['metadata']['generation'] = deployment['metadata'].get('generation', 1) + 1
        deployment['spec']['replicas'] = 0
        lagging = name in state.get('lagging', [])
        deployment['status'].update(observedGeneration=deployment['metadata']['generation'], updatedReplicas=0,
                                    availableReplicas=0, replicas=1 if lagging else 0)
        zeroed.append((deployment.get('spec', {}).get('selector') or {}).get('matchLabels') or {})
    for name, pod in list(state['pods'].items()):
        labels = pod['metadata'].get('labels') or {}
        if any(selector and all(labels.get(k) == v for k, v in selector.items()) for selector in zeroed):
            if name in state.get('stuckPods', []):
                pod['metadata']['deletionTimestamp'] = '2026-12-25T00:00:00Z'
            else:
                del state['pods'][name]


def podman(state, args):
    if args[:2] == ['ps', '-a']:
        # podman ps -a --filter label=K=V --format {{.Names}} (#1770): the
        # containers a test left behind (state['containers']: name, labels).
        wanted = args[args.index('--filter') + 1].split('=', 1)[1]
        key, value = wanted.split('=', 1)
        return '\n'.join(c['name'] for c in state.get('containers', []) if c.get('labels', {}).get(key) == value)
    operation = args[-1]
    if '--name' in args:
        state.setdefault('containerNames', []).append(args[args.index('--name') + 1])
    request = json.loads(sys.stdin.read())
    if operation in ('binding-digests', 'describe-migrations', 'policy-revision'):
        # Offline (#1757 S7c): no database, no network.
        if 'databaseURL' in request or args[args.index('--network') + 1] != 'none':
            raise SystemExit('an offline migrator operation was given a database or network')
        state.setdefault('offlineCalls', []).append(operation)
        return json.dumps(offline(state, operation, request))
    if not request['databaseURL'].startswith('postgresql://ai_sdlc:') or '@127.0.0.1:15432/' not in request['databaseURL']:
        raise SystemExit('the migrator was not given the forwarded maintenance database')
    database = state['database']
    if operation in ('register-connect-plan', 'abort-connect-plan', 'inspect-connect-plan', 'connect-repository'):
        expected = {'register-connect-plan': {'databaseURL', 'planDigest', 'source', 'target'},
                    'abort-connect-plan': {'databaseURL', 'planDigest'}, 'inspect-connect-plan': {'databaseURL', 'planDigest'},
                    'connect-repository': {'databaseURL', 'planDigest', 'frozenPolicyJSON', 'policyJSON', 'intakeConfigJSON',
                                           'manifestSHA256'}}[operation]
        if set(request) != expected:
            raise SystemExit('unexpected ' + operation + ' request')
        return json.dumps(connect_store(state, database, operation, request))
    if operation == 'inspect-upgrade-migrations':
        if set(request) != {'databaseURL', 'database', 'sourceCatalog'}:
            raise SystemExit('unexpected upgrade observation request')
        return json.dumps(upgrade_migrations(state, database, request))
    if operation == 'inspect-repository-quiescence':
        if 'quiescenceCalls' in database:  # counted only when a test asks
            database['quiescenceCalls'] += 1
        if database.get('denied'):
            sys.stderr.write('Error: repository quiescence inspection denied: maintenance-identity\n')
            raise SystemExit(1)
        if database.get('refused') is not None:
            # The migrator's refusal with its reason class (#1686) after
            # unrelated stderr (noise the installer must never show), or
            # with no class at all (a migrator older than #1686).
            sys.stderr.write(database.get('stderrNoise', '') + '2026/12/23 16:27:31 repository quiescence inspection denied'
                             + (': ' + database['refused'] if database['refused'] else '') + '\n')
            raise SystemExit(1)
        counts = {name: 0 for name in CLASSES}
        counts.update(database.get('busy', {}).get(request['repository'], {}))
        busy = any(counts[name] for name in CLASSES if name != 'awaitingMerge')
        return json.dumps({'version': 'ai-sdlc.repository-quiescence/v1', 'repository': request['repository'],
                           'counts': counts, 'busy': busy, 'quiescent': not busy and counts['awaitingMerge'] == 0})
    if operation == 'record-repository-connection':
        policy = json.loads(request['policyJSON'])
        config = json.loads(request['intakeConfigJSON'])
        # The real command validates the policy first (authority.Policy.Validate):
        # mirror its structural refusal of a policy with no keys, grants or
        # project binding, so a malformed request never "connects" here.
        if (not policy.get('keys') or not policy.get('grants') or len(policy.get('projectSHA256', '')) != 64
                or config['repository'] != policy['repository']):
            sys.stderr.write('Error: repository connection denied\n')
            raise SystemExit(1)
        row = {'repository': policy['repository'], 'state': 'connected', 'authorityRevision': revision(request['policyJSON']),
               'projectSHA256': policy['projectSHA256'], 'intakeDigest': intake_digest(request['intakeConfigJSON']),
               'actor': request['actor'], 'reason': request['reason']}
        if not database.get('dropConnections'):
            database.setdefault('connections', []).append(row)
        return json.dumps({'version': 'ai-sdlc.repository-connection/v1', 'state': 'connected',
                           **{key: row[key] for key in ('repository', 'authorityRevision', 'projectSHA256', 'intakeDigest')}})
    if operation == 'disconnect-repository':
        # store.DisconnectRepository: refused while the newest connection
        # names the repository (rebind first) or while it has work in flight.
        policy = json.loads(request['policyJSON'])
        config = json.loads(request['intakeConfigJSON'])
        if not policy.get('keys') or not policy.get('grants') or config['repository'] != policy['repository']:
            sys.stderr.write('Error: repository disconnect denied\n')
            raise SystemExit(1)
        repository = policy['repository']
        # store.DisconnectRepository: the newest connected-or-unbound record
        # must not be a connected one naming it (after an unbind, any
        # repository disconnects).
        served = [row for row in database.get('connections', []) if row.get('state', 'connected') in ('connected', 'unbound')]
        if not served or (served[-1].get('state', 'connected') == 'connected' and served[-1]['repository'] == repository):
            sys.stderr.write('Error: repository disconnect denied: served\n')
            raise SystemExit(1)
        busy = database.get('busy', {}).get(repository, {})
        # The queued generations (outbox) are stopped before the check, as
        # the store does; only the rest is work in flight.
        if any(count for name, count in busy.items() if name not in ('awaitingMerge', 'outbox')):
            sys.stderr.write('Error: repository disconnect denied: busy\n')
            raise SystemExit(1)
        ended = database.setdefault('work', {}).pop(repository, {'workItems': 0, 'executions': 0, 'strandings': 0,
                                                                  'staleIntents': 0})
        database.setdefault('busy', {}).pop(repository, None)
        database.setdefault('terminal', []).append(repository)
        row = {'repository': repository, 'state': 'disconnected', 'authorityRevision': revision(request['policyJSON']),
               'projectSHA256': policy['projectSHA256'], 'intakeDigest': intake_digest(request['intakeConfigJSON']),
               'actor': request['actor'], 'reason': request['reason']}
        database.setdefault('connections', []).append(row)
        return json.dumps({'version': 'ai-sdlc.repository-disconnect/v1', 'state': 'disconnected',
                           **{key: row[key] for key in ('repository', 'authorityRevision', 'projectSHA256', 'intakeDigest')},
                           **ended})
    if operation == 'unbind-repository':
        # store.UnbindRepository (#1757 S4): the policy must be frozen; the
        # newest connected-or-unbound record must be a connected one naming
        # the repository; no work in flight. lockCollisions generic denials
        # first (the maintenance try-lock held elsewhere).
        if database.get('lockCollisions', 0):
            database['lockCollisions'] -= 1
            STATE.write_text(json.dumps(state))  # the count survives the failed call
            sys.stderr.write('Error: repository unbind denied\n')
            raise SystemExit(1)
        policy = json.loads(request['policyJSON'])
        config = json.loads(request['intakeConfigJSON'])
        if not policy.get('keys') or not policy.get('grants') or config['repository'] != policy['repository']:
            sys.stderr.write('Error: repository unbind denied\n')
            raise SystemExit(1)
        if policy.get('freeze') is not True:
            sys.stderr.write('Error: repository unbind denied: not-frozen\n')
            raise SystemExit(1)
        repository = policy['repository']
        served = [row for row in database.get('connections', []) if row.get('state', 'connected') in ('connected', 'unbound')]
        if not served or served[-1].get('state', 'connected') != 'connected' or served[-1]['repository'] != repository:
            sys.stderr.write('Error: repository unbind denied: not-bound\n')
            raise SystemExit(1)
        busy = database.get('busy', {}).get(repository, {})
        if any(count for name, count in busy.items() if name != 'awaitingMerge'):
            sys.stderr.write('Error: repository unbind denied: busy\n')
            raise SystemExit(1)
        ended = database.setdefault('work', {}).pop(repository, {'workItems': 0, 'executions': 0, 'strandings': 0,
                                                                  'staleIntents': 0})
        row = {'repository': repository, 'state': 'unbound', 'authorityRevision': revision(request['policyJSON']),
               'projectSHA256': policy['projectSHA256'], 'intakeDigest': intake_digest(request['intakeConfigJSON']),
               'actor': request['actor'], 'reason': request['reason']}
        database.setdefault('connections', []).append(row)
        return json.dumps({'version': 'ai-sdlc.repository-unbind/v1', 'state': 'unbound',
                           **{key: row[key] for key in ('repository', 'authorityRevision', 'projectSHA256', 'intakeDigest')},
                           **ended})
    if operation == 'inspect-repository-binding':
        repository = request['repository']
        config = json.loads(request['intakeConfigJSON'])
        if config['repository'] != repository:
            sys.stderr.write('Error: repository binding inspection denied\n')
            raise SystemExit(1)
        # A sequence of observations (the release manager clears strandings
        # over time), the last one repeating.
        sequence = database.get('stranded', {}).get(repository) or [{}]
        stranded = sequence.pop(0) if len(sequence) > 1 else sequence[0]
        present = intake_digest(request['intakeConfigJSON']) in database.get('cursors', {}).get(repository, [])
        served = [row for row in database.get('connections', []) if row.get('state', 'connected') in ('connected', 'unbound')]
        return json.dumps({'version': 'ai-sdlc.repository-binding-inspection/v1', 'repository': repository,
                           'bound': not served or served[-1].get('state', 'connected') != 'unbound',
                           'stranded': stranded, 'cursor': {'present': present, 'hasWatermark': present},
                           'connections': list(reversed(database.get('connections', [])))[:20]})
    if operation in ('inspect-repository-allowlist', 'record-repository-allowlist'):
        return allowlist(database, operation, request)
    if operation in HOME_FIELDS:
        if set(request) != HOME_FIELDS[operation]:
            raise SystemExit('unexpected ' + operation + ' request')
        if 'homeCalls' in state:  # recorded only when a test asks
            state['homeCalls'].append(operation)
        return json.dumps(home_store(database, operation, request))
    raise SystemExit('unexpected podman call')


GENESIS = '0' * 64
# The document of the running call, for a refusal that still changes state.
CURRENT = {}


def persist():
    STATE.write_text(json.dumps(CURRENT['state']))


def allowlist(database, operation, request):
    """The allowlist commands (store.InspectRepositoryAllowlist and
    store.RecordRepositoryAllowlist) over database['allowlist'] (the
    revisions, oldest first). database['allowlistFail'] injects a refusal:
    'unknown' (a migrator that predates the commands), 'invalid-chain',
    'maintenance-identity'. database['allowlistBusy'] record calls are
    refused generically (a busy maintenance lock) and, with
    database['allowlistLostAnswer'], one revision commits but its answer is
    lost."""
    failure = database.get('allowlistFail')
    if failure == 'unknown':
        sys.stderr.write('2026/12/25 10:00:00 unknown migrator operation\n')
        raise SystemExit(1)
    prefix = 'repository allowlist inspection denied' if operation == 'inspect-repository-allowlist' else \
        'repository allowlist denied'
    if failure in ('invalid-chain', 'maintenance-identity') and (operation == 'inspect-repository-allowlist'
                                                                 or failure == 'invalid-chain'):
        sys.stderr.write('2026/12/25 10:00:00 ' + prefix + ': ' + failure + '\n')
        raise SystemExit(1)
    revisions = database.get('allowlist', [])
    head = revisions[-1]['digest'] if revisions else GENESIS
    if operation == 'inspect-repository-allowlist':
        if set(request) != {'databaseURL'}:
            raise SystemExit('unexpected allowlist inspection request')
        history = [{key: row[key] for key in ('revision', 'digest', 'previousDigest', 'actor', 'reason')}
                   for row in reversed(revisions[-20:])]
        return json.dumps({'version': 'ai-sdlc.repository-allowlist-inspection/v1', 'revisions': len(revisions),
                           'headDigest': head, 'document': json.loads(revisions[-1]['document']) if revisions else None,
                           'history': history})
    if set(request) != {'databaseURL', 'documentJSON', 'previousDigest', 'actor', 'reason'}:
        raise SystemExit('unexpected allowlist record request')
    if database.get('allowlistBusy'):
        database['allowlistBusy'] -= 1
        persist()
        sys.stderr.write('2026/12/25 10:00:00 repository allowlist denied\n')
        raise SystemExit(1)
    document = request['documentJSON']
    canonical = json.dumps(json.loads(document), sort_keys=True, separators=(',', ':'))
    if canonical != document or not request['actor'].startswith('gh:'):
        sys.stderr.write('2026/12/25 10:00:00 repository allowlist denied\n')
        raise SystemExit(1)
    if request['previousDigest'] != head:
        sys.stderr.write('2026/12/25 10:00:00 repository allowlist denied: stale-chain\n')
        raise SystemExit(1)
    digest = hashlib.sha256(document.encode()).hexdigest()
    revisions = database.setdefault('allowlist', [])
    revisions.append({'revision': len(revisions) + 1, 'document': document, 'digest': digest, 'previousDigest': head,
                      'actor': request['actor'], 'reason': request['reason']})
    if database.pop('allowlistLostAnswer', False):
        # The revision committed, but its answer was lost.
        persist()
        sys.stderr.write('2026/12/25 10:00:00 repository allowlist denied\n')
        raise SystemExit(1)
    return json.dumps({'version': 'ai-sdlc.repository-allowlist-revision/v1', 'revision': len(revisions), 'digest': digest,
                       'previousDigest': head, 'entries': len(json.loads(document)['entries'])})


def revision(policy_json):
    # A stand-in for authority.Policy.Revision: the same document, the same revision.
    return hashlib.sha256(json.dumps(json.loads(policy_json), sort_keys=True).encode()).hexdigest()


def intake_digest(config_json):
    # A stand-in for intake.Config.Digest.
    return hashlib.sha256(json.dumps(json.loads(config_json), sort_keys=True).encode()).hexdigest()


def gh(state, args):
    args = strip(args, {'--hostname', '-H', '--method'})
    method = 'GET'
    raw = sys.argv[1:]
    if '--method' in raw:
        method = raw[raw.index('--method') + 1]
    words = [a for a in args if a not in ('api', '--include', '--input', '-')]
    path = words[0]
    if path == 'user':
        return json.dumps(state['github']['user'])
    repository = path[len('repos/'):].split('/rulesets')[0]
    rulesets = state['github']['rulesets'].get(repository, [])
    if method == 'POST':
        rulesets = state['github']['rulesets'].setdefault(repository, [])
        body = json.loads(sys.stdin.read())
        ruleset = dict(body, id=state['github']['nextRuleset'], source=repository, source_type='Repository')
        state['github']['nextRuleset'] += 1
        rulesets.append(ruleset)
        result = ruleset
    elif path.endswith('includes_parents=true'):
        result = [{'id': r['id'], 'name': r['name']} for r in rulesets]
    else:
        wanted = int(path.rsplit('/', 1)[1])
        result = next(r for r in rulesets if r['id'] == wanted)
    return 'HTTP/2.0 200 OK\nContent-Type: application/json\n\n' + json.dumps(result)


# --- repository connect (#1757 S7a, S7c) ----------------------------------------

CONNECT_ACTOR = 'repository-connect'
EVALUATION = re.compile(r'(?i)^[A-Za-z0-9][A-Za-z0-9._-]{0,99}/ai-sdlc-eval-[A-Za-z0-9._-]{0,86}$')


def refuse(prefix, suffix=''):
    sys.stderr.write('2026/12/26 10:00:00 ' + prefix + (': ' + suffix if suffix else '') + '\n')
    raise SystemExit(1)


def row_ids(database):
    """Every connection row gets a stable id (row-<n>) on first sight."""
    for index, row in enumerate(database.setdefault('connections', [])):
        row.setdefault('id', 'row-%d' % index)


def served_connection(database):
    row_ids(database)
    served = [row for row in database['connections'] if row.get('state', 'connected') in ('connected', 'unbound')]
    return served[-1] if served else None


def plan_record(database, digest):
    return next((plan for plan in database.get('connectPlans', []) if plan['planDigest'] == digest), None)


def active_plan(database):
    return next((plan for plan in database.get('connectPlans', []) if plan['state'] == 'active'), None)


def served_view(row):
    if row is None:
        return None
    return {'id': row['id'], 'repository': row['repository'], 'state': row.get('state', 'connected'),
            'authorityRevision': row['authorityRevision'], 'projectSHA256': row['projectSHA256'],
            'intakeDigest': row['intakeDigest']}


def ever_listed(database, repository):
    return any(entry['repository'].lower() == repository.lower() for revision in database.get('allowlist', [])
               for entry in json.loads(revision['document'])['entries'])


def connect_store(state, database, operation, request):
    """The connect token (store S7a) over database['connectPlans']: the
    same refusals and admission rules the store applies (the store tests
    keep them; database['connectFail'] = {operation: suffix} injects one)."""
    injected = database.get('connectFail', {}).get(operation)
    if injected is not None:
        refuse('repository connect denied', injected)
    served = served_connection(database)
    if operation == 'inspect-connect-plan':
        plan = plan_record(database, request['planDigest'])
        active = active_plan(database)
        return {'version': 'ai-sdlc.repository-connect-inspection/v1', 'plan': plan, 'active': active,
                'served': served_view(served),
                'unboundCurrent': bool(plan is not None and served is not None
                                       and served['id'] == plan['unboundConnectionID'])}
    if operation == 'register-connect-plan':
        if any(plan['state'] == 'active' for plan in database.get('home', {}).get('plans', [])):
            # store.RegisterConnectPlan (#1757 S8a C6): not while a set-home plan is active.
            refuse('repository connect denied', 'home-plan-active')
        plan = plan_record(database, request['planDigest'])
        if plan is not None:
            if (plan['source'], plan['target']) != (request['source'], request['target']):
                refuse('repository connect denied', 'plan-mismatch')
            if plan['state'] != 'active':
                refuse('repository connect denied', 'plan-' + plan['state'])
            if served is None or served['id'] != plan['unboundConnectionID']:
                refuse('repository connect denied', 'unbound-changed')
            return {'version': 'ai-sdlc.repository-connect-plan/v1', 'plan': plan}
        if (served is None or served.get('state') != 'unbound'
                or served['repository'].lower() != request['source'].lower()):
            refuse('repository connect denied', 'not-unbound')
        if active_plan(database) is not None:
            refuse('repository connect denied', 'other-active')
        plan = {'planDigest': request['planDigest'], 'source': request['source'], 'target': request['target'],
                'restore': request['source'].lower() == request['target'].lower(), 'unboundConnectionID': served['id'],
                'state': 'active', 'connectionID': '', 'actor': CONNECT_ACTOR,
                'reason': 'repository connect ' + request['target'] + ' plan ' + request['planDigest'][:16],
                'createdAt': '2026-12-26T10:00:00Z', 'updatedAt': '2026-12-26T10:00:00Z'}
        database.setdefault('connectPlans', []).append(plan)
        return {'version': 'ai-sdlc.repository-connect-plan/v1', 'plan': plan}
    if operation == 'abort-connect-plan':
        plan = plan_record(database, request['planDigest'])
        if plan is None:
            refuse('repository connect denied', 'plan-unknown')
        if plan['state'] == 'connected':
            refuse('repository connect denied', 'plan-connected')
        plan['state'] = 'aborted'
        plan['updatedAt'] = '2026-12-26T10:05:00Z'
        return {'version': 'ai-sdlc.repository-connect-plan/v1', 'plan': plan}
    # connect-repository
    plan = plan_record(database, request['planDigest'])
    if plan is None:
        refuse('repository connect denied', 'plan-unknown')
    if plan['state'] == 'aborted':
        refuse('repository connect denied', 'plan-aborted')
    frozen, policy = json.loads(request['frozenPolicyJSON']), json.loads(request['policyJSON'])
    config = json.loads(request['intakeConfigJSON'])
    if plan['state'] == 'connected':
        row = next(row for row in database['connections'] if row['id'] == plan['connectionID'])
        return connect_report(row, frozen, request, True)
    if served is None or served['id'] != plan['unboundConnectionID']:
        refuse('repository connect denied', 'unbound-changed')
    if frozen.get('freeze') is not True or dict(frozen, freeze=False) != policy:
        refuse('repository connect denied', 'not-frozen-variant')
    target = policy['repository']
    if target.lower() != plan['target'].lower() or config['repository'] != target:
        refuse('repository connect denied', 'binding')
    unbound = next(row for row in database['connections'] if row['id'] == plan['unboundConnectionID'])
    if plan['restore'] and (revision(request['frozenPolicyJSON']) != unbound['authorityRevision']
                            or policy['projectSHA256'] != unbound['projectSHA256']
                            or intake_digest(request['intakeConfigJSON']) != unbound['intakeDigest']):
        refuse('repository connect denied', 'binding')
    revisions = database.get('allowlist', [])
    entries = json.loads(revisions[-1]['document'])['entries'] if revisions else []
    entry = next((item for item in entries if item['repository'].lower() == target.lower()), None)
    if entry is not None:
        # The entry pins the reviewed manifest (store ConnectRequest.ManifestSHA256).
        if entry['manifestSHA256'] != request['manifestSHA256']:
            refuse('repository connect denied', 'not-allowed')
    elif ever_listed(database, target):
        refuse('repository connect denied', 'revoked')
    elif not plan['restore'] and not (EVALUATION.match(target) and any(
            row.get('state', 'connected') == 'connected' and row['repository'].lower() == target.lower()
            for row in database['connections'])):
        refuse('repository connect denied', 'not-allowed')
    row = {'id': 'row-%d' % len(database['connections']), 'repository': target, 'state': 'connected',
           'authorityRevision': revision(request['policyJSON']), 'projectSHA256': policy['projectSHA256'],
           'intakeDigest': intake_digest(request['intakeConfigJSON']), 'actor': CONNECT_ACTOR, 'reason': plan['reason']}
    if database.get('connectLostAnswer'):
        # The connection committed; its answer is lost.
        database['connectLostAnswer'] = False
        database['connections'].append(row)
        plan.update(state='connected', connectionID=row['id'])
        persist()
        refuse('repository connect denied')
    database['connections'].append(row)
    plan.update(state='connected', connectionID=row['id'], updatedAt='2026-12-26T10:06:00Z')
    return connect_report(row, frozen, request, False)


def connect_report(row, frozen, request, recovered):
    return {'version': 'ai-sdlc.repository-connect/v1', 'state': 'connected', 'connectionID': row['id'],
            'repository': row['repository'], 'authorityRevision': row['authorityRevision'],
            'frozenRevision': revision(request['frozenPolicyJSON']), 'projectSHA256': row['projectSHA256'],
            'intakeDigest': row['intakeDigest'], 'recovered': recovered}


# --- the repository home (#1757 S8a, migrator repository_home.go) ---------------

HOME_FIELDS = {'inspect-repository-home': {'databaseURL', 'planDigest'},
               'record-home-genesis': {'databaseURL', 'repository', 'optionsDigest', 'connectionID', 'actor', 'reason'},
               'register-home-plan': {'databaseURL', 'planDigest', 'target', 'actor'},
               'abort-home-plan': {'databaseURL', 'planDigest'},
               'set-repository-home': {'databaseURL', 'planDigest', 'manifestSHA256', 'optionsDigest'}}
HOME_PREFIX = {'inspect-repository-home': 'repository home inspection denied',
               'record-home-genesis': 'repository home genesis denied',
               'register-home-plan': 'repository home plan registration denied',
               'abort-home-plan': 'repository home plan abort denied', 'set-repository-home': 'repository set-home denied'}


def home_digest(revision):
    return hashlib.sha256('\n'.join(['ai-sdlc.repository-home/v1', str(revision['epoch']), revision['repository'],
                                     revision['kind'], revision.get('planDigest', ''), revision['optionsDigest'],
                                     revision.get('connectionID', ''), revision['previousDigest'], revision['actor'],
                                     revision['reason']]).encode()).hexdigest()


def home_store(database, operation, request):
    """home_store_effects, leaving no empty database['home'] behind a read
    (a refusal test compares the whole document)."""
    if operation == 'inspect-repository-home':
        # Read-only: no row id, list or chain is written by an inspection.
        return home_store_effects(copy.deepcopy(database), operation, request)
    present = 'home' in database
    try:
        return home_store_effects(database, operation, request)
    finally:
        if not present and database.get('home') == {'revisions': [], 'plans': []}:
            database.pop('home')


def home_store_effects(database, operation, request):
    """The home chain and set-home plans (store S8a) over database['home']
    ({'revisions': [...], 'plans': [...]}): the refusals and admission
    rules the store applies (its tests keep them). database['homeFail'] =
    {operation: suffix} injects one: 'unknown' is a migrator that predates
    0105, '' a refusal without a suffix."""
    injected = database.get('homeFail', {}).get(operation)
    if injected == 'unknown':
        sys.stderr.write('2026/12/27 10:00:00 unknown migrator operation\n')
        raise SystemExit(1)
    if injected is not None:
        refuse(HOME_PREFIX[operation], injected)
    home = database.setdefault('home', {'revisions': [], 'plans': []})
    revisions, plans = home.setdefault('revisions', []), home.setdefault('plans', [])
    head = revisions[-1] if revisions else None
    served = served_connection(database)
    connect_active = active_plan(database) is not None
    active = next((plan for plan in plans if plan['state'] == 'active'), None)

    def plan_of(digest):
        return next((plan for plan in plans if plan['planDigest'] == digest), None)
    if operation == 'inspect-repository-home':
        return {'version': 'ai-sdlc.repository-home-inspection/v1', 'chain': 'present' if head else 'none', 'head': head,
                'plan': plan_of(request['planDigest']) if request['planDigest'] else None, 'active': active,
                'connectPlanActive': connect_active, 'served': served_view(served)}
    if operation == 'record-home-genesis':
        prefix = HOME_PREFIX[operation]
        if head is not None:
            if (head['epoch'] == 1 and head['repository'] == request['repository']
                    and head.get('connectionID', '') == request['connectionID']
                    and head['optionsDigest'] == request['optionsDigest']):
                return {'version': 'ai-sdlc.repository-home-revision/v1', 'revision': head}
            refuse(prefix, 'chain-exists')
        if EVALUATION.match(request['repository']):
            refuse(prefix, 'evaluation-home')
        if connect_active:
            refuse(prefix, 'connect-plan-active')
        if request['connectionID'] == '':
            if database.get('connections'):
                refuse(prefix, 'home-unverified')
        elif (served is None or served['id'] != request['connectionID'] or served.get('state', 'connected') != 'connected'
              or served['repository'].lower() != request['repository'].lower()):
            refuse(prefix, 'home-unverified')
        revision = {'epoch': 1, 'repository': request['repository'], 'kind': 'genesis', 'optionsDigest': request['optionsDigest'],
                    'connectionID': request['connectionID'], 'previousDigest': '0' * 64, 'actor': request['actor'],
                    'reason': request['reason'], 'at': '2026-12-27T10:00:00Z'}
        if not request['connectionID']:
            revision.pop('connectionID')
        revision['digest'] = home_digest(revision)
        revisions.append(revision)
        return {'version': 'ai-sdlc.repository-home-revision/v1', 'revision': revision}
    if operation == 'register-home-plan':
        prefix = HOME_PREFIX[operation]
        if head is None:
            refuse(prefix, 'no-chain')
        existing = plan_of(request['planDigest'])
        if existing is not None:
            if existing['target'] != request['target']:
                refuse(prefix, 'plan-mismatch')
            if existing['state'] != 'active':
                refuse(prefix, 'plan-' + existing['state'])
            return {'version': 'ai-sdlc.repository-home-plan/v1', 'plan': existing}
        if request['target'].lower() == head['repository'].lower():
            refuse(prefix, 'already-home')
        if EVALUATION.match(request['target']):
            refuse(prefix, 'evaluation-home')
        if connect_active:
            refuse(prefix, 'connect-plan-active')
        if active is not None:
            refuse(prefix, 'other-active')
        if (served is None or served.get('state', 'connected') != 'connected'
                or served['repository'].lower() != request['target'].lower()):
            refuse(prefix, 'not-served')
        plan = {'planDigest': request['planDigest'], 'sourceHome': head['repository'], 'target': request['target'],
                'headDigest': head['digest'], 'connectionID': served['id'], 'state': 'active', 'actor': request['actor'],
                'reason': 'repository set-home ' + request['target'] + ' plan ' + request['planDigest'][:16],
                'createdAt': '2026-12-27T10:00:00Z', 'updatedAt': '2026-12-27T10:00:00Z'}
        plans.append(plan)
        return {'version': 'ai-sdlc.repository-home-plan/v1', 'plan': plan}
    if operation == 'abort-home-plan':
        prefix = HOME_PREFIX[operation]
        plan = plan_of(request['planDigest'])
        if plan is None:
            refuse(prefix, 'plan-unknown')
        if plan['state'] == 'done':
            refuse(prefix, 'plan-done')
        plan.update(state='aborted', updatedAt='2026-12-27T10:05:00Z')
        return {'version': 'ai-sdlc.repository-home-plan/v1', 'plan': plan}
    # set-repository-home
    prefix = HOME_PREFIX[operation]
    plan = plan_of(request['planDigest'])
    if plan is None:
        refuse(prefix, 'plan-unknown')
    if plan['state'] == 'aborted':
        refuse(prefix, 'plan-aborted')
    if plan['state'] == 'done':
        revision = next(item for item in revisions if item.get('planDigest') == plan['planDigest'])
        if revision['optionsDigest'] != request['optionsDigest']:
            refuse(prefix, 'plan-done')
        return {'version': 'ai-sdlc.repository-home-revision/v1', 'revision': revision}
    if head['digest'] != plan['headDigest']:
        refuse(prefix, 'home-changed')
    if served is None or served['id'] != plan['connectionID'] or served.get('state', 'connected') != 'connected':
        refuse(prefix, 'not-served')
    allowlist_ = database.get('allowlist', [])
    entries = json.loads(allowlist_[-1]['document'])['entries'] if allowlist_ else []
    entry = next((item for item in entries if item['repository'].lower() == plan['target'].lower()), None)
    if entry is None:
        refuse(prefix, 'revoked' if ever_listed(database, plan['target']) else 'not-allowed')
    if entry['manifestSHA256'] != request['manifestSHA256']:
        refuse(prefix, 'not-allowed')
    busy = database.get('busy', {}).get(plan['sourceHome'], {})
    if any(count for name, count in busy.items() if name != 'awaitingMerge'):
        refuse(prefix, 'home-work')
    revision = {'epoch': head['epoch'] + 1, 'repository': plan['target'], 'kind': 'set-home',
                'planDigest': plan['planDigest'], 'optionsDigest': request['optionsDigest'],
                'connectionID': plan['connectionID'], 'previousDigest': head['digest'], 'actor': plan['actor'],
                'reason': plan['reason'], 'at': '2026-12-27T10:06:00Z'}
    revision['digest'] = home_digest(revision)
    if database.get('homeLostAnswer'):
        database['homeLostAnswer'] = False
        revisions.append(revision)
        plan.update(state='done', homeEpoch=revision['epoch'])
        persist()
        refuse(prefix)
    revisions.append(revision)
    plan.update(state='done', homeEpoch=revision['epoch'], updatedAt='2026-12-27T10:06:00Z')
    return {'version': 'ai-sdlc.repository-home-revision/v1', 'revision': revision}


# The release migrator's migration catalog (describe-migrations) and the
# database's applied migrations (database['migrations'], default: the whole
# catalog).
CATALOG = [{'filename': '%04d_m.sql' % n, 'sha256': hashlib.sha256(b'%d' % n).hexdigest()} for n in range(1, 4)]


def offline(state, operation, request):
    if operation == 'binding-digests':
        policy = json.loads(request['policyJSON'])
        config = json.loads(request['intakeConfigJSON'])
        if config.get('repository') != policy.get('repository'):
            refuse('binding digests denied')
        return {'version': 'ai-sdlc.binding-digests/v1', 'revision': revision(request['policyJSON']),
                'repository': policy['repository'], 'projectSHA256': policy.get('projectSHA256', ''),
                'freeze': policy.get('freeze') is True, 'intakeDigest': intake_digest(request['intakeConfigJSON'])}
    if operation == 'describe-migrations':
        return state.get('catalog', CATALOG)
    policy = json.loads(request['policyJSON'])
    return {'version': 'ai-sdlc.policy-revision/v1', 'revision': revision(request['policyJSON']),
            'repository': policy['repository'], 'projectSHA256': policy.get('projectSHA256', ''),
            'freeze': policy.get('freeze') is True}


def upgrade_migrations(state, database, request):
    applied = database.get('migrations', [item['filename'] for item in state.get('catalog', CATALOG)])
    source = request['sourceCatalog']
    if [item['filename'] for item in source[:len(applied)]] != applied[:len(source)]:
        refuse('upgrade observation denied')
    return {'version': 'ai-sdlc.upgrade-migration-observation/v1', 'state': 'source-recorded'
            if len(applied) == len(source) else 'partial-migration-recorded', 'recordedMigrations': applied,
            'remainingMigrations': source[len(applied):]}


# --- the chart renderer (helm template / get manifest) --------------------------

def render(values, chart, revision_):
    """A deterministic stand-in for the chart: the documents depend on the
    values and the chart's identity (state['checkoutChart'] for helm
    template, the chart a revision was installed from for get manifest);
    the migrator Job is named by the revision, as templates/migrator.yaml."""
    body = hashlib.sha256((chart + json.dumps(values, sort_keys=True)).encode()).hexdigest()
    return ('---\n# Source: ai-sdlc-k8s-runtime/templates/values.yaml\napiVersion: v1\nkind: ConfigMap\nmetadata:\n'
            '  name: ai-sdlc-rendered\n  namespace: ai-sdlc-runtime\ndata:\n  digest: ' + body + '\n'
            '---\n# Source: ai-sdlc-k8s-runtime/templates/migrator.yaml\napiVersion: batch/v1\nkind: Job\nmetadata:\n'
            '  name: ai-sdlc-migrate-' + str(revision_) + '\n  namespace: ai-sdlc-runtime\n  labels:\n'
            '    app.kubernetes.io/component: migrator\n')


def revisions(state):
    """The release's revisions (values, chart), oldest first: the current
    release is the newest."""
    history = state.setdefault('revisions', [])
    if not history:
        history.append({'values': state['release'], 'chart': state.get('installedChart', 'chart-1')})
    history[-1]['values'] = state['release']
    return history


def main():
    tool = os.path.basename(sys.argv[0])
    with open(STATE.with_suffix('.lock'), 'w') as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        state = json.loads(STATE.read_text())
        CURRENT['state'] = state
        state['log'].append([tool] + sys.argv[1:])
        if tool == 'kubectl' and 'port-forward' in sys.argv:
            STATE.write_text(json.dumps(state))
            fcntl.flock(lock, fcntl.LOCK_UN)
            if state.get('fail', {}).get('port-forward'):
                # As for an identity without pods/portforward: refused.
                sys.stderr.write('Error from server (Forbidden): pods "ai-sdlc-postgres-0" is forbidden\n')
                raise SystemExit(1)
            kubectl(state, sys.argv[1:])
            return
        failure = state.get('fail', {}).get(tool)
        if failure and failure in ' '.join(sys.argv[1:]):
            STATE.write_text(json.dumps(state))
            sys.stderr.write('Error from server (InternalError): injected\n')
            raise SystemExit(1)
        output = {'kubectl': kubectl, 'helm': helm, 'podman': podman, 'gh': gh}[tool](state, sys.argv[1:])
        STATE.write_text(json.dumps(state))
    if output:
        sys.stdout.write(output if output.endswith('\n') else output + '\n')


if __name__ == '__main__':
    main()
