"""A reference to a Kubernetes Secret: its object name, never its data (#1827).

Installer code names Secrets all the time (to check that one exists, to label
it, to tell the operator which one to create) and never needs their values to
do so. When a plain string carries such a name in a variable called, say,
``SIM_SECRET``, CodeQL's name heuristics classify it as a secret value and
report every log line or file that mentions it (alerts 41-43, 48 and 56 were
all of this kind and each needed an owner dismissal).

What a SecretRef can hold is closed at run time, whatever code builds it:

* a base name from DECLARED below, a reviewed list of literal Secret names;
* or, through ``scoped(repository)``, that base name, '-', and the first 16
  hex characters of the SHA-256 of a string that validates as owner/name
  (#1757 S8b). The repository string itself is never part of the name.

The name is not stored: ``name`` recomputes it from the stored base and
repository and validates both on every read. So an instance made without
the constructor (``object.__new__``, ``ref.__class__(value)``, ``type(ref)``,
copy or pickle) either yields one of those names or raises; it never yields
an arbitrary string. Adding a Secret name means adding it to DECLARED in a
reviewed change.

Callers render ``ref.name``. In CodeQL (2.27.7) taint on an object does not
flow to an attribute read, so a name read this way from a variable called
``*_SECRET`` is not reported; a value stored into an attribute of another
object is still tracked. tools/check_codeql_fixture.py (codeql (python) job)
pins both halves against the CLI the analysis uses. tools/check_secret_ref.py
(actionlint job) additionally keeps construction in shipped code literal.

A Secret's data never belongs here. Generated values stay in local variables
that go to the API server on stdin, and CodeQL keeps tracking them.
"""
import hashlib

import vuln_fetch

# Every Secret name a SecretRef may carry. Literal names only, each owned by
# the installer module named in its comment.
DECLARED = frozenset({
    # tools/inventory_remediation_install.py
    'lightwell-sim-token', 'remediation-trigger-lightwell',
    'arangodb', 'token-encryption', 'ortelius-admin-bootstrap', 'ortelius-admin',
    # tools/vulnerability_intake_install.py (scoped per home by #1757 S8b)
    'vulnerability-intake-github-read', 'vulnerability-intake-issues',
    'vulnerability-intake-lightwell', 'vulnerability-intake-model',
})
MAX_NAME = 253
# scoped(): the first 16 hex characters of the SHA-256 of the lowercase
# repository (#1757 S8b, design v1.3 N3 option 1).
SCOPE_DIGITS = 16


def _derive(base, repository):
    """The Secret name for a base name and an optional repository; raises
    unless the base is declared and the repository is owner/name."""
    if type(base) is not str or base not in DECLARED:
        raise ValueError('a SecretRef holds a declared Secret name (secret_ref.DECLARED), never a value')
    if repository is None:
        return base
    if type(repository) is not str:
        raise ValueError('a scoped SecretRef needs an owner/name repository')
    vuln_fetch.validate_repository(repository)
    name = base + '-' + hashlib.sha256(repository.lower().encode()).hexdigest()[:SCOPE_DIGITS]
    if len(name) > MAX_NAME:
        raise ValueError('scoped Secret name longer than %d characters' % MAX_NAME)
    return name


class SecretRef:
    """The name of a Kubernetes Secret. See the module docstring."""

    __slots__ = ('_base', '_repository')

    def __init_subclass__(cls, **kwargs):
        # A subclass would get a __dict__ and could override name.
        raise TypeError('SecretRef cannot be subclassed')

    def __init__(self, name):
        _derive(name, None)
        self._base = name

    def __setattr__(self, attribute, value):
        # Each slot is written at most once; name validates what was written.
        if attribute not in SecretRef.__slots__ or hasattr(self, attribute):
            raise AttributeError('SecretRef is immutable')
        object.__setattr__(self, attribute, value)

    def __delattr__(self, attribute):
        raise AttributeError('SecretRef is immutable')

    @property
    def name(self):
        return _derive(self._base, getattr(self, '_repository', None))

    def __eq__(self, other):
        return type(other) is SecretRef and other.name == self.name

    def __hash__(self):
        return hash((SecretRef, self.name))

    def __repr__(self):
        return 'SecretRef(%r)' % self.name

    def scoped(self, repository):
        """This Secret's name for a repository home that is not the genesis
        home: the base name, '-', and the first 16 hex characters of the
        SHA-256 of the lowercase repository (owner/name, validated). The
        repository's binding name is not a valid Secret name, so its digest
        stands in."""
        if type(repository) is not str:
            raise ValueError('a scoped SecretRef needs an owner/name repository')
        if getattr(self, '_repository', None) is not None:
            raise ValueError('a scoped SecretRef cannot be scoped again')
        _derive(self._base, repository)
        ref = SecretRef(self._base)
        ref._repository = repository
        return ref
