"""One stub for the host tools the playbooks call (podman, kind, kubectl,
systemctl, gh, rm, python3), selected by its file name.

The test copies this file under each tool name with an absolute interpreter
line. STUB_SCENARIO names a JSON file describing the fake host; every call
is appended to STUB_CALLS as one JSON line ({"tool", "argv", "stdin"}).
rm and python3 pass through to the real tools after logging, except for
python3 tools/dependency_cache_install.py, which the scenario answers. gh repo
view finds the repositories listed in the scenario's repos.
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


def python3(s):
    if ARGS[:1] != ['tools/dependency_cache_install.py']:
        os.execv(sys.executable, [sys.executable] + ARGS)
    action = ARGS[1]
    if action in ('key', 'prepare'):
        print(s['dependencyClaim'])
    elif action != 'seal':
        sys.exit(2)


def main():
    if TOOL == 'rm':
        log()
        os.execv(real('rm'), ['rm'] + ARGS)
    if TOOL == 'python3' and ARGS[:1] != ['tools/dependency_cache_install.py']:
        os.execv(sys.executable, [sys.executable] + ARGS)
    if TOOL != 'kubectl' or ARGS[:1] != ['exec'] or '-c' in ARGS:
        log()
    {'podman': podman, 'kind': kind, 'kubectl': kubectl, 'systemctl': systemctl, 'gh': gh,
     'python3': python3}[TOOL](load())


if __name__ == '__main__':
    main()
