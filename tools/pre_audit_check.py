#!/usr/bin/env python3
"""Check a branch before its independent audit is requested (issue #1774).

Each refusal cost a CI cycle or an audit round in the 2026-12-25 rework
analysis. This check prints one named reason per line and exits 1 when:

* ``stale-base``: HEAD does not contain the base ref (``origin/main`` unless
  ``--base`` names another), by ``git merge-base --is-ancestor``. The check
  never fetches: run ``git fetch origin main`` first. A base ref that does not
  resolve is ``base-missing``.
* ``dirty-tree``: the working tree has uncommitted or untracked changes, so
  the result would describe the tree rather than HEAD, the commit under
  review. ``--allow-dirty`` skips this and says so.
* ``suites-failed``: ``python -m unittest discover -s tools -p
  'test_check_*.py'`` exits nonzero (``suites-timeout`` when it outlasts
  ``--suite-timeout``). ``--skip-suites`` skips this check and says so.
* ``real-clock-wait``: a test file waits on the real clock and is not in the
  reviewed allowlist (tools/pre_audit_check_allowlist.txt). The test files are
  ``tools/test_*.py`` and every ``*_test.go`` under ``runtime/``. A wait is:

  - in Python, a call to ``time.sleep`` (also through ``import time as x`` or
    ``from time import sleep as y``) whose argument is not the literal ``0``;
    a reference to it that is not a call (``side_effect=time.sleep``),
    except inside the body of a ``with`` or a function decorated by
    ``patch('...time.sleep')`` / ``patch.object(time, 'sleep')``, where it is
    the fake; or
    ``time.sleep(`` with a non-zero argument inside a string literal, which
    is a script the test runs in a child process;
  - in Go, ``time.Sleep(`` with an argument other than ``0`` in code (not in
    a comment or string), outside the body of the function literal passed
    last to ``synctest.Test`` or ``synctest.Run``: inside that bubble the clock
    is fake (the other arguments are evaluated outside it).

The allowlist is fail-closed. Each line is ``path:reason`` (``#`` starts a
comment line). These are all findings: a line that is malformed, has an
empty reason or repeats a path (``allowlist-malformed``); and an entry whose
file no longer has a real-clock wait or does not exist (``allowlist-stale``).
So the list cannot rot. Entries are per file, as reviewed: a further wait in
a listed file is not refused (review the diff of a listed file for that). A test file that cannot be read or parsed with
certainty is ``unreadable-test``: it is reported, never skipped. Examples are
a syntax error, ``from time import *``, Go imports of ``"time"`` under
another name, a broken link, or a directory under runtime/ that cannot be
listed.

Not modelled (documented limits): a sleep reached through an assignment
(``pause = time.sleep``, then ``pause(1)``) is seen only as the reference on
the assignment line. Other waits on the real clock (``Event.wait(5)``,
``select`` timeouts, ``time.After``) are not scanned.

The check is advisory. It never modifies files. It does not fetch. It runs
the suites with PYTHONDONTWRITEBYTECODE=1. Running the suites executes the
checked-out tree's test code with your permissions: run it only on a
checkout you would run the tests of anyway. Standard library only; no network
access. Exit status: 0 pass, 1 findings, 2 usage error.
"""
import argparse
import ast
import os
from pathlib import Path, PurePosixPath
import re
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[1]
ALLOWLIST = 'tools/pre_audit_check_allowlist.txt'
SUITE_COMMAND = ('-m', 'unittest', 'discover', '-s', 'tools', '-p', 'test_check_*.py')
SKIP_DIRS = {'.git', 'node_modules', 'vendor', '__pycache__'}
ZERO = re.compile(r'\s*0+(?:\.0*)?\s*\)')
PY_STRING_SLEEP = re.compile(r'\btime\.sleep\(')
# Go allows space (and comments, which are blanked first) around the selector.
GO_SLEEP = re.compile(r'(?<![\w.])time\s*\.\s*Sleep\s*\(')
GO_BUBBLE = re.compile(r'(?<![\w.])synctest\s*\.\s*(?:Test|Run)\s*\(')
GO_TIME_ALIAS = re.compile(r'(?<![\w.])([A-Za-z_]\w*|\.)\s+"time"')
GO_FIRST_DECL = re.compile(r'(?m)^(?:func|type|var|const)\b')
CLOSERS = {'(': ')', '{': '}', '[': ']'}


def git(root, *args):
    return subprocess.run(('git', *args), cwd=root, capture_output=True, text=True, check=False)


def check_base(root, base):
    """Refuse when HEAD does not contain base. Never fetches."""
    resolved = git(root, 'rev-parse', '--verify', '--quiet', f'{base}^{{commit}}')
    if resolved.returncode != 0:
        return [f"base-missing: {base} does not resolve to a commit; run 'git fetch origin main' first"]
    ancestor = git(root, 'merge-base', '--is-ancestor', resolved.stdout.strip(), 'HEAD')
    if ancestor.returncode == 1:
        return [f'stale-base: HEAD does not contain {base}; merge {base} into the branch']
    if ancestor.returncode != 0:
        detail = ancestor.stderr.strip().splitlines()
        return [f"stale-base: cannot compare HEAD with {base}: {detail[-1] if detail else 'git failed'}"]
    return []


def check_clean(root):
    """Refuse when the working tree differs from HEAD: the result must describe HEAD."""
    status = git(root, '--no-optional-locks', 'status', '--porcelain')
    if status.returncode != 0:
        return ['dirty-tree: git status failed; cannot tell whether the result describes HEAD']
    changed = status.stdout.splitlines()
    if changed:
        return [f'dirty-tree: {len(changed)} uncommitted or untracked path(s); the result would not '
                'describe HEAD; commit or stash them (or pass --allow-dirty)']
    return []


def check_suites(root, timeout):
    """Run every tools/test_check_*.py suite through unittest discover."""
    env = dict(os.environ, PYTHONDONTWRITEBYTECODE='1')
    try:
        result = subprocess.run((sys.executable, *SUITE_COMMAND), cwd=root, env=env,
                                capture_output=True, text=True, timeout=timeout, check=False)
    except subprocess.TimeoutExpired:
        return [f"suites-timeout: python {' '.join(SUITE_COMMAND)} ran longer than {timeout:g}s"]
    if result.returncode != 0:
        sys.stderr.write(''.join(result.stderr.splitlines(keepends=True)[-40:]))
        return [f"suites-failed: python {' '.join(SUITE_COMMAND)} exited {result.returncode}"]
    return []


def _is_zero(node):
    return (isinstance(node, ast.Constant) and not isinstance(node.value, bool)
            and isinstance(node.value, (int, float)) and node.value == 0)


def python_waits(text):
    """Return (line, description) for each real-clock wait in Python source."""
    tree = ast.parse(text)
    modules, functions = set(), set()
    for node in ast.walk(tree):
        if isinstance(node, ast.Import):
            modules.update(a.asname or a.name for a in node.names if a.name == 'time')
        elif isinstance(node, ast.ImportFrom) and node.module == 'time' and not node.level:
            for alias in node.names:
                if alias.name == '*':
                    raise ValueError(f'line {node.lineno}: from time import * hides time.sleep')
                if alias.name == 'sleep':
                    functions.add(alias.asname or 'sleep')

    def is_sleep(node):
        return ((isinstance(node, ast.Attribute) and node.attr == 'sleep'
                 and isinstance(node.value, ast.Name) and node.value.id in modules)
                or (isinstance(node, ast.Name) and node.id in functions))

    def patches_sleep(node):
        """patch('...time.sleep') or patch.object(<time module>, 'sleep')."""
        if not isinstance(node, ast.Call):
            return False
        func, args = node.func, node.args
        name = func.attr if isinstance(func, ast.Attribute) else getattr(func, 'id', '')
        if name == 'patch':
            return (bool(args) and isinstance(args[0], ast.Constant) and isinstance(args[0].value, str)
                    and (args[0].value == 'time.sleep' or args[0].value.endswith('.time.sleep')))
        owner = func.value if isinstance(func, ast.Attribute) else None
        owner_name = owner.attr if isinstance(owner, ast.Attribute) else getattr(owner, 'id', '')
        return (name == 'object' and owner_name == 'patch' and len(args) >= 2
                and isinstance(args[0], ast.Name) and args[0].id in modules
                and isinstance(args[1], ast.Constant) and args[1].value == 'sleep')

    # Lines where time.sleep is the patched fake: a with body or a decorated function.
    fake = []
    for node in ast.walk(tree):
        if isinstance(node, (ast.With, ast.AsyncWith)) and any(patches_sleep(i.context_expr) for i in node.items):
            fake.append((node.body[0].lineno, node.body[-1].end_lineno))
        elif (isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef))
              and any(patches_sleep(d) for d in node.decorator_list)):
            fake.append((node.body[0].lineno, node.body[-1].end_lineno))

    def patched(node):
        return any(a <= node.lineno <= b for a, b in fake)

    waits, called = [], set()
    for node in ast.walk(tree):
        if isinstance(node, ast.Call) and is_sleep(node.func):
            called.add(id(node.func))
            args = list(node.args) + [k.value for k in node.keywords if k.arg == 'secs']
            if not (len(args) == 1 and _is_zero(args[0])) and not patched(node):
                waits.append((node.lineno, ast.get_source_segment(text, node) or 'sleep call'))
    for node in ast.walk(tree):
        if is_sleep(node) and id(node) not in called and isinstance(node.ctx, ast.Load) and not patched(node):
            waits.append((node.lineno, f'reference to {ast.get_source_segment(text, node)}'))
        elif isinstance(node, ast.Constant) and isinstance(node.value, str):
            for match in PY_STRING_SLEEP.finditer(node.value):
                if not ZERO.match(node.value, match.end()):
                    line = node.lineno + node.value.count('\n', 0, match.start())
                    waits.append((line, f'time.sleep in a child script: {node.value[match.start():match.end() + 12]!r}'))
    return sorted(waits)


def _go_spans(text):
    """Return [(start, end, kind)] for each comment and string or rune literal."""
    spans = []
    i, n = 0, len(text)
    while i < n:
        c = text[i]
        if text.startswith('//', i):
            end = text.find('\n', i)
            end = n if end < 0 else end
        elif text.startswith('/*', i):
            end = text.find('*/', i + 2)
            if end < 0:
                raise ValueError('unclosed block comment')
            end += 2
        elif c == '`':
            end = text.find('`', i + 1)
            if end < 0:
                raise ValueError('unclosed raw string')
            end += 1
        elif c in '"\'':
            end = i + 1
            while end < n and text[end] != c:
                if text[end] == '\n':
                    raise ValueError('unclosed string or rune literal')
                end += 2 if text[end] == '\\' else 1
            if end >= n:
                raise ValueError('unclosed string or rune literal')
            end += 1
        else:
            i += 1
            continue
        spans.append((i, end, 'comment' if c == '/' else 'string'))
        i = end
    return spans


def _blank(text, spans, kinds):
    """Replace the spans of the given kinds by spaces, keeping newlines and offsets."""
    out = list(text)
    for start, end, kind in spans:
        if kind in kinds:
            for k in range(start, end):
                if out[k] != '\n':
                    out[k] = ' '
    return ''.join(out)


def _close(code, k):
    """Return the index after the bracket matching code[k]; code has no literals."""
    stack = [CLOSERS[code[k]]]
    k += 1
    while k < len(code) and stack:
        if code[k] in CLOSERS:
            stack.append(CLOSERS[code[k]])
        elif code[k] in ')}]':
            if code[k] != stack.pop():
                raise ValueError('unbalanced brackets')
        k += 1
    if stack:
        raise ValueError('unbalanced brackets')
    return k


def _bubble_body(code, open_paren):
    """Return the span of the func literal body passed last to synctest.Test/Run, or None.

    Only that body runs inside the bubble; the other arguments are evaluated
    before it, on the real clock.
    """
    end = _close(code, open_paren) - 1
    last, k = open_paren + 1, open_paren + 1
    while k < end:
        if code[k] in CLOSERS:
            k = _close(code, k)
            continue
        if code[k] == ',' and code[k + 1:end].strip():
            last = k + 1
        k += 1
    literal = re.match(r'\s*func\s*\(', code[last:end])
    if not literal:
        return None
    k = _close(code, last + literal.end() - 1)
    brace = code.find('{', k, end)
    if brace < 0:
        return None
    close = _close(code, brace)
    if code[close:end].strip(' \t\n,'):
        return None  # func(){...}() is called before synctest: its body is on the real clock.
    return brace, close


def go_waits(text):
    """Return (line, description) for each real-clock time.Sleep in Go source."""
    spans = _go_spans(text)
    code = _blank(text, spans, {'comment', 'string'})
    first = GO_FIRST_DECL.search(code)
    header = _blank(text, spans, {'comment'})[:first.start() if first else len(text)]
    for alias in GO_TIME_ALIAS.finditer(header):
        if alias.group(1) != 'import':
            raise ValueError(f'"time" imported as {alias.group(1)}')
    bubbles = [body for match in GO_BUBBLE.finditer(code)
               if (body := _bubble_body(code, match.end() - 1))]
    waits = []
    for match in GO_SLEEP.finditer(code):
        if ZERO.match(code, match.end()) or any(a <= match.start() < b for a, b in bubbles):
            continue
        line = code.count('\n', 0, match.start()) + 1
        end = code.find('\n', match.start())
        waits.append((line, text[match.start():end if end >= 0 else len(text)].strip()))
    return waits


def test_files(root):
    """Return (files, findings). Broken links are kept so reading them fails loudly."""
    files = sorted(p for p in (root / 'tools').glob('test_*.py') if not p.is_dir())
    findings = []
    runtime = root / 'runtime'

    def unreadable(error):
        where = Path(error.filename).relative_to(root).as_posix() if error.filename else 'runtime'
        findings.append(f'unreadable-test: {where}: cannot list: {error.strerror or error}')

    if runtime.is_dir():
        for directory, dirs, names in os.walk(runtime, onerror=unreadable):
            dirs[:] = sorted(d for d in dirs if d not in SKIP_DIRS)
            files += sorted(Path(directory) / n for n in names if n.endswith('_test.go'))
    return files, findings


def read_allowlist(path):
    """Return ({path: reason}, findings)."""
    entries, findings = {}, []
    try:
        lines = path.read_text(encoding='utf-8').splitlines()
    except (OSError, UnicodeDecodeError) as error:
        return {}, [f'allowlist-malformed: {path.name}: cannot read: {error}']
    for number, raw in enumerate(lines, 1):
        line = raw.strip()
        if not line or line.startswith('#'):
            continue
        name, sep, reason = line.partition(':')
        name, reason = name.strip(), reason.strip()
        posix = PurePosixPath(name)
        if not sep or not name or posix.is_absolute() or '..' in posix.parts or '\\' in name:
            findings.append(f'allowlist-malformed: line {number}: expected path:reason, got {line!r}')
        elif not reason:
            findings.append(f'allowlist-malformed: line {number}: {name} has no reason')
        elif name in entries:
            findings.append(f'allowlist-malformed: line {number}: {name} is listed twice')
        else:
            entries[name] = reason
    return entries, findings


def check_clock(root, allowlist_path):
    entries, findings = read_allowlist(allowlist_path)
    files, listing = test_files(root)
    findings += listing
    waiting = set()
    for path in files:
        name = path.relative_to(root).as_posix()
        try:
            text = path.read_text(encoding='utf-8')
            waits = python_waits(text) if name.endswith('.py') else go_waits(text)
        except (OSError, UnicodeDecodeError, SyntaxError, ValueError) as error:
            findings.append(f'unreadable-test: {name}: {error}')
            continue
        if waits:
            waiting.add(name)
            if name not in entries:
                findings += [f'real-clock-wait: {name}:{line}: {what}' for line, what in waits]
    for name in entries:
        if name not in waiting:
            findings.append(f'allowlist-stale: {name}: no real-clock wait found; remove the entry')
    return findings


def run(root, base='origin/main', skip_suites=False, allowlist=None, suite_timeout=600.0,
        allow_dirty=False):
    root = Path(root)
    findings = check_base(root, base)
    if not allow_dirty:
        findings += check_clean(root)
    if not skip_suites:
        findings += check_suites(root, suite_timeout)
    findings += check_clock(root, Path(allowlist) if allowlist else root / ALLOWLIST)
    return findings


def main(argv=None):
    parser = argparse.ArgumentParser(
        description='Pre-audit check (issue #1774): base containment, checker suites and '
                    'real-clock waits in tests. Advisory and read-only.',
        epilog='The check never fetches: run "git fetch origin main" first so origin/main is '
               'current. It runs the tree\'s tools/test_check_*.py suites, so use it only on a '
               'checkout you trust. Exit status 0 pass, 1 findings (one named reason per line).')
    parser.add_argument('--base', default='origin/main',
                        help='ref HEAD must contain (default: origin/main, as last fetched)')
    parser.add_argument('--skip-suites', action='store_true',
                        help='skip the tools/test_check_*.py suites (about 30 s); the output says so')
    parser.add_argument('--allow-dirty', action='store_true',
                        help='do not refuse uncommitted or untracked changes (the result then '
                             'describes the working tree, not HEAD); the output says so')
    parser.add_argument('--suite-timeout', type=float, default=600.0,
                        help='seconds the suites may run (default: 600)')
    parser.add_argument('--allowlist', help=f'allowlist file (default: {ALLOWLIST})')
    parser.add_argument('--root', default=str(ROOT), help='repository root (default: this checkout)')
    args = parser.parse_args(argv)
    findings = run(args.root, args.base, args.skip_suites, args.allowlist, args.suite_timeout,
                   args.allow_dirty)
    notes = [note for flag, note in ((args.skip_suites, 'suites skipped: --skip-suites'),
                                     (args.allow_dirty, 'working tree not checked: --allow-dirty'))
             if flag]
    for finding in findings:
        print(finding)
    for note in notes:
        print(f'note: {note}')
    if findings:
        return 1
    print('pre-audit check passed')
    return 0


if __name__ == '__main__':
    sys.exit(main())
