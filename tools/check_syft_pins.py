#!/usr/bin/env python3
"""Fail when CI installs or runs Syft other than through its pin (issue #1824).

``anchore/sbom-action`` downloaded the Syft installer script and the release
at run time, and GitHub's 403 and 503 answers failed image builds. CI now
installs Syft only with tools/ci_install_syft.py: one checksum-pinned release
asset, a bounded retry within a total deadline, and ``$RUNNER_TEMP/bin`` on
``PATH``. That file is the only Syft pin, so workflows cannot drift apart.

Structural rules. They cover every workflow in .github/workflows, every
composite action under .github/actions, and every local action a workflow or
action names (``uses: ./path``), wherever it lives. Each file is parsed as
YAML (PyYAML, safe loader, duplicate keys refused). Quoted keys, folded and
literal scalars, flow collections, anchors and escapes therefore read as
GitHub reads them.

1. No ``uses:`` whose reference mentions ``syft`` or ``sbom-action``: such
   actions fetch Syft at run time.
2. Every decoded string that mentions Syft (``sbom-action``,
   ``anchore/syft`` or the word ``syft``) must sit where this check
   understands it: a ``name:``, a step's ``run:`` script (rule 3) or a
   ``uses:`` (rule 1). A mention anywhere else is reported (fail closed), for
   example in ``env:``, ``with:``, ``if:`` or a key. A file that is not valid
   YAML, is not UTF-8, or does not have the shape of a workflow or action is
   reported too.
3. A step whose ``run:`` script mentions the word ``syft`` (shell comments
   excluded) must follow, in the same job, a credited installer step. A
   credited step:
   - has the script ``python3 tools/ci_install_syft.py`` and nothing else, so
     there is no pipe, no ``set +e`` and nothing after it;
   - has keys only from ``name``, ``id``, ``run``, ``if``,
     ``timeout-minutes`` and ``shell``, with no ``env``,
     ``working-directory`` or ``continue-on-error``;
   - runs in a shell that is bash or sh (its own, the job's and the
     workflow's ``defaults.run``), with no default ``working-directory``;
   - inherits no workflow or job ``env`` that changes how Python or the shell
     starts (``PYTHON*``, ``PATH``, ``BASH_ENV``, ``ENV``, ``LD_*``,
     ``GITHUB_PATH``, ``RUNNER_TEMP``);
   - has either no ``if:``, or the same ``if:`` as the syft step in a small
     allowlisted grammar. The grammar allows string-literal comparisons
     (``==``, ``!=``) and ``startsWith``/``endsWith``/``contains`` over
     run-constant fields (``github.event_name``, ``ref``, ``ref_name``,
     ``base_ref``, ``head_ref``, ``repository``, ``workflow``, ``job``,
     ``sha``, ``github.event.*``, ``matrix.*``, ``inputs.*``, ``vars.*``),
     joined with ``&&``, ``||``, ``!`` and parentheses. Anything else is not
     credited: ``success()``, ``steps.*``, ``env.*``, ``needs.*``, other
     functions, other ``github.*`` fields.

   The syft step itself:
   - has no ``always``, ``failure``, ``cancelled`` or ``success`` in its
     ``if:`` (outside string literals), whether or not the install has an
     ``if:``, so a failed or skipped install skips it (implicit success());
   - runs ``syft`` from ``PATH`` or as ``$RUNNER_TEMP/bin/syft``, never another
     path, and assigns no ``PATH`` and sets no ``PATH``/loader variable in
     ``env:``;
   - follows no step in the same job that writes ``GITHUB_PATH``, or
     ``PATH``/``LD_*`` to ``GITHUB_ENV``, and has a covering install with no
     action step after it (an action may add to ``PATH``). A covering
     install has no ``if:`` or the syft step's ``if:``; ``if:`` texts are
     compared as token sequences, so spaces inside string literals count.

   The installer's ``GITHUB_PATH`` entry reaches only later steps, so a
   ``syft`` in the installer's own step is not covered. Without these rules,
   a skipped or soft-failed install would let a job run an unpinned ``syft``
   from the runner image.

Text rules. They apply to the files above and also, repository-wide, to every
``*.sh``, ``*.py``, ``Makefile``, ``*.mk`` and Taskfile, to executable
extensionless scripts under .github and tools, and to the Dockerfile of every
local docker action. The installer, this check and their two test files are
exempt. Comments count.

4. No Syft download outside the installer:
   - a ``github.com/<owner>/syft`` or ``raw.githubusercontent.com/<owner>/syft``
     URL;
   - the Anchore installer host;
   - a ``syft_<anything>_<os>_`` asset name;
   - a package-manager install of syft (``brew``, ``apt``, ``snap``, ``apk``,
     ``dnf``, ``yum``, ``choco``, ``scoop``, ``nix``, ``go``, ``pip``, ...).
5. No second pin: no ``SYFT_VERSION``, ``SYFT_URL`` or ``SYFT_*SHA256`` name
   (an assignment, a dict key, an env name) and no copy of either installer
   digest outside the installer.
6. An ``anchore/syft`` container image carries an ``@sha256:`` digest.
7. No syft run outside a workflow step: whatever calls a script, this check
   cannot establish that a credited install ran first, so a script may not
   run syft. In shell, make and task files, Dockerfiles and executable
   scripts, any word ``syft`` outside comments is refused, except in a
   digest-pinned ``anchore/syft`` image reference. In Python, a
   process call whose first argument names syft (``subprocess.*``,
   ``Popen``, ``check_output``, ``check_call``, ``run``, ``os.system``,
   ``os.exec*``, ``os.spawn*``, ``shutil.which``) is refused. Residual:
   Python that builds a syft command at run time (a shell string, a
   variable) is not recognized; Python data that merely names syft (SBOM
   fields) stays allowed.

The installer's own pin is checked as well: SYFT_URL is the linux amd64
archive of SYFT_VERSION's release tag on github.com, and both digests are
64-digit SHA-256 hex.

PyYAML is required. Without it, every structural file is reported, so the
check fails closed. CI installs it hash-pinned from
tools/chart-test-requirements.txt. No network access. Exit status 1 lists
every finding.
"""
import argparse
import os
from pathlib import Path
import re
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
import ci_text  # noqa: E402

try:
    import yaml
except ImportError:  # exercised by test_missing_pyyaml_fails_closed
    yaml = None

ROOT = Path(__file__).resolve().parents[1]
INSTALLER = 'tools/ci_install_syft.py'
INSTALL_SCRIPT = 'python3 ' + INSTALLER
# Files that hold or test the pin and the download shapes on purpose.
TEXT_EXEMPT = {INSTALLER, 'tools/check_syft_pins.py', 'tools/test_check_syft_pins.py', 'tools/test_ci_install_syft.py'}
SKIP_DIRS = {'.git', 'node_modules', '__pycache__', '.venv'}

MENTION = re.compile(r'sbom-action|anchore/syft|(?<![\w.-])syft(?![\w-])', re.I)
ACTION_FETCHES_SYFT = re.compile(r'syft|sbom-action', re.I)
SYFT_WORD = re.compile(r'(?<![\w.-])syft(?![\w-])', re.I)
SYFT_DOWNLOAD = re.compile(
    r'(?:github\.com|githubusercontent\.com)/[^\s/\'"]+/syft(?![\w.-])'
    r'|get\.anchore\.io'
    r'|syft_[^\s/\'"]*_(?:linux|darwin|windows|freebsd|netbsd|openbsd)_'
    r'|\b(?:brew|apt|apt-get|aptitude|snap|apk|yum|dnf|zypper|pacman|choco|scoop|port|nix-env|nix|pkg|pip3?|pipx|go)'
    r'\b[^\n;|&]*?(?:\binstall\b|\badd\b|\s-S\b)[^\n;|&]*?(?<![\w./-])syft(?![\w-])', re.I)
SECOND_PIN = re.compile(r'\bSYFT_(?:VERSION|URL|\w*SHA256)\b')
SYFT_IMAGE = re.compile(r'(?<![\w./-])(?:[\w.-]+\.[a-z]{2,}(?::\d+)?/)?anchore/syft(?![\w/-])([:@][\w.:@-]*)?', re.I)
DIGEST = re.compile(r'@sha256:[0-9a-f]{64}$')
SHA256 = re.compile(r'[0-9a-f]{64}')
INSTALL_KEYS = {'name', 'id', 'run', 'if', 'timeout-minutes', 'shell'}
POSIX_SHELLS = {'bash', 'sh'}
UNSAFE_ENV = re.compile(r'^(?:PYTHON\w*|PATH|BASH_ENV|ENV|LD_\w+|GITHUB_PATH|RUNNER_TEMP)$')
# The if: grammar an install step may share with its syft step: fields whose
# value is fixed for the whole run, string literals, three pure functions,
# ==, !=, &&, || and ! (audit round 2). Anything else is not credited.
STABLE_FIELDS = {'github.event_name', 'github.ref', 'github.ref_name', 'github.base_ref', 'github.head_ref',
                 'github.repository', 'github.workflow', 'github.job', 'github.sha'}
STABLE_FIELD_PREFIXES = ('github.event.', 'matrix.', 'inputs.', 'vars.')
STABLE_FUNCTIONS = {'startsWith', 'endsWith', 'contains'}
CONDITION_TOKEN = re.compile(r"\s*(?:(?P<string>'(?:[^']|'')*')|(?P<op>==|!=|&&|\|\||!|\(|\)|,)"
                             r"|(?P<name>[A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_-]*)*))")
# A status function or word in a syft step's if: can run it after the install failed.
STATUS_WORD = re.compile(r'\b(?:always|failure|cancelled|success)\b', re.I)
# The only path spelling of the installed binary a syft step may use.
INSTALLED_PATHS = {'$RUNNER_TEMP/bin/syft', '${RUNNER_TEMP}/bin/syft'}
SYFT_PATH = re.compile(r'[^\s;&|()<>\'"`]*/syft(?![\w-])', re.I)
PATH_ASSIGNMENT = re.compile(r'(?<![\w$])PATH=')
PATH_WRITE = re.compile(r'GITHUB_PATH|GITHUB_ENV[\s\S]*\b(?:PATH|LD_\w+)\b|\b(?:PATH|LD_\w+)\b[\s\S]*GITHUB_ENV')


if yaml is not None:
    class _UniqueKeyLoader(yaml.SafeLoader):
        """SafeLoader that refuses duplicate mapping keys (the last would win silently)."""

    def _construct_mapping(loader, node, deep=False):
        keys = set()
        for key_node, _ in node.value:
            key = loader.construct_object(key_node, deep=deep)
            try:
                duplicate = key in keys
            except TypeError:
                raise yaml.constructor.ConstructorError(None, None, 'unhashable key', key_node.start_mark) from None
            if duplicate:
                raise yaml.constructor.ConstructorError(None, None, 'duplicate key %r' % (key,), key_node.start_mark)
            keys.add(key)
        return loader.construct_mapping(node, deep=deep)

    _UniqueKeyLoader.add_constructor(yaml.resolver.BaseResolver.DEFAULT_MAPPING_TAG, _construct_mapping)


def _read(path, relative, findings):
    """The file's text, or None with a named finding when it is not UTF-8."""
    try:
        return path.read_bytes().decode('utf-8')
    except UnicodeDecodeError as error:
        findings.append((relative, 1, 'not UTF-8 (%s at byte %d); this check cannot read it'
                         % (error.reason, error.start)))
    except OSError as error:
        findings.append((relative, 1, 'cannot be read: %s' % error.strerror))
    return None


def _line_of(text, offset):
    return text.count('\n', 0, offset) + 1


# A Python call that starts syft as a process (its first argument names it).
PYTHON_RUNS_SYFT = re.compile(
    r'(?:\bsubprocess\.\w+|\bPopen|\bcheck_output|\bcheck_call|\bos\.(?:system|popen|exec\w*|spawn\w*)'
    r'|\bshutil\.which|\brun)\s*\(\s*[\[(]?\s*[rbuRBU]?[\'"](?:[^\'"\s]*/)?syft(?=[\'"\s])', re.I)


# The word syft as a script may run it: not a digest-pinned anchore/syft image (rule 6).
SCRIPT_SYFT = re.compile(r'(?<![\w.-])(?<!anchore/)syft(?![\w-])', re.I)


def _shell_like(relative):
    name = relative.rsplit('/', 1)[-1]
    return not name.endswith('.py')


def script_run_findings(relative, text):
    """Rule 7: a script outside a workflow step may not run syft. The check
    cannot establish that a credited install precedes whatever calls the
    script, so a syft command there is refused (fail closed). In shell-like
    files (shell, make, task, Dockerfile, executable scripts) any word syft
    outside comments is refused; in Python, a process call naming syft."""
    findings = []
    if _shell_like(relative):
        script = ci_text.strip_shell_comments(text)
        for match in SCRIPT_SYFT.finditer(script):
            line = script[:match.start()].count('\n') + 1
            findings.append((relative, line, 'may run syft outside a workflow step, where this check cannot establish '
                             'that %s ran first; run syft in a workflow step after it' % INSTALL_SCRIPT))
    else:
        for match in PYTHON_RUNS_SYFT.finditer(text):
            findings.append((relative, _line_of(text, match.start()), 'starts syft as a process (%r), where this '
                             'check cannot establish that %s ran first; run syft in a workflow step after it'
                             % (match.group(0)[:60], INSTALL_SCRIPT)))
    return findings


def text_findings(relative, text, digests=()):
    """Rules 4 to 6 over raw text. digests: the installer's two SHA-256 pins,
    refused anywhere else as a second copy of the pin."""
    findings = []
    for match in SYFT_DOWNLOAD.finditer(text):
        findings.append((relative, _line_of(text, match.start()), 'Syft download %r outside %s: the installer holds '
                         'the only, checksum-pinned Syft URL' % (match.group(0)[:80], INSTALLER)))
    for match in SECOND_PIN.finditer(text):
        findings.append((relative, _line_of(text, match.start()), 'a second Syft pin %r; the only pin is %s'
                         % (match.group(0), INSTALLER)))
    for digest in digests:
        for match in re.finditer(re.escape(digest), text, re.I):
            findings.append((relative, _line_of(text, match.start()), 'a copy of the Syft pin digest %s...; the only '
                             'pin is %s' % (digest[:12], INSTALLER)))
    for match in SYFT_IMAGE.finditer(text):
        if not DIGEST.search(match.group(0)):
            findings.append((relative, _line_of(text, match.start()), 'Syft image %s must be pinned by @sha256 digest'
                             % match.group(0)))
    return findings


def _lines(node, path=(), found=None, depth=0):
    """{path: 1-based line} from the composed YAML node tree."""
    found = {} if found is None else found
    if node is None or depth > 64:
        return found
    found.setdefault(path, node.start_mark.line + 1)
    if isinstance(node, yaml.MappingNode):
        for key_node, value_node in node.value:
            key = key_node.value if isinstance(key_node, yaml.ScalarNode) else None
            _lines(value_node, path + (key,), found, depth + 1)
    elif isinstance(node, yaml.SequenceNode):
        for index, item in enumerate(node.value):
            _lines(item, path + (index,), found, depth + 1)
    return found


def _strings(node, path=()):
    """(path, is_key, text) for every string key and value under node."""
    if isinstance(node, dict):
        for key, value in node.items():
            if isinstance(key, str):
                yield path + (key,), True, key
            yield from _strings(value, path + (key,))
    elif isinstance(node, list):
        for index, value in enumerate(node):
            yield from _strings(value, path + (index,))
    elif isinstance(node, str):
        yield path, False, node


def _step_lists(doc):
    """(label, steps path, holder) for each step list the file runs."""
    found = []
    if isinstance(doc, dict) and isinstance(doc.get('jobs'), dict):
        for name, job in doc['jobs'].items():
            if isinstance(job, dict) and isinstance(job.get('steps'), list):
                found.append(('job %s' % name, ('jobs', name, 'steps'), job))
    runs = doc.get('runs') if isinstance(doc, dict) else None
    if isinstance(runs, dict) and isinstance(runs.get('steps'), list):
        found.append(('composite action', ('runs', 'steps'), runs))
    return found


def _understood(path, step_lists):
    """Whether a Syft mention at path is one this check verifies."""
    if not path or not isinstance(path[-1], str):
        return False
    if path[-1] in ('name', 'uses'):
        return True
    if path[-1] == 'run':
        return any(path[:len(prefix)] == prefix and len(path) == len(prefix) + 2 for _, prefix, _ in step_lists)
    return False


def _run_defaults(holder):
    defaults = holder.get('defaults') if isinstance(holder, dict) else None
    run = defaults.get('run') if isinstance(defaults, dict) else None
    return run if isinstance(run, dict) else {}


def _tokens(text):
    """The condition's tokens as (kind, text), or None when any text is unknown."""
    tokens, index = [], 0
    while index < len(text):
        if text[index:].strip() == '':
            break
        match = CONDITION_TOKEN.match(text, index)
        if not match or match.end() == index:
            return None
        kind = match.lastgroup
        tokens.append((kind, match.group(kind)))
        index = match.end()
    return tokens


def _stable_field(name):
    return name in STABLE_FIELDS or name.startswith(STABLE_FIELD_PREFIXES) and not name.endswith('.')


def _stable_condition(expression):
    """Whether an install's if: is in the allowlisted grammar: comparisons of
    run-constant fields with string literals, startsWith/endsWith/contains
    over them, &&, || and ! with parentheses. A recursive-descent parse that
    refuses anything else (success(), steps.*, env.*, needs.*, other
    functions, other github.* fields)."""
    if not isinstance(expression, str):
        return False
    text = expression.strip()
    if text.startswith('${{') and text.endswith('}}'):
        text = text[3:-2]
    tokens = _tokens(text)
    if not tokens:
        return False
    position = [0]

    def peek():
        return tokens[position[0]] if position[0] < len(tokens) else (None, None)

    def take(kind, value=None):
        token = peek()
        if token[0] != kind or (value is not None and token[1] != value):
            raise ValueError(token)
        position[0] += 1
        return token[1]

    def operand():
        kind, value = peek()
        if kind == 'string':
            position[0] += 1
            return 'string'
        if kind == 'name' and _stable_field(value):
            position[0] += 1
            return 'field'
        raise ValueError(value)

    def primary():
        kind, value = peek()
        if (kind, value) == ('op', '('):
            position[0] += 1
            disjunction()
            take('op', ')')
            return
        if kind == 'name' and value in STABLE_FUNCTIONS and position[0] + 1 < len(tokens) \
                and tokens[position[0] + 1] == ('op', '('):
            position[0] += 2
            kinds = {operand()}
            take('op', ',')
            kinds.add(operand())
            take('op', ')')
            if 'field' not in kinds:
                raise ValueError(value)
            return
        kinds = {operand()}
        take('op', peek()[1] if peek()[1] in ('==', '!=') else '==')
        kinds.add(operand())
        if kinds != {'field', 'string'}:
            raise ValueError('a comparison needs a field and a string literal')

    def unary():
        if peek() == ('op', '!'):
            position[0] += 1
            unary()
            return
        primary()

    def conjunction():
        unary()
        while peek() == ('op', '&&'):
            position[0] += 1
            unary()

    def disjunction():
        conjunction()
        while peek() == ('op', '||'):
            position[0] += 1
            conjunction()

    try:
        disjunction()
    except ValueError:
        return False
    return position[0] == len(tokens)


def _status_condition(expression):
    """Whether a syft step's if: can hold after a failed or skipped install:
    a status function or word (string literals aside), or a value that is
    neither text nor a boolean."""
    if expression is None or isinstance(expression, bool):
        return False
    if not isinstance(expression, str):
        return True
    return bool(STATUS_WORD.search(re.sub(r"'(?:[^']|'')*'", "''", expression)))


def _normalized_condition(expression):
    """The if: as its token sequence, so whitespace between tokens does not
    matter but whitespace inside a string literal does ('a  b' is not 'a b').
    Text that does not tokenize stays raw and so equals no credited install's
    condition (those always tokenize)."""
    if expression is None:
        return None
    text = str(expression).strip()
    if text.startswith('${{') and text.endswith('}}'):
        text = text[3:-2]
    tokens = _tokens(text)
    return tuple(tokens) if tokens is not None else ('raw', text)


def _install_problems(step, job, doc, composite):
    """Why a step that runs the installer is not credited ([] when it is)."""
    problems = []
    extra = sorted(str(key) for key in set(step) - INSTALL_KEYS)
    if extra:
        problems.append('keys %s' % ', '.join(extra))
    shells = [step.get('shell'), _run_defaults(job).get('shell'), _run_defaults(doc).get('shell')]
    if any(shell is not None and shell not in POSIX_SHELLS for shell in shells) or (composite and 'shell' not in step):
        problems.append('a shell other than bash or sh')
    if 'working-directory' in _run_defaults(job) or 'working-directory' in _run_defaults(doc):
        problems.append('a default working-directory')
    for holder in (doc, job):
        env = holder.get('env') if isinstance(holder, dict) else None
        if env is not None and not isinstance(env, dict):
            problems.append('an env this check cannot read')
            continue
        problems.extend('inherited env %s' % key for key in (env or {}) if UNSAFE_ENV.match(str(key)))
    if 'if' in step and not _stable_condition(step['if']):
        problems.append('an if: outside the allowlisted grammar (fixed github, matrix, inputs and vars fields '
                        'compared with string literals)')
    return problems


def structure_findings(relative, doc, lines, local_actions, dockerfiles=None):
    findings = []

    def report(path, message):
        line = next((lines[path[:size]] for size in range(len(path), -1, -1) if path[:size] in lines), 1)
        findings.append((relative, line, message))

    if not isinstance(doc, dict):
        if MENTION.search(repr(doc)):
            report((), 'mentions Syft but is not a workflow or action mapping')
        return findings
    step_lists = _step_lists(doc)
    runs = doc.get('runs')
    if isinstance(runs, dict) and runs.get('using') == 'docker' and dockerfiles is not None:
        image = runs.get('image')
        if isinstance(image, str) and not image.startswith('docker://'):
            dockerfiles.add(image)
    for path, is_key, value in _strings(doc):
        if is_key:
            if MENTION.search(value):
                report(path, 'a key mentions Syft (%r); this check cannot verify it' % value[:60])
            continue
        if path and path[-1] == 'uses':
            if ACTION_FETCHES_SYFT.search(value):
                report(path, 'action %s fetches Syft at run time; run %s instead' % (value.strip(), INSTALL_SCRIPT))
            if value.startswith('./'):
                local_actions.add(value.split('@', 1)[0].rstrip('/'))
            continue
        if MENTION.search(value) and not _understood(path, step_lists):
            report(path, 'Syft is mentioned at %s, where this check cannot verify it; mention it only in a name or a '
                   'step run script' % '.'.join(map(str, path)))
    for label, prefix, holder in step_lists:
        # Each credited install so far: [normalized if:, the first action step
        # after it, or None]. An action may add to PATH, so it invalidates every
        # earlier install; only a later install, run whenever the syft step
        # runs, restores credit.
        installs = []
        path_writer = None  # an earlier step that may change PATH
        for index, step in enumerate(holder['steps']):
            path = prefix + (index,)
            where = '%s step %d' % (label, index + 1)
            if not isinstance(step, dict):
                if MENTION.search(repr(step)):
                    report(path, '%s is not a mapping and mentions Syft' % where)
                continue
            run = step.get('run')
            if not isinstance(run, str):
                if 'uses' in step:
                    for install in installs:
                        if install[1] is None:
                            install[1] = where
                continue
            script = ci_text.strip_shell_comments(run)
            is_install = script.strip() == INSTALL_SCRIPT
            if INSTALLER in script and not is_install:
                report(path, '%s: an installer step must run exactly "%s" and nothing else' % (where, INSTALL_SCRIPT))
            if is_install:
                job = holder if prefix[0] == 'jobs' else {}
                problems = _install_problems(step, job, doc, prefix[0] == 'runs')
                if problems:
                    report(path, '%s: the Syft install step is not credited: %s' % (where, '; '.join(problems)))
                else:
                    installs.append([_normalized_condition(step.get('if')), None])
                continue
            if SYFT_WORD.search(script):
                condition = _normalized_condition(step.get('if'))
                covering = [install for install in installs if install[0] is None or install[0] == condition]
                if not covering:
                    report(path, '%s runs syft without an earlier credited step running %s (with no if:, or the '
                           'same allowlisted if:)' % (where, INSTALL_SCRIPT))
                elif all(install[1] is not None for install in covering):
                    report(path, '%s runs syft after the action at %s, which may add to PATH after the install, and '
                           'no covering install follows that action' % (where, covering[-1][1]))
                if _status_condition(step.get('if')):
                    report(path, '%s: a syft step\'s if: may not use always, failure, cancelled or success: it '
                           'could run after the install failed or was skipped' % where)
                env = step.get('env')
                if env is not None and (not isinstance(env, dict)
                                        or any(UNSAFE_ENV.match(str(key)) for key in env)):
                    report(path, '%s: a syft step may not set PATH or a loader variable in env:' % where)
                others = sorted({word for word in SYFT_PATH.findall(script) if word not in INSTALLED_PATHS})
                if others or PATH_ASSIGNMENT.search(script):
                    report(path, '%s: a syft step must run syft from PATH or $RUNNER_TEMP/bin/syft (found %s)'
                           % (where, ', '.join(others) or 'a PATH assignment'))
                if path_writer is not None:
                    report(path, '%s runs syft after %s, which may change PATH' % (where, path_writer))
            if PATH_WRITE.search(script):
                path_writer = where
    return findings


def check_structural(path, root, local_actions, dockerfiles=None, digests=()):
    relative = path.relative_to(root).as_posix()
    findings = []
    text = _read(path, relative, findings)
    if text is None:
        return findings
    findings.extend(text_findings(relative, text, digests))
    if yaml is None:
        return findings + [(relative, 1, 'PyYAML is not installed; this check cannot read workflows without it')]
    try:
        doc = yaml.load(text, Loader=_UniqueKeyLoader)  # a SafeLoader subclass
        lines = _lines(yaml.compose(text, Loader=yaml.SafeLoader))
    except yaml.YAMLError as error:
        mark = getattr(error, 'problem_mark', None) or getattr(error, 'context_mark', None)
        return findings + [(relative, mark.line + 1 if mark else 1, 'not readable YAML (%s); this check cannot verify '
                            'it' % str(error).splitlines()[0][:120])]
    return findings + structure_findings(relative, doc, lines, local_actions, dockerfiles)


def pin_digests(root):
    """The installer's two digest literals (refused anywhere else)."""
    path = root / INSTALLER
    if not path.is_file():
        return ()
    values = re.findall(r"^SYFT_(?:BINARY_)?SHA256 = '([0-9a-f]{64})'$", path.read_text(), re.M)
    return tuple(values)


def check_installer(root):
    """The installer's pin is self-consistent."""
    findings = []
    path = root / INSTALLER
    if not path.is_file():
        return [(INSTALLER, 1, 'missing: CI installs Syft only through it')]
    text = path.read_text()
    values = dict(re.findall(r"^(SYFT_VERSION|SYFT_URL|SYFT_SHA256|SYFT_BINARY_SHA256) = '([^']*)'$", text, re.M))
    if set(values) != {'SYFT_VERSION', 'SYFT_URL', 'SYFT_SHA256', 'SYFT_BINARY_SHA256'}:
        return [(INSTALLER, 1, 'must set SYFT_VERSION, SYFT_URL, SYFT_SHA256 and SYFT_BINARY_SHA256 as literals')]
    version = values['SYFT_VERSION']
    if not re.fullmatch(r'\d+\.\d+\.\d+', version):
        findings.append((INSTALLER, 1, 'SYFT_VERSION %r is not a release version X.Y.Z' % version))
    expected = 'https://github.com/anchore/syft/releases/download/v%s/syft_%s_linux_amd64.tar.gz' % (version, version)
    if values['SYFT_URL'] != expected:
        findings.append((INSTALLER, 1, 'SYFT_URL must be %s' % expected))
    for key in ('SYFT_SHA256', 'SYFT_BINARY_SHA256'):
        if not SHA256.fullmatch(values[key]):
            findings.append((INSTALLER, 1, '%s must be 64 lowercase hex digits' % key))
    return findings


def structural_files(root):
    files = sorted((root / '.github/workflows').glob('*.y*ml'))
    files += sorted((root / '.github/actions').glob('**/action.y*ml'))
    return [path for path in files if path.is_file()]


TASKFILE = re.compile(r'^[Tt]askfile(?:\.dist)?\.ya?ml$')


def text_files(root):
    """Scripts, make and task files, Python anywhere, and executable
    extensionless scripts under .github and tools."""
    found = []
    for directory, subdirs, names in os.walk(root):
        subdirs[:] = sorted(name for name in subdirs if name not in SKIP_DIRS)
        base = Path(directory)
        for name in sorted(names):
            path = base / name
            relative = path.relative_to(root).as_posix()
            if relative in TEXT_EXEMPT or path.is_symlink() or not path.is_file():
                continue
            script = ('.' not in name and relative.startswith(('.github/', 'tools/')) and os.access(path, os.X_OK))
            if (name.endswith(('.sh', '.mk', '.py')) or name == 'Makefile' or TASKFILE.match(name) or script):
                found.append(path)
    return found


def _local_action_files(root, reference):
    """The files a local ``uses: ./path`` runs, or None when none is in the repository."""
    target = (root / reference[2:]).resolve()
    candidates = [target] if target.is_file() else [target / 'action.yml', target / 'action.yaml']
    existing = [candidate for candidate in candidates if candidate.is_file()]
    if not existing or any(not candidate.is_relative_to(root.resolve()) for candidate in existing):
        return None
    return existing


def check(root):
    root = Path(root)
    findings = check_installer(root)
    digests = pin_digests(root)
    queue, seen, docker_files = list(structural_files(root)), set(), set()
    while queue:
        path = queue.pop(0)
        if path.resolve() in seen:
            continue
        seen.add(path.resolve())
        local_actions, dockerfiles = set(), set()
        findings.extend(check_structural(path, root, local_actions, dockerfiles, digests))
        relative = path.relative_to(root).as_posix()
        for reference in sorted(local_actions):
            files = _local_action_files(root, reference)
            if files is None:
                findings.append((relative, 1, 'local action %s has no action.yml in the repository, so this check '
                                 'cannot read it' % reference))
                continue
            queue.extend(file for file in files if file.resolve() not in seen)
        for image in sorted(dockerfiles):
            dockerfile = (path.parent / image).resolve()
            if not dockerfile.is_file() or not dockerfile.is_relative_to(root.resolve()):
                findings.append((relative, 1, 'docker action image %s is not a file in the repository, so this check '
                                 'cannot read it' % image))
                continue
            docker_files.add(dockerfile)
    for path in text_files(root) + sorted(docker_files):
        path = path.resolve()
        if path in seen:
            continue
        seen.add(path)
        relative = path.relative_to(root.resolve()).as_posix()
        if relative in TEXT_EXEMPT:
            continue
        text = _read(path, relative, findings)
        if text is not None:
            findings.extend(text_findings(relative, text, digests))
            findings.extend(script_run_findings(relative, text))
    return sorted(set(findings))


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.split('\n', 1)[0])
    parser.add_argument('--root', type=Path, default=ROOT, help='repository root')
    args = parser.parse_args(argv)
    findings = check(args.root)
    for path, line, message in findings:
        print('%s:%d: %s' % (path, line, message))
    if findings:
        print('%d Syft finding(s); see tools/check_syft_pins.py (issue #1824)' % len(findings), file=sys.stderr)
        return 1
    print('Every CI Syft use runs the checksum-pinned %s' % INSTALLER)
    return 0


if __name__ == '__main__':
    sys.exit(main())
