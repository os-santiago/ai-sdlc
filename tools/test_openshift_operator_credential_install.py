"""The operator credential of ./install.sh openshift against a fake API server.

Every token here is a fake JWT the fake TokenRequest API mints; no real
credential is used. The tests check bootstrap, renewal before expiry, the
renewal of a rejected (401) token, the clear error of an expired one, the
RBAC granted, file modes, revocation, the one-time login and that no token
or password reaches stdout, stderr or a command line.
"""
import base64
import configparser
import copy
import hashlib
import io
import itertools
import json
import os
import sys
from contextlib import redirect_stdout, redirect_stderr
from pathlib import Path
import stat
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import install
import openshift_operator_credential as oc
import openshift_up as up

EXAMPLE = install.ROOT / 'examples/openshift-beta.json'
SERVER = 'https://api.beta.example:6443'
CA_DATA = base64.b64encode(b'-----BEGIN CERTIFICATE-----\nZmFrZQ==\n-----END CERTIFICATE-----\n').decode()
ADMIN_TOKEN = 'sha256~fake-administrator-oauth-token-000000'
PASSWORD = 'fake-bootstrap-password-never-shown'
NOW = 1_800_000_000
DAY = 86400
RESOURCES = {'Namespace': 'namespaces', 'ServiceAccount': 'serviceaccounts', 'Secret': 'secrets',
             'Role': 'roles.rbac.authorization.k8s.io', 'RoleBinding': 'rolebindings.rbac.authorization.k8s.io',
             'ClusterRoleBinding': 'clusterrolebindings.rbac.authorization.k8s.io'}
ALIASES = {'secret': 'secrets', 'namespace': 'namespaces'}
UNAUTHORIZED = 'error: You must be logged in to the server (Unauthorized)'


def completed(stdout='', returncode=0, stderr=''):
    return SimpleNamespace(stdout=stdout, returncode=returncode, stderr=stderr)


def fake_jwt(claims):
    encode = lambda value: base64.urlsafe_b64encode(json.dumps(value).encode()).decode().rstrip('=')
    return encode({'alg': 'RS256', 'kid': 'fake'}) + '.' + encode(claims) + '.fake-signature-0123456789'


class FakeAPI:
    """kubectl against an in-memory API server: authentication by the token
    the --kubeconfig names, RBAC for the operator (its ClusterRoleBinding,
    or its token Role for its own token only), the TokenRequest API, the
    token controller of service account token Secrets."""

    def __init__(self):
        self.now = NOW
        self.uid = 'kube-system-uid-1'
        self.objects = {}
        self.tokens = {}
        self.calls, self.inputs = [], []
        self.admin_valid = True
        self.max_seconds = None
        self.serial = itertools.count(1)
        self.unreachable = False
        # kubectl verbs ('whoami', 'token', 'get') that time out, and stderr
        # text appended to every failure (it must never reach a message).
        self.timeouts, self.noise = set(), ''

    # --- helpers -----------------------------------------------------------
    def key(self, resource, name, namespace=None):
        resource = ALIASES.get(resource, resource)
        cluster_scoped = resource in ('namespaces', 'clusterrolebindings.rbac.authorization.k8s.io')
        return resource, None if cluster_scoped else namespace, name

    def get(self, resource, name, namespace=None):
        return self.objects.get(self.key(resource, name, namespace))

    def add(self, item):
        item = copy.deepcopy(item)
        meta = item['metadata']
        meta['uid'] = 'uid-%d' % next(self.serial)
        meta['resourceVersion'] = str(next(self.serial))
        if item['kind'] == 'Secret' and item.get('type') == 'kubernetes.io/service-account-token':
            account = self.get('serviceaccounts', meta['annotations']['kubernetes.io/service-account.name'], meta['namespace'])
            token = fake_jwt({'sub': 'legacy', 'n': next(self.serial)})
            self.tokens[token] = {'user': oc.USERNAME, 'sa': account['metadata']['uid'], 'exp': None, 'secret': meta['uid']}
            item['data'] = {'token': base64.b64encode(token.encode()).decode()}
        self.objects[self.key(RESOURCES[item['kind']], meta['name'], meta.get('namespace'))] = item
        return item

    def remove(self, resource, name, namespace=None):
        removed = self.objects.pop(self.key(resource, name, namespace), None)
        if removed is not None and removed['kind'] == 'Namespace':
            for key in [k for k in self.objects if k[1] == name]:
                self.objects.pop(key)
        return removed

    def account_uid(self):
        account = self.get('serviceaccounts', oc.SERVICE_ACCOUNT, oc.NAMESPACE)
        return account['metadata']['uid'] if account else None

    def token_of(self, kubeconfig):
        document = json.loads(Path(kubeconfig).read_text())
        user = document['users'][0]['user']
        return Path(user['tokenFile']).read_text().strip() if 'tokenFile' in user else user['token']

    def authenticate(self, token):
        if token == ADMIN_TOKEN:
            return 'kube:admin' if self.admin_valid else None
        info = self.tokens.get(token)
        if info is None or (info['exp'] is not None and self.now >= info['exp']) or info['sa'] != self.account_uid():
            return None
        if info.get('secret') and not any(o['metadata'].get('uid') == info['secret'] for o in self.objects.values()):
            return None
        return info['user']

    def allowed_token(self, user, name, namespace):
        if user == 'kube:admin':
            return True
        if user != oc.USERNAME:
            return False
        binding = self.get('clusterrolebindings.rbac.authorization.k8s.io', oc.CLUSTER_ROLE_BINDING)
        if binding and binding['roleRef']['name'] == 'cluster-admin':
            return True
        role = self.get('roles.rbac.authorization.k8s.io', oc.TOKEN_ROLE, oc.NAMESPACE)
        role_binding = self.get('rolebindings.rbac.authorization.k8s.io', oc.TOKEN_ROLE, oc.NAMESPACE)
        return bool(role and role_binding and namespace == oc.NAMESPACE and any(
            'serviceaccounts/token' in r['resources'] and 'create' in r['verbs'] and name in r.get('resourceNames', [name])
            for r in role['rules']))

    def admin_only(self, user):
        binding = self.get('clusterrolebindings.rbac.authorization.k8s.io', oc.CLUSTER_ROLE_BINDING)
        return user == 'kube:admin' or (user == oc.USERNAME and binding is not None
                                        and binding['roleRef']['name'] == 'cluster-admin')

    # --- kubectl -------------------------------------------------------------
    def __call__(self, command, **options):
        command = [str(c) for c in command]
        self.calls.append(command)
        if options.get('input') is not None:
            self.inputs.append(options['input'])
        args, kubeconfig, index = [], None, 1
        while index < len(command):
            if command[index] in ('--kubeconfig', '--context', '--request-timeout'):
                if command[index] == '--kubeconfig':
                    kubeconfig = command[index + 1]
                index += 2
                continue
            args.append(command[index])
            index += 1
        if args[:2] == ['config', 'view']:
            cluster = json.loads(Path(kubeconfig).read_text())['clusters'][0]['cluster']
            value = lambda v: json.dumps(v) if isinstance(v, bool) else str(v)  # as jsonpath prints
            return completed(''.join(value(cluster.get(f, '')) + '\n' for f in up.installer_identity.CLUSTER_FIELDS))
        verb = 'whoami' if args[:2] == ['auth', 'whoami'] else 'token' if args[:2] == ['create', 'token'] else args[0]
        if verb in self.timeouts:
            raise subprocess.TimeoutExpired(command, options.get('timeout'))
        if self.unreachable:
            return completed(returncode=1, stderr='Unable to connect to the server: dial tcp: connection refused')
        user = self.authenticate(self.token_of(kubeconfig))
        if user is None:
            return completed(returncode=1, stderr=UNAUTHORIZED + self.noise)
        namespace = args[args.index('-n') + 1] if '-n' in args else None
        if args[:2] == ['auth', 'whoami']:
            return completed(json.dumps({'status': {'userInfo': {'username': user, 'groups': ['system:authenticated']}}}))
        if args[:2] == ['auth', 'can-i']:
            name = args[3].split('/', 1)[1]
            return completed('yes\n' if self.allowed_token(user, name, namespace) else 'no\n')
        if args[:3] == ['get', 'namespace', 'kube-system']:
            return completed(self.uid)
        if args[:2] == ['create', 'token']:
            name = args[2]
            if not self.allowed_token(user, name, namespace):
                return completed(returncode=1, stderr='error: failed to create token: serviceaccounts "%s" is forbidden: '
                                 'User "%s" cannot create resource "serviceaccounts/token"' % (name, user) + self.noise)
            if self.account_uid() is None:
                return completed(returncode=1, stderr='error: failed to create token: serviceaccounts "%s" not found' % name)
            seconds = int(args[args.index('--duration') + 1].rstrip('s'))
            granted = min(seconds, self.max_seconds or seconds)
            token = fake_jwt({'iat': self.now, 'exp': self.now + granted, 'sub': oc.USERNAME, 'n': next(self.serial)})
            self.tokens[token] = {'user': oc.USERNAME, 'sa': self.account_uid(), 'exp': self.now + granted}
            return completed(token + '\n')
        if not self.admin_only(user):
            return completed(returncode=1, stderr='Error from server (Forbidden): %s cannot %s' % (user, args[0]))
        if args[0] == 'get' and '-o' in args and args[args.index('-o') + 1].startswith('jsonpath={.data.token}'):
            item = self.get(args[1], args[2], namespace)
            return completed(item['data']['token'] if item else '')
        if args[0] == 'get':
            item = self.get(args[1], args[2], namespace)
            return completed(json.dumps(item) if item else '')
        if args[0] in ('create', 'replace'):
            item = json.loads(options['input'])
            exists = self.get(RESOURCES[item['kind']], item['metadata']['name'], item['metadata'].get('namespace'))
            if (args[0] == 'create') == (exists is not None):
                return completed(returncode=1, stderr='Error from server (AlreadyExists)' if exists else 'NotFound')
            self.add(item)
            return completed('%s created\n' % item['kind'])
        if args[0] == 'delete':
            self.remove(args[1], args[2], namespace)
            return completed('deleted\n')
        raise AssertionError('unexpected kubectl ' + ' '.join(args))


class Base(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.dir = Path(self.temporary.name)
        self.addCleanup(self.temporary.cleanup)
        environment = patch.dict(os.environ, {'XDG_STATE_HOME': str(self.dir / 'state'),
                                              'XDG_CONFIG_HOME': str(self.dir / 'config-home')})
        environment.start()
        self.addCleanup(environment.stop)
        # Temporary files of the code under test stay inside the test's directory.
        (self.dir / 'systmp').mkdir()
        temporary = patch.object(tempfile, 'tempdir', str(self.dir / 'systmp'))
        temporary.start()
        self.addCleanup(temporary.stop)
        self.api = FakeAPI()
        clock = patch.object(oc, '_now', lambda: self.api.now)
        clock.start()
        self.addCleanup(clock.stop)
        self.admin_kubeconfig = self.dir / 'admin.kubeconfig'
        self.admin_kubeconfig.write_text(json.dumps({
            'apiVersion': 'v1', 'kind': 'Config', 'clusters': [{'name': 'c', 'cluster': {
                'server': SERVER, 'certificate-authority-data': CA_DATA}}],
            'users': [{'name': 'admin', 'user': {'token': ADMIN_TOKEN}}],
            'contexts': [{'name': 'admin', 'context': {'cluster': 'c', 'user': 'admin'}}], 'current-context': 'admin'}))
        self.admin_kubeconfig.chmod(0o600)

    def write_config(self, block=None, **changes):
        document = json.loads(EXAMPLE.read_text())
        document['kubeconfig'] = str(self.admin_kubeconfig)
        document.pop('operatorCredential', None)
        if block is not None:
            document['operatorCredential'] = block
        document.update(changes)
        path = self.dir / 'ocp.json'
        path.write_text(json.dumps(document, indent=2) + '\n')
        path.chmod(0o640)
        return path

    def load(self, block=None, **changes):
        self.config_path = self.write_config({} if block is None else block, **changes)
        return up.load(self.config_path, 'status')

    def credential(self, config):
        return oc.Credential(config, 'kubectl', self.api, log=lambda message: self.logs.append(message))

    def bootstrap(self, block=None):
        self.logs = []
        config = self.load(block)
        credential = self.credential(config)
        report = oc.bootstrap(credential, config['kubeconfig'], self.config_path, sleep=lambda s: None)
        return config, credential, report

    def secrets(self):
        """Every token and password the fake ever handed out or took."""
        return [ADMIN_TOKEN, PASSWORD] + list(self.api.tokens)

    def assert_no_secret(self, *texts):
        for text in texts:
            for secret in self.secrets():
                self.assertNotIn(secret, text)
        for command in self.api.calls:
            for secret in self.secrets():
                self.assertNotIn(secret, ' '.join(command))


class BootstrapTests(Base):
    def test_bootstrap_creates_the_identity_and_a_private_kubeconfig(self):
        config, credential, report = self.bootstrap()
        self.assertEqual(report['serviceAccount'], 'system:serviceaccount:ai-sdlc-operator:ai-sdlc-operator')
        self.assertEqual(report['bootstrappedBy'], 'kube:admin')
        self.assertEqual(set(report['objects'].values()), {'created'})
        self.assertEqual(sorted(report['objects']), sorted([
            'Namespace/ai-sdlc-operator', 'ServiceAccount/ai-sdlc-operator', 'Role/ai-sdlc-operator-token',
            'RoleBinding/ai-sdlc-operator-token', 'ClusterRoleBinding/ai-sdlc-operator']))
        # The kubeconfig authenticates as the operator with tokenFile, pinned
        # to the configured server and CA, under the configured context name.
        document = json.loads(credential.kubeconfig.read_text())
        self.assertEqual(document['clusters'][0]['cluster'], {'server': SERVER, 'certificate-authority-data': CA_DATA})
        self.assertEqual(document['users'][0]['user'], {'tokenFile': str(credential.token_file)})
        self.assertEqual(document['current-context'], config['context'])
        self.assertEqual(self.api.authenticate(self.api.token_of(credential.kubeconfig)), oc.USERNAME)
        # Granted lifetime: 7 days by default.
        token = credential.token()
        self.assertEqual(oc.installer_identity.token_lifetime(token), 7 * DAY)
        self.assertEqual(report['expiresAt'], oc._iso(NOW + 7 * DAY))
        # The path is recorded in the configuration, whose mode is kept.
        recorded = json.loads(self.config_path.read_text())['operatorCredential']
        self.assertEqual(recorded['kubeconfig'], str(credential.kubeconfig))
        self.assertEqual(stat.S_IMODE(self.config_path.stat().st_mode), 0o640)
        self.assertTrue(report['recordedInConfig'])

    def test_files_are_private(self):
        _, credential, _ = self.bootstrap()
        self.assertEqual(stat.S_IMODE(credential.directory.stat().st_mode), 0o700)
        for path in (credential.kubeconfig, credential.token_file, credential.metadata_file):
            self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o600, path)
        # No temporary file is left behind by the atomic writes.
        self.assertEqual(sorted(p.name for p in credential.directory.iterdir()),
                         ['.lock', 'credential.json', 'kubeconfig', 'token'])
        # The metadata holds no token.
        self.assert_no_secret(credential.metadata_file.read_text(), credential.kubeconfig.read_text())

    def test_rbac_is_exactly_the_bound_role_and_the_own_token(self):
        self.bootstrap()
        account = self.api.get('serviceaccounts', oc.SERVICE_ACCOUNT, oc.NAMESPACE)
        self.assertIs(account['automountServiceAccountToken'], False)
        role = self.api.get('roles.rbac.authorization.k8s.io', oc.TOKEN_ROLE, oc.NAMESPACE)
        self.assertEqual(role['rules'], [{'apiGroups': [''], 'resources': ['serviceaccounts/token'], 'verbs': ['create'],
                                          'resourceNames': ['ai-sdlc-operator']}])
        subject = [{'kind': 'ServiceAccount', 'name': 'ai-sdlc-operator', 'namespace': 'ai-sdlc-operator'}]
        binding = self.api.get('rolebindings.rbac.authorization.k8s.io', oc.TOKEN_ROLE, oc.NAMESPACE)
        self.assertEqual((binding['roleRef'], binding['subjects']),
                         ({'apiGroup': 'rbac.authorization.k8s.io', 'kind': 'Role', 'name': oc.TOKEN_ROLE}, subject))
        cluster_binding = self.api.get('clusterrolebindings.rbac.authorization.k8s.io', oc.CLUSTER_ROLE_BINDING)
        self.assertEqual((cluster_binding['roleRef']['name'], cluster_binding['subjects']), ('cluster-admin', subject))
        # Nothing else: no Secret (no non-expiring token by default), no
        # other binding, no other subject.
        self.assertEqual(sorted(k[0] for k in self.api.objects), sorted(
            ['namespaces', 'serviceaccounts', 'roles.rbac.authorization.k8s.io', 'rolebindings.rbac.authorization.k8s.io',
             'clusterrolebindings.rbac.authorization.k8s.io']))

    def test_the_token_role_alone_renews_under_a_narrower_cluster_role(self):
        config, credential, report = self.bootstrap({'clusterRole': 'ai-sdlc-operator-custom'})
        self.assertEqual(self.api.get('clusterrolebindings.rbac.authorization.k8s.io', oc.CLUSTER_ROLE_BINDING)
                         ['roleRef']['name'], 'ai-sdlc-operator-custom')
        self.api.now += 4 * DAY
        self.assertEqual(oc.ensure(credential)['renewed'], 'self')
        # ...for its own name only.
        self.assertFalse(self.api.allowed_token(oc.USERNAME, 'ai-sdlc-installer', oc.NAMESPACE))
        self.assertFalse(self.api.allowed_token(oc.USERNAME, oc.SERVICE_ACCOUNT, 'ai-sdlc-system'))

    def test_down_never_selects_the_operator_objects(self):
        for _, item in oc.objects('ai-sdlc-beta', 'kube-system-uid-1', long_lived=True):
            self.assertFalse(up.installer_owned(item, 'kube-system-uid-1'), item['kind'])
            self.assertFalse(up.is_up_owned(item, 'kube-system-uid-1', 'ai-sdlc-beta'), item['kind'])
            self.assertNotIn(item['metadata']['name'], (up.installer_identity.NAMESPACE, up.RELEASE_NAMESPACE))

    def test_rerun_is_idempotent_and_corrects_owned_objects(self):
        config, credential, _ = self.bootstrap()
        role = self.api.get('roles.rbac.authorization.k8s.io', oc.TOKEN_ROLE, oc.NAMESPACE)
        role['rules'] = [{'apiGroups': [''], 'resources': ['secrets'], 'verbs': ['get']}]
        report = oc.bootstrap(credential, config['kubeconfig'], self.config_path, sleep=lambda s: None)
        self.assertEqual(report['objects']['Role/ai-sdlc-operator-token'], 'updated')
        self.assertEqual(report['objects']['ServiceAccount/ai-sdlc-operator'], 'present')
        self.assertEqual(self.api.get('roles.rbac.authorization.k8s.io', oc.TOKEN_ROLE, oc.NAMESPACE)['rules'],
                         [oc.token_rule()])
        self.assertFalse(report['recordedInConfig'])
        # A changed clusterRole recreates the binding (roleRef is immutable).
        config = self.load({'clusterRole': 'view', 'kubeconfig': str(credential.kubeconfig)})
        report = oc.bootstrap(self.credential(config), config['kubeconfig'], self.config_path, sleep=lambda s: None)
        self.assertEqual(report['objects']['ClusterRoleBinding/ai-sdlc-operator'], 'recreated')

    def test_foreign_objects_are_refused_never_adopted(self):
        self.api.add({'apiVersion': 'v1', 'kind': 'Namespace', 'metadata': {'name': oc.NAMESPACE}})
        config = self.load()
        with self.assertRaisesRegex(oc.CredentialError, 'never adopted'):
            oc.bootstrap(self.credential(config), config['kubeconfig'], self.config_path, sleep=lambda s: None)
        self.assertEqual(len(self.api.objects), 1)
        self.assertFalse(any(c[1:2] == ['create'] or 'create' in c for c in self.api.calls if 'token' in c))

    def test_another_cluster_is_refused(self):
        config, credential, _ = self.bootstrap()
        self.api.uid = 'recreated-cluster-uid'
        with self.assertRaisesRegex(oc.CredentialError, 'another cluster'):
            oc.bootstrap(credential, config['kubeconfig'], self.config_path, sleep=lambda s: None)
        with self.assertRaisesRegex(oc.CredentialError, 'different OpenShift cluster'):
            oc.bootstrap(credential, config['kubeconfig'], self.config_path, recorded_uid='kube-system-uid-1',
                         sleep=lambda s: None)

    def test_an_expired_bootstrap_login_is_named(self):
        self.api.admin_valid = False
        config = self.load()
        with self.assertRaisesRegex(oc.CredentialError, 'does not authenticate.*--admin-user USER --password-stdin'):
            oc.bootstrap(self.credential(config), config['kubeconfig'], self.config_path, sleep=lambda s: None)
        self.assertEqual(self.api.objects, {})

    def test_no_secret_in_output_or_arguments(self):
        self.logs = []
        path = self.write_config({})
        out, err = io.StringIO(), io.StringIO()
        with redirect_stdout(out), redirect_stderr(err):
            self.assertEqual(up.main(['credentials', 'bootstrap', '--config', str(path)], binaries={'kubectl': 'kubectl'},
                                     runner=self.api, sleep=lambda s: None), 0)
            self.api.now += 5 * DAY
            self.assertEqual(up.main(['credentials', 'refresh', '--config', str(path)], binaries={'kubectl': 'kubectl'},
                                     runner=self.api), 0)
            up.main(['credentials', 'status', '--config', str(path)], binaries={'kubectl': 'kubectl'}, runner=self.api)
        self.assertGreaterEqual(len(self.api.tokens), 2)
        self.assert_no_secret(out.getvalue(), err.getvalue(), path.read_text())
        # Tokens reach kubectl neither as an argument nor as input.
        self.assert_no_secret(*self.api.inputs)
        self.assertIn('"renewed": "self"', out.getvalue())


class RenewalTests(Base):
    def test_a_fresh_token_is_checked_not_renewed(self):
        _, credential, _ = self.bootstrap()
        token = credential.token()
        self.api.now += DAY
        report = oc.ensure(credential)
        self.assertNotIn('renewed', report)
        self.assertEqual(credential.token(), token)
        self.assertEqual(report['renewDueAt'], oc._iso(NOW + int(3.5 * DAY)))
        self.assertEqual(self.api.calls[-1][-4:-2], ['auth', 'whoami'])

    def test_renewal_before_expiry_uses_the_service_account_itself(self):
        _, credential, _ = self.bootstrap()
        first = credential.token()
        self.api.now += 4 * DAY
        self.api.admin_valid = False  # the administrator login is long gone
        report = oc.ensure(credential)
        self.assertEqual(report['renewed'], 'self')
        renewed = credential.token()
        self.assertNotEqual(renewed, first)
        self.assertEqual(oc.installer_identity.token_expiry(renewed), NOW + 11 * DAY)
        self.assertEqual(credential.metadata()['renewedBy'], 'self')
        # The TokenRequest ran with the operator kubeconfig.
        request = [c for c in self.api.calls if ['create', 'token'] == c[7:9]][-1]
        self.assertEqual(request[request.index('--kubeconfig') + 1], str(credential.kubeconfig))
        self.assertEqual(stat.S_IMODE(credential.token_file.stat().st_mode), 0o600)

    def test_renewal_follows_the_granted_lifetime_not_the_request(self):
        self.api.max_seconds = 2 * DAY  # the API server caps the duration
        _, credential, _ = self.bootstrap()
        self.assertEqual(credential.metadata()['grantedSeconds'], 2 * DAY)
        self.api.now += DAY + 60
        self.assertEqual(oc.ensure(credential)['renewed'], 'self')

    def test_survives_long_gaps_by_renewing_at_half_life(self):
        _, credential, _ = self.bootstrap()
        for _ in range(10):  # a month of a cluster that runs 4 days a week
            self.api.now += 4 * DAY
            self.assertEqual(oc.ensure(credential)['renewed'], 'self')
        self.assertEqual(self.api.authenticate(credential.token()), oc.USERNAME)

    def test_a_rejected_token_is_renewed_with_the_administrator_kubeconfig(self):
        _, credential, _ = self.bootstrap()
        # The service account was recreated: its old token gets 401.
        account = self.api.remove('serviceaccounts', oc.SERVICE_ACCOUNT, oc.NAMESPACE)
        self.api.add(account)
        report = oc.ensure(credential)
        self.assertEqual(report['renewed'], 'administrator')
        self.assertEqual(self.api.authenticate(credential.token()), oc.USERNAME)
        self.assertEqual(credential.metadata()['renewedBy'], 'administrator')

    def test_a_rejected_token_without_an_administrator_names_the_bootstrap(self):
        _, credential, _ = self.bootstrap()
        self.api.admin_valid = False
        account = self.api.remove('serviceaccounts', oc.SERVICE_ACCOUNT, oc.NAMESPACE)
        self.api.add(account)
        with self.assertRaisesRegex(oc.CredentialError, 'rejected by the API server.*credentials bootstrap --config'):
            oc.ensure(credential, self.config_path)
        # The same when the 401 comes from the renewal itself.
        self.api.now += 4 * DAY
        with self.assertRaisesRegex(oc.CredentialError, 'Unauthorized.*credentials bootstrap --config'):
            oc.ensure(credential, self.config_path)

    def test_an_expired_token_produces_the_clear_error(self):
        _, credential, _ = self.bootstrap()
        self.api.admin_valid = False
        self.api.now += 8 * DAY
        with self.assertRaises(oc.CredentialError) as raised:
            oc.ensure(credential, self.config_path)
        message = str(raised.exception)
        self.assertIn('expired at ' + oc._iso(NOW + 7 * DAY), message)
        self.assertIn('./install.sh openshift credentials bootstrap --config ' + str(self.config_path), message)
        self.assertIn('--password-stdin', message)
        self.assert_no_secret(message)
        # With a valid administrator kubeconfig it renews without a login.
        self.api.admin_valid = True
        self.assertEqual(oc.ensure(credential)['renewed'], 'administrator')

    def test_a_forbidden_renewal_warns_until_the_token_is_nearly_expired(self):
        _, credential, _ = self.bootstrap({'clusterRole': 'view'})
        self.api.remove('rolebindings.rbac.authorization.k8s.io', oc.TOKEN_ROLE, oc.NAMESPACE)
        self.api.now += 4 * DAY
        report = oc.ensure(credential)
        self.assertEqual(report['renewalFailed'], 'forbidden')
        self.assertTrue(any('Role ai-sdlc-operator-token' in line for line in self.logs))
        self.api.now = NOW + 7 * DAY - 60
        self.api.admin_valid = False
        with self.assertRaisesRegex(oc.CredentialError, 'renewing it failed'):
            oc.ensure(credential)

    def test_an_unreachable_cluster_keeps_a_valid_token(self):
        _, credential, _ = self.bootstrap()
        token = credential.token()
        self.api.unreachable = True  # stopped, or auto-stopped
        self.api.now += 4 * DAY
        self.assertEqual(oc.ensure(credential)['renewalFailed'], 'unavailable')
        self.assertEqual(credential.token(), token)
        self.api.unreachable = False  # started again within the lifetime
        self.assertEqual(oc.ensure(credential)['renewed'], 'self')

    def test_if_due_never_calls_the_api_before_half_life(self):
        _, credential, _ = self.bootstrap()
        calls = len(self.api.calls)
        self.assertNotIn('renewed', oc.ensure(credential, if_due=True))
        self.assertEqual(len(self.api.calls), calls)
        self.assertEqual(oc.ensure(credential, force=True)['renewed'], 'self')

    def test_open_file_modes_are_refused(self):
        _, credential, _ = self.bootstrap()
        credential.token_file.chmod(0o644)
        with self.assertRaisesRegex(oc.CredentialError, 'readable by other users'):
            oc.ensure(credential)
        credential.token_file.chmod(0o600)
        credential.kubeconfig.chmod(0o640)
        with self.assertRaisesRegex(oc.CredentialError, 'readable by other users'):
            oc.ensure(credential)

    def test_a_kubeconfig_of_another_identity_is_refused(self):
        _, credential, _ = self.bootstrap()
        document = json.loads(credential.kubeconfig.read_text())
        document['users'][0]['user'] = {'token': ADMIN_TOKEN}
        oc.write_private(credential.kubeconfig, json.dumps(document))
        with self.assertRaisesRegex(oc.CredentialError, 'authenticates as "kube:admin"'):
            oc.ensure(credential)


class LongLivedTests(Base):
    def test_long_lived_token_is_opt_in_and_reverted(self):
        config, credential, report = self.bootstrap({'longLivedToken': True})
        self.assertEqual(report['mode'], 'long-lived')
        secret = self.api.get('secrets', oc.LONG_LIVED_SECRET, oc.NAMESPACE)
        self.assertEqual(secret['type'], 'kubernetes.io/service-account-token')
        self.assertIsNone(credential.metadata()['expiresAt'])
        self.api.now += 365 * DAY
        self.assertNotIn('renewed', oc.ensure(credential))
        self.assertTrue(oc.status(credential)['warning'].startswith('long-lived token'))
        # Turning it off deletes the Secret, which revokes its token.
        old = credential.token()
        config = self.load({'kubeconfig': str(credential.kubeconfig)})
        credential = self.credential(config)
        report = oc.bootstrap(credential, config['kubeconfig'], self.config_path, sleep=lambda s: None)
        self.assertIn('deleted', report['objects']['Secret/' + oc.LONG_LIVED_SECRET])
        self.assertIsNone(self.api.authenticate(old))
        self.assertEqual(credential.metadata()['mode'], 'tokenrequest')

    def test_a_changed_mode_needs_the_bootstrap(self):
        _, credential, _ = self.bootstrap()
        config = self.load({'longLivedToken': True, 'kubeconfig': str(credential.kubeconfig)})
        with self.assertRaisesRegex(oc.CredentialError, 'longLivedToken changed since the bootstrap'):
            oc.ensure(self.credential(config))

    def test_long_lived_and_token_seconds_are_exclusive(self):
        with self.assertRaisesRegex(ValueError, 'does not apply with longLivedToken'):
            self.load({'longLivedToken': True, 'tokenSeconds': 7200})


class RevokeTests(Base):
    def test_revoke_as_administrator_removes_everything(self):
        _, credential, _ = self.bootstrap()
        token = credential.token()
        out = io.StringIO()
        with redirect_stdout(out), redirect_stderr(io.StringIO()):
            self.assertEqual(up.main(['credentials', 'revoke', '--yes', '--config', str(self.config_path)],
                                     binaries={'kubectl': 'kubectl'}, runner=self.api), 0)
        report = json.loads(out.getvalue())
        self.assertEqual(report['revokedBy'], 'kube:admin')
        self.assertEqual(self.api.objects, {})
        self.assertIsNone(self.api.authenticate(token))
        self.assertFalse(credential.directory.exists())
        self.assertNotIn('operatorCredential', json.loads(self.config_path.read_text()))
        self.assertEqual(report['configBlockRemoved'], {'kubeconfig': str(credential.kubeconfig)})

    def test_self_revoke_leaves_no_privileged_binding(self):
        _, credential, _ = self.bootstrap()
        self.api.admin_valid = False
        report = oc.revoke(credential, self.admin_kubeconfig)
        self.assertEqual(report['deleted'], ['RoleBinding/ai-sdlc-operator-token', 'Role/ai-sdlc-operator-token',
                                             'ClusterRoleBinding/ai-sdlc-operator'])
        self.assertIsNone(self.api.get('clusterrolebindings.rbac.authorization.k8s.io', oc.CLUSTER_ROLE_BINDING))
        self.assertIn('hold no rights', report['remaining'])
        self.assertEqual(sorted(k[0] for k in self.api.objects), ['namespaces', 'serviceaccounts'])
        self.assertFalse(credential.kubeconfig.exists())

    def test_revoke_requires_confirmation(self):
        self.bootstrap()
        with redirect_stdout(io.StringIO()), self.assertRaisesRegex(ValueError, 'confirmation'):
            up.main(['credentials', 'revoke', '--config', str(self.config_path)], binaries={'kubectl': 'kubectl'},
                    runner=self.api, interactive=False)
        self.assertEqual(len(self.api.objects), 5)

    def test_local_only_touches_no_cluster(self):
        _, credential, _ = self.bootstrap()
        calls = len(self.api.calls)
        report = oc.revoke(credential, local_only=True)
        self.assertEqual(len(self.api.calls), calls)
        self.assertEqual(len(report['localFilesRemoved']), 4)


class ActivationTests(Base):
    def args(self, action):
        return SimpleNamespace(action=action, config=self.config_path)

    def test_every_command_prefers_the_operator_kubeconfig(self):
        config, credential, _ = self.bootstrap()
        with redirect_stderr(io.StringIO()):
            for action in ('status', 'down', 'bridge-sync', 'up'):
                effective = up.activate_operator_credential(config, self.args(action), {'kubectl': 'kubectl'}, self.api)
                self.assertEqual(effective['kubeconfig'], str(credential.kubeconfig))
                self.assertEqual(effective['context'], config['context'])
        # An expired one stops the command before it acts, with the remedy.
        self.api.admin_valid = False
        self.api.now += 8 * DAY
        with redirect_stderr(io.StringIO()), self.assertRaisesRegex(oc.CredentialError, 'credentials bootstrap'):
            up.activate_operator_credential(config, self.args('status'), {'kubectl': 'kubectl'}, self.api)

    def test_the_first_up_bootstraps_other_commands_wait_for_it(self):
        self.logs = []
        config = self.load()
        err = io.StringIO()
        with redirect_stderr(err):
            self.assertIs(up.activate_operator_credential(config, self.args('status'), {'kubectl': 'kubectl'}, self.api),
                          config)
        self.assertIn('not bootstrapped yet', err.getvalue())
        self.assertEqual(self.api.objects, {})
        with redirect_stderr(err):
            effective = up.activate_operator_credential(config, self.args('up'), {'kubectl': 'kubectl'}, self.api,
                                                        sleep=lambda s: None)
        self.assertNotEqual(effective['kubeconfig'], config['kubeconfig'])
        self.assertEqual(len(self.api.objects), 5)
        self.assert_no_secret(err.getvalue())

    def test_open_publications_refuse_before_the_first_up_bootstraps(self):
        # #1508: the stranding guard runs before the operator credential
        # bootstrap, so its refusal really changes nothing.
        self.logs = []
        path = self.write_config({}, install=dict(json.loads(EXAMPLE.read_text())['install'], merge=True,
                                                   repository='example/project'))
        config = up.load(path, 'up')
        state = install.state_dir(config['cluster'])
        state.mkdir(parents=True, exist_ok=True)
        (state / up.openshift_install.MARKER).write_text(json.dumps({'clusterUID': 'kube-system-uid-1'}))
        with patch.object(up.github_client, 'from_gh', return_value='x' * 40), \
                patch.object(up.github_client, 'open_publication_pulls', return_value=[{'pullRequest': 7, 'issue': 5}]), \
                redirect_stdout(io.StringIO()), redirect_stderr(io.StringIO()), \
                self.assertRaisesRegex(ValueError, 'Nothing was changed'):
            up.main(['up', '--config', str(path)], binaries={'kubectl': 'kubectl', 'oc': 'oc', 'helm': 'helm'},
                    runner=self.api, sleep=lambda s: None)
        self.assertEqual(self.api.objects, {})
        self.assertEqual(self.api.calls, [])
        self.assertIn('operatorCredential', path.read_text())
        self.assertEqual(json.loads(path.read_text())['operatorCredential'], {})

    def test_without_the_block_nothing_changes(self):
        config = up.load(self.write_config(), 'status')
        self.assertIs(up.activate_operator_credential(config, SimpleNamespace(action='up'), {'kubectl': 'kubectl'},
                                                      self.api), config)
        self.assertEqual(self.api.calls, [])

    def test_the_operator_is_never_a_ci_administrator(self):
        config = self.load()
        groups = []

        class Cluster:
            kubectl = ['kubectl']

            def read_runner(self, command, **options):
                return completed(json.dumps({'status': {'userInfo': {'username': oc.USERNAME,
                                                                     'groups': ['system:serviceaccounts']}}}))

            def get(self, resource, name=None, namespace=None):
                groups.append(name)
                return None
        report, change = up.plan_admin_group(Cluster(), dict(config, admins={'users': ['alice']}), 'uid')
        self.assertEqual(change[0], 'create')
        self.assertEqual(change[1]['users'], ['alice'])
        self.assertTrue(report['operatorCredential'])

    def test_plan_names_the_operator_identity(self):
        config = self.load({'tokenSeconds': 3 * DAY})
        identities = up.identities(config)
        self.assertIn(oc.USERNAME, identities['admin'])
        self.assertIn('259200 s', identities['admin'])


class ConfigTests(Base):
    def test_schema_and_loader_agree(self):
        import jsonschema
        schema = json.loads(up.SCHEMA.read_text())
        self.assertEqual(set(schema['properties']['operatorCredential']['properties']),
                         {'kubeconfig', 'tokenSeconds', 'clusterRole', 'longLivedToken'})
        valid = [{}, {'tokenSeconds': 3600}, {'tokenSeconds': 30 * DAY, 'clusterRole': 'cluster-admin'},
                 {'longLivedToken': True, 'kubeconfig': 'operator/kubeconfig'}]
        invalid = [{'tokenSeconds': 600}, {'tokenSeconds': 31 * DAY}, {'clusterRole': 'Bad Role'}, {'extra': 1},
                   {'longLivedToken': 'yes'}, {'longLivedToken': True, 'tokenSeconds': 7200}, {'kubeconfig': ''}]
        for block in valid:
            path = self.write_config(block)
            jsonschema.validate(json.loads(path.read_text()), schema)
            up.load(path, 'status')
        for block in invalid:
            path = self.write_config(block)
            with self.assertRaises(jsonschema.ValidationError, msg=block):
                jsonschema.validate(json.loads(path.read_text()), schema)
            with self.assertRaises(ValueError, msg=block):
                up.load(path, 'status')

    def test_requires_the_installer_service_account(self):
        import jsonschema
        path = self.write_config({}, installerIdentity={'mode': 'kubeconfig'})
        with self.assertRaises(jsonschema.ValidationError):
            jsonschema.validate(json.loads(path.read_text()), json.loads(up.SCHEMA.read_text()))
        with self.assertRaisesRegex(ValueError, 'requires installerIdentity.mode serviceaccount'):
            up.load(path, 'status')

    def test_a_relative_kubeconfig_resolves_against_the_file(self):
        config = self.load({'kubeconfig': 'operator/kubeconfig'})
        self.assertEqual(config['operatorCredential']['kubeconfig'], str((self.dir / 'operator/kubeconfig').resolve()))

    def test_credential_flags_belong_to_credentials(self):
        path = self.write_config({})
        for argv in (['status', '--if-due'], ['up', '--admin-user', 'kubeadmin'], ['credentials'],
                     ['status', 'refresh'], ['credentials', 'refresh', '--admin-user', 'kubeadmin'],
                     ['credentials', 'status', '--local-only'], ['credentials', 'bootstrap', '--if-due']):
            with self.assertRaises((ValueError, SystemExit), msg=argv), redirect_stderr(io.StringIO()):
                up.main(argv + ['--config', str(path)], binaries={'kubectl': 'kubectl'}, runner=self.api)
        self.assertEqual(self.api.calls, [])


class ModelCredentialFlagTests(Base):
    def test_refresh_model_credential_is_refused_for_credentials(self):
        _, credential, _ = self.bootstrap()
        with self.assertRaisesRegex(ValueError, 'applies to up only'):
            up.main(['credentials', 'refresh', '--refresh-model-credential', '--config', str(self.config_path)],
                    binaries={'kubectl': 'kubectl'}, runner=self.api)


class TimerTemplateTests(unittest.TestCase):
    DEPLOY = install.ROOT / 'deploy/openshift'

    def unit(self, name):
        parser = configparser.ConfigParser(strict=False, interpolation=None)
        parser.optionxform = str
        parser.read_string((self.DEPLOY / name).read_text())
        return parser

    def test_service_renews_only_when_due_and_holds_no_secret(self):
        text = (self.DEPLOY / 'ai-sdlc-operator-credential-refresh.service').read_text()
        service = self.unit('ai-sdlc-operator-credential-refresh.service')['Service']
        self.assertEqual(service['Type'], 'oneshot')
        self.assertIn('./install.sh openshift credentials refresh --if-due --config', service['ExecStart'])
        self.assertEqual(service['UMask'], '0077')
        self.assertEqual(service['NoNewPrivileges'], 'yes')
        for word in ('token=', 'password', 'Bearer', 'BEGIN'):
            self.assertNotIn(word, text)

    def test_timer_runs_twice_a_day_and_catches_up(self):
        timer = self.unit('ai-sdlc-operator-credential-refresh.timer')['Timer']
        self.assertEqual(timer['OnCalendar'], '*-*-* 00/12:00:00')
        self.assertEqual(timer['Persistent'], 'true')
        # Twice a day stays far inside the shortest renewal window (half of
        # the minimum token lifetime is 30 minutes: a timer cannot cover it,
        # so the docs pair short lifetimes with command-driven renewal).
        self.assertLess(12 * 3600, oc.DEFAULT_TOKEN_SECONDS * oc.RENEW_FRACTION)


class LoginTests(Base):
    def requests(self, authorize_status=302, token='sha256~fake-oauth-token-for-the-bootstrap'):
        seen = []

        def request(method, url, headers, context):
            seen.append((method, url, dict(headers)))
            if url.endswith('/.well-known/oauth-authorization-server'):
                return 200, {}, json.dumps({'authorization_endpoint': 'https://oauth.apps.beta.example/oauth/authorize'}).encode()
            if '/oauth/authorize' in url:
                if authorize_status == 401:
                    return 401, {}, b''
                return 302, {'location': 'https://oauth.apps.beta.example/oauth/token/implicit#access_token=' + token
                             + '&expires_in=86400&token_type=Bearer'}, b''
            if method == 'DELETE':
                return 200, {}, b'{}'
            raise AssertionError(url)
        return seen, request

    def test_login_sends_the_password_once_over_tls_and_revokes_the_token(self):
        seen, request = self.requests()
        stanza = {'server': SERVER}
        token = login(stanza, 'kubeadmin', PASSWORD, request)
        self.assertEqual(token, 'sha256~fake-oauth-token-for-the-bootstrap')
        self.assertTrue(all(url.startswith('https://') for _, url, _ in seen))
        basic = base64.b64encode(('kubeadmin:' + PASSWORD).encode()).decode()
        self.assertEqual([h.get('Authorization') for _, _, h in seen], [None, 'Basic ' + basic])
        self.assertIn('client_id=openshift-challenging-client', seen[1][1])
        self.assertTrue(logout(stanza, token, request))
        method, url, headers = seen[-1]
        self.assertEqual(method, 'DELETE')
        self.assertTrue(url.startswith(SERVER + '/apis/oauth.openshift.io/v1/useroauthaccesstokens/sha256~'))
        self.assertNotIn(token, url)

    def test_refusals(self):
        _, request = self.requests(authorize_status=401)
        with self.assertRaisesRegex(ValueError, 'refused the user name or password'):
            login({'server': SERVER}, 'kubeadmin', PASSWORD, request)
        with self.assertRaisesRegex(ValueError, 'never sent over unverified TLS'):
            login({'server': SERVER, 'insecure-skip-tls-verify': True}, 'kubeadmin', PASSWORD, request)

    def test_administrator_login_is_temporary(self):
        seen, request = self.requests()
        with patch.object(oc, 'https_request', request), oc.administrator_login(
                self.api, 'kubectl', self.admin_kubeconfig, 'admin', 'kubeadmin', lambda: PASSWORD) as kubeconfig:
            self.assertEqual(stat.S_IMODE(kubeconfig.stat().st_mode), 0o600)
            self.assertEqual(stat.S_IMODE(kubeconfig.parent.stat().st_mode), 0o700)
            document = json.loads(kubeconfig.read_text())
            self.assertEqual(document['clusters'][0]['cluster']['server'], SERVER)
            self.assertNotIn(PASSWORD, kubeconfig.read_text())
        self.assertFalse(kubeconfig.parent.exists())
        self.assertEqual(seen[-1][0], 'DELETE')

    def test_password_sources(self):
        read, write = os.pipe()
        os.write(write, (PASSWORD + '\n').encode())
        os.close(write)
        self.assertEqual(oc.read_password(fd=read), PASSWORD)
        stdin = io.StringIO(PASSWORD + '\n')
        stdin.isatty = lambda: False
        self.assertEqual(oc.read_password(use_stdin=True, stdin=stdin), PASSWORD)
        tty = io.StringIO()
        tty.isatty = lambda: True
        self.assertEqual(oc.read_password(use_stdin=True, stdin=tty, prompt=lambda text: PASSWORD), PASSWORD)
        with self.assertRaisesRegex(ValueError, '--admin-user needs --password-stdin or --password-fd'):
            oc.read_password()
        empty = io.StringIO('\n')
        empty.isatty = lambda: False
        with self.assertRaisesRegex(ValueError, 'No password'):
            oc.read_password(use_stdin=True, stdin=empty)

    def test_the_standard_descriptors_are_refused_before_any_read(self):
        # Refused by the guard itself: never opened, so neither an empty
        # stdin nor an unreadable stderr can make the test pass instead
        # (and a removed guard cannot close this process's descriptors).
        def opened(fd, *args, **kwargs):
            raise AssertionError('descriptor %d was opened' % fd)
        with patch.object(oc.os, 'fdopen', opened):
            for fd in (0, 1, 2):
                with self.subTest(fd=fd), self.assertRaisesRegex(
                        ValueError, r'^--password-fd takes a descriptor other than 0, 1 or 2 \(use --password-stdin '
                                    r'for stdin\)$'):
                    oc.read_password(fd=fd)

    def test_bootstrap_with_a_one_time_login_never_shows_the_password(self):
        seen, request = self.requests(token=ADMIN_TOKEN)
        path = self.write_config({})
        stdin = io.StringIO(PASSWORD + '\n')
        stdin.isatty = lambda: False
        out, err = io.StringIO(), io.StringIO()
        temporary = self.dir / 'tmp'
        temporary.mkdir()
        with patch.object(oc, 'https_request', request), patch('sys.stdin', stdin), redirect_stdout(out), \
                redirect_stderr(err), patch.object(tempfile, 'tempdir', str(temporary)):
            self.assertEqual(up.main(['credentials', 'bootstrap', '--config', str(path), '--admin-user', 'kubeadmin',
                                      '--password-stdin'], binaries={'kubectl': 'kubectl'}, runner=self.api,
                                     sleep=lambda s: None), 0)
        self.assertEqual(json.loads(out.getvalue())['bootstrappedBy'], 'kube:admin')
        self.assert_no_secret(out.getvalue(), err.getvalue(), path.read_text())
        self.assertEqual(seen[-1][0], 'DELETE')  # the one-time OAuth token is revoked
        self.assertEqual(list(temporary.iterdir()), [])  # the login directory is gone


def login(stanza, username, password, request):
    with patch.object(oc, 'https_request', request):
        return oc.oauth_login(stanza, username, password)


def logout(stanza, token, request):
    with patch.object(oc, 'https_request', request):
        return oc.oauth_logout(stanza, token)


def self_signed_ca(directory):
    """A throwaway self-signed CA certificate (PEM), made with openssl."""
    key, cert = Path(directory) / 'ca.key', Path(directory) / 'ca.pem'
    subprocess.run(['openssl', 'req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-keyout', str(key), '-out', str(cert),
                    '-days', '1', '-subj', '/CN=fake-test-ca'], check=True, capture_output=True)
    return cert.read_bytes()


class PasswordInputTests(Base):
    BAD = b'pa\xe9ss-\xff\xfe-word'

    def assert_no_input(self, text):
        for fragment in ('pa', 'ss-', 'word', '\\xe9', '\\xff', 'position', 'codec', "can't decode"):
            self.assertNotIn(fragment, text.replace('password', '').replace('Password', ''))

    def test_non_utf8_input_never_reaches_an_error(self):
        read, write = os.pipe()
        os.write(write, self.BAD + b'\n')
        os.close(write)
        with self.assertRaises(ValueError) as raised:
            oc.read_password(fd=read)
        self.assertEqual(str(raised.exception), 'The password on descriptor %d is not valid UTF-8' % read)
        stdin = SimpleNamespace(isatty=lambda: False, buffer=io.BytesIO(self.BAD + b'\n'))
        with self.assertRaises(ValueError) as raised:
            oc.read_password(use_stdin=True, stdin=stdin)
        self.assertEqual(str(raised.exception), 'The password on stdin is not valid UTF-8')

    def test_non_utf8_stdin_through_the_command_shows_nothing_of_it(self):
        path = self.write_config({})
        stdin = io.TextIOWrapper(io.BytesIO(self.BAD + b'\n'), encoding='utf-8')
        out, err = io.StringIO(), io.StringIO()
        with patch('sys.stdin', stdin), redirect_stdout(out), redirect_stderr(err):
            try:
                up.main(['credentials', 'bootstrap', '--config', str(path), '--admin-user', 'kubeadmin',
                         '--password-stdin'], binaries={'kubectl': 'kubectl'}, runner=self.api, sleep=lambda s: None)
            except ValueError as error:
                print('openshift: ' + install.failure_message(error), file=sys.stderr)  # as the CLI does
        self.assertIn('not valid UTF-8', err.getvalue())
        self.assert_no_input(out.getvalue() + err.getvalue())
        self.assertEqual(self.api.objects, {})

    def test_length_bounds(self):
        for size, ok in ((4096, True), (4097, False)):
            for ending in (b'\n', b'\r\n', b''):
                data = b'x' * size + ending
                stdin = SimpleNamespace(isatty=lambda: False, buffer=io.BytesIO(data))
                read, write = os.pipe()
                os.write(write, data)
                os.close(write)
                for call in (lambda: oc.read_password(use_stdin=True, stdin=stdin), lambda: oc.read_password(fd=read)):
                    if ok:
                        self.assertEqual(call(), 'x' * size)
                    else:
                        with self.assertRaisesRegex(ValueError, 'longer than 4096 bytes'):
                            call()


class GuardTests(Base):
    """Each test fails when the guard it names is removed or weakened."""

    def requests(self, endpoint='https://oauth.apps.beta.example/oauth/authorize',
                 location='https://oauth.apps.beta.example/oauth/token/implicit#access_token='
                          'sha256~fake-oauth-token-for-the-bootstrap'):
        seen = []

        def request(method, url, headers, tls):
            seen.append((method, url, dict(headers)))
            if url.endswith('/.well-known/oauth-authorization-server'):
                return 200, {}, json.dumps({'authorization_endpoint': endpoint}).encode()
            if '/oauth/authorize' in url:
                return 302, {'location': location}, b''
            if method == 'DELETE':
                return 200, {}, b'{}'
            raise AssertionError(url)
        return seen, request

    def test_proxy_and_tls_server_name_are_refused_for_the_password(self):
        for field, value in (('proxy-url', 'http://proxy.example:3128'), ('tls-server-name', 'api.other.example')):
            seen, request = self.requests()
            with self.assertRaisesRegex(ValueError, field):
                login({'server': SERVER, field: value}, 'kubeadmin', PASSWORD, request)
            self.assertEqual(seen, [])  # nothing was sent anywhere

    def test_the_oauth_endpoint_must_be_https(self):
        seen, request = self.requests(endpoint='http://oauth.apps.beta.example/oauth/authorize')
        with self.assertRaisesRegex(ValueError, 'no HTTPS OAuth authorization endpoint'):
            login({'server': SERVER}, 'kubeadmin', PASSWORD, request)
        self.assertFalse(any('Authorization' in headers for _, _, headers in seen))

    def test_the_api_ca_is_pinned(self):
        try:
            pem = self_signed_ca(self.dir)
        except (OSError, subprocess.CalledProcessError):
            self.skipTest('openssl is not available')
        stanza = {'server': SERVER, 'certificate-authority-data': base64.b64encode(pem).decode()}
        # Never the system roots when the kubeconfig names a CA.
        with patch.object(oc.ssl, 'create_default_context', side_effect=AssertionError('system roots loaded')):
            context = oc._api_context(stanza)
        # Only the kubeconfig's CA, no system roots; verification on.
        self.assertEqual([c['subject'] for c in context.get_ca_certs()], [((('commonName', 'fake-test-ca'),),)])
        self.assertEqual(context.verify_mode, oc.ssl.CERT_REQUIRED)
        self.assertTrue(context.check_hostname)
        with self.assertRaisesRegex(ValueError, 'never sent over unverified TLS'):
            oc._api_context({'server': SERVER, 'insecure-skip-tls-verify': True})

    def test_links_and_non_regular_files_are_refused(self):
        _, credential, _ = self.bootstrap()
        elsewhere = self.dir / 'elsewhere'
        elsewhere.write_text(credential.token())
        elsewhere.chmod(0o600)
        credential.token_file.unlink()
        credential.token_file.symlink_to(elsewhere)
        with self.assertRaisesRegex(oc.CredentialError, 'not a regular file'):
            oc.ensure(credential)
        credential.token_file.unlink()
        credential.token_file.mkdir()
        with self.assertRaisesRegex(oc.CredentialError, 'not a regular file'):
            oc.status(credential)
        # A linked directory is refused too.
        linked = self.dir / 'linked'
        linked.symlink_to(credential.directory)
        with self.assertRaisesRegex(oc.CredentialError, 'not a plain directory'):
            oc._check_directory(linked)

    def test_a_linked_credential_directory_is_refused_as_a_link(self):
        _, credential, _ = self.bootstrap()
        token = credential.token_file.read_text()
        real = self.dir / 'real-credential-directory'
        credential.directory.rename(real)
        credential.directory.symlink_to(real)
        # A link to a plain 0700 directory of this user: only the link
        # refusal stops it, at the check and through every command.
        self.assertEqual(stat.S_IMODE(real.stat().st_mode), 0o700)
        for call in (lambda: oc._check_directory(credential.directory),
                     lambda: oc._check_directory(credential.directory, tighten=True),
                     lambda: oc.ensure(credential, force=True), lambda: oc.status(credential)):
            with self.assertRaisesRegex(oc.CredentialError, 'is a symbolic link, not a plain directory; refusing'):
                call()
        self.assertEqual((real / 'token').read_text(), token)
        self.assertEqual(sum(' create token ' in ' '.join(c) + ' ' for c in self.api.calls), 1)
        # Not a link and not a directory: the plain-directory refusal.
        plain = self.dir / 'plain-file'
        plain.write_text('')
        with self.assertRaisesRegex(oc.CredentialError, 'plain-file is not a plain directory; refusing'):
            oc._check_directory(plain)

    def test_administrator_renewal_needs_another_identity_than_the_operator(self):
        _, credential, _ = self.bootstrap()
        token = credential.token_file.read_text()
        # The configured kubeconfig is another file that still authenticates,
        # as the operator itself (cluster-admin by default): it reaches the
        # same cluster and the owned service account, so only the identity
        # check keeps the operator from renewing itself as "administrator".
        operator_token = fake_jwt({'sub': oc.USERNAME, 'n': 'second-operator-token'})
        self.api.tokens[operator_token] = {'user': oc.USERNAME, 'sa': self.api.account_uid(), 'exp': None}
        document = json.loads(self.admin_kubeconfig.read_text())
        document['users'][0]['user']['token'] = operator_token
        self.admin_kubeconfig.write_text(json.dumps(document))
        self.assertNotEqual(Path(credential.config['kubeconfig']).resolve(), credential.kubeconfig.resolve())
        self.api.now += 8 * DAY
        with self.assertRaisesRegex(oc.CredentialError, 'expired at .*credentials bootstrap --config'):
            oc.ensure(credential, self.config_path)
        # It was asked (and answered as the operator), then nothing else.
        self.assertIn('whoami', self.api.calls[-1])
        self.assertIn(str(self.admin_kubeconfig), self.api.calls[-1])
        self.assertEqual(sum(' create token ' in ' '.join(c) + ' ' for c in self.api.calls), 1)
        self.assertEqual(credential.token_file.read_text(), token)
        self.assertEqual(credential.metadata()['renewedBy'], 'bootstrap')

    def test_oauth_token_name_known_answer(self):
        # OpenShift names an OAuthAccessToken "sha256~" + unpadded base64url
        # of the SHA-256 of the token without its "sha256~" prefix. A wrong
        # name makes the revocation DELETE return 404, which oauth_logout
        # reports as already revoked while the token stays live.
        secret = 'fake-oauth-token-known-answer-0001'
        # The pinned name, split so no secret detector matches this source
        # (it names an object; .gitleaksignore lists the first commit's line).
        known = 'sha256' + '~' + 'AUp44qARFxU_hLABLthIV8K7j1L6ImdSiAyHxsEpG9Q'
        self.assertEqual(oc.oauth_token_name('sha256~' + secret), known)
        # The same value derived independently: standard base64, then the
        # URL alphabet by hand, then no padding.
        digest = base64.b64encode(hashlib.sha256(secret.encode('ascii')).digest()).decode('ascii')
        expected = 'sha256~' + digest.replace('+', '-').replace('/', '_').rstrip('=')
        self.assertIn('/', digest)
        self.assertTrue(digest.endswith('='))
        self.assertEqual(oc.oauth_token_name('sha256~' + secret), expected)
        self.assertEqual(oc.oauth_token_name(secret), expected)
        self.assertNotEqual(oc.oauth_token_name('sha256~fake-oauth-token-known-answer-0002'), expected)

    def test_files_and_directories_of_another_user_are_refused(self):
        _, credential, _ = self.bootstrap()
        with patch.object(oc, '_uid', lambda: os.getuid() + 1):
            with self.assertRaisesRegex(oc.CredentialError, 'belongs to another user'):
                oc.ensure(credential)
            with self.assertRaisesRegex(oc.CredentialError, 'belongs to another user'):
                oc._check_private_file(credential.token_file)
            with self.assertRaisesRegex(oc.CredentialError, 'belongs to another user'):
                oc.status(credential)
            with self.assertRaisesRegex(oc.CredentialError, 'credential directory .* belongs to another user'):
                oc._check_directory(credential.directory)
            with self.assertRaisesRegex(oc.CredentialError, 'credential directory .* belongs to another user'):
                oc.ensure(credential, read_only=True)

    def test_the_directory_is_forced_to_0700_and_status_refuses_a_loose_one(self):
        _, credential, _ = self.bootstrap()
        credential.directory.chmod(0o755)
        with self.assertRaisesRegex(oc.CredentialError, 'has mode 755'):
            oc.status(credential)
        with self.assertRaisesRegex(oc.CredentialError, 'has mode 755'):
            oc.ensure(credential, read_only=True)
        oc.ensure(credential)
        self.assertEqual(stat.S_IMODE(credential.directory.stat().st_mode), 0o700)
        fresh = self.dir / 'fresh' / 'operator'
        oc._private_directory(fresh)
        self.assertEqual(stat.S_IMODE(fresh.stat().st_mode), 0o700)

    def test_the_oauth_token_is_revoked_on_every_failure(self):
        for failure in ('body', 'mkdtemp', 'logout-error'):
            seen, request = self.requests()
            if failure == 'logout-error':
                inner = request

                def request(method, url, headers, tls, inner=inner):
                    if method == 'DELETE':
                        seen.append((method, url, dict(headers)))
                        raise oc.http.client.BadStatusLine('garbled')  # an HTTPException, not an OSError
                    return inner(method, url, headers, tls)
            directories = []
            err = io.StringIO()
            with redirect_stderr(err), self.assertRaises(RuntimeError, msg=failure):
                with patch.object(oc.tempfile, 'mkdtemp', side_effect=RuntimeError('no space')) if failure == 'mkdtemp' \
                        else patch.object(oc, 'MAX_PASSWORD_BYTES', oc.MAX_PASSWORD_BYTES):
                    with patch.object(oc, 'https_request', request), oc.administrator_login(
                            self.api, 'kubectl', self.admin_kubeconfig, 'admin', 'kubeadmin', lambda: PASSWORD) as kubeconfig:
                        directories.append(kubeconfig.parent)
                        raise RuntimeError('the bootstrap failed')
            self.assertEqual(seen[-1][0], 'DELETE', failure)
            for directory in directories:
                self.assertFalse(directory.exists(), failure)
            if failure == 'logout-error':
                self.assertIn('could not revoke', err.getvalue())

    def test_an_unexpected_token_is_revoked_not_kept(self):
        seen, request = self.requests(location='https://oauth.apps.beta.example/implicit#access_token=sha256~short')
        with self.assertRaisesRegex(ValueError, 'no usable access token'):
            login({'server': SERVER}, 'kubeadmin', PASSWORD, request)
        self.assertEqual(seen[-1][0], 'DELETE')
        self.assertNotIn('sha256~short', seen[-1][1])

    def test_revoke_refuses_foreign_objects(self):
        _, credential, _ = self.bootstrap()
        binding = self.api.get('clusterrolebindings.rbac.authorization.k8s.io', oc.CLUSTER_ROLE_BINDING)
        del binding['metadata']['annotations'][oc.MARKER_ANNOTATION]
        with self.assertRaisesRegex(oc.CredentialError, 'was not created by this installation'):
            oc.revoke(credential, self.admin_kubeconfig)
        self.assertEqual(len(self.api.objects), 5)
        self.assertFalse([c for c in self.api.calls if 'delete' in c])
        self.assertTrue(credential.exists())

    def test_admin_revoke_deletes_the_cluster_binding_before_the_identity(self):
        self.bootstrap({'longLivedToken': True})
        credential = self.credential(up.load(self.config_path, 'status'))
        oc.revoke(credential, self.admin_kubeconfig)
        deletes = [c[c.index('delete') + 1:c.index('delete') + 3] for c in self.api.calls if 'delete' in c]
        self.assertEqual(deletes, [['secrets', oc.LONG_LIVED_SECRET], ['rolebindings.rbac.authorization.k8s.io', oc.TOKEN_ROLE],
                                   ['roles.rbac.authorization.k8s.io', oc.TOKEN_ROLE],
                                   ['clusterrolebindings.rbac.authorization.k8s.io', oc.CLUSTER_ROLE_BINDING],
                                   ['serviceaccounts', oc.SERVICE_ACCOUNT], ['namespaces', oc.NAMESPACE]])

    def test_the_password_is_never_written_to_any_file(self):
        temporary = self.dir / 'tmp'
        temporary.mkdir()
        written = []
        real_write, real_replace = oc.write_private, oc._replace_json

        def record(path, data):
            written.append((str(path), data))
            return real_write(path, data)

        def record_json(path, document):
            written.append((str(path), json.dumps(document)))
            return real_replace(path, document)
        seen, request = GuardTests.requests(self, location='https://oauth.apps.beta.example/implicit#access_token='
                                            + ADMIN_TOKEN)
        path = self.write_config({})
        stdin = io.TextIOWrapper(io.BytesIO(PASSWORD.encode() + b'\n'), encoding='utf-8')
        with patch.object(oc, 'write_private', record), patch.object(oc, '_replace_json', record_json), \
                patch.object(tempfile, 'tempdir', str(temporary)), patch.object(oc, 'https_request', request), \
                patch('sys.stdin', stdin), redirect_stdout(io.StringIO()), redirect_stderr(io.StringIO()):
            self.assertEqual(up.main(['credentials', 'bootstrap', '--config', str(path), '--admin-user', 'kubeadmin',
                                      '--password-stdin'], binaries={'kubectl': 'kubectl'}, runner=self.api,
                                     sleep=lambda s: None), 0)
        self.assertGreaterEqual(len(written), 6)  # login token and kubeconfig, credential files, configuration
        encoded = base64.b64encode(('kubeadmin:' + PASSWORD).encode()).decode()
        for target, data in written:
            self.assertNotIn(PASSWORD, data, target)
            self.assertNotIn(encoded, data, target)
        for file in self.dir.rglob('*'):
            if file.is_file():
                content = file.read_bytes()
                self.assertNotIn(PASSWORD.encode(), content, file)
                self.assertNotIn(encoded.encode(), content, file)


class HardeningTests(Base):
    def test_refresh_fails_when_the_renewal_fails(self):
        _, credential, _ = self.bootstrap()
        self.api.unreachable = True
        self.api.now += 4 * DAY
        with redirect_stdout(io.StringIO()) as out, redirect_stderr(io.StringIO()):
            code = up.main(['credentials', 'refresh', '--if-due', '--config', str(self.config_path)],
                           binaries={'kubectl': 'kubectl'}, runner=self.api)
        self.assertEqual(code, 1)
        self.assertEqual(json.loads(out.getvalue())['renewalFailed'], 'unavailable')

    def test_a_kubeconfig_that_skips_tls_verification_is_refused(self):
        document = json.loads(self.admin_kubeconfig.read_text())
        document['clusters'][0]['cluster']['insecure-skip-tls-verify'] = True
        self.admin_kubeconfig.write_text(json.dumps(document))
        config = self.load()
        with self.assertRaisesRegex(oc.CredentialError, 'skips TLS verification'):
            oc.bootstrap(self.credential(config), config['kubeconfig'], self.config_path, sleep=lambda s: None)
        self.assertEqual(self.api.objects, {})

    def test_administrator_renewal_checks_cluster_and_ownership(self):
        _, credential, _ = self.bootstrap()
        self.api.now += 8 * DAY
        self.api.uid = 'another-cluster'
        with redirect_stderr(io.StringIO()), self.assertRaisesRegex(oc.CredentialError, 'expired'):
            oc.ensure(credential)
        self.api.uid = 'kube-system-uid-1'
        account = self.api.get('serviceaccounts', oc.SERVICE_ACCOUNT, oc.NAMESPACE)
        del account['metadata']['annotations'][oc.MARKER_ANNOTATION]
        with self.assertRaisesRegex(oc.CredentialError, 'expired'):
            oc.ensure(credential)
        self.assertFalse([c for c in self.api.calls if ['create', 'token'] == c[7:9]][1:])

    def test_long_lived_refuses_another_identity(self):
        _, credential, _ = self.bootstrap({'longLivedToken': True})
        document = json.loads(credential.kubeconfig.read_text())
        document['users'][0]['user'] = {'token': ADMIN_TOKEN}
        oc.write_private(credential.kubeconfig, json.dumps(document))
        with self.assertRaisesRegex(oc.CredentialError, 'authenticates as "kube:admin"'):
            oc.ensure(credential)

    def test_raw_stderr_never_reaches_a_message(self):
        _, credential, _ = self.bootstrap()
        self.api.noise = '\nrequest body echo: SENSITIVE-DETAIL-1234'
        self.api.admin_valid = False
        account = self.api.remove('serviceaccounts', oc.SERVICE_ACCOUNT, oc.NAMESPACE)
        self.api.add(account)
        with self.assertRaises(oc.CredentialError) as raised:
            oc.ensure(credential, self.config_path)
        self.assertNotIn('SENSITIVE-DETAIL', str(raised.exception))
        self.assertIn('Unauthorized', str(raised.exception))

    def test_timeouts_are_handled(self):
        _, credential, _ = self.bootstrap()
        self.api.timeouts = {'whoami'}
        report = oc.ensure(credential)  # not due: the review timed out, the token is kept
        self.assertTrue(any('timed out' in line for line in self.logs))
        self.assertNotIn('renewed', report)
        self.api.timeouts = {'token'}
        self.api.now += 4 * DAY
        self.assertEqual(oc.ensure(credential)['renewalFailed'], 'unavailable')
        self.api.now = NOW + 7 * DAY - 3600
        with self.assertRaisesRegex(oc.CredentialError, 'timed out'):
            oc.ensure(credential)

    def test_a_long_up_is_covered_by_the_usable_threshold(self):
        _, credential, _ = self.bootstrap()
        self.api.unreachable = True
        self.api.now = NOW + 7 * DAY - 5 * 3600  # 5 hours left, renewal impossible
        with self.assertRaisesRegex(oc.CredentialError, 'renewing it failed'):
            oc.ensure(credential)
        self.assertGreaterEqual(oc.MIN_USABLE_SECONDS, 4 * 3600)

    def test_status_down_plan_and_rotate_plan_are_read_only(self):
        config, credential, _ = self.bootstrap()
        self.api.now += 4 * DAY  # renewal due
        before = {p: (p.read_bytes(), p.stat().st_mtime_ns) for p in credential.directory.iterdir()}
        calls = len(self.api.calls)
        err = io.StringIO()
        with redirect_stderr(err):
            for action, plan in (('status', False), ('down', True), ('rotate', True)):
                effective = up.activate_operator_credential(config, SimpleNamespace(action=action, plan=plan,
                                                                                    config=self.config_path),
                                                            {'kubectl': 'kubectl'}, self.api)
                self.assertEqual(effective['kubeconfig'], str(credential.kubeconfig))
            oc.status(credential)
        self.assertIn('renewalDue', err.getvalue())
        self.assertEqual({p: (p.read_bytes(), p.stat().st_mtime_ns) for p in credential.directory.iterdir()}, before)
        self.assertFalse([c for c in self.api.calls[calls:] if ['create', 'token'] == c[7:9]])
        # An expired token still stops them.
        self.api.now += 4 * DAY
        with redirect_stderr(io.StringIO()), self.assertRaisesRegex(oc.CredentialError, 'expired'):
            up.activate_operator_credential(config, SimpleNamespace(action='status', plan=False, config=self.config_path),
                                            {'kubectl': 'kubectl'}, self.api)

    def test_revoke_restores_the_state_kubeconfig(self):
        _, credential, _ = self.bootstrap()
        state = install.state_dir('ai-sdlc-beta')
        state.mkdir(parents=True)
        oc.write_private(state / 'kubeconfig', credential.kubeconfig.read_text())  # as up leaves it
        with redirect_stdout(io.StringIO()) as out, redirect_stderr(io.StringIO()):
            up.main(['credentials', 'revoke', '--yes', '--config', str(self.config_path)], binaries={'kubectl': 'kubectl'},
                    runner=self.api)
        self.assertIn('restored', json.loads(out.getvalue())['stateKubeconfig'])
        self.assertEqual((state / 'kubeconfig').read_text(), self.admin_kubeconfig.read_text())
        self.assertEqual(stat.S_IMODE((state / 'kubeconfig').stat().st_mode), 0o600)


if __name__ == '__main__':
    unittest.main()
