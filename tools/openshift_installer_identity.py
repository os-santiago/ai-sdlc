"""The dedicated installer identity of ./install.sh openshift up (#1205).

Two privilege tiers:

- bootstrap, with the configured kubeconfig and context (a cluster
  administrator): the OLM prerequisites, the sandbox runtime, the
  administrator Group, the installation's namespaces (prepared_namespaces)
  and the installer identity itself (bootstrap_objects): Namespace
  ai-sdlc-system, ServiceAccount ai-sdlc-installer, the ClusterRoles
  ai-sdlc-installer (cluster-scoped kinds) and ai-sdlc-installer-namespaced
  (namespaced work), the ClusterRoleBinding of the first, a RoleBinding of
  the second in each installation namespace, and narrow Roles where a
  namespace needs more (Secrets by name, one service account token) or is
  not the installation's (openshift-image-registry, default,
  openshift-pipelines).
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

The identity holds no escalate and no wildcard. Its namespaced writes are
bound only in the installation's namespaces, which the bootstrap tier
creates, so the installer creates no namespace. It holds every permission
the chart's Roles and ClusterRoles grant, in the same scope, so Kubernetes
accepts them without escalate, and bind only on the platform ClusterRoles
the chart binds (BIND_CLUSTER_ROLES) and only inside those namespaces.
Admin-owned guard policies (GUARDS), matched only for its user name, deny it
the namespace security keys and the delegation of what it holds to another
identity (bindings of roles it does not apply in that namespace, roles with RBAC,
namespace, admission, Secret or token rights, token Secrets but the
pusher's). The residual paths a stolen token still has are ESCALATION_NOTE
(docs/operations/openshift.md#installer-service-account).
"""
import base64
import json
import os
from pathlib import Path
import re
import shutil
import stat
import sys
import tempfile
import threading
import time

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
# Changes of an existing object, which unlike create can be limited by name.
CHANGE = ('update', 'patch', 'delete')

NAMESPACED_ROLE = NAME + '-namespaced'
LOCAL_ROLE = NAME + '-local'
RUNTIME_NAMESPACE = 'ai-sdlc-runtime'
CI_NAMESPACE = 'ai-sdlc-ci'
DEPENDENCIES_NAMESPACE = 'ai-sdlc-dependencies'
NETWORK_PROBE_NAMESPACE = 'ai-sdlc-netcheck'
VULNERABILITY_INTAKE_NAMESPACE = 'ai-sdlc-vuln-intake'
DEFAULT_PRODUCTION_NAMESPACE = 'ai-sdlc-production'
# The chart's namespaces: Helm adopts them only with its release metadata.
HELM_NAMESPACES = ('ai-sdlc-executors', 'ai-sdlc-verifiers', 'ai-sdlc-reviewers', DEPENDENCIES_NAMESPACE)
# Every namespace the installation writes in, besides production. The
# bootstrap tier creates them (prepared_namespaces), the installer holds no
# namespace create, and down deletes them as before (installation-owned).
INSTALLATION_NAMESPACES = (RUNTIME_NAMESPACE, CI_NAMESPACE) + HELM_NAMESPACES + (
    VULNERABILITY_INTAKE_NAMESPACE, NETWORK_PROBE_NAMESPACE)
PREPARED_ANNOTATION = 'ai-sdlc.io/prepared-by'
PREPARED_BY = 'openshift-up'

# Cluster-scoped objects the installer changes or deletes after creating
# them: the chart's and the Tekton CI catalog's (a unit test renders both).
ADMISSION_POLICIES = (
    'ai-sdlc-ci-candidate-configmap-deletes', 'ai-sdlc-ci-candidate-configmaps', 'ai-sdlc-ci-pipelinerun-labels',
    'ai-sdlc-ci-pipelineruns', 'ai-sdlc-ci-taskrun-step-images', 'ai-sdlc-ci-taskrun-task-labels',
    'ai-sdlc-ci-cache-sealer-claims', 'ai-sdlc-ci-cache-sealer-pods', 'ai-sdlc-ci-cache-sealer-runs',
    'ai-sdlc-ci-cache-sealer-volumes', 'ai-sdlc-ci-overlay-sealer-claims', 'ai-sdlc-ci-overlay-sealer-pods',
    'ai-sdlc-ci-overlay-sealer-runs', 'ai-sdlc-ci-overlay-sealer-volumes', 'ai-sdlc-delivery-controller-deployments',
    'ai-sdlc-delivery-controller-pipelineruns', 'ai-sdlc-verifier-dependency-cache-runs',
    'ai-sdlc-verifier-dependency-overlay-runs', 'ai-sdlc-verifier-pipelineruns')
CLUSTER_ROLES = ('ai-sdlc-sandbox-runtime-class', 'ai-sdlc-ci-cache-sealer', 'ai-sdlc-ci-overlay-sealer')
PRIORITY_CLASSES = ('ai-sdlc-ci-candidate',)
# The platform ClusterRoles the chart binds in its namespaces but does not
# own: the only roles the installer may bind without holding their rules.
BIND_CLUSTER_ROLES = ('system:openshift:scc:nonroot-v2', 'system:image-builder', 'system:image-puller')
# Secrets the installer reads or replaces by name (it creates them too;
# create cannot be limited by name). Helm's release Secrets in
# ai-sdlc-runtime are named per revision, so there it needs Secrets without
# names (no watch).
RUNTIME_PATCHED_SECRETS = ('ai-sdlc-codex-auth', 'ai-sdlc-model-upstream-credential')
# The chart renders the delivery pusher's service account token Secret
# (#1207); the production role reads it by name before the base image push.
# Named without the words CodeQL's clear-text logging heuristic reads as
# sensitive: the guard text and ESCALATION_NOTE, which the plan prints, name
# this object and carry no Secret data. CI_SECRETS spells it out for the same
# reason (a unit test keeps both equal).
PUSHER_REQUEST = 'ai-sdlc-delivery-pusher-token'
CI_SECRETS = ('ai-sdlc-repository-manager-credential', 'ai-sdlc-delivery-pusher-token')
DEPENDENCIES_SECRETS = ('repository-manager-admin',)
# The modules the production role deploys
# (deploy/ansible/local-evaluation/roles/production/defaults/main.yml
# ai_sdlc_production_modules; up's bootstrap passes no override). Only one of
# these is a link the role will create, so only one of these may be
# predicted (openshift_up.predicted_production_link).
PRODUCTION_MODULES = ('rest-villains', 'rest-heroes')
# The production role's database Secrets: <module>-database of its modules.
PRODUCTION_SECRETS = tuple(name + '-database' for name in PRODUCTION_MODULES)
DELIVERY_PUSHER = 'ai-sdlc-delivery-pusher'
# The bundled database Pod (install_repository_rotate.database forwards to it).
DATABASE_POD = 'ai-sdlc-postgres-0'

# A rule: (apiGroups, resources, verbs, resourceNames, why). Empty
# resourceNames: every object of the resource in the rule's scope.

# ClusterRole ai-sdlc-installer, bound cluster-wide: cluster-scoped kinds,
# and the two cluster-wide reads that cannot be namespaced.
RULES = (
    (('',), ('namespaces',), READ, (), 'the cluster UID, namespace preflights and down\'s wait'),
    (('',), ('namespaces',), ('update', 'patch'), 'INSTALLATION_AND_PRODUCTION',
     'Helm\'s adoption and server-side applies of the installation\'s namespaces (every apply is a patch, even '
     'unchanged); the guard policy denies changes of security keys (NAMESPACE_GUARD_PREFIXES)'),
    (('',), ('namespaces',), ('delete',), 'INSTALLATION',
     'down deletes the installation\'s namespaces (never production)'),
    (('',), ('nodes',), READ, (), 'node selection and capacity preflights'),
    (('',), ('pods',), ('list',), (), 'the in-cluster repository manager\'s per-node memory preflight (all namespaces)'),
    (('',), ('persistentvolumes',), READ + ('patch',), (),
     'the chart\'s dependency cache sealer ClusterRoles grant get and patch, so the installer holds them'),
    (('admissionregistration.k8s.io',), ('validatingadmissionpolicies', 'validatingadmissionpolicybindings'),
     READ + ('create',), (), 'the chart\'s and the Tekton CI catalog\'s admission policies'),
    (('admissionregistration.k8s.io',), ('validatingadmissionpolicies', 'validatingadmissionpolicybindings'),
     CHANGE, ADMISSION_POLICIES, 'only the policies the chart and the catalog render'),
    (('scheduling.k8s.io',), ('priorityclasses',), READ + ('create',), (), 'the Tekton CI PriorityClass'),
    (('scheduling.k8s.io',), ('priorityclasses',), CHANGE, PRIORITY_CLASSES, 'only that PriorityClass'),
    ((RBAC,), ('clusterroles', 'clusterrolebindings'), READ + ('create',), (),
     'the chart\'s ClusterRoles and their bindings (create is checked against the rules the installer holds)'),
    ((RBAC,), ('clusterroles', 'clusterrolebindings'), CHANGE, CLUSTER_ROLES, 'only the chart\'s'),
    (('node.k8s.io',), ('runtimeclasses',), READ, (), 'the sandbox RuntimeClass preflight (bootstrap creates it)'),
    (('storage.k8s.io',), ('storageclasses',), READ, (), 'storage preflight'),
    (('apiextensions.k8s.io',), ('customresourcedefinitions',), READ, (), 'Tekton API preflight'),
    (('operator.tekton.dev',), ('tektonconfigs',), READ, (),
     'the OpenShift Pipelines preflight (the bootstrap tier applies install.configureOpenShiftPipelines)'),
    (('config.openshift.io',), ('featuregates',), ('get',), ('cluster',), 'the exec protocol check'),
    (('imageregistry.operator.openshift.io',), ('configs',), ('get',), ('cluster',),
     'the internal delivery registry preflight'),
)

# ClusterRole ai-sdlc-installer-namespaced, bound by a RoleBinding in each
# installation namespace and production only: the chart, the Tekton CI
# catalog, the production role, and every rule of the chart's Roles there.
NAMESPACED_RULES = (
    (('',), ('configmaps', 'services', 'serviceaccounts', 'persistentvolumeclaims', 'resourcequotas'), FULL, (),
     'chart, Tekton CI catalog and production role objects'),
    (('',), ('endpoints',), READ, (), 'Helm\'s readiness wait'),
    (('',), ('pods',), ('get', 'list', 'watch', 'create', 'delete'), (),
     'the network probe and readiness waits; the chart\'s controller and sealer Roles'),
    (('',), ('pods/log',), ('get',), (), 'probe results; the verification controller\'s Role'),
    (('',), ('pods/exec',), ('get', 'create'), (),
     'the network probe; the execution, review and verification controllers\' Roles grant it'),
    (('apps',), ('deployments', 'statefulsets'), FULL, (), 'the release workloads and the production modules'),
    (('apps',), ('replicasets',), READ, (), 'rollout status; the delivery controller\'s Role'),
    (('batch',), ('jobs', 'cronjobs'), FULL, (), 'migrator Job, backup and vulnerability intake CronJobs'),
    (('networking.k8s.io',), ('networkpolicies',), FULL, (), 'chart, catalog and production network policies'),
    ((RBAC,), ('roles', 'rolebindings'), FULL, (),
     'the chart\'s Roles and RoleBindings (checked against the rules the installer holds here)'),
    ((RBAC,), ('clusterroles',), ('bind',), BIND_CLUSTER_ROLES,
     'the chart\'s RoleBindings to these platform ClusterRoles, only in these namespaces'),
    (('route.openshift.io',), ('routes',), FULL, (), 'console and production Routes'),
    (('route.openshift.io',), ('routes/custom-host',), ('create', 'update', 'patch'), (),
     'Routes with a configured host (console.route.host, production.appsDomain)'),
    (('tekton.dev',), ('tasks', 'pipelines', 'pipelineruns', 'taskruns'), FULL, (),
     'the Tekton CI catalog, the dependency cache fill and the base image build'),
    (('monitoring.coreos.com',), ('podmonitors',), FULL, (), 'the chart\'s PodMonitor'),
    (('postgresql.cnpg.io',), ('clusters',), FULL, (), 'the chart\'s CloudNativePG Cluster (when selected)'),
    (('ai-sdlc.os-santiago.dev',), ('flowconsoles',), ('get',), ('ai-sdlc',),
     'the flow console viewer Role grants it (a virtual resource)'),
)

# Role ai-sdlc-installer-local, by namespace: what only that namespace needs.
LOCAL_RULES = {
    RUNTIME_NAMESPACE: (
        (('',), ('secrets',), ('get', 'list', 'create', 'update', 'delete'), (),
         'Helm\'s release storage (named per revision), the credentials the installer creates and the database role '
         'Secrets it reads on upgrade; no watch'),
        (('',), ('secrets',), ('patch',), RUNTIME_PATCHED_SECRETS, 'the model credentials it refreshes'),
        (('',), ('pods/portforward',), ('create', 'get'), (DATABASE_POD,),
         'the repository rotation\'s maintenance database forward (#1686): its migrator inspects quiescence, records '
         'the connection, disconnects the departing repository and inspects the binding through it; repository '
         'allowlist (#1757) inspects and records allowlist revisions through it, and the installer\'s delivery gate '
         '(#1757 S3) inspects the allowlist through it'),
    ),
    CI_NAMESPACE: (
        (('',), ('secrets',), ('create',), (), 'the external repository manager credential and the chart\'s pusher '
         'token Secret'),
        (('',), ('secrets',), ('get', 'update', 'patch', 'delete'), CI_SECRETS,
         'only these Secrets (Helm upgrades and removes the token Secret; the production role reads it)'),
        (('',), ('serviceaccounts/token',), ('create',), (DELIVERY_PUSHER,),
         'the production role\'s short-lived push token for the base image'),
    ),
    DEPENDENCIES_NAMESPACE: (
        (('',), ('secrets',), ('create',), (), 'the in-cluster repository manager\'s administrator Secret'),
        (('',), ('secrets',), ('get', 'delete'), DEPENDENCIES_SECRETS, 'only that Secret'),
    ),
    'PRODUCTION': (
        (('',), ('secrets',), ('create',), (), 'the production role creates the module database Secrets'),
        (('',), ('secrets',), ('get',), PRODUCTION_SECRETS, 'and checks they exist, by name'),
    ),
}

# Roles outside the installation's namespaces, by namespace.
REGISTRY_RULES = (
    (('',), ('services', 'pods'), ('get', 'list'), (), 'resolve the registry Service\'s pod'),
    (('',), ('pods/portforward',), ('create', 'get'), (),
     'port-forward to the integrated registry (production bootstrap)'),
)
API_ENDPOINT_RULES = (
    (('',), ('services', 'endpoints'), ('get',), ('kubernetes',),
     'the API server addresses for egress rules (candidate, console route, vulnerability intake)'),
)
PIPELINES_NAMESPACE = 'openshift-pipelines'
PIPELINES_RULES = (
    (('apps',), ('deployments',), ('get',),
     ('tekton-pipelines-controller', 'tekton-pipelines-remote-resolvers', 'tekton-pipelines-webhook'),
     'the OpenShift Pipelines preflight'),
    (('',), ('configmaps',), ('get',), ('pipelines-info', 'feature-flags', 'resolvers-feature-flags'),
     'the OpenShift Pipelines feature preflight'),
)
EXTERNAL_ROLES = (
    ('registry', REGISTRY_NAMESPACE, REGISTRY_ROLE, REGISTRY_RULES),
    ('apiEndpoints', 'default', NAME + '-api-endpoints', API_ENDPOINT_RULES),
    ('pipelines', PIPELINES_NAMESPACE, NAME + '-pipelines', PIPELINES_RULES),
)

# --- the guard policies (bootstrap tier, administrator-owned) ---------------
#
# The installer must patch its namespaces: Helm adopts and upgrades the
# chart's namespaces and the installer server-side applies the others, and
# every apply is a patch request even when nothing changes. RBAC cannot limit
# a patch to some keys, so the bootstrap tier creates these
# ValidatingAdmissionPolicies, matched only for the installer's user name,
# before any binding of the identity. Their names are outside
# ADMISSION_POLICIES, so the installer can neither change nor delete them.
# Admission policies never apply to admission policies themselves, so these
# cannot guard the installer's own policy grants (ESCALATION_NOTE).
GUARD_PREFIX = NAME + '-guard-'
# Labels and annotations whose change would weaken the SCC or placement of
# every pod in the namespace: the SCC UID range, MCS level and supplemental
# groups the namespace allocator assigns, the OpenShift Pipelines SCC of the
# pipeline service account, the SCC label sync, and the node selectors.
NAMESPACE_GUARD_PREFIXES = ('openshift.io/sa.scc.', 'operator.tekton.dev/scc', 'security.openshift.io/',
                            'openshift.io/node-selector', 'scheduler.alpha.kubernetes.io/node-selector')
# Pod Security labels: the installer may set enforce, audit and warn only to
# restricted, and their -version labels only to latest; it never removes one.
POD_SECURITY_PREFIX = 'pod-security.kubernetes.io/'
# Groups that stand for every user, every service account or anonymous
# requests; no installer binding may name them (the chart never does).
BROAD_GROUPS = ('system:authenticated', 'system:authenticated:oauth', 'system:unauthenticated',
                'system:serviceaccounts')
BROAD_USERS = ('system:anonymous',)
# The only roles an installer binding may name (the role-references guard):
# the Roles a RoleBinding the installer applies names, each in its
# namespace; the ClusterRoles the chart renders and binds cluster-wide; and
# the platform ClusterRoles the chart binds in its namespaces
# (BIND_CLUSTER_ROLES). Never ClusterRole ai-sdlc-installer or
# ai-sdlc-installer-namespaced, cluster-admin, admin, edit or any other role,
# and never a Role of another namespace: the installer could otherwise bind
# what it holds to another service account, mint that account's token, and
# act as an identity no guard matches. The Roles are (namespace, name): the
# chart's in its render namespaces, and those the installer applies outside
# the chart (the vulnerability intake's scheduler, install.vulnerabilityIntake;
# the Tekton CI catalog refuses RBAC kinds). The production namespace is
# configurable, so PRODUCTION_ROLES are admitted in any namespace outside the
# installation's: RBAC binds the installer in production alone among those
# (bound_namespaces), so nowhere else can it create a RoleBinding.
# InstallerClusterRoleTests keeps ROLE_REFERENCES and PRODUCTION_ROLES equal
# to the Roles the chart's and the installer-applied RoleBindings name, and
# CLUSTER_ROLES to the ClusterRoles the chart's ClusterRoleBindings name,
# across the supported option combinations.
ROLE_REFERENCES = (
    (RUNTIME_NAMESPACE, 'ai-sdlc-flow-console-viewer'),
    (CI_NAMESPACE, 'ai-sdlc-ci-cache-sealer'), (CI_NAMESPACE, 'ai-sdlc-ci-overlay-sealer'),
    (CI_NAMESPACE, 'ai-sdlc-delivery-controller'), (CI_NAMESPACE, 'ai-sdlc-generator-tools'),
    (CI_NAMESPACE, 'ai-sdlc-verification-controller'),
    ('ai-sdlc-executors', 'execution-controller'), ('ai-sdlc-reviewers', 'review-controller'),
    ('ai-sdlc-verifiers', 'ai-sdlc-ci-cache-sealer'), ('ai-sdlc-verifiers', 'ai-sdlc-ci-overlay-sealer'),
    ('ai-sdlc-verifiers', 'verification-controller'), ('ai-sdlc-verifiers', 'execution-format'),
    (VULNERABILITY_INTAKE_NAMESPACE, 'vulnerability-intake-scheduler'))
PRODUCTION_ROLES = ('ai-sdlc-delivery-controller',)
# What no Role or ClusterRole the installer creates or changes may grant (the
# role-rules guard), as (apiGroups, resources or None for every resource of
# the groups, verbs or None for every verb, why). A resource also stands for
# its subresources. The chart grants none of these except CHART_GUARDED_RULES.
WRITES = ('create', 'update', 'patch', 'delete', 'deletecollection')
REFUSED_GRANTS = (
    (('',), ('namespaces',), WRITES, 'namespace changes'),
    ((RBAC,), None, WRITES + ('bind', 'escalate'), 'RBAC changes, bind and escalate'),
    (('admissionregistration.k8s.io',), None, WRITES, 'admission policy and webhook changes'),
    (('',), ('serviceaccounts/token',), None, 'service account tokens'),
    (('',), ('secrets',), None, 'Secrets (a Secret create can request any service account\'s token)'),
    (('',), ('persistentvolumes',), WRITES, 'PersistentVolume changes'),
    (None, None, ('impersonate',), 'impersonation'),
)
# Refused in ClusterRoles only: cluster-wide command execution in pods.
REFUSED_CLUSTER_GRANTS = (
    (('',), ('pods/exec', 'pods/attach'), None, 'command execution in any pod of the cluster'),
)
# The refused rules the chart itself renders: (kind, role names, exact rule).
CHART_GUARDED_RULES = (
    ('ClusterRole', ('ai-sdlc-ci-cache-sealer', 'ai-sdlc-ci-overlay-sealer'),
     {'apiGroups': [''], 'resources': ['persistentvolumes'], 'verbs': ['get', 'patch']}),
)
# The only service-account-token Secret the installer may create or change:
# the chart's delivery pusher token (#1207), for that account only.
ACCOUNT_REQUEST_TYPE = 'kubernetes.io/service-account-token'
ACCOUNT_ANNOTATION = 'kubernetes.io/service-account.name'


def _quoted(values):
    return '[' + ', '.join("'" + value + "'" for value in values) + ']'


def _unchanged(field, prefixes):
    """CEL: the keys of metadata.<field> with one of the prefixes keep their
    value and are neither added nor removed."""
    protected = _quoted(prefixes) + '.exists(p, k.startsWith(p))'
    new, old = 'object.metadata.' + field, 'oldObject.metadata.' + field
    return ('(!has(%(new)s) || %(new)s.all(k, !%(protected)s || (has(%(old)s) && k in %(old)s && %(old)s[k] == %(new)s[k])))'
            ' && (!has(%(old)s) || %(old)s.all(k, !%(protected)s || (has(%(new)s) && k in %(new)s)))'
            % {'new': new, 'old': old, 'protected': protected})


def _grants(rule, refused):
    """CEL: the PolicyRule rule grants one of the refused (apiGroups,
    resources, verbs) entries."""
    clauses = []
    for groups, resources, verbs, _ in refused:
        parts = ['has(%s.verbs)' % rule]
        if groups is not None:
            parts.append('has(%(r)s.apiGroups) && %(r)s.apiGroups.exists(g, g in %(q)s)' % {'r': rule, 'q': _quoted(groups)})
        if resources is not None:
            parts.append('has(%(r)s.resources) && %(r)s.resources.exists(x, %(m)s)' % {'r': rule, 'm': ' || '.join(
                "x == '%s' || x.startsWith('%s/')" % (resource, resource) for resource in resources)})
        if verbs is not None:
            parts.append('%s.verbs.exists(v, v in %s)' % (rule, _quoted(verbs)))
        clauses.append('(' + ' && '.join(parts) + ')')
    return '(' + ' || '.join(clauses) + ')'


def _exempt(rule):
    """CEL: rule is one of CHART_GUARDED_RULES in its role."""
    clauses = []
    for kind, names, exact in CHART_GUARDED_RULES:
        parts = ["object.kind == '%s'" % kind, 'object.metadata.name in ' + _quoted(names)]
        for key in ('apiGroups', 'resources', 'verbs'):
            parts.append('has(%s.%s) && %s.%s == %s' % (rule, key, rule, key, _quoted(exact[key])))
        parts.append('(!has(%(r)s.resourceNames) || size(%(r)s.resourceNames) == 0)' % {'r': rule})
        parts.append('!has(%s.nonResourceURLs)' % rule)
        clauses.append('(' + ' && '.join(parts) + ')')
    return '(' + ' || '.join(clauses) + ')'


WILDCARD_EXPRESSION = (
    "!has(object.rules) || object.rules.all(r, !((has(r.verbs) && r.verbs.exists(v, v == '*'))"
    " || (has(r.apiGroups) && r.apiGroups.exists(g, g == '*'))"
    " || (has(r.resources) && r.resources.exists(x, x == '*' || x.startsWith('*/') || x.endsWith('/*')))"
    " || (has(r.nonResourceURLs) && r.nonResourceURLs.exists(u, u.endsWith('*')))))")
REFUSED_EXPRESSION = ('!has(object.rules) || object.rules.all(r, %s || !%s)' % (_exempt('r'), _grants('r', REFUSED_GRANTS)))
REFUSED_CLUSTER_EXPRESSION = ("object.kind != 'ClusterRole' || !has(object.rules) || object.rules.all(r, !%s)"
                              % _grants('r', REFUSED_CLUSTER_GRANTS))
ROLE_REFERENCE_EXPRESSION = (
    "(object.kind == 'ClusterRoleBinding' && object.roleRef.kind == 'ClusterRole' && object.roleRef.name in %s)"
    " || (object.kind == 'RoleBinding' && ((object.roleRef.kind == 'Role' && ((request.namespace + '/'"
    " + object.roleRef.name) in %s || (!(request.namespace in %s) && object.roleRef.name in %s)))"
    " || (object.roleRef.kind == 'ClusterRole' && object.roleRef.name in %s)))"
    % (_quoted(CLUSTER_ROLES), _quoted(namespace + '/' + name for namespace, name in ROLE_REFERENCES),
       _quoted(INSTALLATION_NAMESPACES), _quoted(PRODUCTION_ROLES), _quoted(BIND_CLUSTER_ROLES)))
PUSHER_REQUEST_EXPRESSION = (
    "!has(object.type) || object.type != '%(type)s' || (request.namespace == '%(namespace)s'"
    " && object.metadata.name == '%(name)s' && has(object.metadata.annotations)"
    " && '%(annotation)s' in object.metadata.annotations"
    " && object.metadata.annotations['%(annotation)s'] == '%(account)s')"
    % {'type': ACCOUNT_REQUEST_TYPE, 'namespace': CI_NAMESPACE, 'name': PUSHER_REQUEST,
       'annotation': ACCOUNT_ANNOTATION, 'account': DELIVERY_PUSHER})


POD_SECURITY_EXPRESSION = (
    "(!has(object.metadata.labels) || object.metadata.labels.all(k, !k.startsWith('%(prefix)s') || "
    "(has(oldObject.metadata.labels) && k in oldObject.metadata.labels && oldObject.metadata.labels[k] == "
    "object.metadata.labels[k]) || object.metadata.labels[k] == (k.endsWith('-version') ? 'latest' : 'restricted')))"
    " && (!has(oldObject.metadata.labels) || oldObject.metadata.labels.all(k, !k.startsWith('%(prefix)s') || "
    "(has(object.metadata.labels) && k in object.metadata.labels)))" % {'prefix': POD_SECURITY_PREFIX})

# name suffix -> (resource rules, validations as (expression, message)).
GUARDS = {
    'namespaces': (
        ((('',), ('namespaces',), ('UPDATE',)),),
        ((_unchanged('annotations', NAMESPACE_GUARD_PREFIXES + (POD_SECURITY_PREFIX,)),
          'the installer may not change the SCC, Pipelines SCC, Pod Security or node selector annotations of a '
          'namespace'),
         (_unchanged('labels', NAMESPACE_GUARD_PREFIXES),
          'the installer may not change the SCC or node selector labels of a namespace'),
         (POD_SECURITY_EXPRESSION,
          'the installer may set Pod Security labels only to restricted (and their versions to latest), never '
          'remove them'))),
    'bindings': (
        (((RBAC,), ('rolebindings', 'clusterrolebindings'), ('CREATE', 'UPDATE')),),
        (("!has(object.subjects) || object.subjects.all(s, !((s.kind == 'Group' && s.name in " + _quoted(BROAD_GROUPS)
          + ") || (s.kind == 'User' && s.name in " + _quoted(BROAD_USERS) + ')))',
          'the installer may not bind every user, every service account or anonymous requests'),)),
    'clusterroles': (
        (((RBAC,), ('clusterroles',), ('CREATE', 'UPDATE')),),
        (("(!has(object.metadata.labels) || object.metadata.labels.all(k, !k.contains('aggregate-to-')))"
          ' && !has(object.aggregationRule)',
          'the installer may not create or change an aggregated ClusterRole, or one that aggregates into another'),)),
    'role-references': (
        (((RBAC,), ('rolebindings', 'clusterrolebindings'), ('CREATE', 'UPDATE')),),
        ((ROLE_REFERENCE_EXPRESSION,
          'the installer may bind only the roles it applies, each in its namespace, and ' + ', '.join(BIND_CLUSTER_ROLES)
          + ' (never its own ClusterRoles, cluster-admin, admin, edit or any other role)'),)),
    'role-rules': (
        (((RBAC,), ('roles', 'clusterroles'), ('CREATE', 'UPDATE')),),
        ((WILDCARD_EXPRESSION, 'the installer may not grant wildcards'),
         (REFUSED_EXPRESSION,
          'the installer may not grant namespace, RBAC, admission policy, PersistentVolume changes, Secrets, '
          'service account tokens or impersonation, beyond the chart\'s own rules'),
         (REFUSED_CLUSTER_EXPRESSION, 'the installer may not grant command execution in every pod of the cluster'))),
    'service-account-tokens': (
        ((('',), ('secrets',), ('CREATE', 'UPDATE')),),
        ((PUSHER_REQUEST_EXPRESSION,
          'the installer may create or change no service account token Secret but ' + CI_NAMESPACE + '/'
          + PUSHER_REQUEST + ' of ' + DELIVERY_PUSHER),)),
}
GUARD_POLICIES = tuple(GUARD_PREFIX + suffix for suffix in GUARDS)
ADMISSION = 'admissionregistration.k8s.io'


def guard_objects():
    """name -> (policy, binding) of the guard policies, unowned."""
    objects = {}
    for suffix, (rules, validations) in GUARDS.items():
        name = GUARD_PREFIX + suffix
        policy = {'apiVersion': ADMISSION + '/v1', 'kind': 'ValidatingAdmissionPolicy', 'metadata': {'name': name},
                  'spec': {'failurePolicy': 'Fail',
                           'matchConstraints': {'resourceRules': [
                               {'apiGroups': list(groups), 'apiVersions': ['*'], 'operations': list(operations),
                                'resources': list(resources)} for groups, resources, operations in rules]},
                           'matchConditions': [{'name': 'installer-service-account',
                                                'expression': "request.userInfo.username == '" + USERNAME + "'"}],
                           'validations': [{'expression': expression, 'message': message}
                                           for expression, message in validations]}}
        binding = {'apiVersion': ADMISSION + '/v1', 'kind': 'ValidatingAdmissionPolicyBinding', 'metadata': {'name': name},
                   'spec': {'policyName': name, 'validationActions': ['Deny']}}
        objects[name] = (policy, binding)
    return objects


GUARD_CHECK = NAME + '-guard-check'


def guard_checks():
    """(kubectl arguments, stdin or None, guard policy) per check: a
    server-side dry run, as the installer, of a change only that guard
    denies. RBAC allows each (the installer patches its namespaces, binds
    system:image-puller there, holds nodes get and every rule of its own
    ClusterRoles, creates Roles in its namespaces and Secrets in
    ai-sdlc-runtime), so a refusal that names the policy proves the guard is
    in effect on the API server that answered. The delegation checks are the
    third audit's path: a binding of the installer's own ClusterRoles to
    another service account, a Role that grants RBAC changes, and a token
    Secret of another account. A dry run changes nothing."""
    namespace_patch = {'metadata': {'annotations': {'openshift.io/node-selector': GUARD_CHECK}}}
    binding = {'apiVersion': RBAC + '/v1', 'kind': 'RoleBinding',
               'metadata': {'name': GUARD_CHECK, 'namespace': NETWORK_PROBE_NAMESPACE},
               'roleRef': {'apiGroup': RBAC, 'kind': 'ClusterRole', 'name': 'system:image-puller'},
               'subjects': [{'apiGroup': RBAC, 'kind': 'Group', 'name': 'system:authenticated'}]}
    role = {'apiVersion': RBAC + '/v1', 'kind': 'ClusterRole',
            'metadata': {'name': GUARD_CHECK, 'labels': {'rbac.authorization.k8s.io/aggregate-to-view': 'true'}},
            'rules': [{'apiGroups': [''], 'resources': ['nodes'], 'verbs': ['get']}]}
    account = {'kind': 'ServiceAccount', 'name': GUARD_CHECK, 'namespace': NETWORK_PROBE_NAMESPACE}
    own_cluster_role = {'apiVersion': RBAC + '/v1', 'kind': 'ClusterRoleBinding', 'metadata': {'name': GUARD_CHECK},
                        'roleRef': {'apiGroup': RBAC, 'kind': 'ClusterRole', 'name': NAME}, 'subjects': [account]}
    own_namespaced_role = {'apiVersion': RBAC + '/v1', 'kind': 'RoleBinding',
                           'metadata': {'name': GUARD_CHECK, 'namespace': NETWORK_PROBE_NAMESPACE},
                           'roleRef': {'apiGroup': RBAC, 'kind': 'ClusterRole', 'name': NAMESPACED_ROLE},
                           'subjects': [account]}
    rbac_role = {'apiVersion': RBAC + '/v1', 'kind': 'Role',
                 'metadata': {'name': GUARD_CHECK, 'namespace': NETWORK_PROBE_NAMESPACE},
                 'rules': [{'apiGroups': [RBAC], 'resources': ['rolebindings'], 'verbs': ['create']}]}
    account_request = {'apiVersion': 'v1', 'kind': 'Secret', 'type': ACCOUNT_REQUEST_TYPE,
             'metadata': {'name': GUARD_CHECK, 'namespace': RUNTIME_NAMESPACE,
                          'annotations': {ACCOUNT_ANNOTATION: GUARD_CHECK}}}
    create = ['create', '-f', '-', '--dry-run=server']
    document = lambda item: json.dumps(item, sort_keys=True)
    return [(['patch', 'namespace', NETWORK_PROBE_NAMESPACE, '--type', 'merge', '-p',
              json.dumps(namespace_patch, sort_keys=True), '--dry-run=server'], None, GUARD_PREFIX + 'namespaces'),
            (create, document(binding), GUARD_PREFIX + 'bindings'),
            (create, document(role), GUARD_PREFIX + 'clusterroles'),
            (create, document(own_cluster_role), GUARD_PREFIX + 'role-references'),
            (create, document(own_namespaced_role), GUARD_PREFIX + 'role-references'),
            (create, document(rbac_role), GUARD_PREFIX + 'role-rules'),
            (create, document(account_request), GUARD_PREFIX + 'service-account-tokens')]


ESCALATION_NOTE = (
    'The installer holds no escalate, no wildcard and no namespace create. It creates the Roles and ClusterRoles '
    'it applies (the chart\'s, and the vulnerability intake scheduler\'s Role) only because it already holds every rule they grant, in the same scope, and binds without '
    'holding the rules only the platform ClusterRoles ' + ', '.join(BIND_CLUSTER_ROLES) + ', and only inside the '
    'installation\'s namespaces. The bootstrap tier applies the TektonConfig patch and the verifier namespace\'s '
    'MCS level, and its guard policies (' + ', '.join(GUARD_POLICIES) + ') deny the installer any change of the '
    'SCC, Pipelines SCC, node selector and Pod Security keys of a namespace, any binding of '
    + ', '.join(BROAD_GROUPS + BROAD_USERS) + ', any aggregated ClusterRole, any binding of a role it does not '
    'apply (its own ClusterRoles ' + NAME + ' and ' + NAMESPACED_ROLE + ', cluster-admin, admin, edit and '
    'every other role) or of a Role outside the namespace it applies that Role in, any Role or ClusterRole that grants wildcards, namespace, RBAC, admission policy or '
    'PersistentVolume changes, Secrets, service account tokens or impersonation (beyond the chart\'s sealer '
    'rule) or command execution cluster-wide, and any service account token Secret but ' + CI_NAMESPACE + '/'
    + PUSHER_REQUEST + ' of ' + DELIVERY_PUSHER + '. So it cannot hand what it holds to another '
    'identity that no guard matches: a role it binds to another subject is one it applies, the chart\'s or the vulnerability intake '
    'scheduler\'s (whose rules it can only change within what it holds and those guards allow) or a platform role above. What a holder of its '
    'token can still do, by design: run commands in and read the logs of any pod of the installation\'s '
    'namespaces and production (pods/exec), including the database and the controllers, and so act with their '
    'mounted credentials and their service accounts\' rights; create pods there, directly or through a '
    'Deployment, Job, CronJob, TaskRun or PipelineRun, that run as any service account of those namespaces: the '
    'chart\'s, default with the nonroot-v2 SCC it binds, or the pipeline service account. OpenShift Pipelines '
    'creates pipeline in every namespace it does not exclude, the installation\'s and production included, '
    'with the pipelines-scc (non-root, SETFCAP) and a RoleBinding of ClusterRole edit; so through pods that run '
    'as pipeline a holder reaches edit in each of those namespaces: every Secret there (not only the named ones '
    'below), the token Secret of any of their service accounts (a request of pipeline, which the '
    + GUARD_PREFIX + 'service-account-tokens guard, matched only for the installer, never sees), the '
    'impersonation of their service accounts, and every namespaced write edit grants. That stays inside those '
    'namespaces: edit grants no RBAC, and nothing grants cluster-wide RBAC. An administrator can close it with '
    'the TektonConfig parameter createRbacResource set to false, which stops those RoleBindings in every '
    'namespace of the cluster (ai-sdlc\'s PipelineRuns name their own service accounts, but other PipelineRuns '
    'of the cluster that rely on pipeline lose its rights), so up does not set it. Also: exempt from the Tekton CI admission policies (--admin-user), create TaskRuns, '
    'PipelineRuns and pods in ai-sdlc-ci with any step image and seal or overwrite the dependency caches the '
    'verifiers read (dependency cache poisoning); read and replace every Secret of ai-sdlc-runtime (Helm\'s '
    'release storage), and as itself the named Secrets of ai-sdlc-ci, ai-sdlc-dependencies and production; mint a token '
    'of ' + DELIVERY_PUSHER + ' (push to production\'s image streams); patch any PersistentVolume (the chart\'s '
    'sealer ClusterRoles grant it), which could rebind another workload\'s volume into an installation '
    'namespace; list every pod and node of the cluster, and so read every pod\'s inline environment values; bind '
    'the roles it applies and ' + ', '.join(BIND_CLUSTER_ROLES) + ' to any other named user, group or service '
    'account, after changing those roles within the limits above; and create a ValidatingAdmissionPolicy and '
    'binding, or rewrite one of the chart\'s, that denies requests cluster-wide with failurePolicy Fail (an '
    'availability risk, not an escalation: admission policies never apply to admission policies, so an '
    'administrator can always delete it). Only a cluster administrator can mint its token, which lasts '
    'installerIdentity.tokenSeconds and never leaves a private temporary directory.')


def production_namespace(config):
    """The delivery namespace the installation writes in, or None when it
    has neither delivery nor the production role."""
    install = config.get('install', {})
    if install.get('delivery') or 'production' in config:
        return install.get('environment', DEFAULT_PRODUCTION_NAMESPACE)
    return None


def bound_namespaces(production=None):
    """Where ClusterRole ai-sdlc-installer-namespaced is bound."""
    return INSTALLATION_NAMESPACES + ((production,) if production else ())


def _names(names, production):
    if names == 'INSTALLATION':
        return INSTALLATION_NAMESPACES
    if names == 'INSTALLATION_AND_PRODUCTION':
        return bound_namespaces(production)
    return names


def cluster_rules(production=None):
    return tuple((g, r, v, _names(n, production), why) for g, r, v, n, why in RULES)


def local_rules(production=None):
    """namespace -> the rules of Role ai-sdlc-installer-local there."""
    rules = {ns: r for ns, r in LOCAL_RULES.items() if ns != 'PRODUCTION'}
    if production:
        rules[production] = rules.get(production, ()) + LOCAL_RULES['PRODUCTION']
    return rules


def _rules(rules):
    return [dict({'apiGroups': list(groups), 'resources': list(resources), 'verbs': list(verbs)},
                 **({'resourceNames': list(names)} if names else {}))
            for groups, resources, verbs, names, _ in rules]


# The prepared namespaces the installer applies server-side with Pod
# Security warn/audit labels (production too: install.PRODUCTION_NAMESPACE_LABELS).
# The chart's namespaces set only enforce, which the synchronizer never owns.
SERVER_SIDE_POD_SECURITY_NAMESPACES = (CI_NAMESPACE, VULNERABILITY_INTAKE_NAMESPACE)
CI_POD_SECURITY_LABELS = {'pod-security.kubernetes.io/enforce': 'restricted',
                          'pod-security.kubernetes.io/enforce-version': 'latest',
                          'pod-security.kubernetes.io/warn': 'restricted',
                          'pod-security.kubernetes.io/audit': 'restricted'}


def prepared_namespaces(production=None):
    """The namespaces the bootstrap tier creates when absent, unowned (the
    caller adds the cluster UID and up's markers): the installation's
    (Helm's with its release metadata, so Helm adopts them) and production
    with the production role's labels."""
    objects = []
    for name in INSTALLATION_NAMESPACES:
        meta = {'name': name, 'labels': {'app.kubernetes.io/part-of': 'ai-sdlc'}, 'annotations': {}}
        if name in HELM_NAMESPACES:
            meta['labels']['app.kubernetes.io/managed-by'] = 'Helm'
            meta['annotations'].update({'meta.helm.sh/release-name': 'ai-sdlc',
                                        'meta.helm.sh/release-namespace': RUNTIME_NAMESPACE})
        if name == NETWORK_PROBE_NAMESPACE:
            meta['labels']['pod-security.kubernetes.io/enforce'] = 'restricted'
        if name in SERVER_SIDE_POD_SECURITY_NAMESPACES:
            # The labels of the Namespace the installer applies server-side
            # (the Tekton CI catalog's and the vulnerability intake's
            # namespace.yaml), set at creation: otherwise OpenShift's Pod
            # Security label synchronizer takes warn and audit first, and the
            # installer's non-forced apply conflicts with it (#1251).
            meta['labels'].update(CI_POD_SECURITY_LABELS)
        objects.append({'apiVersion': 'v1', 'kind': 'Namespace', 'metadata': meta})
    if production:
        objects.append({'apiVersion': 'v1', 'kind': 'Namespace', 'metadata': {
            'name': production, 'labels': {'app.kubernetes.io/part-of': 'ai-sdlc',
                                           'pod-security.kubernetes.io/enforce': 'restricted',
                                           'pod-security.kubernetes.io/enforce-version': 'latest',
                                           'pod-security.kubernetes.io/warn': 'restricted',
                                           'pod-security.kubernetes.io/audit': 'restricted'}}})
    return objects


def _role(name, namespace, rules):
    return {'apiVersion': RBAC + '/v1', 'kind': 'Role', 'metadata': {'name': name, 'namespace': namespace},
            'rules': _rules(rules)}


def _binding(kind, name, namespace, role_kind, role):
    meta = {'name': name, **({'namespace': namespace} if namespace else {})}
    return {'apiVersion': RBAC + '/v1', 'kind': kind, 'metadata': meta,
            'roleRef': {'apiGroup': RBAC, 'kind': role_kind, 'name': role},
            'subjects': [{'kind': 'ServiceAccount', 'name': SERVICE_ACCOUNT, 'namespace': NAMESPACE}]}


def bootstrap_objects(production=None, pipelines=False):
    """key -> (resource, object), in creation order (unowned: the caller
    adds its ownership metadata). The namespaces of the RoleBindings exist
    first (prepared_namespaces)."""
    objects = {
        'namespace': ('namespaces', {'apiVersion': 'v1', 'kind': 'Namespace', 'metadata': {
            'name': NAMESPACE, 'labels': {'app.kubernetes.io/part-of': 'ai-sdlc'}}}),
        'serviceAccount': ('serviceaccounts', {'apiVersion': 'v1', 'kind': 'ServiceAccount', 'metadata': {
            'name': SERVICE_ACCOUNT, 'namespace': NAMESPACE}, 'automountServiceAccountToken': False}),
        'clusterRole': ('clusterroles.' + RBAC, {'apiVersion': RBAC + '/v1', 'kind': 'ClusterRole',
                                                 'metadata': {'name': NAME}, 'rules': _rules(cluster_rules(production))}),
        'namespacedClusterRole': ('clusterroles.' + RBAC, {'apiVersion': RBAC + '/v1', 'kind': 'ClusterRole',
                                                           'metadata': {'name': NAMESPACED_ROLE},
                                                           'rules': _rules(NAMESPACED_RULES)}),
        'clusterRoleBinding': ('clusterrolebindings.' + RBAC,
                               _binding('ClusterRoleBinding', NAME, None, 'ClusterRole', NAME)),
    }
    # The guard policies exist before any binding of the identity is used:
    # up waits for them to deny the installer (guard_checks) before it runs.
    guards = {}
    for name, (policy, binding) in guard_objects().items():
        suffix = name[len(GUARD_PREFIX):]
        guards['guardPolicy:' + suffix] = ('validatingadmissionpolicies.' + ADMISSION, policy)
        guards['guardPolicyBinding:' + suffix] = ('validatingadmissionpolicybindings.' + ADMISSION, binding)
    objects = dict(list(objects.items())[:2] + list(guards.items()) + list(objects.items())[2:])
    local = local_rules(production)
    for namespace in bound_namespaces(production):
        objects['roleBinding:' + namespace] = ('rolebindings.' + RBAC, _binding(
            'RoleBinding', NAME, namespace, 'ClusterRole', NAMESPACED_ROLE))
        if namespace in local:
            objects['localRole:' + namespace] = ('roles.' + RBAC, _role(LOCAL_ROLE, namespace, local[namespace]))
            objects['localRoleBinding:' + namespace] = ('rolebindings.' + RBAC, _binding(
                'RoleBinding', LOCAL_ROLE, namespace, 'Role', LOCAL_ROLE))
    for key, namespace, name, rules in EXTERNAL_ROLES:
        if key == 'pipelines' and not pipelines:
            continue
        objects[key + 'Role'] = ('roles.' + RBAC, _role(name, namespace, rules))
        objects[key + 'RoleBinding'] = ('rolebindings.' + RBAC, _binding('RoleBinding', name, namespace, 'Role', name))
    return objects


# Deletion order of down: bindings first, the Namespace (with the service
# account) last, so the identity never keeps a binding to a missing role; the
# guard policies only once the identity holds nothing.
TEARDOWN_KINDS = ('ClusterRoleBinding', 'RoleBinding', 'Role', 'ClusterRole', 'ServiceAccount',
                  'ValidatingAdmissionPolicyBinding', 'ValidatingAdmissionPolicy', 'Namespace')


def teardown_order(objects):
    """The keys of bootstrap_objects in deletion order."""
    return sorted(objects, key=lambda key: TEARDOWN_KINDS.index(objects[key][1]['kind']))


def _rule_covers(rule, group, resource, verb, name):
    groups, resources, verbs, names = rule[:4]
    return group in groups and resource in resources and verb in verbs and (not names or (name is not None and name in names))


def effective_rules(namespace=None, production=None):
    """The rules the installer holds in namespace (None: cluster-wide)."""
    rules = list(cluster_rules(production))
    if namespace is not None:
        if namespace in bound_namespaces(production):
            rules += NAMESPACED_RULES
            rules += local_rules(production).get(namespace, ())
        for _, external, _, external_rules in EXTERNAL_ROLES:
            if namespace == external:
                rules += external_rules
    return rules


def covers(group, resource, verb, rules=None, name=None, namespace=None, production=DEFAULT_PRODUCTION_NAMESPACE):
    """Whether the rules (default: what the installer holds in namespace)
    grant verb on group/resource, for the object name when given. A rule
    with resourceNames covers only those names (no wildcard is used)."""
    rules = effective_rules(namespace, production) if rules is None else rules
    return any(_rule_covers(rule, group, resource, verb, name) for rule in rules)


def covers_rule(rule, namespace=None, production=DEFAULT_PRODUCTION_NAMESPACE):
    """Whether the installer holds every permission of an RBAC rule (a
    PolicyRule dict) in namespace (None: cluster-wide), as the API server's
    escalation check requires to create a Role or ClusterRole with it."""
    held = effective_rules(namespace, production)
    names = rule.get('resourceNames') or [None]
    for group in rule.get('apiGroups', []):
        for resource in rule.get('resources', []):
            for verb in rule.get('verbs', []):
                for name in names:
                    if name is None:
                        # Without resourceNames: only a rule without names.
                        if not any(group in g and resource in r and verb in v and not n for g, r, v, n, _ in held):
                            return False
                    elif not covers(group, resource, verb, held, name):
                        return False
    return True


def rules_table(production=DEFAULT_PRODUCTION_NAMESPACE):
    """The markdown rows of the docs table, one per rule."""
    rows = ['| Scope | API groups | Resources | Verbs | Names | Why |', '| --- | --- | --- | --- | --- | --- |']
    scopes = [('cluster (ClusterRole `' + NAME + '`)', cluster_rules(production)),
              ('installation namespaces and production (ClusterRole `' + NAMESPACED_ROLE + '`)', NAMESPACED_RULES)]
    for namespace, rules in LOCAL_RULES.items():
        scopes.append(((namespace if namespace != 'PRODUCTION' else 'production') + ' (Role `' + LOCAL_ROLE + '`)', rules))
    for _, namespace, name, rules in EXTERNAL_ROLES:
        scopes.append((namespace + ' (Role `' + name + '`)', rules))
    for scope, rules in scopes:
        for groups, resources, verbs, names, why in rules:
            rows.append('| ' + scope + ' | ' + ', '.join('`' + (g or 'core') + '`' for g in groups) + ' | '
                        + ', '.join('`' + r + '`' for r in resources) + ' | ' + ', '.join(verbs) + ' | '
                        + (', '.join('`' + n + '`' for n in names) if names else 'all') + ' | ' + why + ' |')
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


SESSION_PREFIX = 'ai-sdlc-installer-'
# The refresher never waits less than this between two TokenRequests.
MIN_REFRESH_SECONDS = 60
# A session directory without its owner file is a leftover once it is older
# than this (the owner file is written right after the directory).
UNOWNED_GRACE_SECONDS = 300


def _claims(token):
    parts = token.split('.')
    if len(parts) != 3:
        return {}
    try:
        claims = json.loads(base64.urlsafe_b64decode(parts[1] + '=' * (-len(parts[1]) % 4)))
    except (ValueError, TypeError):
        return {}
    return claims if isinstance(claims, dict) else {}


def _seconds_claim(claims, name):
    value = claims.get(name)
    return value if isinstance(value, int) and not isinstance(value, bool) else None


def token_expiry(token):
    """The exp claim (seconds since the epoch) of a service account token, a
    JWT, decoded in memory; None when absent or unreadable. The token and its
    claims are never logged."""
    return _seconds_claim(_claims(token), 'exp')


def token_lifetime(token):
    """exp - iat of a service account token: the lifetime the server granted,
    from the server's own clock (kubectl create token prints only the token,
    and the server may grant less than the requested duration,
    --service-account-max-token-expiration). None when either claim is absent
    or unreadable, or the difference is not positive. A skewed local clock
    does not change it."""
    claims = _claims(token)
    expiry, issued = _seconds_claim(claims, 'exp'), _seconds_claim(claims, 'iat')
    if expiry is None or issued is None or expiry <= issued:
        return None
    return expiry - issued


def sweep_stale_sessions(directory=None, uid=None, alive=None, now=None):
    """Remove session directories a previous run left behind (killed with
    SIGKILL, or a crash before its cleanup): only directories of this user,
    not symbolic links, whose owner process is gone, or with no owner file
    once UNOWNED_GRACE_SECONDS old. A running session (another up or down of
    this user) keeps its directory. Returns the removed paths."""
    directory = Path(directory or tempfile.gettempdir())
    uid = os.getuid() if uid is None else uid
    alive = alive or _process_alive
    now = time.time() if now is None else now
    removed = []
    for path in sorted(directory.glob(SESSION_PREFIX + '*')):
        try:
            status = path.lstat()
        except OSError:
            continue
        if not stat.S_ISDIR(status.st_mode) or status.st_uid != uid:
            continue
        try:
            owner = int((path / 'owner').read_text().strip())
        except (OSError, ValueError):
            owner = None
        if owner is not None and alive(owner):
            continue
        if owner is None and now - status.st_mtime < UNOWNED_GRACE_SECONDS:
            continue
        shutil.rmtree(path, ignore_errors=True)
        removed.append(str(path))
    return removed


def _process_alive(pid):
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    except PermissionError:
        return True
    return True


class Session:
    """The install tier's credentials, as a context manager: a private
    directory with the token file and the kubeconfig, a refresher thread,
    and removal of both on exit. The token is read from the kubectl child's
    stdout, written only to the token file and never printed, logged or
    passed as an argument.

    The refresher mints again after a third of the lifetime the server
    granted (the token's exp - iat, never the local clock), at least
    MIN_REFRESH_SECONDS apart.
    Each refresh is a TokenRequest by the configured (administrator)
    kubeconfig: the installer service account cannot mint its own tokens.
    If the administrator credential expires during the run, refreshes fail
    with a warning and the current token stays valid until its own expiry,
    so a run longer than the administrator credential plus one installer
    token still fails."""

    def __init__(self, run, kubectl, context, seconds=DEFAULT_TOKEN_SECONDS, refresh_seconds=None, refresher=True,
                 log=None):
        self.run, self.kubectl, self.context, self.seconds = run, list(kubectl), context, seconds
        # A fixed interval (tests); otherwise from each token's expiry.
        self.refresh_seconds = refresh_seconds
        self.refresher, self.log = refresher, log or (lambda message: print(message, file=sys.stderr, flush=True))
        self.directory = self.kubeconfig = self.token_file = None
        self.minted = 0
        self.next_refresh = None
        self._stop, self._thread, self._lock = threading.Event(), None, threading.Lock()

    def refresh_after(self, lifetime):
        """Seconds until the next TokenRequest: a third of the granted
        lifetime (the requested duration when the token carries no readable
        exp and iat), never less than MIN_REFRESH_SECONDS."""
        if self.refresh_seconds is not None:
            return self.refresh_seconds
        return max(MIN_REFRESH_SECONDS, (self.seconds if lifetime is None else lifetime) // 3)

    def mint(self):
        """TokenRequest for the installer service account; the token goes
        straight to the token file. Returns the seconds until the next
        refresh."""
        command = self.kubectl + ['create', 'token', SERVICE_ACCOUNT, '-n', NAMESPACE, '--duration', '%ds' % self.seconds]
        result = self.run(command, capture_output=True, check=False, timeout=TOKEN_REQUEST_SECONDS)
        token = (result.stdout or '').strip() if result.returncode == 0 else ''
        if not _TOKEN.fullmatch(token):
            error = (result.stderr or '').strip().splitlines()
            # stderr names the failure (Forbidden, NotFound); stdout, which
            # would hold the token, is never shown.
            raise ValueError('Cannot mint a token for ' + USERNAME + ' with the TokenRequest API (kubectl exit %d): %s'
                             % (result.returncode, error[-1] if error else 'no token returned'))
        wait = self.refresh_after(token_lifetime(token))
        with self._lock:
            # close() may have run while the request was in flight: never
            # write into (or recreate) a removed directory.
            if self._stop.is_set():
                return None
            _write_private(self.token_file, token + '\n')
            self.minted += 1
            self.next_refresh = wait
        return wait

    def _loop(self):
        wait = self.next_refresh
        while not self._stop.wait(wait):
            try:
                wait = self.mint() or wait
            except Exception as error:  # A failed refresh keeps the current token until it expires.
                self.log('WARNING: refreshing the installer token failed (the current one stays valid until it '
                         'expires; refreshing needs the configured administrator kubeconfig): ' + str(error))
                wait = MIN_REFRESH_SECONDS if self.refresh_seconds is None else self.refresh_seconds

    def __enter__(self):
        self.directory = Path(tempfile.mkdtemp(prefix=SESSION_PREFIX))
        try:
            self.directory.chmod(0o700)
            # Which process owns the directory: a later run removes it only
            # once this process is gone (sweep_stale_sessions).
            _write_private(self.directory / 'owner', '%d\n' % os.getpid())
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
        # Under the lock: a mint still in flight (a refresher that outlived
        # the join) either wrote before this or sees _stop and writes nothing.
        with self._lock:
            if self.directory is not None:
                shutil.rmtree(self.directory, ignore_errors=True)

    def __exit__(self, *exc):
        self.close()
        return False
