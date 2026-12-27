#!/usr/bin/env python3
"""Keep SecretRef construction literal in shipped code (#1827).

tools/secret_ref.SecretRef carries a Kubernetes Secret's name, never its
value. What it can hold is closed at run time: only names in
secret_ref.DECLARED (or their scoped form), recomputed and validated on every
read of ``name``. This check adds a review-time rule on top, over every
Python file outside tests (``test_*.py``, ``*_test.py``, ``conftest.py``),
outside tools/secret_ref.py itself, this checker, and the CodeQL regression
fixture (``.github/codeql/fixtures/secret-ref/*.py``, which offers values to a
SecretRef on purpose). Every such file is parsed; there is no text
prefilter, so ``'Secret' 'Ref'`` is seen as the string ``'SecretRef'``.

Allowed uses of the name ``SecretRef`` (as ``SecretRef`` or as an attribute
``<module>.SecretRef``):

* a call with exactly one positional argument that is a string literal and
  no keyword or unpacked arguments: ``SecretRef('lightwell-sim-token')``;
* the class operand of ``isinstance(x, SecretRef)`` (alone or in a tuple
  literal);
* ``from secret_ref import SecretRef`` without ``as``.

Findings: a call with a variable, an expression, an f-string, keyword or
unpacked arguments; an alias (``R = SecretRef``, ``import ... as``); a
subclass; assigning, deleting or ``setattr``-ing an attribute of the
secret_ref module (``secret_ref.DECLARED = ...``, ``m._derive = ...`` for
``import secret_ref as m``) or of a class reached through an instance
(``type(ref).name = property(...)``, ``ref.__class__.x = ...``); ``object.__new__(SecretRef)``; rebinding the name; ``from
secret_ref import *``; the string ``'SecretRef'`` (``getattr(module,
'SecretRef')``, also when written as adjacent literals); and a file that
cannot be read or parsed.

Named residuals, not seen by this check: reaching the class through an
instance (``ref.__class__(v)``, ``type(ref)(v)``, ``object.__new__(type(ref))``
with ``object.__setattr__``) and through ``importlib``, ``vars()``,
``globals()`` or a module ``__dict__``. These construction routes are harmless
by construction: whatever they pass, the constructor refuses a name outside
DECLARED, and ``name`` refuses stored parts that do not validate, so they
yield no arbitrary string (tools/test_secret_ref.py exercises each route).
Monkeypatching that this check does not see is NOT harmless and is left to
review: the module reached through a plain alias (``m = secret_ref``),
``sys.modules``, ``vars(secret_ref)`` or ``secret_ref.__dict__``, and a class
reached through a variable (``cls = type(ref); cls.name = ...``).

Standard library only. Exit status 1 lists every finding.
"""
import argparse
import ast
from pathlib import Path
import sys

ROOT = Path(__file__).resolve().parents[1]
NAME = 'SecretRef'
MODULE = 'secret_ref'
DEFINITION = Path('tools') / 'secret_ref.py'
# The definition derives scoped names; this checker names the class it checks.
EXEMPT = {DEFINITION, Path('tools') / 'check_secret_ref.py'}
# The CodeQL regression fixture offers values to a SecretRef on purpose; the
# same files .github/codeql/codeql-config.yml excludes from the analysis.
FIXTURE = Path('.github') / 'codeql' / 'fixtures' / 'secret-ref'
SKIP_DIRS = {'.git', 'node_modules', '__pycache__', '.venv', 'venv', 'vendor', '.devin-worktrees'}


def is_test(path):
    return path.name.startswith('test_') or path.name.endswith('_test.py') or path.name == 'conftest.py'


def candidate_files(root):
    for path in sorted(root.rglob('*.py')):
        relative = path.relative_to(root)
        if (any(part in SKIP_DIRS for part in relative.parts[:-1]) or is_test(path) or relative in EXEMPT
                or relative.parent == FIXTURE):
            continue
        yield path, relative


def literal_call(call):
    return (len(call.args) == 1 and not call.keywords and isinstance(call.args[0], ast.Constant)
            and type(call.args[0].value) is str)


def is_reference(node):
    return (isinstance(node, ast.Name) and node.id == NAME) or (isinstance(node, ast.Attribute) and node.attr == NAME)


def docstrings(tree):
    found = set()
    for node in ast.walk(tree):
        if isinstance(node, (ast.Module, ast.ClassDef, ast.FunctionDef, ast.AsyncFunctionDef)) and node.body:
            first = node.body[0]
            if isinstance(first, ast.Expr) and isinstance(first.value, ast.Constant):
                found.add(id(first.value))
    return found


def module_aliases(tree):
    """The names a file binds to the secret_ref module."""
    aliases = set()
    for node in ast.walk(tree):
        if isinstance(node, ast.Import):
            for alias in node.names:
                if alias.name.split('.')[-1] == MODULE:
                    aliases.add(alias.asname or alias.name.split('.')[0])
        elif isinstance(node, ast.ImportFrom):
            for alias in node.names:
                if alias.name == MODULE:
                    aliases.add(alias.asname or alias.name)
    return aliases


def patched_object(node, aliases):
    """Whether node is the secret_ref module or a class reached through an
    instance (type(x), x.__class__), whose attributes must not be assigned."""
    return ((isinstance(node, ast.Name) and node.id in aliases)
            or (isinstance(node, ast.Attribute) and node.attr in (MODULE, '__class__'))
            or (isinstance(node, ast.Call) and isinstance(node.func, ast.Name) and node.func.id == 'type'
                and len(node.args) == 1))


def assigned_targets(node):
    if isinstance(node, (ast.Assign, ast.Delete)):
        targets = list(node.targets)
    elif isinstance(node, (ast.AugAssign, ast.AnnAssign)):
        targets = [node.target]
    else:
        return []
    flat = []
    while targets:
        target = targets.pop()
        if isinstance(target, (ast.Tuple, ast.List)):
            targets.extend(target.elts)
        elif isinstance(target, ast.Starred):
            targets.append(target.value)
        else:
            flat.append(target)
    return flat


def check_source(text, label):
    """The findings of one file's text, as 'label:line: reason' strings."""
    try:
        tree = ast.parse(text)
    except (SyntaxError, ValueError) as error:
        return ['%s:%s: unreadable: %s' % (label, getattr(error, 'lineno', 0) or 0, error.__class__.__name__)]
    findings = []
    allowed = set()
    for node in ast.walk(tree):
        if isinstance(node, ast.Call) and is_reference(node.func):
            if literal_call(node):
                allowed.add(id(node.func))
            else:
                findings.append((node.lineno, 'SecretRef(...) takes exactly one string literal'))
                allowed.add(id(node.func))
        elif (isinstance(node, ast.Call) and isinstance(node.func, ast.Name) and node.func.id == 'isinstance'
              and len(node.args) == 2 and not node.keywords):
            operand = node.args[1]
            for item in (operand.elts if isinstance(operand, ast.Tuple) else [operand]):
                if is_reference(item):
                    allowed.add(id(item))
        elif isinstance(node, ast.ImportFrom) and node.module and node.module.split('.')[-1] == MODULE:
            for alias in node.names:
                if alias.name == '*':
                    findings.append((node.lineno, 'star import from secret_ref hides SecretRef'))
                elif alias.name == NAME and alias.asname not in (None, NAME):
                    findings.append((node.lineno, 'SecretRef imported under another name'))
        elif isinstance(node, ast.ImportFrom):
            for alias in node.names:
                if alias.name == NAME or alias.asname == NAME:
                    findings.append((node.lineno, 'SecretRef imported from a module other than secret_ref'))
        elif isinstance(node, ast.Import):
            for alias in node.names:
                if alias.asname == NAME:
                    findings.append((node.lineno, 'a module imported as SecretRef'))
    aliases = module_aliases(tree)
    for node in ast.walk(tree):
        for target in assigned_targets(node):
            if isinstance(target, ast.Attribute) and patched_object(target.value, aliases):
                findings.append((node.lineno, 'secret_ref or a SecretRef class attribute reassigned (monkeypatch)'))
        if (isinstance(node, ast.Call) and isinstance(node.func, ast.Name) and node.func.id in ('setattr', 'delattr')
                and node.args and patched_object(node.args[0], aliases)):
            findings.append((node.lineno, 'setattr/delattr on secret_ref or a SecretRef class (monkeypatch)'))
    skip = docstrings(tree)
    for node in ast.walk(tree):
        if is_reference(node) and id(node) not in allowed:
            findings.append((node.lineno, 'SecretRef used other than as a literal call or isinstance operand'))
        elif isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef, ast.ClassDef)) and node.name == NAME:
            findings.append((node.lineno, 'SecretRef redefined'))
        elif isinstance(node, ast.arg) and node.arg == NAME:
            findings.append((node.lineno, 'SecretRef rebound as a parameter'))
        elif (isinstance(node, ast.Constant) and node.value == NAME and id(node) not in skip):
            findings.append((node.lineno, "the string 'SecretRef' (indirect lookup)"))
    return ['%s:%d: %s' % (label, line, reason) for line, reason in sorted(set(findings))]


def check(root):
    findings = []
    for path, relative in candidate_files(root):
        try:
            text = path.read_text(encoding='utf-8')
        except (OSError, UnicodeDecodeError) as error:
            findings.append('%s:0: unreadable: %s' % (relative, error.__class__.__name__))
            continue
        findings.extend(check_source(text, str(relative)))
    return findings


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument('--root', type=Path, default=ROOT)
    args = parser.parse_args(argv)
    findings = check(args.root)
    for finding in findings:
        print(finding)
    if findings:
        print('%d SecretRef finding(s); see tools/secret_ref.py' % len(findings), file=sys.stderr)
        return 1
    return 0


if __name__ == '__main__':
    sys.exit(main())
