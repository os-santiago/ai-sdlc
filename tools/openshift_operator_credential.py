"""The installer-managed operator credential of ./install.sh openshift.

An OpenShift OAuth token, the usual result of a human `oc login`, expires
after about 24 hours, and every later up, status, down or bridge-sync then
fails with Unauthorized. With an operatorCredential block in the
configuration, a cluster administrator bootstraps once
(./install.sh openshift credentials bootstrap, or the first up), and every
later command authenticates as a dedicated service account instead:

- Identity: ServiceAccount ai-sdlc-operator in its own Namespace
  ai-sdlc-operator (no automounted token), bound by ClusterRoleBinding
  ai-sdlc-operator to operatorCredential.clusterRole (default cluster-admin:
  up's bootstrap tier creates ClusterRoles, ClusterRoleBindings, OLM
  Subscriptions, admission policies and namespaces, and an identity that can
  create the installer's roles holds escalate and bind, so it is
  cluster-admin-equivalent however its rules are listed), and by Role and
  RoleBinding ai-sdlc-operator-token to create serviceaccounts/token on its
  own name only (renewal; explicit, so it keeps working under a narrower
  clusterRole). It is never the installer identity: up still runs the
  installer, Helm and the production role as ai-sdlc-installer with a
  per-run token (openshift_installer_identity.Session), under its guard
  policies. down never removes the operator identity; credentials revoke
  does.
- Credential: a bounded TokenRequest token (operatorCredential.tokenSeconds,
  default 7 days, 1 hour to 30 days) in a token file (0600) beside a
  kubeconfig (0600) in a private directory (0700). The kubeconfig keeps the
  configured context's name and the cluster stanza (server, CA) of the
  configured kubeconfig, read one field at a time, and authenticates with
  tokenFile, so kubectl and Helm reread a renewed token. Both files are
  written atomically (a temporary 0600 file renamed over the target).
- Renewal: before acting, every command renews the token once less than
  half its granted lifetime (exp - iat, from the server's clock) is left,
  with a TokenRequest by the service account itself. An unexpired token
  that the API server rejects (401: the service account was deleted or
  recreated) is renewed with the configured administrator kubeconfig when
  that one still authenticates; otherwise the command stops with the
  bootstrap command to run. An expired token cannot renew itself.
- Opt-in only: longLivedToken stores the token of a
  kubernetes.io/service-account-token Secret, which never expires (valid
  until the Secret or the service account is deleted).

Tokens are read from kubectl's stdout or a Secret in memory, written only to
the token file, and never printed, logged or passed as an argument. The
bootstrap password (--admin-user with --password-stdin or --password-fd) is
read from stdin or a file descriptor, sent only over verified TLS to the
cluster's OAuth server, never stored; the OAuth token it yields lives in a
private temporary directory and is revoked (deleted) when the bootstrap ends.
Guide: docs/operations/openshift-operator-credential.md.
"""
import base64
from contextlib import contextmanager
import datetime
import fcntl
import getpass
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import shutil
import ssl
import stat
import subprocess
import sys
import tempfile
import time
from types import SimpleNamespace
import urllib.parse

import install
import openshift_installer_identity as installer_identity

NAMESPACE = 'ai-sdlc-operator'
SERVICE_ACCOUNT = 'ai-sdlc-operator'
USERNAME = 'system:serviceaccount:' + NAMESPACE + ':' + SERVICE_ACCOUNT
CLUSTER_ROLE_BINDING = 'ai-sdlc-operator'
TOKEN_ROLE = 'ai-sdlc-operator-token'
LONG_LIVED_SECRET = 'ai-sdlc-operator-long-lived'
DEFAULT_CLUSTER_ROLE = 'cluster-admin'
RBAC = 'rbac.authorization.k8s.io'
# The operator objects carry this annotation (the configuration's cluster
# name) and the cluster UID: never openshift_up's ownership annotations, so
# down, which removes what carries those, keeps the operator identity.
MARKER_ANNOTATION = 'ai-sdlc.io/operator-credential-cluster'
UID_ANNOTATION = 'ai-sdlc.io/operator-credential-cluster-uid'
PART_OF = {'app.kubernetes.io/part-of': 'ai-sdlc', 'app.kubernetes.io/component': 'operator-credential'}

DEFAULT_TOKEN_SECONDS = 7 * 86400
MIN_TOKEN_SECONDS, MAX_TOKEN_SECONDS = 3600, 30 * 86400
# Renew once less than this fraction of the granted lifetime is left.
RENEW_FRACTION = 0.5
# A token with less than this left that cannot be renewed stops the command:
# the command could outlive it (_usable_threshold).
MIN_USABLE_SECONDS = 6 * 3600
REQUEST_TIMEOUT = '30s'
COMMAND_SECONDS = 60
RBAC_WAIT_SECONDS = 60
SECRET_WAIT_SECONDS = 30
POLL_SECONDS = 2

MODES = ('tokenrequest', 'long-lived')
METADATA_VERSION = 'ai-sdlc.io/operator-credential/v1'
_CLUSTER_ROLE = re.compile(r'[a-z0-9]([-a-z0-9.:]{0,251}[a-z0-9])?')
_TOKEN = installer_identity._TOKEN
_OAUTH_TOKEN = re.compile(r'sha256~[A-Za-z0-9_-]{16,512}')
MAX_PASSWORD_BYTES = 4096
OAUTH_CLIENT = 'openshift-challenging-client'


def _now():
    return time.time()


class CredentialError(ValueError):
    """The operator credential cannot be used or renewed; the message names
    the command that fixes it."""


def bootstrap_command(config_path='FILE'):
    return ('./install.sh openshift credentials bootstrap --config ' + str(config_path)
            + ' --admin-user USER --password-stdin (or with a valid cluster administrator kubeconfig as "kubeconfig")')


# --- configuration ------------------------------------------------------------

def default_kubeconfig(cluster):
    base = Path(os.environ.get('XDG_CONFIG_HOME', Path.home() / '.config'))
    return base / 'ai-sdlc' / 'operator' / cluster / 'kubeconfig'


def validate(config, integer, string, boolean, fields):
    """operatorCredential, with openshift_up's field helpers."""
    if 'operatorCredential' not in config:
        return
    block = config['operatorCredential']
    fields(block, 'operatorCredential', (), ('kubeconfig', 'tokenSeconds', 'clusterRole', 'longLivedToken'))
    if 'kubeconfig' in block:
        string(block['kubeconfig'], 'operatorCredential.kubeconfig')
    if 'tokenSeconds' in block:
        integer(block['tokenSeconds'], 'operatorCredential.tokenSeconds', MIN_TOKEN_SECONDS, MAX_TOKEN_SECONDS)
    if 'clusterRole' in block:
        string(block['clusterRole'], 'operatorCredential.clusterRole', _CLUSTER_ROLE, 253)
    boolean(block.get('longLivedToken', False), 'operatorCredential.longLivedToken')
    if block.get('longLivedToken') and 'tokenSeconds' in block:
        raise ValueError('operatorCredential.tokenSeconds does not apply with longLivedToken (that token never expires)')
    if config.get('installerIdentity', {}).get('mode', installer_identity.DEFAULT_MODE) != 'serviceaccount':
        raise ValueError('operatorCredential requires installerIdentity.mode serviceaccount: the operator identity '
                         'bootstraps, the installer service account installs')


def enabled(config):
    return 'operatorCredential' in config


def settings(config):
    block = config.get('operatorCredential') or {}
    return {'kubeconfig': Path(block.get('kubeconfig') or default_kubeconfig(config['cluster'])),
            'tokenSeconds': block.get('tokenSeconds', DEFAULT_TOKEN_SECONDS),
            'clusterRole': block.get('clusterRole', DEFAULT_CLUSTER_ROLE),
            'mode': 'long-lived' if block.get('longLivedToken') else 'tokenrequest'}


def record_in_config(config_path, kubeconfig, log):
    """Write operatorCredential.kubeconfig into the configuration file
    (atomically, same mode). Returns whether the file changed."""
    path = Path(config_path).expanduser()
    document = json.loads(path.read_text())
    block = document.get('operatorCredential')
    if not isinstance(block, dict):
        block = document['operatorCredential'] = {}
    current = block.get('kubeconfig')
    if current is not None and (path.resolve().parent / Path(current).expanduser()).resolve() == Path(kubeconfig).resolve():
        return False
    block['kubeconfig'] = str(kubeconfig)
    _replace_json(path, document)
    log('Recorded operatorCredential.kubeconfig = ' + str(kubeconfig) + ' in ' + str(path))
    return True


def remove_from_config(config_path):
    """Remove the operatorCredential block (after a revoke); returns it."""
    path = Path(config_path).expanduser()
    document = json.loads(path.read_text())
    block = document.pop('operatorCredential', None)
    if block is not None:
        _replace_json(path, document)
    return block


def _replace_json(path, document):
    path = path.resolve()  # a linked configuration stays linked
    mode = stat.S_IMODE(path.stat().st_mode)
    temporary = path.with_name('.' + path.name + '.new')
    temporary.unlink(missing_ok=True)
    fd = os.open(temporary, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, mode)
    with os.fdopen(fd, 'w') as output:
        output.write(json.dumps(document, indent=2) + '\n')
    os.replace(temporary, path)


# --- the cluster objects --------------------------------------------------------

def _meta(name, cluster, cluster_uid, namespace=None):
    meta = {'name': name, 'labels': dict(PART_OF),
            'annotations': {MARKER_ANNOTATION: cluster, UID_ANNOTATION: cluster_uid}}
    if namespace:
        meta['namespace'] = namespace
    return meta


def token_rule():
    """The one rule of Role ai-sdlc-operator-token."""
    return {'apiGroups': [''], 'resources': ['serviceaccounts/token'], 'verbs': ['create'],
            'resourceNames': [SERVICE_ACCOUNT]}


def subject():
    return {'kind': 'ServiceAccount', 'name': SERVICE_ACCOUNT, 'namespace': NAMESPACE}


def objects(cluster, cluster_uid='CLUSTER_UID', cluster_role=DEFAULT_CLUSTER_ROLE, long_lived=False):
    """(resource, object) in creation order; deletion goes the other way."""
    items = [
        ('namespaces', {'apiVersion': 'v1', 'kind': 'Namespace', 'metadata': _meta(NAMESPACE, cluster, cluster_uid)}),
        ('serviceaccounts', {'apiVersion': 'v1', 'kind': 'ServiceAccount',
                             'metadata': _meta(SERVICE_ACCOUNT, cluster, cluster_uid, NAMESPACE),
                             'automountServiceAccountToken': False}),
        ('roles.' + RBAC, {'apiVersion': RBAC + '/v1', 'kind': 'Role', 'metadata': _meta(TOKEN_ROLE, cluster, cluster_uid, NAMESPACE),
                           'rules': [token_rule()]}),
        ('rolebindings.' + RBAC, {'apiVersion': RBAC + '/v1', 'kind': 'RoleBinding',
                                  'metadata': _meta(TOKEN_ROLE, cluster, cluster_uid, NAMESPACE),
                                  'roleRef': {'apiGroup': RBAC, 'kind': 'Role', 'name': TOKEN_ROLE}, 'subjects': [subject()]}),
        ('clusterrolebindings.' + RBAC, {'apiVersion': RBAC + '/v1', 'kind': 'ClusterRoleBinding',
                                         'metadata': _meta(CLUSTER_ROLE_BINDING, cluster, cluster_uid),
                                         'roleRef': {'apiGroup': RBAC, 'kind': 'ClusterRole', 'name': cluster_role},
                                         'subjects': [subject()]}),
    ]
    if long_lived:
        secret_meta = _meta(LONG_LIVED_SECRET, cluster, cluster_uid, NAMESPACE)
        secret_meta['annotations']['kubernetes.io/service-account.name'] = SERVICE_ACCOUNT
        items.append(('secrets', {'apiVersion': 'v1', 'kind': 'Secret', 'type': 'kubernetes.io/service-account-token',
                                  'metadata': secret_meta}))
    return items


# What must match in an existing object, by kind (the rest is the server's).
_COMPARED = {'ServiceAccount': ('automountServiceAccountToken',), 'Role': ('rules',),
             'RoleBinding': ('roleRef', 'subjects'), 'ClusterRoleBinding': ('roleRef', 'subjects'),
             'Namespace': (), 'Secret': ('type',)}


def _owned(item, cluster):
    return ((item.get('metadata') or {}).get('annotations') or {}).get(MARKER_ANNOTATION) == cluster


# --- kubectl ---------------------------------------------------------------------

def _kubectl(binary, kubeconfig, context):
    return [binary, '--kubeconfig', str(kubeconfig), '--context', context, '--request-timeout', REQUEST_TIMEOUT]


TIMED_OUT = 'timed out after %d s' % COMMAND_SECONDS
_KINDS = {'unauthorized': 'Unauthorized', 'forbidden': 'Forbidden', 'not-found': 'NotFound', 'unavailable': 'unavailable'}


def _call(run, command, **options):
    """run with captured output and the command bound; a timeout becomes a
    failed result, so callers handle it like any other failure."""
    try:
        return run(command, capture_output=True, check=False, timeout=COMMAND_SECONDS, **options)
    except subprocess.TimeoutExpired:
        return SimpleNamespace(returncode=124, stdout='', stderr=TIMED_OUT)


def _detail(stderr):
    """What a failure may show: its kind, plus the structural line
    install.run would show (never other stderr text, which can echo
    request data)."""
    if (stderr or '').strip() == TIMED_OUT:
        return TIMED_OUT
    kept = install._structural_stderr(stderr)
    label = _KINDS[classify(stderr)]
    return label + (' (' + kept.splitlines()[-1] + ')' if kept else '')


def classify(stderr):
    """unauthorized, forbidden, not-found or unavailable, from kubectl's stderr."""
    text = (stderr or '').lower()
    if 'unauthorized' in text or 'must be logged in' in text or 'provide credentials' in text:
        return 'unauthorized'
    if 'forbidden' in text:
        return 'forbidden'
    if 'notfound' in text or 'not found' in text:
        return 'not-found'
    return 'unavailable'


class MintError(Exception):
    def __init__(self, kind, detail):
        super().__init__(kind + ': ' + detail)
        self.kind, self.detail = kind, detail


def mint(run, kubectl, seconds):
    """A TokenRequest for the operator service account; the token is
    returned in memory only (kubectl's stdout is never shown)."""
    result = _call(run, kubectl + ['create', 'token', SERVICE_ACCOUNT, '-n', NAMESPACE, '--duration', '%ds' % seconds])
    token = (result.stdout or '').strip() if result.returncode == 0 else ''
    if not _TOKEN.fullmatch(token):
        raise MintError(classify(result.stderr) if result.returncode else 'unavailable',
                        _detail(result.stderr) if result.returncode else 'no token returned')
    return token


def whoami(run, kubectl):
    """('ok', username) or (kind, detail): one SelfSubjectReview."""
    result = _call(run, kubectl + ['auth', 'whoami', '-o', 'json'])
    if result.returncode != 0:
        return classify(result.stderr), _detail(result.stderr)
    try:
        username = json.loads(result.stdout or '{}').get('status', {}).get('userInfo', {}).get('username')
    except (ValueError, AttributeError):
        username = None
    return ('ok', username) if isinstance(username, str) and username else ('unavailable', 'no user name in the review')


def cluster_uid(run, kubectl):
    result = _call(run, kubectl + ['get', 'namespace', 'kube-system', '-o', 'jsonpath={.metadata.uid}'])
    uid = (result.stdout or '').strip() if result.returncode == 0 else ''
    if not uid:
        raise CredentialError('Cannot read the cluster identity as the administrator (%s)' % _detail(result.stderr))
    return uid


def _get(run, kubectl, resource, name, namespace=None):
    command = kubectl + ['get', resource, name] + (['-n', namespace] if namespace else []) + ['--ignore-not-found', '-o', 'json']
    result = _call(run, command)
    if result.returncode != 0:
        raise CredentialError('Cannot read %s %s (%s)' % (resource, name, _detail(result.stderr)))
    return json.loads(result.stdout) if (result.stdout or '').strip() else None


def _change(run, kubectl, verb, item):
    result = _call(run, kubectl + [verb, '-f', '-'], input=json.dumps(item, sort_keys=True))
    if result.returncode != 0:
        # The objects hold no Secret data; the kind and name are enough.
        raise CredentialError('Cannot %s %s %s (%s)' % (verb, item['kind'], item['metadata']['name'],
                                                      classify(result.stderr)))


def _delete(run, kubectl, resource, name, namespace=None):
    command = kubectl + ['delete', resource, name] + (['-n', namespace] if namespace else []) + ['--ignore-not-found',
                                                                                                 '--wait=false']
    result = _call(run, command)
    return result.returncode == 0, ('' if result.returncode == 0 else _detail(result.stderr))


def apply_objects(run, kubectl, cluster, uid, cluster_role, long_lived):
    """Create what is absent, bring owned objects to the desired fields,
    refuse objects this installation did not create (never adopted), and
    delete an owned long-lived Secret when longLivedToken is off (that
    revokes its token). Returns {name: action}."""
    report = {}
    for resource, item in objects(cluster, uid, cluster_role, long_lived):
        meta = item['metadata']
        current = _get(run, kubectl, resource, meta['name'], meta.get('namespace'))
        key = item['kind'] + '/' + meta['name']
        if current is None:
            _change(run, kubectl, 'create', item)
            report[key] = 'created'
            continue
        if not _owned(current, cluster):
            raise CredentialError(item['kind'] + ' ' + meta['name'] + ' exists but this installation\'s credential '
                                  'bootstrap did not create it (no ' + MARKER_ANNOTATION + ': ' + cluster + '); it is never '
                                  'adopted. Remove it or choose another cluster name. Nothing else was changed')
        if all(current.get(field) == item.get(field) for field in _COMPARED[item['kind']]):
            report[key] = 'present'
            continue
        if item['kind'] in ('RoleBinding', 'ClusterRoleBinding') and current.get('roleRef') != item['roleRef']:
            # roleRef is immutable: delete, then create.
            ok, detail = _delete(run, kubectl, resource, meta['name'], meta.get('namespace'))
            if not ok:
                raise CredentialError('Cannot delete ' + key + ' to change its role (' + detail + ')')
            _change(run, kubectl, 'create', item)
            report[key] = 'recreated'
        else:
            item = dict(item, metadata=dict(meta, resourceVersion=(current.get('metadata') or {}).get('resourceVersion')))
            _change(run, kubectl, 'replace', item)
            report[key] = 'updated'
    if not long_lived:
        current = _get(run, kubectl, 'secrets', LONG_LIVED_SECRET, NAMESPACE)
        if current is not None and _owned(current, cluster):
            ok, detail = _delete(run, kubectl, 'secrets', LONG_LIVED_SECRET, NAMESPACE)
            if not ok:
                raise CredentialError('Cannot delete the long-lived token Secret (' + detail + ')')
            report['Secret/' + LONG_LIVED_SECRET] = 'deleted (its token no longer authenticates)'
    return report


def read_long_lived_token(run, kubectl, sleep=time.sleep, clock=time.monotonic):
    """The token the token controller writes into the opt-in Secret, decoded
    in memory; never printed."""
    deadline = clock() + SECRET_WAIT_SECONDS
    while True:
        result = _call(run, kubectl + ['get', 'secret', LONG_LIVED_SECRET, '-n', NAMESPACE, '-o', 'jsonpath={.data.token}'])
        encoded = (result.stdout or '').strip() if result.returncode == 0 else ''
        if encoded:
            try:
                token = base64.b64decode(encoded, validate=True).decode('ascii').strip()
            except (ValueError, UnicodeError):
                token = ''
            if _TOKEN.fullmatch(token):
                return token
            raise CredentialError('The long-lived token Secret holds no usable token')
        if clock() >= deadline:
            raise CredentialError('The token controller did not fill Secret %s/%s within %d s'
                                  % (NAMESPACE, LONG_LIVED_SECRET, SECRET_WAIT_SECONDS))
        sleep(POLL_SECONDS)


# --- local files ----------------------------------------------------------------

def _uid():
    return os.getuid()


def _check_directory(path, tighten=False):
    """The credential directory: a plain directory of this user, 0700
    (tightened to 0700 when tighten, refused otherwise)."""
    path = Path(path)
    status = path.lstat()
    # lstat never follows a link: name it in its own refusal (the S_ISDIR
    # check below would refuse it too, without saying why).
    if stat.S_ISLNK(status.st_mode):
        raise CredentialError('The operator credential directory ' + str(path) + ' is a symbolic link, not a plain '
                              'directory; refusing')
    if not stat.S_ISDIR(status.st_mode):
        raise CredentialError('The operator credential directory ' + str(path) + ' is not a plain directory; refusing')
    if status.st_uid != _uid():
        raise CredentialError('The operator credential directory ' + str(path) + ' belongs to another user; refusing')
    if stat.S_IMODE(status.st_mode) != 0o700:
        if not tighten:
            raise CredentialError('The operator credential directory ' + str(path) + ' has mode %o, not 700; refusing '
                                  '(credentials refresh tightens it)' % stat.S_IMODE(status.st_mode))
        path.chmod(0o700)
    return path


def _private_directory(path):
    """Created 0700 when absent, then _check_directory with tightening."""
    Path(path).mkdir(parents=True, exist_ok=True, mode=0o700)
    return _check_directory(path, tighten=True)


def _check_private_file(path):
    status = Path(path).lstat()
    if stat.S_ISLNK(status.st_mode) or not stat.S_ISREG(status.st_mode):
        raise CredentialError(str(path) + ' is not a regular file; refusing the operator credential')
    if status.st_uid != _uid():
        raise CredentialError(str(path) + ' belongs to another user; refusing the operator credential')
    if stat.S_IMODE(status.st_mode) & 0o077:
        raise CredentialError(str(path) + ' is readable by other users (mode %o); refusing the operator credential. '
                              'Run chmod 600 on it, then credentials refresh (or revoke it if it was exposed)'
                              % stat.S_IMODE(status.st_mode))


write_private = installer_identity._write_private


def kubeconfig_document(stanza, context, token_file):
    """The operator kubeconfig: the configured context's name, the
    configured cluster stanza (server and CA pinned at bootstrap), the
    token by file."""
    return {'apiVersion': 'v1', 'kind': 'Config', 'preferences': {},
            'clusters': [{'name': NAMESPACE, 'cluster': dict(stanza)}],
            'users': [{'name': SERVICE_ACCOUNT, 'user': {'tokenFile': str(token_file)}}],
            'contexts': [{'name': context, 'context': {'cluster': NAMESPACE, 'user': SERVICE_ACCOUNT}}],
            'current-context': context}


def _iso(seconds):
    if seconds is None:
        return None
    return datetime.datetime.fromtimestamp(seconds, datetime.timezone.utc).strftime('%Y-%m-%dT%H:%M:%SZ')


class Credential:
    """The operator credential's files: kubeconfig, token and metadata
    (credential.json: no secret), and its renewal lock."""

    def __init__(self, config, binary, run, clock=None, log=None):
        self.config, self.binary, self.run, self.clock = config, binary, run, clock or (lambda: _now())
        self.log = log or (lambda message: print(message, file=sys.stderr, flush=True))
        self.settings = settings(config)
        self.kubeconfig = self.settings['kubeconfig'].expanduser().absolute()
        self.directory = self.kubeconfig.parent
        self.token_file = self.directory / 'token'
        self.metadata_file = self.directory / 'credential.json'

    def exists(self):
        """All three entries exist (whatever they are: the checks that read
        them refuse a link, a directory or another user's file)."""
        return all(os.path.lexists(path) for path in (self.kubeconfig, self.token_file, self.metadata_file))

    def kubectl(self):
        return _kubectl(self.binary, self.kubeconfig, self.config['context'])

    def admin_kubectl(self, kubeconfig=None):
        return _kubectl(self.binary, kubeconfig or self.config['kubeconfig'], self.config['context'])

    @contextmanager
    def lock(self):
        """One renewal at a time (a command, the timer)."""
        _private_directory(self.directory)
        fd = os.open(self.directory / '.lock', os.O_RDWR | os.O_CREAT | os.O_CLOEXEC | os.O_NOFOLLOW, 0o600)
        try:
            fcntl.flock(fd, fcntl.LOCK_EX)
            yield
        finally:
            os.close(fd)

    def metadata(self):
        _check_private_file(self.metadata_file)
        try:
            document = json.loads(self.metadata_file.read_text())
        except ValueError:
            raise CredentialError('The operator credential metadata ' + str(self.metadata_file) + ' is not valid JSON') from None
        if not isinstance(document, dict) or document.get('apiVersion') != METADATA_VERSION:
            raise CredentialError('The operator credential metadata ' + str(self.metadata_file) + ' is not recognized')
        if document.get('cluster') != self.config['cluster']:
            raise CredentialError('The operator credential at ' + str(self.kubeconfig) + ' belongs to cluster '
                                  + json.dumps(document.get('cluster')) + ', not ' + self.config['cluster'])
        return document

    def token(self):
        _check_private_file(self.token_file)
        _check_private_file(self.kubeconfig)
        token = self.token_file.read_text().strip()
        if not _TOKEN.fullmatch(token):
            raise CredentialError('The operator token file ' + str(self.token_file) + ' holds no usable token')
        return token

    def store(self, token, metadata, stanza=None):
        """Token, then kubeconfig (bootstrap only), then metadata: each atomic."""
        _private_directory(self.directory)
        write_private(self.token_file, token + '\n')
        if stanza is not None:
            write_private(self.kubeconfig, json.dumps(kubeconfig_document(stanza, self.config['context'], self.token_file),
                                                      indent=2) + '\n')
        write_private(self.metadata_file, json.dumps(metadata, indent=2, sort_keys=True) + '\n')

    def describe(self, token, renewed_by, base=None):
        """The metadata of a token (no secret)."""
        lifetime = installer_identity.token_lifetime(token)
        expiry = installer_identity.token_expiry(token)
        document = dict(base or {})
        document.update({'apiVersion': METADATA_VERSION, 'cluster': self.config['cluster'], 'serviceAccount': USERNAME,
                         'mode': self.settings['mode'], 'renewedAt': _iso(self.clock()), 'renewedBy': renewed_by,
                         'grantedSeconds': lifetime, 'expiresAt': _iso(expiry)})
        if self.settings['mode'] == 'tokenrequest':
            document['tokenSeconds'] = self.settings['tokenSeconds']
        else:
            document.pop('tokenSeconds', None)
        return document

    def remove_files(self):
        removed = []
        for path in (self.token_file, self.kubeconfig, self.metadata_file, self.directory / '.lock'):
            if path.exists() or path.is_symlink():
                path.unlink()
                removed.append(str(path))
        try:
            self.directory.rmdir()
        except OSError:
            pass
        return removed


# --- renewal ----------------------------------------------------------------------

def _expired_message(credential, config_path, why):
    return ('The operator credential (' + USERNAME + ', ' + str(credential.kubeconfig) + ') ' + why + '. It cannot '
            'renew itself, and the configured kubeconfig does not authenticate as a cluster administrator. Run once, as '
            'a cluster administrator: ' + bootstrap_command(config_path))


def _renew_as_admin(credential, metadata):
    """Renew with the configured administrator kubeconfig when it still
    authenticates as someone other than the operator, on the cluster the
    credential was bootstrapped on, whose service account this bootstrap
    created; None otherwise (or when it is the same file)."""
    admin = Path(credential.config['kubeconfig'])
    if not admin.is_file() or admin.resolve() == credential.kubeconfig.resolve():
        return None
    kubectl = credential.admin_kubectl()
    state, username = whoami(credential.run, kubectl)
    if state != 'ok' or username == USERNAME:
        return None
    try:
        if cluster_uid(credential.run, kubectl) != metadata.get('clusterUID'):
            credential.log('WARNING: the configured kubeconfig reaches another cluster than the operator credential\'s; '
                           'not renewing with it')
            return None
        account = _get(credential.run, kubectl, 'serviceaccounts', SERVICE_ACCOUNT, NAMESPACE)
        if account is None or not _owned(account, credential.config['cluster']):
            return None
        if credential.settings['mode'] == 'long-lived':
            token = read_long_lived_token(credential.run, kubectl)
        else:
            token = mint(credential.run, kubectl, credential.settings['tokenSeconds'])
    except (MintError, CredentialError):
        return None
    credential.store(token, credential.describe(token, 'administrator', metadata))
    credential.log('Renewed the operator token with the configured administrator kubeconfig')
    return token


def _usable_threshold(lifetime):
    """Below this much left, a token that cannot be renewed stops the
    command: it could expire during it (a long up waits up to an hour for
    Kata alone). Short lifetimes (tokenSeconds under 12 hours) cap it at half
    their lifetime, so they still renew before it."""
    return min(MIN_USABLE_SECONDS, lifetime * RENEW_FRACTION)


def _rejected(credential, config_path, metadata, detail, read_only):
    """A token the API server rejects: renewed by the administrator, or the
    bootstrap command."""
    if read_only or _renew_as_admin(credential, metadata) is None:
        raise CredentialError(_expired_message(credential, config_path, 'is rejected by the API server (' + detail
                                               + '; the service account was deleted or recreated)'))
    return 'administrator'


def ensure(credential, config_path='FILE', force=False, if_due=False, read_only=False):
    """Make the operator credential usable before a command acts, renewing
    it when due (or when force). Returns a report (no secret); raises
    CredentialError with the bootstrap command when renewal is impossible.
    read_only (status, down --plan): no TokenRequest and no file write; a
    due renewal is only reported, an expired or rejected token still fails."""
    if read_only:
        return _ensure(credential, config_path, False, if_due, True)
    with credential.lock():
        return _ensure(credential, config_path, force, if_due, False)


def _ensure(credential, config_path, force, if_due, read_only):
    _check_directory(credential.directory, tighten=not read_only)
    metadata = credential.metadata()
    token = credential.token()
    if metadata.get('mode') != credential.settings['mode']:
        raise CredentialError('operatorCredential.longLivedToken changed since the bootstrap (the credential is '
                              + str(metadata.get('mode')) + '); apply it with ' + bootstrap_command(config_path))
    report = {'serviceAccount': USERNAME, 'kubeconfig': str(credential.kubeconfig), 'mode': metadata.get('mode')}
    if metadata.get('mode') == 'long-lived':
        state, detail = whoami(credential.run, credential.kubectl())
        if state == 'unauthorized':
            report['renewed'] = _rejected(credential, config_path, metadata, detail, read_only)
        elif state == 'ok' and detail != USERNAME:
            raise CredentialError('The operator kubeconfig ' + str(credential.kubeconfig) + ' authenticates as '
                                  + json.dumps(detail) + ', not ' + USERNAME + '; run ' + bootstrap_command(config_path))
        elif state != 'ok':
            credential.log('WARNING: cannot check the operator credential (' + detail + '); continuing')
        report['expiresAt'] = None
        return report
    expiry = installer_identity.token_expiry(token)
    lifetime = installer_identity.token_lifetime(token) or metadata.get('grantedSeconds') or credential.settings['tokenSeconds']
    if expiry is None:
        raise CredentialError('The operator token carries no readable expiry; run ' + bootstrap_command(config_path))
    remaining = expiry - credential.clock()
    if remaining <= 0:
        if read_only or _renew_as_admin(credential, metadata) is None:
            raise CredentialError(_expired_message(credential, config_path, 'expired at ' + _iso(expiry)))
        report['renewed'] = 'administrator'
        return dict(report, expiresAt=credential.metadata().get('expiresAt'))
    due = remaining < lifetime * RENEW_FRACTION
    if (force or due) and not read_only:
        try:
            renewed = mint(credential.run, credential.kubectl(), credential.settings['tokenSeconds'])
        except MintError as error:
            if error.kind in ('unauthorized', 'not-found'):
                report['renewed'] = _rejected(credential, config_path, metadata, error.detail, False)
                return dict(report, expiresAt=credential.metadata().get('expiresAt'))
            hint = (' (the Role ' + TOKEN_ROLE + ' or its binding was removed: rerun the bootstrap)'
                    if error.kind == 'forbidden' else ' (the cluster may be stopped; the next command retries)')
            if remaining < _usable_threshold(lifetime):
                raise CredentialError(_expired_message(credential, config_path, 'expires at ' + _iso(expiry)
                                                       + ' and renewing it failed: ' + error.detail + hint)) from None
            credential.log('WARNING: renewing the operator token failed (' + error.detail + ')' + hint
                           + '; the current one stays valid until ' + _iso(expiry))
            report['renewalFailed'] = error.kind
            return dict(report, expiresAt=_iso(expiry))
        credential.store(renewed, credential.describe(renewed, 'self', metadata))
        report['renewed'] = 'self'
        return dict(report, expiresAt=credential.metadata().get('expiresAt'))
    report.update(expiresAt=_iso(expiry), renewDueAt=_iso(expiry - lifetime * RENEW_FRACTION))
    if due:
        report['renewalDue'] = 'not renewed: this command is read-only; the next up, down or refresh renews it'
    if if_due:
        return report
    # One review proves the API server still accepts the token (a deleted
    # or recreated service account invalidates it early).
    state, detail = whoami(credential.run, credential.kubectl())
    if state == 'unauthorized':
        report['renewed'] = _rejected(credential, config_path, metadata, detail, read_only)
        return dict(report, expiresAt=credential.metadata().get('expiresAt'))
    if state == 'ok' and detail != USERNAME:
        raise CredentialError('The operator kubeconfig ' + str(credential.kubeconfig) + ' authenticates as '
                              + json.dumps(detail) + ', not ' + USERNAME + '; run ' + bootstrap_command(config_path))
    if state != 'ok':
        credential.log('WARNING: cannot check the operator credential (' + detail + '); continuing')
    return report


def status(credential):
    """Read-only: what the files say (no secret), plus one review."""
    if not credential.exists():
        return {'configured': True, 'bootstrapped': False, 'kubeconfig': str(credential.kubeconfig)}
    _check_directory(credential.directory)
    metadata = credential.metadata()
    token = credential.token()
    report = {'configured': True, 'bootstrapped': True, 'kubeconfig': str(credential.kubeconfig),
              'serviceAccount': USERNAME, 'mode': metadata.get('mode'), 'clusterRole': metadata.get('clusterRole'),
              'clusterUID': metadata.get('clusterUID'), 'renewedAt': metadata.get('renewedAt'),
              'renewedBy': metadata.get('renewedBy'), 'files': 'private (0600 files in a 0700 directory)'}
    if metadata.get('mode') == 'tokenrequest':
        expiry = installer_identity.token_expiry(token)
        lifetime = installer_identity.token_lifetime(token) or metadata.get('grantedSeconds')
        report.update(expiresAt=_iso(expiry), remainingSeconds=int(expiry - credential.clock()) if expiry else None,
                      grantedSeconds=lifetime)
        if expiry and lifetime:
            report['renewDueAt'] = _iso(expiry - lifetime * RENEW_FRACTION)
        report['valid'] = bool(expiry and expiry > credential.clock())
    else:
        report.update(expiresAt=None, valid=True,
                      warning='long-lived token: valid until the Secret or the service account is deleted')
    state, detail = whoami(credential.run, credential.kubectl())
    if state == 'ok':
        report['apiServer'] = 'accepts the token' if detail == USERNAME else 'authenticates it as another identity'
        report['valid'] = report['valid'] and detail == USERNAME
    elif state == 'unauthorized':
        report['apiServer'] = 'rejects the token (Unauthorized)'
        report['valid'] = False
    else:
        report['apiServer'] = 'not checked: ' + detail
    return report


# --- bootstrap ----------------------------------------------------------------------

def _wait_self_token_access(credential, sleep, clock):
    """kubectl auth can-i as the operator until its token Role is in effect
    (every kube-apiserver has its own RBAC cache)."""
    deadline = clock() + RBAC_WAIT_SECONDS
    command = credential.kubectl() + ['auth', 'can-i', 'create', 'serviceaccounts/' + SERVICE_ACCOUNT, '--subresource',
                                      'token', '-n', NAMESPACE]
    while True:
        result = _call(credential.run, command)
        if (result.stdout or '').strip() == 'yes':
            return
        if clock() >= deadline:
            raise CredentialError('The operator service account cannot create its own token after %d s (kubectl auth '
                                  'can-i: %s); the credential was written but cannot renew itself'
                                  % (RBAC_WAIT_SECONDS, (result.stdout or '').strip() or _detail(result.stderr)))
        sleep(POLL_SECONDS)


def bootstrap(credential, admin_kubeconfig, config_path, recorded_uid=None, sleep=time.sleep, clock=time.monotonic):
    """As a cluster administrator (admin_kubeconfig): create or confirm the
    operator identity, mint its first token, write the private kubeconfig,
    verify it, record its path in the configuration. Idempotent; refuses a
    different cluster than the one recorded."""
    config = credential.config
    admin = credential.admin_kubectl(admin_kubeconfig)
    stanza = installer_identity.cluster_stanza(credential.run, admin)
    if stanza.get('insecure-skip-tls-verify'):
        # The operator kubeconfig is permanent: never one that skips TLS
        # verification. proxy-url and tls-server-name keep verification
        # (kubectl checks the server certificate through the proxy and
        # against that name), so they are kept.
        raise CredentialError('The configured kubeconfig skips TLS verification (insecure-skip-tls-verify); the operator '
                              'kubeconfig would keep that forever. Use a kubeconfig with the cluster CA; nothing was '
                              'changed')
    state, username = whoami(credential.run, admin)
    if state != 'ok':
        raise CredentialError('The bootstrap kubeconfig does not authenticate (' + state + ': ' + str(username) + '). Log '
                              'in again, or run ' + bootstrap_command(config_path) + '; nothing was changed')
    if username == USERNAME:
        raise CredentialError('The bootstrap needs a cluster administrator, not the operator credential itself')
    uid = cluster_uid(credential.run, admin)
    if recorded_uid is not None and recorded_uid != uid:
        raise CredentialError('The installer record of cluster ' + config['cluster'] + ' belongs to a different OpenShift '
                              'cluster (recreated?); nothing was changed')
    previous = None
    if credential.metadata_file.is_file():
        previous = credential.metadata()
        if previous.get('clusterUID') not in (None, uid):
            raise CredentialError('The operator credential at ' + str(credential.kubeconfig) + ' belongs to another cluster '
                                  '(recreated?). Remove it first with ./install.sh openshift credentials revoke --config '
                                  + str(config_path) + ' --local-only; nothing was changed')
    settings_ = credential.settings
    report = {'serviceAccount': USERNAME, 'bootstrappedBy': username, 'clusterUID': uid,
              'clusterRole': settings_['clusterRole'], 'mode': settings_['mode']}
    report['objects'] = apply_objects(credential.run, admin, config['cluster'], uid, settings_['clusterRole'],
                                      settings_['mode'] == 'long-lived')
    if settings_['mode'] == 'long-lived':
        token = read_long_lived_token(credential.run, admin, sleep, clock)
    else:
        try:
            token = mint(credential.run, admin, settings_['tokenSeconds'])
        except MintError as error:
            raise CredentialError('Cannot mint the first operator token as ' + username + ' (' + str(error) + ')') from None
    base = {'clusterUID': uid, 'server': stanza['server'], 'context': config['context'],
            'clusterRole': settings_['clusterRole'], 'bootstrappedAt': _iso(credential.clock()), 'bootstrappedBy': username}
    with credential.lock():
        credential.store(token, credential.describe(token, 'bootstrap', base), stanza)
    state, detail = whoami(credential.run, credential.kubectl())
    if state != 'ok' or detail != USERNAME:
        raise CredentialError('The new operator kubeconfig does not authenticate as ' + USERNAME + ' (' + state + ': '
                              + str(detail) + ')')
    if settings_['mode'] == 'tokenrequest':
        _wait_self_token_access(credential, sleep, clock)
    report['kubeconfig'] = str(credential.kubeconfig)
    report['expiresAt'] = credential.metadata().get('expiresAt')
    report['recordedInConfig'] = record_in_config(config_path, credential.kubeconfig, credential.log)
    return report


# --- revoke ---------------------------------------------------------------------------

def revoke(credential, admin_kubeconfig=None, local_only=False):
    """Remove the operator identity, then the local files. With a working
    administrator kubeconfig every object goes (the service account last
    but the Namespace: its tokens stop authenticating). Without one, the
    operator removes its own rights (the long-lived Secret, its token Role,
    then its ClusterRoleBinding: no privileged binding is ever left to a
    name someone could recreate) and reports the rightless service account
    and Namespace an administrator still deletes."""
    report = {'serviceAccount': USERNAME}
    if not local_only:
        cluster = credential.config['cluster']
        admin = None
        if admin_kubeconfig is not None and Path(admin_kubeconfig).is_file():
            state, username = whoami(credential.run, credential.admin_kubectl(admin_kubeconfig))
            if state == 'ok' and username != USERNAME:
                admin = credential.admin_kubectl(admin_kubeconfig)
                report['revokedBy'] = username
        if admin is None and not credential.exists():
            raise CredentialError('Neither the operator credential nor the configured kubeconfig can revoke the operator '
                                  'identity; pass --admin-user USER --password-stdin, or --local-only for a cluster '
                                  'that no longer exists')
        kubectl = admin or credential.kubectl()
        if admin is None:
            report['revokedBy'] = USERNAME + ' (itself)'
        found = {}
        for resource, item in objects(cluster, long_lived=True):
            meta = item['metadata']
            current = _get(credential.run, kubectl, resource, meta['name'], meta.get('namespace'))
            if current is not None:
                if not _owned(current, cluster):
                    raise CredentialError(item['kind'] + ' ' + meta['name'] + ' was not created by this installation\'s '
                                          'credential bootstrap; nothing was deleted')
                found[item['kind']] = (resource, meta)
        order = (('Secret', 'RoleBinding', 'Role', 'ClusterRoleBinding', 'ServiceAccount', 'Namespace') if admin
                 else ('Secret', 'RoleBinding', 'Role', 'ClusterRoleBinding'))
        deleted, failed = [], []
        for kind in order:
            if kind not in found:
                continue
            resource, meta = found[kind]
            ok, detail = _delete(credential.run, kubectl, resource, meta['name'], meta.get('namespace'))
            (deleted if ok else failed).append(kind + '/' + meta['name'] + ('' if ok else ' (' + detail + ')'))
            if not ok:
                break
        report['deleted'] = deleted
        if failed:
            raise CredentialError('Revoking stopped at ' + failed[0] + '; deleted so far: ' + (', '.join(deleted) or 'none')
                                  + '. The local files are kept; fix the cause and rerun credentials revoke')
        if admin is None and ({'ServiceAccount', 'Namespace'} & set(found)):
            report['remaining'] = ('ServiceAccount ' + NAMESPACE + '/' + SERVICE_ACCOUNT + ' and Namespace ' + NAMESPACE
                                   + ' hold no rights now; an administrator deletes them with ./install.sh openshift '
                                   'credentials revoke --config FILE --admin-user USER --password-stdin (or oc delete '
                                   'namespace ' + NAMESPACE + ')')
    report['localFilesRemoved'] = credential.remove_files()
    return report


# --- the one-time administrator login ------------------------------------------------

def _password_line(data, where):
    """The first line of data (bytes), as text. Every refusal is a fixed
    message: no byte of the input ever reaches an error."""
    line = data.split(b'\n', 1)[0]
    if line.endswith(b'\r'):
        line = line[:-1]
    if len(line) > MAX_PASSWORD_BYTES:
        raise ValueError('The password on %s is longer than %d bytes' % (where, MAX_PASSWORD_BYTES))
    try:
        return line.decode('utf-8', 'strict')
    except UnicodeError:
        raise ValueError('The password on %s is not valid UTF-8' % where) from None


def read_password(use_stdin=False, fd=None, stdin=None, prompt=getpass.getpass):
    """The bootstrap password from a file descriptor or stdin (a terminal:
    without echo). Never from argv; never stored. Read as bytes (a line and
    its CRLF fit in MAX_PASSWORD_BYTES + 2), decoded here."""
    if fd is not None:
        if fd in (0, 1, 2):
            raise ValueError('--password-fd takes a descriptor other than 0, 1 or 2 (use --password-stdin for stdin)')
        try:
            with os.fdopen(fd, 'rb', closefd=True) as source:
                data = source.read(MAX_PASSWORD_BYTES + 2)
        except OSError:
            raise ValueError('Cannot read the password from descriptor %d' % fd) from None
        text = _password_line(data, 'descriptor %d' % fd)
    elif use_stdin:
        stdin = stdin or sys.stdin
        if stdin.isatty():
            try:
                data = prompt('Password: ').encode('utf-8', 'strict')
            except UnicodeError:
                raise ValueError('The password on stdin is not valid UTF-8') from None
        elif getattr(stdin, 'buffer', None) is not None:
            data = stdin.buffer.readline(MAX_PASSWORD_BYTES + 2)
        else:
            try:
                data = stdin.readline(MAX_PASSWORD_BYTES + 2).encode('utf-8', 'strict')
            except UnicodeError:
                raise ValueError('The password on stdin is not valid UTF-8') from None
        text = _password_line(data, 'stdin')
    else:
        raise ValueError('--admin-user needs --password-stdin or --password-fd N (never a password argument)')
    if not text:
        raise ValueError('No password was given')
    return text


def https_request(method, url, headers, tls, timeout=30):
    """One HTTPS request, no redirect followed: (status, headers, body).
    tls() builds the verifying SSL context."""
    parts = urllib.parse.urlsplit(url)
    if parts.scheme != 'https' or not parts.hostname:
        raise ValueError('Refusing a non-HTTPS URL for the administrator login')
    connection = http.client.HTTPSConnection(parts.hostname, parts.port or 443, context=tls(), timeout=timeout)
    try:
        connection.request(method, (parts.path or '/') + ('?' + parts.query if parts.query else ''), headers=headers)
        response = connection.getresponse()
        body = response.read(65536)
        return response.status, {k.lower(): v for k, v in response.getheaders()}, body
    finally:
        connection.close()


def check_login_stanza(stanza):
    """The cluster stanza a password may be sent to: verified TLS only."""
    if not stanza.get('server', '').startswith('https://'):
        raise ValueError('The kubeconfig\'s cluster has no https server')
    if stanza.get('insecure-skip-tls-verify'):
        raise ValueError('The kubeconfig skips TLS verification (insecure-skip-tls-verify): the administrator password '
                         'is never sent over unverified TLS. Use a kubeconfig with the cluster CA, or log in with oc and '
                         'run the bootstrap with that kubeconfig')
    for field in ('proxy-url', 'tls-server-name'):
        if field in stanza:
            raise ValueError('The kubeconfig\'s cluster sets ' + field + ', which the built-in login does not support: '
                             'log in with oc and run the bootstrap with that kubeconfig')


def _api_context(stanza):
    """TLS to the API server pinned to the kubeconfig's CA, as kubectl
    does (system roots only when the kubeconfig names no CA)."""
    check_login_stanza(stanza)
    if 'certificate-authority-data' in stanza:
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
        context.load_verify_locations(cadata=base64.b64decode(stanza['certificate-authority-data']).decode('ascii'))
        return context
    return ssl.create_default_context()


def _oauth_context(stanza, ca_file=None):
    """TLS to the OAuth server (a Route, signed by the ingress CA): system
    roots, the kubeconfig's CA and --oauth-ca-file. Always verified."""
    context = ssl.create_default_context(cafile=str(ca_file) if ca_file else None)
    if ca_file:
        context.load_default_certs()
    if 'certificate-authority-data' in stanza:
        context.load_verify_locations(cadata=base64.b64decode(stanza['certificate-authority-data']).decode('ascii'))
    return context


def oauth_login(stanza, username, password, ca_file=None):
    """An OAuth access token of username, by OpenShift's challenging client
    (what oc login does), in memory only."""
    check_login_stanza(stanza)
    server = stanza['server'].rstrip('/')
    status_, _, body = https_request('GET', server + '/.well-known/oauth-authorization-server', {'Accept': 'application/json'},
                               lambda: _api_context(stanza))
    try:
        endpoint = json.loads(body).get('authorization_endpoint') if status_ == 200 else None
    except (ValueError, AttributeError):
        endpoint = None
    if not isinstance(endpoint, str) or not endpoint.startswith('https://'):
        raise ValueError('The cluster publishes no HTTPS OAuth authorization endpoint (HTTP %d); it may use an external '
                         'identity provider: log in with oc and run the bootstrap with that kubeconfig' % status_)
    basic = base64.b64encode((username + ':' + password).encode('utf-8')).decode('ascii')
    query = urllib.parse.urlencode({'response_type': 'token', 'client_id': OAUTH_CLIENT})
    try:
        status_, headers, _ = https_request('GET', endpoint + ('&' if '?' in endpoint else '?') + query,
                                      {'Authorization': 'Basic ' + basic, 'X-CSRF-Token': '1'},
                                      lambda: _oauth_context(stanza, ca_file))
    except ssl.SSLError as error:
        raise ValueError('The OAuth server\'s certificate is not trusted (' + type(error).__name__ + '); pass its CA with '
                         '--oauth-ca-file FILE') from None
    finally:
        basic = None
    if status_ == 401:
        raise ValueError('The cluster refused the user name or password')
    location = headers.get('location', '') if status_ in (302, 303) else ''
    fragment = urllib.parse.parse_qs(urllib.parse.urlsplit(location).fragment)
    token = (fragment.get('access_token') or [''])[0]
    if not _OAUTH_TOKEN.fullmatch(token) and not _TOKEN.fullmatch(token):
        if token:
            # Something that may be a token after all: revoke it, never keep it.
            oauth_logout(stanza, token)
        raise ValueError('The OAuth server returned no usable access token (HTTP %d)' % status_)
    return token


def oauth_token_name(token):
    """The OAuthAccessToken object name of a sha256~ token, as oc logout
    derives it: OpenShift names each access token object by the SHA-256 of
    the token. This names an object; it is not password storage, and the
    token itself never goes into a URL."""
    secret = token[len('sha256~'):] if token.startswith('sha256~') else token
    return 'sha256~' + base64.urlsafe_b64encode(hashlib.sha256(secret.encode('utf-8', 'replace')).digest()).decode(
        'ascii').rstrip('=')


def oauth_logout(stanza, token):
    """Delete the OAuth access token (what oc logout does); best effort."""
    try:
        url = (stanza['server'].rstrip('/') + '/apis/oauth.openshift.io/v1/useroauthaccesstokens/'
               + urllib.parse.quote(oauth_token_name(token), safe='~'))
        status_, _, _ = https_request('DELETE', url, {'Authorization': 'Bearer ' + token, 'Accept': 'application/json'},
                                lambda: _api_context(stanza))
    except (OSError, ValueError, ssl.SSLError, http.client.HTTPException):
        return False
    return status_ in (200, 202, 404)


@contextmanager
def administrator_login(run, binary, admin_kubeconfig, context, username, read_secret, ca_file=None):
    """A private temporary administrator kubeconfig from a one-time login:
    the server and CA of the configured kubeconfig (one field at a time,
    never its user), the OAuth token in a 0600 file in a 0700 directory.
    read_secret() returns the password, which only oauth_login sees. On exit
    the token is revoked and the directory removed."""
    stanza = installer_identity.cluster_stanza(run, _kubectl(binary, admin_kubeconfig, context))
    check_login_stanza(stanza)
    token = directory = None
    try:
        token = oauth_login(stanza, username, read_secret(), ca_file)
        directory = Path(tempfile.mkdtemp(prefix='ai-sdlc-operator-bootstrap-'))
        directory.chmod(0o700)
        token_file = directory / 'token'
        write_private(token_file, token + '\n')
        document = kubeconfig_document(stanza, context, token_file)
        document['users'][0]['name'] = document['contexts'][0]['context']['user'] = 'bootstrap-administrator'
        kubeconfig = directory / 'kubeconfig'
        write_private(kubeconfig, json.dumps(document, indent=2) + '\n')
        yield kubeconfig
    finally:
        revoked = token is None or oauth_logout(stanza, token)
        token = None
        if directory is not None:
            shutil.rmtree(directory, ignore_errors=True)
        if not revoked:
            print('WARNING: could not revoke the one-time administrator OAuth token; it expires on its own (about 24 h) '
                  'or an administrator deletes it with oc delete oauthaccesstoken', file=sys.stderr, flush=True)
