#!/usr/bin/env python3
"""Check a branch before its independent audit is requested (issue #1774).

Each refusal cost a CI cycle or an audit round in the 2026-12-25 rework
analysis. This check prints one named reason per line and exits 1 when:

* ``stale-base``: HEAD does not contain the base ref (``origin/main`` unless
  ``--base`` names another), by ``git merge-base --is-ancestor``. The check
  never fetches: run ``git fetch origin main`` first. A base ref that does not
  resolve is ``base-missing``.
* ``suites-failed``: ``python -m unittest discover -s tools -p
  'test_check_*.py'`` exits nonzero (``suites-timeout`` when it outlasts
  ``--suite-timeout``). ``--skip-suites`` skips this check and says so.
* ``real-clock-wait``: a test file waits on the real clock and is not in the
  reviewed allowlist (tools/pre_audit_check_allowlist.txt). The test files are
  ``tools/test_*.py`` and every ``*_test.go`` under ``runtime/``. A wait is:

  - in Python, a call to ``time.sleep`` (also through ``import time as x`` or
    ``from time import sleep as y``) whose argument is not the literal ``0``;
    a reference to it that is not a call (``side_effect=time.sleep``); or
    ``time.sleep(`` with a non-zero argument inside a string literal, which
    is a script the test runs in a child process;
  - in Go, ``time.Sleep(`` with an argument other than ``0`` in code (not in
    a comment or string), outside the function passed to ``synctest.Test`` or
    ``synctest.Run``: inside that bubble the clock is fake.

The allowlist is fail-closed. Each line is ``path:reason`` (``#`` starts a
comment line). These are all findings: a line that is malformed, has an
empty reason or repeats a path (``allowlist-malformed``); and an entry whose
file no longer has a real-clock wait or does not exist (``allowlist-stale``).
So the list cannot rot. A test file that cannot be read or parsed with
certainty is ``unreadable-test``: it is reported, never skipped. Examples are
a syntax error, ``from time import *``, or Go imports of ``"time"`` under
another name.

Not modelled (documented limits): a sleep reached through an assignment
(``pause = time.sleep``, then ``pause(1)``) is seen only as the reference on
the assignment line. Other waits on the real clock (``Event.wait(5)``,
``select`` timeouts, ``time.After``) are not scanned.

The check is advisory. It never modifies files. It does not fetch. It runs
the suites with PYTHONDONTWRITEBYTECODE=1. Standard library only; no network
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
GO_SLEEP = re.compile(r'\btime\.Sleep\(')
GO_BUBBLE = re.compile(r'\bsynctest\.(?:Test|Run)\(')
GO_TIME_ALIAS = re.compile(r'(?m)^[ \t]*(?:import[ \t]+)?(?!import\b)([A-Za-z_.]\w*)[ \t]+"time"[ \t]*(?://.*)?$')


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

    waits, called = [], set()
    for node in ast.walk(tree):
        if isinstance(node, ast.Call) and is_sleep(node.func):
            called.add(id(node.func))
            args = list(node.args) + [k.value for k in node.keywords if k.arg == 'secs']
            if not (len(args) == 1 and _is_zero(args[0])):
                waits.append((node.lineno, ast.get_source_segment(text, node) or 'sleep call'))
    for node in ast.walk(tree):
        if is_sleep(node) and id(node) not in called and isinstance(node.ctx, ast.Load):
            waits.append((node.lineno, f'reference to {ast.get_source_segment(text, node)}'))
        elif isinstance(node, ast.Constant) and isinstance(node.value, str):
            for match in PY_STRING_SLEEP.finditer(node.value):
                if not ZERO.match(node.value, match.end()):
                    line = node.lineno + node.value.count('\n', 0, match.start())
                    waits.append((line, f'time.sleep in a child script: {node.value[match.start():match.end() + 12]!r}'))
    return sorted(waits)


def _go_spans(text):
    """Return (code mask, line starts): mask[i] is True for code characters."""
    mask = [True] * len(text)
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
        for k in range(i, end):
            mask[k] = False
        i = end
    return mask


def go_waits(text):
    """Return (line, description) for each real-clock time.Sleep in Go source."""
    mask = _go_spans(text)
    code = ''.join(ch if keep else (ch if ch == '\n' else ' ') for ch, keep in zip(text, mask))
    for alias in GO_TIME_ALIAS.finditer(text):
        if alias.group(1) != 'time':
            raise ValueError(f'"time" imported as {alias.group(1)}')
    bubbles = []
    for match in GO_BUBBLE.finditer(code):
        depth, k = 1, match.end()
        while k < len(code) and depth:
            depth += {'(': 1, ')': -1}.get(code[k], 0)
            k += 1
        if depth:
            raise ValueError('unbalanced synctest call')
        bubbles.append((match.end(), k))
    waits = []
    for match in GO_SLEEP.finditer(code):
        if ZERO.match(code, match.end()) or any(a <= match.start() < b for a, b in bubbles):
            continue
        line = code.count('\n', 0, match.start()) + 1
        end = code.find('\n', match.start())
        waits.append((line, text[match.start():end if end >= 0 else len(text)].strip()))
    return waits


def test_files(root):
    files = sorted(p for p in (root / 'tools').glob('test_*.py') if p.is_file())
    runtime = root / 'runtime'
    if runtime.is_dir():
        for directory, dirs, names in os.walk(runtime):
            dirs[:] = sorted(d for d in dirs if d not in SKIP_DIRS)
            files += sorted(Path(directory) / n for n in names if n.endswith('_test.go'))
    return files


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
    waiting = set()
    for path in test_files(root):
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


def run(root, base='origin/main', skip_suites=False, allowlist=None, suite_timeout=600.0):
    root = Path(root)
    findings = check_base(root, base)
    if not skip_suites:
        findings += check_suites(root, suite_timeout)
    findings += check_clock(root, Path(allowlist) if allowlist else root / ALLOWLIST)
    return findings


def main(argv=None):
    parser = argparse.ArgumentParser(
        description='Pre-audit check (issue #1774): base containment, checker suites and '
                    'real-clock waits in tests. Advisory and read-only.',
        epilog='The check never fetches: run "git fetch origin main" first so origin/main is '
               'current. Exit status 0 pass, 1 findings (one named reason per line).')
    parser.add_argument('--base', default='origin/main',
                        help='ref HEAD must contain (default: origin/main, as last fetched)')
    parser.add_argument('--skip-suites', action='store_true',
                        help='skip the tools/test_check_*.py suites (about 30 s); the output says so')
    parser.add_argument('--suite-timeout', type=float, default=600.0,
                        help='seconds the suites may run (default: 600)')
    parser.add_argument('--allowlist', help=f'allowlist file (default: {ALLOWLIST})')
    parser.add_argument('--root', default=str(ROOT), help='repository root (default: this checkout)')
    args = parser.parse_args(argv)
    findings = run(args.root, args.base, args.skip_suites, args.allowlist, args.suite_timeout)
    for finding in findings:
        print(finding)
    if findings:
        return 1
    print('pre-audit check passed' + (' (suites skipped: --skip-suites)' if args.skip_suites else ''))
    return 0


if __name__ == '__main__':
    sys.exit(main())
