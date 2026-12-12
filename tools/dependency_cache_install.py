"""Seal a dependency cache into the verifier namespace (verification.dependencies).

Verification pods never get a network. For a manifest that declares
``verification.dependencies`` the runtime mounts, read-only, the sealed cache
claim ``deps-<key>`` in the verifier namespace, where ``key`` covers the image,
the dependencies section and the base tree's dependency-defining files
(``project.Verification.DependencyKey``).

The cache itself is filled by the reviewed ``ai-sdlc-maven-dependencies``
Tekton Task, on the base revision only, with the dependency proxy as its only
reachable host. This operator tool brackets that run:

``key``
    print the claim name for a base revision, computed from ``git archive`` of
    that revision in a local clone (the same bytes as the forge archive the
    runtime reads; never a working tree);
``prepare``
    create the empty work claim ``deps-<key>`` in the CI namespace, to bind as
    the Task's writable ``maven-cache`` workspace;
``seal``
    once no pod uses the work claim any more, hand its volume over to the
    verifier namespace (the standard reclaim-policy and claimRef rebind) as
    ``deps-<key>``, labelled sealed from creation. Nothing that ran with
    network access can write to it afterwards.

``refresh``
    the three steps in one idempotent command, resolving only through the
    repository manager (docs/operations/repository-manager.md): name the key
    of the current base-branch head, prepare the work claim, run the
    maven-dependencies fills (plain, then -browser for a browser module;
    resolution no-tests: the test phase skipped by default, compile and
    package still run what the POM binds) of each module
    with the work claim as the cache, delete each finished run,
    and seal. A rerun skips what is already done: a sealed key, a handed-over
    volume, modules recorded as filled on the work claim. It refuses unless
    the installed maven-dependencies Task carries the repository-manager
    egress label.

``seal`` (and so ``refresh``) patches a PersistentVolume, so it needs a
cluster-admin kubeconfig.
"""
import argparse
import fnmatch
import hashlib
import io
import json
from pathlib import Path
import re
import subprocess
import sys
import tarfile
import time

KEY_VERSION = 'ai-sdlc.dependencies/v1'
CI_NAMESPACE = 'ai-sdlc-ci'
VERIFIER_NAMESPACE = 'ai-sdlc-verifiers'
KEY_ANNOTATION = 'ai-sdlc.io/dependency-key'
STATE_LABEL = 'ai-sdlc.io/dependency-state'
# Struct order of project.Dependencies: the key hashes the same canonical JSON.
FIELDS = ('cachePath', 'keyGlobs', 'overlayPath')
# overlayPath is optional and omitted when empty (omitempty).
REQUIRED_FIELDS = ('cachePath', 'keyGlobs')
PINNED_IMAGE = re.compile(r'[a-z0-9.-]+(:[0-9]{1,5})?(/[a-z0-9._-]+)+@sha256:[a-f0-9]{64}')
KEY = re.compile(r'[a-f0-9]{64}')
REVISION = re.compile(r'[a-f0-9]{40}')
NAMESPACE = re.compile(r'[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?')
SIZE = re.compile(r'[1-9][0-9]{0,3}Gi')
MAX_ARCHIVE_BYTES = 1024 * 1024 * 1024
ACCESS_MODES = ('ReadWriteOnce', 'ReadWriteMany')
RECLAIM_ANNOTATION = 'ai-sdlc.io/original-reclaim-policy'
# The verification sandbox class on kind; on OpenShift --runtime-class names
# the installation's platform class (for example kata), issue #1172.
RUNTIME_CLASS = 'ai-sdlc-offline'
RUNTIME_CLASS_NAME = re.compile(r'[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*')
# project.selectsReactorProjects: Maven launchers by base name, the
# separators a shell script splits on, and the quotes and backslashes it
# removes without splitting (--pro'jects'=a is --projects=a).
MAVEN_PROGRAMS = frozenset(('mvn', 'mvnw', 'mvnd', 'mvn.cmd', 'mvnw.cmd'))
SELECTION_NAMES = frozenset(('pl', 'projects', 'rf', 'resume-from'))
MAVEN_CONFIG = '.mvn/maven.config'
REACTOR_SELECTION = ('verification.command or an analysis command selects Maven reactor projects (%r in %s; '
                     '-pl/--projects or -rf/--resume-from, with one or two dashes), but the '
                     'maven-dependencies task fills the cache per module, from the module directory, so offline Maven '
                     'cannot read the other modules\' import BOMs. Run Maven on each module\'s POM instead, for example '
                     '"mvn -o -f <module>/pom.xml test", or sh -c with one such command per module, and fill the cache '
                     'for each of those modules.')
HOSTNAME = 'kubernetes.io/hostname'


def selection(words):
    """project.firstSelection: the first word that is a reactor selection
    option by its exact name (pl, projects, rf, resume-from), with one or two
    dashes and an optional =value, or None."""
    for w in words:
        if w.startswith('-'):
            name = (w[2:] if w.startswith('--') else w[1:]).split('=', 1)[0]
            if name in SELECTION_NAMES:
                return w
    return None


SHELL_PROGRAMS = frozenset(('sh', 'bash', 'dash', 'ash', 'ksh', 'zsh'))
# project.commandWrappers: each wrapper's short options that take a value,
# and its long options by kind: f(lag), v(alued) or s(plit, env
# --split-string). A long option matches exactly or by a unique prefix.
COMMAND_WRAPPERS = {
    'env': ('uCa', {'argv0': 'v', 'ignore-environment': 'f', 'null': 'f', 'unset': 'v', 'chdir': 'v', 'split-string': 's',
                   'block-signal': 'f', 'default-signal': 'f', 'ignore-signal': 'f', 'list-signal-handling': 'f',
                   'debug': 'f', 'help': 'f', 'version': 'f'}),
    'exec': ('a', {}),
    'command': ('', {}),
    'time': ('fo', {'format': 'v', 'portability': 'f', 'output': 'v', 'append': 'f', 'verbose': 'f', 'quiet': 'f',
                    'help': 'f', 'version': 'f'}),
    'nice': ('n', {'adjustment': 'v', 'help': 'f', 'version': 'f'}),
    'nohup': ('', {'help': 'f', 'version': 'f'}),
    'timeout': ('sk', {'foreground': 'f', 'kill-after': 'v', 'preserve-status': 'f', 'signal': 'v', 'verbose': 'f',
                       'help': 'f', 'version': 'f'}),
    'stdbuf': ('ioe', {'input': 'v', 'output': 'v', 'error': 'v', 'help': 'f', 'version': 'f'}),
}
# project.argumentInjectors: xargs adds arguments from its input.
ARGUMENT_INJECTORS = frozenset(('xargs',))
# project.shellLongValued: the shell's long invocation options that take a value.
SHELL_LONG_VALUED = frozenset(('--rcfile', '--init-file'))
SHELL_RESERVED = frozenset(('!', '{', '}', 'if', 'then', 'elif', 'else', 'fi', 'do', 'done', 'while', 'until'))
ASSIGNMENT = re.compile(r'[A-Za-z_][A-Za-z0-9_]*\+?=')
# project.redirection: an operator with an optional descriptor, and its target.
REDIRECTION = re.compile(r'[0-9]*(>\||&>>?|>>?&?|<<<|<<-?|<>|<&?)(.*)')
MAX_SHELL_DEPTH = 4
UNREADABLE = ('verification.command or an analysis command runs a program the Maven reactor-selection check cannot read '
              '(%r: a shell expansion, a command substitution, env -S, xargs or shells nested more than %d deep). With a '
              'dependencies cache, a program that might run Maven with a selection is refused: name the program '
              'literally, with its arguments as separate words.')


def wrapper_option(wrapper, word):
    """project.wrapperOption: (valued, split) for one wrapper option word;
    a short cluster is read letter by letter, and a letter that takes a value
    takes the rest of the word, or the next word when it is the last; a long
    option matches exactly or by a unique prefix, and =value attaches."""
    short, long = COMMAND_WRAPPERS.get(wrapper, ('', {}))
    if word.startswith('--'):
        name, attached, _ = word[2:].partition('=')
        kind = long_option(long, name)
        if kind == 's':
            return False, True
        return kind == 'v' and not attached, False
    for i, letter in enumerate(word[1:], 1):
        if wrapper == 'env' and letter == 'S':
            return False, True
        if letter in short:
            return i == len(word) - 1, False
    return False, False


def long_option(options, name):
    """project.longOption: the kind of the option name names, exactly or by a
    unique prefix, or None."""
    if name in options or not name:
        return options.get(name)
    matches = [kind for option, kind in options.items() if option.startswith(name)]
    return matches[0] if len(matches) == 1 else None


class Unreadable(ValueError):
    """project.unreadableCommandError: a program the check cannot read."""

    def __init__(self, word):
        super().__init__(UNREADABLE % (word, MAX_SHELL_DEPTH))

def base(word):
    return word.rsplit('/', 1)[-1]


def shell_commands(script):
    """project.shellCommands: a shell script's commands as word lists.
    Unquoted whitespace separates words, unquoted operators end a command
    (but the & or | of a redirection stays in its word, and a # that starts
    a word starts a comment), single quotes keep everything, double quotes keep all but a backslash
    escape, a backslash elsewhere escapes the next character; quotes are
    removed and adjacent parts concatenate. A command substitution ($( or a
    backquote outside single quotes), or an unquoted $'...' or $"...", adds a
    last, unreadable command."""
    commands, current, word, in_word, quote, i = [], [], [], False, '', 0
    substitution = ''

    def substitute(i):
        nonlocal substitution
        if not substitution:
            if script[i] == '`':
                substitution = '`'
            elif script.startswith('$(', i):
                substitution = '$('

    def redirected(i):
        previous = script[i - 1] if in_word and i > 0 else ''
        if script[i] == '&':
            return previous in ('>', '<') or script.startswith('>', i + 1)
        return script[i] == '|' and previous == '>'


    def end_word():
        nonlocal word, in_word
        if in_word:
            current.append(''.join(word))
            word, in_word = [], False

    while i < len(script):
        c = script[i]
        if quote == "'":
            if c == "'":
                quote = ''
            else:
                word.append(c)
        elif quote == '"':
            if c == '"':
                quote = ''
            elif c == '\\' and i + 1 < len(script):
                i += 1
                word.append(script[i])
            else:
                substitute(i)
                word.append(c)
        elif c in '\'"':
            quote, in_word = c, True
        elif c == '\\':
            if i + 1 < len(script):
                i += 1
                if script[i] != '\n':
                    word.append(script[i])
                    in_word = True
        elif c in ' \t':
            end_word()
        elif c == '#' and not in_word:
            # A comment runs to the end of the line.
            while i + 1 < len(script) and script[i + 1] != '\n':
                i += 1
        elif c in '&|' and redirected(i):
            word.append(c)
            in_word = True
        elif c in ';&|()`\n\r':
            substitute(i)
            end_word()
            if current:
                commands.append(current)
                current = []
        else:
            substitute(i)
            # ANSI-C ($'...') and locale ($"...") quoting rewrite their text.
            if c == '$' and script[i + 1:i + 2] in ("'", '"') and not substitution:
                substitution = script[i:i + 2]
            word.append(c)
            in_word = True
        i += 1
    end_word()
    if current:
        commands.append(current)
    if substitution:
        # A command substitution stands as an unreadable command.
        commands.append([substitution])
    return commands


def argv_commands(argv, depth=0):
    """project.argvCommands: the commands an argv runs, at most
    MAX_SHELL_DEPTH scripts deep. Words are taken as they are, except the
    script a shell runs with -c (also combined flags such as -ec, and after a
    '--') or eval runs (its arguments joined by spaces), whose commands are
    split again; a shell's arguments after the script start another command.
    Raises Unreadable for a program the check cannot read."""
    program, _ = command_program(argv)
    if program is None:
        return [argv]
    name = base(argv[program])
    if name in SHELL_PROGRAMS:
        at = shell_script(argv, program)
        if at is None:
            return [argv]
        own, script, rest = argv[:at], argv[at], argv[at + 1:]
    elif name == 'eval':
        own, script, rest = argv[:program + 1], ' '.join(argv[program + 1:]), []
    else:
        return [argv]
    if depth == MAX_SHELL_DEPTH:
        raise Unreadable(argv[program])
    commands = [own]
    for words in shell_commands(script):
        commands += argv_commands(words, depth + 1)
    if rest:
        commands += argv_commands(rest, depth)
    return commands


def shell_script(argv, program):
    """project.shellScript: the index of the script a shell's -c runs, read
    from its invocation options (clusters where each o or O takes the next
    word, long options) up to '--', '-' or the first other word; None for a
    script file or no script."""
    c, i = False, program + 1
    while i < len(argv):
        word = argv[i]
        if word in ('--', '-'):
            return i + 1 if c and i + 1 < len(argv) else None
        if word.startswith('--'):
            i += 2 if word in SHELL_LONG_VALUED else 1
        elif len(word) > 1 and word[0] in '-+':
            for letter in word[1:]:
                if letter == 'c':
                    c = c or word[0] == '-'
                elif letter in 'oO':
                    i += 1
            i += 1
        else:
            return i if c else None
    return None


def command_program(words):
    """project.commandProgram: the index of the program a command runs (its
    first word after assignments, the reserved words that may start a command
    and the wrappers, with their options and a '--' that ends them, the
    values of those that take one and timeout's duration), or None, and the
    assignments before it. Raises Unreadable for a shell expansion ($ or a
    backquote) as the program, env -S, or xargs."""
    prefix, wrapper, valued = [], '', False
    for i, word in enumerate(words):
        if valued:
            valued = False
        elif ASSIGNMENT.match(word):
            prefix.append(word)
        elif REDIRECTION.fullmatch(word):
            # A redirection before the program; without an attached target,
            # the next word is the target.
            valued = REDIRECTION.fullmatch(word).group(2) == ''
        elif not wrapper and not prefix and word in SHELL_RESERVED:
            continue
        elif wrapper and word.startswith('-'):
            valued, split = wrapper_option(wrapper, word)
            if split:
                raise Unreadable(word)
        elif wrapper == 'timeout':
            wrapper = 'timeout-duration'
        elif base(word) in COMMAND_WRAPPERS:
            wrapper = base(word)
        elif '$' in word or '`' in word or base(word) in ARGUMENT_INJECTORS:
            raise Unreadable(word)
        else:
            return i, prefix
    return None, []


def maven_args_assignment(word):
    """project.mavenArgsAssignment: the value of MAVEN_ARGS=v or +=v, or None."""
    for name in ('MAVEN_ARGS=', 'MAVEN_ARGS+='):
        if word.startswith(name):
            return word[len(name):]
    return None


def refuse_reactor_selection(verification, maven_config=None):
    """Refuse what project.selectsReactorProjects refuses, and also a
    selection in the base revision's .mvn/maven.config, which Maven reads
    from the root and the runtime cannot see when it validates a manifest."""
    command = verification.get('command')
    if not isinstance(command, list) or not command or any(not isinstance(a, str) for a in command):
        raise ValueError('verification.command must list its arguments')
    # Analysis commands run offline against the same cache.
    analysis = verification.get('analysis') if isinstance(verification.get('analysis'), dict) else {}
    argvs = [command] + [c for c in analysis.get('commands') or [] if isinstance(c, list)]
    commands = [words for argv in argvs for words in argv_commands([a for a in argv if isinstance(a, str)])]
    maven = False
    for words in commands:
        launcher, _ = command_program(words)
        if launcher is None or base(words[launcher]) not in MAVEN_PROGRAMS:
            continue
        maven = True
        found = selection(words[launcher + 1:])
        if found:
            raise ValueError(REACTOR_SELECTION % (found, 'the command'))
    if not maven:
        return
    for words in commands:
        for w in words:
            value = maven_args_assignment(w)
            found = selection(value.split()) if value is not None else None
            if found:
                raise ValueError(REACTOR_SELECTION % (found, 'a MAVEN_ARGS assignment of the command'))
    env = verification.get('env') if isinstance(verification.get('env'), dict) else {}
    for where, text in (('MAVEN_ARGS', str(env.get('MAVEN_ARGS', ''))),
                        (MAVEN_CONFIG, maven_config.decode('utf-8', 'replace') if maven_config else '')):
        found = selection(text.split())
        if found:
            raise ValueError(REACTOR_SELECTION % (found, where))


def dependencies(manifest):
    """The verification and dependencies sections of a manifest."""
    verification = manifest.get('verification') if isinstance(manifest, dict) else None
    section = verification.get('dependencies') if isinstance(verification, dict) else None
    if (not isinstance(section, dict) or not set(REQUIRED_FIELDS) <= set(section) <= set(FIELDS)
            or section.get('overlayPath', None) == ''):
        raise ValueError('The project manifest declares no complete verification.dependencies section')
    if not PINNED_IMAGE.fullmatch(str(verification.get('image', ''))):
        raise ValueError('verification.dependencies needs a verification image pinned by digest')
    globs = section['keyGlobs']
    if not isinstance(globs, list) or not 0 < len(globs) <= 32 or any(not isinstance(g, str) or not g for g in globs):
        raise ValueError('verification.dependencies.keyGlobs must list one to 32 globs')
    if not isinstance(section['cachePath'], str) or not section['cachePath'].startswith('/'):
        raise ValueError('verification.dependencies.cachePath must be absolute')
    if 'overlayPath' in section:
        overlay, cache = section['overlayPath'], section['cachePath']
        if not isinstance(overlay, str) or not overlay.startswith('/'):
            raise ValueError('verification.dependencies.overlayPath must be absolute')
        # project.Dependencies.validate: neither path is the other or under it.
        if overlay == cache or overlay.startswith(cache + '/') or cache.startswith(overlay + '/'):
            raise ValueError('verification.dependencies.overlayPath must not be cachePath or nested with it')
    refuse_reactor_selection(verification)
    return verification, section


def canonical(section):
    """The section's canonical JSON as Go encodes it (struct order, no HTML
    escaping, U+2028 and U+2029 escaped)."""
    text = json.dumps({name: section[name] for name in FIELDS if name in section}, separators=(',', ':'), ensure_ascii=False)
    return text.replace('\u2028', '\\u2028').replace('\u2029', '\\u2029').encode()


def match_glob(pattern, path):
    """project.matchGlob: '**' matches zero or more whole segments, '*' and '?'
    stay within one segment."""
    parts = path.split('/')
    reach = [True] + [False] * len(parts)
    for segment in pattern.split('/'):
        if segment == '**':
            seen, following = False, []
            for value in reach:
                seen = seen or value
                following.append(seen)
        else:
            following = [False] + [reach[j - 1] and fnmatch.fnmatchcase(parts[j - 1], segment)
                                   for j in range(1, len(parts) + 1)]
        reach = following
    return reach[-1]


def dependency_key(verification, section, files):
    """project.Verification.DependencyKey over {path: bytes}."""
    lines = [KEY_VERSION, 'image ' + verification['image'], 'settings ' + hashlib.sha256(canonical(section)).hexdigest()]
    for path in sorted(files):
        if any(match_glob(g, path) for g in section['keyGlobs']):
            lines.append(hashlib.sha256(files[path]).hexdigest() + '  ' + path)
    return hashlib.sha256(('\n'.join(lines) + '\n').encode()).hexdigest()


def key_files(run, repository, revision, globs):
    """The contents of the key files at revision as the runtime reads them.

    The runtime fetches the forge's archive of the revision, which git archive
    produces: .gitattributes export-ignore, export-subst and end-of-line
    conversion apply. Reading the same git archive output here (with LF line
    endings and no local autocrlf) makes both sides hash the same bytes."""
    if not REVISION.fullmatch(revision):
        raise ValueError('The base revision must be a full commit SHA')
    archive = run(['git', '-c', 'core.autocrlf=false', '-c', 'core.eol=lf', '-C', str(repository), 'archive',
                   '--format=tar', revision], capture_output=True, check=True).stdout
    if len(archive) > MAX_ARCHIVE_BYTES:
        raise ValueError('The base revision archive exceeds its bound')
    files = {}
    with tarfile.open(fileobj=io.BytesIO(archive), mode='r:') as tar:
        for member in tar:
            if member.isfile() and any(match_glob(g, member.name) for g in globs):
                files[member.name] = tar.extractfile(member).read()
    return files


def claim_name(key):
    if not KEY.fullmatch(key):
        raise ValueError('Invalid dependency key')
    return 'deps-' + key


OVERLAY_VERSION = 'ai-sdlc.dependency-overlay/v1'


def overlay_key(base_key, candidate_key):
    """project.DependencyOverlayKey: the per-candidate overlay that serves one
    base cache and one candidate key-file set (epic #1035 step 2 seals it as
    overlay_claim_name(key) in the verifier namespace)."""
    if not KEY.fullmatch(base_key) or not KEY.fullmatch(candidate_key) or base_key == candidate_key:
        raise ValueError('Invalid dependency overlay keys')
    text = OVERLAY_VERSION + '\nbase ' + base_key + '\ncandidate ' + candidate_key + '\n'
    return hashlib.sha256(text.encode()).hexdigest()


def overlay_claim_name(key):
    if not KEY.fullmatch(key):
        raise ValueError('Invalid dependency overlay key')
    return 'deps-overlay-' + key


def revision_key(run, manifest, repository, revision):
    verification, section = dependencies(manifest)
    # Maven reads .mvn/maven.config from the root, so it is read with the key
    # files (dependency_key hashes only the files keyGlobs match).
    files = key_files(run, repository, revision, section['keyGlobs'] + [MAVEN_CONFIG])
    refuse_reactor_selection(verification, files.get(MAVEN_CONFIG))
    return dependency_key(verification, section, files)


def work_claim(key, namespace, size, storage_class=None, access_mode='ReadWriteOnce'):
    """The empty claim the maven-dependencies Task fills. ReadWriteOnce
    suits node-local storage: on a single node, or on a cluster with workers
    where the volume's node affinity keeps every pod that mounts it (the fill
    task and the three concurrent verification runs) on its worker, and seal
    checks that worker can run sandboxed pods. A ReadWriteMany class lets the
    runs attach the sealed volume on any node instead."""
    if (not NAMESPACE.fullmatch(namespace) or namespace == VERIFIER_NAMESPACE or not SIZE.fullmatch(size)
            or access_mode not in ACCESS_MODES):
        raise ValueError('Invalid work namespace, size or access mode')
    claim = {'apiVersion': 'v1', 'kind': 'PersistentVolumeClaim',
             'metadata': {'name': claim_name(key), 'namespace': namespace,
                          'labels': {'app.kubernetes.io/part-of': 'ai-sdlc', STATE_LABEL: 'filling'},
                          'annotations': {KEY_ANNOTATION: key}},
             'spec': {'accessModes': [access_mode], 'resources': {'requests': {'storage': size}}}}
    if storage_class:
        claim['spec']['storageClassName'] = storage_class
    return claim


def sealed_claim(key, volume):
    """The verifier namespace claim that binds the handed-over volume."""
    spec = volume['spec']
    claim = {'apiVersion': 'v1', 'kind': 'PersistentVolumeClaim',
             'metadata': {'name': claim_name(key), 'namespace': VERIFIER_NAMESPACE,
                          'labels': {'app.kubernetes.io/part-of': 'ai-sdlc', STATE_LABEL: 'sealed'},
                          'annotations': {KEY_ANNOTATION: key}},
             'spec': {'accessModes': list(spec['accessModes']), 'volumeName': volume['metadata']['name'],
                      'storageClassName': spec.get('storageClassName', ''),
                      'resources': {'requests': {'storage': spec['capacity']['storage']}}}}
    if not claim['spec']['accessModes'] or any(mode not in ('ReadOnlyMany', 'ReadWriteMany', 'ReadWriteOnce')
                                               for mode in claim['spec']['accessModes']):
        raise ValueError('The cache volume must be ReadWriteOnce, ReadWriteMany or ReadOnlyMany')
    return claim


class Cluster:
    """kubectl for one context; every call is bounded and checked."""

    def __init__(self, run, context):
        if not context or context.startswith('-') or len(context) > 253:
            raise ValueError('Invalid kubectl context')
        self.run, self.context = run, context

    def kubectl(self, *args, input=None, check=True):
        return self.run(['kubectl', '--context', self.context, '--request-timeout=30s', *args],
                        input=input, capture_output=True, check=check)

    def get(self, kind, name, namespace=None):
        args = ['get', kind, name, '-o', 'json'] + (['-n', namespace] if namespace else [])
        result = self.kubectl(*args, check=False)
        return json.loads(result.stdout) if result.returncode == 0 else None

    def create(self, objects):
        self.kubectl('create', '-f', '-', input=json.dumps({'apiVersion': 'v1', 'kind': 'List', 'items': objects}).encode())

    def wait(self, predicate, what, seconds, sleep=time.sleep):
        for _ in range(seconds):
            value = predicate()
            if value:
                return value
            sleep(1)
        raise RuntimeError('Timed out waiting for ' + what)


def prepare(cluster, key, namespace=CI_NAMESPACE, size='8Gi', storage_class=None, access_mode='ReadWriteOnce'):
    """Create the work claim; refuse when a sealed cache already exists."""
    name = claim_name(key)
    claim = work_claim(key, namespace, size, storage_class, access_mode)
    if cluster.get('pvc', name, VERIFIER_NAMESPACE):
        raise ValueError('The cache %s is already sealed' % name)
    if not cluster.get('pvc', name, namespace):
        cluster.create([claim])
    return name


def handed_volume(cluster, key):
    """The volume a seal of key has already retained, wherever its claimRef
    points (the work claim, or the not yet created sealed claim)."""
    volumes = json.loads(cluster.kubectl('get', 'pv', '-o', 'json').stdout).get('items', [])
    found = [v for v in volumes if v['metadata'].get('annotations', {}).get(KEY_ANNOTATION) == key]
    if len(found) > 1:
        raise RuntimeError('More than one volume is marked for this key')
    return found[0] if found else None


def retain(cluster, volume_name, key, attempts=5):
    """Record the key and the original reclaim policy and retain the volume
    in one patch that applies only to the version just read. A concurrent
    seal that got there first is detected on reread, so the recorded policy
    is always the volume's original one and deleting the work claim can never
    delete the cache."""
    for _ in range(attempts):
        volume = cluster.get('pv', volume_name)
        if not volume:
            raise RuntimeError('The work claim volume is missing')
        annotations = dict(volume['metadata'].get('annotations') or {})
        if annotations.get(KEY_ANNOTATION) == key and annotations.get(RECLAIM_ANNOTATION):
            return volume
        if annotations.get(KEY_ANNOTATION) or annotations.get(RECLAIM_ANNOTATION):
            raise RuntimeError('Volume %s carries another seal' % volume_name)
        annotations.update({KEY_ANNOTATION: key, RECLAIM_ANNOTATION: volume['spec'].get('persistentVolumeReclaimPolicy', 'Delete')})
        patch = [{'op': 'test', 'path': '/metadata/resourceVersion', 'value': volume['metadata']['resourceVersion']},
                 {'op': 'add', 'path': '/metadata/annotations', 'value': annotations},
                 {'op': 'replace', 'path': '/spec/persistentVolumeReclaimPolicy', 'value': 'Retain'}]
        if cluster.kubectl('patch', 'pv', volume_name, '--type', 'json', '-p', json.dumps(patch), check=False).returncode == 0:
            return cluster.get('pv', volume_name) or volume
    raise RuntimeError('Volume %s kept changing; rerun seal' % volume_name)


def finish(cluster, key, volume_name, sleep):
    """Wait for the sealed claim to bind, check it, and restore the volume's
    original reclaim policy."""
    name = claim_name(key)
    claim = cluster.wait(lambda: (lambda c: c if c and c['status'].get('phase') == 'Bound' else None)(
        cluster.get('pvc', name, VERIFIER_NAMESPACE)), 'the sealed claim to bind', 120, sleep)
    if (claim['metadata'].get('annotations', {}).get(KEY_ANNOTATION) != key
            or claim['metadata'].get('labels', {}).get(STATE_LABEL) != 'sealed'
            or claim['spec'].get('volumeName') != volume_name):
        raise RuntimeError('The claim %s/%s is not the sealed cache of this key' % (VERIFIER_NAMESPACE, name))
    volume = cluster.get('pv', volume_name)
    if volume is None:
        # Without a confirmed read the original policy may still be pending;
        # fail so a rerun finishes the restoration.
        raise RuntimeError('Could not read volume %s; rerun seal to finish' % volume_name)
    annotations = volume.get('metadata', {}).get('annotations') or {}
    if RECLAIM_ANNOTATION in annotations or KEY_ANNOTATION in annotations:
        # Restore the original policy and drop the seal's markers, so a volume
        # that later outlives its claim (an original Retain) is never taken
        # for an interrupted seal.
        patch = {'metadata': {'annotations': {RECLAIM_ANNOTATION: None, KEY_ANNOTATION: None}}}
        if annotations.get(RECLAIM_ANNOTATION):
            patch['spec'] = {'persistentVolumeReclaimPolicy': annotations[RECLAIM_ANNOTATION]}
        cluster.kubectl('patch', 'pv', volume_name, '--type', 'merge', '-p', json.dumps(patch))
    return name


def volume_nodes(volume):
    """Hostnames a node-local volume is bound to (its required node
    affinity), or None for a volume reachable from any node."""
    terms = (((volume.get('spec') or {}).get('nodeAffinity') or {}).get('required') or {}).get('nodeSelectorTerms') or []
    if not terms:
        return None
    hosts = set()
    for term in terms:
        expressions = term.get('matchExpressions') or []
        if term.get('matchFields') or not expressions or any(
                e.get('key') != HOSTNAME or e.get('operator') != 'In' for e in expressions):
            raise RuntimeError('The cache volume has a node affinity this tool cannot check')
        # Expressions of one term are ANDed; terms are ORed.
        term_hosts = None
        for expression in expressions:
            values = set(expression.get('values') or [])
            term_hosts = values if term_hosts is None else term_hosts & values
        hosts.update(term_hosts or set())
    return sorted(hosts)


def require_sandbox_node(cluster, volume, runtime_class=RUNTIME_CLASS):
    """The verification runs that mount the sealed claim use the sandbox
    RuntimeClass (ai-sdlc-offline on kind, the installation's class on
    OpenShift). A node-local volume (local-path, ReadWriteOnce) draws every
    pod that mounts it to its node through the volume's node affinity, so all
    three concurrent runs (baseline, cross, candidate) land there. On a
    cluster with workers the RuntimeClass schedules only onto prepared nodes;
    a volume filled anywhere else would leave every verification of the key
    pending, so it is refused before the hand-over."""
    # A checked read: an API failure must not look like an unrestricted class.
    result = cluster.kubectl('get', 'runtimeclass', runtime_class, '--ignore-not-found', '-o', 'json', check=False)
    if result.returncode != 0:
        raise RuntimeError('Cannot read RuntimeClass %s; refusing to hand over the cache' % runtime_class)
    runtime = json.loads(result.stdout) if result.stdout.strip() else None
    selector = ((runtime or {}).get('scheduling') or {}).get('nodeSelector') or {}
    hosts = volume_nodes(volume)
    if not selector or hosts is None:
        return None
    for host in hosts:
        labels = ((cluster.get('node', host) or {}).get('metadata') or {}).get('labels') or {}
        if all(labels.get(k) == v for k, v in selector.items()):
            return host
    raise RuntimeError('The cache volume is bound to %s, where sandboxed verification pods cannot run; fill it '
                       'with a Tekton run on a sandbox node' % ', '.join(hosts))


def seal(cluster, key, namespace=CI_NAMESPACE, sleep=time.sleep, runtime_class=RUNTIME_CLASS):
    """Move the filled volume from the work claim to the sealed verifier claim.

    Each step is recorded on the volume (the key and the original reclaim
    policy as annotations) before the next one, so a rerun resumes from any
    interruption and finishes by checking the sealed claim and restoring the
    original policy."""
    name = claim_name(key)
    if not NAMESPACE.fullmatch(namespace) or namespace == VERIFIER_NAMESPACE:
        raise ValueError('Invalid work namespace')
    sealed = cluster.get('pvc', name, VERIFIER_NAMESPACE)
    if sealed:
        if not sealed['spec'].get('volumeName'):
            raise RuntimeError('The claim %s/%s is not bound to a volume' % (VERIFIER_NAMESPACE, name))
        return finish(cluster, key, sealed['spec']['volumeName'], sleep)
    volume = handed_volume(cluster, key)
    work = cluster.get('pvc', name, namespace)
    if work:
        if (work['status'].get('phase') != 'Bound' or work['metadata'].get('annotations', {}).get(KEY_ANNOTATION) != key
                or work['metadata'].get('labels', {}).get(STATE_LABEL) != 'filling'
                or (volume is not None and work['spec'].get('volumeName') != volume['metadata']['name'])):
            raise RuntimeError('No bound work claim %s/%s for this key' % (namespace, name))
        pods = json.loads(cluster.kubectl('get', 'pods', '-n', namespace, '-o', 'json').stdout).get('items', [])
        mounting = [p for p in pods if any(v.get('persistentVolumeClaim', {}).get('claimName') == name
                                           for v in p.get('spec', {}).get('volumes', []))]
        if any(p.get('status', {}).get('phase') not in ('Succeeded', 'Failed') for p in mounting):
            raise RuntimeError('A pod still uses %s; seal it after the dependency task has finished' % name)
        if mounting:
            # PVC protection keeps a claim that a finished pod still
            # references from being deleted, so the hand-over would hang.
            raise RuntimeError('Finished pods still reference %s (%s); delete them (for a Tekton run, delete its '
                               'PipelineRun) and rerun seal'
                               % (name, ', '.join(sorted(p.get('metadata', {}).get('name', '?') for p in mounting))))
    elif volume is None:
        raise RuntimeError('No bound work claim %s/%s for this key' % (namespace, name))
    require_sandbox_node(cluster, volume or cluster.get('pv', work['spec']['volumeName']) or {}, runtime_class)
    if volume is None:
        volume = retain(cluster, work['spec']['volumeName'], key)
    volume_name = volume['metadata']['name']
    if cluster.get('pvc', name, namespace):
        cluster.kubectl('delete', 'pvc', name, '-n', namespace, '--wait=false')
        cluster.wait(lambda: cluster.get('pvc', name, namespace) is None, 'the work claim to be deleted', 300, sleep)
    volume = cluster.get('pv', volume_name)
    reference = volume['spec'].get('claimRef') or {}
    if (reference.get('namespace'), reference.get('name')) != (VERIFIER_NAMESPACE, name):
        cluster.wait(lambda: (lambda v: v if v and v['status'].get('phase') == 'Released' else None)(cluster.get('pv', volume_name)),
                     'the volume to be released', 120, sleep)
        cluster.kubectl('patch', 'pv', volume_name, '--type', 'json', '-p', json.dumps([
            {'op': 'replace', 'path': '/spec/claimRef', 'value': {'apiVersion': 'v1', 'kind': 'PersistentVolumeClaim',
                                                                    'namespace': VERIFIER_NAMESPACE, 'name': name}}]))
    cluster.create([sealed_claim(key, volume)])
    return finish(cluster, key, volume_name, sleep)


FILLED_ANNOTATION = 'ai-sdlc.io/dependency-filled'
REPOSITORY_MANAGER_EGRESS = 'repository-manager'


def require_repository_manager_task(cluster):
    """refresh resolves only through the repository manager: the installed
    maven-dependencies Task must carry its egress label (the installer
    applies it so with --repository-manager*)."""
    task = cluster.get('task.tekton.dev', 'maven-dependencies', CI_NAMESPACE)
    label = ((task or {}).get('metadata', {}).get('labels') or {}).get('ai-sdlc.io/ci-egress')
    if label != REPOSITORY_MANAGER_EGRESS:
        raise ValueError('The installed maven-dependencies Task does not resolve through a repository manager '
                         '(egress label %r); install with --repository-manager nexus or --repository-manager-url and '
                         '--tekton-ci, or fill the work claim by hand (docs/operations/dependency-cache.md)' % label)


def filled_modules(cluster, key):
    claim = cluster.get('pvc', claim_name(key), CI_NAMESPACE) or {}
    value = (claim.get('metadata', {}).get('annotations') or {}).get(FILLED_ANNOTATION, '')
    return [m for m in value.split(',') if m]


def record_filled(cluster, key, modules):
    patch = {'metadata': {'annotations': {FILLED_ANNOTATION: ','.join(modules)}}}
    cluster.kubectl('patch', 'pvc', claim_name(key), '-n', CI_NAMESPACE, '--type', 'merge',
                    '-p', json.dumps(patch))


def fill_name(key, module, browser):
    """The deterministic name of one fill of a work claim: a rerun after an
    interruption finds the run it may have left instead of starting another
    writer of the same claim."""
    return 'deps-fill-%s-%s-%s' % (key[:16], hashlib.sha256(module.encode()).hexdigest()[:8], 'b' if browser else 'p')


def fill_runs(catalog, revision, module, key, allow_unverified=False):
    """The PipelineRuns that fill one module into the work claim: the plain
    pipeline, then the -browser variant for a browser module, as
    tools/tekton_ci_run.py render_runs orders them."""
    import tekton_ci_run
    entry = tekton_ci_run.module_entry(catalog, module, allow_unverified)
    variants = [False, True] if entry.get('browser', False) else [False]
    runs = []
    for browser in variants:
        # no-tests: the build with the test phase skipped by default, then
        # explicit resolution of the test-time artifacts; what the POM binds
        # to compile and package still runs (task-maven-dependencies.yaml).
        rendered = tekton_ci_run.maven_dependencies(catalog['repository'], revision, module, entry['services'],
                                                    entry['mavenArgs'], browser=browser, claim=claim_name(key),
                                                    resolution='no-tests')
        metadata = rendered['metadata']
        metadata.pop('generateName', None)
        metadata['name'] = fill_name(key, module, browser)
        runs.append(rendered)
    return runs


def delete_fill(cluster, name):
    """Delete a fill and wait for its pods (foreground cascade), confirmed by
    a read; a fill that cannot be confirmed gone is reported, never assumed."""
    result = cluster.kubectl('delete', 'pipelinerun.tekton.dev', name, '-n', CI_NAMESPACE, '--cascade=foreground',
                             '--wait=true', '--timeout=300s', '--ignore-not-found', check=False)
    if result.returncode != 0 or cluster.get('pipelinerun.tekton.dev', name, CI_NAMESPACE) is not None:
        raise RuntimeError('Could not confirm that the fill %s/%s and its pods are deleted; delete it before rerunning '
                           'refresh' % (CI_NAMESPACE, name))


def owned_fill(current, rendered, revision):
    """A found run is this fill when it runs the same pipeline at the same
    revision into the same claim."""
    spec = current.get('spec') or {}
    params = {p.get('name'): p.get('value') for p in spec.get('params') or []}
    claims = [w.get('persistentVolumeClaim', {}).get('claimName') for w in spec.get('workspaces') or []]
    return ((spec.get('pipelineRef') or {}).get('name') == rendered['spec']['pipelineRef']['name']
            and params.get('revision') == revision
            and rendered['spec']['workspaces'][1]['persistentVolumeClaim']['claimName'] in claims)


def run_fill(cluster, rendered, revision, seconds, sleep=time.sleep):
    """Create one fill under its deterministic name (or adopt the one an
    interrupted refresh left; a leftover of another revision is deleted
    first), wait for it, delete it with its pods (which would otherwise keep
    the work claim from being handed over), and return its bounded
    observation."""
    import tekton_ci_run
    name = rendered['metadata']['name']
    if not re.fullmatch(r'[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?', name):
        raise RuntimeError('Unexpected PipelineRun name')
    current = cluster.get('pipelinerun.tekton.dev', name, CI_NAMESPACE)
    if current is not None and not owned_fill(current, rendered, revision):
        delete_fill(cluster, name)
        current = None
    if current is None:
        cluster.kubectl('create', '-f', '-', input=json.dumps(rendered).encode())
    observed = None
    for _ in range(max(1, seconds // 10)):
        current = cluster.get('pipelinerun.tekton.dev', name, CI_NAMESPACE)
        if current is not None:
            observed = tekton_ci_run.summarize(current)
            if observed['succeeded'] is not None:
                break
        sleep(10)
    else:
        # Leave nothing running unobserved with network access: cancel, then
        # delete, and say exactly what could not be confirmed.
        cancelled = cluster.kubectl('patch', 'pipelinerun.tekton.dev', name, '-n', CI_NAMESPACE, '--type', 'merge',
                                    '-p', '{"spec":{"status":"Cancelled"}}', check=False).returncode == 0
        try:
            delete_fill(cluster, name)
        except RuntimeError as error:
            raise RuntimeError('The fill %s did not finish within %d seconds; cancellation %s; %s'
                               % (name, seconds, 'requested' if cancelled else 'was REFUSED', error)) from None
        raise RuntimeError('The fill %s did not finish within %d seconds; it was %s and deleted with its pods'
                           % (name, seconds, 'cancelled' if cancelled else 'deleted (cancellation refused)'))
    observed['passed'] = tekton_ci_run.passed(observed, revision)
    delete_fill(cluster, name)
    return observed


def refresh(cluster, key, catalog, revision, modules, size='8Gi', storage_class=None, access_mode='ReadWriteOnce',
            seconds=3600, allow_unverified=False, sleep=time.sleep, runtime_class=RUNTIME_CLASS):
    """prepare, fill every module through the repository manager, seal; each
    step is skipped when a previous run already did it."""
    name = claim_name(key)
    report = {'claim': VERIFIER_NAMESPACE + '/' + name, 'revision': revision, 'fills': []}
    sealed = cluster.get('pvc', name, VERIFIER_NAMESPACE)
    if sealed is None and handed_volume(cluster, key) is None:
        require_repository_manager_task(cluster)
        # Render every run before any effect: an unknown module stops here.
        runs = {module: fill_runs(catalog, revision, module, key, allow_unverified) for module in modules}
        prepare(cluster, key, CI_NAMESPACE, size, storage_class, access_mode)
        cluster.wait(lambda: (lambda c: c if c and c['metadata'].get('annotations', {}).get(KEY_ANNOTATION) == key else None)(
            cluster.get('pvc', name, CI_NAMESPACE)), 'the work claim', 60, sleep)
        done = filled_modules(cluster, key)
        for module in modules:
            if module in done:
                report['fills'].append({'module': module, 'skipped': 'already filled'})
                continue
            for rendered in runs[module]:
                observed = run_fill(cluster, rendered, revision, seconds, sleep)
                report['fills'].append(dict(observed, module=module))
                if not observed['passed']:
                    raise RuntimeError('The fill of %s did not pass (%s); nothing was sealed, rerun refresh after fixing it'
                                       % (module, observed.get('reason')))
            done.append(module)
            record_filled(cluster, key, done)
    report['sealed'] = seal(cluster, key, CI_NAMESPACE, sleep, runtime_class)
    return report


def main(argv=None, run=subprocess.run):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument('action', choices=('key', 'prepare', 'seal', 'refresh'))
    parser.add_argument('--project-manifest', type=Path, required=True)
    parser.add_argument('--source', type=Path, required=True, help='a local clone that contains the base revision')
    parser.add_argument('--revision', help='the base revision (full commit SHA); refresh defaults to, and requires, '
                                           'the current base-branch head')
    parser.add_argument('--project', type=Path, help='refresh: the Tekton CI project catalog (base branch, module '
                                                     'services, Maven arguments and browser variant)')
    parser.add_argument('--module', action='append', help='refresh: a catalog module the verification command builds '
                                                          '(repeatable; default: the manifest tekton.modules)')
    parser.add_argument('--allow-unverified', action='store_true', help='refresh: fill a catalog module whose status is unverified')
    parser.add_argument('--wait', type=int, default=3600, metavar='SECONDS', help='refresh: bound of each fill (default %(default)s)')
    parser.add_argument('--context', help='kubectl context of the installation cluster (prepare, seal)')
    parser.add_argument('--namespace', default=CI_NAMESPACE, help='namespace of the work claim (default %(default)s)')
    parser.add_argument('--size', default='8Gi', help='work claim size (prepare; default %(default)s)')
    parser.add_argument('--storage-class', help='StorageClass of the work claim (prepare; default: the cluster default)')
    parser.add_argument('--access-mode', choices=ACCESS_MODES, default='ReadWriteOnce',
                        help='work claim access mode (prepare): ReadWriteOnce with node-local storage whose volumes '
                             'carry node affinity (for example local-path) keeps the fill and every verification run on '
                             'the volume\'s node, and seal checks that node can run sandboxed pods; multi-node block '
                             'storage without that affinity fails with Multi-Attach errors; ReadWriteMany lets them use '
                             'any node (default %(default)s)')
    parser.add_argument('--runtime-class', default=RUNTIME_CLASS,
                        help='sandbox RuntimeClass of the verification pods (seal, refresh): the installation\'s '
                             '--runtime-class on OpenShift, for example kata (default %(default)s)')
    args = parser.parse_args(argv)
    if len(args.runtime_class) > 253 or not RUNTIME_CLASS_NAME.fullmatch(args.runtime_class):
        raise ValueError('Invalid --runtime-class')
    raw = args.project_manifest.read_bytes()
    if len(raw) > 16384:
        raise ValueError('Project manifest exceeds 16 KiB')
    manifest = json.loads(raw)
    catalog = None
    if args.action == 'refresh':
        import tekton_ci_run
        if args.project is None or not 60 <= args.wait <= 7200 or args.namespace != CI_NAMESPACE:
            raise ValueError('refresh needs --project, a --wait of 60 to 7200 seconds and the %s namespace' % CI_NAMESPACE)
        catalog = tekton_ci_run.load_project(args.project)
        if catalog['repository'].lower() != str(manifest.get('repository', '')).lower():
            raise ValueError('The project catalog names another repository than the manifest')
        # The fill runs the base code with network access (to the manager
        # only): the current base-branch head, as tekton_ci_run requires.
        head = tekton_ci_run.base_head(catalog['repository'], catalog['baseBranch'])
        if args.revision not in (None, head):
            raise ValueError('refresh fills the current base-branch head only')
        args.revision = head
        args.module = args.module or sorted(((manifest.get('tekton') or {}).get('modules') or {}))
        if not args.module or len(args.module) != len(set(args.module)):
            raise ValueError('refresh needs one or more distinct --module (or manifest tekton.modules)')
    if not args.revision:
        raise ValueError('--revision is required')
    key = revision_key(run, manifest, args.source, args.revision)
    if args.action == 'key':
        print(claim_name(key))
        return 0
    cluster = Cluster(run, args.context or '')
    if args.action == 'prepare':
        print(prepare(cluster, key, args.namespace, args.size, args.storage_class, args.access_mode))
    elif args.action == 'refresh':
        print(json.dumps(refresh(cluster, key, catalog, args.revision, args.module, args.size, args.storage_class,
                                 args.access_mode, args.wait, args.allow_unverified,
                                 runtime_class=args.runtime_class), indent=2))
    else:
        print(seal(cluster, key, args.namespace, runtime_class=args.runtime_class))
    return 0


if __name__ == '__main__':
    sys.exit(main())
