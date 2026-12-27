"""Tests for tools/secret_ref.py (#1827): a SecretRef holds a Secret name, never a value."""
import hashlib
import unittest

import secret_ref
from secret_ref import SecretRef
import vuln_fetch


class SecretRefTests(unittest.TestCase):
    def test_holds_a_kubernetes_secret_name(self):
        for name in ('arangodb', 'lightwell-sim-token', 'a', 'a.b-c.d0', '0', 'x' * 253):
            with self.subTest(name=name):
                self.assertEqual(SecretRef(name).name, name)

    def test_refuses_anything_that_is_not_a_secret_name(self):
        # Shapes a credential value takes: mixed case, '_', '/', '+', '=', ':', spaces, a leading or trailing
        # separator, empty, too long; and non-strings.
        values = ['ghp_' + 'A1' * 18, 'AKIA' + 'B' * 16, 'c2VjcmV0Cg==', 'p@ss', 'user:pass', 'a b', 'a/b',
                  'Abc', '-a', 'a-', '.a', 'a.', 'a..b', '', 'x' * 254, 'a\n', 'ä', b'arangodb', None, 3,
                  ['arangodb']]
        for value in values:
            with self.subTest(value=value):
                with self.assertRaises(ValueError):
                    SecretRef(value)

    def test_a_str_subclass_is_refused(self):
        class Name(str):
            pass
        with self.assertRaises(ValueError):
            SecretRef(Name('arangodb'))

    def test_has_no_place_for_a_value(self):
        ref = SecretRef('arangodb')
        self.assertEqual(SecretRef.__slots__, ('name',))
        self.assertFalse(hasattr(ref, '__dict__'))
        for attribute in ('value', 'data', 'name'):
            with self.subTest(attribute=attribute):
                with self.assertRaises(AttributeError):
                    setattr(ref, attribute, 'hunter2')
        with self.assertRaises(AttributeError):
            del ref.name
        self.assertEqual(ref.name, 'arangodb')

    def test_cannot_be_subclassed(self):
        with self.assertRaises(TypeError):
            type('Holder', (SecretRef,), {})

    def test_equality_and_hash_follow_the_name(self):
        self.assertEqual(SecretRef('a'), SecretRef('a'))
        self.assertNotEqual(SecretRef('a'), SecretRef('b'))
        self.assertNotEqual(SecretRef('a'), 'a')
        self.assertEqual(len({SecretRef('a'), SecretRef('a'), SecretRef('b')}), 2)
        self.assertEqual(repr(SecretRef('a')), "SecretRef('a')")

    def test_scoped_derives_the_1757_name(self):
        repository = 'Example-Org/Some.Repo'
        expected = 'vulnerability-intake-issues-' + hashlib.sha256(repository.lower().encode()).hexdigest()[:16]
        scoped = SecretRef('vulnerability-intake-issues').scoped(repository)
        self.assertEqual(scoped, SecretRef(expected))
        self.assertEqual(SecretRef('vulnerability-intake-issues').scoped(repository.lower()), scoped)
        self.assertEqual(len(scoped.name), len('vulnerability-intake-issues') + 1 + secret_ref.SCOPE_DIGITS)

    def test_scoped_refuses_a_repository_that_is_not_owner_name(self):
        for repository in ('owner', 'owner/../x', '../x', 'owner/', '/name', 'a/b/c', '', None, 'o/n\n'):
            with self.subTest(repository=repository):
                with self.assertRaises(vuln_fetch.FetchError):
                    SecretRef('arangodb').scoped(repository)

    def test_scoped_refuses_a_name_that_would_be_too_long(self):
        with self.assertRaises(ValueError):
            SecretRef('x' * (253 - secret_ref.SCOPE_DIGITS)).scoped('owner/name')
        self.assertEqual(len(SecretRef('x' * (252 - secret_ref.SCOPE_DIGITS)).scoped('owner/name').name), 253)


if __name__ == '__main__':
    unittest.main()
