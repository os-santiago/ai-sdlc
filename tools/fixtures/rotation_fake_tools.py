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
import fcntl
import hashlib
import json
import os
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


def kubectl(state, args):
    args = strip(args, {'--kubeconfig', '--context', '--request-timeout'})
    if args[:2] == ['get', 'namespace']:
        return state['uid']
    if args[0] == 'get':
        namespace = args[args.index('-n') + 1] if '-n' in args else NAMESPACE
        words = [a for a in strip(args, {'-n', '-o'}) if a != '--ignore-not-found']
        if len(words) == 2:
            # A list (repository disconnect's scale-down wait, #1757 S6).
            store = {'deployments': 'deployments', 'pods': 'pods'}[words[1]]
            return json.dumps({'items': list(state[store].values())})
        kind, name = words[1], words[2]
        if namespace != NAMESPACE:
            resource = state.get('namespaces', {}).get(namespace, {}).get(kind, {}).get(name)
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
        words = [a for a in args[1:] if a != '--overwrite']
        words = strip(words, {'-n'})
        kind, name, pairs = words[0], words[1], words[2:]
        resource = state['configmaps'][name]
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
    if args[:3] == ['get', 'values', 'ai-sdlc']:
        return json.dumps(state['release'])
    if args[:2] == ['upgrade', 'ai-sdlc']:
        values = json.loads(Path(args[args.index('-f') + 1]).read_text())
        state['release'] = values
        if values.get('authority', {}).get('policyJSON'):
            # The chart installs the release's authority policy.
            state['configmaps']['ai-sdlc-authority']['data']['policy.json'] = values['authority']['policyJSON']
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
    if not request['databaseURL'].startswith('postgresql://ai_sdlc:') or '@127.0.0.1:15432/' not in request['databaseURL']:
        raise SystemExit('the migrator was not given the forwarded maintenance database')
    database = state['database']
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
        if any(count for name, count in busy.items() if name != 'awaitingMerge'):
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
