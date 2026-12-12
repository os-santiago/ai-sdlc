"""The dedicated installer identity of ./install.sh openshift up (#1205).

Two privilege tiers:

- bootstrap, with the configured kubeconfig and context (a cluster
  administrator): the OLM prerequisites, the sandbox runtime, the
  administrator Group, and the installer identity itself (bootstrap_objects):
  Namespace ai-sdlc-system, ServiceAccount ai-sdlc-installer, ClusterRole and
  ClusterRoleBinding ai-sdlc-installer, and a Role and RoleBinding in
  openshift-image-registry for the production role's registry port-forward.
- install, upgrade and teardown, as system:serviceaccount:ai-sdlc-system:
  ai-sdlc-installer: Session mints a short-lived token with the TokenRequest
  API (kubectl create token, read from the administrator's kubectl stdout and
  never printed), writes it to a private token file (0600) in a private
  temporary directory (0700), next to a kubeconfig that names the configured
  context, points at the same cluster (server and CA read from the configured
  context, never its user) and authenticates with tokenFile. client-go (kubectl,
  helm) rereads a tokenFile, so a refresher thread mints a new token before the
  current one expires and long phases never fail on an expired token. The
  directory is removed on exit, success or failure.

The ClusterRole (RULES) lists what the installer, the Helm release and the
production role do. It is not cluster-admin, but it holds escalate and bind on
roles and clusterroles: the chart creates Roles and ClusterRoles (in many
namespaces, some named after the configured repositories) granting
permissions the installer does not otherwise hold, and Kubernetes allows that
only to an identity that holds them or has escalate (create cannot be
restricted by resourceNames). A holder of this token can therefore grant
itself more: it is administrator-equivalent against a stolen token, and the
protections are that only a cluster administrator can mint one, each lasts
tokenSeconds, and it never leaves the private directory
(docs/operations/openshift.md#installer-service-account).
"""
import json
import os
from pathlib import Path
import re
import shutil
import sys
import tempfile
import threading

NAMESPACE = 'ai-sdlc-system'
SERVICE_ACCOUNT = 'ai-sdlc-installer'
NAME = 'ai-sdlc-installer'
USERNAME = 'system:serviceaccount:' + NAMESPACE + ':' + SERVICE_ACCOUNT
REGISTRY_NAMESPACE = 'openshift-image-registry'
REGISTRY_ROLE = 'ai-sdlc-installer-registry-forward'

MODES = ('serviceaccount', 'kubeconfig')
DEFAULT_MODE = 'serviceaccount'
DEFAULT_TOKEN_SECONDS = 3600
# The TokenRequest API refuses less than 10 minutes.
MIN_TOKEN_SECONDS, MAX_TOKEN_SECONDS = 600, 86400
TOKEN_REQUEST_SECONDS = 30

RBAC = 'rbac.authorization.k8s.io'
FULL = ('get', 'list', 'watch', 'create', 'update', 'patch', 'delete')
READ = ('get', 'list', 'watch')

# (apiGroups, resources, verbs, why): the ClusterRole, in this order, and
# the table in docs/operations/openshift.md#installer-service-account.
RULES = (
    (('',), ('namespaces',), FULL,
     'the installer creates and annotates its namespaces (ownership, SELinux MCS); down deletes those it owns'),
    (('',), ('configmaps', 'services', 'serviceaccounts', 'persistentvolumeclaims', 'resourcequotas', 'limitranges'),
     FULL, 'chart, Tekton CI catalog and production role objects'),
    (('',), ('secrets',), ('get', 'list', 'create', 'update', 'patch', 'delete'),
     'Helm keeps its release in Secrets of ai-sdlc-runtime; the installer creates the credentials it is given and '
     'reads the database role Secrets on upgrade; no watch'),
    (('',), ('pods',), ('get', 'list', 'watch', 'create', 'delete'), 'installer probes and readiness waits'),
    (('',), ('pods/log',), ('get',), 'probe results'),
    (('',), ('serviceaccounts/token',), ('create',),
     'short-lived tokens of the chart\'s own service accounts (the delivery pusher of the production role)'),
    (('',), ('nodes', 'events', 'endpoints', 'persistentvolumes'), READ, 'preflights and waits (read-only)'),
    (('apps',), ('deployments', 'statefulsets'), FULL, 'the release workloads and the production modules'),
    (('apps',), ('replicasets', 'daemonsets'), READ, 'rollout status (read-only)'),
    (('batch',), ('jobs', 'cronjobs'), FULL, 'migrator Job and backup CronJob'),
    (('networking.k8s.io',), ('networkpolicies',), FULL, 'chart and catalog network policies'),
    ((RBAC,), ('roles', 'rolebindings', 'clusterroles', 'clusterrolebindings'), FULL,
     'the chart\'s and the catalog\'s RBAC'),
    ((RBAC,), ('roles', 'clusterroles'), ('bind', 'escalate'),
     'to create the chart\'s Roles and ClusterRoles, whose permissions the installer does not hold (see the '
     'escalation note)'),
    (('admissionregistration.k8s.io',), ('validatingadmissionpolicies', 'validatingadmissionpolicybindings'), FULL,
     'the chart\'s and the Tekton CI catalog\'s admission policies'),
    (('scheduling.k8s.io',), ('priorityclasses',), FULL, 'the Tekton CI PriorityClass'),
    (('node.k8s.io',), ('runtimeclasses',), ('get', 'list', 'watch', 'delete'),
     'the sandbox RuntimeClass preflight; down deletes a RuntimeClass the installer annotated (bootstrap creates '
     'kata or crun as administrator)'),
    (('storage.k8s.io',), ('storageclasses',), READ, 'storage preflight (read-only)'),
    (('apiextensions.k8s.io',), ('customresourcedefinitions',), READ, 'operator API preflights (read-only)'),
    (('route.openshift.io',), ('routes',), FULL, 'console and production Routes'),
    (('route.openshift.io',), ('routes/custom-host',), ('create', 'update', 'patch'),
     'Routes with a configured host (console.route.host, production.appsDomain)'),
    (('tekton.dev',), ('tasks', 'pipelines', 'pipelineruns', 'taskruns'), FULL,
     'the Tekton CI catalog and the dependency cache fill'),
    (('operator.tekton.dev',), ('tektonconfigs',), ('get', 'list', 'watch', 'patch'),
     'the OpenShift Pipelines preflight and install.configureOpenShiftPipelines'),
    (('operators.coreos.com',), ('subscriptions', 'clusterserviceversions'), READ,
     'the OpenShift Pipelines preflight (read-only)'),
    (('monitoring.coreos.com',), ('podmonitors',), FULL, 'the chart\'s PodMonitor'),
    (('postgresql.cnpg.io',), ('clusters',), FULL, 'the chart\'s CloudNativePG Cluster (when selected)'),
    (('user.openshift.io',), ('groups',), ('get', 'list'), 'the administrator identity preflight (read-only)'),
    (('config.openshift.io',), ('featuregates',), ('get',), 'the exec protocol check (read-only)'),
    (('imageregistry.operator.openshift.io',), ('configs',), ('get',),
     'the internal delivery registry preflight (read-only)'),
)
# In openshift-image-registry only: the production role seeds the base image
# through a port-forward to the integrated registry's Service.
REGISTRY_RULES = (
    (('',), ('services', 'pods'), ('get', 'list'), 'resolve the registry Service\'s pod'),
    (('',), ('pods/portforward',), ('create',), 'port-forward to the integrated registry (production bootstrap)'),
)

ESCALATION_NOTE = (
    'The installer creates the chart\'s Roles and ClusterRoles, which grant permissions it does not otherwise hold '
    '(pods/exec, secrets in other namespaces, ...). Kubernetes accepts that only from an identity that holds every '
    'granted permission or has escalate, and a binding only from one that holds them or has bind on the role. '
    'create cannot be limited by resourceNames and the chart\'s role names follow the configured repositories, '
    'so the ClusterRole grants escalate and bind on roles and clusterroles without resourceNames. A holder of the '
    'installer token can therefore grant itself any permission: treat the token like cluster-admin. What the '
    'service account adds is that no personal token is needed or expires mid-run, every change is attributed to '
    'it, only a cluster administrator can mint a token (TokenRequest in ai-sdlc-system), and each token lasts '
    'installerIdentity.tokenSeconds and never leaves a private temporary directory.')


def _rules(rules):
    return [{'apiGroups': list(groups), 'resources': list(resources), 'verbs': list(verbs)}
            for groups, resources, verbs, _ in rules]


def bootstrap_objects():
    """name -> (resource, object), in creation order (unowned: the caller
    adds its ownership metadata)."""
    subject = [{'kind': 'ServiceAccount', 'name': SERVICE_ACCOUNT, 'namespace': NAMESPACE}]
    return {
        'namespace': ('namespaces', {'apiVersion': 'v1', 'kind': 'Namespace', 'metadata': {
            'name': NAMESPACE, 'labels': {'app.kubernetes.io/part-of': 'ai-sdlc'}}}),
        'serviceAccount': ('serviceaccounts', {'apiVersion': 'v1', 'kind': 'ServiceAccount', 'metadata': {
            'name': SERVICE_ACCOUNT, 'namespace': NAMESPACE}, 'automountServiceAccountToken': False}),
        'clusterRole': ('clusterroles.' + RBAC, {'apiVersion': RBAC + '/v1', 'kind': 'ClusterRole',
                                                 'metadata': {'name': NAME}, 'rules': _rules(RULES)}),
        'clusterRoleBinding': ('clusterrolebindings.' + RBAC, {
            'apiVersion': RBAC + '/v1', 'kind': 'ClusterRoleBinding', 'metadata': {'name': NAME},
            'roleRef': {'apiGroup': RBAC, 'kind': 'ClusterRole', 'name': NAME}, 'subjects': subject}),
        'registryRole': ('roles.' + RBAC, {'apiVersion': RBAC + '/v1', 'kind': 'Role', 'metadata': {
            'name': REGISTRY_ROLE, 'namespace': REGISTRY_NAMESPACE}, 'rules': _rules(REGISTRY_RULES)}),
        'registryRoleBinding': ('rolebindings.' + RBAC, {
            'apiVersion': RBAC + '/v1', 'kind': 'RoleBinding', 'metadata': {'name': REGISTRY_ROLE,
                                                                           'namespace': REGISTRY_NAMESPACE},
            'roleRef': {'apiGroup': RBAC, 'kind': 'Role', 'name': REGISTRY_ROLE}, 'subjects': subject}),
    }


# Deletion order of down: bindings first, the Namespace (with the service
# account) last, so the identity never keeps a binding to a missing role.
TEARDOWN_ORDER = ('clusterRoleBinding', 'registryRoleBinding', 'registryRole', 'clusterRole', 'serviceAccount',
                  'namespace')


def covers(group, resource, verb, rules=RULES):
    """Whether the rules grant verb on group/resource (no wildcard is used)."""
    return any(group in groups and resource in resources and verb in verbs for groups, resources, verbs, _ in rules)


def rules_table():
    """The markdown rows of the docs table, one per rule."""
    rows = ['| API groups | Resources | Verbs | Why |', '| --- | --- | --- | --- |']
    for scope, rules in (('cluster', RULES), (REGISTRY_NAMESPACE, REGISTRY_RULES)):
        for groups, resources, verbs, why in rules:
            rows.append('| ' + ', '.join('`' + (g or 'core') + '`' for g in groups) + ' | '
                        + ', '.join('`' + r + '`' for r in resources) + ' | ' + ', '.join(verbs) + ' | '
                        + ('' if scope == 'cluster' else '(' + scope + ' only) ') + why + ' |')
    return rows


# --- install tier: the short-lived token ------------------------------------

# Fields of the configured context's cluster the private kubeconfig copies.
CLUSTER_FIELDS = ('server', 'certificate-authority-data', 'tls-server-name', 'proxy-url', 'insecure-skip-tls-verify')
_TOKEN = re.compile(r'[A-Za-z0-9._-]{16,8192}')


def cluster_stanza(run, kubectl):
    """The configured context's cluster (server, CA, TLS name, proxy): one
    jsonpath per field, so the context's user and its credentials never
    reach this process. The CA is public data."""
    template = ''.join('{.clusters[0].cluster.' + field + '}{"\\n"}' for field in CLUSTER_FIELDS)
    result = run(kubectl + ['config', 'view', '--raw', '--minify', '--flatten', '-o', 'jsonpath=' + template],
                 capture_output=True, check=False)
    lines = (result.stdout or '').split('\n') if result.returncode == 0 else []
    if len(lines) < len(CLUSTER_FIELDS):
        raise ValueError('Cannot read the cluster of the configured context from the kubeconfig (kubectl exit %d)'
                         % result.returncode)
    stanza = {field: value.strip() for field, value in zip(CLUSTER_FIELDS, lines) if value.strip()}
    if not stanza.get('server', '').startswith('https://'):
        raise ValueError('The configured context\'s cluster has no https server; the installer token is sent only over TLS')
    if 'insecure-skip-tls-verify' in stanza:
        if stanza['insecure-skip-tls-verify'] not in ('true', 'false'):
            raise ValueError('The configured context\'s insecure-skip-tls-verify is not a boolean')
        stanza['insecure-skip-tls-verify'] = stanza['insecure-skip-tls-verify'] == 'true'
        if not stanza['insecure-skip-tls-verify']:
            del stanza['insecure-skip-tls-verify']
    return stanza


def kubeconfig_document(stanza, context, token_file):
    """The private kubeconfig: the configured context's name (so the
    installer's ownership record and the production role, which name that
    context, keep working), the same cluster, the token by file."""
    return {'apiVersion': 'v1', 'kind': 'Config', 'preferences': {},
            'clusters': [{'name': NAME, 'cluster': dict(stanza)}],
            'users': [{'name': NAME, 'user': {'tokenFile': str(token_file)}}],
            'contexts': [{'name': context, 'context': {'cluster': NAME, 'user': NAME}}],
            'current-context': context}


def _write_private(path, data):
    """Write data to path as 0600 from the first byte, then rename over the
    target: a reader (client-go rereading the tokenFile) never sees a
    partial file."""
    path = Path(path)
    temporary = path.with_name('.' + path.name + '.new')
    temporary.unlink(missing_ok=True)
    fd = os.open(temporary, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
    with os.fdopen(fd, 'w') as output:
        output.write(data)
    os.replace(temporary, path)


class Session:
    """The install tier's credentials, as a context manager: a private
    directory with the token file and the kubeconfig, a refresher thread,
    and removal of both on exit. The token is read from the kubectl child's
    stdout, written only to the token file and never printed, logged or
    passed as an argument."""

    def __init__(self, run, kubectl, context, seconds=DEFAULT_TOKEN_SECONDS, refresh_seconds=None, refresher=True,
                 log=None):
        self.run, self.kubectl, self.context, self.seconds = run, list(kubectl), context, seconds
        # Well before expiry, and again at least once if a refresh fails.
        self.refresh_seconds = refresh_seconds if refresh_seconds is not None else max(60, seconds // 3)
        self.refresher, self.log = refresher, log or (lambda message: print(message, file=sys.stderr, flush=True))
        self.directory = self.kubeconfig = self.token_file = None
        self.minted = 0
        self._stop, self._thread, self._lock = threading.Event(), None, threading.Lock()

    def mint(self):
        """TokenRequest for the installer service account; the token goes
        straight to the token file."""
        command = self.kubectl + ['create', 'token', SERVICE_ACCOUNT, '-n', NAMESPACE, '--duration', '%ds' % self.seconds]
        result = self.run(command, capture_output=True, check=False, timeout=TOKEN_REQUEST_SECONDS)
        token = (result.stdout or '').strip() if result.returncode == 0 else ''
        if not _TOKEN.fullmatch(token):
            error = (result.stderr or '').strip().splitlines()
            # stderr names the failure (Forbidden, NotFound); stdout, which
            # would hold the token, is never shown.
            raise ValueError('Cannot mint a token for ' + USERNAME + ' with the TokenRequest API (kubectl exit %d): %s'
                             % (result.returncode, error[-1] if error else 'no token returned'))
        with self._lock:
            _write_private(self.token_file, token + '\n')
            self.minted += 1
        return self.seconds

    def _loop(self):
        while not self._stop.wait(self.refresh_seconds):
            try:
                self.mint()
            except Exception as error:  # A failed refresh keeps the current token until it expires.
                self.log('WARNING: refreshing the installer token failed (the current one stays valid until it '
                         'expires): ' + str(error))

    def __enter__(self):
        self.directory = Path(tempfile.mkdtemp(prefix='ai-sdlc-installer-'))
        try:
            self.directory.chmod(0o700)
            self.token_file = self.directory / 'token'
            self.kubeconfig = self.directory / 'kubeconfig'
            stanza = cluster_stanza(self.run, self.kubectl)
            self.mint()
            _write_private(self.kubeconfig, json.dumps(kubeconfig_document(stanza, self.context, self.token_file),
                                                       indent=2) + '\n')
            if self.refresher:
                self._thread = threading.Thread(target=self._loop, name='ai-sdlc-installer-token', daemon=True)
                self._thread.start()
        except BaseException:
            self.close()
            raise
        return self

    def close(self):
        self._stop.set()
        if self._thread is not None:
            self._thread.join(timeout=TOKEN_REQUEST_SECONDS + 5)
            self._thread = None
        if self.directory is not None:
            shutil.rmtree(self.directory, ignore_errors=True)

    def __exit__(self, *exc):
        self.close()
        return False
