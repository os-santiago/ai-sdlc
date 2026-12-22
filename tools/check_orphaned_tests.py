#!/usr/bin/env python3
"""Fail when a Python test file runs in no CI workflow (issue #1599).

tools/test_model_upstream_runtime_upgrade.py and
tools/test_release_refresh_runtime_upgrade.py matched none of installer.yml's
`unittest discover` patterns, so their tests only ever ran locally and a
regression in them would have merged green. This guard lists every
``test_*.py`` file in the repository and reports each one that no workflow
runs on a pull request.

A file counts as run when a workflow that a pull request changing that file
triggers (its ``pull_request`` paths / paths-ignore filters, GitHub filter
pattern syntax: ``*``, ``**``, ``[...]``, ``?`` and ``+`` quantifying the
preceding character, ``!`` negation) has a step whose ``run:`` script
invokes it in one of these forms:

* ``python3 -m unittest discover [-s DIR] [-p PATTERN] [-t TOP]`` (or the
  positional ``discover DIR PATTERN TOP``), matched the way unittest
  discovers: the file name against the pattern (``fnmatch``, default
  ``test*.py``) in the start directory, and in subdirectories only when they
  are packages (hold ``__init__.py``); a package or module defining the
  ``load_tests`` hook decides its own tests and is refused;
* ``python3 -m unittest NAME ...`` where NAME is a module (``tools.test_x``,
  or ``test_x`` with ``PYTHONPATH=tools`` set on the command) or a file path,
  and nothing narrower (``test_x.Case`` runs part of the file); ``-I``/``-P``
  drop the working directory and ``-I``/``-E`` PYTHONPATH from the search;
* ``python3 path/test_x.py`` with no argument but output flags, when the
  file calls ``unittest.main()`` under ``if __name__ == '__main__':``.

Directories resolve against the step's working directory (step
``working-directory``, then the job's and the workflow's
``defaults.run.working-directory``). An invocation with ``-k`` (a subset of
the tests) runs part of a file and counts for nothing. A run counts only
where every successful run of the script reaches it (certain_commands):
not in a branch or loop, not after ``exit`` or behind ``cond &&`` / ``||``.

How text is read: each step's YAML is decoded and its shell script split
into commands and words by tools/ci_text.py, as the other CI lints do
(#1516). The check fails closed: a command that mentions unittest or a
test file and that this scan cannot read with certainty (an expression or
variable in a directory or pattern, an unquoted glob the shell would
expand, an unclosed quote, a ``cd`` earlier in the script or a wrapper that
changes the directory, a top-level directory other than the start
directory, a run the script may skip, an unknown unittest option, a node
the YAML decoder cannot decode, an unreadable trigger filter) is itself a
finding, so an
invocation is never silently ignored.

Not modelled (documented limits): job- and step-level ``if:`` conditions
and matrix values; a test run that only happens through another script
(``bash tools/test-contracts.sh``) needs an allowlist entry.

Files that are intentionally manual or live-only are listed in ALLOWLIST
with a reason; an entry for a file that is missing or that CI already runs
is itself a finding, so the list cannot rot.

Standard library only; no network access. Exit status 1 lists every finding.
"""
import argparse
import ast
from collections import namedtuple
import fnmatch
import os
from pathlib import Path, PurePosixPath
import re
import shlex
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
import ci_text  # noqa: E402
from check_docker_hub_refs import jobs, steps  # noqa: E402

ROOT = Path(__file__).resolve().parents[1]
WORKFLOWS = '.github/workflows'
SKIP_DIRS = {'.git', '.devin-worktrees', 'node_modules', 'vendor', '__pycache__'}
TEST_FILE = re.compile(r'test_[^/]*\.py$')
# unittest's own rule for an importable test module name (unittest.loader).
VALID_MODULE_NAME = re.compile(r'[_a-z]\w*\.py$', re.IGNORECASE)
PYTHON = re.compile(r'python(?:3(?:\.\d+)?)?$')
MENTION = re.compile(r'unittest|\btest_\w*\.py\b')
# Commands that only print their words.
TEXT_COMMANDS = {'echo', 'printf', ':', 'true'}
# A word holding more than one shell word: a script (`bash -c "..."`).
SCRIPT_WORD = re.compile(r'[\s;&|()`]')
# Interpreter options before -m or the script: flags, and options taking a value.
PYTHON_FLAGS = {'-I', '-u', '-B', '-E', '-s', '-S', '-O', '-OO', '-q', '-b', '-bb', '-P'}
PYTHON_VALUED = {'-W', '-X'}
UNITTEST_FLAGS = {'-v', '--verbose', '-q', '--quiet', '-f', '--failfast', '-c', '--catch', '-b', '--buffer',
                  '--locals', '--durations'}
TIMEOUT_FLAGS = {'--foreground', '--preserve-status', '-v', '--verbose'}
TIMEOUT_VALUED = {'-s', '--signal', '-k', '--kill-after'}

# Test files that intentionally run in no workflow, with the reason. Keep
# each reason specific: what the file needs that CI cannot provide.
ALLOWLIST = {
}

Finding = namedtuple('Finding', 'path line message')
# kind: 'discover' (directory, pattern), 'module' (file), 'script' (file).
Invocation = namedtuple('Invocation', 'workflow line kind files')


class Unreadable(Exception):
    """The command mentions tests but cannot be read with certainty."""


def test_files(root):
    """Repository-relative POSIX paths of every test_*.py file."""
    found = []
    for directory, subdirs, names in os.walk(root):
        subdirs[:] = sorted(name for name in subdirs if name not in SKIP_DIRS)
        for name in names:
            if TEST_FILE.match(name):
                found.append((Path(directory) / name).relative_to(root).as_posix())
    return sorted(found)


def literal(word, what):
    """The word, refused when the shell or the runner would expand it."""
    if '$' in word or '`' in word or '${{' in word:
        raise Unreadable('%s %r holds an expansion' % (what, word))
    return word


def relative_dir(cwd, directory):
    """A repository-relative POSIX directory, or Unreadable when it leaves the repository."""
    path = PurePosixPath(os.path.normpath((PurePosixPath(cwd) / directory).as_posix()))
    if path.is_absolute() or path.parts[:1] == ('..',):
        raise Unreadable('directory %r is outside the repository' % directory)
    return '' if str(path) == '.' else str(path)


def discovered(root, start, pattern):
    """Files `unittest discover -s START -p PATTERN` loads (relative paths):
    names matching the pattern in the start directory and, recursively, in
    subdirectories that are packages (unittest.loader._find_tests)."""
    found = []
    base = Path(root) / start
    if not base.is_dir():
        return found
    pending = [base]
    while pending:
        directory = pending.pop()
        no_load_tests(root, directory / '__init__.py')
        for entry in sorted(directory.iterdir()):
            if entry.is_dir():
                if (entry / '__init__.py').is_file():
                    pending.append(entry)
            elif (entry.is_file() and entry.name != '__init__.py' and VALID_MODULE_NAME.match(entry.name)
                  and fnmatch.fnmatchcase(entry.name, pattern)):
                no_load_tests(root, entry)
                found.append(entry.relative_to(root).as_posix())
    return sorted(found)


def no_load_tests(root, path):
    """Refuse a package or module that defines the load_tests hook at
    module level (a def, class, assignment or import binding the name): it
    decides which tests load, so the file list proves nothing. A string or
    comment that mentions the name does not define it. A file that does not
    parse, or a star import, is refused too (fail closed)."""
    if not path.is_file():
        return
    relative = Path(path).relative_to(root).as_posix()
    text = path.read_text(errors='replace')
    if 'load_tests' not in text:
        return
    try:
        tree = ast.parse(text)
    except SyntaxError:
        raise Unreadable('%s does not parse and mentions load_tests' % relative)
    for node in ast.walk(tree):
        names = []
        if isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef, ast.ClassDef)):
            names = [node.name]
        elif isinstance(node, ast.Name) and isinstance(node.ctx, ast.Store):
            names = [node.id]
        elif isinstance(node, (ast.Import, ast.ImportFrom)):
            names = [alias.asname or alias.name for alias in node.names]
        elif isinstance(node, ast.Global):
            names = node.names
        if 'load_tests' in names or '*' in names:
            raise Unreadable('%s defines load_tests' % relative)


def runs_unittest_main(path):
    """Whether the script calls unittest.main() under `if __name__ ==
    '__main__':` at module level (a comment or docstring does not count)."""
    try:
        tree = ast.parse(path.read_text(errors='replace'))
    except SyntaxError:
        return False
    for node in tree.body:
        test = getattr(node, 'test', None)
        if not (isinstance(node, ast.If) and isinstance(test, ast.Compare) and len(test.ops) == 1
                and isinstance(test.ops[0], ast.Eq) and isinstance(test.left, ast.Name)
                and test.left.id == '__name__' and isinstance(test.comparators[0], ast.Constant)
                and test.comparators[0].value == '__main__'):
            continue
        for statement in node.body:
            call = getattr(statement, 'value', None)
            if (isinstance(statement, ast.Expr) and isinstance(call, ast.Call)
                    and isinstance(call.func, ast.Attribute) and call.func.attr == 'main'
                    and isinstance(call.func.value, ast.Name) and call.func.value.id == 'unittest'):
                return True
    return False


def parse_discover(args):
    """(start, pattern, top) of `unittest discover` arguments."""
    values = {'start': '.', 'pattern': 'test*.py', 'top': None}
    positional = []
    names = {'-s': 'start', '--start-directory': 'start', '-p': 'pattern', '--pattern': 'pattern',
             '-t': 'top', '--top-level-directory': 'top'}
    index = 0
    while index < len(args):
        word = args[index]
        option, _, attached = word.partition('=')
        if word in names or (option in names and option.startswith('--') and attached):
            if word in names:
                if index + 1 >= len(args):
                    raise Unreadable('%s has no value' % word)
                value, index = args[index + 1], index + 2
            else:
                value, index = attached, index + 1
            values[names[option]] = value
        elif re.fullmatch(r'-[stp].+', word):
            values[names[word[:2]]], index = word[2:], index + 1
        elif word in UNITTEST_FLAGS:
            index += 1
        elif word in ('-k',) or word.startswith('-k'):
            return None  # a subset of the tests: counts for nothing
        elif word.startswith('-'):
            raise Unreadable('unknown unittest discover option %r' % word)
        else:
            positional.append(word)
            index += 1
    if len(positional) > 3:
        raise Unreadable('too many discover arguments')
    for key, value in zip(('start', 'pattern', 'top'), positional):
        values[key] = value
    return values['start'], values['pattern'], values['top']


def module_file(root, name, search, cwd):
    """The repository file the unittest name loads in full, or None."""
    if name.endswith('.py') or '/' in name:
        # unittest turns a file path into a module name relative to the
        # working directory, then imports it: cwd must be on sys.path.
        if cwd not in search:
            return None
        path = relative_dir(cwd, name)
        return path if (Path(root) / path).is_file() else None
    parts = name.split('.')
    for directory in search:
        path = PurePosixPath(directory) if directory else PurePosixPath('.')
        candidate = path.joinpath(*parts[:-1], parts[-1] + '.py').as_posix()
        candidate = relative_dir('', candidate)
        if (Path(root) / candidate).is_file():
            return candidate
    return None


def python_args(words):
    """(interpreter options, words after them), or None when the command is
    not a Python interpreter run (after env/sudo/timeout wrappers). A
    wrapper option that changes the directory (env -C, sudo -D) is
    refused: the scan would resolve paths against the wrong one."""
    for word in words:
        if word in ('-C', '--chdir', '-D') or word.startswith(('--chdir=', '--chroot')):
            raise Unreadable('a wrapper changes the working directory')
        if PYTHON.match(word.rsplit('/', 1)[-1]):
            break
    words = ci_text.command_words(words) or []
    if words and words[0].rsplit('/', 1)[-1] == 'timeout':
        index = 1
        while index < len(words) and words[index].startswith('-'):
            index += 2 if words[index] in TIMEOUT_VALUED else 1
        words = words[index + 1:]  # the duration
    if not words or not PYTHON.match(words[0].rsplit('/', 1)[-1]):
        return None
    index, options = 1, set()
    while index < len(words) and words[index].startswith('-') and words[index] != '-m':
        if words[index] in PYTHON_VALUED:
            index += 2
        elif words[index] in PYTHON_FLAGS:
            options.add(words[index])
            index += 1
        elif words[index] == '-c' or words[index] == '-':
            return options, []
        else:
            raise Unreadable('unknown interpreter option %r' % words[index])
    return options, words[index:]


def pythonpath(words):
    """Directories of a PYTHONPATH assignment on the command itself."""
    for word in words:
        match = re.fullmatch(r'PYTHONPATH=(.*)', word, re.S)
        if match:
            return [literal(part, 'PYTHONPATH') for part in match.group(1).split(':') if part]
        if not re.fullmatch(r'[A-Za-z_][A-Za-z0-9_]*=.*', word, re.S):
            break
    return []


def command_invocations(root, words, cwd):
    """[(kind, files)] the command runs in full."""
    interpreter = python_args(words)
    if interpreter is None:
        named = ci_text.command_words(words) or []
        if named and named[0] in TEXT_COMMANDS:
            return []  # it only prints the text
        # A Python run behind a wrapper this scan does not know (`nice
        # python3 -m unittest`), or a word that is itself a script
        # (`bash -c "python3 -m unittest ..."`), may run tests: refused.
        for position, word in enumerate(named):
            later = ' '.join(named[position:])
            if (PYTHON.match(word.rsplit('/', 1)[-1]) or SCRIPT_WORD.search(word)) and MENTION.search(later) \
                    and re.search(r'python', later):
                raise Unreadable('a test run this scan cannot read: %r' % ' '.join(named))
        return []
    options, args = interpreter
    if not args:
        return []
    if args[0] == '-m':
        if len(args) < 2:
            raise Unreadable('-m without a module')
        if args[1] != 'unittest':
            if args[1] in ('pytest', 'nose2', 'unittest.__main__'):
                raise Unreadable('test runner %r is not modelled' % args[1])
            return []
        rest = args[2:]
        if rest and rest[0] == 'discover' or not [word for word in rest if not word.startswith('-')]:
            parsed = parse_discover(rest[1:] if rest and rest[0] == 'discover' else rest)
            if parsed is None:
                return []
            start, pattern, top = parsed
            start = relative_dir(cwd, literal(start, 'start directory'))
            literal(pattern, 'pattern')
            # Another top-level directory changes the module names and needs
            # the start directory importable from it: not modelled.
            if top is not None and relative_dir(cwd, literal(top, 'top-level directory')) != start:
                raise Unreadable('a top-level directory other than the start directory')
            return [('discover', discovered(root, start, pattern))]
        # -I implies -P (no working directory on sys.path) and -E (PYTHONPATH ignored).
        search = [] if options & {'-I', '-P'} else [cwd]
        if not options & {'-I', '-E'}:
            search += [relative_dir(cwd, part) for part in pythonpath(words)]
        files = []
        for word in rest:
            if word in UNITTEST_FLAGS:
                continue
            if word == '-k' or word.startswith('-k'):
                return []
            if word.startswith('-'):
                raise Unreadable('unknown unittest option %r' % word)
            path = module_file(root, literal(word, 'test name'), search, cwd)
            if path is None:
                # test_x.Case.test_y: a part of a file, or a name this scan cannot place.
                continue
            files.append(path)
        return [('module', files)]
    script = literal(args[0], 'script')
    path = relative_dir(cwd, script)
    target = Path(root) / path
    # Any argument but an output flag may select tests (-k, a class name).
    if any(word not in UNITTEST_FLAGS for word in args[1:]):
        return []
    if TEST_FILE.search(path) and target.is_file() and runs_unittest_main(target):
        return [('script', [path])]
    return []


def working_directory(nodes, prefix):
    """The literal working-directory of the defaults.run block at prefix, or ''."""
    for node in nodes:
        if node.key == 'working-directory' and node.path == prefix + ('defaults', 'run'):
            if node.value is None:
                return None
            return node.value
    return ''


def script_invocations(root, script, cwd):
    """[(line offset, kind, files)] of one run: script."""
    found = []
    parsed = ci_text.shell_script(script)
    certain = certain_commands(script)
    moved = False
    for command in parsed.commands:
        line = script[:command.offset].count('\n')
        if command.words is None:
            if MENTION.search(command.text):
                raise Unreadable('unclosed quote in %r' % command.text.strip())
            continue
        words = ci_text.command_words(command.words) or []
        if words and words[0] in ('cd', 'pushd', 'popd'):
            moved = True
            continue
        if not MENTION.search(' '.join(command.words)):
            continue
        invocations = command_invocations(root, command.words, cwd or '')
        if not invocations:
            continue
        if moved:
            raise Unreadable('a test run after cd: its directory is not certain')
        if cwd is None:
            raise Unreadable('the working directory is an expression')
        if command.offset not in certain:
            raise Unreadable('a test run the script may skip (a branch, after exit, ||)')
        unquoted_glob(command.text)
        for kind, files in invocations:
            found.append((line, kind, files))
    return found


def certain_commands(script):
    """Offsets of the commands of the script that run whenever the step
    succeeds (the runner runs `bash -e`), by an allowlist that fails
    closed: every earlier top-level list is plain (no reserved word, group
    or background) and runs no barrier (exit, exec, return, ...:
    ci_text._barrier); the command opens its own plain list, or is in the
    script's last list joined by `&&` only (a failure before it then fails
    the step). `cond && run`, a branch, a loop or a run after `||` earns
    nothing. A substitution in an earlier list is allowed: under -e it can
    only fail the step, never skip a later list."""
    lists, readable = ci_text.shell_lists(script)
    certain = set()
    if not readable:
        return certain
    for index, item in enumerate(lists):
        if not item.plain:
            break
        commands = [command for pipeline in item.pipelines for command in pipeline]
        last = index == len(lists) - 1 and set(item.operators) <= {'&&'}
        for position, pipeline in enumerate(item.pipelines):
            if position == 0 or last:
                certain.update(command.offset for command in pipeline)
        if any(ci_text._barrier(command.words) for command in commands):
            break
    return certain


def unquoted_glob(text):
    """Refuse a word with a glob character outside quotes: Bash expands it
    against the working directory before Python sees it."""
    lexer = shlex.shlex(text, posix=False)
    lexer.whitespace_split = True
    lexer.commenters = ''
    try:
        words = list(lexer)
    except ValueError:
        raise Unreadable('unreadable quoting in %r' % text.strip())
    for word in words:
        bare = re.sub(r"'[^']*'|\"(?:[^\"\\]|\\.)*\"|\\.", '', word)
        if re.search(r'[*?\[]', bare):
            raise Unreadable('unquoted glob %r: the shell expands it' % word)


def flow_list(raw):
    """Items of a one-node flow sequence (`key: ['a', b]`), or None."""
    text = ' '.join(line.split('#', 1)[0] if "'" not in line and '"' not in line else line for line in raw)
    match = re.search(r':\s*\[(.*)\]\s*$', text, re.S)
    if not match:
        return None
    lexer = shlex.shlex(match.group(1), posix=True)
    lexer.whitespace = ', \t\n'
    lexer.whitespace_split = True
    lexer.commenters = ''
    try:
        return list(lexer)
    except ValueError:
        return None


def glob_regex(pattern):
    """GitHub's filter pattern: * (not /), ** (any), [...] one character,
    and ? / + making the preceding character optional / repeated. Raises
    Unreadable for a ? or + with no single character before it."""
    out, index = [], 0
    while index < len(pattern):
        char = pattern[index]
        if pattern.startswith('**/', index):
            out.append('(?:.*/)?')
            index += 3
        elif pattern.startswith('**', index):
            out.append('.*')
            index += 2
        elif char == '*':
            out.append('[^/]*')
            index += 1
        elif char in '?+':
            if not out or out[-1] in ('(?:.*/)?', '.*', '[^/]*') or out[-1].endswith(('?', '+')):
                raise Unreadable('filter pattern %r: %s without a character before it' % (pattern, char))
            out[-1] = '(?:%s)%s' % (out[-1], char)
            index += 1
        elif char == '[':
            end = pattern.find(']', index + 1)
            if end < 0:
                out.append(re.escape(char))
                index += 1
            else:
                out.append(pattern[index:end + 1])
                index = end + 1
        else:
            out.append(re.escape(char))
            index += 1
    return re.compile(''.join(out) + r'\Z')


def filter_matches(patterns, path):
    """Whether a paths list matches: the last matching pattern decides, `!` negates."""
    matched = False
    for pattern in patterns:
        negated = pattern.startswith('!')
        if glob_regex(pattern[1:] if negated else pattern).match(path):
            matched = not negated
    return matched


def pull_request_filter(lines):
    """(triggered, paths, paths_ignore) of the workflow's pull_request
    trigger: triggered is False when it has none; a list is None when the
    workflow sets no such filter. Raises Unreadable when it cannot tell."""
    nodes = ci_text.decode_yaml(lines)
    on = [node for node in nodes if node.path == () and node.key in ('on', 'true', True)]
    if not on:
        raise Unreadable('no on: trigger found')
    node = on[0]
    if node.value is None:
        events = flow_list(node.raw)
        if events is None:
            raise Unreadable('unreadable on: value')
        return bool({'pull_request', 'pull_request_target'} & set(events)), None, None
    if node.value:
        return node.value.strip() in ('pull_request', 'pull_request_target'), None, None
    events = [child for child in nodes if child.path == ('on',)]
    for event in events:
        if event.key not in ('pull_request', 'pull_request_target'):
            continue
        if event.value is None or event.value.strip() not in ('', '~', 'null'):
            raise Unreadable('unreadable %s trigger value' % event.key)
        filters = {'paths': None, 'paths-ignore': None}
        for child in nodes:
            if child.path != ('on', event.key) or child.key not in filters:
                continue
            if child.value is None:
                items = flow_list(child.raw)
                if items is None:
                    raise Unreadable('unreadable %s filter' % child.key)
            elif child.value:
                raise Unreadable('unreadable %s filter' % child.key)
            else:
                items = [item.value for item in nodes
                         if item.path == ('on', event.key, child.key, '-') and item.key is None]
                if any(item is None for item in items):
                    raise Unreadable('unreadable %s filter' % child.key)
            for item in items:
                glob_regex(item[1:] if item.startswith('!') else item)
            filters[child.key] = items
        return True, filters['paths'], filters['paths-ignore']
    return False, None, None


def triggers(paths, ignore, path):
    """Whether a pull request changing only path triggers the workflow."""
    if paths is not None and not filter_matches(paths, path):
        return False
    return not (ignore is not None and filter_matches(ignore, path))


def scan_workflow(path, root):
    """(trigger, [Invocation], [Finding]) of one workflow file."""
    relative = path.relative_to(root).as_posix()
    lines = path.read_text().splitlines()
    findings, invocations = [], []
    try:
        trigger = pull_request_filter(lines)
    except Unreadable as error:
        findings.append(Finding(relative, 1, 'cannot read the pull_request trigger: %s' % error))
        trigger = (False, None, None)
    workflow_dir = working_directory(ci_text.decode_yaml(lines), ())
    for name, first, last in jobs(lines):
        job_nodes = ci_text.decode_yaml(lines[first:last + 1])
        job_dir = working_directory([node for node in job_nodes if 'steps' not in node.path], (name,))
        default = job_dir if job_dir != '' else workflow_dir
        for start, body in steps(lines, first, last):
            nodes = ci_text.decode_yaml(body.splitlines())
            step_dir = default
            for node in nodes:
                if node.path == ('-',) and node.key == 'working-directory':
                    step_dir = node.value
            for node in nodes:
                text = '\n'.join(node.raw) if node.value is None else node.value
                if node.path != ('-',) or node.key != 'run':
                    if node.value is None and MENTION.search(text) and re.search(r'unittest|python', text):
                        findings.append(Finding(relative, start + 1 + node.line,
                                                'job %s: undecodable YAML mentions a test run' % name))
                    continue
                if node.value is None:
                    if MENTION.search(text):
                        findings.append(Finding(relative, start + 1 + node.line,
                                                'job %s: undecodable run: value mentions a test run' % name))
                    continue
                cwd = None
                if step_dir is not None and not re.search(r'\$', step_dir):
                    try:
                        cwd = relative_dir('', step_dir or '.')
                    except Unreadable:
                        cwd = None
                try:
                    for offset, kind, files in script_invocations(root, node.value, cwd):
                        line = start + 1 + min(node.value_line + offset, node.end)
                        invocations.append(Invocation(relative, line, kind, files))
                except Unreadable as error:
                    findings.append(Finding(relative, start + 1 + node.value_line,
                                            'job %s: cannot read a test run: %s' % (name, error)))
    return trigger, invocations, findings


def check(root, allowlist=None):
    root = Path(root)
    allowlist = ALLOWLIST if allowlist is None else allowlist
    findings = []
    covered = {}  # file -> [workflow] that run it on a pull request changing it
    ran = {}  # file -> [workflow] that run it, triggered or not
    for path in sorted((root / WORKFLOWS).glob('*.y*ml')):
        (triggered, paths, ignore), invocations, problems = scan_workflow(path, root)
        findings.extend(problems)
        for invocation in invocations:
            for name in invocation.files:
                ran.setdefault(name, []).append(invocation.workflow)
                if triggered and triggers(paths, ignore, name):
                    covered.setdefault(name, []).append(invocation.workflow)
    files = test_files(root)
    for name in files:
        if name in covered:
            continue
        if name in allowlist:
            continue
        if name in ran:
            message = ('runs only in %s, which no pull request changing this file triggers '
                       '(add a pull_request trigger or the file to its paths: filter)'
                       % ', '.join(sorted(set(ran[name]))))
        else:
            message = 'runs in no workflow (wire it into a job or allowlist it with a reason)'
        findings.append(Finding(name, 1, message))
    for name, reason in sorted(allowlist.items()):
        if not str(reason).strip():
            findings.append(Finding(name, 1, 'allowlist entry has no reason'))
        if name not in files:
            findings.append(Finding(name, 1, 'allowlisted test file does not exist (remove the entry)'))
        elif name in covered:
            findings.append(Finding(name, 1, 'allowlisted test file already runs in %s (remove the entry)'
                                    % ', '.join(sorted(set(covered[name])))))
    return findings


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.split('\n', 1)[0])
    parser.add_argument('--root', type=Path, default=ROOT, help='repository root')
    args = parser.parse_args(argv)
    findings = check(args.root)
    for finding in findings:
        print('%s:%d: %s' % finding)
    if findings:
        print('%d orphaned-test finding(s); see tools/check_orphaned_tests.py (issue #1599)' % len(findings),
              file=sys.stderr)
        return 1
    print('Every test_*.py file runs in a workflow a change to it triggers, or is allowlisted')
    return 0


if __name__ == '__main__':
    sys.exit(main())
