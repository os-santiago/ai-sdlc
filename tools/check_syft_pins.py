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
   - has either no ``if:``, or the same ``if:`` as the syft step, where that
     expression reads only ``github``, ``matrix``, ``inputs``, ``vars`` and
     ``strategy`` and calls no status function other than ``success()``.
     Such a condition has the same value at both steps, and a failed install
     skips the syft step.

   The installer's ``GITHUB_PATH`` entry reaches only later steps, so a
   ``syft`` in the installer's own step is not covered. Without these rules,
   a skipped or soft-failed install would let a job run an unpinned ``syft``
   from the runner image.

Text rules. They apply to the files above and also, repository-wide, to every
``*.sh``, ``Makefile``, ``*.mk`` and ``tools/**/*.py`` file other than the
installer, this check and their two test files. Comments count.

4. No Syft download outside the installer:
   - a ``github.com/<owner>/syft`` or ``raw.githubusercontent.com/<owner>/syft``
     URL;
   - the Anchore installer host;
   - a ``syft_<anything>_<os>_`` asset name;
   - a package-manager install of syft (``brew``, ``apt``, ``snap``, ``apk``,
     ``dnf``, ``yum``, ``choco``, ``scoop``, ``nix``, ``go``, ``pip``, ...).
5. No ``SYFT_VERSION``, ``SYFT_URL`` or ``SYFT_*SHA256`` assignment (a second
   pin) in Python outside the installer.
6. An ``anchore/syft`` container image carries an ``@sha256:`` digest.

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
SECOND_PIN = re.compile(r'^\s*SYFT_(?:VERSION|URL|\w*SHA256)\s*[:=]', re.M)
SYFT_IMAGE = re.compile(r'(?<![\w./-])(?:[\w.-]+\.[a-z]{2,}(?::\d+)?/)?anchore/syft(?![\w/-])([:@][\w.:@-]*)?', re.I)
DIGEST = re.compile(r'@sha256:[0-9a-f]{64}$')
SHA256 = re.compile(r'[0-9a-f]{64}')
INSTALL_KEYS = {'name', 'id', 'run', 'if', 'timeout-minutes', 'shell'}
POSIX_SHELLS = {'bash', 'sh'}
UNSAFE_ENV = re.compile(r'^(?:PYTHON\w*|PATH|BASH_ENV|ENV|LD_\w+|GITHUB_PATH|RUNNER_TEMP)$')
STABLE_CONTEXTS = ('github.', 'matrix.', 'inputs.', 'vars.', 'strategy.')
STABLE_FUNCTIONS = {'startsWith', 'endsWith', 'contains', 'format', 'success', 'fromJSON', 'toJSON', 'join'}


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


def text_findings(relative, text, python=False):
    """Rules 4 to 6 over raw text."""
    findings = []
    for match in SYFT_DOWNLOAD.finditer(text):
        findings.append((relative, _line_of(text, match.start()), 'Syft download %r outside %s: the installer holds '
                         'the only, checksum-pinned Syft URL' % (match.group(0)[:80], INSTALLER)))
    if python:
        for match in SECOND_PIN.finditer(text):
            findings.append((relative, _line_of(text, match.start()), 'a second Syft pin %r; the only pin is %s'
                             % (match.group(0).strip(), INSTALLER)))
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


def _stable_condition(expression):
    """Whether an if: has the same value at every step of a job and is false
    after a failed step (implicit success()). An allowlist that fails closed."""
    if isinstance(expression, bool):
        return True
    if not isinstance(expression, str):
        return False
    text = expression.strip()
    if text.startswith('${{') and text.endswith('}}'):
        text = text[3:-2]
    text = re.sub(r"'(?:[^']|'')*'", "''", text)
    if '${{' in text or '}}' in text:
        return False
    for match in re.finditer(r'[A-Za-z_][\w.*-]*(\s*\()?', text):
        word, call = match.group(0).rstrip('( \t'), bool(match.group(1))
        if call:
            if word not in STABLE_FUNCTIONS:
                return False
        elif word not in ('true', 'false', 'null') and not word.startswith(STABLE_CONTEXTS):
            return False
    return True


def _normalized_condition(expression):
    if expression is None:
        return None
    text = str(expression).strip()
    if text.startswith('${{') and text.endswith('}}'):
        text = text[3:-2]
    return ' '.join(text.split())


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
        problems.append('an if: that may change between steps or hold after a failure')
    return problems


def structure_findings(relative, doc, lines, local_actions):
    findings = []

    def report(path, message):
        line = next((lines[path[:size]] for size in range(len(path), -1, -1) if path[:size] in lines), 1)
        findings.append((relative, line, message))

    if not isinstance(doc, dict):
        if MENTION.search(repr(doc)):
            report((), 'mentions Syft but is not a workflow or action mapping')
        return findings
    step_lists = _step_lists(doc)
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
        installs = []  # the normalized if: of each credited install so far
        for index, step in enumerate(holder['steps']):
            path = prefix + (index,)
            where = '%s step %d' % (label, index + 1)
            if not isinstance(step, dict):
                if MENTION.search(repr(step)):
                    report(path, '%s is not a mapping and mentions Syft' % where)
                continue
            run = step.get('run')
            if not isinstance(run, str):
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
                    installs.append(_normalized_condition(step.get('if')))
                continue
            if SYFT_WORD.search(script):
                condition = _normalized_condition(step.get('if'))
                if not any(earlier is None or earlier == condition for earlier in installs):
                    report(path, '%s runs syft without an earlier credited step running %s (with no if:, or the '
                           'same stable if:)' % (where, INSTALL_SCRIPT))
    return findings


def check_structural(path, root, local_actions):
    relative = path.relative_to(root).as_posix()
    findings = []
    text = _read(path, relative, findings)
    if text is None:
        return findings
    findings.extend(text_findings(relative, text))
    if yaml is None:
        return findings + [(relative, 1, 'PyYAML is not installed; this check cannot read workflows without it')]
    try:
        doc = yaml.load(text, Loader=_UniqueKeyLoader)  # a SafeLoader subclass
        lines = _lines(yaml.compose(text, Loader=yaml.SafeLoader))
    except yaml.YAMLError as error:
        mark = getattr(error, 'problem_mark', None) or getattr(error, 'context_mark', None)
        return findings + [(relative, mark.line + 1 if mark else 1, 'not readable YAML (%s); this check cannot verify '
                            'it' % str(error).splitlines()[0][:120])]
    return findings + structure_findings(relative, doc, lines, local_actions)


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


def text_files(root):
    found = []
    for directory, subdirs, names in os.walk(root):
        subdirs[:] = sorted(name for name in subdirs if name not in SKIP_DIRS)
        base = Path(directory)
        for name in sorted(names):
            path = base / name
            relative = path.relative_to(root).as_posix()
            if relative in TEXT_EXEMPT:
                continue
            if name.endswith('.sh') or name == 'Makefile' or name.endswith('.mk') or (
                    relative.startswith('tools/') and name.endswith('.py')):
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
    queue, seen = list(structural_files(root)), set()
    while queue:
        path = queue.pop(0)
        if path.resolve() in seen:
            continue
        seen.add(path.resolve())
        local_actions = set()
        findings.extend(check_structural(path, root, local_actions))
        for reference in sorted(local_actions):
            files = _local_action_files(root, reference)
            if files is None:
                findings.append((path.relative_to(root).as_posix(), 1, 'local action %s has no action.yml in the '
                                 'repository, so this check cannot read it' % reference))
                continue
            queue.extend(file for file in files if file.resolve() not in seen)
    for path in text_files(root):
        if path.resolve() in seen:
            continue
        relative = path.relative_to(root).as_posix()
        text = _read(path, relative, findings)
        if text is not None:
            findings.extend(text_findings(relative, text, python=path.suffix == '.py'))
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
