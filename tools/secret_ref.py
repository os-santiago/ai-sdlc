"""A reference to a Kubernetes Secret: its object name, never its data (#1827).

Installer code names Secrets all the time (to check that one exists, to label
it, to tell the operator which one to create) and never needs their values to
do so. When a plain string carries such a name in a variable called, say,
``SIM_SECRET``, CodeQL's name heuristics classify it as a secret value and
report every log line or file that mentions it (alerts 41-43, 48 and 56 were
all of this kind and each needed an owner dismissal).

A SecretRef makes the distinction explicit and checkable:

* it holds exactly one attribute, ``name``, validated as a Kubernetes object
  name (a DNS-1123 subdomain: lowercase alphanumerics, ``-`` and ``.``, at
  most 253 characters), and it is immutable;
* production code constructs it only from a string literal
  (tools/check_secret_ref.py fails CI otherwise), or derives it with
  ``scoped()``, so no runtime value can end up in it;
* callers render ``ref.name``. CodeQL does not propagate taint from an
  object to an attribute read, so a Secret name read this way is not reported,
  while a real credential value in the same code still is. The fixture under
  .github/codeql/fixtures/secret-ref, run by the codeql (python) job, keeps
  both halves of that claim true for the pinned CodeQL version.

A Secret's data never belongs here. Generated values stay in local variables
that go to the API server on stdin, as before, and CodeQL keeps tracking them.
"""
import hashlib
import re

import vuln_fetch

# A DNS-1123 subdomain, the name format of a Kubernetes Secret.
_NAME = re.compile(r'[a-z0-9](?:[-a-z0-9]*[a-z0-9])?(?:\.[a-z0-9](?:[-a-z0-9]*[a-z0-9])?)*')
MAX_NAME = 253
# scoped(): the first 16 hex characters of the SHA-256 of the lowercase
# repository (#1757 S8b, design v1.3 N3 option 1).
SCOPE_DIGITS = 16


class SecretRef:
    """The name of a Kubernetes Secret. See the module docstring."""

    __slots__ = ('name',)

    def __init_subclass__(cls, **kwargs):
        # A subclass would get a __dict__, a place for a value.
        raise TypeError('SecretRef cannot be subclassed')

    def __init__(self, name):
        if type(name) is not str or len(name) > MAX_NAME or not _NAME.fullmatch(name):
            raise ValueError('a SecretRef holds a Kubernetes Secret name (a DNS-1123 subdomain of at most %d '
                             'characters), never a value' % MAX_NAME)
        # A plain attribute store, not object.__setattr__: CodeQL models it, so
        # a value that reached this constructor would still be reported
        # wherever ref.name is logged or stored (the fixture checks it).
        self.name = name

    def __setattr__(self, attribute, value):
        # Only __init__'s single store of the validated name is allowed.
        if attribute != 'name' or hasattr(self, 'name'):
            raise AttributeError('SecretRef is immutable')
        object.__setattr__(self, attribute, value)

    def __delattr__(self, attribute):
        raise AttributeError('SecretRef is immutable')

    def __eq__(self, other):
        return type(other) is SecretRef and other.name == self.name

    def __hash__(self):
        return hash((SecretRef, self.name))

    def __repr__(self):
        return 'SecretRef(%r)' % self.name

    def scoped(self, repository):
        """This Secret's name for a repository home that is not the genesis
        home: the name, '-', and the first 16 hex characters of the SHA-256 of
        the lowercase repository (owner/name, validated). The repository's
        binding name is not a valid Secret name, so its digest stands in."""
        vuln_fetch.validate_repository(repository)
        return SecretRef(self.name + '-' + hashlib.sha256(repository.lower().encode()).hexdigest()[:SCOPE_DIGITS])
