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
            self.write(root, 'tools/prod.py', bad)
            self.write(root, 'deploy/x/prod2.py', bad)
            for skipped in ('tools/test_x.py', 'tools/x_test.py', 'tools/conftest.py', 'tools/secret_ref.py',
                            'tools/check_secret_ref.py', '.github/codeql/fixtures/secret-ref/cases.py', 'node_modules/a.py', '.git/a.py', 'tools/__pycache__/a.py'):
                self.write(root, skipped, bad)
            self.write(root, 'tools/ok.py', "SecretRef('a')\n")
            self.write(root, 'tools/unrelated.py', 'def broken(:\n')
            self.assertEqual(check.check(Path(root)), ['deploy/x/prod2.py:1: SecretRef(...) takes exactly one '
                                                       'string literal',
                                                       'tools/prod.py:1: SecretRef(...) takes exactly one string '
                                                       'literal'])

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
