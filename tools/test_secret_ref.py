"""Tests for tools/secret_ref.py (#1827): a SecretRef holds a declared Secret name, never a value."""
import copy
import hashlib
import pickle
import re
import unittest
from unittest import mock

import secret_ref
from secret_ref import SecretRef
import vuln_fetch

DNS_1123_SUBDOMAIN = re.compile(r'[a-z0-9](?:[-a-z0-9]*[a-z0-9])?(?:\.[a-z0-9](?:[-a-z0-9]*[a-z0-9])?)*')
VALUE = 'hunter2'  # a value that is also a valid Secret name shape: only DECLARED keeps it out


class SecretRefTests(unittest.TestCase):
    def test_every_declared_name_is_a_kubernetes_secret_name(self):
        self.assertTrue(secret_ref.DECLARED)
        for name in secret_ref.DECLARED:
            with self.subTest(name=name):
                self.assertTrue(DNS_1123_SUBDOMAIN.fullmatch(name) and len(name) <= 253)
                self.assertEqual(SecretRef(name).name, name)

    def test_refuses_every_undeclared_string_and_non_string(self):
        class Name(str):
            pass
        values = [VALUE, 'my-secret', 'ghp_' + 'A1' * 18, 'AKIA' + 'B' * 16, 'c2VjcmV0Cg==', 'p@ss', 'a b', '',
                  'arangodb ', 'ARANGODB', 'arangodb-0123456789abcdef', Name('arangodb'), b'arangodb', None, 3,
                  ['arangodb']]
        for value in values:
            with self.subTest(value=value):
                with self.assertRaises(ValueError):
                    SecretRef(value)

    def test_no_path_puts_a_value_in_a_secret_ref(self):
        """The routes tools/check_secret_ref.py does not see (its named residuals) and the fixture's codeql-residual
        lines: each one is refused, or yields only a declared name."""
        ref = SecretRef('arangodb')
        with self.subTest('instance class'):
            with self.assertRaises(ValueError):
                ref.__class__(VALUE)
        with self.subTest('type of an instance'):
            with self.assertRaises(ValueError):
                type(ref)(VALUE)
        with self.subTest('string lookup'):
            with self.assertRaises(ValueError):
                getattr(secret_ref, 'Secret' 'Ref')(VALUE)
        with self.subTest('object.__new__ with nothing stored'):
            with self.assertRaises(AttributeError):
                object.__new__(SecretRef).name
        with self.subTest('object.__new__ with a value as the base'):
            forged = object.__new__(SecretRef)
            object.__setattr__(forged, '_base', VALUE)
            with self.assertRaises(ValueError):
                forged.name
            with self.assertRaises(ValueError):
                repr(forged)
        with self.subTest('object.__new__ with a value as the repository'):
            forged = object.__new__(SecretRef)
            object.__setattr__(forged, '_base', 'arangodb')
            object.__setattr__(forged, '_repository', VALUE)
            with self.assertRaises(vuln_fetch.FetchError):
                forged.name
        with self.subTest('object.__new__ with a non-string repository'):
            forged = object.__new__(SecretRef)
            object.__setattr__(forged, '_base', 'arangodb')
            object.__setattr__(forged, '_repository', ['owner/name'])
            with self.assertRaises(ValueError):
                forged.name
        with self.subTest('copy and pickle keep the declared name'):
            scoped = ref.scoped('owner/name')
            for clone in (copy.copy(ref), copy.deepcopy(ref), pickle.loads(pickle.dumps(ref)),
                          pickle.loads(pickle.dumps(scoped))):
                self.assertIn(clone, (ref, scoped))

    def test_has_no_place_for_a_value(self):
        ref = SecretRef('arangodb')
        self.assertEqual(SecretRef.__slots__, ('_base', '_repository'))
        self.assertFalse(hasattr(ref, '__dict__'))
        for attribute in ('value', 'data', 'name', '_base'):
            with self.subTest(attribute=attribute):
                with self.assertRaises(AttributeError):
                    setattr(ref, attribute, 'arangodb')
        for attribute in ('name', '_base', '_repository'):
            with self.subTest(delete=attribute):
                with self.assertRaises(AttributeError):
                    delattr(ref, attribute)
        self.assertEqual(ref.name, 'arangodb')

    def test_a_repository_written_directly_is_validated_like_scoped(self):
        ref = SecretRef('arangodb')
        ref._repository = 'owner/../name'
        with self.assertRaises(vuln_fetch.FetchError):
            ref.name
        with self.assertRaises(AttributeError):
            ref._repository = 'owner/name'

    def test_cannot_be_subclassed(self):
        with self.assertRaises(TypeError):
            type('Holder', (SecretRef,), {})

    def test_equality_and_hash_follow_the_name(self):
        class Duck:
            name = 'arangodb'
        self.assertEqual(SecretRef('arangodb'), SecretRef('arangodb'))
        self.assertNotEqual(SecretRef('arangodb'), SecretRef('ortelius-admin'))
        self.assertNotEqual(SecretRef('arangodb'), 'arangodb')
        self.assertNotEqual(SecretRef('arangodb'), Duck())
        self.assertFalse(SecretRef('arangodb') == Duck())
        self.assertEqual(len({SecretRef('arangodb'), SecretRef('arangodb'), SecretRef('ortelius-admin')}), 2)
        self.assertEqual(repr(SecretRef('arangodb')), "SecretRef('arangodb')")

    def test_scoped_derives_the_1757_name(self):
        repository = 'Example-Org/Some.Repo'
        base = SecretRef('vulnerability-intake-issues')
        scoped = base.scoped(repository)
        expected = 'vulnerability-intake-issues-' + hashlib.sha256(repository.lower().encode()).hexdigest()[:16]
        self.assertEqual(scoped.name, expected)
        self.assertEqual(base.scoped(repository.lower()), scoped)
        self.assertNotEqual(base.scoped('example-org/other'), scoped)
        self.assertEqual(base.name, 'vulnerability-intake-issues')
        self.assertEqual(len(scoped.name), len(base.name) + 1 + secret_ref.SCOPE_DIGITS)
        with self.assertRaises(ValueError):
            scoped.scoped(repository)

    def test_scoped_refuses_a_repository_that_is_not_owner_name(self):
        for repository in ('owner', 'owner/../x', '../x', 'owner/', '/name', 'a/b/c', '', 'o/n\n', 'o/n x'):
            with self.subTest(repository=repository):
                with self.assertRaises(vuln_fetch.FetchError):
                    SecretRef('arangodb').scoped(repository)
        for repository in (None, b'owner/name', ['owner/name']):
            with self.subTest(repository=repository):
                with self.assertRaises(ValueError):
                    SecretRef('arangodb').scoped(repository)

    def test_scoped_refuses_a_name_that_would_be_too_long(self):
        long_base = 'x' * (253 - secret_ref.SCOPE_DIGITS)
        fits = 'x' * (252 - secret_ref.SCOPE_DIGITS)
        with mock.patch.object(secret_ref, 'DECLARED', frozenset({long_base, fits})):
            with self.assertRaises(ValueError):
                SecretRef(long_base).scoped('owner/name')
            self.assertEqual(len(SecretRef(fits).scoped('owner/name').name), 253)


if __name__ == '__main__':
    unittest.main()
