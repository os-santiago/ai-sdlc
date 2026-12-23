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
        kind, name = args[1], args[2]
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
        intake = state['deployments']['ai-sdlc-intake']
        replicas = 0 if values.get('runtime', {}).get('intakePaused') else 1
        intake['spec']['replicas'] = replicas
        intake['status'].update(updatedReplicas=replicas, availableReplicas=replicas)
        return ''
    raise SystemExit('unexpected helm call: ' + ' '.join(args))


def podman(state, args):
    operation = args[-1]
    request = json.loads(sys.stdin.read())
    if not request['databaseURL'].startswith('postgresql://ai_sdlc:') or '@127.0.0.1:15432/' not in request['databaseURL']:
        raise SystemExit('the migrator was not given the forwarded maintenance database')
    database = state['database']
    if operation == 'inspect-repository-quiescence':
        if database.get('denied'):
            sys.stderr.write('Error: repository quiescence inspection denied: maintenance-identity\n')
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
        row = {'repository': policy['repository'], 'authorityRevision': 'a' * 64, 'projectSHA256': policy['projectSHA256'],
               'intakeDigest': 'b' * 64, 'actor': request['actor'], 'reason': request['reason']}
        database.setdefault('connections', []).append(row)
        return json.dumps({'version': 'ai-sdlc.repository-connection/v1', 'state': 'connected',
                           **{key: row[key] for key in ('repository', 'authorityRevision', 'projectSHA256', 'intakeDigest')}})
    raise SystemExit('unexpected podman call')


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
        state['log'].append([tool] + sys.argv[1:])
        if tool == 'kubectl' and 'port-forward' in sys.argv:
            STATE.write_text(json.dumps(state))
            fcntl.flock(lock, fcntl.LOCK_UN)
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
