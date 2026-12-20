"""One stub for the host tools the playbooks call (podman, kind, kubectl,
systemctl, gh, rm, python3, htpasswd, skopeo), selected by its file name.

The test copies this file under each tool name with an absolute interpreter
line. STUB_SCENARIO names a JSON file describing the fake host; every call
is appended to STUB_CALLS as one JSON line ({"tool", "argv", "stdin"}).
rm and python3 pass through to the real tools after logging, except for
python3 tools/dependency_cache_install.py and tools/tekton_ci_run.py, which the
scenario answers. gh repo view finds the repositories listed in the scenario's
repos. The production role's calls (kubectl diff/apply/create/rollout/
port-forward, podman exec/build/login/push, htpasswd; on OpenShift kubectl
create token and skopeo login/inspect/copy) record what they receive in the
scenario, so a second run sees the first run's effects.
"""
import json
import os
import shutil
import sys

TOOL = os.path.basename(sys.argv[0])
ARGS = sys.argv[1:]
SCENARIO = os.environ['STUB_SCENARIO']
STUB_DIR = os.path.dirname(os.path.abspath(sys.argv[0]))
SESSION_MARKER = 'gh-session-details-marker'


def load():
    with open(SCENARIO) as handle:
        return json.load(handle)


def save(scenario):
    with open(SCENARIO, 'w') as handle:
        json.dump(scenario, handle)


def log(stdin=None):
    with open(os.environ['STUB_CALLS'], 'a') as handle:
        handle.write(json.dumps({'tool': TOOL, 'argv': ARGS, 'stdin': stdin}) + '\n')


def real(name):
    path = os.pathsep.join(p for p in os.environ.get('PATH', '').split(os.pathsep)
                           if os.path.abspath(p) != STUB_DIR)
    found = shutil.which(name, path=path)
    if not found:
        sys.exit(127)
    return found


def option(name):
    return ARGS[ARGS.index(name) + 1] if name in ARGS else None


def podman(s):
    if ARGS[:1] == ['exec']:
        production_exec(s)
        return
    if ARGS[:1] == ['build']:
        s.setdefault('builds', []).append(ARGS)
        save(s)
        return
    if ARGS[:1] == ['login']:
        log(sys.stdin.read())
        return
    if ARGS[:1] == ['push']:
        with open(option('--digestfile'), 'w') as handle:
            handle.write(s.get('pushDigest', 'sha256:' + 'e' * 64))
        return
    if ARGS[:1] == ['ps']:
        print('\n'.join(s.get('containers', {})))
    elif ARGS[:1] == ['inspect']:
        print(json.dumps([s['containers'][i] for i in ARGS[1:]]))
    elif ARGS[:2] == ['network', 'inspect']:
        if 'network' not in s:
            sys.exit(125)
        print(json.dumps(s['network']))
    else:
        sys.exit(2)


def production_exec(s):
    rest = [a for a in ARGS[1:] if a != '-i']
    command = rest[1:]
    if command[:1] == ['cat']:
        content = s.get('nodeFiles', {}).get(command[1])
        if content is None:
            sys.exit(1)
        sys.stdout.write(content)
    elif command[:2] == ['sh', '-c']:
        data = sys.stdin.read()
        log(data)
        s.setdefault('nodeFiles', {})[command[4] + '/hosts.toml'] = data
        save(s)
    elif command[:2] == ['crictl', 'pull']:
        if s.get('pullFails'):
            sys.exit(1)
    else:
        sys.exit(2)


def production_kubectl(s, rest):
    """The production role's kubectl calls; returns False when not one."""
    if rest[:2] == ['get', 'node']:
        print(json.dumps(s['productionNode']))
    elif rest[:2] == ['get', 'pipeline.tekton.dev']:
        print('pipeline.tekton.dev/' + rest[2] if rest[2] in s.get('pipelines', []) else '')
    elif rest[:3] == ['get', 'service', 'registry']:
        print(s.get('registryIP', ''), end='')
    elif rest[:2] == ['get', 'secret'] and (option('-o') or '').startswith('go-template-file='):
        # The OpenShift pusher token preflight: only the role's exact
        # template, which prints the type and whether the token key is
        # present, and the annotated ServiceAccount. pusherFills maps namespace/name to the polls left until
        # the token controller fills it (0: filled); absent: no Secret. The
        # stub holds no value: it answers with the type and a key name.
        with open(option('-o').split('=', 1)[1]) as template:
            if template.read() != '{{.type}} {{with .metadata.annotations}}{{index . "kubernetes.io/service-account.name"}}{{end}}{{with .data}}{{if .token}} token{{end}}{{end}}':
                sys.exit(2)
        name = option('-n') + '/' + rest[2]
        polls = s.get('pusherFills', {})
        if name in polls:
            filled = polls[name] <= 0
            answer = (s.get('pusherFillType', 'kubernetes.io/service-account-token') + ' '
                      + s.get('pusherFillAccount', 'ai-sdlc-delivery-pusher') + (' token' if filled else ''))
            sys.stdout.write(answer)
            polls[name] -= 1
            save(s)
    elif rest[:2] == ['get', 'secret']:
        key = option('-n') + '/' + rest[2]
        if key in s.get('secrets', {}):
            # The table view, with the credential revision label column (-L).
            print(rest[2] + '   Opaque   1   1m   ' + s.get('secretLabels', {}).get(key, ''))
    elif rest[:2] == ['get', 'serviceaccount']:
        print('serviceaccount/' + rest[2] if rest[2] in s.get('serviceAccounts', []) else '')
    elif rest[:2] == ['create', 'token']:
        # A TokenRequest: the token goes to standard output only.
        if rest[2] not in s.get('serviceAccounts', []):
            sys.exit(1)
        print(s['token'])
    elif rest[:2] == ['get', 'deployment']:
        if rest[-1] == 'jsonpath={.spec.template.spec.volumes[?(@.name=="data")]}':
            volume = s.get('databaseVolumes', {}).get(rest[2])
            if volume:
                print(json.dumps(volume))
        else:
            print(s.get('deployments', {}).get(rest[2], ''), end='')
    elif rest[:2] == ['get', 'route.route.openshift.io']:
        # The Route as a router admitted it (status.ingress[], Admitted),
        # with the host the scenario names; unadmitted without one.
        host = s.get('routeHosts', {}).get(rest[2], '')
        ingress = [{'host': host, 'routerName': 'default',
                    'conditions': [{'type': 'Admitted', 'status': 'True' if host else 'False'}]}]
        print(json.dumps({'kind': 'Route', 'spec': {'host': host}, 'status': {'ingress': ingress}}), end='')
    elif rest[:1] == ['diff']:
        log(sys.stdin.read())
        sys.exit(s.get('diffRc', 1))
    elif rest[:1] in (['apply'], ['create']):
        data = sys.stdin.read()
        log(data)
        documents = [data] if data.lstrip().startswith('{') else []
        for document in documents:
            item = json.loads(document)
            if item.get('kind') == 'Secret':
                meta = item['metadata']
                if rest[:1] == ['create'] and meta['namespace'] + '/' + meta['name'] in s.get('secrets', {}):
                    sys.exit(1)
                s.setdefault('secrets', {})[meta['namespace'] + '/' + meta['name']] = sorted(item.get('stringData', {}))
                s.setdefault('secretLabels', {})[meta['namespace'] + '/' + meta['name']] = \
                    meta.get('labels', {}).get('ai-sdlc.io/credential-revision', '')
        save(s)
    elif rest[:2] == ['rollout', 'status']:
        pass
    elif rest[:1] == ['port-forward']:
        print('Forwarding from 127.0.0.1:%d -> 5000' % s['registryPort'], flush=True)
        import time
        time.sleep(60)
    else:
        return False
    return True


def skopeo(s):
    """skopeo against the integrated registry: login reads the token on
    standard input; copy makes the registry serve the copied digest (or the
    scenario's copyDigest); inspect prints what it serves."""
    if ARGS[:1] == ['login']:
        log(sys.stdin.read())
        return
    log()
    if ARGS[:1] == ['copy']:
        s.setdefault('copies', []).append(ARGS)
        s['servedBase'] = s.get('copyDigest', s['pushDigest'])
        s.setdefault('servedDigests', []).append(s['servedBase'])
        save(s)
    elif ARGS[:1] == ['inspect'] and '@sha256:' in ARGS[-1]:
        # By digest: any digest the registry holds (copied earlier or listed).
        digest = ARGS[-1].rsplit('@', 1)[1]
        if digest not in s.get('servedDigests', []) + [s.get('servedBase')]:
            sys.exit(1)
        print(digest)
    elif ARGS[:1] == ['inspect']:
        # By tag: what the tag serves.
        if not s.get('servedBase'):
            sys.exit(1)
        print(s['servedBase'])
    else:
        sys.exit(2)


def kind(s):
    if ARGS[:2] == ['get', 'clusters']:
        print('\n'.join(s.get('clusters', [])))
    elif ARGS[:2] == ['delete', 'cluster']:
        s['clusters'] = [c for c in s.get('clusters', []) if c != option('--name')]
        save(s)
    else:
        sys.exit(2)


def kubectl(s):
    rest = list(ARGS)
    for flag in ('--kubeconfig', '--context', '-n'):
        if flag in rest:
            index = rest.index(flag)
            del rest[index:index + 2]
    rest = [a for a in rest if not a.startswith('--request-timeout')]
    namespace = option('-n')
    if production_kubectl(s, rest):
        return
    if rest[:1] == ['exec']:
        if '-c' in rest:
            print('\n'.join(s.get('tables', [])))
        else:
            log(sys.stdin.read())
            print(json.dumps(s['measurement']))
        return
    if rest[:3] == ['get', 'namespace', 'kube-system']:
        if s.get('uidSequence'):
            # Successive reads see successive clusters (one replaced in between).
            uid = s['uidSequence'].pop(0) if len(s['uidSequence']) > 1 else s['uidSequence'][0]
            save(s)
            print(uid, end='')
            return
        print(s.get('uid', ''), end='')
    elif rest[:2] == ['get', 'tasks.tekton.dev']:
        print(s.get('taskEgress', 'fetch'), end='')
    elif rest[:2] == ['get', 'pvc']:
        claim = s.get('pvcs', {}).get('%s/%s' % (namespace, rest[2]))
        if '--ignore-not-found' in rest:
            print('persistentvolumeclaim/' + rest[2] if claim else '')
        elif claim is None:
            sys.exit(1)
        else:
            print(json.dumps(claim))
    elif rest[:2] == ['get', 'pv'] and len(rest) > 2 and not rest[2].startswith('-'):
        volume = s.get('pvs', {}).get(rest[2])
        if volume is None:
            sys.exit(1)
        print(json.dumps(volume))
    elif rest[:2] == ['get', 'pv']:
        print('\n'.join(s.get('handed', [])))
    else:
        sys.exit(2)


def systemctl(s):
    if ARGS[:1] == ['show']:
        print('\n'.join(s.get('unit', ['ActiveState=active', 'ActiveEnterTimestamp=@4102444800'])))
    elif ARGS[:1] != ['restart']:
        sys.exit(2)


def gh(s):
    if ARGS[:2] == ['auth', 'status']:
        # Stands in for the session details gh prints; never shown by the playbook.
        print(SESSION_MARKER)
        print(SESSION_MARKER, file=sys.stderr)
    elif ARGS[:2] == ['issue', 'view']:
        print('\n'.join(s.get('issueLabels', {}).get(ARGS[2], ['ai-sdlc:shadow'])))
    elif ARGS[:2] == ['repo', 'view']:
        if s.get('repoViewError'):
            print(s['repoViewError'], file=sys.stderr)
            sys.exit(1)
        if ARGS[2] not in s.get('repos', []):
            print("GraphQL: Could not resolve to a Repository with the name '%s'." % ARGS[2], file=sys.stderr)
            sys.exit(1)
        print(json.dumps({'name': ARGS[2].split('/', 1)[1]}))
    elif ARGS[:2] == ['issue', 'edit']:
        if '--remove-label' in ARGS and ARGS[2] in s.get('failRemove', []):
            sys.exit(1)
    else:
        sys.exit(2)


def htpasswd(s):
    sys.stdin.read()
    print(ARGS[-1] + ':$2y$10$stubhash')


def python3(s):
    if ARGS[:1] == ['tools/tekton_ci_run.py']:
        # maven-image names the image with --image (its module directory
        # with --module); the other pipelines name the module with --module.
        module = option('--image') or option('--module')
        builds = s.setdefault('imageBuilds', [])
        builds.append(ARGS)
        save(s)
        digest = s.get('imageDigests', {}).get(module, 'sha256:' + '%064x' % len(builds))
        # A passing maven-dependencies fill writes the scenario's files (for
        # example into the Tekton cache directory), as the PipelineRun would.
        if ARGS[1:2] == ['maven-dependencies'] and s.get('buildExit', 0) == 0:
            for path, content in s.get('fillWrites', {}).items():
                os.makedirs(os.path.dirname(path), exist_ok=True)
                with open(path, 'w') as handle:
                    handle.write(content)
        registry = ('image-registry.openshift-image-registry.svc:5000/' + option('--delivery-namespace')
                    if option('--delivery-registry') == 'internal' else 'registry.ai-sdlc-delivery.svc.cluster.local:5000')
        print(json.dumps({'passed': s.get('buildPasses', True), 'commit': option('--revision'),
                          'image': registry + '/' + s.get('imageModule', module) + '@' + digest}))
        sys.exit(s.get('buildExit', 0 if s.get('buildPasses', True) else 1))
        return
    if ARGS[:1] != ['tools/dependency_cache_install.py']:
        os.execv(sys.executable, [sys.executable] + ARGS)
    action = ARGS[1]
    if action in ('key', 'prepare'):
        print(s['dependencyClaim'])
    elif action != 'seal':
        sys.exit(2)


def main():
    if TOOL == 'oc':
        log()
        sys.exit('unexpected oc call')
    if TOOL == 'rm':
        log()
        os.execv(real('rm'), ['rm'] + ARGS)
    if TOOL == 'python3' and ARGS[:1] not in (['tools/dependency_cache_install.py'], ['tools/tekton_ci_run.py']):
        os.execv(sys.executable, [sys.executable] + ARGS)
    # Calls that read standard input log it themselves, once.
    reads_stdin = ((TOOL == 'kubectl' and '-' in ARGS)
                   or (TOOL == 'podman' and (ARGS[:1] == ['login'] or (ARGS[:1] == ['exec'] and 'sh' in ARGS)))
                   or TOOL == 'skopeo')
    if not reads_stdin and (TOOL != 'kubectl' or ARGS[:1] != ['exec'] or '-c' in ARGS):
        log()
    {'podman': podman, 'kind': kind, 'kubectl': kubectl, 'systemctl': systemctl, 'gh': gh,
     'python3': python3, 'htpasswd': htpasswd, 'skopeo': skopeo}[TOOL](load())


if __name__ == '__main__':
    main()
