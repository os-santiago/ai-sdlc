"""Tests for tools/check_secret_ref.py (#1827)."""
from pathlib import Path
import tempfile
import textwrap
import unittest
from unittest import mock

import check_secret_ref as check


def findings(source):
    return check.check_source(textwrap.dedent(source), 'x.py')


class CheckSourceTests(unittest.TestCase):
    def test_literal_construction_imports_and_isinstance_pass(self):
        self.assertEqual(findings('''
            """Docstring that mentions SecretRef and 'SecretRef'."""
            from secret_ref import SecretRef
            import secret_ref
            import secret_ref as refs
            A = SecretRef('lightwell-sim-token')
            B = (SecretRef('a'), secret_ref.SecretRef('b'), refs.SecretRef('c'))
            def f(x):
                """SecretRef"""
                return isinstance(x, SecretRef) or isinstance(x, (str, secret_ref.SecretRef))
            print(A.name, A.scoped('owner/name').name)
        '''), [])

    def test_every_non_literal_construction_is_a_finding(self):
        cases = {
            'SecretRef(value)': 'variable',
            "SecretRef('a' + value)": 'expression',
            "SecretRef(f'{value}')": 'f-string',
            "SecretRef(name='a')": 'keyword',
            "SecretRef('a', extra=value)": 'literal plus keyword',
            'SecretRef(*names)': 'star',
            'SecretRef(**kw)': 'double star',
            "SecretRef('a', 'b')": 'two arguments',
            'SecretRef()': 'no argument',
            'SecretRef(1)': 'non-string literal',
            "SecretRef(b'a')": 'bytes literal',
            'secret_ref.SecretRef(value)': 'attribute form with a variable',
        }
        for line, label in cases.items():
            with self.subTest(label):
                self.assertEqual(len(findings('from secret_ref import SecretRef\n' + line + '\n')), 1, line)

    def test_every_other_reference_is_a_finding(self):
        cases = {
            'R = SecretRef': 'alias',
            'class Holder(SecretRef):\n    pass': 'subclass',
            'ref = object.__new__(SecretRef)': 'object.__new__',
            'make = secret_ref.SecretRef': 'attribute alias',
            'SecretRef = str': 'rebinding',
            'def SecretRef():\n    pass': 'redefinition',
            'def f(SecretRef):\n    pass': 'parameter',
            "cls = getattr(secret_ref, 'SecretRef')": 'string lookup',
            "cls = getattr(secret_ref, 'Secret' 'Ref')": 'string lookup through adjacent literals',
            'from secret_ref import SecretRef as R': 'renamed import',
            'from secret_ref import *': 'star import',
            'from other import SecretRef': 'import from another module',
            'from other import Thing as SecretRef': 'something else imported as SecretRef',
            'import other as SecretRef': 'module imported as SecretRef',
            'isinstance(x, SecretRef, extra)': 'not a two-argument isinstance',
            'SecretRef.__new__(SecretRef)': 'dunder call',
        }
        for source, label in cases.items():
            with self.subTest(label):
                self.assertTrue(findings(source + '\n'), source)

    def test_monkeypatching_secret_ref_is_a_finding(self):
        cases = {
            'import secret_ref\nsecret_ref.DECLARED = frozenset({"x"})': 'module attribute',
            'import secret_ref as m\nm._derive = lambda b, r: b': 'module alias attribute',
            'from tools import secret_ref\nsecret_ref.DECLARED |= {"x"}': 'augmented assignment',
            'import tools.secret_ref\ntools.secret_ref.DECLARED = None': 'dotted module',
            'import secret_ref\ndel secret_ref._derive': 'delete',
            'import secret_ref\na, secret_ref.MAX_NAME = 1, 2': 'tuple target',
            'import secret_ref\nsetattr(secret_ref, "DECLARED", None)': 'setattr on the module',
            'type(ref).name = property(lambda self: "x")': 'class through type()',
            'ref.__class__.name = property(lambda self: "x")': 'class through __class__',
            'delattr(type(ref), "name")': 'delattr on a class through type()',
        }
        for source, label in cases.items():
            with self.subTest(label):
                self.assertTrue(any('monkeypatch' in finding for finding in findings(source + '\n')), source)

    def test_ordinary_attribute_writes_are_not_findings(self):
        self.assertEqual(findings('''
            import secret_ref
            holder.name = 'x'
            other.DECLARED = 1
            print(secret_ref.DECLARED, type(ref).__name__)
            setattr(holder, 'name', 'x')
            kind = type(ref)
        '''), [])

    def test_an_unparseable_file_is_a_finding(self):
        self.assertEqual(findings('SecretRef(\n'), ['x.py:1: unreadable: SyntaxError'])


class TreeTests(unittest.TestCase):
    def write(self, root, relative, text):
        path = Path(root, relative)
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text)

    def test_scans_production_files_and_skips_tests_exempt_and_vendored(self):
        with tempfile.TemporaryDirectory() as root:
            bad = 'SecretRef(value)\n'
            scanned = ['tools/prod.py', 'deploy/x/prod2.py',
                       # Names that only resemble the test patterns are production files (is_test is exact).
                       'tools/test.py', 'tools/latest_x.py', 'tools/contest.py', 'tools/x_tests.py',
                       'tools/attest_x.py', 'tools/conftest_x.py', 'tools/x_test.pyc.py',
                       # Only the fixture directory's own files are exempt, as in codeql-config.yml.
                       '.github/codeql/fixtures/secret-ref/sub/x.py', '.github/codeql/fixtures/other.py']
            for path in scanned:
                self.write(root, path, bad)
            for skipped in ('tools/test_x.py', 'tools/x_test.py', 'tools/conftest.py', 'tools/secret_ref.py',
                            'tools/check_secret_ref.py', '.github/codeql/fixtures/secret-ref/cases.py',
                            'node_modules/a.py', '.git/a.py', 'tools/__pycache__/a.py'):
                self.write(root, skipped, bad)
            self.write(root, 'tools/ok.py', "SecretRef('a')\n")
            self.write(root, 'tools/unrelated.py', 'x = 1\n')
            self.write(root, 'tools/broken.py', 'def broken(:\n')
            # No text prefilter: the file never spells SecretRef, the parsed string does.
            self.write(root, 'tools/lookup.py', "make = getattr(module, 'Secret' 'Ref')\n")
            expected = sorted(['%s:1: SecretRef(...) takes exactly one string literal' % path for path in scanned]
                              + ['tools/broken.py:1: unreadable: SyntaxError',
                                 "tools/lookup.py:1: the string 'SecretRef' (indirect lookup)"])
            self.assertEqual(sorted(check.check(Path(root))), expected)

    def test_an_undecodable_file_is_a_finding(self):
        with tempfile.TemporaryDirectory() as root:
            Path(root, 'a.py').write_bytes(b'\xff\xfe SecretRef')
            self.assertEqual(check.check(Path(root)), ['a.py:0: unreadable: UnicodeDecodeError'])

    def test_the_repository_passes(self):
        self.assertEqual(check.check(check.ROOT), [])

    def test_main_exit_status(self):
        with tempfile.TemporaryDirectory() as root:
            self.assertEqual(check.main(['--root', root]), 0)
            Path(root, 'a.py').write_text('SecretRef(v)\n')
            with mock.patch('sys.stdout'), mock.patch('sys.stderr'):
                self.assertEqual(check.main(['--root', root]), 1)


if __name__ == '__main__':
    unittest.main()
