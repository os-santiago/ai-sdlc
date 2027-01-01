"""One command for the OpenShift beta: ./install.sh openshift up|down|status|bridge-sync|credentials --config FILE.

The beta runs on a disposable OpenShift cluster on the internet (epic #1141,
item O13). One reviewed JSON file (spec/openshift-beta.schema.json, example
examples/openshift-beta.json) describes the whole stack:

- up: (1) the OLM prerequisites: the OpenShift Pipelines Subscription and,
  when selected, OpenShift sandboxed containers with its KataConfig, or the
  evaluation-only crun RuntimeClass, each waited for with a bounded timeout;
  (2) with an internal delivery registry, the integrated registry's
  read-only preflight, and the opt-in disableRedirect patch; with
  production.bootstrap, the runtime base image seeded into the integrated
  registry and the project manifest variant that names it (#1210); with
  console.route, its cookie Secret and Group created when absent, or a
  refusal named console-route-prerequisite-missing in the preflight (#1351,
  openshift_console_route_prerequisites), then the OAuth host resolved from
  inside the cluster and a warning when console.route.oauthCIDRs misses an
  address (#1315, openshift_console_route_dns); (3) the
  existing installer, ./install.sh local --platform openshift, with the flags
  the file derives (storage classes, the console Route and that variant
  included, and, once the production role has exposed it, --production-url
  from the admitted production Route), then the production role with
  production.bootstrap; (4) a summary with the console and production URLs
  routers admitted.
  Idempotent: an existing object is never replaced or
  adopted, so a rerun creates only what is missing. Every invalid file or
  option combination is refused before any change: the file is validated
  locally, then the installer's own offline plan validates the derived flags.
- down: removes what the installer and up created on that cluster, and
  nothing else: the Helm release, the namespaces and cluster-scoped objects
  that carry this cluster's ownership annotation (ai-sdlc.io/cluster-uid),
  and, only with --remove-operators, the OLM objects this configuration's up
  created (labelled ai-sdlc.io/openshift-up, annotated with the cluster UID
  and the configuration's cluster name), never an operator another
  Subscription of the same package still uses. It confirms
  unless --yes, and verifies the live cluster's identity against the
  installer's ownership record first.
- status: read-only, one entry per layer.

With install.tektonCI, up also creates (owned; a foreign Group only with
admins.adoptExisting, then unchanged) the OpenShift
Group the CI admission policies exempt as administrator (admins.group,
default ai-sdlc-admins, #1170), holding the installing identity (kubectl auth
whoami) and admins.users, right before the installer (whether the identity
can be covered is checked before any change); down removes it when up
created it.

Two privilege tiers (installerIdentity, #1205): the configured kubeconfig
and context (a cluster administrator) do the bootstrap above and create the
dedicated installer service account ai-sdlc-system/ai-sdlc-installer with its
least-privilege roles and the installation's namespaces
(tools/openshift_installer_identity.py); the installer, Helm, the
production role and down's removal of the installation then run with a
short-lived TokenRequest token of it, minted per run, refreshed before it
expires and kept in a private temporary kubeconfig removed on exit.
installerIdentity.mode kubeconfig runs everything with the configured
kubeconfig instead.

--plan prints what up or down would do, and as which identity. For up it is
offline: it reads no cluster and runs no tool. Every cluster call goes
through kubectl or helm with the file's kubeconfig and context, or the
installer identity's private kubeconfig; no Secret is ever read (the
console route's cookie Secret is checked by name only and, when absent,
created with a value generated in-process and sent on stdin), and
credential files are passed to the installer by path only.

Unit-tested with a mocked cluster; not yet run against a live cluster
(docs/operations/openshift.md#quick-start-one-command).
"""
import argparse
from contextlib import contextmanager
import copy
import fcntl
import json
import logging
import os
from pathlib import Path
import re
import shlex
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time

import console_route_options
import delivery_registry
import dependency_cache_auto_install
import dependency_cache_warm_install as dependency_cache_warm
import dependency_overlay_install
import dependency_proxy_install
import functools
import github_client
import install
import install_console
import install_options
import install_stranding_preflight
import openshift_bridge_egress as bridge_egress
import openshift_console_route_dns as route_dns
import openshift_console_route_prerequisites as route_prerequisites
import openshift_install
import openshift_installer_identity as installer_identity
import openshift_operator_credential as operator_credential
import openshift_production_manifest
import project_install
import repository_manager_install
import tekton_ci_install

API_VERSION = 'ai-sdlc.io/openshift-beta/v1'
KIND = 'OpenShiftBeta'
SCHEMA = install.ROOT / 'spec/openshift-beta.schema.json'
MAX_BYTES = 16384

OWNER_ANNOTATION = 'ai-sdlc.io/cluster-uid'
CREATED_BY_ANNOTATION = 'ai-sdlc.io/created-by'
CREATED_BY = 'openshift-up'
# The configuration's cluster name, so down --remove-operators of one
# configuration never removes what another configuration's up created.
UP_CLUSTER_ANNOTATION = 'ai-sdlc.io/openshift-up-cluster'
# On the owned Pipelines Subscription: whether TektonConfig config existed
# before up subscribed (down then never deletes it).
TEKTON_CONFIG_PREEXISTED = 'ai-sdlc.io/tektonconfig-preexisted'
UP_LABEL = 'ai-sdlc.io/openshift-up'
UP_LABEL_VALUE = 'owned'

SUBSCRIPTION = 'subscriptions.operators.coreos.com'
CSV = 'clusterserviceversions.operators.coreos.com'
OPERATOR_GROUP = 'operatorgroups.operators.coreos.com'
KATA_CONFIG = 'kataconfigs.kataconfiguration.openshift.io'
OPERATORS_NAMESPACE = 'openshift-operators'
PIPELINES_PACKAGE = 'openshift-pipelines-operator-rh'
OSC_NAMESPACE = tekton_ci_install.SANDBOXED_CONTAINERS_NAMESPACE
OSC_PACKAGE = 'sandboxed-containers-operator'
INSTALL_PLAN = 'installplans.operators.coreos.com'
# The owned Subscriptions' installPlanApproval (#1394): Automatic by default.
# Manual is an opt-in (operators.*.installPlanApproval): OLM then generates
# every InstallPlan of the Subscription's namespace as Manual, also for
# Subscriptions up does not own (manual_approval_scope), and up approves only
# the first InstallPlan of a Subscription it created (initial_install_plan).
INSTALL_PLAN_APPROVALS = ('Manual', 'Automatic')
DEFAULT_INSTALL_PLAN_APPROVAL = 'Automatic'
SUBSCRIPTION_OPTIONS = ('installPlanApproval', 'startingCSV')
TEKTON_ADDON = 'tektonaddons.operator.tekton.dev'
TEKTON_INSTALLER_SET = 'tektoninstallersets.operator.tekton.dev'
# Bounds of the component details a TektonConfig readiness timeout names.
STATUS_MESSAGE_CHARS = 300
STATUS_DETAIL_ITEMS = 4
KATA_RUNTIME_CLASS = 'kata'

RELEASE = 'ai-sdlc'
RELEASE_NAMESPACE = install.NAMESPACE
# Cluster-scoped kinds the installer annotates with the cluster UID.
CLUSTER_SCOPED_KINDS = ('validatingadmissionpolicies.admissionregistration.k8s.io',
                        'validatingadmissionpolicybindings.admissionregistration.k8s.io',
                        'priorityclasses.scheduling.k8s.io', 'clusterroles.rbac.authorization.k8s.io',
                        'clusterrolebindings.rbac.authorization.k8s.io', 'runtimeclasses.node.k8s.io')
POLL_SECONDS = 10
# Every kubectl request is bounded, so each wait stays within its timeout
# (plus at most one request: a read inside a wait stops retrying at its
# deadline).
REQUEST_TIMEOUT = '30s'
# Reads (get, the cluster identity) retry these kubectl errors: a host
# resolver or network blip, or an API server briefly unavailable. Reads have
# no side effects, so retrying them is safe; any other error raises at once,
# so a failed read is never taken for an absence (#1243).
TRANSIENT_READ_ERRORS = install.TRANSIENT_READ_ERRORS
READ_ATTEMPTS = 6
READ_BACKOFF_SECONDS = (2, 5, 10, 20, 30)
# The retries of one read stop once this much time has passed since its first
# attempt, so a read inside a wait cannot overshoot that wait's timeout by
# more than this budget plus one request.
READ_RETRY_SECONDS = 90
HELM_LIST_SECONDS = 60
# An operator's CSV reaches Succeeded before its validating webhook serves:
# the sandboxed containers operator's controller-manager, which serves the
# KataConfig webhook, started about 20 s after its CSV did (#1605). A create
# refused because the webhook could not be called is retried this long.
WEBHOOK_UNAVAILABLE_SECONDS = 300
KATA_WARNING = ('Deleting the KataConfig removes the kata runtime from the worker nodes: the Machine Config Operator '
                'reverts and reboots every node of the selected pools, one at a time.')
BACKUP_WARNING = ('Deleting ai-sdlc-runtime destroys the database backup PersistentVolumeClaim that Helm keeps '
                  '(helm.sh/resource-policy: keep): the installation\'s backups are lost with the namespace.')

# How long a finished KataConfig rollout may leave nodes waiting or failed
# before up stops waiting: the operator's reconcile of a just created or
# patched KataConfig.
KATA_STUCK_SECONDS = 120
DEFAULT_TIMEOUTS = {'operatorSeconds': 900, 'kataSeconds': 3600, 'deleteSeconds': 900}
# The administrator Group (#1170): its name, its members and how long up waits
# for the API server to report the new membership. OpenShift runs one
# kube-apiserver per control-plane node, each with its own cache of the
# OAuth token review (user and groups): one whoami that shows the Group can
# come from a refreshed instance while the installer's next request reaches
# a stale one (#1195), so up waits for ADMIN_GROUP_CONFIRMATIONS consecutive
# reviews that show it, POLL_SECONDS apart. On a fresh 3-node control plane
# the last instance took more than 120 s to see a new Group (q8npx beta,
# #1246), so the wait allows 600 s; it ends as soon as the reviews agree.
GROUP = 'groups.user.openshift.io'
ADMIN_GROUP_SECONDS = 600
# No review has shown the Group after this long: Group objects are not
# consulted (external OIDC), which never converges, so up refuses early.
ADMIN_GROUP_UNSEEN_SECONDS = 180
ADMIN_GROUP_CONFIRMATIONS = 3
MAX_ADMIN_USERS = 32
# An OpenShift user name a Group may list: no ':' or '/' (kube:admin and
# system:admin are covered by system:cluster-admins and system:masters).
_USER = re.compile(r'[A-Za-z0-9](?:[-A-Za-z0-9@._+]{0,251}[A-Za-z0-9])?')
QUICK_START = 'docs/operations/openshift.md#quick-start-one-command'


# --- configuration ----------------------------------------------------------

_NAME = re.compile(r'[a-z0-9]([-a-z0-9]*[a-z0-9])?')
# The part after "PACKAGE." of an OLM ClusterServiceVersion name
# (operators.*.startingCSV), such as v1.24.4.
_CSV_VERSION = r'[a-z0-9]([-a-z0-9.+]*[a-z0-9])?'
_RUNTIME_CLASS = re.compile(r'[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*')
_REPOSITORY = re.compile(r'[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+')
_LOGIN = re.compile(r'[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?(?:\[bot\])?')
# The installer's --timeout grammar (tools/install.py): seconds or minutes.
_TIMEOUT = re.compile(r'[1-9][0-9]{0,4}[sm]')
_CIDR = re.compile(r'(?:[0-9]{1,3}\.){3}[0-9]{1,3}/[0-9]{1,2}')

# How a team brings its own model endpoint (the required model step).
BYO_MODEL_GUIDE = 'docs/operations/bring-your-own-model.md'
# The install fields openshift up translates mechanically, by kind, derived
# from the option registry (tools/install_options.py, generic entries).
PATH_FIELDS = tuple(field for field, _ in install_options.generic(install_options.PATH))
BOOLEAN_FLAGS = install_options.generic(install_options.FLAG)
# Boolean fields whose default is not off, from the option registry's
# openshift up entry defaults (install_options.ENTRY_DEFAULTS): field -> the
# install field that turns it on when absent. install.admissionFeedback is on
# whenever install.publication is
# (docs/operations/admission-feedback.md#openshift-beta-and-quickstart-defaults);
# false opts out.
BOOLEAN_DEFAULTS = {field: default.when for field, flag in BOOLEAN_FLAGS
                    for default in [install_options.entry_default(flag, install_options.OPENSHIFT_UP)]
                    if default is not None and default.value is True}
# The one default of the install fields the registry gives a value
# (install_options.value).
ENVIRONMENT = install_options.value('--environment')
GITHUB_AUTH = install_options.value('--github-auth')
# install.dependencyCacheWarm: up warms with dependencyCacheAuto (an openshift
# up entry default), waiting WARM_SECONDS, then WARM_CI_SECONDS for the CI cache.
_WARM = install_options.entry_default('--dependency-cache-warm-seconds', install_options.OPENSHIFT_UP)
WARM_SECONDS, WARM_WHEN = _WARM.value, _WARM.when
WARM_CI_SECONDS = install_options.value('--dependency-cache-warm-ci-seconds')
INTEGER_FLAGS = install_options.generic(install_options.INT)
STRING_FLAGS = install_options.generic(install_options.STR)
LIST_FLAGS = install_options.generic(install_options.LIST)
# The range up checks for each integer field; the installer's plan then
# checks the real rules.
INTEGER_BOUNDS = install_options.integer_bounds()
# The grammar up checks for each generic string and list entry, the
# installer's own, with the longest value it admits ((pattern, longest); the
# list entries: (pattern, most entries, longest entry)).
STRING_PATTERNS = {'dependencyOverlaySize': (dependency_overlay_install.SIZE, dependency_overlay_install.SIZE_LENGTH),
                   'dependencyCacheAutoSize': (dependency_cache_auto_install.SIZE,
                                               dependency_cache_auto_install.SIZE_LENGTH),
                   'repairBudget': (install_options.REPAIR_BUDGET, install_options.REPAIR_BUDGET_LENGTH),
                   'tektonCIPipelinesOperatorUser': (tekton_ci_install.SERVICE_ACCOUNT_USER,
                                                     tekton_ci_install.SERVICE_ACCOUNT_USER_LENGTH)}
MAX_TEKTON_CI_REPOSITORIES = 32
LIST_PATTERNS = {'tektonCIRepositories': (tekton_ci_install.REPOSITORY, MAX_TEKTON_CI_REPOSITORIES,
                                          tekton_ci_install.REPOSITORY_LENGTH)}
# Generic fields that only refine another feature: field -> the boolean
# install field it requires.
REFINES = {'dependencyOverlaySize': 'dependencyOverlay', 'dependencyOverlayWait': 'dependencyOverlay',
           'dependencyCacheAutoSize': 'dependencyCacheAuto', 'dependencyCacheAutoWait': 'dependencyCacheAuto',
           'deliveryApprovalTimeoutHours': 'deliveryApproval', 'deliveryImages': 'delivery',
           'consoleImages': 'flowConsole', 'tektonCIPipelinesOperatorUser': 'tektonCI',
           'tektonCIRepositories': 'tektonCI', 'tektonCICandidatePods': 'tektonCI', 'tektonCIFetchPods': 'tektonCI',
           'repairBudget': 'verificationRepair'}
# install.dependencyProxy: the installer's --dependency-proxy values.
DEPENDENCY_PROXY = tuple(','.join(e) for e in (('maven',), ('npm',), dependency_proxy_install.ECOSYSTEMS))
REPOSITORY_MANAGER_MODES = ('nexus', 'external')
MAX_REPOSITORY_MANAGER_CIDRS = 32
MAX_EXTERNAL_REVIEW_ACTORS = 8
INSTALL_FIELDS = install_options.install_fields()
# Fields `./install.sh plan` never gets: credentials and cluster changes belong to local.
LOCAL_ONLY = install_options.local_only()
# console.route fields -> the installer's --console-route-* flags
# (tools/console_route_options.py); each is checked against the chart schema.
CONSOLE_ROUTE_FIELDS = (('group', '--console-route-group', 'group'),
                        ('proxyImage', '--console-route-proxy-image', 'proxyImage'),
                        ('cookieSecret', '--console-route-cookie-secret', 'cookieSecret'),
                        ('host', '--console-route-host', 'host'))
CONSOLE_ROUTE_LISTS = (('oauthCIDRs', '--console-route-oauth-cidr'), ('apiServerCIDRs', '--console-route-api-cidr'))
CONSOLE_ROUTE_REQUIRED = ('group', 'proxyImage', 'oauthCIDRs')
CONSOLE_ROUTE_OPTIONAL = ('cookieSecret', 'host', 'apiServerCIDRs', 'cookieExpireHours', 'prepare', 'members')
STORAGE_FLAGS = (('storageClass', '--storage-class'), ('sharedStorageClass', '--shared-storage-class'))
PRODUCTION_EXPOSURES = ('nodeport', 'route')
_DNS_SUBDOMAIN = re.compile(r'[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?(\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)+')
# The production role's module name grammar (roles/production/tasks/main.yml).
_MODULE = re.compile(r'[a-z0-9]+([._-][a-z0-9]+)*')
# production.repository, production.catalog and production.modules: another
# repository's modules for the production role (roles/production/defaults:
# ai_sdlc_production_repository, ai_sdlc_production_project and
# ai_sdlc_production_modules). Modules without a database only: the
# installer identity reads the production role's database Secrets by name
# (installer_identity.PRODUCTION_SECRETS), which name the default modules.
PRODUCTION_SOURCE_FIELDS = ('repository', 'catalog', 'modules')
PRODUCTION_MODULE_REQUIRED = ('name', 'port', 'smoke')
PRODUCTION_MODULE_OPTIONAL = ('path', 'page', 'nodePort')
_PRODUCTION_REPOSITORY = re.compile(r'[A-Za-z0-9][A-Za-z0-9_.-]{0,99}/[A-Za-z0-9_.-]{1,100}')
# production.modules[].name (at most 63 characters): an RFC 1035 label, as it
# names a Service, and a maven-image --image name (tekton_ci_run.IMAGE_NAME),
# so no consecutive hyphens.
_PRODUCTION_MODULE_NAME = re.compile(r'[a-z][a-z0-9]*(-[a-z0-9]+)*')
# The production role's system label: the repository name, lowercased.
_LABEL_VALUE = re.compile(r'[a-z0-9]([-a-z0-9_.]{0,61}[a-z0-9])?')
_PRODUCTION_CATALOG = re.compile(r'runtime/k8s/deploy/tekton-ci/projects/[a-z0-9][a-z0-9._-]{0,99}\.json')
_MODULE_PATH = re.compile(r'[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)*')
_REQUEST_PATH = re.compile(r'/[A-Za-z0-9/_.-]*')


def flag_enabled(spec, key):
    """Whether a BOOLEAN_FLAGS field is on: its value, or its default
    (BOOLEAN_DEFAULTS, else off) when the field is absent."""
    if key in spec:
        return spec[key] is True
    when = BOOLEAN_DEFAULTS.get(key)
    return bool(when and spec.get(when) is True)


def _unique(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError('Duplicate field in the OpenShift beta configuration: ' + key)
        result[key] = value
    return result


def _fields(value, where, required, optional=()):
    if not isinstance(value, dict):
        raise ValueError(where + ' must be an object')
    unknown = sorted(set(value) - set(required) - set(optional))
    if unknown:
        raise ValueError(where + ' has unknown fields: ' + ', '.join(unknown))
    missing = sorted(set(required) - set(value))
    if missing:
        raise ValueError(where + ' requires: ' + ', '.join(missing))


def _string(value, where, pattern=None, maximum=4096):
    if not isinstance(value, str) or not value or len(value) > maximum or '\x00' in value:
        raise ValueError(where + ' must be a non-empty string')
    if pattern is not None and not pattern.fullmatch(value):
        raise ValueError(where + ' is invalid: ' + value)
    return value


def _bool(value, where):
    if type(value) is not bool:
        raise ValueError(where + ' must be true or false')
    return value


def _integer(value, where, low, high):
    if type(value) is not int or not low <= value <= high:
        raise ValueError(where + ' must be an integer from %d to %d' % (low, high))
    return value


_LABEL_KEY = re.compile(r'([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?'
                        r'[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?')
_LABEL_VALUE = re.compile(r'([A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?)?')


def _pool_selector(selector):
    """operators.sandbox.poolSelector: a Kubernetes LabelSelector, the
    KataConfig's spec.kataConfigPoolSelector (the operator rejects an invalid
    operator only in its logs, so up checks it here)."""
    where = 'operators.sandbox.poolSelector'
    _fields(selector, where, (), ('matchLabels', 'matchExpressions'))
    labels, expressions = selector.get('matchLabels', {}), selector.get('matchExpressions', [])
    if not isinstance(labels, dict) or not all(isinstance(k, str) and _LABEL_KEY.fullmatch(k) and len(k) <= 317
                                               and isinstance(v, str) and _LABEL_VALUE.fullmatch(v)
                                               for k, v in labels.items()):
        raise ValueError(where + '.matchLabels must map label keys to label values')
    if not isinstance(expressions, list):
        raise ValueError(where + '.matchExpressions must be a list')
    for expression in expressions:
        _fields(expression, where + '.matchExpressions entry', ('key', 'operator'), ('values',))
        _string(expression['key'], where + '.matchExpressions key', _LABEL_KEY, 317)
        operator, values = expression['operator'], expression.get('values', [])
        # values, when present, is a list of label values (as the schema
        # says), whatever the operator: false or a string never passes.
        if not isinstance(values, list) or not all(isinstance(v, str) and _LABEL_VALUE.fullmatch(v) for v in values):
            raise ValueError(where + '.matchExpressions values must be a list of label values')
        if operator in ('In', 'NotIn'):
            if not values:
                raise ValueError(where + ': operator ' + operator + ' needs a non-empty values list of label values')
        elif operator in ('Exists', 'DoesNotExist'):
            if values:
                raise ValueError(where + ': operator ' + operator + ' takes no values')
        else:
            raise ValueError(where + ': operator must be In, NotIn, Exists or DoesNotExist')
    if not labels and not expressions:
        raise ValueError(where + ' must select with matchLabels or matchExpressions (without one the operator selects '
                         'every worker, schedulable control-plane nodes included)')


def _subscription_options(spec, where, package):
    """operators.*.installPlanApproval (Manual or Automatic) and
    operators.*.startingCSV (a CSV of the subscribed package)."""
    if 'installPlanApproval' in spec and spec['installPlanApproval'] not in INSTALL_PLAN_APPROVALS:
        raise ValueError(where + '.installPlanApproval must be Manual or Automatic')
    if 'startingCSV' in spec:
        _string(spec['startingCSV'], where + '.startingCSV', maximum=253)
        if not re.fullmatch(re.escape(package) + r'\.' + _CSV_VERSION, spec['startingCSV']):
            raise ValueError(where + '.startingCSV must name a ClusterServiceVersion of ' + package + ' (' + package
                             + '.vX.Y.Z)')


def validate(config):
    """Every structural and cross-field rule, before anything runs. The
    installer's offline plan then checks the derived flags (up only)."""
    _fields(config, 'The configuration', ('apiVersion', 'kind', 'cluster', 'kubeconfig', 'context', 'install'),
            ('operators', 'configureImageRegistry', 'timeouts', 'console', 'production', 'storage', 'admins',
             'installerIdentity', 'modelBridge', 'operatorCredential'))
    if config['apiVersion'] != API_VERSION or config['kind'] != KIND:
        raise ValueError('Unsupported configuration: apiVersion must be ' + API_VERSION + ' and kind ' + KIND)
    _string(config['cluster'], 'cluster', install.CLUSTER_NAME)
    _string(config['kubeconfig'], 'kubeconfig')
    _string(config['context'], 'context', maximum=253)
    operators = config.get('operators', {})
    _fields(operators, 'operators', (), ('pipelines', 'sandbox'))
    pipelines = operators.get('pipelines', {})
    _fields(pipelines, 'operators.pipelines', (), ('install', 'channel', 'source') + SUBSCRIPTION_OPTIONS)
    _bool(pipelines.get('install', True), 'operators.pipelines.install')
    for key in ('channel', 'source'):
        if key in pipelines:
            _string(pipelines[key], 'operators.pipelines.' + key, _NAME, 63)
    _subscription_options(pipelines, 'operators.pipelines', PIPELINES_PACKAGE)
    sandbox = operators.get('sandbox', {'mode': 'existing'})
    _fields(sandbox, 'operators.sandbox', ('mode',), ('channel', 'source', 'acknowledgeNoKernelSandbox', 'poolSelector')
            + SUBSCRIPTION_OPTIONS)
    if sandbox['mode'] not in ('kata', 'crun', 'existing'):
        raise ValueError('operators.sandbox.mode must be kata, crun or existing')
    _subscription_options(sandbox, 'operators.sandbox', OSC_PACKAGE)
    for key in ('channel', 'source') + SUBSCRIPTION_OPTIONS:
        if key in sandbox:
            if sandbox['mode'] != 'kata':
                raise ValueError('operators.sandbox.' + key + ' applies to mode kata only')
            if key in ('channel', 'source'):
                _string(sandbox[key], 'operators.sandbox.' + key, _NAME, 63)
    if 'poolSelector' in sandbox:
        if sandbox['mode'] != 'kata':
            raise ValueError('operators.sandbox.poolSelector applies to mode kata only')
        _pool_selector(sandbox['poolSelector'])
    if 'acknowledgeNoKernelSandbox' in sandbox:
        _bool(sandbox['acknowledgeNoKernelSandbox'], 'operators.sandbox.acknowledgeNoKernelSandbox')
        if sandbox['mode'] != 'crun':
            raise ValueError('operators.sandbox.acknowledgeNoKernelSandbox applies to mode crun only')
    _bool(config.get('configureImageRegistry', False), 'configureImageRegistry')
    timeouts = config.get('timeouts', {})
    _fields(timeouts, 'timeouts', (), tuple(DEFAULT_TIMEOUTS))
    for key, value in timeouts.items():
        _integer(value, 'timeouts.' + key, 30, 14400)

    spec = config['install']
    _fields(spec, 'install', ('repository', 'profile'), tuple(INSTALL_FIELDS))
    _string(spec['repository'], 'install.repository', _REPOSITORY, 201)
    if any(part in ('.', '..') for part in spec['repository'].split('/')):
        raise ValueError('install.repository is invalid')
    _string(spec.get('environment', ENVIRONMENT), 'install.environment', re.compile(r'[a-z0-9][a-z0-9-]{0,62}'))
    if spec['profile'] not in ('maintenance', 'shadow', 'candidate', 'verification'):
        raise ValueError('install.profile must be maintenance, shadow, candidate or verification')
    if 'images' in spec:
        _string(spec['images'], 'install.images')
    if 'runtimeClass' in spec:
        _string(spec['runtimeClass'], 'install.runtimeClass', _RUNTIME_CLASS, 253)
    if spec.get('githubAuth', GITHUB_AUTH) not in ('none', 'gh-cli'):
        raise ValueError('install.githubAuth must be none or gh-cli')
    for key in PATH_FIELDS:
        if key in spec:
            _string(spec[key], 'install.' + key)
    for key, _ in BOOLEAN_FLAGS:
        if key in spec:
            _bool(spec[key], 'install.' + key)
    _bool(spec.get('configureOpenShiftPipelines', False), 'install.configureOpenShiftPipelines')
    for key, _ in INTEGER_FLAGS:
        if key in spec:
            _integer(spec[key], 'install.' + key, *INTEGER_BOUNDS[key])
    for key, _ in STRING_FLAGS:
        if key in spec:
            _string(spec[key], 'install.' + key, *STRING_PATTERNS[key])
    for key, _ in LIST_FLAGS:
        if key in spec:
            pattern, most, longest = LIST_PATTERNS[key]
            _string_list(spec[key], 'install.' + key, pattern, 1, most, longest)
    for key, feature in REFINES.items():
        if key in spec and spec.get(feature) is not True:
            raise ValueError('install.' + key + ' requires install.' + feature)
    selector = spec.get('tektonCINodeSelector', {})
    if not isinstance(selector, dict) or not all(isinstance(k, str) and isinstance(v, str) and k and '=' not in k
                                                 for k, v in selector.items()):
        raise ValueError('install.tektonCINodeSelector must map label keys to string values')
    if 'productionUrl' in spec:
        _string(spec['productionUrl'], 'install.productionUrl', re.compile(r'https?://\S+'), 2048)
    if 'timeout' in spec:
        _string(spec['timeout'], 'install.timeout', _TIMEOUT)
    registry = spec.get('deliveryRegistry')
    if 'deliveryRegistry' in spec:
        _fields(registry, 'install.deliveryRegistry', ('mode',), ('host', 'pushSecret', 'egressCIDRs', 'insecure'))
        if registry['mode'] not in delivery_registry.MODES:
            raise ValueError('install.deliveryRegistry.mode must be one of ' + ', '.join(delivery_registry.MODES))
        external = ('host', 'pushSecret', 'egressCIDRs')
        if registry['mode'] == 'external':
            _fields(registry, 'install.deliveryRegistry (external)', ('mode',) + external, ('insecure',))
            _string(registry['host'], 'install.deliveryRegistry.host', maximum=255)
            _string(registry['pushSecret'], 'install.deliveryRegistry.pushSecret', _NAME, 253)
            if not isinstance(registry['egressCIDRs'], list) or not registry['egressCIDRs']:
                raise ValueError('install.deliveryRegistry.egressCIDRs must list at least one IPv4 network')
            for cidr in registry['egressCIDRs']:
                _string(cidr, 'install.deliveryRegistry.egressCIDRs entry', _CIDR, 18)
            _bool(registry.get('insecure', False), 'install.deliveryRegistry.insecure')
        elif set(registry) != {'mode'}:
            raise ValueError('install.deliveryRegistry.' + sorted(set(registry) - {'mode'})[0]
                             + ' applies to mode external only')
    intake = spec.get('vulnerabilityIntake')
    if 'vulnerabilityIntake' in spec:
        _fields(intake, 'install.vulnerabilityIntake', ('login',), ('policy',))
        _string(intake['login'], 'install.vulnerabilityIntake.login', _LOGIN, 50)
        if 'policy' in intake:
            # A path to an ai-sdlc.vulnerability-intake-policy/v1 file, relative to this file; the
            # installer validates its content offline before any change (installer_policy).
            _string(intake['policy'], 'install.vulnerabilityIntake.policy')

    # Cross-field rules that would otherwise surface only after the
    # operators are installed.
    runtime_class = spec.get('runtimeClass', tekton_ci_install.DEFAULT_RUNTIME_CLASS)
    if sandbox['mode'] == 'kata' and runtime_class != KATA_RUNTIME_CLASS:
        raise ValueError('operators.sandbox.mode kata creates RuntimeClass kata: set install.runtimeClass to kata')
    if sandbox['mode'] == 'crun':
        if runtime_class == KATA_RUNTIME_CLASS:
            raise ValueError('operators.sandbox.mode crun cannot name its RuntimeClass kata; choose another install.runtimeClass')
        if sandbox.get('acknowledgeNoKernelSandbox') is not True:
            raise ValueError('operators.sandbox.mode crun gives no kernel sandbox (candidate code shares the node kernel); '
                             'set operators.sandbox.acknowledgeNoKernelSandbox to true on a disposable cluster only')
    tekton = spec.get('tektonCI') is True
    for key in ('configureOpenShiftPipelines', 'tektonCINodeSelector', 'vulnerabilityIntake'):
        if spec.get(key) and not tekton:
            raise ValueError('install.' + key + ' requires install.tektonCI')
    if spec.get('publication') and not spec.get('independentReview'):
        raise ValueError('install.publication requires install.independentReview')
    if spec.get('merge') and not spec.get('publication'):
        raise ValueError('install.merge requires install.publication')
    if spec.get('admissionFeedback') and not spec.get('publication'):
        raise ValueError('install.admissionFeedback requires install.publication (it comments with the publication '
                         'credential); remove it or set it to false')
    if spec.get('merge') and spec.get('githubAuth', GITHUB_AUTH) != 'gh-cli':
        raise ValueError('install.merge requires install.githubAuth gh-cli')
    if spec.get('delivery') and not (spec.get('projectManifest') and spec.get('merge') and tekton):
        raise ValueError('install.delivery requires install.projectManifest, install.merge and install.tektonCI')
    if (registry is not None or spec.get('deliveryApproval')) and not spec.get('delivery'):
        raise ValueError('install.deliveryRegistry and install.deliveryApproval require install.delivery')
    if spec.get('modelCredentialFile') and not spec.get('modelUpstream'):
        raise ValueError('install.modelCredentialFile requires install.modelUpstream')
    if spec.get('modelUpstreamCaFile') and not spec.get('modelUpstream'):
        raise ValueError('install.modelUpstreamCaFile requires install.modelUpstream')
    if spec.get('productionUrl') and not spec.get('flowConsole'):
        raise ValueError('install.productionUrl requires install.flowConsole')
    if config.get('configureImageRegistry') and (registry or {}).get('mode') != 'internal':
        raise ValueError('configureImageRegistry applies to install.deliveryRegistry mode internal only')
    validate_dependencies_and_repairs(spec, tekton)
    validate_admins(config)
    validate_installer_identity(config)
    operator_credential.validate(config, _integer, _string, _bool, _fields)
    validate_console(config)
    validate_production(config)
    validate_storage(config)
    bridge_egress.validate(config)
    return config


def validate_admins(config):
    """admins: the administrator Group up creates for the Tekton CI admission
    policies (group, default ai-sdlc-admins) and its extra members (users)."""
    if 'admins' not in config:
        return
    admins = config['admins']
    _fields(admins, 'admins', (), ('group', 'users', 'adoptExisting'))
    _bool(admins.get('adoptExisting', False), 'admins.adoptExisting')
    if config['install'].get('tektonCI') is not True:
        raise ValueError('admins requires install.tektonCI (the Group is the CI admission policies\' administrator exemption)')
    if 'group' in admins:
        try:
            tekton_ci_install.extra_admin_groups([admins['group']])
        except ValueError as error:
            raise ValueError('admins.group: ' + str(error)) from None
    if 'users' in admins:
        _string_list(admins['users'], 'admins.users', _USER, 0, MAX_ADMIN_USERS, 253)
        if len(set(admins['users'])) != len(admins['users']):
            raise ValueError('admins.users must not repeat a user')


def validate_installer_identity(config):
    """installerIdentity (#1205): which identity installs. serviceaccount
    (default): the bootstrap tier, with the configured kubeconfig, creates
    the dedicated installer service account; the installer, Helm and the
    production role then run with a short-lived token of it. kubeconfig:
    everything runs with the configured kubeconfig, as before."""
    if 'installerIdentity' not in config:
        return
    identity = config['installerIdentity']
    _fields(identity, 'installerIdentity', (), ('mode', 'tokenSeconds'))
    if identity.get('mode', installer_identity.DEFAULT_MODE) not in installer_identity.MODES:
        raise ValueError('installerIdentity.mode must be ' + ' or '.join(installer_identity.MODES))
    if 'tokenSeconds' in identity:
        _integer(identity['tokenSeconds'], 'installerIdentity.tokenSeconds', installer_identity.MIN_TOKEN_SECONDS,
                 installer_identity.MAX_TOKEN_SECONDS)
        if identity.get('mode', installer_identity.DEFAULT_MODE) != 'serviceaccount':
            raise ValueError('installerIdentity.tokenSeconds applies to mode serviceaccount only')


def installer_mode(config):
    return config.get('installerIdentity', {}).get('mode', installer_identity.DEFAULT_MODE)


def service_account_mode(config):
    return installer_mode(config) == 'serviceaccount'


def token_seconds(config):
    return config.get('installerIdentity', {}).get('tokenSeconds', installer_identity.DEFAULT_TOKEN_SECONDS)


def admin_group(config):
    """The administrator Group name, or None without install.tektonCI."""
    if not config['install'].get('tektonCI'):
        return None
    return config.get('admins', {}).get('group', tekton_ci_install.UP_ADMIN_GROUP)


def admin_group_object(config, users, cluster_uid='CLUSTER_UID'):
    return _owned({'apiVersion': 'user.openshift.io/v1', 'kind': 'Group', 'metadata': {'name': admin_group(config)},
                   'users': list(users)}, cluster_uid, config['cluster'])


def _string_list(value, where, pattern, low, high, maximum):
    if not isinstance(value, list) or not low <= len(value) <= high:
        raise ValueError(where + ' must list %d to %d entries' % (low, high))
    for item in value:
        _string(item, where + ' entry', pattern, maximum)
    if len(set(value)) != len(value):
        raise ValueError(where + ' must not repeat an entry')
    return value


def validate_dependencies_and_repairs(spec, tekton):
    """install.repositoryManager, dependencyProxy, dependencyOverlay,
    dependencyCacheAuto, externalReviewRepair, generationTool*,
    verificationDependencyMaintenance (#1164): the installer's own rules,
    checked before any operator is installed. The installer's offline plan
    then checks what needs the project manifest's content."""
    manager = spec.get('repositoryManager')
    if 'repositoryManager' in spec:
        validate_repository_manager(manager)
    if 'dependencyProxy' in spec and spec['dependencyProxy'] not in DEPENDENCY_PROXY:
        raise ValueError('install.dependencyProxy must be one of ' + ', '.join(DEPENDENCY_PROXY))
    review = spec.get('externalReviewRepair')
    if 'externalReviewRepair' in spec:
        _fields(review, 'install.externalReviewRepair', ('actors',), ('resolveNotApplicable',))
        _string_list(review['actors'], 'install.externalReviewRepair.actors', install.EXTERNAL_REVIEW_LOGIN, 1,
                     MAX_EXTERNAL_REVIEW_ACTORS, 50)
        _bool(review.get('resolveNotApplicable', False), 'install.externalReviewRepair.resolveNotApplicable')
        if not (spec.get('publication') and spec.get('merge') and spec.get('independentReview')):
            raise ValueError('install.externalReviewRepair requires install.publication, install.merge and '
                             'install.independentReview')
    if spec.get('ciFailureRepair') and not (spec.get('publication') and spec.get('merge') and spec.get('independentReview')):
        raise ValueError('install.ciFailureRepair requires install.publication, install.merge and install.independentReview')
    verification = spec['profile'] == 'verification'
    for key in ('dependencyOverlay', 'dependencyCacheAuto'):
        if spec.get(key) and not (verification and tekton and spec.get('projectManifest') and manager):
            raise ValueError('install.' + key + ' requires install.profile verification, install.tektonCI, '
                             'install.projectManifest and install.repositoryManager')
    external = manager is not None and manager['mode'] == 'external'
    if spec.get('dependencyOverlay') and external and 'credentialFile' in manager:
        raise ValueError('install.dependencyOverlay reads the repository manager anonymously: '
                         'install.repositoryManager.credentialFile is not supported with it yet')
    if spec.get('dependencyCacheAuto') and external and not manager.get('egressCIDRs'):
        raise ValueError('install.dependencyCacheAuto fills only through a repository manager whose egress is pinned: '
                         'with mode external it requires install.repositoryManager.egressCIDRs')
    if 'dependencyCacheWarm' in spec:
        warm = spec['dependencyCacheWarm']
        _fields(warm, 'install.dependencyCacheWarm', (), ('enabled', 'seconds', 'required', 'ciSeconds'))
        _bool(warm.get('enabled', True), 'install.dependencyCacheWarm.enabled')
        _bool(warm.get('required', False), 'install.dependencyCacheWarm.required')
        if 'seconds' in warm:
            _integer(warm['seconds'], 'install.dependencyCacheWarm.seconds', dependency_cache_warm.MIN_SECONDS,
                     dependency_cache_warm.MAX_SECONDS)
        if 'ciSeconds' in warm:
            _integer(warm['ciSeconds'], 'install.dependencyCacheWarm.ciSeconds', dependency_cache_warm.MIN_CI_SECONDS,
                     dependency_cache_warm.MAX_CI_SECONDS)
        if not spec.get('dependencyCacheAuto'):
            raise ValueError('install.dependencyCacheWarm requires install.dependencyCacheAuto (the warm fill is the run '
                             'the verifier would request)')
        if warm.get('enabled', True) is False and set(warm) != {'enabled'}:
            raise ValueError('install.dependencyCacheWarm.seconds, required and ciSeconds apply only when it is enabled')
    # The installer's rules for the review and verification repairs.
    for key in ('reviewRepair', 'reviewVerdictReask'):
        if spec.get(key) and not spec.get('independentReview'):
            raise ValueError('install.' + key + ' requires install.independentReview')
    if spec.get('verificationRepair') and not (verification and spec.get('reviewRepair')):
        raise ValueError('install.verificationRepair requires install.profile verification and install.reviewRepair')
    if spec.get('verificationDependencyMaintenance') and not (verification and spec.get('independentReview')):
        raise ValueError('install.verificationDependencyMaintenance requires install.profile verification and '
                         'install.independentReview')
    if 'generationToolCalls' in spec and not (tekton and spec.get('projectManifest')):
        raise ValueError('install.generationToolCalls requires install.tektonCI and install.projectManifest')
    if 'generationToolSeconds' in spec and 'generationToolCalls' not in spec:
        raise ValueError('install.generationToolSeconds requires install.generationToolCalls')
    if 'generationToolCalls' in spec and 'tektonCIRepositories' in spec and \
            spec['repository'].lower() not in [r.lower() for r in spec['tektonCIRepositories']]:
        raise ValueError('install.generationToolCalls builds with the repository\'s Tekton CI Maven cache: include '
                         'install.repository in install.tektonCIRepositories')


def validate_repository_manager(manager):
    """install.repositoryManager: the in-cluster Nexus (mode nexus, with
    acceptTerms) or an existing Nexus or Artifactory Maven group (mode
    external, with url and an optional credentialFile), the installer's
    --repository-manager nexus or --repository-manager-url."""
    where = 'install.repositoryManager'
    if not isinstance(manager, dict) or manager.get('mode') not in REPOSITORY_MANAGER_MODES:
        raise ValueError(where + '.mode must be nexus or external')
    if manager['mode'] == 'nexus':
        _fields(manager, where + ' (nexus)', ('mode', 'acceptTerms'), ('egressCIDRs',))
        if manager['acceptTerms'] is not True:
            raise ValueError('install.repositoryManager mode nexus runs Sonatype Nexus Repository Community Edition, whose '
                             'EULA and mandatory usage telemetry provisioning would accept: review them and set '
                             'install.repositoryManager.acceptTerms to true')
    else:
        _fields(manager, where + ' (external)', ('mode', 'url'), ('credentialFile', 'egressCIDRs'))
        if not repository_manager_install.valid_url(manager['url']):
            raise ValueError(where + '.url must be an https:// URL of a Maven group, without credentials, query or '
                             'fragment, whose path ends in / (for example https://nexus.example.com/repository/maven-public/)')
        if 'credentialFile' in manager:
            _string(manager['credentialFile'], where + '.credentialFile')
            if 'egressCIDRs' not in manager:
                raise ValueError(where + '.credentialFile requires ' + where + '.egressCIDRs: the dependency stage '
                                 'that reads the credential may reach only the manager\'s networks')
    if 'egressCIDRs' in manager:
        nexus = manager['mode'] == 'nexus'
        _string_list(manager['egressCIDRs'], where + '.egressCIDRs', _CIDR, 1, MAX_REPOSITORY_MANAGER_CIDRS, 18)
        try:
            repository_manager_install.egress_cidrs(manager['egressCIDRs'], public=nexus)
        except ValueError:
            raise ValueError(where + '.egressCIDRs must be distinct public IPv4 networks (the upstream\'s addresses), '
                             'never private, loopback or link-local' if nexus else
                             where + '.egressCIDRs must be distinct IPv4 networks of the manager, never loopback, '
                             'link-local or multicast') from None


def _chart_check(rule, value, where, maximum):
    if not isinstance(value, str) or not value or len(value) > rule.get('maxLength', maximum) \
            or re.fullmatch(rule['pattern'], value) is None:
        raise ValueError(where + ' is invalid: ' + json.dumps(value) if isinstance(value, str) else where + ' must be a string')


def validate_console(config):
    """console.route: the flow console's authenticated Route, with the
    chart schema's own rules (the installer's --console-route-* flags)."""
    if 'console' not in config:
        return
    _fields(config['console'], 'console', ('route',))
    route = config['console']['route']
    _fields(route, 'console.route', CONSOLE_ROUTE_REQUIRED, CONSOLE_ROUTE_OPTIONAL)
    rules = console_route_options.chart_rules(install.ROOT)
    for key, _, rule in CONSOLE_ROUTE_FIELDS:
        if key in route:
            _chart_check(rules[rule], route[key], 'console.route.' + key, 63 if key == 'cookieSecret' else 253)
    for key, _ in CONSOLE_ROUTE_LISTS:
        if key not in route:
            continue
        rule = rules[key]
        networks = route[key]
        if not isinstance(networks, list) or not 1 <= len(networks) <= rule['maxItems'] or len(set(map(str, networks))) != len(networks):
            raise ValueError('console.route.%s must list 1 to %d distinct IPv4 networks' % (key, rule['maxItems']))
        for cidr in networks:
            _chart_check(rule['items'], cidr, 'console.route.' + key + ' entry', 18)
    if 'cookieExpireHours' in route:
        rule = rules['cookieExpireHours']
        _integer(route['cookieExpireHours'], 'console.route.cookieExpireHours', rule['minimum'], rule['maximum'])
    # up's own fields (#1351), never passed to the installer: whether up
    # creates the cookie Secret and the Group when absent, and the Group's
    # first members.
    _bool(route.get('prepare', True), 'console.route.prepare')
    if 'members' in route:
        _string_list(route['members'], 'console.route.members', _USER, 1, MAX_ADMIN_USERS, 253)
        if route.get('prepare') is False:
            raise ValueError('console.route.members requires up to create the Group (console.route.prepare is false)')
        if route['group'] == admin_group(config):
            raise ValueError('console.route.members: console.route.group is admins.group, whose members are '
                             'admins.users (every member is a Tekton CI administrator)')
    if not config['install'].get('flowConsole'):
        raise ValueError('console.route requires install.flowConsole')


def validate_production(config):
    """production: how the production role exposes each module
    (ai_sdlc_production_exposure, ai_sdlc_production_apps_domain)."""
    if 'production' not in config:
        return
    production = config['production']
    _fields(production, 'production', ('exposure',), ('appsDomain', 'linkModule', 'bootstrap') + PRODUCTION_SOURCE_FIELDS)
    if production['exposure'] not in PRODUCTION_EXPOSURES:
        raise ValueError('production.exposure must be route or nodeport')
    if 'appsDomain' in production:
        _string(production['appsDomain'], 'production.appsDomain', _DNS_SUBDOMAIN, 200)
    if 'linkModule' in production:
        _string(production['linkModule'], 'production.linkModule', _MODULE, 63)
    if production['exposure'] != 'route':
        extra = sorted({'appsDomain', 'linkModule'} & set(production))
        if extra:
            raise ValueError('production.' + extra[0] + ' applies to exposure route only')
    if production.get('linkModule') and not config['install'].get('flowConsole'):
        raise ValueError('production.linkModule requires install.flowConsole')
    validate_production_source(production, config['install'].get('environment', ENVIRONMENT))
    validate_production_bootstrap(config)


def validate_production_source(production, namespace=None):
    """production.repository, catalog and modules: all three or none. The
    catalog is a committed Tekton CI catalog of that repository; each module
    names its image, Deployment and Service, its directory (path, a catalog
    module key, "." for a root module; default the name), its port, its API
    smoke path, its page (a path whose answer contains <html, default /;
    empty: none) and, for nodeport exposure, its NodePort. No database."""
    namespace = ENVIRONMENT if namespace is None else namespace
    present = [k for k in PRODUCTION_SOURCE_FIELDS if k in production]
    if not present:
        return
    if len(present) != len(PRODUCTION_SOURCE_FIELDS):
        raise ValueError('production.repository, production.catalog and production.modules are set together')
    repository = _string(production['repository'], 'production.repository', _PRODUCTION_REPOSITORY, 201)
    if any(part in ('.', '..') for part in repository.split('/')):
        raise ValueError('production.repository is invalid: ' + repository)
    if not _LABEL_VALUE.fullmatch(repository.split('/')[-1].lower()):
        raise ValueError('production.repository names the system label: its name, lowercased, must be a Kubernetes'
                         ' label value (up to 63 characters, beginning and ending with a letter or digit)')
    catalog = _string(production['catalog'], 'production.catalog', _PRODUCTION_CATALOG, 200)
    import tekton_ci_run
    try:
        project = tekton_ci_run.load_project(install.ROOT / catalog)
    except (OSError, ValueError, KeyError, TypeError) as error:
        raise ValueError('production.catalog is not a valid Tekton CI catalog: ' + catalog + ' (' + str(error) + ')') from None
    if project['repository'] != repository:
        raise ValueError('production.catalog lists ' + project['repository'] + ', not production.repository')
    modules = production['modules']
    if not isinstance(modules, list) or not 1 <= len(modules) <= 8:
        raise ValueError('production.modules must list 1 to 8 modules')
    names, paths, ports = set(), set(), set()
    for index, module in enumerate(modules):
        where = 'production.modules[%d]' % index
        _fields(module, where, PRODUCTION_MODULE_REQUIRED, PRODUCTION_MODULE_OPTIONAL)
        name = _string(module['name'], where + '.name', _PRODUCTION_MODULE_NAME, 63)
        if production['exposure'] == 'route' and (
                len(name + '-' + namespace) > 63
                or len(name + '-' + namespace + '.' + production.get('appsDomain', '')) > 253):
            raise ValueError(where + '.name and the production namespace make a Route host label over 63'
                             ' characters (<name>-<namespace>) or a host over 253')
        path = module.get('path', name)
        _string(path, where + '.path', None, 200)
        if path != '.' and (not _MODULE_PATH.fullmatch(path) or any(part in ('.', '..') for part in path.split('/'))):
            raise ValueError(where + '.path must be "." or a relative directory without dot segments')
        entry = project['modules'].get(path)
        if entry is None or entry['status'] != 'supported':
            raise ValueError(where + ' builds ' + path + ', which is not a supported module of ' + catalog)
        _integer(module['port'], where + '.port', 1, 65535)
        _string(module['smoke'], where + '.smoke', _REQUEST_PATH, 256)
        if 'page' in module and module['page'] != '':
            _string(module['page'], where + '.page', _REQUEST_PATH, 256)
        if production['exposure'] == 'nodeport':
            if 'nodePort' not in module:
                raise ValueError(where + '.nodePort is required with production.exposure nodeport')
            ports.add(_integer(module['nodePort'], where + '.nodePort', 30000, 32767))
        elif 'nodePort' in module:
            raise ValueError(where + '.nodePort applies to production.exposure nodeport only')
        if name in names or path in paths:
            raise ValueError(where + ' repeats a module name or directory')
        names.add(name)
        paths.add(path)
    if production['exposure'] == 'nodeport' and len(ports) != len(modules):
        raise ValueError('production.modules must use distinct nodePort values')


def production_modules(config):
    """The module names the production role deploys: production.modules', or
    the role's defaults (installer_identity.PRODUCTION_MODULES)."""
    modules = config.get('production', {}).get('modules')
    if modules is None:
        return installer_identity.PRODUCTION_MODULES
    return tuple(m['name'] for m in modules)


def validate_storage(config):
    """storage: the installer's --storage-class and --shared-storage-class."""
    if 'storage' not in config:
        return
    _fields(config['storage'], 'storage', (), tuple(k for k, _ in STORAGE_FLAGS))
    import storage_options
    for key, flag in STORAGE_FLAGS:
        if key in config['storage']:
            try:
                storage_options.check_class(config['storage'][key], flag)
            except ValueError:
                raise ValueError('storage.' + key + ' must be a StorageClass name (a DNS-1123 subdomain)') from None


def production_exposure(config):
    return config.get('production', {}).get('exposure', 'nodeport')


def production_role_vars(config):
    """The production role's variables this configuration selects
    (deploy/ansible/local-evaluation/roles/production): exposure, apps domain,
    namespace and database storage for bootstrap or manual production.yml runs."""
    if 'production' not in config:
        return None
    production = config['production']
    values = {'ai_sdlc_production_exposure': production['exposure'],
              'ai_sdlc_production_namespace': config['install'].get('environment', ENVIRONMENT)}
    if 'storageClass' in config.get('storage', {}):
        values['ai_sdlc_production_database_storage_class'] = config['storage']['storageClass']
    if production['exposure'] == 'route':
        values['ai_sdlc_production_apps_domain'] = production.get('appsDomain', '')
    if 'modules' in production:
        values['ai_sdlc_production_repository'] = production['repository']
        values['ai_sdlc_production_project'] = production['catalog']
        values['ai_sdlc_production_modules'] = [
            dict({'name': m['name'], 'port': m['port'], 'smoke': m['smoke']},
                 **{key: m[field] for field, key in (('path', 'path'), ('page', 'page'), ('nodePort', 'node_port'))
                    if field in m})
            for m in production['modules']]
    return values



# --- production bootstrap (#1165, #1210) --------------------------------------
# production.bootstrap: up seeds the runtime base image into the integrated
# registry BEFORE the installer, as the administrator (the bootstrap tier has
# created the production namespace), and installs the project manifest
# variant that names the seeded digest (tools/openshift_production_manifest.py),
# so the first install already binds it: one up, no down. After the installer
# (which creates the delivery pusher and the image pipeline) it runs the
# production role on OpenShift (deploy/ansible/local-evaluation/production.yml
# with ai_sdlc_production_platform openshift), which finds the base present
# and deploys and smoke-checks each module through its Route
# (docs/operations/openshift.md#production-bootstrap).
#
# The seed pushes as a dedicated ServiceAccount (BASE_SEEDER) in the
# production namespace, bound to system:image-builder there only: the
# administrator creates both, mints its 10-minute token (TokenRequest, passed
# to skopeo login on standard input by the role's script) and deletes both
# right after the seed, which also revokes the token. The chart's delivery
# pusher does not exist before the installer, and the installer service
# account holds no registry rights of its own.
#
# The variant lives outside the state directory that down deletes:
# production.bootstrap.manifestOutput, by default beside the configuration
# file (<file stem>.project-manifest.openshift.json). install.projectManifest
# stays the operator's source manifest.

PRODUCTION_PLAYBOOK = install.ROOT / 'deploy/ansible/local-evaluation/production.yml'
SEED_PLAYBOOK = install.ROOT / 'deploy/ansible/local-evaluation/production-seed.yml'
PRODUCTION_BOOTSTRAP_FIELDS = ('imageRegistryEndpoint', 'routeCAFile', 'revision', 'manifestOutput')
_REGISTRY_ENDPOINT = re.compile(r'[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?(\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)+(:[1-9][0-9]{0,4})?')
_REVISION = re.compile(r'[0-9a-f]{40}')
BASE_SEEDER = 'ai-sdlc-base-seeder'
# The role's ai_sdlc_production_base_repository (roles/production/defaults).
BASE_REPOSITORY = 'superheroes-jvm-base'
IMAGE_BUILDER = 'system:image-builder'
# Before the first seed, the installer's offline validation reads a variant
# with this digest (the installer checks the registry, not the digest).
PLACEHOLDER_DIGEST = 'sha256:' + '0' * 64
SEED_ACCESS_SECONDS = 120
MANIFEST_SUFFIX = '.project-manifest.openshift.json'


def validate_production_bootstrap(config):
    bootstrap = config['production'].get('bootstrap')
    if bootstrap is None:
        return
    _fields(bootstrap, 'production.bootstrap', (), PRODUCTION_BOOTSTRAP_FIELDS)
    if 'imageRegistryEndpoint' in bootstrap:
        _string(bootstrap['imageRegistryEndpoint'], 'production.bootstrap.imageRegistryEndpoint', _REGISTRY_ENDPOINT, 253)
    if 'routeCAFile' in bootstrap:
        _string(bootstrap['routeCAFile'], 'production.bootstrap.routeCAFile')
    if 'revision' in bootstrap:
        _string(bootstrap['revision'], 'production.bootstrap.revision', _REVISION, 40)
    if 'manifestOutput' in bootstrap:
        _string(bootstrap['manifestOutput'], 'production.bootstrap.manifestOutput')
    spec = config['install']
    if config['production']['exposure'] != 'route':
        raise ValueError('production.bootstrap requires production.exposure route')
    if not (spec.get('tektonCI') and spec.get('delivery')) or (spec.get('deliveryRegistry') or {}).get('mode') != 'internal':
        raise ValueError('production.bootstrap requires install.tektonCI, install.delivery and install.deliveryRegistry.mode '
                         'internal')


def seeds_base(config):
    """Whether up seeds the base image before the installer: with
    production.bootstrap (which requires install.delivery, and so
    install.projectManifest)."""
    return 'bootstrap' in config.get('production', {}) and 'projectManifest' in config['install']


def production_manifest_variant(config):
    """The project manifest variant up writes and installs (resolved by
    load: production.bootstrap.manifestOutput, or beside the file)."""
    return Path(config['production']['bootstrap']['manifestOutput'])


def default_manifest_output(config, path):
    """production.bootstrap.manifestOutput, absolute but with its last
    component unresolved (a symbolic link there stays visible and is
    refused), defaulting to <file stem>.project-manifest.openshift.json
    beside the configuration file."""
    bootstrap = config['production']['bootstrap']
    if 'manifestOutput' not in bootstrap:
        bootstrap['manifestOutput'] = str(path.resolve().parent / (path.stem + MANIFEST_SUFFIX))


def check_bootstrap_paths(config, path):
    """Before any change (up only): the refusals of paths that down would
    delete (neither install.projectManifest nor the variant may lie inside
    the state directory), of a variant path that is a symbolic link, a
    directory, in a missing directory, the configuration or a file it names,
    or an existing file that is not already a variant (up overwrites it)."""
    bootstrap = config['production']['bootstrap']
    state = install.state_dir(config['cluster']).resolve()
    for name, value in (('install.projectManifest', config['install'].get('projectManifest')),
                        ('production.bootstrap.manifestOutput', bootstrap['manifestOutput'])):
        if value and (Path(value) == state or state in Path(value).parents):
            raise ValueError(name + ' must not be inside the state directory ' + str(state) + ', which down deletes: name '
                             'the source project manifest in install.projectManifest; up writes the variant it installs '
                             'to production.bootstrap.manifestOutput (default: beside this file)')
    # up overwrites the variant after the seed changed the cluster: never
    # the configuration itself or another file it names (install.projectManifest
    # may be the variant: seed_production_base allows that one only when it
    # already names the integrated registry).
    output = Path(bootstrap['manifestOutput'])
    named = {'the configuration file': str(path.resolve()), 'kubeconfig': config['kubeconfig'],
             'production.bootstrap.routeCAFile': bootstrap.get('routeCAFile')}
    named.update({'install.' + key: config['install'].get(key) for key in PATH_FIELDS if key != 'projectManifest'})
    named['install.repositoryManager.credentialFile'] = config['install'].get('repositoryManager', {}).get('credentialFile')
    if config['install'].get('images', 'auto') != 'auto':
        named['install.images'] = config['install']['images']
    for name, value in named.items():
        if value and (output == Path(value) or same_file(output, Path(value))):
            raise ValueError('production.bootstrap.manifestOutput must not be ' + name + ' (' + value + '): up overwrites '
                             'it with the project manifest variant')
    if output.is_symlink():
        raise ValueError('production.bootstrap.manifestOutput must not be a symbolic link: ' + str(output))
    if not output.parent.is_dir():
        raise ValueError('The directory of production.bootstrap.manifestOutput does not exist: ' + str(output.parent))
    if output.exists():
        registry = delivery_registry.select('internal', platform='openshift',
                                            namespace=installer_identity.production_namespace(config))['registry']
        try:
            current = json.loads(output.read_text()) if output.is_file() else None
        except (OSError, ValueError):
            current = None
        found = current['delivery'].get('registry') if (isinstance(current, dict)
                                                          and isinstance(current.get('delivery'), dict)) else None
        prefix = delivery_registry.OPENSHIFT_REGISTRY + '/'
        if isinstance(found, str) and found.startswith(prefix) and found != registry:
            raise ValueError('production.bootstrap.manifestOutput is the variant of another production namespace ('
                             + found[len(prefix):] + ', not ' + registry[len(prefix):] + ' of install.environment): '
                             + str(output) + '; choose another path, or remove it if that namespace is gone')
        if found != registry:
            raise ValueError('production.bootstrap.manifestOutput exists and is not a project manifest variant of the '
                             'integrated registry (' + registry + '), which up would overwrite: ' + str(output)
                             + '; remove it or choose another path')


def known_base_image(config):
    """The seeded base the existing variant names (an image of the
    production namespace's integrated registry pinned by digest), or None."""
    try:
        manifest = json.loads(production_manifest_variant(config).read_text())
    except (OSError, ValueError):
        return None
    image = ((manifest or {}).get('delivery') or {}).get('baseImage') if isinstance(manifest, dict) else None
    registry = delivery_registry.select('internal', platform='openshift',
                                        namespace=installer_identity.production_namespace(config))['registry']
    if isinstance(image, str) and re.fullmatch(re.escape(registry + '/' + BASE_REPOSITORY) + r'@sha256:[0-9a-f]{64}', image):
        return image
    return None


def source_manifest(config):
    """install.projectManifest, read as the installer reads it: bounded,
    and a duplicate field refused (project_install.load), so the variant
    never hides a duplicate the installer would have refused in the source."""
    path = config['install']['projectManifest']
    try:
        with Path(path).open('rb') as source:
            raw = source.read(project_install.MAX_BYTES + 1)
    except OSError:
        raise ValueError('Cannot read install.projectManifest: ' + path) from None
    if len(raw) > project_install.MAX_BYTES:
        raise ValueError('install.projectManifest exceeds 16 KiB: ' + path)
    try:
        return json.loads(raw, object_pairs_hook=project_install._unique)
    except ValueError as error:
        detail = str(error) if str(error) == 'Duplicate project manifest field' else 'not valid JSON'
        raise ValueError('Cannot read install.projectManifest (' + detail + '): ' + path) from None


def manifest_variant(config, base_image):
    """The variant of install.projectManifest for base_image."""
    try:
        return openshift_production_manifest.variant(source_manifest(config),
                                                     installer_identity.production_namespace(config), base_image)
    except ValueError as error:
        raise ValueError('install.projectManifest: ' + str(error)) from None


def with_project_manifest(config, path):
    result = dict(config, install=dict(config['install'], projectManifest=str(path)))
    return result


@contextmanager
def validation_config(config):
    """The configuration the installer's offline plan validates: with the
    base seed, install.projectManifest becomes a variant in a private
    temporary directory, naming the base the existing variant names or, before
    the first seed, a placeholder digest (the seed runs after this check)."""
    if not seeds_base(config):
        yield config
        return
    registry = delivery_registry.select('internal', platform='openshift',
                                        namespace=installer_identity.production_namespace(config))['registry']
    image = known_base_image(config) or registry + '/' + BASE_REPOSITORY + '@' + PLACEHOLDER_DIGEST
    text = openshift_production_manifest.render(manifest_variant(config, image))
    with tempfile.TemporaryDirectory(prefix='ai-sdlc-plan-') as directory:
        path = Path(directory) / 'project-manifest.json'
        path.write_text(text)
        yield with_project_manifest(config, path)


def production_bootstrap_vars(config):
    """The role's variables: the platform, the route exposure, the
    installation's runtime class and the paths the file names. No project
    manifest: up writes the variant itself (seed_production_base)."""
    bootstrap = config['production']['bootstrap']
    values = dict(production_role_vars(config), ai_sdlc_cluster=config['cluster'], ai_sdlc_production_platform='openshift',
                  ai_sdlc_production_runtime_class=runtime_class(config))
    for key, name in (('imageRegistryEndpoint', 'ai_sdlc_production_image_registry_endpoint'),
                      ('routeCAFile', 'ai_sdlc_production_route_ca_file'), ('revision', 'ai_sdlc_production_revision')):
        if key in bootstrap:
            values[name] = bootstrap[key]
    return values


def production_bootstrap_argv(config, keep=''):
    values = production_bootstrap_vars(config)
    if keep:
        values['ai_sdlc_production_base_keep_digest'] = keep
    return ['ansible-playbook', str(PRODUCTION_PLAYBOOK), '-e', json.dumps(values, sort_keys=True)]


def production_seed_vars(config, cluster_uid, known_digest='', keep=''):
    """The seed's variables: the role's, the administrator kubeconfig and
    context (the configured ones; the installer has no state copy yet), the
    cluster UID up read, the seeder account and the digest the variant names."""
    values = production_bootstrap_vars(config)
    namespace = values['ai_sdlc_production_namespace']
    values.update(ai_sdlc_production_seed_kubeconfig=config['kubeconfig'], ai_sdlc_production_seed_context=config['context'],
                  ai_sdlc_production_seed_cluster_uid=cluster_uid, ai_sdlc_production_base_pusher=namespace + '/' + BASE_SEEDER)
    if known_digest:
        values['ai_sdlc_production_base_known_digest'] = known_digest
    if keep:
        values['ai_sdlc_production_base_keep_digest'] = keep
    return values


def production_seed_argv(config, cluster_uid, known_digest='', keep=''):
    return ['ansible-playbook', str(SEED_PLAYBOOK), '-e',
            json.dumps(production_seed_vars(config, cluster_uid, known_digest, keep), sort_keys=True)]


def seeder_objects(config, cluster_uid='CLUSTER_UID'):
    """(resource, owned object) of the seed's push identity, in creation
    order: the ServiceAccount, then its RoleBinding to system:image-builder
    in the production namespace (push and pull of that namespace's image
    streams, nothing else)."""
    namespace = seed_namespace(config)
    rbac = 'rbac.authorization.k8s.io'
    account = {'apiVersion': 'v1', 'kind': 'ServiceAccount', 'metadata': {'name': BASE_SEEDER, 'namespace': namespace},
               'automountServiceAccountToken': False}
    binding = {'apiVersion': rbac + '/v1', 'kind': 'RoleBinding', 'metadata': {'name': BASE_SEEDER, 'namespace': namespace},
               'roleRef': {'apiGroup': rbac, 'kind': 'ClusterRole', 'name': IMAGE_BUILDER},
               'subjects': [{'kind': 'ServiceAccount', 'name': BASE_SEEDER, 'namespace': namespace}]}
    return [('serviceaccounts', _owned(account, cluster_uid, config['cluster'])),
            ('rolebindings.' + rbac, _owned(binding, cluster_uid, config['cluster']))]


def seed_namespace(config):
    """The production namespace the seeder lives in, also when the file no
    longer selects production.bootstrap (down still removes a leftover)."""
    return config['install'].get('environment', installer_identity.DEFAULT_PRODUCTION_NAMESPACE)


def seeder_identity(config):
    namespace = installer_identity.production_namespace(config)
    return ('system:serviceaccount:' + namespace + ':' + BASE_SEEDER + ' (' + IMAGE_BUILDER + ' in ' + namespace
            + ' only; created by the administrator before the seed and deleted right after it, which revokes its '
              '10-minute TokenRequest token; the token reaches only skopeo login, on standard input)')


def seeder_access_check(config):
    namespace = installer_identity.production_namespace(config)
    return ['auth', 'can-i', 'update', 'imagestreams.image.openshift.io', '--subresource', 'layers', '-n', namespace,
            '--as', 'system:serviceaccount:' + namespace + ':' + BASE_SEEDER]


def ensure_seed_namespace(cluster, config):
    """The production namespace: the bootstrap tier created it with the
    installer service account; with installerIdentity.mode kubeconfig it may
    not exist yet, so it is applied exactly as the installer would
    (install.ensure_production_namespace: server-side, under the production
    field manager). Returns created or present."""
    namespace = installer_identity.production_namespace(config)
    if cluster.get('namespaces', namespace) is not None:
        return 'present'
    install.ensure_production_namespace(cluster.kubectl, namespace, installer=cluster)
    return 'applied'


def delete_seeder(cluster, config, cluster_uid):
    """Delete the seeder's RoleBinding, then its ServiceAccount, when they
    are up's (re-read first)."""
    results = {}
    for resource, item in reversed(seeder_objects(config, cluster_uid)):
        meta = item['metadata']
        current = cluster.get(resource, meta['name'], meta['namespace'])
        label = item['kind'] + ' ' + meta['namespace'] + '/' + meta['name']
        if current is None:
            results[label] = 'absent'
        elif not is_up_owned(current, cluster_uid, config['cluster']):
            results[label] = 'kept (not created by up)'
        else:
            cluster.delete(resource, meta['name'], meta['namespace'])
            results[label] = 'deleted'
    return results


def owned_seeder(cluster, config, cluster_uid):
    """What an interrupted seed left (down removes it): up's seeder objects,
    in deletion order. Looked for whatever the file selects now: a seed
    interrupted before production.bootstrap was removed still leaves them."""
    found = []
    for resource, item in reversed(seeder_objects(config, cluster_uid)):
        meta = item['metadata']
        current = cluster.get(resource, meta['name'], meta['namespace'])
        if current is not None and is_up_owned(current, cluster_uid, config['cluster']):
            found.append({'resource': resource, 'name': meta['name'], 'namespace': meta['namespace']})
    return found


def read_base_record(config):
    record_path = install.state_dir(config['cluster']) / 'production/base-image.json'
    try:
        record = json.loads(record_path.read_text())
    except (OSError, ValueError):
        raise ValueError('The base image seed wrote no readable record (' + str(record_path) + ')') from None
    image = record.get('image') if isinstance(record, dict) else None
    if not isinstance(image, str):
        raise ValueError('The base image record ' + str(record_path) + ' names no image')
    return image, record.get('stale') is True


def seed_production_base(cluster, config, cluster_uid, bootstrapper=None):
    """Before the installer, as the administrator: seed the base image and
    write the variant that names it. Idempotent: the role copies nothing
    while the registry serves the recorded digest (or the digest the
    existing variant names), and the variant is rewritten only when its
    content changes. While an installation exists, the digest the variant
    names is kept (the installed authority binds it): no build, a warning
    when the current Containerfile would build another base, and a refusal
    when the registry no longer serves it. Rotation is down, then up. The
    path checks ran before any change (check_bootstrap_paths, in load)."""
    output = production_manifest_variant(config)
    source_manifest(config)  # Readable (and free of duplicate fields) before any change.
    known = known_base_image(config)
    installed = helm_release(cluster) is not None
    # An existing installation binds the variant's base: keep that digest
    # (looked up by digest, not by the current tag) instead of building a
    # new one the installer would refuse. Rotation is a reinstall (down,
    # then up), which seeds the current Containerfile.
    keep = known.rsplit('@', 1)[1] if known is not None and installed else ''
    report = {'identity': seeder_identity(config), 'namespace': ensure_seed_namespace(cluster, config)}
    objects = seeder_objects(config, cluster_uid)
    for resource, item in objects:
        current = cluster.get(resource, item['metadata']['name'], item['metadata']['namespace'])
        if current is not None and not is_up_owned(current, cluster_uid, config['cluster']):
            raise ValueError(item['kind'] + ' ' + item['metadata']['namespace'] + '/' + BASE_SEEDER + ' exists but up '
                             'did not create it, so it cannot be the base image seeder. Nothing was seeded; remove it')
    try:
        created = [ensure(cluster, resource, item, cluster_uid)['action'] == 'created' for resource, item in objects]
        needed = ADMIN_GROUP_CONFIRMATIONS if any(created) else 1
        streak = []

        def allowed():
            result = cluster.run(cluster.kubectl + seeder_access_check(config), capture_output=True, check=False)
            if (result.stdout or '').strip() != 'yes':
                streak.clear()
                return False, 'the seeder may not push to the production namespace yet (kubectl auth can-i exit %d)' % (
                    result.returncode)
            streak.append(True)
            return len(streak) >= needed, '%d of %d consecutive checks passed' % (len(streak), needed)

        cluster.wait('the base image seeder\'s ' + IMAGE_BUILDER + ' binding to take effect', SEED_ACCESS_SECONDS, allowed)
        result = (bootstrapper or run_production_bootstrap)(
            production_seed_argv(config, cluster_uid, known.rsplit('@', 1)[1] if known else '', keep))
        if result.returncode != 0:
            raise ValueError('The base image seed (production-seed.yml) failed (exit %d) before the installer ran; up is '
                             'idempotent: fix the cause above and rerun' % result.returncode)
    finally:
        # Never instead of the failure (or interruption) being reported: a
        # failed removal is a warning, a signal during it is deferred.
        with deferred_signals() as received:
            try:
                report['seeder'] = delete_seeder(cluster, config, cluster_uid)
            except Exception as error:
                warning = ('cannot remove the base image seeder ' + seed_namespace(config) + '/' + BASE_SEEDER + ' ('
                           + str(error) + '); down or the next up removes it, and its token expires within 10 minutes')
                report['seederWarning'] = warning
                print('WARNING: ' + warning, file=sys.stderr, flush=True)
        if received:
            print('WARNING: signal %s received while removing the base image seeder' % ', '.join(str(n) for n in received),
                  file=sys.stderr, flush=True)
    if received:
        _exit_on_signal(received[0], None)
    image, stale = read_base_record(config)
    if keep:
        report['keptBase'] = known
        if image != known:
            raise ValueError('The base image seed did not keep the installed base ' + known + ' (record: ' + image + ')')
        if stale:
            warning = ('the installed base ' + known + ' is not the current base image (Containerfile.base.j2 or its '
                       'upstream pin changed): it stays bound; rebuild it with ./install.sh openshift down, then up')
            report['baseWarning'] = warning
            print('WARNING: ' + warning, file=sys.stderr, flush=True)
    text = openshift_production_manifest.render(manifest_variant(config, image))
    report.update(baseImage=image, projectManifest=str(output),
                  changed=openshift_production_manifest.write(output, text), installationExisted=installed)
    return report


def production_seed_plan_step(config):
    namespace = installer_identity.production_namespace(config)
    known = known_base_image(config)
    return {'step': 'production-seed', 'before': 'installer',
            'namespace': namespace + (' (created by the installer-identity step)' if service_account_mode(config) else
                                      ' (server-side applied as the installer would, when absent)'),
            'createIfAbsent': [item for _, item in seeder_objects(config)],
            'waitFor': 'kubectl ' + ' '.join(seeder_access_check(config)) + ' (consecutive yes after a create)',
            'run': production_seed_argv(config, 'CLUSTER_UID', known.rsplit('@', 1)[1] if known else ''),
            'pushesAs': seeder_identity(config),
            'deleteAfter': ['RoleBinding ' + namespace + '/' + BASE_SEEDER, 'ServiceAccount ' + namespace + '/' + BASE_SEEDER],
            'writes': str(production_manifest_variant(config)) + ' (the variant of install.projectManifest that names '
                      'the seeded base; outside the state directory, kept by down)',
            'skipsPushWhen': 'the registry serves, under the base tag, the digest of <state>/production/base-image.json '
                             'or, without it, the digest the variant names' + (' (' + known + ')' if known else ''),
            'keepsWhen': 'an installation exists and the variant names a base: that digest is kept (checked by digest '
                         'in the registry, no build), with a warning when the current Containerfile differs; '
                         'rotating the installed base requires down, then up',
            'refusedWhen': 'the registry no longer serves the kept digest'}


def production_bootstrap_plan(config):
    plan = {'bootstrap': {'after': 'installer', 'run': production_bootstrap_argv(config),
                          'does': 'finds the seeded base image present, deploys each module and smoke-checks it '
                                  'through its Route (docs/operations/openshift.md#production-bootstrap)'},
            'note': 'up seeds the base image before the installer (step production-seed), installs the variant that '
                    'names it, then runs the production role after the installer (production.bootstrap)'}
    if seeds_base(config):
        plan['bootstrap']['projectManifest'] = str(production_manifest_variant(config))
    return plan


def run_production_bootstrap(argv):
    """ansible-playbook from the playbook directory (its ansible.cfg); its
    output streams through."""
    if shutil.which(argv[0]) is None:
        raise ValueError('production.bootstrap needs ansible-playbook on PATH: install the pinned Ansible '
                         '(deploy/ansible/local-evaluation/requirements.txt)')
    return run_process_group(argv, cwd=str(PRODUCTION_PLAYBOOK.parent))


def production_bootstrap(config, bootstrapper=None, keep=''):
    """Run the role after the installer (keeping the installed base digest
    when the seed kept it); report the variant it installed."""
    result = (bootstrapper or run_production_bootstrap)(production_bootstrap_argv(config, keep))
    if result.returncode != 0:
        raise ValueError('The production bootstrap (production.yml) failed (exit %d); the installation stays in place and '
                         'up is idempotent: fix the cause above and rerun' % result.returncode)
    report = {'roleVars': production_bootstrap_vars(config)}
    if seeds_base(config):
        report['projectManifest'] = str(production_manifest_variant(config))
    return report


def check_route_ca(config):
    bootstrap = config.get('production', {}).get('bootstrap', {})
    if 'routeCAFile' in bootstrap and not Path(bootstrap['routeCAFile']).is_file():
        raise ValueError('production.bootstrap.routeCAFile does not exist: ' + bootstrap['routeCAFile'])


def require_model(config):
    """up only (down and status need no model): a candidate or verification
    installation generates code with a model, so the configuration must name
    the team's model endpoint (install.modelUpstream) before any cluster
    change. Without it the installer would refuse only after the operators
    and the sandbox are in place. install.codexAuthFile (a personal Codex CLI
    login) is still accepted for development. A configuration that names
    neither, relying only on a model Secret an earlier up left in the
    cluster, is refused too."""
    spec = config['install']
    if spec['profile'] in ('candidate', 'verification') and not spec.get('modelUpstream') and not spec.get('codexAuthFile'):
        raise ValueError('install.profile ' + spec['profile'] + ' generates code with a model: set install.modelUpstream '
                         'to your team\'s model endpoint document (and install.modelCredentialFile to its token file); '
                         'see ' + BYO_MODEL_GUIDE + '. An existing development installation that uses a Codex CLI '
                         'login can keep install.codexAuthFile; a model Secret already in the cluster is not enough '
                         'on its own')


def read_configuration(path):
    """The configuration file's bytes (bounded), read once."""
    try:
        with Path(path).expanduser().open('rb') as source:
            return source.read(MAX_BYTES + 1)
    except OSError:
        raise ValueError('Cannot read the OpenShift beta configuration: ' + str(path)) from None


def load(path, action='up', raw=None):
    """The validated configuration with every path resolved against the
    file's directory (and ~ expanded). Credential files are never opened.
    The variant path checks run for up only (down and status never write it).
    raw: the file's bytes when the caller already read them (read once:
    what it digests is what is validated)."""
    path = Path(path).expanduser()
    if raw is None:
        raw = read_configuration(path)
    if len(raw) > MAX_BYTES:
        raise ValueError('The OpenShift beta configuration exceeds 16 KiB')
    try:
        config = json.loads(raw, object_pairs_hook=_unique)
    except (UnicodeError, json.JSONDecodeError):
        raise ValueError('The OpenShift beta configuration is not valid JSON') from None
    validate(config)
    if action == 'up':
        require_model(config)
    base = path.resolve().parent
    resolved = copy.deepcopy(config)
    resolve = lambda value: (base / Path(value).expanduser()).resolve()
    resolved['kubeconfig'] = str(resolve(config['kubeconfig']))
    if 'kubeconfig' in config.get('operatorCredential', {}):
        resolved['operatorCredential']['kubeconfig'] = str(resolve(config['operatorCredential']['kubeconfig']))
    for key in PATH_FIELDS:
        if key in config['install']:
            resolved['install'][key] = str(resolve(config['install'][key]))
    if 'policy' in config['install'].get('vulnerabilityIntake', {}):
        resolved['install']['vulnerabilityIntake']['policy'] = str(resolve(config['install']['vulnerabilityIntake']['policy']))
    if 'credentialFile' in config['install'].get('repositoryManager', {}):
        resolved['install']['repositoryManager']['credentialFile'] = str(
            resolve(config['install']['repositoryManager']['credentialFile']))
    if config['install'].get('images', 'auto') != 'auto':
        resolved['install']['images'] = str(resolve(config['install']['images']))
    if 'routeCAFile' in config.get('production', {}).get('bootstrap', {}):
        resolved['production']['bootstrap']['routeCAFile'] = str(resolve(config['production']['bootstrap']['routeCAFile']))
    if 'bootstrap' in config.get('production', {}):
        if 'manifestOutput' in config['production']['bootstrap']:
            # Absolute, but the last component is not resolved: a symbolic
            # link there must stay visible to the refusal below.
            output = base / Path(config['production']['bootstrap']['manifestOutput']).expanduser()
            resolved['production']['bootstrap']['manifestOutput'] = str(output.parent.resolve() / output.name)
        default_manifest_output(resolved, path)
        if action == 'up':
            check_bootstrap_paths(resolved, path)
    if action == 'up' and 'modelUpstreamCaFile' in resolved['install']:
        # Validated before the operator credential bootstrap or any other
        # effect (#1594); status and down never read it.
        import install_model_upstream_ca
        install_model_upstream_ca.read_bundle(resolved['install']['modelUpstreamCaFile'])
    return resolved


def local_files(config):
    """The files the configuration names, and whether each exists (never read)."""
    names = {'kubeconfig': config['kubeconfig']}
    names.update({key: config['install'][key] for key in PATH_FIELDS if key in config['install']})
    if config['install'].get('images', 'auto') != 'auto':
        names['images'] = config['install']['images']
    if 'credentialFile' in config['install'].get('repositoryManager', {}):
        names['repositoryManager.credentialFile'] = config['install']['repositoryManager']['credentialFile']
    return {key: {'path': value, 'exists': Path(value).is_file()} for key, value in names.items()}


# Kubeconfig fields that name a file. The installer copies the kubeconfig
# into its state directory, where a relative name no longer resolves.
_KUBECONFIG_FILE_FIELD = re.compile(r'^\s*(certificate-authority|client-certificate|client-key|tokenFile):\s*["\']?([^"\'\s#]+)',
                                    re.M)


def relative_kubeconfig_references(path):
    """Names of kubeconfig fields that reference a file by a relative path.
    Only those path fields are matched; no credential value is read out."""
    try:
        text = Path(path).read_text(errors='replace')
    except OSError:
        return []
    return sorted({m.group(1) for m in _KUBECONFIG_FILE_FIELD.finditer(text) if not m.group(2).startswith(('/', '~'))})


def same_file(path, other):
    try:
        return path.exists() and other.exists() and os.path.samefile(path, other)
    except OSError:
        return False


def require_files(config):
    missing = [key + ' (' + item['path'] + ')' for key, item in local_files(config).items() if not item['exists']]
    if missing:
        raise ValueError('Files named by the configuration do not exist: ' + ', '.join(missing))
    if service_account_mode(config) and same_file(Path(config['kubeconfig']), install.state_dir(config['cluster']) / 'kubeconfig'):
        # The installer overwrites its state copy with the installer
        # identity's kubeconfig, and up restores the copy from the configured
        # file: with both the same file the administrator kubeconfig is lost.
        raise ValueError('The kubeconfig is the installer\'s own state copy (' + config['kubeconfig'] + '), which the '
                         'installer service account mode overwrites; point kubeconfig at the original file')
    relative = relative_kubeconfig_references(config['kubeconfig'])
    if relative:
        raise ValueError('The kubeconfig references files by relative path (' + ', '.join(relative) + '). The installer '
                         'copies the kubeconfig into its state directory, where those paths would not resolve; use '
                         'absolute paths in the kubeconfig before running up')


def timeouts(config):
    return dict(DEFAULT_TIMEOUTS, **config.get('timeouts', {}))


def runtime_class(config):
    return config['install'].get('runtimeClass', tekton_ci_install.DEFAULT_RUNTIME_CLASS)


def console_route_args(config):
    """The installer's --console-route flags from console.route (the chart's
    console.route values, docs/operations/openshift.md#flow-console-route).
    The cookie Secret is named only; nothing reads it."""
    route = config.get('console', {}).get('route')
    if route is None:
        return []
    argv = ['--console-route']
    for key, flag, _ in CONSOLE_ROUTE_FIELDS:
        if key in route:
            argv += [flag, route[key]]
    for key, flag in CONSOLE_ROUTE_LISTS:
        for cidr in route.get(key, []):
            argv += [flag, cidr]
    if 'cookieExpireHours' in route:
        argv += ['--console-route-cookie-expire-hours', str(route['cookieExpireHours'])]
    return argv


def storage_args(config):
    storage = config.get('storage', {})
    return [item for key, flag in STORAGE_FLAGS if key in storage for item in (flag, storage[key])]


def warm_options(spec):
    """install.dependencyCacheWarm with its defaults: with
    install.dependencyCacheAuto, up warms the cache unless enabled is false
    (#1184), waiting WARM_SECONDS (the registry's openshift up entry default).
    None when off."""
    warm = spec.get('dependencyCacheWarm', {})
    if not spec.get(WARM_WHEN) or warm.get('enabled', True) is False:
        return None
    return {'seconds': warm.get('seconds', WARM_SECONDS), 'required': warm.get('required', False),
            'ciSeconds': warm.get('ciSeconds', WARM_CI_SECONDS)}


def dependency_and_repair_args(spec, skip=()):
    """--repository-manager (or --repository-manager-url), --dependency-proxy,
    --external-review-repair and --dependency-cache-warm-* with their
    options; the generic fields are in BOOLEAN_FLAGS, INTEGER_FLAGS,
    STRING_FLAGS and LIST_FLAGS."""
    argv = []
    manager = spec.get('repositoryManager')
    if manager is not None:
        if manager['mode'] == 'nexus':
            argv += ['--repository-manager', manager['mode'], '--repository-manager-accept-terms']
        else:
            argv += ['--repository-manager-url', manager['url']]
            if 'credentialFile' in manager and 'repositoryManager.credentialFile' not in skip:
                argv += ['--repository-manager-credential-file', manager['credentialFile']]
        for cidr in manager.get('egressCIDRs', []):
            argv += ['--repository-manager-egress-cidr', cidr]
    if 'dependencyProxy' in spec:
        argv += ['--dependency-proxy', spec['dependencyProxy']]
    review = spec.get('externalReviewRepair')
    if review is not None:
        argv.append('--external-review-repair')
        for actor in review['actors']:
            argv += ['--external-review-actor', actor]
        if review.get('resolveNotApplicable'):
            argv.append('--external-review-resolve-not-applicable')
    warm = warm_options(spec)
    if warm is not None:
        argv += ['--dependency-cache-warm-seconds', str(warm['seconds']),
                 '--dependency-cache-warm-ci-seconds', str(warm['ciSeconds'])]
        if warm['required']:
            argv.append('--dependency-cache-warm-required')
    return argv


def install_section_options(config):
    """The registry options the configuration's install section sets, as
    {flag: value} (the rotation's view of the installation)."""
    spec, missing, options = config['install'], object(), {}
    for option in install_options.OPTIONS:
        path = option.openshift or ''
        if not path.startswith('install.'):
            continue
        value = spec
        for key in path.split('.')[1:]:
            value = value.get(key, missing) if isinstance(value, dict) else missing
        if value is not missing:
            options[option.flag] = value
    return options


def rotation_variant(config, target, manifest, home=None, delivery_grant=None):
    """The openshift-beta configuration of this installation re-pointed at the
    target repository (the OpenShift overlay of
    install_rotation.rotation_variant, issue #1640). Only the install section
    changes: install.repository and install.projectManifest (absolute) bound
    to the target, install.tektonCIRepositories to the target alone when set,
    and every top-level install field the rotation drops removed whole. The
    environment, production.*, console, storage and the rest are kept as
    given. The result is installer_args' input; up's own cross-check of the
    production role (production.bootstrap requires install.delivery) is not
    re-run, because a rotation never runs that role. Offline; it applies
    nothing (`repository rotate`, #1643). home: the recorded home repository
    (delivery is kept for it, and for another target only under its
    allowlist delivery_grant, #1757 S3)."""
    import install_rotation
    options = install_section_options(config)
    variant = install_rotation.rotation_variant(options, target, manifest, home, delivery_grant)
    result = copy.deepcopy(config)
    section = result['install']
    for flag in variant.dropped:
        field = install_options.install_field(install_options.BY_FLAG[flag])
        if field is not None:
            section.pop(field, None)
    for option in install_options.OPTIONS:
        if option.scope == install_options.REPOSITORY and option.flag in variant.options \
                and variant.options[option.flag] != options.get(option.flag):
            # Every rebound option is a top-level install field (install_rotation.RULES).
            value = variant.options[option.flag]
            section[install_options.install_field(option)] = str(value) if isinstance(value, Path) else value
    return result


def repository_rotate(argv, binaries=None, runner=install.run, installer=None):
    """./install.sh openshift repository rotate --config FILE (--to OWNER/NAME
    --project-manifest F | --restore) [--plan | --confirm TOKEN [--resume]],
    ./install.sh openshift repository rotate --config FILE --abandon --confirm
    TOKEN, and ./install.sh openshift repository status --config FILE: the OpenShift
    overlay of the audited repository rotation (#1643, #1644). The shared
    base (install_repository_rotate) does every phase; this only reads the
    configuration (once), derives and checks the variant (rotation_variant,
    the configuration contract), runs the installer with installer_args
    under --rotation-intent (never up's production phase), and binds kubectl
    and helm to the installation, through the installer identity's session
    when the configuration uses one."""
    import install_repository_allowlist as allowlist
    import install_repository_rotate as rotation
    import install_repository_disconnect as disconnection
    import install_repository_connect as connection
    import install_repository_home as home_chain
    import install_repository_set_home as set_home
    selected = list(argv)
    if not selected or selected[0] not in ('rotate', 'status', 'allowlist', 'disconnect', 'connect', 'home', 'set-home'):
        raise ValueError('Usage: ./install.sh openshift repository rotate --config FILE (--to OWNER/NAME '
                         '--project-manifest FILE | --restore) [--plan | --confirm TOKEN [--resume]], '
                         './install.sh openshift repository rotate --config FILE --abandon --confirm TOKEN, '
                         './install.sh openshift repository disconnect --config FILE [--end-home-work] [--plan | '
                         '--confirm TOKEN [--resume] | --abandon --confirm TOKEN | --rollback --confirm TOKEN], '
                         './install.sh openshift repository connect --config FILE (--to OWNER/NAME --project-manifest FILE '
                         '| --restore) [--plan | --confirm TOKEN [--resume]], (--abandon | --rollback | --recover | '
                         '--clear-marker) --confirm TOKEN, or --rollback-candidates, '
                         './install.sh openshift repository home --config FILE --init --reason TEXT (--plan | --confirm '
                         'TOKEN), ./install.sh openshift repository set-home --config FILE [--end-home-work] [--plan | '
                         '--confirm TOKEN [--resume]], (--abandon | --rollback | --recover | --clear-marker) --confirm '
                         'TOKEN, or --rollback-candidates, '
                         './install.sh openshift repository status --config FILE, or ./install.sh openshift repository '
                         'allowlist --config FILE (--add OWNER/NAME --project-manifest FILE [--grant-delivery] | '
                         '--remove OWNER/NAME) --reason TEXT (--plan | --confirm TOKEN) | --show')
    command = selected[0]
    parser = argparse.ArgumentParser(prog='install.sh openshift repository ' + command,
                                     description=(allowlist if command == 'allowlist' else disconnection if command == 'disconnect'
                                                  else connection if command == 'connect' else home_chain if command == 'home'
                                                  else set_home if command == 'set-home' else rotation).__doc__.split('\n\n')[0])
    parser.add_argument('--config', type=Path, required=True, help='OpenShift beta configuration of the installation')
    if command == 'rotate':
        rotation.add_arguments(parser)
    elif command == 'disconnect':
        # repository disconnect (#1757 S6): the same base and session.
        disconnection.add_arguments(parser)
    elif command == 'connect':
        # repository connect (#1757 S7c): the same base and session.
        connection.add_arguments(parser)
    elif command == 'home':
        # The home chain's genesis (#1757 S8b): one migrator write.
        home_chain.add_arguments(parser)
    elif command == 'set-home':
        # repository set-home (#1757 S8b): the same base and session.
        set_home.add_arguments(parser)
    if command == 'allowlist':
        # The operator allowlist (#1757): the shared base does everything;
        # its one write is a migrator call through the database forward.
        allowlist.add_arguments(parser)
    args = parser.parse_args(selected[1:])
    # A disconnect's --abandon is the rotation's (#1757 S6): read-only too.
    abandon = command in ('rotate', 'disconnect') and args.abandon
    # --abandon only reads the cluster (and writes local state): no renewal,
    # no installer session. An allowlist --plan or --show only reads.
    read_only = command == 'status' or (command != 'status' and args.plan) or abandon or (
        command == 'allowlist' and args.show) or (command in ('connect', 'set-home') and args.rollback_candidates)
    raw = read_configuration(args.config)
    # status needs only what a read needs (no model or bootstrap write checks).
    # --abandon only reads the cluster, so it needs only what a read needs
    # (a model CA file gone since the interruption does not block it).
    config = load(args.config, 'status' if command == 'status' or abandon else 'up', raw=raw)
    installer = installer or run_installer
    binaries = binaries or cluster_tools(False)
    config = activate_operator_credential(config, argparse.Namespace(action='rotate', config=args.config, plan=read_only),
                                         binaries, runner)
    options = install_section_options(config)

    def adapter(bound):
        cluster = Cluster(bound, binaries, runner)

        def variant(target, manifest, home, delivery_grant=None):
            import install_rotation
            document = rotation_variant(bound, target, manifest, home, delivery_grant)
            # The configuration contract, checked at plan time: up's own
            # validation (without the production role, which a rotation
            # never runs), the model requirement and the installer argv.
            checked = copy.deepcopy(document)
            checked.get('production', {}).pop('bootstrap', None)
            if not checked.get('production', True):
                checked.pop('production')
            # Prerequisites are up's, never a rotation's: configuring the
            # image registry is checked against a delivery registry the
            # variant may drop.
            checked.pop('configureImageRegistry', None)
            try:
                validate(checked)
                require_model(document)
                installer_args(document, 'local')
            except ValueError as error:
                raise rotation.Refused('The rotation variant is not a valid installation: ' + str(error)) from None
            return document, install_rotation.rotation_variant(options, target, manifest, home, delivery_grant)

        def run_variant(document_path, token):
            # The variant was written by the session that validated it; on
            # --resume that session's temporary kubeconfig is gone, so the
            # run binds to this session's (the reviewed inputs are unchanged).
            document = dict(json.loads(Path(document_path).read_text()), kubeconfig=bound['kubeconfig'])
            result = installer(installer_args(document, 'local') + ['--rotation-intent', token])
            if result.returncode != 0:
                raise ValueError('./install.sh local failed under the rotation (exit %d); resume once the cause is '
                                 'fixed' % result.returncode)

        return rotation.Adapter('openshift', config['cluster'], install.state_dir(config['cluster']), openshift_install.MARKER,
                                options, rotation.digest(raw), cluster.kubectl, cluster.helm,
                                rotation.container_provider(config['install'].get('provider')), install.run,
                                rotation.database(cluster.kubectl), variant, run_variant, ())

    def rotate(bound):
        if command == 'status':
            return rotation.report(rotation.repository_status(adapter(bound)))
        if command == 'disconnect':
            return rotation.report(disconnection.run_from_args(adapter(bound), args))
        if command == 'connect':
            return rotation.report(connection.run_from_args(adapter(bound), args))
        if command == 'home':
            return rotation.report(home_chain.run_from_args(adapter(bound), args))
        if command == 'set-home':
            return rotation.report(set_home.run_from_args(adapter(bound), args))
        if command == 'allowlist':
            return rotation.report(allowlist.run_from_args(adapter(bound), args))
        return rotation.report(rotation.run_from_args(adapter(bound), args))

    if command == 'status':
        return rotate(config)
    with session_lock(config):
        if not service_account_mode(config) or read_only:
            return rotate(config)
        with installer_session(Cluster(config, binaries, runner), config) as session:
            try:
                return rotate(dict(config, kubeconfig=str(session.kubeconfig)))
            finally:
                restore_state_kubeconfig(config)


def installer_args(config, command='local'):
    """The ./install.sh argv the configuration derives (command local, plan
    or status). plan leaves out what only local accepts."""
    spec = config['install']
    argv = [command, '--platform', 'openshift', '--cluster', config['cluster'],
            '--kubeconfig', config['kubeconfig'], '--context', config['context']]
    if command == 'status':
        return argv + (['--tekton-ci'] if spec.get('tektonCI') else [])
    skip = LOCAL_ONLY if command == 'plan' else ()
    argv += ['--repository', spec['repository'], '--environment', spec.get('environment', ENVIRONMENT),
             '--profile', spec['profile']]
    if 'images' in spec:
        argv += ['--images', spec['images']]
    if 'runtimeClass' in spec:
        argv += ['--runtime-class', spec['runtimeClass']]
    for key, flag in BOOLEAN_FLAGS:
        if flag_enabled(spec, key):
            argv.append(flag)
    if spec.get('githubAuth', GITHUB_AUTH) != 'none':
        argv += ['--github-auth', spec['githubAuth']]
    for key in PATH_FIELDS:
        if key in spec and key not in skip:
            argv += ['--' + re.sub(r'([A-Z])', lambda m: '-' + m.group(1).lower(), key), spec[key]]
    for key, flag in INTEGER_FLAGS:
        if key in spec:
            argv += [flag, str(spec[key])]
    for key, flag in STRING_FLAGS:
        if key in spec:
            argv += [flag, spec[key]]
    for key, flag in LIST_FLAGS:
        for value in spec.get(key, []):
            argv += [flag, value]
    for label, value in sorted(spec.get('tektonCINodeSelector', {}).items()):
        argv += ['--tekton-ci-node-selector', label + '=' + value]
    if admin_group(config):
        argv += ['--admin-group', admin_group(config)]
    if spec.get('tektonCI') and service_account_mode(config):
        # The installer identity is exempt by its user name: no OpenShift
        # Group applies to a service account token.
        argv += ['--admin-user', installer_identity.USERNAME]
    if spec.get('configureOpenShiftPipelines') and 'configureOpenShiftPipelines' not in skip \
            and not service_account_mode(config):
        # With the installer identity the bootstrap tier applies it
        # (bootstrap_pipelines_configuration): the installer holds no
        # TektonConfig patch, which could set the pipeline service account's
        # default SCC (spec.platforms.openshift.scc.default).
        argv.append('--configure-openshift-pipelines')
    registry = spec.get('deliveryRegistry')
    if registry is not None:
        argv += ['--delivery-registry', registry['mode']]
        if registry['mode'] == 'external':
            argv += ['--delivery-registry-host', registry['host'], '--delivery-registry-push-secret', registry['pushSecret']]
            for cidr in registry['egressCIDRs']:
                argv += ['--delivery-registry-egress-cidr', cidr]
            if registry.get('insecure'):
                argv.append('--delivery-registry-insecure')
    if 'vulnerabilityIntake' in spec:
        argv += ['--vulnerability-intake', '--vulnerability-intake-login', spec['vulnerabilityIntake']['login']]
        if 'policy' in spec['vulnerabilityIntake']:
            argv += ['--vulnerability-intake-policy', spec['vulnerabilityIntake']['policy']]
    argv += dependency_and_repair_args(spec, skip)
    if 'productionUrl' in spec:
        argv += ['--production-url', spec['productionUrl']]
    if 'timeout' in spec and 'timeout' not in skip:
        argv += ['--timeout', spec['timeout']]
    if command == 'local' and config.get('refreshModelCredential'):
        # up --refresh-model-credential (a rotation, never recorded in the file).
        argv.append('--refresh-model-credential')
    return argv + storage_args(config) + console_route_args(config)


# --- OLM objects ------------------------------------------------------------

def _owned(item, cluster_uid, cluster_name):
    meta = item.setdefault('metadata', {})
    meta.setdefault('labels', {})[UP_LABEL] = UP_LABEL_VALUE
    meta.setdefault('annotations', {}).update({OWNER_ANNOTATION: cluster_uid, CREATED_BY_ANNOTATION: CREATED_BY,
                                               UP_CLUSTER_ANNOTATION: cluster_name})
    return item


def is_up_owned(item, cluster_uid, cluster_name):
    """Created by up of this configuration (cluster name) on this cluster (UID)."""
    meta = (item or {}).get('metadata', {})
    annotations = meta.get('annotations') or {}
    return ((meta.get('labels') or {}).get(UP_LABEL) == UP_LABEL_VALUE
            and annotations.get(OWNER_ANNOTATION) == cluster_uid
            and annotations.get(CREATED_BY_ANNOTATION) == CREATED_BY
            and annotations.get(UP_CLUSTER_ANNOTATION) == cluster_name)


def prerequisite_objects(config, cluster_uid='CLUSTER_UID'):
    """The objects up creates when they are absent, built from the reviewed
    openshift_prerequisites rendering with the configured channels."""
    reference = tekton_ci_install.openshift_prerequisites(runtime_class(config), kubeconfig=config['kubeconfig'],
                                                          context=config['context'])
    operators = config.get('operators', {})
    pipelines, sandbox = operators.get('pipelines', {}), operators.get('sandbox', {'mode': 'existing'})
    objects, name = {}, config['cluster']
    if config['install'].get('tektonCI') or pipelines.get('install') is True:
        if pipelines.get('install', True):
            subscription = copy.deepcopy(reference['pipelinesOperator']['subscription'])
            subscription['spec'].update(channel=pipelines.get('channel', subscription['spec']['channel']),
                                        source=pipelines.get('source', subscription['spec']['source']),
                                        **subscription_options(pipelines))
            objects['pipelinesSubscription'] = _owned(subscription, cluster_uid, name)
    if sandbox['mode'] == 'kata':
        namespace, group, subscription, kata = copy.deepcopy(reference['sandbox']['kata']['objects'])
        kata['spec']['kataConfigPoolSelector'] = kata_pool_selector(config)
        subscription['spec'].update(channel=sandbox.get('channel', subscription['spec']['channel']),
                                    source=sandbox.get('source', subscription['spec']['source']),
                                    **subscription_options(sandbox))
        objects.update(sandboxNamespace=_owned(namespace, cluster_uid, name), sandboxOperatorGroup=_owned(group, cluster_uid, name),
                       sandboxSubscription=_owned(subscription, cluster_uid, name), kataConfig=_owned(kata, cluster_uid, name))
    elif sandbox['mode'] == 'crun':
        runtime = copy.deepcopy(reference['sandbox']['crunFallback']['object'])
        runtime['metadata']['name'] = runtime_class(config)
        objects['crunRuntimeClass'] = _owned(runtime, cluster_uid, name)
    return objects


def subscription_options(spec):
    """The installPlanApproval (Automatic by default) and optional startingCSV
    of an owned Subscription."""
    options = {'installPlanApproval': spec.get('installPlanApproval', DEFAULT_INSTALL_PLAN_APPROVAL)}
    if 'startingCSV' in spec:
        options['startingCSV'] = spec['startingCSV']
    return options


def kata_pool_selector(config):
    """The KataConfig's spec.kataConfigPoolSelector: the configured one, or
    every worker that is not a control-plane node."""
    sandbox = config.get('operators', {}).get('sandbox', {})
    return copy.deepcopy(sandbox.get('poolSelector', tekton_ci_install.KATA_POOL_SELECTOR))


INSTALL_PLAN_APPROVAL_NOTE = (
    'Automatic unless operators.*.installPlanApproval is Manual. With Manual, up approves only the first InstallPlan '
    'of a Subscription it created, and only when it installs exactly the expected CSV (operators.*.startingCSV, or '
    'the channel head OLM resolved at install time, status.currentCSV) and nothing else; later upgrades wait for an '
    'operator to approve them (reported as upgradePending). An owned Subscription follows an explicitly configured '
    'installPlanApproval (a patch, reported); without one it keeps its approval. A Subscription up did not create is '
    'never changed or approved')
MANUAL_SCOPE_NOTE = (
    'Manual approval is namespace-wide in OLM: while any Subscription of a namespace is Manual, every InstallPlan '
    'generated there is Manual, so the other Subscriptions of %s (and any added later) wait for an administrator to '
    'approve their installs and upgrades too%s')
EARLY_TEKTON_CONFIG_PATCH_NOTE = (
    'install.configureOpenShiftPipelines: with installerIdentity.mode serviceaccount, only when TektonConfig config '
    'is not Ready because the pipelines templates installer set is refused (#1394), up checks the Tekton minimum '
    'version and applies the reviewed patch (configure_openshift_pipelines, refused while the operator is not ready) '
    'before the readiness wait instead of in the bootstrap tier. With installerIdentity.mode kubeconfig up never '
    'patches early (the installer applies the patch after its own preflights); a readiness timeout then prints the '
    'administrator command')


def manual_scope_notes(config):
    """plan: the namespace-wide effect of each opted-in Manual approval."""
    operators = config.get('operators', {})
    notes = {}
    if operators.get('pipelines', {}).get('installPlanApproval') == 'Manual':
        notes['pipelines'] = MANUAL_SCOPE_NOTE % (OPERATORS_NAMESPACE, ', which holds every globally installed operator')
    if operators.get('sandbox', {}).get('installPlanApproval') == 'Manual':
        notes['sandbox'] = MANUAL_SCOPE_NOTE % (OSC_NAMESPACE, ' when other Subscriptions share it (up warns then)')
    return notes


def plan_up(config):
    """Offline: everything up would do, in order, without reading the cluster."""
    sandbox = config.get('operators', {}).get('sandbox', {'mode': 'existing'})
    limits = timeouts(config)
    registry = config['install'].get('deliveryRegistry') or {}
    steps = []
    objects = prerequisite_objects(config)
    scope = manual_scope_notes(config)
    if 'pipelinesSubscription' in objects:
        steps.append({'step': 'openshift-pipelines', 'createIfAbsent': [objects['pipelinesSubscription']],
                      'skippedWhen': 'any Subscription of the package exists (any name or namespace), or TektonConfig config, '
                                     'an operator CSV or a ready Tekton is already there',
                      'waitFor': ['ClusterServiceVersion phase Succeeded', 'TektonConfig config Ready',
                                  'Tekton CRDs and deployments (openshift_pipelines_gaps)'],
                      'installPlanApproval': INSTALL_PLAN_APPROVAL_NOTE,
                      **({'namespaceWideEffect': scope['pipelines']} if 'pipelines' in scope else {}),
                      **({'tektonConfigPatch': EARLY_TEKTON_CONFIG_PATCH_NOTE} if configures_pipelines(config) else {}),
                      'timeoutSeconds': limits['operatorSeconds']})
    elif config['install'].get('tektonCI'):
        steps.append({'step': 'openshift-pipelines', 'check': 'pre-installed operator (operators.pipelines.install false)'})
    if sandbox['mode'] == 'kata':
        steps.append({'step': 'sandboxed-containers',
                      'createIfAbsent': [objects[k] for k in ('sandboxNamespace', 'sandboxOperatorGroup', 'sandboxSubscription')],
                      'waitFor': ['ClusterServiceVersion phase Succeeded'], 'installPlanApproval': INSTALL_PLAN_APPROVAL_NOTE,
                      **({'namespaceWideEffect': scope['sandbox']} if 'sandbox' in scope else {}),
                      'timeoutSeconds': limits['operatorSeconds']})
        steps.append({'step': 'kataconfig', 'createIfAbsent': [objects['kataConfig']],
                      'poolSelectorCheck': 'read-only, before any change: the selector must match a worker; on a cluster '
                                           'whose nodes are all control-plane nodes the KataConfig gets no selector '
                                           '(the operator uses the master pool)',
                      'patchIfNeeded': 'the kataConfigPoolSelector of a KataConfig up created, when it differs (nodes that '
                                       'join or leave the pool reboot)',
                      'refusedWhen': 'a KataConfig up did not create (or one whose selector is already right) has nodes '
                                     'stuck in status.kataNodes.waitingToInstall or failedToInstall',
                      'waitFor': ['RuntimeClass kata', 'every node matching the RuntimeClass scheduling.nodeSelector in '
                                  'KataConfig status.kataNodes.installed'],
                      'timeoutSeconds': limits['kataSeconds'],
                      'note': 'the KataConfig rolls a MachineConfig out to the nodes of its kataConfigPoolSelector, '
                              'which reboot; on single-node OpenShift that reboots the only control-plane node, and '
                              'up waits through the API server outage within timeoutSeconds',
                      'webhook': 'a create refused because the operator\'s admission webhook does not serve yet is '
                                 'retried for up to %d s' % WEBHOOK_UNAVAILABLE_SECONDS})
    elif sandbox['mode'] == 'crun':
        steps.append({'step': 'crun-runtime-class', 'createIfAbsent': [objects['crunRuntimeClass']],
                      'warning': 'evaluation only: crun gives no kernel sandbox; candidate code shares the node kernel'})
    else:
        steps.append({'step': 'runtime-class', 'check': 'RuntimeClass ' + runtime_class(config) + ' exists'})
    if registry.get('mode') == 'internal':
        step = {'step': 'image-registry', 'check': 'delivery_registry.internal_preflight (read-only)'}
        if config.get('configureImageRegistry'):
            step['patchIfNeeded'] = {'resource': delivery_registry.IMAGE_REGISTRY_CONFIG + '/cluster',
                                     'patch': {'spec': {'disableRedirect': True}}, 'warning': IMAGE_REGISTRY_WARNING}
        steps.append(step)
    steps += bridge_egress.plan_steps(config, 'before')
    if admin_group(config):
        steps.append({'step': 'admin-group',
                      'createIfAbsent': [admin_group_object(config, ['INSTALLING_USER'] + config.get('admins', {}).get('users', []))],
                      'note': 'INSTALLING_USER is the kubectl auth whoami user name (left out when it cannot be a Group member, '
                              'such as kube:admin, which system:cluster-admins already covers; the owned Group may then be '
                              'empty). An owned Group gains missing members; a Group up did not create is refused unless '
                              'admins.adoptExisting, and then used unchanged with its members printed. up then waits for '
                              'the identity to carry an administrator group in consecutive reviews (each kube-apiserver caches '
                              'the token\'s groups), as ./install.sh local requires before any change',
                      **({'adoptExisting': True} if config.get('admins', {}).get('adoptExisting') else {}),
                      'warning': tekton_ci_install.ADMIN_GROUP_WARNING,
                      'administratorGroups': list(tekton_ci_install.openshift_admin_groups([admin_group(config)])),
                      'timeoutSeconds': ADMIN_GROUP_SECONDS, 'confirmations': ADMIN_GROUP_CONFIRMATIONS})
    if service_account_mode(config):
        steps.append(installer_identity_plan_step(config))
    install_base = config
    if seeds_base(config):
        steps.append(production_seed_plan_step(config))
        install_base = with_project_manifest(config, production_manifest_variant(config))
    if 'route' in config.get('console', {}):
        steps.append(route_prerequisites.plan_step(
            config, RELEASE_NAMESPACE, 'installer-identity (the bootstrap tier prepares it)' if service_account_mode(config)
            else 'this step, as installer-identity would prepare it (installerIdentity.mode kubeconfig)',
            admin_group(config)))
        steps.append(console_route_dns_plan_step(config))
    for step in steps:
        step['identity'] = 'admin'
    install_config = dict(install_base, kubeconfig='INSTALLER_KUBECONFIG') if service_account_mode(config) else install_base
    installer_step = {'step': 'installer', 'validateFirst': ['./install.sh'] + installer_args(install_base, 'plan'),
                      'run': ['./install.sh'] + installer_args(install_config, 'local'),
                      'identity': 'installer' if service_account_mode(config) else 'admin'}
    predicted = predicted_production_link(config)
    if predicted is not None and config['install'].get('flowConsole') and 'productionUrl' not in config['install']:
        # The same URL an admitted Route of that module would give (the
        # role's shape fixes its host), so the first up links production.
        installer_step['run'] += ['--production-url', predicted['url']]
        installer_step['productionUrl'] = (predicted['url'] + ': predicted from ' + predicted['from'] + ' and '
                                           'production.appsDomain; confirmed after the production role')
    if seeds_base(config):
        installer_step['projectManifest'] = (
            str(production_manifest_variant(config)) + ': the variant of install.projectManifest with the seeded base, '
            'written by production-seed before this step; the offline validation reads a temporary variant with the '
            'digest the existing variant names, or a placeholder digest before the first seed')
    if config['install'].get('repositoryManager', {}).get('mode') == 'nexus':
        installer_step['notice'] = REPOSITORY_MANAGER_NOTICE
    warm = warm_options(config['install'])
    if warm is not None:
        installer_step['dependencyCacheWarm'] = dict(warm, note=(
            'after the install, the installer requests the first fill of the base dependency cache (the run the '
            'verifier would request) and waits up to the seconds for its seal; '
            + ('the install fails when it is not sealed by then' if warm['required'] else
               'a slower fill continues in background (the report names the PipelineRun)')
            + '; then it fills the repository\'s Tekton CI cache, which generator build_test runs read, at that '
            'revision, waiting up to ciSeconds and then requesting the remaining runs; rerun up when the report\'s '
            'ciCache is not filled (install.dependencyCacheWarm)'))
    steps.append(installer_step)
    steps += bridge_egress.plan_steps(config, 'after')
    return {'apiVersion': API_VERSION, 'cluster': config['cluster'], 'context': config['context'],
            'offline': True, 'files': local_files(config), 'identities': identities(config), 'steps': steps,
            'console': console_plan(config), **({'production': production_plan(config)} if 'production' in config else {}),
            'teardown': './install.sh openshift down --config FILE [--remove-operators]'}


def identities(config):
    """Who each step runs as (--plan, status)."""
    admin = 'the configured kubeconfig and context ' + config['context'] + ' (a cluster administrator)'
    if operator_credential.enabled(config):
        options = operator_credential.settings(config)
        admin = (operator_credential.USERNAME + ' through the operator credential ' + str(options['kubeconfig'])
                 + (' (a long-lived Secret token)' if options['mode'] == 'long-lived' else
                    ' (a %d s TokenRequest token, renewed by itself before every command once half its lifetime has '
                    'passed)' % options['tokenSeconds'])
                 + '; bootstrapped once with the configured kubeconfig and context ' + config['context']
                 + ' (a cluster administrator) when absent (docs/operations/openshift-operator-credential.md)')
    seed = {'baseImagePush': seeder_identity(config)} if seeds_base(config) else {}
    if not service_account_mode(config):
        return dict({'mode': 'kubeconfig', 'admin': admin, 'installer': admin}, **seed)
    return {'mode': 'serviceaccount', 'admin': admin, 'installer': installer_identity.USERNAME, **seed,
            'token': ('minted per run with the TokenRequest API by the admin identity (%d s, refreshed before it '
                      'expires), kept in a private temporary kubeconfig (0600, tokenFile) removed on exit; never '
                      'printed, logged or passed as an argument' % token_seconds(config)),
            'installerSteps': ['installer (./install.sh local: Helm release, Tekton CI catalog, namespaced changes)',
                               'production bootstrap (production.yml)', 'down: Helm uninstall, installer-owned cluster '
                               'objects and namespaces'],
            'adminSteps': ['operators, KataConfig, RuntimeClass, image registry patch, administrator Group, the '
                           'installation\'s namespaces, the installer identity itself and its guard policies, the '
                           'TektonConfig patch (install.configureOpenShiftPipelines) and the verifier namespace\'s MCS '
                           'level', 'with console.route, its cookie Secret and Group when absent (#1351)', 'the production base image seed before the installer (production-seed.yml, with '
                           'production.bootstrap), which pushes as baseImagePush', 'down: operators (--remove-operators), administrator Group, the installer '
                           'identity and its guard policies (last)']}


def bootstrap_settings_plan(config):
    """bootstrap_installation_settings, offline."""
    spec = config['install']
    steps = []
    if spec.get('tektonCI') and spec.get('configureOpenShiftPipelines'):
        steps.append('the TektonConfig merge patch (install.configureOpenShiftPipelines; the installer holds only get)')
    if spec.get('profile') == 'verification':
        steps.append('the MCS level of ai-sdlc-verifiers from ai-sdlc-ci (openshift_install.align_verifier_mcs)')
    return steps


def installer_identity_plan_step(config):
    objects = installer_identity_objects(config)
    return {'step': 'installer-identity',
            'namespacesIfAbsent': [item['metadata']['name'] for item in prepared_namespace_objects(config)],
            'createIfAbsent': [item for _, item in objects.values()],
            'updateIfOwned': 'the rules of the owned ClusterRoles and Roles, the subjects of the owned bindings and '
                             'the spec of the owned guard policies, when they differ from this version\'s',
            'deleteIfOwned': 'the identity\'s RoleBindings and Roles in a namespace this configuration no longer '
                             'binds it in (a previous install.environment)',
            'guardPolicies': list(installer_identity.GUARD_POLICIES),
            'guardWait': 'before the installer runs, a server-side dry run as the installer that each guard policy '
                         'must deny by name (installer_identity.guard_checks), with the RBAC checks',
            **({'thenAsAdmin': bootstrap_settings_plan(config)} if bootstrap_settings_plan(config) else {}),
            'refusedWhen': 'any of these objects exists but up did not create it, or one of the namespaces exists but '
                           'is not this installation\'s (nothing is changed)',
            'escalationNote': installer_identity.ESCALATION_NOTE,
            **({'administratorExemption': 'the installer passes --admin-user ' + installer_identity.USERNAME
                + ': the Tekton CI admission policies exempt that user name (no OpenShift Group applies to a service '
                'account token)'} if config['install'].get('tektonCI') else {})}


def console_route_dns_plan_step(config):
    namespace = (installer_identity.NETWORK_PROBE_NAMESPACE if service_account_mode(config)
                 else bridge_egress.NAMESPACE + '-<run id> (temporary)')
    return {'step': 'console-oauth-reach',
            'check': 'resolve the OAuth token endpoint host (' + route_dns.DISCOVERY + ') from a pod in ' + namespace
                     + ' (getent ahostsv4) and warn when an address is outside console.route.oauthCIDRs; never changes '
                       'the configured networks (' + route_dns.DOCS + ')'}


def console_plan(config):
    if not config['install'].get('flowConsole'):
        return {'enabled': False}
    if 'route' in config.get('console', {}):
        return {'route': 'the installer renders the authenticated Route (--console-route); up and status print the '
                         'URL a router admitted', 'group': config['console']['route']['group']}
    return {'access': './install.sh console --cluster ' + config['cluster'] + ' (port-forward; set console.route for a Route)'}


def production_plan(config):
    plan = {'exposure': production_exposure(config), 'roleVars': production_role_vars(config),
            'note': 'the installer does not run the production role: run deploy/ansible/local-evaluation/production.yml '
                    'with these variables (docs/operations/openshift.md#production-routes)'}
    if 'bootstrap' in config['production']:
        plan.update(production_bootstrap_plan(config))
    if production_exposure(config) == 'route' and config['install'].get('flowConsole'):
        predicted = predicted_production_link(config)
        plan['consoleLink'] = (config['install']['productionUrl'] + ' (install.productionUrl)' if 'productionUrl' in config['install']
                               else 'predicted as --production-url ' + predicted['url'] + ' (' + predicted['from']
                                    + ': the Route ' + predicted['module'] + ' production.bootstrap creates on this up, '
                                    'unless an admitted production Route is chosen first), confirmed after the '
                                    'production role' if predicted is not None
                               else 'derived as --production-url from the admitted production Route '
                                    + (config['production'].get('linkModule') or '(the only module Route; set production.linkModule when there are several)')
                                    + ' in ' + config['install'].get('environment', ENVIRONMENT)
                                    + ' when it exists at up time; otherwise rerun up after the production role')
        if (predicted is None and 'productionUrl' not in config['install'] and 'bootstrap' in config['production']
                and config['production'].get('appsDomain')):
            module, origin = link_module_candidate(config)
            if module is not None and module not in production_modules(config):
                plan['warning'] = (origin + ' names ' + module + ', which the production role does not deploy '
                                   '(production.modules, or ai_sdlc_production_modules of '
                                   'roles/production/defaults/main.yml), so no '
                                   'link is predicted: the console waits for an admitted production Route and '
                                   'a rerun of up links it')
    return plan


REPOSITORY_MANAGER_NOTICE = ('install.repositoryManager.acceptTerms: the installer accepts the Sonatype Nexus Repository '
                             'Community Edition EULA and its mandatory usage telemetry on the operator\'s behalf '
                             '(docs/operations/repository-manager.md)')
IMAGE_REGISTRY_WARNING = ('The image registry patch is cluster-wide: every image the integrated registry serves is then '
                          'streamed through the registry pods instead of redirected to object storage. down does not '
                          'revert it.')


# --- cluster access ---------------------------------------------------------

class ApiUnavailable(ValueError):
    """A read failed with a transient connectivity error (TRANSIENT_READ_ERRORS)
    after its retries: the API server is unreachable, not refusing. A wait
    that expects an outage (the reboot of a single-node control plane) treats
    it as not yet; everywhere else it is a ValueError like any failed read."""


class Cluster:
    """kubectl and helm bound to the configuration's kubeconfig and context."""

    def __init__(self, config, binaries, runner=install.run, sleep=time.sleep, clock=time.monotonic):
        if runner is install.run:
            # Reads retry in Cluster.read, bounded by the enclosing wait's
            # deadline; other reads made in a wait (auth can-i) treat a
            # failure as not yet. install.run's own read retry stays off.
            # A change whose request was not sent retries in install.run,
            # never past the enclosing wait's deadline (bounded_run).
            runner = self.bounded_run
        self.config, self.run, self.sleep, self.clock, self.binaries = config, runner, sleep, clock, binaries
        # Deadlines of the waits in progress: a read inside a wait never
        # retries past the wait's deadline.
        self.deadlines = []
        self.kubectl = [binaries['kubectl'], '--kubeconfig', config['kubeconfig'], '--context', config['context'],
                        '--request-timeout', REQUEST_TIMEOUT]
        self.helm = [binaries.get('helm', 'helm'), '--kubeconfig', config['kubeconfig'], '--kube-context', config['context']]

    def bounded_run(self, command, **options):
        """install.run without its read retry, with this cluster's sleep and
        clock, and an unsent change retried no later than the innermost
        deadline in progress (a wait's, or a caller's pushed one)."""
        limit = min(self.deadlines) if self.deadlines else None
        return install.run(command, sleep=self.sleep, clock=self.clock, retry_reads=False, retry_limit=limit, **options)

    def bound(self, config):
        """The same tools bound to another kubeconfig (the installer's). The
        copy shares this cluster's deadlines, so a read it makes inside a
        wait stays within the wait's deadline."""
        runner = install.run if self.run == self.bounded_run else self.run
        bound = Cluster(config, self.binaries, runner, self.sleep, self.clock)
        bound.deadlines = self.deadlines
        return bound

    def get(self, resource, name=None, namespace=None, selector=None, all_namespaces=False):
        """One object (None when absent) or, without a name, the items of a
        list. Only NotFound, and a resource type the cluster does not serve
        (an operator's CRD before the operator), count as absent: any other
        error (forbidden, unreachable, timeout) raises, so up never creates a
        duplicate and down never takes a failed read for a deletion."""
        command = self.kubectl + ['get', resource] + ([name] if name else []) + (['-n', namespace] if namespace else [])
        command += ['-A'] if all_namespaces else []
        command += (['-l', selector] if selector else []) + ['--ignore-not-found', '-o', 'json']
        result = self.read(command)
        if result.returncode != 0:
            error = (result.stderr or '').strip()
            if "doesn't have a resource type" in error or 'no matches for kind' in error:
                return None if name else []
            failure = (ApiUnavailable if any(marker in error.lower() for marker in TRANSIENT_READ_ERRORS)
                       else ValueError)
            raise failure('Cannot read ' + resource + (' ' + name if name else '') + ' (kubectl exit %d): %s'
                          % (result.returncode, error.splitlines()[-1] if error else 'no detail'))
        if not (result.stdout or '').strip():
            return None if name else []
        document = json.loads(result.stdout)
        return document if name else document.get('items', [])

    def read(self, command, **options):
        """Run a side-effect-free kubectl or helm command, retrying a
        transient connectivity error (TRANSIENT_READ_ERRORS) with backoff
        within READ_RETRY_SECONDS, and inside a wait never past its
        deadline; the last result is returned either way. Usable as a runner
        (read_runner) for reads made by other modules."""
        limit = min([self.clock() + READ_RETRY_SECONDS] + self.deadlines)
        for attempt in range(READ_ATTEMPTS):
            result = self.run(command, capture_output=True, check=False, **options)
            error = (result.stderr or '').lower()
            if (result.returncode == 0 or attempt == READ_ATTEMPTS - 1
                    or self.clock() + READ_BACKOFF_SECONDS[attempt] > limit
                    or not any(marker in error for marker in TRANSIENT_READ_ERRORS)):
                return result
            print('transient API error, retrying the read: ' + (result.stderr or '').strip().splitlines()[-1],
                  file=sys.stderr, flush=True)
            self.sleep(READ_BACKOFF_SECONDS[attempt])
        return result

    def read_runner(self, command, **options):
        options.pop('capture_output', None)
        if options.pop('check', False):
            raise ValueError('read_runner runs every read unchecked; check=True is not supported')
        return self.read(command, **options)

    def create(self, item):
        """kubectl create of one object. A refusal raises with kubectl's
        stderr (#1605): up creates no Secret through here (every object is a
        reviewed, Secret-free manifest), so its stderr cannot echo secret
        values; a Secret would keep the structural-only detail. A create
        refused because an admission webhook could not be called (an
        operator whose CSV just reached Succeeded while its webhook Service
        has no ready endpoint yet) is retried within WEBHOOK_UNAVAILABLE_SECONDS
        and never past the innermost wait's deadline: the API server rejected
        the request, so nothing was created and a retry cannot duplicate it."""
        meta = item.get('metadata') or {}
        what = ' '.join(filter(None, (item.get('kind', 'object'),
                                      '/'.join(filter(None, (meta.get('namespace'), meta.get('name')))))))
        safe = item.get('kind') != 'Secret'
        limit = min([self.clock() + WEBHOOK_UNAVAILABLE_SECONDS] + self.deadlines)
        while True:
            result = self.run(self.kubectl + ['create', '-f', '-'], input=json.dumps(item, sort_keys=True),
                              capture_output=True, check=False)
            if result.returncode == 0:
                return result
            stderr = result.stderr if isinstance(result.stderr, str) else ''
            if not webhook_unavailable(stderr) or self.clock() + POLL_SECONDS > limit:
                break
            print('admission webhook not serving yet, retrying the create of ' + what + ': '
                  + _last_line(stderr if safe else install._structural_stderr(stderr)), file=sys.stderr, flush=True)
            self.sleep(POLL_SECONDS)
        detail = (stderr if safe else install._structural_stderr(stderr)) or ''
        lines = [line.strip() for line in detail.strip().splitlines() if line.strip()][-install.FAILURE_DETAIL_LINES:]
        raise ValueError('Cannot create ' + what + ' (kubectl exit %d): %s' % (
            result.returncode, '\n'.join(lines)[-install.FAILURE_DETAIL_BYTES:] if lines else 'no detail'))

    def delete(self, resource, name, namespace=None):
        self.run(self.kubectl + ['delete', resource, name] + (['-n', namespace] if namespace else [])
                 + ['--ignore-not-found', '--wait=false'], capture_output=True)

    def wait(self, what, seconds, check):
        """check() returns (done, detail); raises with the last detail on timeout."""
        deadline = self.clock() + seconds
        self.deadlines.append(deadline)
        try:
            while True:
                done, detail = check()
                if done:
                    return detail
                if self.clock() >= deadline:
                    raise ValueError('Timed out after %d s waiting for %s (last state: %s)' % (seconds, what, detail))
                self.sleep(POLL_SECONDS)
        finally:
            self.deadlines.pop()

    def identity(self):
        result = self.read(self.kubectl + ['get', 'namespace', 'kube-system', '-o', 'jsonpath={.metadata.uid}'])
        if result.returncode != 0:
            error = (result.stderr or '').strip()
            raise ValueError('Cannot read the cluster identity with the configured kubeconfig and context (kubectl exit '
                             '%d): %s' % (result.returncode, error.splitlines()[-1] if error else 'no detail'))
        uid = (result.stdout or '').strip()
        if not uid:
            raise ValueError('Cannot read the cluster identity with the configured kubeconfig and context')
        groups = self.read(self.kubectl + ['api-versions'])
        if groups.returncode != 0:
            error = (groups.stderr or '').strip()
            raise ValueError('Cannot read the API groups (kubectl exit %d): %s'
                             % (groups.returncode, error.splitlines()[-1] if error else 'no detail'))
        if 'security.openshift.io/v1' not in (groups.stdout or '').split():
            raise ValueError('The selected cluster is not OpenShift (no security.openshift.io/v1 API)')
        return uid


def webhook_unavailable(stderr):
    """kubectl's stderr names an admission webhook the API server could not
    call ('failed calling webhook': no endpoints, connection refused, a
    timeout), never a webhook that answered and denied the request
    ('admission webhook ... denied the request')."""
    return 'failed calling webhook' in (stderr or '').lower()


def _last_line(text):
    lines = (text or '').strip().splitlines()
    return lines[-1] if lines else '(detail withheld)'


def record(item, action):
    meta = item['metadata']
    return dict({'kind': item['kind'], 'name': meta['name'], 'action': action},
                **({'namespace': meta['namespace']} if meta.get('namespace') else {}))


def ensure(cluster, resource, item, cluster_uid, existing=None):
    """Create item unless it (or, with existing, an equivalent object) is
    present. A present object is never changed or adopted."""
    meta = item['metadata']
    current = existing if existing is not None else cluster.get(resource, meta['name'], meta.get('namespace'))
    if current:
        owned = is_up_owned(current, cluster_uid, meta['annotations'][UP_CLUSTER_ANNOTATION])
        return record(item, 'present' if owned else 'present-not-owned')
    cluster.create(item)
    return record(item, 'created')


def plan_admin_group(cluster, config, cluster_uid):
    """Read-only, before any change: the report and the Group change up
    makes (None for none). Refuses when no Group change can make the
    identity an administrator the CI admission policies exempt, and a Group
    up did not create unless admins.adoptExisting selects it."""
    group = admin_group(config)
    admins = config.get('admins', {})
    username, groups = tekton_ci_install.whoami(cluster.read_runner, cluster.kubectl)
    if username == operator_credential.USERNAME:
        # The operator credential bootstraps; the installer service account
        # installs (exempt by --admin-user), so no Tekton CI exemption is
        # needed for the operator, which is never made a CI administrator.
        return plan_operator_admin_group(cluster, config, cluster_uid, username)
    built_in = sorted(set(groups) & set(tekton_ci_install.OPENSHIFT_ADMIN_GROUPS))
    member = _USER.fullmatch(username) is not None
    # Already covered (a built-in group, or the configured Group as whoami
    # reports it, as require_admin_identity accepts): a name up cannot list
    # is then not needed in the Group.
    if not member and not built_in and group not in groups:
        raise ValueError('The installing identity ' + json.dumps(username) + ' cannot be a Group member (its name holds '
                         'a ":" or "/") and is in none of the administrator groups (' + ', '.join(
                             tekton_ci_install.OPENSHIFT_ADMIN_GROUPS + (group,)) + '). Nothing was changed. Install as a '
                         'cluster administrator of the identity provider')
    desired = list(dict.fromkeys(([username] if member else []) + admins.get('users', [])))
    current = cluster.get(GROUP, group)
    report = {'group': group, 'username': username}
    if current is None:
        change = ('create', admin_group_object(config, desired, cluster_uid))
    elif is_up_owned(current, cluster_uid, config['cluster']):
        missing = [u for u in desired if u not in (current.get('users') or [])]
        change = ('add', missing) if missing else None
    else:
        members = list(current.get('users') or [])
        if admins.get('adoptExisting') is not True:
            raise ValueError('Group ' + group + ' exists but up did not create it (members: ' + (', '.join(members) or 'none')
                             + '). Every member would become a Tekton CI administrator. Nothing was changed. Choose '
                             'another admins.group, or set admins.adoptExisting to true to select it as it is')
        if not built_in and group not in groups and username not in members:
            raise ValueError('Group ' + group + ' (adopted, never changed by up) does not list ' + json.dumps(username)
                             + ', so the Tekton CI admission policies would deny the installer. Nothing was changed. '
                             'Add the user (' + tekton_ci_install.oc_command(config['kubeconfig'], config['context'])
                             + ' adm groups add-users ' + group + ' ' + shlex.quote(username) + ') or choose another '
                             'admins.group')
        report.update(action='adopted', adoptedMembers=members,
                      warning='Group ' + group + ' was not created by up and is used as it is: its members ('
                              + (', '.join(members) or 'none') + ') and whoever can change it are Tekton CI '
                              'administrators; up never changes it and down never deletes it')
        print('WARNING: ' + report['warning'], file=sys.stderr, flush=True)
        change = None
    return report, change


def plan_operator_admin_group(cluster, config, cluster_uid, username):
    """plan_admin_group when the operator credential runs up: the Group
    lists admins.users (people), never the operator service account."""
    group = admin_group(config)
    admins = config.get('admins', {})
    desired = list(dict.fromkeys(admins.get('users', [])))
    current = cluster.get(GROUP, group)
    report = {'group': group, 'username': username, 'operatorCredential': True}
    if current is None:
        change = ('create', admin_group_object(config, desired, cluster_uid))
    elif is_up_owned(current, cluster_uid, config['cluster']):
        missing = [u for u in desired if u not in (current.get('users') or [])]
        change = ('add', missing) if missing else None
    elif admins.get('adoptExisting') is not True:
        raise ValueError('Group ' + group + ' exists but up did not create it (members: '
                         + (', '.join(current.get('users') or []) or 'none') + '). Every member would become a Tekton CI '
                         'administrator. Nothing was changed. Choose another admins.group, or set admins.adoptExisting '
                         'to true to select it as it is')
    else:
        report.update(action='adopted', adoptedMembers=list(current.get('users') or []))
        change = None
    return report, change


def ensure_admin_group(cluster, config, cluster_uid, planned):
    """Apply the planned Group change, then wait (bounded) until the API
    server reports the identity in an administrator group. Members are added
    with a JSON patch guarded by the resourceVersion read just before it, so
    a concurrent change fails the patch instead of being overwritten."""
    report, change = planned
    group = report['group']
    if change is not None and change[0] == 'create':
        cluster.create(change[1])
        report['action'] = 'created'
        report['users'] = change[1]['users']
    elif change is not None:
        current = cluster.get(GROUP, group)
        if not is_up_owned(current, cluster_uid, config['cluster']):
            raise ValueError('Group ' + group + ' changed owner while up ran; nothing was patched. Rerun up')
        users = list(current.get('users') or [])
        added = users + [u for u in change[1] if u not in users]
        operations = [{'op': 'test', 'path': '/metadata/resourceVersion', 'value': _meta(current).get('resourceVersion')},
                      {'op': 'add' if current.get('users') is None else 'replace', 'path': '/users', 'value': added}]
        result = cluster.run(cluster.kubectl + ['patch', GROUP, group, '--type', 'json', '-p', json.dumps(operations)],
                             capture_output=True, check=False)
        if result.returncode != 0:
            raise ValueError('Group ' + group + ' changed while up added its members (the patch\'s resourceVersion test '
                             'failed); nothing was overwritten. Rerun up')
        report['action'] = 'members-added'
        report['users'] = added
    else:
        report.setdefault('action', 'present')
    if report['action'] in ('created', 'present', 'members-added') and not report.get('users', True):
        report['note'] = ('the Group up owns has no member: whoever can add one becomes a Tekton CI administrator, so '
                          'treat write access to it like cluster-admin')
    if report.get('operatorCredential'):
        # The operator is not a CI administrator: nothing to wait for.
        return report
    administrators = set(tekton_ci_install.openshift_admin_groups([group]))

    # Runs for every action (created, members-added, present, adopted): the
    # installer is passed the same kubeconfig file and context (it reads a
    # private copy of that file), so these reviews see its identity.
    streak, seen, started = [], [], cluster.clock()
    unseen_bound = min(ADMIN_GROUP_UNSEEN_SECONDS, ADMIN_GROUP_SECONDS)

    class Unseen(Exception):
        pass

    def covered():
        _, groups = tekton_ci_install.whoami(cluster.read_runner, cluster.kubectl)
        found = sorted(set(groups) & administrators)
        if found:
            seen.append(True)
        if not found:
            streak.clear()
            if not seen and cluster.clock() - started >= unseen_bound:
                raise Unseen('groups ' + ', '.join(groups))
            return False, 'groups ' + ', '.join(groups)
        streak.append(found)
        if len(streak) < ADMIN_GROUP_CONFIRMATIONS:
            return False, '%d of %d consecutive reviews show %s' % (len(streak), ADMIN_GROUP_CONFIRMATIONS, ', '.join(found))
        return True, found

    oidc = ('. The cluster may authenticate this identity without OpenShift Group objects (external OIDC): select a '
            'group of its token with admins.group (adoptExisting does not apply to token groups). Group ' + group
            + ' stays in place and up is idempotent')
    what = 'the installing identity to carry an administrator group in %d consecutive reviews' % ADMIN_GROUP_CONFIRMATIONS
    try:
        report['administratorGroups'] = cluster.wait(what, ADMIN_GROUP_SECONDS, covered)
    except Unseen as unseen:
        raise ValueError('No review showed an administrator group within %d s waiting for %s (last state: %s)%s'
                         % (unseen_bound, what, unseen, oidc)) from None
    except ValueError as error:
        if not str(error).startswith('Timed out after'):
            raise  # a failed review, not the wait: its own message stands
        if seen:
            # Some kube-apiserver already reports the Group: Group objects
            # work, one instance's token cache is still stale.
            raise ValueError(str(error) + '. Some reviews already show the Group, so the cluster resolves Group '
                             'objects but not every kube-apiserver has refreshed its token cache yet; rerun up (Group '
                             + group + ' stays in place and up is idempotent)') from None
        raise ValueError(str(error) + oidc) from None
    return report


def owned_admin_groups(cluster, cluster_uid, cluster_name):
    return [{'resource': GROUP, 'name': _meta(item)['name'], 'uid': _meta(item).get('uid')}
            for item in cluster.get(GROUP, selector=UP_LABEL + '=' + UP_LABEL_VALUE)
            if is_up_owned(item, cluster_uid, cluster_name)]


def delete_admin_group(cluster, item, cluster_uid, cluster_name):
    """Delete an owned Group only if it is still the object down listed and
    still owned: ownership re-read just before, the deletion conditioned on
    its uid (DeleteOptions preconditions)."""
    current = cluster.get(GROUP, item['name'])
    if current is None:
        return 'absent'
    if not is_up_owned(current, cluster_uid, cluster_name) or _meta(current).get('uid') != item.get('uid'):
        return 'kept (changed since the plan: not this configuration\'s Group any more)'
    options = {'kind': 'DeleteOptions', 'apiVersion': 'v1', 'preconditions': {'uid': item['uid']}}
    result = cluster.run(cluster.kubectl + ['delete', '--raw', '/apis/user.openshift.io/v1/groups/' + item['name'], '-f', '-'],
                         input=json.dumps(options), capture_output=True, check=False)
    if result.returncode == 0:
        return 'deleted'
    error = (result.stderr or '').strip()
    if 'NotFound' in error or '404' in error:
        return 'absent'
    if 'Conflict' in error or '409' in error or 'precondition' in error.lower():
        return 'kept (its uid changed since the plan: the uid precondition refused the deletion)'
    raise ValueError('Cannot delete Group ' + item['name'] + ' (kubectl exit %d): %s'
                     % (result.returncode, error.splitlines()[-1] if error else 'no detail'))


# --- installer identity (#1205) ----------------------------------------------

INSTALLER_ACCESS_SECONDS = 120


def identity_objects(config):
    """key -> (resource, unowned object) of the installer identity for this
    configuration (its production namespace and Tekton CI)."""
    return installer_identity.bootstrap_objects(installer_identity.production_namespace(config),
                                                bool(config['install'].get('tektonCI')))


def installer_identity_objects(config, cluster_uid='CLUSTER_UID'):
    """key -> (resource, owned object) of the installer identity."""
    return {key: (resource, _owned(item, cluster_uid, config['cluster']))
            for key, (resource, item) in identity_objects(config).items()}


def prepared_namespace_objects(config, cluster_uid='CLUSTER_UID'):
    """The installation's namespaces as the bootstrap tier creates them
    when absent: installation-owned (the cluster UID, so the installer
    adopts them and down deletes them as before), marked as prepared by up,
    never with up's created-by marker. Production carries no ownership: it
    is never deleted."""
    production = installer_identity.production_namespace(config)
    objects = installer_identity.prepared_namespaces(production)
    for item in objects:
        if item['metadata']['name'] != production:
            item['metadata'].setdefault('annotations', {}).update({
                OWNER_ANNOTATION: cluster_uid, installer_identity.PREPARED_ANNOTATION: installer_identity.PREPARED_BY,
                UP_CLUSTER_ANNOTATION: config['cluster']})
    return objects


def runtime_namespace_object(config, cluster_uid='CLUSTER_UID'):
    """ai-sdlc-runtime as the bootstrap tier prepares it, for the console
    route's cookie Secret with installerIdentity.mode kubeconfig (#1351)."""
    return next(item for item in prepared_namespace_objects(config, cluster_uid)
                if item['metadata']['name'] == RELEASE_NAMESPACE)


def installation_namespace(item, cluster_uid, production):
    """An existing namespace the installer identity may be bound in: this
    installation's (its cluster UID or the release's Helm metadata), the
    runtime namespace the installer labels, or the configured production
    namespace, which the installer writes in by design."""
    meta = _meta(item)
    name = meta.get('name')
    return (name == production or installer_owned(item, cluster_uid)
            or (name == RELEASE_NAMESPACE and (meta.get('labels') or {}).get('app.kubernetes.io/part-of') == 'ai-sdlc'))


def plan_installer_identity(cluster, config, cluster_uid):
    """Read-only, before any change: each namespace and object of the
    installer identity and its current state. A namespace that is not this
    installation's, or an object of that name up did not create, is refused:
    the identity would gain rights in someone else's namespace, or whoever
    owns the object could mint tokens of, or rebind, the identity."""
    production = installer_identity.production_namespace(config)
    planned = {'namespaces': [], 'objects': [], 'clusterUID': cluster_uid, 'clusterName': config['cluster'],
               'production': production}
    for item in prepared_namespace_objects(config, cluster_uid):
        name = item['metadata']['name']
        current = cluster.get('namespaces', name)
        if current is not None and not installation_namespace(current, cluster_uid, production):
            raise ValueError('Namespace ' + name + ' exists but is not this installation\'s, so the installer identity '
                             'cannot be bound in it. Nothing was changed. Remove it, or set installerIdentity.mode to '
                             'kubeconfig')
        planned['namespaces'].append((item, current))
    for key, (resource, item) in installer_identity_objects(config, cluster_uid).items():
        meta = item['metadata']
        current = cluster.get(resource, meta['name'], meta.get('namespace'))
        if current is not None and not is_up_owned(current, cluster_uid, config['cluster']):
            raise ValueError(item['kind'] + ' ' + (meta.get('namespace', '') + '/' if meta.get('namespace') else '')
                             + meta['name'] + ' exists but up did not create it, so it cannot be the installer identity '
                             '(whoever owns it could mint its tokens or change its permissions). Nothing was changed. '
                             'Remove it, or set installerIdentity.mode to kubeconfig')
        planned['objects'].append((key, resource, item, current))
    planned['stale'] = stale_installer_roles(cluster, config, cluster_uid)
    return planned


PSA_LABEL_SYNC = 'security.openshift.io/scc.podSecurityLabelSync'


def ensure_installer_identity(cluster, planned):
    """Create the absent namespaces, then what is absent of the identity;
    bring the rules and subjects of the objects up owns to this version's
    (kubectl replace, guarded by the resourceVersion read in the plan)."""
    report, namespaces = {}, {}
    for item, current in planned['namespaces']:
        name = item['metadata']['name']
        if current is None:
            cluster.create(item)
            namespaces[name] = 'created'
            continue
        namespaces[name] = 'present'
        # A namespace prepared before its Pod Security labels were (#1251):
        # OpenShift's label synchronizer owns warn and audit, and the
        # installer's server-side apply of the catalog conflicts with it. As
        # the administrator, set the labels the installer applies (only
        # restricted / latest values, as the guard permits the installer).
        # Only the namespaces the installer applies server-side with these
        # labels (CI, vulnerability intake, production); only the Pod
        # Security keys change, every other label stays as it is.
        # Production (install.ensure_production_namespace) is not the
        # installation's: only warn and audit, which the synchronizer sets, are
        # taken over; an enforce level someone chose is left as it is (the
        # installer's apply then refuses it, as before).
        wanted = {k: v for k, v in (item['metadata'].get('labels') or {}).items()
                  if k.startswith(installer_identity.POD_SECURITY_PREFIX)}
        if name == planned.get('production'):
            wanted = {k: v for k, v in wanted.items() if k.rsplit('/', 1)[1].split('-')[0] in ('warn', 'audit')}
        elif name not in installer_identity.SERVER_SIDE_POD_SECURITY_NAMESPACES:
            wanted = {}
        labels = _meta(current).get('labels') or {}
        drift = {k: v for k, v in wanted.items() if labels.get(k) != v}
        if drift:
            # Re-read right before the change (the plan read it minutes ago;
            # controllers such as the label synchronizer update it): the
            # same namespace (its UID), not one deleted and recreated
            # meanwhile, and the patch tests the fresh resourceVersion.
            fresh = cluster.get('namespaces', name)
            if fresh is None or _meta(fresh).get('uid') != _meta(current).get('uid'):
                raise ValueError('Namespace ' + name + ' was deleted or replaced since up read it; its labels were not '
                                 'changed. Rerun up')
            labels = _meta(fresh).get('labels') or {}
            drift = {k: v for k, v in wanted.items() if labels.get(k) != v}
        if drift:
            if labels.get(PSA_LABEL_SYNC) == 'true':
                # Forced synchronization: the synchronizer reapplies warn and
                # audit over any manager, so the installer's apply would
                # conflict again. The owner's choice is not changed.
                raise ValueError('Namespace ' + name + ' sets ' + PSA_LABEL_SYNC + '=true, so OpenShift keeps '
                                 'overwriting its Pod Security warn and audit labels and the installer\'s apply '
                                 'conflicts with it. Remove that label (or set it to false), then rerun up')
            ops = [{'op': 'test', 'path': '/metadata/uid', 'value': _meta(fresh).get('uid')},
                   {'op': 'test', 'path': '/metadata/resourceVersion', 'value': _meta(fresh).get('resourceVersion')}]
            if 'labels' not in _meta(fresh):
                ops.append({'op': 'add', 'path': '/metadata/labels', 'value': {}})
            ops += [{'op': 'add', 'path': '/metadata/labels/' + key.replace('~', '~0').replace('/', '~1'), 'value': value}
                    for key, value in sorted(drift.items())]
            result = cluster.run(cluster.kubectl + ['patch', 'namespace', name, '--type', 'json', '-p',
                                                    json.dumps(ops)], capture_output=True, check=False)
            if result.returncode != 0:
                # The body holds only label keys and values: stderr carries no secret.
                error = (result.stderr or '').strip()
                raise ValueError('Cannot align the Pod Security labels of namespace ' + name + ' (kubectl exit %d): %s; '
                                 'its labels were not changed. Rerun up' % (
                                     result.returncode, error.splitlines()[-1] if error else 'no detail'))
            namespaces[name] = 'present (pod security labels aligned: ' + ', '.join(sorted(drift)) + ')'
    for key, _, item, current in planned['objects']:
        if current is None:
            cluster.create(item)
            report[key] = 'created'
            continue
        drift = [field for field in ('rules', 'subjects') if field in item and current.get(field) != item[field]]
        if 'spec' in item and not _subset(item['spec'], current.get('spec')):
            drift.append('spec')
        if not drift:
            report[key] = 'present'
            continue
        desired = copy.deepcopy(item)
        if _meta(current).get('resourceVersion'):
            desired['metadata']['resourceVersion'] = _meta(current)['resourceVersion']
        cluster.run(cluster.kubectl + ['replace', '-f', '-'], input=json.dumps(desired, sort_keys=True), capture_output=True)
        report[key] = 'updated (' + ', '.join(drift) + ')'
    report['namespaces'] = namespaces
    if planned.get('stale'):
        # After the new bindings exist: what the identity held in a namespace
        # it is no longer bound in.
        report['staleRemoved'] = delete_installer_identity(cluster, planned['stale'], planned['clusterUID'],
                                                           planned['clusterName'])
    return report


def _subset(desired, current):
    """Whether current holds every field of desired with the same value;
    fields the API server defaults (matchPolicy, scope) are ignored."""
    if isinstance(desired, dict):
        return isinstance(current, dict) and all(_subset(v, current.get(k)) for k, v in desired.items())
    if isinstance(desired, list):
        return isinstance(current, list) and len(desired) == len(current) and all(
            _subset(d, c) for d, c in zip(desired, current))
    return desired == current


def stale_installer_roles(cluster, config, cluster_uid):
    """Up-owned RoleBindings and Roles of the installer identity in a
    namespace this configuration no longer binds it in (for example the
    previous production namespace after install.environment changed), in
    deletion order: bindings first."""
    expected = {(item['kind'], item['metadata'].get('namespace'), item['metadata']['name'])
                for _, item in identity_objects(config).values()}
    names = {installer_identity.NAME, installer_identity.LOCAL_ROLE}
    found = []
    for resource, kind in (('rolebindings.' + installer_identity.RBAC, 'RoleBinding'),
                           ('roles.' + installer_identity.RBAC, 'Role')):
        for item in cluster.get(resource, selector=UP_LABEL + '=' + UP_LABEL_VALUE, all_namespaces=True):
            meta = _meta(item)
            if (meta.get('name') in names and meta.get('namespace')
                    and (kind, meta['namespace'], meta['name']) not in expected
                    and is_up_owned(item, cluster_uid, config['cluster'])):
                found.append({'resource': resource, 'name': meta['name'], 'namespace': meta['namespace']})
    return found


def access_checks(config, report):
    """(check, changed) per binding of the identity: one kubectl auth can-i
    each, as the service account, for a verb only that binding grants."""
    changed = lambda *keys: any(report.get(key) != 'present' for key in keys)
    checks = [(['create', 'validatingadmissionpolicies.admissionregistration.k8s.io'],
               changed('clusterRole', 'clusterRoleBinding'))]
    production = installer_identity.production_namespace(config)
    local = installer_identity.local_rules(production)
    for namespace in installer_identity.bound_namespaces(production):
        checks.append((['create', 'configmaps', '-n', namespace],
                       changed('namespacedClusterRole', 'roleBinding:' + namespace)
                       or (report.get('namespaces') or {}).get(namespace) == 'created'))
        if namespace in local:
            checks.append((['create', 'secrets', '-n', namespace],
                           changed('localRole:' + namespace, 'localRoleBinding:' + namespace)))
    for key, namespace, _, rules in installer_identity.EXTERNAL_ROLES:
        if key + 'Role' not in report:
            continue
        groups, resources, verbs, names, _ = rules[-1]
        # kubectl auth can-i reads TYPE/NAME: a subresource (pods/portforward)
        # must go as --subresource, or it checks a pod named portforward and
        # never passes (#1248).
        resource, _, subresource = resources[0].partition('/')
        checks.append(([verbs[0], resource + ('/' + names[0] if names else '')]
                       + (['--subresource', subresource] if subresource else []) + ['-n', namespace],
                       changed(key + 'Role', key + 'RoleBinding')))
    return checks


def guard_report_changed(report):
    return any(v != 'present' for k, v in report.items() if k.startswith('guardPolicy'))


def wait_installer_access(cluster, checks, guards=False, guards_changed=False):
    """With the installer's kubeconfig: its RBAC is in effect, every
    binding (checks: access_checks), and with guards every guard policy
    denies it (installer_identity.guard_checks: a server-side dry run the
    policy must refuse by name). Each kube-apiserver has its own RBAC and
    policy caches, so after a binding or policy was just created or changed
    every check must pass ADMIN_GROUP_CONFIRMATIONS consecutive times. The
    installer never runs before its guards are in effect."""
    needed = ADMIN_GROUP_CONFIRMATIONS if guards_changed or any(changed for _, changed in checks) else 1
    streak = []

    def allowed():
        for check, _ in checks:
            result = cluster.run(cluster.kubectl + ['auth', 'can-i'] + check, capture_output=True, check=False)
            if (result.stdout or '').strip() != 'yes':
                streak.clear()
                return False, 'not yet allowed: ' + ' '.join(check) + ' (kubectl auth can-i exit %d)' % result.returncode
        for arguments, document, policy in installer_identity.guard_checks() if guards else ():
            result = cluster.run(cluster.kubectl + arguments, capture_output=True, check=False,
                                 **({'input': document} if document is not None else {}))
            if result.returncode == 0 or policy not in (result.stderr or ''):
                streak.clear()
                return False, 'guard policy ' + policy + ' does not deny the installer yet (dry run exit %d)' % result.returncode
        streak.append(True)
        return len(streak) >= needed, '%d of %d consecutive checks passed' % (len(streak), needed)

    return cluster.wait('the installer identity\'s roles and guard policies to take effect', INSTALLER_ACCESS_SECONDS,
                        allowed)


def owned_installer_identity(cluster, config, cluster_uid):
    """The installer identity's objects up created, in deletion order."""
    objects, found = identity_objects(config), []
    for key in installer_identity.teardown_order(objects):
        resource, item = objects[key]
        meta = item['metadata']
        current = cluster.get(resource, meta['name'], meta.get('namespace'))
        if current is not None and is_up_owned(current, cluster_uid, config['cluster']):
            found.append((installer_identity.TEARDOWN_KINDS.index(item['kind']),
                          dict({'resource': resource, 'name': meta['name']},
                               **({'namespace': meta['namespace']} if meta.get('namespace') else {}))))
    # A namespace an earlier configuration bound it in (install.environment
    # changed): its RoleBinding and Role go too.
    for stale in stale_installer_roles(cluster, config, cluster_uid):
        kind = 'RoleBinding' if stale['resource'].startswith('rolebindings.') else 'Role'
        found.append((installer_identity.TEARDOWN_KINDS.index(kind), stale))
    return [entry for _, entry in sorted(found, key=lambda pair: pair[0])]


def delete_installer_identity(cluster, items, cluster_uid, cluster_name):
    """Delete each listed object that is still up's (ownership re-read just
    before)."""
    results = {}
    for item in items:
        label = item['resource'] + ' ' + (item['namespace'] + '/' if item.get('namespace') else '') + item['name']
        current = cluster.get(item['resource'], item['name'], item.get('namespace'))
        if current is None:
            results[label] = 'absent'
        elif not is_up_owned(current, cluster_uid, cluster_name):
            results[label] = 'kept (changed since the plan: not this configuration\'s any more)'
        else:
            cluster.delete(item['resource'], item['name'], item.get('namespace'))
            results[label] = 'deleted'
    return results


def installer_session(cluster, config):
    return installer_identity.Session(cluster.run, cluster.kubectl, config['context'], token_seconds(config))


def restore_state_kubeconfig(config):
    """The installer keeps a private copy of the kubeconfig it was given in
    its state directory (the production role and ./install.sh console read
    it). After the install tier that copy names the removed token file, so
    it becomes the configured kubeconfig again, as before #1205: no
    installer token outlives the run."""
    state = install.state_dir(config['cluster'])
    target = state / 'kubeconfig'
    if state.is_dir() and not state.is_symlink() and (target.exists() or target.is_symlink()):
        openshift_install.private_copy(Path(config['kubeconfig']), target)


def recover_previous_session(config):
    """What a previous run killed before its cleanup (SIGKILL, power loss)
    left behind: the state kubeconfig copy naming a session token file that
    no longer exists becomes the configured kubeconfig again, and session
    directories of this user whose process is gone are removed. The copy is
    only parsed when it is JSON (a session kubeconfig is; the configured
    kubeconfig copied there is left alone). Returns what it did."""
    done = {}
    target = install.state_dir(config['cluster']) / 'kubeconfig'
    try:
        document = json.loads(target.read_text()) if target.is_file() and not target.is_symlink() else None
    except (OSError, ValueError):
        document = None
    token_files = [((user or {}).get('user') or {}).get('tokenFile') for user in
                   (document.get('users') or [] if isinstance(document, dict) else [])]
    stale = [t for t in token_files if isinstance(t, str) and Path(t).parent.name.startswith(installer_identity.SESSION_PREFIX)
             and not Path(t).exists()]
    if stale:
        restore_state_kubeconfig(config)
        done['stateKubeconfig'] = 'restored (it named a removed installer token file)'
    removed = installer_identity.sweep_stale_sessions()
    if removed:
        done['staleSessions'] = removed
    if done:
        print(json.dumps({'recovered': done}, indent=2), file=sys.stderr, flush=True)
    return done


def record_installed_by(config, cluster_uid, identity):
    """The installing identity in the installer's ownership record
    (installedBy); the record's cluster and context fields are unchanged."""
    marker = install.state_dir(config['cluster']) / openshift_install.MARKER
    try:
        record = json.loads(marker.read_text())
    except (OSError, ValueError):
        return None
    if not isinstance(record, dict) or record.get('clusterUID') != cluster_uid:
        return None
    record['installedBy'] = identity
    temporary = marker.with_name('.' + marker.name + '.new')
    temporary.write_text(json.dumps(record, sort_keys=True) + '\n')
    os.replace(temporary, marker)
    return identity


def installing_identity(cluster, config, report):
    if service_account_mode(config):
        return {'mode': 'serviceaccount', 'username': installer_identity.USERNAME}
    username = (report.get('adminGroup') or {}).get('username')
    if username is None:
        try:
            username = tekton_ci_install.whoami(cluster.read_runner, cluster.kubectl)[0]
        except ValueError:
            username = None
    return dict({'mode': 'kubeconfig', 'context': config['context']}, **({'username': username} if username else {}))


def installer_identity_status(cluster, config, cluster_uid, recorded):
    objects = {}
    for key, (resource, item) in identity_objects(config).items():
        meta = item['metadata']
        current = cluster.get(resource, meta['name'], meta.get('namespace'))
        objects[key] = ('absent' if current is None else 'present' if is_up_owned(current, cluster_uid, config['cluster'])
                        else 'present-not-owned')
    report = {'mode': installer_mode(config), 'objects': objects}
    if service_account_mode(config):
        report['username'] = installer_identity.USERNAME
    if recorded is not None and recorded.get('clusterUID') == cluster_uid and recorded.get('installedBy'):
        report['installedBy'] = recorded['installedBy']
    return report


def approve_command(namespace, name):
    """The command an administrator runs to approve a reviewed InstallPlan."""
    return ('oc patch ' + INSTALL_PLAN + ' ' + shlex.quote(sanitized(name, 253)) + ' -n '
            + shlex.quote(sanitized(namespace, 253)) + ' --type merge -p \'{"spec":{"approved":true}}\'')


def _names(items):
    """CSV or plan names for a message, sanitized."""
    return ', '.join(sanitized(item, 253) for item in items) or 'nothing'


def install_plan_ref(current):
    """The namespace and name of the InstallPlan a Subscription's status refers to, or None."""
    status = (current or {}).get('status') or {}
    ref = status.get('installPlanRef') or {}
    name = ref.get('name') or (status.get('installplan') or {}).get('name')
    namespace = ref.get('namespace') or _meta(current).get('namespace')
    return (namespace, name) if name else None


def pending_install_plan(cluster, current):
    """The unapproved InstallPlan the Subscription waits on: {'name',
    'namespace', 'csvs'}, or None."""
    ref = install_plan_ref(current)
    if ref is None or ref[0] != _meta(current).get('namespace'):
        return None
    plan = cluster.get(INSTALL_PLAN, ref[1], ref[0])
    spec = (plan or {}).get('spec') or {}
    if plan is None or spec.get('approved') is not False:
        return None
    return {'namespace': ref[0], 'name': ref[1], 'csvs': list(spec.get('clusterServiceVersionNames') or [])}


def expected_csv(current):
    """The one CSV up approves for a Subscription it created (#1394): its
    spec.startingCSV when set, otherwise the CSV OLM resolved from the
    channel head at install time (status.currentCSV)."""
    return ((current.get('spec') or {}).get('startingCSV')
            or ((current.get('status') or {}).get('currentCSV')))


def initial_install_plan(cluster, current, cluster_uid, cluster_name, package, switched=False):
    """Only for a Subscription of package that up created (is_up_owned),
    with Manual approval (an explicit opt-in) and no installed CSV yet:
    approve exactly its first InstallPlan, only when the plan installs
    exactly the expected CSV (expected_csv) and nothing else (in a shared
    namespace such as openshift-operators one InstallPlan can carry other
    Subscriptions' upgrades). The approval is a JSON patch that tests the
    plan's CSV list and approved false first. An InstallPlan of an upgrade
    (an installed CSV exists) is never approved: it waits for an operator.
    Before OLM resolves currentCSV, or when the plan changed under the
    approval, nothing is approved and the caller's wait reads again
    (bounded by timeouts.operatorSeconds). The kube-apiserver reports a
    failed test operation only as a generic 422 ("the server rejected our
    request due to an error in our request"), so a refused patch is judged
    by re-reading the plan, never by its message. A re-read that finds the
    plan approved with the expected CSV — the patch landed and only its
    answer was lost — records the approval as this run's, not as external.
    switched: this run changed the owned Subscription from Manual to
    Automatic (converge_approval); OLM does not approve the Manual first
    plan generated before, so up approves it with the same guards.
    Returns the approval record, or None."""
    spec, status = current.get('spec') or {}, current.get('status') or {}
    if not is_up_owned(current, cluster_uid, cluster_name) or spec.get('name') != package:
        return None
    if (spec.get('installPlanApproval') != 'Manual' and not switched) or status.get('installedCSV'):
        return None
    plan = pending_install_plan(cluster, current)
    expected = expected_csv(current)
    if plan is None or not expected:
        return None
    subscription = sanitized(_meta(current)['namespace'], 253) + '/' + sanitized(_meta(current)['name'], 253)
    where = sanitized(plan['namespace'], 253) + '/' + sanitized(plan['name'], 253)
    if plan['csvs'] != [expected]:
        raise ValueError('InstallPlan ' + where + ' of Subscription ' + subscription + ' installs ' + _names(plan['csvs'])
                         + ', not exactly ' + _names([expected]) + '; up approves only that one CSV and approved no '
                         'InstallPlan (what this run created or changed stays for a rerun). Review the plan (oc get '
                         + INSTALL_PLAN + ' ' + shlex.quote(sanitized(plan['name'], 253)) + ' -n '
                         + shlex.quote(sanitized(plan['namespace'], 253)) + ' -o yaml) and approve it yourself ('
                         + approve_command(plan['namespace'], plan['name']) + '), or set operators.*.startingCSV, then '
                         'rerun up')
    operations = [{'op': 'test', 'path': '/spec/clusterServiceVersionNames', 'value': [expected]},
                  {'op': 'test', 'path': '/spec/approved', 'value': False},
                  {'op': 'replace', 'path': '/spec/approved', 'value': True}]
    result = cluster.run(cluster.kubectl + ['patch', INSTALL_PLAN, plan['name'], '-n', plan['namespace'], '--type', 'json',
                                            '-p', json.dumps(operations, sort_keys=True)], capture_output=True, check=False)
    if result.returncode != 0:
        error = (result.stderr or '').strip().splitlines()
        fresh = cluster.get(INSTALL_PLAN, plan['name'], plan['namespace'])
        spec = (fresh or {}).get('spec') or {}
        csvs = list(spec.get('clusterServiceVersionNames') or [])
        landed = fresh is not None and csvs == [expected] and spec.get('approved') is True
        if not landed:
            if fresh is None or csvs != [expected] or spec.get('approved') is not False:
                # The plan changed under the patch (gone, approved, or
                # carrying other CSVs): the refusal is judged a race, never
                # by kubectl's message.
                logging.getLogger(__name__).debug(
                    'The approval patch of InstallPlan %s was refused (kubectl exit %d: %s) and the re-read '
                    'plan changed; judged a race, nothing is raised',
                    where, result.returncode, sanitized(error[-1]) if error else 'no detail')
                return None
            raise ValueError('Cannot approve InstallPlan ' + where + ' (kubectl exit %d): %s'
                             % (result.returncode, sanitized(error[-1]) if error else 'no detail'))
        # The patch landed although kubectl exited non-zero — its answer was
        # lost (or another actor approved the same plan first). The approval
        # is recorded below as this run's, not as an external one.
    print('Approved InstallPlan ' + where + ' of Subscription ' + subscription + ' (' + _names([expected]) + '); later '
          'upgrades wait for an operator to approve them', file=sys.stderr, flush=True)
    return {'name': plan['name'], 'namespace': plan['namespace'], 'csv': expected, 'action': 'approved'}


def approved_upgrade(cluster, current):
    """The CSV of an approved upgrade still being installed (status.currentCSV
    differs from installedCSV and the referenced InstallPlan is approved), or
    None. A Failed plan is refused."""
    status = current.get('status') or {}
    target, installed = status.get('currentCSV'), status.get('installedCSV')
    ref = install_plan_ref(current)
    if not target or not installed or target == installed or ref is None or ref[0] != _meta(current).get('namespace'):
        return None
    plan = cluster.get(INSTALL_PLAN, ref[1], ref[0])
    if plan is None or ((plan.get('spec') or {}).get('approved') is not True):
        return None
    if ((plan.get('status') or {}).get('phase')) == 'Failed':
        raise ValueError('InstallPlan ' + sanitized(ref[0], 253) + '/' + sanitized(ref[1], 253) + ' of the upgrade to '
                         + sanitized(target, 253) + ' failed; inspect it (oc get ' + INSTALL_PLAN + ' -n '
                         + shlex.quote(sanitized(ref[0], 253)) + ' ' + shlex.quote(sanitized(ref[1], 253)) + ' -o yaml)')
    return target


def upgrade_pending(cluster, current):
    """An installed operator's InstallPlan that waits for approval (a later
    upgrade under Manual approval), or None."""
    if not ((current.get('status') or {}).get('installedCSV')):
        return None
    plan = pending_install_plan(cluster, current)
    if plan is None:
        return None
    return dict(plan, approve=approve_command(plan['namespace'], plan['name']))


def converge_approval(cluster, current, configured):
    """An owned Subscription follows an explicitly configured
    operators.*.installPlanApproval (configured None: not set, nothing
    changes; an earlier Subscription keeps its approval). A merge patch of
    spec.installPlanApproval only; nothing is installed or removed. Never
    called for a Subscription up did not create. Returns the change, or None."""
    have = (current.get('spec') or {}).get('installPlanApproval') or 'Automatic'
    if configured is None or have == configured:
        return None
    meta = _meta(current)
    cluster.run(cluster.kubectl + ['patch', SUBSCRIPTION, meta['name'], '-n', meta['namespace'], '--type', 'merge', '-p',
                                   json.dumps({'spec': {'installPlanApproval': configured}}, sort_keys=True)],
                capture_output=True)
    current.setdefault('spec', {})['installPlanApproval'] = configured
    print('Changed installPlanApproval of Subscription ' + sanitized(meta['namespace'], 253) + '/'
          + sanitized(meta['name'], 253) + ' (created by up) from ' + sanitized(have, 16) + ' to ' + configured
          + ' (operators.*.installPlanApproval)', file=sys.stderr, flush=True)
    return {'from': have, 'to': configured}


def manual_approval_scope(cluster, subscription, cluster_uid, cluster_name):
    """For a Manual owned Subscription: OLM generates every InstallPlan of
    its namespace as Manual while any Subscription there is Manual, so in a
    namespace shared with other Subscriptions (openshift-operators always
    is) their upgrades wait for approval too. Returns the warning (printed),
    or None."""
    if (subscription.get('spec') or {}).get('installPlanApproval') != 'Manual':
        return None
    namespace = _meta(subscription)['namespace']
    others = [item for item in cluster.get(SUBSCRIPTION, namespace=namespace)
              if not is_up_owned(item, cluster_uid, cluster_name)]
    if namespace != OPERATORS_NAMESPACE and not others:
        return None
    warning = ('installPlanApproval Manual on Subscription ' + namespace + '/' + _meta(subscription)['name'] + ': OLM '
               'generates every InstallPlan in namespace ' + namespace + ' as Manual while it is there, so the %d other '
               'Subscription(s) of that namespace, and any added later, wait for an administrator to approve their '
               'installs and upgrades too (docs/operations/openshift.md#operator-upgrades-installplan-approval)'
               % len(others))
    print('WARNING: ' + warning, file=sys.stderr, flush=True)
    return warning


def wait_csv(cluster, subscription, seconds, owner=None, report=None):
    """Wait for the Subscription's CSV to succeed. owner (cluster UID,
    cluster name, package) for a Subscription up created: its first
    InstallPlan is approved when it installs exactly the expected CSV
    (initial_install_plan). The approval and any pending upgrade are
    recorded in report."""
    namespace, name = subscription['metadata']['namespace'], subscription['metadata']['name']
    report = {} if report is None else report

    def check():
        current = cluster.get(SUBSCRIPTION, name, namespace) or {}
        status = current.get('status') or {}
        failed = [c for c in status.get('conditions') or []
                  if c.get('type') == 'ResolutionFailed' and c.get('status') == 'True']
        if failed:
            raise ValueError('OLM cannot resolve Subscription ' + namespace + '/' + name + ': '
                             + sanitized(failed[0].get('message') or failed[0].get('reason') or 'ResolutionFailed')
                             + '. Check the channel and source with oc get packagemanifest ' + name)
        csv = status.get('installedCSV')
        if not csv:
            if current and owner is not None:
                switched = (report.get('installPlanApproval') or {}).get('from') == 'Manual'
                approval = initial_install_plan(cluster, current, *owner, switched=switched)
                if approval is not None:
                    report['installPlan'] = approval
            if current and 'installPlan' not in report:
                plan = pending_install_plan(cluster, current)
                if plan is not None:
                    manual = (current.get('spec') or {}).get('installPlanApproval') == 'Manual'
                    if owner is None:
                        hint = ('; up did not create this Subscription, so an administrator approves it ('
                                + approve_command(plan['namespace'], plan['name']) + ')')
                    elif manual:
                        hint = ''
                    else:
                        # Automatic, but the plan was generated as Manual. When
                        # this run switched the Subscription from Manual
                        # (switched), the plan simply predates the switch;
                        # otherwise another Manual Subscription of the
                        # namespace, or an interrupted earlier switch (L-C).
                        cause = ('this run switched this Subscription from Manual after the plan was generated'
                                 if switched else
                                 'another Subscription of namespace ' + sanitized(plan['namespace'], 253)
                                 + ' is Manual, or an earlier switch from Manual was interrupted')
                        hint = ('; the Subscription is Automatic but this plan was generated as Manual (' + cause
                                + '). up approves it only in the run that switches this Subscription from Manual; '
                                'review it and approve it ('
                                + approve_command(plan['namespace'], plan['name']) + '), or rerun up with '
                                'installPlanApproval Manual so up approves exactly the expected CSV')
                    return False, ('subscription state ' + sanitized(status.get('state') or 'unknown', 64) + ': InstallPlan '
                                   + sanitized(plan['namespace'], 253) + '/' + sanitized(plan['name'], 253) + ' ('
                                   + _names(plan['csvs']) + ') awaits approval' + hint)
            return False, 'subscription state ' + sanitized(status.get('state') or 'unknown', 64)
        phase = ((cluster.get(CSV, csv, namespace) or {}).get('status') or {}).get('phase') or 'unknown'
        if phase == 'Failed':
            raise ValueError('ClusterServiceVersion ' + namespace + '/' + sanitized(csv, 253) + ' failed to install')
        if phase == 'Succeeded':
            upgrading = approved_upgrade(cluster, current)
            if upgrading is not None:
                # An approved upgrade (an administrator approved its plan):
                # wait until installedCSV is the new CSV and it succeeds.
                return False, ('ClusterServiceVersion ' + sanitized(csv, 253) + ' phase Succeeded; upgrade to '
                               + sanitized(upgrading, 253) + ' approved, waiting for it to be installed')
            pending = upgrade_pending(cluster, current)
            if pending is not None:
                report['upgradePending'] = pending
                print('NOTICE: Subscription ' + namespace + '/' + name + ' has an operator upgrade waiting for approval: '
                      'InstallPlan ' + sanitized(pending['namespace'], 253) + '/' + sanitized(pending['name'], 253) + ' ('
                      + _names(pending['csvs']) + '). up never approves upgrades; review it and approve with: '
                      + pending['approve'], file=sys.stderr, flush=True)
        return phase == 'Succeeded', 'ClusterServiceVersion ' + sanitized(csv, 253) + ' phase ' + sanitized(phase, 32)

    return cluster.wait('the ' + name + ' operator', seconds, check)


def refuse_failed_preinstalled_csv(cluster, config, cluster_uid):
    """Read-only, before any change: with no Subscription of the sandboxed
    containers package, a CSV of it in phase Failed while none of the
    package's CSVs has succeeded is refused (the same rule
    wait_preinstalled_csv applies while up waits, and ensure_sandbox would
    apply after the Pipelines step)."""
    if package_subscriptions(cluster, OSC_PACKAGE):
        return
    phases = sorted(((c.get('status') or {}).get('phase') or 'unknown', _meta(c).get('name', ''))
                    for c in package_csvs(cluster, OSC_PACKAGE, OSC_NAMESPACE))
    failed = sorted(name for phase, name in phases if phase == 'Failed')
    if failed and not any(phase == 'Succeeded' for phase, _ in phases):
        raise ValueError('The preinstalled ClusterServiceVersion ' + OSC_NAMESPACE + '/' + sanitized(failed[0], 253)
                         + ' failed to install; fix the operator, then rerun up. Nothing was changed')


def wait_preinstalled_csv(cluster, package, namespace, seconds):
    """A preinstalled operator (a CSV without Subscription): wait for a CSV
    of the package in phase Succeeded; one in phase Failed is refused."""
    def check():
        csvs = package_csvs(cluster, package, namespace)
        phases = {_meta(c).get('name'): ((c.get('status') or {}).get('phase') or 'unknown') for c in csvs}
        done = sorted(name for name, phase in phases.items() if phase == 'Succeeded')
        if done:
            return True, 'ClusterServiceVersion ' + sanitized(done[0], 253) + ' phase Succeeded'
        failed = sorted(name for name, phase in phases.items() if phase == 'Failed')
        if failed:
            # A Failed CSV while none succeeded (as
            # refuse_failed_preinstalled_csv): refused, also while another
            # CSV of the package still installs.
            raise ValueError('The preinstalled ClusterServiceVersion ' + namespace + '/' + sanitized(failed[0], 253)
                             + ' failed to install; fix the operator, then rerun up')
        return False, '; '.join('ClusterServiceVersion %s phase %s' % (sanitized(n, 253), sanitized(p, 32))
                                for n, p in sorted(phases.items())) or 'no ClusterServiceVersion'

    return cluster.wait('the preinstalled ' + package + ' operator', seconds, check)


def tekton_config_ready(cluster, current=None):
    if current is None:
        current = cluster.get(tekton_ci_install.TEKTON_CONFIG, tekton_ci_install.TEKTON_CONFIG_NAME)
    if current is None:
        return False, 'TektonConfig config absent'
    ready = [c for c in (current.get('status') or {}).get('conditions') or [] if c.get('type') == 'Ready']
    return (bool(ready and ready[0].get('status') == 'True'),
            'TektonConfig Ready ' + (sanitized(ready[0].get('status'), 16) if ready else 'unknown'))


def sanitized(text, limit=STATUS_MESSAGE_CHARS):
    """A status message for an error: printable characters only, whitespace
    collapsed, at most limit characters."""
    text = ' '.join(''.join(ch if ch.isprintable() else ' ' for ch in str(text or '')).split())
    return text if len(text) <= limit else text[:limit - 3] + '...'


def _failing_conditions(item):
    return [c for c in ((item or {}).get('status') or {}).get('conditions') or []
            if isinstance(c, dict) and c.get('status') != 'True']


def _condition_text(c):
    return (sanitized(c.get('type'), 64) + ' ' + sanitized(c.get('status'), 16) + ': '
            + sanitized(c.get('message') or c.get('reason') or 'no message'))


def tekton_components_detail(cluster):
    """Read-only, best effort, for a TektonConfig that is not Ready: the
    failing conditions of TektonConfig config and TektonAddon addon, and
    the TektonInstallerSets that are not ready, each message sanitized and
    bounded (STATUS_MESSAGE_CHARS, STATUS_DETAIL_ITEMS per kind). A failed
    read is left out, never raised."""
    parts = []

    def read(*args, **kwargs):
        try:
            return cluster.get(*args, **kwargs)
        except ValueError:
            return None

    config = read(tekton_ci_install.TEKTON_CONFIG, tekton_ci_install.TEKTON_CONFIG_NAME)
    parts += ['TektonConfig ' + tekton_ci_install.TEKTON_CONFIG_NAME + ' ' + _condition_text(c)
              for c in _failing_conditions(config)[:STATUS_DETAIL_ITEMS]]
    addon = read(TEKTON_ADDON, 'addon')
    parts += ['TektonAddon addon ' + _condition_text(c) for c in _failing_conditions(addon)[:STATUS_DETAIL_ITEMS]]
    sets = read(TEKTON_INSTALLER_SET) or []
    failing = [(sanitized(_meta(item).get('name'), 128), c) for item in sorted(sets, key=lambda i: _meta(i).get('name', ''))
               for c in _failing_conditions(item) if c.get('type') == 'Ready']
    parts += ['TektonInstallerSet ' + name + ' ' + _condition_text(c) for name, c in failing[:STATUS_DETAIL_ITEMS]]
    if len(failing) > STATUS_DETAIL_ITEMS:
        parts.append('%d more TektonInstallerSets not ready' % (len(failing) - STATUS_DETAIL_ITEMS))
    return parts


def configures_pipelines(config):
    """install.configureOpenShiftPipelines with Tekton CI: the administrator
    opted into the reviewed, cluster-wide TektonConfig patch."""
    return bool(config['install'].get('tektonCI') and config['install'].get('configureOpenShiftPipelines'))


def templates_blocking(cluster, current):
    """The #1394 deadlock: TektonConfig not Ready, the templates addon on,
    and a refused pipelines template installer set."""
    return (current is not None and tekton_ci_install.addon_params(current).get('pipelineTemplates') != 'false'
            and tekton_ci_install.templates_addon_failing(cluster.run, cluster.kubectl, current))


def early_tekton_config_patch(cluster, config, report):
    """installerIdentity.mode serviceaccount with
    install.configureOpenShiftPipelines, only in the #1394 deadlock
    (templates_blocking): the Tekton minimum version is refused first, then
    the reviewed patch is applied as the bootstrap tier would
    (configure_openshift_pipelines: refused while the operator is not ready,
    then waits for the reconcile), before the readiness wait. In kubeconfig
    mode the installer applies the patch after its own preflights, so up
    never patches early there."""
    version = tekton_ci_install.pipelines_version_gap(cluster.run, cluster.kubectl)
    if version:
        raise ValueError('The installed OpenShift Pipelines is too old: ' + version
                         + '; choose a newer operators.pipelines.channel')
    print('TektonConfig config is not Ready because the pipelines templates addon is refused: applying the reviewed '
          'TektonConfig patch now (install.configureOpenShiftPipelines). ' + tekton_ci_install.TEKTON_CONFIG_WARNING,
          file=sys.stderr, flush=True)
    try:
        result = tekton_ci_install.configure_openshift_pipelines(cluster.run, cluster.kubectl, sleep=cluster.sleep)
    except ValueError as error:
        # up may already have created or changed objects in this run (L3).
        raise ValueError(str(error).replace('nothing was changed', 'the TektonConfig was not changed')) from None
    report['tektonConfigPatch'] = dict(result, when='before the readiness wait: the pipelines templates addon blocked '
                                                    'TektonConfig (#1394)')


def wait_tekton_config(cluster, config, seconds, report):
    """Wait for TektonConfig config to be Ready (early_tekton_config_patch
    first in the #1394 deadlock, when allowed). On timeout the error names
    the failing components and, in that deadlock, the administrator command."""
    early = configures_pipelines(config) and service_account_mode(config)

    def check():
        current = cluster.get(tekton_ci_install.TEKTON_CONFIG, tekton_ci_install.TEKTON_CONFIG_NAME)
        ready, detail = tekton_config_ready(cluster, current)
        if not ready and early and 'tektonConfigPatch' not in report and templates_blocking(cluster, current):
            early_tekton_config_patch(cluster, config, report)
        return ready, detail

    try:
        return cluster.wait('TektonConfig config to be Ready', seconds, check)
    except ValueError as error:
        if not str(error).startswith('Timed out'):
            raise
        details = tekton_components_detail(cluster)
        hint, current = '', None
        try:
            current = cluster.get(tekton_ci_install.TEKTON_CONFIG, tekton_ci_install.TEKTON_CONFIG_NAME)
        except ValueError:
            pass
        if templates_blocking(cluster, current):
            hint = ('. The pipelines templates addon is refused (OpenShift Pipelines 1.25 templates need resolver params, '
                    'which the reviewed enable-api-fields stable refuses). Apply the reviewed patch as a cluster '
                    'administrator: ' + tekton_ci_install.tekton_config_command(
                        None, config.get('kubeconfig'), config.get('context'),
                        tekton_ci_install.current_addon_params(current))
                    + ('' if early else ' (with installerIdentity.mode serviceaccount and '
                       'install.configureOpenShiftPipelines, up applies it itself)')
                    + '. ' + tekton_ci_install.TEKTON_CONFIG_WARNING)
        raise ValueError(str(error) + ('; failing components: ' + '; '.join(details) if details else '') + hint) from None


def operator_gaps(cluster):
    return [g for g in tekton_ci_install.openshift_pipelines_gaps(cluster.run, cluster.kubectl)
            if g.startswith(('CRD ', 'deployment '))]


def package_subscriptions(cluster, package):
    """Every Subscription of an OLM package, in any namespace and under any name."""
    return [item for item in cluster.get(SUBSCRIPTION, all_namespaces=True)
            if (item.get('spec') or {}).get('name') == package]


def package_csvs(cluster, package, namespace):
    return [item for item in cluster.get(CSV, namespace=namespace) if _meta(item).get('name', '').startswith(package + '.')]


def split_owned(items, cluster_uid, cluster_name):
    ours = [i for i in items if is_up_owned(i, cluster_uid, cluster_name)]
    return ours, [i for i in items if not is_up_owned(i, cluster_uid, cluster_name)]


def as_subscription(item):
    return {'kind': 'Subscription', 'metadata': _meta(item)}


def ensure_pipelines(cluster, config, cluster_uid, objects):
    """Subscribe only when no trace of an OpenShift Pipelines installation
    exists: no Subscription of the package (any name, any namespace), no
    TektonConfig config, no operator CSV and no ready Tekton."""
    limits = timeouts(config)
    subscription = objects.get('pipelinesSubscription')
    ours, others = split_owned(package_subscriptions(cluster, PIPELINES_PACKAGE), cluster_uid, config['cluster'])
    configured = config.get('operators', {}).get('pipelines', {}).get('installPlanApproval')
    owner = (cluster_uid, config['cluster'], PIPELINES_PACKAGE)
    target, owned = None, False
    if ours or others:
        target = (ours or others)[0]
        report = record(as_subscription(target), 'present' if ours else 'present-not-owned')
        owned = bool(ours)
        if ours:
            # Owned: an explicitly configured approval applies also with
            # operators.pipelines.install false (no creation manifest).
            change = converge_approval(cluster, target, configured)
            if change is not None:
                report['installPlanApproval'] = change
    elif (cluster.get(tekton_ci_install.TEKTON_CONFIG, tekton_ci_install.TEKTON_CONFIG_NAME) is not None
          or package_csvs(cluster, PIPELINES_PACKAGE, OPERATORS_NAMESPACE)
          or cluster.get('customresourcedefinitions.apiextensions.k8s.io', 'pipelines.tekton.dev') is not None):
        # Strict reads only (Cluster.get raises on anything but NotFound):
        # a failed read never counts as permission to subscribe.
        report = {'action': 'preinstalled'}
    elif subscription is None:
        raise ValueError('OpenShift Pipelines is not installed and operators.pipelines.install is false; install the '
                         'operator or set operators.pipelines.install to true (' + QUICK_START + ')')
    else:
        # TektonConfig is absent here (checked above): down may remove the
        # one the operator creates, but only because this records it.
        subscription['metadata']['annotations'][TEKTON_CONFIG_PREEXISTED] = 'false'
        warning = manual_approval_scope(cluster, subscription, cluster_uid, config['cluster'])
        cluster.create(subscription)
        target, report, owned = subscription, record(subscription, 'created'), True
        if warning:
            report['warning'] = warning
    if owned and 'warning' not in report:
        warning = manual_approval_scope(cluster, target, cluster_uid, config['cluster'])
        if warning:
            report['warning'] = warning
    if target is not None:
        report['csv'] = wait_csv(cluster, target, limits['operatorSeconds'], owner if owned else None, report)
        report['tektonConfig'] = wait_tekton_config(cluster, config, limits['operatorSeconds'], report)

    def ready():
        gaps = operator_gaps(cluster)
        return not gaps, '; '.join(gaps) or 'ready'

    cluster.wait('the OpenShift Pipelines CRDs and deployments', limits['operatorSeconds'], ready)
    version = [g for g in tekton_ci_install.openshift_pipelines_gaps(cluster.run, cluster.kubectl)
               if g.startswith('Tekton Pipelines version')]
    if version:
        raise ValueError('The installed OpenShift Pipelines is too old: ' + version[0]
                         + '; choose a newer operators.pipelines.channel')
    return report


def plan_kata(cluster, config, cluster_uid):
    """Read-only, before any change (no Subscription is created first): the
    KataConfig up creates or corrects, or a refusal. The selector is checked
    against the nodes (desired_pool_selector); a present KataConfig with
    stuck nodes whose selector up does not change is refused."""
    nodes = cluster.get('nodes')
    selector, note = desired_pool_selector(cluster, config, nodes)
    configs = cluster.get(KATA_CONFIG)
    current = configs[0] if configs else None
    owned = current is not None and is_up_owned(current, cluster_uid, config['cluster'])
    current_selector = (current.get('spec') or {}).get('kataConfigPoolSelector') if current else None
    action = 'create'
    if current is not None:
        action = 'patch' if owned and current_selector != selector else 'present'
        if action == 'present':
            refuse_stuck_kata_config(cluster, config, current, owned)
    return {'selector': selector, 'note': note, 'current': current, 'owned': owned, 'currentSelector': current_selector,
            'action': action, 'rebootsApiServer': reboots_api_server(nodes, selector)}


def reboots_api_server(nodes, selector):
    """True when the KataConfig rollout reboots the cluster's only
    control-plane node (single-node OpenShift, controlPlaneTopology
    SingleReplica): the kata MachineConfig goes to the master pool (no
    selector) or the selector picks that node, and while it reboots the API
    server is down for minutes (#1605). Several control-plane nodes reboot one
    at a time and keep the API served."""
    control_plane = [n for n in nodes if _control_plane(_meta(n).get('labels') or {})]
    if len(control_plane) != 1:
        return False
    return selector is None or _selects(selector, _meta(control_plane[0]).get('labels') or {})


def patch_pool_selector(cluster, current, current_selector, selector):
    """Replace (never merge: RFC 7386 would keep old matchLabels keys, which
    the API then ANDs with the new ones) the KataConfig's selector with a
    JSON patch."""
    path = '/spec/kataConfigPoolSelector'
    if selector is None:
        operations = [{'op': 'remove', 'path': path}]
    elif current_selector is None:
        operations = [{'op': 'add', 'path': path, 'value': selector}]
    else:
        operations = [{'op': 'replace', 'path': path, 'value': selector}]
    if not isinstance((current.get('spec')), dict):
        operations = [{'op': 'add', 'path': '/spec', 'value': {} if selector is None
                       else {'kataConfigPoolSelector': selector}}]
    name = _meta(current)['name']
    result = cluster.run(cluster.kubectl + ['patch', KATA_CONFIG, name, '--type', 'json', '-p',
                                            json.dumps(operations, sort_keys=True)], capture_output=True, check=False)
    if result.returncode != 0:
        error = (result.stderr or '').strip().splitlines()
        raise ValueError('Cannot change kataConfigPoolSelector of KataConfig ' + name + ' (kubectl exit %d): %s. Its nodes '
                         'are unchanged; fix the cause and rerun up, or ./install.sh openshift down --config <file> '
                         '--remove-operators and up again' % (result.returncode, error[-1] if error else 'no detail'))


def ensure_sandbox(cluster, config, cluster_uid, objects, kata_plan=None):
    limits = timeouts(config)
    mode = config.get('operators', {}).get('sandbox', {'mode': 'existing'})['mode']
    name = runtime_class(config)
    if mode == 'existing':
        if cluster.get('runtimeclass', name) is None:
            raise ValueError('RuntimeClass ' + name + ' does not exist; provide it or select operators.sandbox.mode '
                             'kata (or crun, evaluation only) (' + QUICK_START + ')')
        return {'mode': mode, 'runtimeClass': name, 'action': 'present'}
    if mode == 'crun':
        print('WARNING: RuntimeClass ' + name + ' uses the crun handler: no kernel sandbox, candidate code shares the '
              'node kernel. Evaluation on a disposable cluster only.', file=sys.stderr)
        return {'mode': mode, 'runtimeClass': ensure(cluster, 'runtimeclass', objects['crunRuntimeClass'], cluster_uid)}
    ours, others = split_owned(package_subscriptions(cluster, OSC_PACKAGE), cluster_uid, config['cluster'])
    configured = config.get('operators', {}).get('sandbox', {}).get('installPlanApproval')
    target, owned = None, False
    if others and not ours:
        # Installed by someone else: use it, create none of its objects.
        target = others[0]
        report = {'mode': mode, 'subscription': record(as_subscription(target), 'present-not-owned')}
    elif not ours and package_csvs(cluster, OSC_PACKAGE, OSC_NAMESPACE):
        # An operator CSV without any Subscription (as ensure_pipelines):
        # preinstalled, none of its objects is created. Strict read.
        report = {'mode': mode, 'subscription': {'action': 'preinstalled'}}
        report['csv'] = wait_preinstalled_csv(cluster, OSC_PACKAGE, OSC_NAMESPACE, limits['operatorSeconds'])
    else:
        owned = True
        report = {'mode': mode, 'namespace': ensure(cluster, 'namespace', objects['sandboxNamespace'], cluster_uid)}
        groups = cluster.get(OPERATOR_GROUP, namespace=OSC_NAMESPACE)
        report['operatorGroup'] = ensure(cluster, OPERATOR_GROUP, objects['sandboxOperatorGroup'], cluster_uid,
                                         existing=groups[0] if groups else None)
        target = ours[0] if ours else objects['sandboxSubscription']
        report['subscription'] = (record(as_subscription(target), 'present') if ours
                                  else ensure(cluster, SUBSCRIPTION, objects['sandboxSubscription'], cluster_uid))
        if ours:
            change = converge_approval(cluster, target, configured)
            if change is not None:
                report['subscription']['installPlanApproval'] = change
        warning = manual_approval_scope(cluster, target, cluster_uid, config['cluster'])
        if warning:
            report['subscription']['warning'] = warning
    if target is not None:
        report['csv'] = wait_csv(cluster, target, limits['operatorSeconds'],
                                 (cluster_uid, config['cluster'], OSC_PACKAGE) if owned else None, report['subscription'])
    if kata_plan is None:
        kata_plan = plan_kata(cluster, config, cluster_uid)
    selector, note, current = kata_plan['selector'], kata_plan['note'], kata_plan['current']
    owned, current_selector = kata_plan['owned'], kata_plan['currentSelector']
    configs = [current] if current is not None else []
    if note:
        report['poolSelector'] = note
    kata_config = objects['kataConfig']
    if selector is None:
        kata_config['spec'].pop('kataConfigPoolSelector', None)
    else:
        kata_config['spec']['kataConfigPoolSelector'] = selector
    if kata_plan['action'] == 'patch':
        # The 1.13 KataConfig accepts a changed selector (its webhook checks
        # creation only) and the operator relabels the workers on its next
        # reconcile, so up corrects the selector of the KataConfig it created.
        print('WARNING: changing kataConfigPoolSelector of KataConfig ' + _meta(configs[0])['name'] + ' (created by up) from '
              + json.dumps(current_selector, sort_keys=True) + ' to ' + json.dumps(selector, sort_keys=True) + ': nodes '
              'that join or leave the kata pool install or remove the runtime, and the Machine Config Operator reboots '
              'them one at a time.', file=sys.stderr)
        patch_pool_selector(cluster, current, current_selector, selector)
        report['kataConfig'] = dict(record(kata_config, 'patched'), poolSelector={'from': current_selector, 'to': selector})
    else:
        report['kataConfig'] = ensure(cluster, KATA_CONFIG, kata_config, cluster_uid,
                                      existing=configs[0] if configs else None)
        if configs and not owned and current_selector != selector:
            print('WARNING: the present KataConfig ' + _meta(configs[0]).get('name', '') + ' (not created by up) has '
                  'kataConfigPoolSelector ' + json.dumps(current_selector, sort_keys=True) + ', not '
                  + json.dumps(selector, sort_keys=True) + '; up leaves it alone.', file=sys.stderr)
    stuck_since, outage = [], []
    reboots_api = kata_plan.get('rebootsApiServer', False)
    if reboots_api:
        print('NOTE: the KataConfig rollout reboots the only control-plane node: the API server is unavailable for '
              'several minutes, and up keeps waiting through it (timeouts.kataSeconds: %d s)' % limits['kataSeconds'],
              file=sys.stderr, flush=True)

    def kata():
        try:
            state = kata_nodes(cluster)
        except ApiUnavailable as error:
            # Single-node: the API outage is the reboot the rollout causes,
            # so it counts as not yet within the kata wait's deadline.
            if not reboots_api:
                raise
            if not outage:
                outage.append(cluster.clock())
                print('the API server is unavailable while the control-plane node reboots for the kata runtime; '
                      'waiting', file=sys.stderr, flush=True)
            return False, ('API server unavailable for %d s (the single control-plane node reboots for the kata '
                           'runtime): %s' % (cluster.clock() - outage[0], _last_line(str(error))))
        if outage:
            print('the API server is back after %d s' % (cluster.clock() - outage[0]), file=sys.stderr, flush=True)
            outage.clear()
        if not state['runtimeClass']:
            return False, 'RuntimeClass kata absent'
        if state['stuck'] and not state['inProgress']:
            # A finished rollout that left nodes waiting or failed never
            # installs them; a short grace lets the operator reconcile a
            # just created or patched KataConfig first.
            if not stuck_since:
                stuck_since.append(cluster.clock())
            if cluster.clock() - stuck_since[0] >= KATA_STUCK_SECONDS:
                raise ValueError(stuck_message(state, config, owned or not configs))
        else:
            stuck_since.clear()
        if not state['scheduled']:
            return False, 'no node matches the RuntimeClass kata scheduling selector yet'
        if state['scheduledWithoutRuntime']:
            return False, ('RuntimeClass kata present; nodes without the runtime yet: '
                           + ', '.join(state['scheduledWithoutRuntime']) + ' (installed: '
                           + (', '.join(state['installed']) or 'none') + ')')
        return True, 'RuntimeClass kata present; installed on ' + ', '.join(state['installed'])

    report['runtimeClass'] = cluster.wait('the kata runtime on every node the RuntimeClass kata selects '
                                          '(the KataConfig rollout reboots the nodes)', limits['kataSeconds'], kata)
    return report


def _selects(selector, labels):
    """metav1.LabelSelector semantics (an empty selector selects everything)."""
    selector = selector or {}
    if any(labels.get(k) != v for k, v in (selector.get('matchLabels') or {}).items()):
        return False
    for expression in selector.get('matchExpressions') or []:
        key, values = expression['key'], expression.get('values') or []
        present = key in labels
        if not {'Exists': present, 'DoesNotExist': not present, 'In': present and labels[key] in values,
                'NotIn': not present or labels[key] not in values}[expression['operator']]:
            return False
    return True


def _control_plane(labels):
    return 'node-role.kubernetes.io/master' in labels or 'node-role.kubernetes.io/control-plane' in labels


def desired_pool_selector(cluster, config, nodes=None):
    """(selector or None, note): the kataConfigPoolSelector up wants, checked
    against the nodes before anything changes. The operator labels the
    workers the selector matches. On a compact or single-node cluster every
    node is a control-plane node, the default selector would match none, and
    the operator ignores the selector anyway (it installs on the master pool
    of such a converged cluster), so up then sets none. A configured selector
    that matches no worker is refused."""
    selector = kata_pool_selector(config)
    configured = 'poolSelector' in config.get('operators', {}).get('sandbox', {})
    nodes = cluster.get('nodes') if nodes is None else nodes
    workers = [n for n in nodes if 'node-role.kubernetes.io/worker' in (_meta(n).get('labels') or {})]
    if any(_selects(selector, _meta(n).get('labels') or {}) for n in workers):
        return selector, None
    if not configured and nodes and all(_control_plane(_meta(n).get('labels') or {}) for n in nodes):
        return None, ('none: every node is a control-plane node (compact or single-node cluster), so the KataConfig has '
                      'no kataConfigPoolSelector and the operator installs kata on the master pool')
    raise ValueError('kataConfigPoolSelector ' + json.dumps(selector, sort_keys=True) + ' matches no worker node ('
                     + (', '.join(sorted(_meta(n).get('name', '') for n in workers)) or 'no worker') + '), so kata could '
                     'run nowhere. Set operators.sandbox.poolSelector to select the workers that can run kata. Nothing '
                     'was changed')


def _in_progress(item):
    return any(c.get('type') == 'InProgress' and c.get('status') == 'True'
               for c in (item.get('status') or {}).get('conditions') or [])


def kata_nodes(cluster, kata_config=None):
    """Read-only: the KataConfig's per-node state against the nodes the
    RuntimeClass kata schedules onto (its scheduling.nodeSelector).
    scheduledWithoutRuntime lists the nodes a kata pod can land on that are
    not in status.kataNodes.installed: such a pod stays Pending with
    "failed to find runtime handler kata".

    stuck lists the waitingToInstall and failedToInstall nodes that still
    matter, and stale those that do not: a node neither the KataConfig's
    selector nor the RuntimeClass's scheduling label selects any more. After
    an in-place selector change the operator removes the kata label from the
    nodes it no longer selects but may keep them in its waiting list (#1184);
    no kata pod can land there, so only the labels and the installed list
    decide."""
    if kata_config is None:
        configs = cluster.get(KATA_CONFIG)
        kata_config = configs[0] if configs else {}
    nodes_status = (kata_config.get('status') or {}).get('kataNodes') or {}
    state = {'kataConfig': _meta(kata_config).get('name'),
             'poolSelector': (kata_config.get('spec') or {}).get('kataConfigPoolSelector'),
             'inProgress': _in_progress(kata_config)}
    for key in ('installed', 'installing', 'waitingToInstall', 'failedToInstall'):
        state[key] = sorted(nodes_status.get(key) or [])
    runtime = cluster.get('runtimeclass', KATA_RUNTIME_CLASS)
    state['runtimeClass'] = runtime is not None
    nodes = cluster.get('nodes')
    state['controlPlane'] = sorted(_meta(n).get('name') for n in nodes if _control_plane(_meta(n).get('labels') or {}))
    state['scheduled'], state['scheduledWithoutRuntime'] = [], []
    if runtime is not None:
        selector = ((runtime.get('scheduling') or {}).get('nodeSelector')) or {}
        state['scheduled'] = sorted(_meta(n).get('name') for n in nodes
                                    if all((_meta(n).get('labels') or {}).get(k) == v for k, v in selector.items()))
        state['scheduledWithoutRuntime'] = [n for n in state['scheduled'] if n not in state['installed']]
    labels = {_meta(n).get('name'): _meta(n).get('labels') or {} for n in nodes}
    pool = state['poolSelector']

    def stale(name):
        return (runtime is not None and name in labels and name not in state['scheduled']
                and not _selects(pool, labels[name]))
    pending = sorted(set(state['waitingToInstall'] + state['failedToInstall']))
    state['stale'] = [n for n in pending if stale(n)]
    state['stuck'] = [n for n in pending if n not in state['stale']]
    return state


def stuck_message(state, config, owned):
    """Why nodes will not install kata, and the remedy for who owns the KataConfig."""
    stuck = set(state['stuck'])
    detail = ('KataConfig ' + str(state['kataConfig']) + ' has nodes that will not install the kata runtime '
              '(waitingToInstall: ' + (', '.join(n for n in state['waitingToInstall'] if n in stuck) or 'none')
              + '; failedToInstall: ' + (', '.join(n for n in state['failedToInstall'] if n in stuck) or 'none')
              + ') while no rollout is in progress. ')
    if state['scheduledWithoutRuntime']:
        detail += ('Kata pods can still be scheduled onto ' + ', '.join(state['scheduledWithoutRuntime'])
                   + ' and fail with "failed to find runtime handler kata". ')
    if owned:
        return detail + ('up created it. Set operators.sandbox.poolSelector to select only workers that can run kata '
                         '(up then changes the selector in place), or ./install.sh openshift down --config <file> '
                         '--remove-operators and up again')
    return detail + ('up did not create it, so it leaves it alone. Remedy: its owner sets spec.kataConfigPoolSelector to '
                     'exclude those nodes (for example ' + json.dumps(kata_pool_selector(config), sort_keys=True)
                     + '; the operator removes the kata label from the nodes it no longer selects), then run up again')


def refuse_stuck_kata_config(cluster, config, current, owned):
    """Before using a present KataConfig whose selector up does not change:
    nodes in waitingToInstall (or failedToInstall) while no rollout is in
    progress never get the runtime, yet carry the kata scheduling label, so
    up refuses with the remedy instead of continuing."""
    state = kata_nodes(cluster, current)
    if state['stuck'] and not state['inProgress']:
        raise ValueError(stuck_message(state, config, owned) + '. Nothing was changed')


def ensure_image_registry(cluster, config):
    if (config['install'].get('deliveryRegistry') or {}).get('mode') != 'internal':
        return None
    report = {}
    if config.get('configureImageRegistry'):
        spec = (cluster.get(delivery_registry.IMAGE_REGISTRY_CONFIG, 'cluster') or {}).get('spec') or {}
        redirecting = any(k in delivery_registry.REDIRECTING_STORAGE for k in spec.get('storage') or {})
        if redirecting and spec.get('disableRedirect') is not True:
            print('WARNING: ' + IMAGE_REGISTRY_WARNING, file=sys.stderr)
            cluster.run(cluster.kubectl + ['patch', delivery_registry.IMAGE_REGISTRY_CONFIG, 'cluster', '--type', 'merge',
                                           '-p', json.dumps({'spec': {'disableRedirect': True}})], capture_output=True)
            report['patched'] = {'disableRedirect': True}
        else:
            report['patched'] = False
    report['preflight'] = delivery_registry.internal_preflight(cluster.run, cluster.kubectl)
    return report


# --- installer --------------------------------------------------------------

GROUP_STOP_SECONDS = 10


def run_process_group(argv, capture=False, **kwargs):
    """argv in a child process of its own process group (stdin closed, as
    nothing it runs prompts). When up ends while it runs (failure, SIGINT,
    SIGTERM, SIGHUP), the whole group stops, and when the child returns its
    remaining members get SIGTERM, so no helm or kubectl grandchild keeps
    acting with the installer identity after the session is removed."""
    pipe = subprocess.PIPE if capture else None
    process = subprocess.Popen([str(a) for a in argv], text=True, process_group=0, stdin=subprocess.DEVNULL,
                               stdout=pipe, stderr=pipe, **kwargs)
    try:
        stdout, stderr = process.communicate()
    except BaseException:
        stop_process_group(process)
        raise
    # The child is done; a member it left behind (a detached helm or kubectl
    # that kept the installer's kubeconfig) stops too. None left: nothing to do.
    stop_leftover_group(process.pid)
    return subprocess.CompletedProcess(process.args, process.returncode, stdout, stderr)


def stop_leftover_group(group, grace=None):
    """SIGTERM to the members a reaped child left in its process group, and
    SIGKILL to those still there after the grace period, as
    stop_process_group does. With the leader reaped the group id is no
    longer held by a process of ours: once the group is gone it may name
    another user's group, which kill refuses (PermissionError); either way
    nothing of ours is left to stop."""
    grace = GROUP_STOP_SECONDS if grace is None else grace
    try:
        os.killpg(group, signal.SIGTERM)
    except (ProcessLookupError, PermissionError):
        return
    deadline = time.monotonic() + grace
    while time.monotonic() < deadline:
        try:
            os.killpg(group, 0)
        except (ProcessLookupError, PermissionError):
            return
        time.sleep(0.05)
    try:
        os.killpg(group, signal.SIGKILL)
    except (ProcessLookupError, PermissionError):
        pass


def stop_process_group(process, grace=None):
    """SIGTERM to the child's process group, SIGKILL to what is left after
    the grace period (also members that outlive the child)."""
    grace = GROUP_STOP_SECONDS if grace is None else grace
    try:
        os.killpg(process.pid, signal.SIGTERM)
    except ProcessLookupError:
        process.wait()
        return
    try:
        process.wait(grace)
    except subprocess.TimeoutExpired:
        pass
    try:
        os.killpg(process.pid, signal.SIGKILL)
    except ProcessLookupError:
        pass
    process.wait()


def run_installer(argv, capture=False):
    """./install.sh with argv in a child process group; its output streams
    through unless captured."""
    return run_process_group([sys.executable, str(install.ROOT / 'tools/install.py'), *argv], capture=capture)


def ownership_record(config):
    state = install.state_dir(config['cluster'])
    try:
        return json.loads((state / openshift_install.MARKER).read_text())
    except FileNotFoundError:
        return None
    except (OSError, ValueError):
        raise ValueError('The installer ownership record of cluster ' + config['cluster'] + ' is unreadable') from None


def check_recorded_identity(config, cluster_uid):
    state = install.state_dir(config['cluster'])
    other = [name for name in openshift_install.OTHER_MARKERS if (state / name).exists()]
    if other:
        raise ValueError('The installer state of cluster ' + config['cluster'] + ' belongs to a kind or Konflux '
                         'installation (' + other[0] + '); choose another cluster name. Nothing was changed')
    for marker in sorted(state.parent.glob('*/' + openshift_install.MARKER)):
        if marker.parent.name == config['cluster']:
            continue
        try:
            record = json.loads(marker.read_text())
        except (OSError, ValueError):
            continue
        if record.get('clusterUID') == cluster_uid:
            raise ValueError('This OpenShift cluster is already recorded under cluster name ' + marker.parent.name
                             + ', and its release and namespaces belong to that installation: use cluster '
                             + marker.parent.name + ' in the configuration (one installation per cluster)')
    recorded = ownership_record(config)
    if recorded is not None and recorded.get('clusterUID') == cluster_uid and recorded.get('context') != config['context']:
        raise ValueError('The installer state of cluster ' + config['cluster'] + ' records the same OpenShift cluster under '
                         'context ' + json.dumps(recorded.get('context')) + ', not ' + json.dumps(config['context'])
                         + ': set context to ' + json.dumps(recorded.get('context')) + ' in the configuration (or give '
                         'that name back to the context in the kubeconfig). Do not use --forget-state for this: the '
                         'installation still exists')
    if recorded is not None and recorded.get('clusterUID') != cluster_uid:
        raise ValueError('The installer state of cluster ' + config['cluster'] + ' belongs to a different OpenShift cluster '
                         '(recreated?). Remove that stale local state first with ./install.sh openshift down '
                         '--config FILE --forget-state, or choose another cluster name')
    return recorded


def admitted_routes(cluster, namespace, select, shape=lambda route: None):
    """(urls, pending, skipped) of the Routes in namespace that select(route)
    picks: https://<host>/ for the host a router admitted for the current
    spec.host (install_console.admitted_host), the names no router admitted
    yet, and those skipped with a reason (shape(route) refused them, or
    their host is unusable). A foreign or malformed Route never stops up or
    status, and never becomes a URL. Every Route these commands report
    terminates TLS (the console's reencrypt, production's edge), so the
    scheme is https."""
    urls, pending, skipped = [], [], []
    for route in sorted(cluster.get('routes.route.openshift.io', namespace=namespace),
                        key=lambda r: str(_meta(r).get('name', ''))):
        if not isinstance(route, dict) or not select(route):
            continue
        name = str(_meta(route).get('name', ''))
        reason = shape(route)
        if reason is None:
            try:
                host = install_console.admitted_host(route, 'Route ' + namespace + '/' + name)
            except ValueError as error:
                reason = str(error)
        if reason is not None:
            skipped.append({'name': name, 'reason': reason})
        elif host is None:
            pending.append(name)
        else:
            urls.append({'name': name, 'url': 'https://' + host + '/'})
    return urls, pending, skipped


def _targets_console(route):
    target = (route.get('spec') or {}).get('to') or {}
    return target.get('kind', 'Service') == 'Service' and target.get('name') == install.CONSOLE_SERVICE


def console_routes(cluster):
    """URLs of the admitted Routes that target the flow console Service, the
    names of those no router admitted yet, and the skipped ones."""
    urls, pending, skipped = admitted_routes(cluster, RELEASE_NAMESPACE, _targets_console)
    return [u['url'] for u in urls], pending, skipped


def production_route_shape(config):
    """The production role's Route shape (roles/production/templates/
    module.yaml.j2): named after its module, targeting the Service of the
    same name, and, with an apps domain, on <module>-<namespace>.<domain>.
    Anything else labelled part-of ai-sdlc in that namespace is skipped, so
    an editor of that namespace cannot steer the console link elsewhere."""
    namespace = config['install'].get('environment', ENVIRONMENT)
    domain = config.get('production', {}).get('appsDomain')

    def shape(route):
        name = _meta(route).get('name')
        spec = route.get('spec') if isinstance(route.get('spec'), dict) else {}
        target = spec.get('to') if isinstance(spec.get('to'), dict) else {}
        if not isinstance(name, str) or not _MODULE.fullmatch(name):
            return 'not named after a production module'
        if target.get('kind', 'Service') != 'Service' or target.get('name') != name:
            return 'does not target the Service ' + name + ' (the production role\'s shape)'
        if domain and spec.get('host') != name + '-' + namespace + '.' + domain:
            return 'host is not ' + name + '-' + namespace + '.' + domain + ' (production.appsDomain)'
        return None
    return shape


def production_routes(cluster, config):
    """The production role's module Routes (part-of ai-sdlc, the role's
    shape) in the production namespace: (urls, pending, skipped)."""
    namespace = config['install'].get('environment', ENVIRONMENT)
    return admitted_routes(cluster, namespace,
                           lambda r: (_meta(r).get('labels') or {}).get('app.kubernetes.io/part-of') == 'ai-sdlc',
                           production_route_shape(config))


def production_report(urls, pending, skipped):
    return dict({'routes': urls}, **({'notAdmitted': pending} if pending else {}),
                **({'skipped': skipped} if skipped else {}))


def link_module_candidate(config):
    """The module a link prediction would name — production.linkModule, or
    the project manifest's only delivery module — and what chose it, or
    (None, None) when neither selects exactly one."""
    module = config.get('production', {}).get('linkModule')
    if module:
        return module, 'production.linkModule'
    try:
        modules = (source_manifest(config).get('delivery') or {}).get('modules') or []
    except (ValueError, AttributeError, KeyError):
        return None, None
    names = [m.get('name') for m in modules if isinstance(m, dict)] if isinstance(modules, list) else []
    if len(names) != 1 or not isinstance(names[0], str):
        return None, None
    return names[0], 'the project manifest\'s only delivery module'


def predicted_production_link(config):
    """The production Route the role will create on this very up, when its
    host is deterministic (#1217): production.bootstrap with route exposure
    and production.appsDomain, and the module production.linkModule names or
    the project manifest's only delivery module — provided the production
    role deploys that module (production_modules: production.modules, or the
    role's ai_sdlc_production_modules; a module it does not deploy never gets
    a Route, #1225). {'module', 'host', 'url', 'from'} in the shape
    production_route_shape enforces and the role's module.yaml.j2 renders
    (<module>-<namespace>.<domain>), or None."""
    production = config.get('production', {})
    if not ('bootstrap' in production and production_exposure(config) == 'route' and production.get('appsDomain')):
        return None
    module, origin = link_module_candidate(config)
    if module is None or module not in production_modules(config):
        return None
    namespace = config['install'].get('environment', ENVIRONMENT)
    host = module + '-' + namespace + '.' + production['appsDomain']
    url = 'https://' + host + '/'
    if (not _MODULE.fullmatch(module) or len(module + '-' + namespace) > 63 or len(host) > 253
            or not install.valid_production_url(url)):
        return None
    return {'module': module, 'host': host, 'url': url, 'from': origin}


def derived_production_url(cluster, config):
    """--production-url when the console links production, the role exposes
    it by Route and the file sets no install.productionUrl: (url, report) or
    (None, report). In order: the admitted production Route of the chosen
    module (production.linkModule's, or the predicted module's own), else
    the Route the production bootstrap will create on this up when its host
    is deterministic (predicted_production_link, confirmed after the role by
    confirm_predicted_link). Without a chosen module the rules before #1217
    apply: the only admitted Route, none of several."""
    if not (config['install'].get('flowConsole') and production_exposure(config) == 'route'
            and 'productionUrl' not in config['install']):
        return None, None
    urls, pending, skipped = production_routes(cluster, config)
    extra = dict(**({'notAdmitted': pending} if pending else {}), **({'skipped': skipped} if skipped else {}))
    predicted = predicted_production_link(config)
    wanted = config['production'].get('linkModule')
    usable = [u for u in urls if install.valid_production_url(u['url'])]
    # The admitted Route of the chosen module first, by the rules before
    # #1217: linkModule's, or the prediction's own (a lone admitted Route of
    # another module no longer beats a prediction, #1225). Without a chosen
    # module: the only admitted Route, never one of several.
    if wanted:
        chosen = [u for u in usable if u['name'] == wanted]
    elif predicted is not None:
        chosen = [u for u in usable if u['name'] == predicted['module']]
    elif len(usable) > 1:
        return None, dict({'source': 'none', 'reason': 'several production Routes (' + ', '.join(u['name'] for u in usable)
                           + '): set production.linkModule to the one the console links'}, **extra)
    else:
        chosen = usable
    if not chosen and predicted is not None:
        return predicted['url'], dict({'source': 'predicted', 'route': predicted['module'], 'url': predicted['url'],
                                       'from': predicted['from'],
                                       'note': 'the Route production.bootstrap creates on this up; confirmed after the '
                                               'production role'}, **extra)
    if not chosen:
        return None, dict({'source': 'none', 'reason': 'no admitted production Route' + (' ' + wanted if wanted else '')
                           + ' yet; run the production role with production.exposure route, then rerun up to link it'
                           + ('' if 'bootstrap' in config['production'] else ' (or set production.bootstrap, with '
                              'production.appsDomain, so up predicts it)')}, **extra)
    return chosen[0]['url'], dict({'source': 'route', 'route': chosen[0]['name'], 'url': chosen[0]['url']}, **extra)


def confirm_predicted_link(link, found):
    """After the production role: whether an admitted Route of the role's
    shape serves the predicted host. Returns a warning naming the Route, or
    None (link['confirmed'] records the outcome)."""
    if not link or link.get('source') != 'predicted':
        return None
    urls, pending, skipped = found
    if any(u['name'] == link['route'] and u['url'] == link['url'] for u in urls):
        link['confirmed'] = True
        return None
    link['confirmed'] = False
    state = ('not admitted by a router yet' if link['route'] in pending else
             'skipped: ' + next((s['reason'] for s in skipped if s['name'] == link['route']), '')
             if any(s['name'] == link['route'] for s in skipped) else
             'admitted for another host' if any(u['name'] == link['route'] for u in urls) else 'absent')
    return ('the console links ' + link['url'] + ' (predicted), but the production Route ' + link['route'] + ' is '
            + state + '; check the production role\'s modules (the Route ' + link['route'] + ') and the router')


def console_report(cluster, config):
    if not config['install'].get('flowConsole'):
        return {'enabled': False}
    urls, pending, skipped = console_routes(cluster)
    note = {'skipped': skipped} if skipped else {}
    if urls:
        return {'url': urls[0], **({'routes': urls} if len(urls) > 1 else {}), **note}
    if pending:
        return {'routeNotAdmitted': pending, 'hint': 'no router admitted the console Route yet: oc describe route '
                + pending[0] + ' -n ' + RELEASE_NAMESPACE, **note}
    return {'access': './install.sh console --cluster ' + config['cluster'], **note}


def bootstrap_pipelines_configuration(cluster, config):
    """install.configureOpenShiftPipelines with the installer identity: the
    reviewed TektonConfig merge patch, as the administrator (the installer
    holds only get on TektonConfig). None when not configured."""
    spec = config['install']
    if not (spec.get('tektonCI') and spec.get('configureOpenShiftPipelines')):
        return None
    return tekton_ci_install.configure_openshift_pipelines(cluster.run, cluster.kubectl)


def bootstrap_installation_settings(cluster, config):
    """What the installer identity may not change itself, applied by the
    administrator after the namespaces exist and before the installer runs:
    the TektonConfig patch, and on the verification profile the verifier
    namespace's MCS level (openshift_install.align_verifier_mcs, #1201; the
    installer then finds it aligned and changes nothing)."""
    report = {}
    pipelines = bootstrap_pipelines_configuration(cluster, config)
    if pipelines is not None:
        report['openshiftPipelinesConfiguration'] = pipelines
    if config['install'].get('profile') == 'verification':
        report['verifierMCS'] = openshift_install.align_verifier_mcs(cluster.run, cluster.kubectl, sleep=cluster.sleep)
    return report


def foreign_installation(cluster, cluster_uid):
    """Whether the release or its namespace exist although this cluster
    name has no installer record (installed from elsewhere). A namespace
    up's bootstrap prepared for this cluster (an earlier up that failed
    before the installer recorded it) is not foreign."""
    if helm_release(cluster) is not None:
        return True
    namespace = cluster.get('namespace', RELEASE_NAMESPACE)
    annotations = _meta(namespace or {}).get('annotations') or {}
    return namespace is not None and not (
        annotations.get(installer_identity.PREPARED_ANNOTATION) == installer_identity.PREPARED_BY
        and annotations.get(OWNER_ANNOTATION) == cluster_uid)


def stale_bridge_owners(cluster, owners, live_uid):
    """Check only locally recorded contexts. Never take a server or command
    from the bridge comment. Bound the total time spent on old clusters."""
    stale = []
    deadline = cluster.clock() + 15
    for uid, owner in owners.items():
        if uid == live_uid:
            continue
        name = owner['cluster']
        reason = 'unreachable'
        if name == cluster.config['cluster']:
            reason = 'UID mismatch'
        elif install.CLUSTER_NAME.fullmatch(name):
            state = install.state_dir(name)
            saved = state / 'kubeconfig'
            try:
                if state.is_symlink() or (state / openshift_install.MARKER).is_symlink():
                    raise ValueError('Unsafe saved state')
                record = ownership_record({'cluster': name})
                remaining = deadline - cluster.clock()
                if isinstance(record, dict) and record.get('clusterUID') != uid:
                    reason = 'UID mismatch'
                elif (isinstance(record, dict) and isinstance(record.get('context'), str) and record['context']
                      and not saved.is_symlink() and saved.is_file() and remaining > 0):
                    result = cluster.run([cluster.binaries['kubectl'], '--kubeconfig', str(saved),
                                          '--context', record['context'], '--request-timeout=4s', 'get', 'namespace',
                                          'kube-system', '-o', 'jsonpath={.metadata.uid}'],
                                         capture_output=True, check=False, timeout=min(5, remaining), retry_unsent=False)
                    if not result.returncode and result.stdout.strip():
                        if result.stdout.strip() == uid:
                            continue
                        reason = 'UID mismatch'
                elif remaining <= 0:
                    reason = 'unverified (probe budget exhausted)'
            except (OSError, ValueError, subprocess.TimeoutExpired):
                pass
        stale.append({'cluster': name, 'clusterUID': uid, 'reason': reason,
                      'command': './install.sh openshift down --config FILE --forget-state'})
    return stale


STRANDING_GUIDE = 'docs/operations/merge-controller.md#stranded-publications'


STRANDING_CLEANUP = 'docs/operations/merge-controller.md#orphaned-publication-pull-requests'


def _listed(pulls):
    return ', '.join('#%d (issue #%d)' % (p['pullRequest'], p['issue']) for p in pulls)


def stranding_check(config, installed, lookup=None, inspect=None):
    """The published ai-sdlc pull requests an upgrade strands, read before
    up changes anything (#1508, #1674). The merge controller strands, and
    after the settle period supersedes, only the publications of running
    work items (the issue's current generation, a passed review, no merge
    and no terminal merge stop); an upgrade that changes the worker or model
    mailbox image, the review or execution profile, the verification recipe,
    the authority or the intake configuration strands each of them. up
    refuses while any is open unless --accept-stranding acknowledges that.

    The open pull requests on publication branches come from GitHub
    (lookup, the operator's gh credential); which of them the controller
    would strand comes from the release manager itself (inspect, the store's
    own selection; install_stranding_preflight). Open publication pull
    requests out of the controller's reach are orphaned: reported, never blocking. When
    inspect is None or cannot answer, every open publication pull request
    is treated as a candidate, and the report says why (fallback).

    None when the check does not apply (merge off, or no installation of
    this cluster yet: a fresh install has nothing to strand). Read-only: no
    Secret is read and no cluster object is created or changed."""
    if not installed or not config['install'].get('merge') or not config['install'].get('repository'):
        return None
    lookup = lookup or (lambda repository: github_client.open_publication_pulls(github_client.from_gh(), repository))
    repository = config['install']['repository']
    try:
        pulls = lookup(repository)
    except ValueError as error:
        # The installer needs the same gh credential for merge, so it stops
        # on its own if gh is unusable; an unreadable list only warns.
        return {'checked': False, 'warning': 'cannot list the open ai-sdlc pull requests of ' + repository + ' (' + str(error)
                + '); an upgrade that changes images or configuration strands those of running work items still '
                'waiting for their merge (' + STRANDING_GUIDE + ')'}
    if not pulls:
        return {'checked': True, 'open': []}
    report = {'checked': True, 'open': pulls}
    try:
        if inspect is None:
            raise install_stranding_preflight.Unavailable('no cluster access to ask the release manager')
        split = install_stranding_preflight.classify(pulls, inspect(repository))
        report['source'] = 'release-manager'
    except install_stranding_preflight.Unavailable as error:
        # Fallback: without the controller's own answer, up cannot tell an
        # orphan from a publication it would strand, so it keeps the
        # conservative #1508 behavior for every open one.
        split = {'candidates': list(pulls), 'superseding': [], 'orphaned': []}
        report.update(source='fallback', fallback=str(error))
    report.update(split)
    warnings = []
    if split['orphaned']:
        warnings.append('orphaned publications, not affected by this upgrade, are open in ' + repository + ': '
                        + _listed(split['orphaned']) + '. The merge controller no longer merges or closes them (closed '
                        'or withdrawn work, an older generation of the issue or a terminal merge stop); close them by '
                        'hand if they are not wanted (' + STRANDING_CLEANUP + ')')
    if split['superseding']:
        warnings.append('the merge controller is superseding these retried publications in ' + repository
                        + ' whatever the upgrade: ' + _listed(split['superseding']) + ' (' + STRANDING_GUIDE + ')')
    candidates = split['candidates']
    if candidates:
        fallback = ('' if report['source'] == 'release-manager' else
                    ' (up could not ask the release manager which of them it would strand: ' + report['fallback']
                    + '; every open publication pull request is listed)')
        consequence = ('An upgrade that changes the worker or model mailbox image, the review or execution profile, '
                       'the verification recipe, the authority or the intake configuration strands them: the merge '
                       'controller can no longer merge them, records each stranded and, after a 30-minute settle '
                       'period, closes it with a comment; the intake then delivers its issue again as a new '
                       'generation (a new model run). A rerun that changes none of these strands nothing.')
        if not config.get('acceptStranding'):
            raise ValueError('Published ai-sdlc pull requests of running work items are still waiting for their merge in '
                             + repository + ': ' + _listed(candidates) + fallback + '. ' + consequence + ' Merge or '
                             'close them first, or rerun with --accept-stranding to proceed (' + STRANDING_GUIDE + ').'
                             + (' Also: ' + '; '.join(warnings) + '.' if warnings else '') + ' Nothing was changed')
        report['accepted'] = True
        warnings.insert(0, 'accepted stranding of the published pull requests of running work items waiting for their '
                        'merge in ' + repository + ': ' + _listed(candidates) + fallback + ' (' + STRANDING_GUIDE + ')')
    if warnings:
        report['warning'] = '; '.join(warnings)
    return report


def up(config, cluster, installer=run_installer, bootstrapper=None):
    """Every layer in order; each step refuses with a named error and leaves
    what it created for an idempotent rerun."""
    require_files(config)
    check_route_ca(config)
    recover_previous_session(config)
    with validation_config(config) as checked:
        validation = installer(installer_args(checked, 'plan'), capture=True)
    if validation.returncode != 0:
        detail = (validation.stderr or '').strip().splitlines()[-1:] or ['exit %d' % validation.returncode]
        raise ValueError('The installer refused the derived options before any change: ' + detail[0])
    bridge = bridge_egress.prepare(config)  # modelBridge: checked before any change (#1191)
    cluster_uid = cluster.identity()
    stale = stale_bridge_owners(cluster, bridge.owners, cluster_uid) if bridge else []
    if stale:
        print('model-bridge-stale-owners: ' + json.dumps(stale), file=sys.stderr)
    if bridge and bridge_egress.settings(config)['allowlist'] == 'exact' and bridge.owners.keys() - {cluster_uid}:
        raise ValueError('Exact allowlist would remove other owners; use merge or prune explicitly')
    recorded = check_recorded_identity(config, cluster_uid)
    if recorded is None and foreign_installation(cluster, cluster_uid):
        raise ValueError('The cluster already has the ai-sdlc release or the ' + RELEASE_NAMESPACE + ' namespace, but '
                         'this workstation has no installer record for cluster ' + config['cluster'] + '; refusing to '
                         'install over an installation it cannot prove it owns. Nothing was changed')
    # Refused before any change (#1508): an upgrade strands the published
    # pull requests of running work items still waiting for their merge.
    # The release manager says which those are (#1674): asked only once the
    # cluster is proven to be the recorded installation's, read-only. The
    # steps above change nothing in the cluster (the installer's plan
    # validation, the bridge check, local session recovery).
    stranding = stranding_check(config, recorded is not None,
                                inspect=functools.partial(install_stranding_preflight.inspect, cluster.run,
                                                          cluster.kubectl, RELEASE_NAMESPACE))
    planned = plan_admin_group(cluster, config, cluster_uid) if admin_group(config) else None
    # Planned (and refused) before any Subscription, so a refusal changes nothing.
    kata_plan = (plan_kata(cluster, config, cluster_uid)
                 if config.get('operators', {}).get('sandbox', {}).get('mode') == 'kata' else None)
    if kata_plan is not None:
        # A failed preinstalled sandboxed containers CSV is refused here,
        # before the Pipelines Subscription or any other change.
        refuse_failed_preinstalled_csv(cluster, config, cluster_uid)
    identity_plan = plan_installer_identity(cluster, config, cluster_uid) if service_account_mode(config) else None
    # The console route's cookie Secret and Group (#1351): refused here,
    # within seconds, rather than after the installer's Helm wait.
    console_prerequisites = route_prerequisites.plan(cluster, config, cluster_uid, RELEASE_NAMESPACE,
                                                     runtime_namespace_object(config, cluster_uid), admin_group(config),
                                                     creates_namespace=not service_account_mode(config))
    objects = prerequisite_objects(config, cluster_uid)
    report = {'cluster': config['cluster'], 'clusterUID': cluster_uid}
    if stale:
        report['model-bridge-stale-owners'] = stale
    if stranding is not None:
        report['strandedPublications'] = stranding
        if stranding.get('warning'):
            report.setdefault('warnings', []).append(stranding['warning'])
            print('WARNING: ' + stranding['warning'], file=sys.stderr, flush=True)
    if config['install'].get('tektonCI') or 'pipelinesSubscription' in objects:
        report['openshiftPipelines'] = ensure_pipelines(cluster, config, cluster_uid, objects)
    report['sandbox'] = ensure_sandbox(cluster, config, cluster_uid, objects, kata_plan)
    registry = ensure_image_registry(cluster, config)
    if registry is not None:
        report['imageRegistry'] = registry
    if bridge is not None:
        # As the admin identity: probe pods per node, then the host's allowlist.
        report['modelBridge'] = bridge.admit(cluster, cluster_uid)
    if planned is not None:
        # Planned (and refused when impossible) before any change; applied
        # last, so a failed prerequisite leaves no Group behind.
        report['adminGroup'] = ensure_admin_group(cluster, config, cluster_uid, planned)
    if identity_plan is not None:
        # Last of the bootstrap tier, as the administrator: the namespaces,
        # the guard policies and the identity, then what the installer may
        # not do itself (namespace security keys, the TektonConfig).
        report['installerIdentity'] = ensure_installer_identity(cluster, identity_plan)
        report.update(bootstrap_installation_settings(cluster, config))
    install_base = config
    if seeds_base(config):
        # Last of the bootstrap tier, as the administrator (#1210): the base
        # image, then the variant the installer installs on this very run.
        report['productionSeed'] = seed_production_base(cluster, config, cluster_uid, bootstrapper)
        for key in ('baseWarning', 'seederWarning'):
            if key in report['productionSeed']:
                report.setdefault('warnings', []).append(report['productionSeed'][key])
        install_base = with_project_manifest(config, report['productionSeed']['projectManifest'])
    if console_prerequisites is not None:
        # As the administrator, after the bootstrap tier prepared
        # ai-sdlc-runtime: only what the preflight found absent.
        report['consoleRoutePrerequisites'] = route_prerequisites.ensure(
            cluster, config, console_prerequisites, lambda item: _owned(item, cluster_uid, config['cluster']))
    if 'route' in config.get('console', {}):
        # As the administrator, after the bootstrap tier prepared the probe
        # namespace (#1315): a warning, never a refusal or a changed network.
        reach = report['consoleOAuth'] = route_dns.check(cluster, config, cluster_uid, service_account_mode(config))
        if reach.get('warning'):
            report.setdefault('warnings', []).append(route_dns.warning_line(reach))
            print('WARNING: ' + route_dns.warning_line(reach), file=sys.stderr, flush=True)
    print(json.dumps({'prerequisites': report}, indent=2), file=sys.stderr, flush=True)
    production_url, link = derived_production_url(cluster, config)

    def install_tier(install_config):
        argv = installer_args(install_config, 'local')
        if production_url is not None:
            argv += ['--production-url', production_url]
        result = installer(argv)
        if result.returncode != 0:
            seed = report.get('productionSeed') or {}
            hint = ('. The installer installed ' + seed['projectManifest'] + ' for an existing installation: if it '
                    'refused because the installed authority binds a different project manifest, rotating it requires '
                    './install.sh openshift down, then up') if seed.get('installationExisted') else ''
            raise ValueError('./install.sh local failed (exit %d); the prerequisites stay in place and up is idempotent: '
                             'fix the cause above and rerun%s' % (result.returncode, hint))
        report['installedBy'] = record_installed_by(config, cluster_uid, installing_identity(cluster, config, report))
        if 'bootstrap' in config.get('production', {}):
            # The role uses the installer's kubeconfig copy: the same identity.
            # The installer now binds the variant's base: the role keeps that
            # digest (checked by digest) and never rebuilds after the install.
            installed_base = (report.get('productionSeed') or {}).get('baseImage')
            report['productionBootstrap'] = production_bootstrap(config, bootstrapper,
                                                                 installed_base.rsplit('@', 1)[1] if installed_base else '')

    if identity_plan is None:
        install_tier(install_base)
    else:
        with installer_session(cluster, config) as session:
            install_config = dict(install_base, kubeconfig=str(session.kubeconfig))
            wait_installer_access(cluster.bound(install_config), access_checks(config, report['installerIdentity']),
                                  guards=True, guards_changed=guard_report_changed(report['installerIdentity']))
            try:
                install_tier(install_config)
            except BaseException:
                # The original failure is what the operator must see: a
                # failed restore, or a signal while restoring, is reported
                # beside it, never instead of it.
                with deferred_signals() as received:
                    try:
                        restore_state_kubeconfig(config)
                    except Exception as error:
                        print('WARNING: cannot restore the installer state kubeconfig (the next up restores it): '
                              + str(error), file=sys.stderr, flush=True)
                if received:
                    print('WARNING: signal %s received while restoring the installer state kubeconfig; the original '
                          'failure follows' % ', '.join(str(n) for n in received), file=sys.stderr, flush=True)
                raise
            with deferred_signals() as received:
                restore_state_kubeconfig(config)
            if received:
                _exit_on_signal(received[0], None)
    report['console'] = console_report(cluster, config)
    if bridge is not None:
        # Best effort: the installation is complete; a failed release keeps
        # the installer host admitted and is a warning, not a failed up.
        release = report['modelBridgeRelease'] = bridge.release(cluster, cluster_uid)
        if release and release.get('warning'):
            warning = release['warning'] + ': ' + release['detail'] + ' (' + release['remedy'] + ')'
            report.setdefault('warnings', []).append(warning)
            print('WARNING: ' + warning, file=sys.stderr, flush=True)
    if 'production' in config:
        found = production_routes(cluster, config) if production_exposure(config) == 'route' else ([], [], [])
        warning = confirm_predicted_link(link, found)
        if warning:
            report.setdefault('warnings', []).append(warning)
            print('WARNING: ' + warning, file=sys.stderr, flush=True)
        report['production'] = dict({'exposure': production_exposure(config), 'roleVars': production_role_vars(config)},
                                    **production_report(*found), **({'consoleLink': link} if link else {}))
    report['next'] = ['./install.sh openshift status --config FILE',
                      './install.sh openshift down --config FILE']
    return report


# --- teardown ---------------------------------------------------------------

def _meta(item):
    return item.get('metadata') or {}


def installer_owned(item, cluster_uid):
    """Created by the installer for this cluster: its ownership annotation,
    or the Helm release's metadata; never an object up created."""
    annotations = _meta(item).get('annotations') or {}
    if annotations.get(CREATED_BY_ANNOTATION) == CREATED_BY:
        return False
    return (annotations.get(OWNER_ANNOTATION) == cluster_uid
            or (annotations.get('meta.helm.sh/release-name') == RELEASE
                and annotations.get('meta.helm.sh/release-namespace') == RELEASE_NAMESPACE))


def helm_release(cluster):
    result = cluster.read(cluster.helm + ['list', '-n', RELEASE_NAMESPACE, '--filter', '^' + RELEASE + '$', '-o', 'json'],
                          timeout=HELM_LIST_SECONDS)
    if result.returncode != 0:
        error = (result.stderr or '').strip()
        raise ValueError('Cannot list the Helm release (helm exit %d): %s'
                         % (result.returncode, error.splitlines()[-1] if error else 'no detail'))
    releases = json.loads(result.stdout or '[]')
    return releases[0].get('status', 'unknown') if releases else None


def owned_namespaces(cluster, config, cluster_uid):
    names = []
    for item in cluster.get('namespaces'):
        meta = _meta(item)
        name = meta.get('name', '')
        if name == config['install'].get('environment', ENVIRONMENT):
            continue  # Production is never deleted by the installer (ensure_production_namespace).
        if installer_owned(item, cluster_uid) or (
                name == RELEASE_NAMESPACE and (meta.get('labels') or {}).get('app.kubernetes.io/part-of') == 'ai-sdlc'):
            names.append(name)
    return sorted(names)


def owned_cluster_objects(cluster, cluster_uid):
    found = []
    for resource in CLUSTER_SCOPED_KINDS:
        for item in cluster.get(resource):
            if (_meta(item).get('annotations') or {}).get(OWNER_ANNOTATION) == cluster_uid and installer_owned(item, cluster_uid):
                found.append({'resource': resource, 'name': _meta(item)['name']})
    return found


def owned_operators(cluster, cluster_uid, cluster_name):
    """Objects this configuration's up created, in deletion order:
    1. the KataConfig (the nodes revert and reboot; waited for);
    2. TektonConfig config, only when up created the Pipelines Subscription,
       recorded that no TektonConfig existed before, and no other
       Subscription of the package exists (waited for while the operator
       still runs, so its finalizer removes the Tekton components);
    3. each owned Subscription, then its CSV unless another Subscription of
       the same package exists;
    4. a TektonConfig the operator recreated before it was removed;
    5. the OperatorGroup, the crun RuntimeClass and the operator Namespace."""
    selector = UP_LABEL + '=' + UP_LABEL_VALUE
    found = []
    for item in cluster.get(KATA_CONFIG, selector=selector):
        if is_up_owned(item, cluster_uid, cluster_name):
            found.append({'resource': KATA_CONFIG, 'name': _meta(item)['name'], 'warning': KATA_WARNING})
    tail = []
    for package in (PIPELINES_PACKAGE, OSC_PACKAGE):
        ours, others = split_owned(package_subscriptions(cluster, package), cluster_uid, cluster_name)
        for item in ours:
            meta = _meta(item)
            if (package == PIPELINES_PACKAGE and not others
                    and (meta.get('annotations') or {}).get(TEKTON_CONFIG_PREEXISTED) == 'false'
                    and cluster.get(tekton_ci_install.TEKTON_CONFIG, tekton_ci_install.TEKTON_CONFIG_NAME) is not None):
                found.append({'resource': tekton_ci_install.TEKTON_CONFIG, 'name': tekton_ci_install.TEKTON_CONFIG_NAME})
                tail.append({'resource': tekton_ci_install.TEKTON_CONFIG, 'name': tekton_ci_install.TEKTON_CONFIG_NAME,
                             'recreatedCheck': True})
            found.append({'resource': SUBSCRIPTION, 'name': meta['name'], 'namespace': meta['namespace'], 'package': package})
            csv = (item.get('status') or {}).get('installedCSV')
            if csv and not others:
                found.append({'resource': CSV, 'name': csv, 'namespace': meta['namespace'], 'package': package})
    # CSVs whose Subscription an interrupted down already deleted: still
    # removed, once no Subscription of their package exists.
    listed = {(i['namespace'], i['name']) for i in found if i['resource'] == CSV}
    for pending in pending_csvs(cluster_name):
        key = (pending['namespace'], pending['name'])
        if (key not in listed and not package_subscriptions(cluster, pending['package'])
                and cluster.get(CSV, pending['name'], pending['namespace']) is not None):
            found.append({'resource': CSV, 'name': pending['name'], 'namespace': pending['namespace'],
                          'package': pending['package'], 'pending': True})
    found += tail
    deleted = {(i.get('namespace'), i['name']) for i in found if i['resource'] in (SUBSCRIPTION, CSV)}
    # The operator namespace and its OperatorGroup stay while anything else
    # uses them: a Subscription or CSV that this down does not remove
    # (CSVs that OLM copies into every namespace aside).
    foreign = [_meta(i).get('name') for resource in (SUBSCRIPTION, CSV)
               for i in cluster.get(resource, namespace=OSC_NAMESPACE)
               if (OSC_NAMESPACE, _meta(i).get('name')) not in deleted
               and (i.get('status') or {}).get('reason') != 'Copied']
    for resource, namespaced in ((OPERATOR_GROUP, True), ('runtimeclasses.node.k8s.io', False), ('namespaces', False)):
        for item in cluster.get(resource, selector=selector, **({'namespace': OSC_NAMESPACE} if namespaced else {})):
            if not is_up_owned(item, cluster_uid, cluster_name):
                continue
            if resource == 'namespaces' and (_meta(item).get('labels') or {}).get(bridge_egress.PROBE_LABEL):
                continue  # a modelBridge probe namespace, maybe in use: plan_down lists the stale ones apart
            entry = {'resource': resource, 'name': _meta(item)['name']}
            if namespaced:
                entry['namespace'] = _meta(item)['namespace']
            if foreign and (namespaced or (resource == 'namespaces' and entry['name'] == OSC_NAMESPACE)):
                entry['kept'] = 'still used by ' + ', '.join(sorted(foreign))
            found.append(entry)
    return found


PENDING = 'openshift-up-pending.json'


def pending_csvs(cluster_name):
    try:
        pending = json.loads((install.state_dir(cluster_name) / PENDING).read_text())
    except FileNotFoundError:
        return []
    except (OSError, ValueError):
        raise ValueError('The pending operator removal record of cluster ' + cluster_name + ' is unreadable') from None
    return [p for p in pending if isinstance(p, dict) and {'name', 'namespace', 'package'} <= set(p)]


def record_pending(cluster_name, items):
    """Before a Subscription is deleted, remember its CSV, so a retry after
    an interrupted down still removes it."""
    state = install.state_dir(cluster_name)
    state.mkdir(parents=True, exist_ok=True, mode=0o700)
    path = state / PENDING
    if items:
        path.write_text(json.dumps(items, sort_keys=True) + '\n')
    else:
        path.unlink(missing_ok=True)
        try:
            state.rmdir()  # Only when nothing else is recorded there.
        except OSError:
            pass


def csv_package(item, operators):
    """The package of a CSV entry: its pending record, or its Subscription's."""
    if item.get('package'):
        return item['package']
    for entry in operators:
        if entry['resource'] == SUBSCRIPTION and entry.get('namespace') == item['namespace']:
            return entry.get('package') or entry['name']
    return item['name'].split('.', 1)[0]


def plan_down(config, cluster, remove_operators=False):
    """Read-only: what down would delete, after verifying the cluster
    identity against the installer's ownership record."""
    cluster_uid = cluster.identity()
    recorded = check_recorded_identity(config, cluster_uid)
    plan = {'cluster': config['cluster'], 'clusterUID': cluster_uid, 'installerRecord': recorded is not None}
    if recorded is not None:
        if bridge_egress.settings(config):
            plan['modelBridge'] = bridge_egress.prune_owner(config, cluster_uid, plan=True)
        plan.update(helmRelease=helm_release(cluster), namespaces=owned_namespaces(cluster, config, cluster_uid),
                    clusterScoped=owned_cluster_objects(cluster, cluster_uid),
                    localState=str(install.state_dir(config['cluster'])))
    else:
        plan.update(helmRelease=None, namespaces=[], clusterScoped=[],
                    note='no installer ownership record for this cluster name: the installer created nothing here')
    plan['adminGroups'] = owned_admin_groups(cluster, cluster_uid, config['cluster'])
    plan['installerIdentity'] = owned_installer_identity(cluster, config, cluster_uid)
    seeder = owned_seeder(cluster, config, cluster_uid)
    if seeder:
        plan['baseSeeder'] = seeder
    usable = {i['resource'].split('.', 1)[0] for i in plan['installerIdentity']} >= {'serviceaccounts', 'clusterroles',
                                                                                       'clusterrolebindings'}
    installer_who = installer_identity.USERNAME if service_account_mode(config) and usable else 'admin'
    plan['identities'] = {'helmRelease': installer_who, 'clusterScoped': installer_who, 'namespaces': installer_who,
                          'operators': 'admin', 'adminGroups': 'admin', 'installerIdentity': 'admin (last)',
                          **({'baseSeeder': 'admin'} if seeder else {})}
    if service_account_mode(config) and not usable:
        plan['identityNote'] = ('the installer service account (or its ClusterRole or binding) up created is absent, so '
                                'down removes the installation with the configured kubeconfig')
    # modelBridge probe namespaces an interrupted session left behind; a
    # recent one may belong to a running up or status and is never listed.
    plan['probeNamespaces'] = bridge_egress.stale_namespaces(cluster, cluster_uid, config['cluster'])
    operators = owned_operators(cluster, cluster_uid, config['cluster'])
    if remove_operators:
        plan['operators'] = operators
    else:
        plan['operatorsKept'] = [i for i in operators if not i.get('recreatedCheck')]
    warnings = []
    if RELEASE_NAMESPACE in plan['namespaces']:
        warnings.append(BACKUP_WARNING)
    if any(i['resource'] == KATA_CONFIG for i in plan.get('operators', [])):
        warnings.append(KATA_WARNING)
    plan['warnings'] = warnings
    plan['destroyed'] = (['everything inside the listed namespaces, including the installation\'s Secrets, database '
                          'volume and the Helm-kept database backup PersistentVolumeClaim in ' + RELEASE_NAMESPACE]
                         if plan['namespaces'] else [])
    plan['kept'] = ['namespace ' + config['install'].get('environment', ENVIRONMENT) + ' (production)',
                    'the TektonConfig feature-flag patch (install.configureOpenShiftPipelines)',
                    'the image registry disableRedirect patch (configureImageRegistry)',
                    'operators and objects up did not create, and CRDs that OLM leaves after an operator is removed',
                    'GitHub state (labels, issues, pull requests)']
    if seeds_base(config):
        plan['kept'].insert(1, 'the project manifest variant ' + str(production_manifest_variant(config)) + ' (outside the '
                            'state directory) and the seeded base image in the production namespace\'s registry')
    return plan


def uses_installer_identity(plan):
    return plan.get('identities', {}).get('helmRelease', 'admin') != 'admin' and bool(
        plan['helmRelease'] is not None or plan['namespaces'] or plan['clusterScoped'])


def down(config, cluster, plan, installer=None, installer_cluster=None):
    """The whole teardown with one identity per tier: installer_cluster
    (the installer identity's kubeconfig) or else cluster removes the
    installation, cluster (the configured administrator) the bootstrap."""
    namespaces = down_installation(config, installer_cluster or cluster, plan)
    return down_bootstrap(config, cluster, plan, namespaces,
                          installer_identity.USERNAME if installer_cluster is not None else None)


def down_installation(config, tier, plan):
    """The installer tier of down: the Helm release, the installer's
    cluster-scoped objects and its namespaces (waited for). Returns the
    namespaces deleted."""
    limits = timeouts(config)
    if plan['helmRelease'] is not None:
        # --wait=legacy, as the installer's upgrade: Helm 4's default
        # watcher lists and watches each kind cluster-wide for a release
        # across namespaces, which the installer identity may not.
        tier.run(tier.helm + ['uninstall', RELEASE, '-n', RELEASE_NAMESPACE, '--wait=legacy', '--timeout',
                              '%ds' % limits['deleteSeconds']], capture_output=True)
    cluster_uid = plan['clusterUID']
    # Re-read after Helm: its kept namespaces still carry the release metadata.
    namespaces = owned_namespaces(tier, config, cluster_uid) if plan['installerRecord'] else []
    for item in owned_cluster_objects(tier, cluster_uid) if plan['installerRecord'] else []:
        tier.delete(item['resource'], item['name'])
    for name in namespaces:
        tier.delete('namespace', name)
    if namespaces:
        remaining = lambda: sorted(set(namespaces) & {_meta(i).get('name') for i in tier.get('namespaces')})
        tier.wait('namespaces ' + ', '.join(namespaces) + ' to be deleted', limits['deleteSeconds'],
                  lambda: (not remaining(), 'remaining: ' + ', '.join(remaining())))
    return namespaces


def down_bootstrap(config, cluster, plan, namespaces, removed_as=None):
    """The administrator tier of down, after the installer session is
    closed: operators (--remove-operators), the Group and, last, the
    installer identity."""
    limits = timeouts(config)
    cluster_uid = plan['clusterUID']
    leftovers = []
    operators = [i for i in plan.get('operators', []) if not i.get('kept')]
    csvs = [{'name': i['name'], 'namespace': i['namespace'], 'package': csv_package(i, operators)}
            for i in operators if i['resource'] == CSV]
    done = {(c['namespace'], c['name']) for c in csvs}
    if csvs:
        record_pending(config['cluster'], [p for p in pending_csvs(config['cluster'])
                                           if (p['namespace'], p['name']) not in done] + csvs)
    for item in operators:
        resource, name, namespace = item['resource'], item['name'], item.get('namespace')
        if item.get('recreatedCheck'):
            leftovers += recreated_tekton_config(cluster, limits)
            continue
        before = _meta(cluster.get(resource, name, namespace) or {}).get('uid')
        cluster.delete(resource, name, namespace)
        if resource == KATA_CONFIG:
            cluster.wait(resource + ' ' + name + ' to be deleted (the nodes revert and reboot)', limits['kataSeconds'],
                         lambda: (cluster.get(resource, name) is None, 'still present'))
        elif resource == tekton_ci_install.TEKTON_CONFIG:
            # Wait for the original object only: its finalizer, run by the
            # still-running operator, removes the Tekton components. A copy
            # the operator recreates is handled once the operator is gone.
            def original_gone(before=before):
                current = cluster.get(resource, name)
                return current is None or (before is not None and _meta(current).get('uid') != before), 'still present'

            cluster.wait(resource + ' ' + name + ' to be deleted', limits['operatorSeconds'], original_gone)
        elif resource == CSV:
            # The operator stops with its CSV; only then can nothing recreate
            # its TektonConfig.
            cluster.wait('ClusterServiceVersion ' + namespace + '/' + name + ' to be deleted', limits['operatorSeconds'],
                         lambda: (cluster.get(resource, name, namespace) is None, 'still present'))
    if csvs:
        record_pending(config['cluster'], [p for p in pending_csvs(config['cluster'])
                                           if (p['namespace'], p['name']) not in done])
    for name in plan.get('probeNamespaces', []):
        cluster.delete('namespace', name)
    # Last: until the policies are gone the Group is the administrator
    # exemption of whoever runs down.
    groups_removed = {item['name']: delete_admin_group(cluster, item, cluster_uid, config['cluster'])
                      for item in plan.get('adminGroups', [])}
    # Very last: the identity that removed the installation above.
    identity_removed = delete_installer_identity(cluster, plan.get('installerIdentity', []), cluster_uid, config['cluster'])
    # What an interrupted base image seed left in production.
    seeder_removed = delete_installer_identity(cluster, plan.get('baseSeeder', []), cluster_uid, config['cluster'])
    kept = [i['resource'] + ' ' + i['name'] + ' (' + i['kept'] + ')' for i in plan.get('operators', []) if i.get('kept')]
    if plan['installerRecord']:
        if 'modelBridge' in plan:
            bridge_egress.prune_owner(config, cluster_uid, plan=False)
        forget_state(config)
    removed = dict({k: plan.get(k) for k in ('helmRelease', 'clusterScoped', 'adminGroups', 'probeNamespaces')
                    if plan.get(k)},
                   **({'operators': operators} if operators else {}))
    return dict({'deleted': removed, 'namespaces': namespaces}, **({'leftovers': leftovers} if leftovers else {}),
                **({'adminGroupResults': groups_removed} if groups_removed else {}),
                **({'installerIdentityResults': identity_removed} if identity_removed else {}),
                **({'baseSeederResults': seeder_removed} if seeder_removed else {}),
                **({'removedAs': removed_as} if removed_as else {}),
                **({'keptInUse': kept} if kept else {}))


RECREATE_WINDOW_SECONDS = 60


def recreated_tekton_config(cluster, limits):
    """After the Pipelines CSV is gone: watch TektonConfig config for a
    bounded window, since the operator may have recreated it just before it
    stopped. A copy is deleted; one its finalizer holds is a leftover."""
    resource, name = tekton_ci_install.TEKTON_CONFIG, tekton_ci_install.TEKTON_CONFIG_NAME
    deadline = cluster.clock() + RECREATE_WINDOW_SECONDS
    while True:
        if cluster.get(resource, name) is not None:
            cluster.delete(resource, name)
            try:
                cluster.wait('the recreated ' + resource + ' ' + name + ' to be deleted', min(120, limits['operatorSeconds']),
                             lambda: (cluster.get(resource, name) is None, 'still present'))
            except ValueError:
                return [resource + ' ' + name + ' (recreated by the operator before it stopped and held by its finalizer; '
                        'remove the finalizer by hand)']
            return []
        if cluster.clock() >= deadline:
            return []
        cluster.sleep(POLL_SECONDS)


def forget_plan(config):
    state = install.state_dir(config['cluster'])
    plan = {'localState': str(state) if state.exists() else None}
    if not state.exists():
        return plan
    marker = state / openshift_install.MARKER
    if state.is_symlink() or marker.is_symlink() or not state.is_dir():
        raise ValueError('The installer state is not a plain directory or record; refusing')
    if not marker.exists():
        entries = list(state.iterdir())
        if len(entries) != 1 or entries[0].name != PENDING or not entries[0].is_file() or entries[0].is_symlink():
            raise ValueError('The state of cluster ' + config['cluster'] + ' is not an OpenShift installation; refusing')
    else:
        import install_repository_rotate
        try:
            parked = install_repository_rotate.unbound_record(state)
        except install_repository_rotate.Refused:
            parked = {'repository': 'an unreadable served record'}
        warnings = []
        if parked is not None:
            # #1757 S6: the cluster stays unbound, and only this state names
            # what it is parked on (a later connect --restore needs it).
            warnings.append('The installation is unbound (parked on ' + str(parked.get('repository')) + '): '
                            'forgetting its state drops the parked binding and its restore records while the '
                            'cluster stays unbound; connect or restore it first, or run down to remove it')
        try:
            intent = install_repository_rotate.read_intent(state)
        except install_repository_rotate.Refused:
            intent = {'planDigest': 'unreadable', 'phase': 'unreadable', 'plan': {'operation': 'disconnect'}}
        if intent is not None and install_repository_rotate.disconnecting(intent):
            # Only this state can resume or roll back the disconnect; the
            # cluster may already be annotated unbound and scaled down.
            warnings.append('A repository disconnect is interrupted (plan ' + str(intent['planDigest']) + ', phase '
                            + str(intent['phase']) + '): forgetting its state would drop the intent that resumes or '
                            'rolls it back while the cluster may stay annotated unbound, so --forget-state is refused '
                            'until it is resumed, rolled back or abandoned')
        if intent is not None and install_repository_rotate.connecting(intent):
            # #1757 S7c: only this state resumes, rolls back or abandons the
            # connect; the cluster carries its marker and database token.
            warnings.append('A repository connect is interrupted (plan ' + str(intent['planDigest']) + ', phase '
                            + str(intent['phase']) + '): forgetting its state would drop the intent that resumes or '
                            'rolls it back while its marker and token stay, so --forget-state is refused until it is '
                            'resumed, rolled back or abandoned')
        if intent is not None and install_repository_rotate.setting_home(intent):
            # #1757 S8b: only this state resumes, rolls back or abandons the
            # set-home; the cluster carries its marker and database token.
            warnings.append('A repository set-home is interrupted (plan ' + str(intent['planDigest']) + ', phase '
                            + str(intent['phase']) + '): forgetting its state would drop the intent that resumes, '
                            'rolls back or abandons it while its marker and token stay, so --forget-state is refused '
                            'until it is resumed, rolled back or abandoned')
        if warnings:
            plan['warnings'] = warnings
    if marker.exists() and bridge_egress.settings(config):
        record = ownership_record(config)
        uid = record.get('clusterUID') if isinstance(record, dict) else None
        if not isinstance(uid, str) or not uid.strip() or record.get('cluster', config['cluster']) != config['cluster']:
            raise ValueError('Invalid installer ownership record; refusing')
        plan['modelBridge'] = bridge_egress.prune_owner(config, uid, plan=True)
    return plan


def forget_state(config):
    """Remove the installer's local state of this OpenShift cluster name (the
    ownership record and the kubeconfig copy); never another platform's."""
    state = install.state_dir(config['cluster'])
    if not state.exists():
        return None
    if state.is_symlink() or state.resolve().parent != state.parent.resolve():
        raise ValueError('The state directory of cluster ' + config['cluster'] + ' is not a plain directory; refusing')
    if not (state / openshift_install.MARKER).exists():
        # An interrupted operators-only down (no installer record) leaves only
        # its pending CSV record: that alone is safe to forget.
        entries = list(state.iterdir())
        if entries and all(e.name == PENDING and e.is_file() and not e.is_symlink() for e in entries):
            (state / PENDING).unlink()
            state.rmdir()
            return str(state)
        raise ValueError('The state of cluster ' + config['cluster'] + ' is not an OpenShift installation; refusing')
    shutil.rmtree(state)
    return str(state)


def confirm(config, plan=None, prompt=input, interactive=None):
    interactive = sys.stdin.isatty() if interactive is None else interactive
    if not interactive:
        raise ValueError('Refusing to delete without confirmation: rerun with --yes')
    for warning in (plan or {}).get('warnings', []):
        print('WARNING: ' + warning, file=sys.stderr)
    answer = prompt('Type the cluster name (' + config['cluster'] + ') to delete what is listed above: ')
    if answer.strip() != config['cluster']:
        raise ValueError('Confirmation did not match; nothing was deleted')


# --- status -----------------------------------------------------------------

def subscription_status(cluster, package, cluster_uid, cluster_name):
    """The package's Subscription (any name or namespace; the one up created first)."""
    ours, others = split_owned(package_subscriptions(cluster, package), cluster_uid, cluster_name)
    if not ours and not others:
        return {'subscription': 'absent'}
    current = (ours or others)[0]
    namespace = _meta(current).get('namespace')
    status = current.get('status') or {}
    csv = status.get('installedCSV')
    phase = ((cluster.get(CSV, csv, namespace) or {}).get('status') or {}).get('phase') if csv else None
    spec = current.get('spec') or {}
    report = {'subscription': status.get('state') or 'unknown', 'name': _meta(current).get('name'), 'namespace': namespace,
              'channel': spec.get('channel'), 'installPlanApproval': spec.get('installPlanApproval') or 'Automatic',
              'installedCSV': csv, 'phase': phase, 'createdByUp': bool(ours),
              'otherSubscriptions': len(others) - (0 if ours else 1)}
    if spec.get('startingCSV'):
        report['startingCSV'] = spec['startingCSV']
    pending = pending_install_plan(cluster, current)
    if pending is not None:
        report['upgradePending' if csv else 'installPending'] = dict(pending, approve=approve_command(pending['namespace'],
                                                                                                     pending['name']))
    return report


def status(config, cluster, installer=None):
    """Read-only, including local state: each layer's state and the
    installation's workloads. It never runs the installer, whose status
    rewrites the saved kubeconfig."""
    cluster_uid = cluster.identity()
    rc = runtime_class(config)
    runtime = cluster.get('runtimeclass', rc)
    report = {'cluster': config['cluster'], 'clusterUID': cluster_uid,
              'operators': {'openshiftPipelines': subscription_status(cluster, PIPELINES_PACKAGE, cluster_uid, config['cluster']),
                            'sandboxedContainers': subscription_status(cluster, OSC_PACKAGE, cluster_uid, config['cluster'])},
              'tektonGaps': tekton_ci_install.openshift_pipelines_gaps(cluster.run, cluster.kubectl),
              'runtimeClass': {'name': rc, 'present': runtime is not None,
                               **({'handler': runtime.get('handler')} if runtime else {})}}
    if rc == KATA_RUNTIME_CLASS:
        configs = cluster.get(KATA_CONFIG)
        if configs:
            state = kata_nodes(cluster, configs[0])
            report['kata'] = {k: state[k] for k in ('kataConfig', 'poolSelector', 'inProgress', 'installed', 'installing',
                                                    'waitingToInstall', 'failedToInstall', 'scheduledWithoutRuntime')}
            if state['stale']:
                # Listed by the operator but no longer selected or labelled.
                report['kata']['staleWaiting'] = state['stale']
            problems = []
            if not state['installed']:
                problems.append('no node has the kata runtime installed')
            if state['runtimeClass'] and not state['scheduled']:
                problems.append('RuntimeClass kata selects no node')
            if state['scheduledWithoutRuntime']:
                problems.append('kata pods can be scheduled onto nodes without the runtime ("failed to find runtime '
                                'handler kata"): ' + ', '.join(state['scheduledWithoutRuntime']))
            if state['stuck'] and not state['inProgress']:
                problems.append('nodes wait or failed to install kata with no rollout in progress: ' + ', '.join(state['stuck']))
            report['kata']['problems'] = problems
        elif config.get('operators', {}).get('sandbox', {}).get('mode') == 'kata':
            report['kata'] = {'kataConfig': None, 'problems': ['no KataConfig']}
    if (config['install'].get('deliveryRegistry') or {}).get('mode') == 'internal':
        spec = (cluster.get(delivery_registry.IMAGE_REGISTRY_CONFIG, 'cluster') or {}).get('spec') or {}
        report['imageRegistry'] = {'managementState': spec.get('managementState'),
                                   'storage': sorted(spec.get('storage') or {}), 'disableRedirect': spec.get('disableRedirect') is True}
    recorded = ownership_record(config)
    if recorded is None:
        report['installer'] = {'installed': False, 'note': 'no installer record for this cluster name'}
    elif recorded.get('clusterUID') != cluster_uid:
        report['installer'] = {'installed': False, 'note': 'the local record belongs to another cluster (recreated?)'}
    else:
        report['installer'] = dict(workloads(cluster, config), recorded=True)
        # The local repository rotation record (#1644); the database's
        # connection history is ./install.sh openshift repository status.
        import install_repository_rotate as rotation
        state = install.state_dir(config['cluster'])
        # The served repository is the live policy's (an interrupted
        # rotation may already serve its target); the local record gives
        # the home, the history and an interrupted rotation.
        authority = cluster.get('configmap', rotation.AUTHORITY, rotation.NAMESPACE) or {}
        try:
            served = json.loads(authority.get('data', {}).get('policy.json', '{}')).get('repository')
        except ValueError:
            served = None
        report['repository'] = rotation.binding_summary(state, served, authority)
    report['installerIdentity'] = installer_identity_status(cluster, config, cluster_uid, recorded)
    if config['install'].get('tektonCI'):
        observation = tekton_ci_install.observe_openshift(cluster.run, cluster.kubectl)
        report['tektonCI'] = {'pipelines': len(observation['pipelines']), 'tasks': len(observation['tasks']),
                              'ready': observation['ready']}
        # #1394: tektonConfig itself does not change ready; but in the
        # templates deadlock the addon gap (openshift_pipelines_gaps, read as
        # the administrator) makes tektonCI.ready, and so ready, false.
        current = cluster.get(tekton_ci_install.TEKTON_CONFIG, tekton_ci_install.TEKTON_CONFIG_NAME)
        ready, detail = tekton_config_ready(cluster, current)
        templates = tekton_ci_install.addon_params(current).get('pipelineTemplates')
        report['tektonConfig'] = {'ready': ready, 'state': detail,
                                  'pipelineTemplates': sanitized(templates, 16) if templates else 'operator default (on)'}
        if not ready:
            report['tektonConfig']['failingComponents'] = tekton_components_detail(cluster)
            report['tektonConfig']['templatesBlocking'] = templates_blocking(cluster, current)
    report['consoleRoutes'] = console_routes(cluster)[0]
    report['console'] = console_report(cluster, config)
    prerequisites = route_prerequisites.status(cluster, config, RELEASE_NAMESPACE)
    if prerequisites is not None:
        report['consoleRoutePrerequisites'] = prerequisites
    if production_exposure(config) == 'route':
        report['production'] = dict({'exposure': 'route'}, **production_report(*production_routes(cluster, config)))
    report['ready'] = bool(report['installer'].get('installed') and report['runtimeClass']['present']
                           and (report.get('tektonCI', {}).get('ready', True))
                           and not report.get('kata', {}).get('problems')
                           and not report.get('consoleRoutePrerequisites', {}).get('problems'))
    bridge = bridge_egress.status(cluster, config, cluster_uid)
    if bridge is not None:
        report['modelBridge'] = bridge
        report['ready'] = report['ready'] and not bridge['problems']
    if operator_credential.enabled(config):
        credential = operator_credential.Credential(config, cluster.binaries['kubectl'], cluster.run)
        try:
            report['operatorCredential'] = operator_credential.status(credential)
        except operator_credential.CredentialError as error:
            report['operatorCredential'] = {'configured': True, 'problem': str(error)}
    return report


SESSION_LOCK_SUFFIX = '.openshift-session.lock'


def refuse_interrupted_rotation(config):
    """Refused while a repository rotation of this installation is
    interrupted (install_repository_rotate.refuse_interrupted)."""
    import install_repository_rotate
    install_repository_rotate.refuse_interrupted(install.state_dir(config['cluster']))


def refuse_other_repository(config):
    """up for another repository than the one a finished rotation left this
    cluster serving is refused before prerequisites or the production role
    run (the child installer would refuse it only then)."""
    import install_repository_rotate
    install_repository_rotate.refuse_other_repository(install.state_dir(config['cluster']),
                                                      config['install']['repository'])


def refuse_unbound(config, action):
    """An openshift action of an unbound installation (#1757 S5): up would
    serve a repository again and is refused before prerequisites, the
    operator credential bootstrap or the production role run; down and
    bridge-sync (install.UNBOUND_SAFE) still run."""
    import install_repository_rotate
    install_repository_rotate.refuse_unbound(install.state_dir(config['cluster']), 'openshift ' + action)


def session_lock_path(config):
    """Beside the cluster's state directory (never inside it: an empty state
    directory must not look like an installation)."""
    return install.state_dir(config['cluster']).parent / ('.' + config['cluster'] + SESSION_LOCK_SUFFIX)


@contextmanager
def session_lock(config, wait=True):
    """One up, down or bridge-sync of a cluster name at a time (#1264): a
    bridge-sync (the timer) during up would drop the installer host that up
    admitted for the installer run. Yields whether the lock is held; wait
    blocks until the running session ends."""
    path = session_lock_path(config)
    path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    fd = os.open(path, os.O_RDWR | os.O_CREAT | os.O_CLOEXEC, 0o600)
    try:
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            held = True
        except BlockingIOError:
            held = False
            if wait:
                print('Another up, down or bridge-sync of cluster ' + config['cluster'] + ' is running; waiting for it '
                      'to end', file=sys.stderr, flush=True)
                fcntl.flock(fd, fcntl.LOCK_EX)
                held = True
        yield held
    finally:
        os.close(fd)


def bridge_sync(config, cluster, prepare=None):
    """Only up's modelBridge step (#1264): measure every node, rewrite
    CLUSTER_EGRESS when it differs, restart Caddy and check 401 from every
    node, for an installation this workstation recorded on this cluster. It
    is what a cluster restart that changed the node egress needs, without
    the operators, the installer or a release. The installer host stays
    admitted only when a successful up would keep it there."""
    if bridge_egress.settings(config) is None:
        raise ValueError('bridge-sync needs the modelBridge block in the configuration (' + bridge_egress.DOCS
                         + '). Nothing was changed')
    cluster_uid = cluster.identity()
    recorded = ownership_record(config)
    if recorded is None or recorded.get('clusterUID') != cluster_uid:
        raise ValueError('This workstation has no installer record of cluster ' + config['cluster'] + ' with identity '
                         + cluster_uid + ' (run ./install.sh openshift up first, or the cluster was recreated); '
                         'bridge-sync only corrects the allowlist of an installation it owns. Nothing was changed')
    settings = bridge_egress.settings(config)
    keep_host = settings['admitInstallerHost'] and not settings['releaseInstallerHost']
    # Without the host, its public address is not looked up either.
    bridge = (prepare or bridge_egress.prepare)(config, with_host=keep_host)
    return {'cluster': config['cluster'], 'clusterUID': cluster_uid,
            'modelBridge': bridge.admit(cluster, cluster_uid, with_host=keep_host)}


def expected_workloads(config):
    spec = config['install']
    names = ['deployment/ai-sdlc-' + name for name in install.COMPONENT_NAMES.values()]
    names += ['deployment/ai-sdlc-verifier'] if spec['profile'] == 'verification' else []
    names += ['deployment/' + install.CONSOLE_SERVICE] if spec.get('flowConsole') else []
    names += ['deployment/' + install.DELIVERY_DEPLOYMENT] if spec.get('delivery') else []
    return ['statefulset/ai-sdlc-postgres'] + names


def workloads(cluster, config):
    """Read-only: every workload the configuration installs exists in the
    release namespace with all its replicas ready. A connection record alone
    (an installation that stopped before the release) is not installed."""
    found = {}
    for kind in ('deployments', 'statefulsets'):
        for item in cluster.get(kind + '.apps', namespace=RELEASE_NAMESPACE):
            found[kind[:-1] + '/' + _meta(item).get('name', '')] = item
    missing, unready = [], []
    for name in expected_workloads(config):
        item = found.get(name)
        if item is None:
            missing.append(name)
            continue
        desired = (item.get('spec') or {}).get('replicas', 1)
        if desired < 1 or (item.get('status') or {}).get('readyReplicas', 0) < desired:
            unready.append(name)
    return {'installed': not missing and not unready, 'release': helm_release(cluster),
            **({'missing': missing} if missing else {}), **({'notReady': unready} if unready else {})}


# --- entry point ------------------------------------------------------------

def cluster_tools(download):
    """The pinned helm and kubectl: downloaded by up, otherwise only read
    from the cache (run ./install.sh tools first)."""
    if download:
        return install.tools(install.tool_cache(), ('helm', 'kubectl'))
    import install_doctor
    _, binaries = install_doctor.tools_check(install.tool_cache())
    if not {'helm', 'kubectl'} <= set(binaries):
        raise ValueError('The pinned helm and kubectl are not in the cache; run ./install.sh tools first')
    return binaries


def _exit_on_signal(number, frame):
    raise SystemExit(128 + number)


@contextmanager
def deferred_signals():
    """SIGINT, SIGTERM and SIGHUP are recorded, not raised, inside the
    block (the restore of the state kubeconfig), so a signal can neither
    interrupt the restore nor replace the failure being reported. Yields the
    list of signals received; outside the main thread it records nothing."""
    received = []
    if threading.current_thread() is not threading.main_thread():
        yield received
        return
    previous = {number: signal.signal(number, lambda number, frame: received.append(number))
                for number in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP)}
    try:
        yield received
    finally:
        for number, handler in previous.items():
            signal.signal(number, handler if handler is not None else signal.SIG_DFL)


def main(argv=None, binaries=None, runner=install.run, installer=run_installer, prompt=input, interactive=None,
         sleep=time.sleep, clock=time.monotonic):
    """SIGTERM and SIGHUP end the run as SystemExit, like SIGINT's
    KeyboardInterrupt: every finally and __exit__ runs, so the installer
    session's directory is removed and the state kubeconfig restored."""
    previous = {}
    if threading.current_thread() is threading.main_thread():
        for number in (signal.SIGTERM, signal.SIGHUP):
            previous[number] = signal.signal(number, _exit_on_signal)
    try:
        return _main(argv, binaries, runner, installer, prompt, interactive, sleep, clock)
    finally:
        for number, handler in previous.items():
            signal.signal(number, handler)


def _main(argv, binaries, runner, installer, prompt, interactive, sleep, clock):
    if argv and argv[0] == 'repository':
        # The audited repository rotation (#1643), the OpenShift overlay.
        return repository_rotate(argv[1:], binaries, runner, installer)
    parser = argparse.ArgumentParser(prog='install.sh openshift', description=__doc__.split('\n\n')[0])
    parser.add_argument('action', choices=['up', 'down', 'status', 'bridge-sync', 'credentials'],
                        help='bridge-sync: only re-measure the node egress and correct the modelBridge allowlist (#1264); '
                             'credentials: the operator credential (docs/operations/openshift-operator-credential.md)')
    parser.add_argument('operation', nargs='?', choices=CREDENTIAL_OPERATIONS,
                        help='credentials only: bootstrap (once, as a cluster administrator), refresh, status or revoke')
    parser.add_argument('--config', type=Path, required=True, help='OpenShift beta configuration (examples/openshift-beta.json)')
    parser.add_argument('--plan', action='store_true', help='up: print every step offline; down: list what would be deleted (read-only)')
    parser.add_argument('--yes', action='store_true', help='down, credentials revoke: delete without the confirmation prompt')
    parser.add_argument('--remove-operators', action='store_true',
                        help='down: also remove the operators, KataConfig and RuntimeClass that up created (never others)')
    parser.add_argument('--accept-stranding', action='store_true',
                        help='up: proceed although published pull requests of running work items still wait for '
                        'their merge; an upgrade that changes images or configuration strands them, and after the '
                        'settle period each is closed and its issue delivered again. Orphaned publications never '
                        'need it (docs/operations/merge-controller.md#stranded-publications)')
    parser.add_argument('--refresh-model-credential', action='store_true',
                        help='up: replace the installed model endpoint token with install.modelCredentialFile '
                        '(rotation; docs/operations/bring-your-own-model.md#rotate-the-token)')
    parser.add_argument('--forget-state', action='store_true',
                        help='down: remove the bridge owner and local installer state of this cluster name (for a cluster already destroyed)')
    parser.add_argument('--admin-user', help='credentials bootstrap or revoke: log in once as this cluster administrator '
                        '(OpenShift OAuth); the password comes from --password-stdin or --password-fd, never an argument')
    parser.add_argument('--password-stdin', action='store_true', help='with --admin-user: read the password from stdin '
                        '(a terminal prompts without echo)')
    parser.add_argument('--password-fd', type=int, metavar='N', help='with --admin-user: read the password from file '
                        'descriptor N')
    parser.add_argument('--oauth-ca-file', type=Path, help='with --admin-user: the CA of the OAuth server\'s certificate, '
                        'when neither the system roots nor the kubeconfig\'s CA sign it')
    parser.add_argument('--if-due', action='store_true', help='credentials refresh: renew only once half the token '
                        'lifetime has passed (the timer)')
    parser.add_argument('--local-only', action='store_true', help='credentials revoke: only remove the local files '
                        '(for a cluster that no longer exists)')
    args = parser.parse_args(argv)
    credential_flags = (args.admin_user is not None or args.password_stdin or args.password_fd is not None
                        or args.oauth_ca_file is not None or args.if_due or args.local_only)
    if (args.action == 'credentials') != (args.operation is not None):
        raise ValueError('credentials takes one operation (' + ', '.join(CREDENTIAL_OPERATIONS) + '); other actions take none')
    if args.action != 'credentials' and credential_flags:
        raise ValueError('--admin-user, --password-stdin, --password-fd, --oauth-ca-file, --if-due and --local-only apply '
                         'to credentials only')
    # Before the credentials dispatch, so credentials never ignores it.
    if args.refresh_model_credential and args.action != 'up':
        raise ValueError('--refresh-model-credential applies to up only')
    if args.accept_stranding and (args.action != 'up' or args.plan):
        raise ValueError('--accept-stranding applies to up only')
    if args.action == 'credentials':
        return credentials(args, load(args.config, 'credentials'), binaries, runner, prompt, interactive, sleep, clock)
    if args.action != 'down' and (args.yes or args.remove_operators or args.forget_state):
        raise ValueError('--yes, --remove-operators and --forget-state apply to down only')
    if args.action == 'status' and args.plan:
        raise ValueError('status is read-only; --plan applies to up and down')
    if args.action == 'bridge-sync' and args.plan:
        raise ValueError('--plan applies to up and down; ./install.sh openshift status shows the drift bridge-sync corrects')
    if args.forget_state and args.remove_operators:
        raise ValueError('--forget-state touches no cluster; it takes no --remove-operators')
    config = load(args.config, args.action)
    if args.action in ('up', 'down', 'bridge-sync') and not args.plan:
        # An interrupted repository rotation (#1643) is resumed before
        # anything else changes this installation; the installer run up
        # starts as a child takes the rotation lock itself. Checked again
        # once the session lock is held (a rotation holds it too).
        refuse_interrupted_rotation(config)
        refuse_unbound(config, args.action)
        if args.action == 'up':
            # Before the operator credential bootstrap (an effect) too.
            refuse_other_repository(config)
    if args.refresh_model_credential:
        if not config['install'].get('modelCredentialFile'):
            raise ValueError('--refresh-model-credential needs install.modelCredentialFile: the file with the new token')
        config['refreshModelCredential'] = True
    if args.accept_stranding:
        config['acceptStranding'] = True
    if args.action == 'up' and args.plan:
        print(json.dumps(plan_up(config), indent=2))
        return 0
    if args.forget_state:
        plan = forget_plan(config)
        if args.plan:
            print(json.dumps(plan, indent=2))
            return 0
        if not args.yes:
            print(json.dumps(plan, indent=2), file=sys.stderr)
            confirm(config, plan, prompt, interactive)
        with session_lock(config):
            refuse_interrupted_rotation(config)
            if forget_plan(config) != plan:
                raise ValueError('Installer or bridge state changed; review the plan again')
            if 'modelBridge' in plan:
                plan['modelBridge'] = bridge_egress.prune_owner(config, plan['modelBridge']['clusterUID'], plan=False)
            plan['forgotten'] = forget_state(config)
            print(json.dumps(plan, indent=2))
        return 0
    binaries = binaries or cluster_tools(args.action == 'up')
    # Refused before any change (#1508), so before an operator credential
    # bootstrap too: a recorded installation whose credential is not
    # bootstrapped yet cannot ask its release manager which publications
    # an upgrade strands (#1674), so every open one counts (the fallback).
    # Otherwise up checks first thing, with the release manager's answer.
    if (args.action == 'up' and operator_credential.enabled(config)
            and not operator_credential.Credential(config, binaries['kubectl'], runner).exists()):
        stranding_check(config, ownership_record(config) is not None, inspect=_credential_pending)
    config = activate_operator_credential(config, args, binaries, runner, sleep, clock)
    if not Path(config['kubeconfig']).is_file():
        raise ValueError('The kubeconfig does not exist: ' + config['kubeconfig'])
    cluster = Cluster(config, binaries, runner, sleep, clock)
    if args.action == 'status':
        report = status(config, cluster, installer)
        print(json.dumps(report, indent=2))
        return 0 if report['ready'] else 1
    if args.action == 'bridge-sync':
        with session_lock(config, wait=False) as held:
            if not held:
                # The timer's next tick corrects what the running session leaves.
                print(json.dumps({'cluster': config['cluster'], 'skipped': 'another up, down or bridge-sync of this '
                                  'cluster is running'}, indent=2))
                return 0
            refuse_interrupted_rotation(config)
            print(json.dumps(bridge_sync(config, cluster), indent=2))
            return 0
    if args.plan:
        # down --plan is read-only: it never waits for a running session.
        print(json.dumps(plan_down(config, cluster, args.remove_operators), indent=2))
        return 0
    with session_lock(config):
        refuse_interrupted_rotation(config)
        refuse_unbound(config, args.action)
        if args.action == 'up':
            refuse_other_repository(config)
            print(json.dumps(up(config, cluster, installer), indent=2))
            return 0
        plan = plan_down(config, cluster, args.remove_operators)
        print(json.dumps(plan, indent=2))
        if (not plan['installerRecord'] and not plan.get('operators') and not plan.get('adminGroups')
                and not plan.get('installerIdentity') and not plan.get('baseSeeder') and not plan.get('probeNamespaces')):
            return 0  # Nothing this installation created is listed.
        if not args.yes:
            confirm(config, plan, prompt, interactive)
        else:
            for warning in plan['warnings']:
                print('WARNING: ' + warning, file=sys.stderr)
        if uses_installer_identity(plan):
            with installer_session(cluster, config) as session:
                namespaces = down_installation(config, cluster.bound(dict(config, kubeconfig=str(session.kubeconfig))), plan)
            # The installer token is gone before any administrator step.
            result = down_bootstrap(config, cluster, plan, namespaces, installer_identity.USERNAME)
        else:
            result = down(config, cluster, plan)
        if operator_credential.enabled(config):
            result['operatorCredential'] = ('kept: the operator identity (' + operator_credential.USERNAME + ') and its '
                                            'kubeconfig survive down, so the next up needs no administrator login; '
                                            './install.sh openshift credentials revoke --config FILE removes them')
        print(json.dumps(result, indent=2))
        return 0


CREDENTIAL_OPERATIONS = ('bootstrap', 'refresh', 'status', 'revoke')


def recorded_cluster_uid(config):
    recorded = ownership_record(config)
    return recorded.get('clusterUID') if isinstance(recorded, dict) else None


def _credential_pending(repository):
    raise install_stranding_preflight.Unavailable('the operator credential is not bootstrapped yet, so the release manager '
                                          'cannot be asked before this change')


def activate_operator_credential(config, args, binaries, runner, sleep=time.sleep, clock=time.monotonic):
    """The configuration every command then uses: with operatorCredential,
    its kubeconfig (renewed first when due), bootstrapped by the first up
    with the configured administrator kubeconfig. Without the block, or
    before the bootstrap for other commands, the configuration as it is."""
    if not operator_credential.enabled(config):
        return config
    credential = operator_credential.Credential(config, binaries['kubectl'], runner)
    if not credential.exists():
        if args.action != 'up':
            print('NOTE: operatorCredential is configured but not bootstrapped yet; using the configured kubeconfig. '
                  'The next up, or ' + operator_credential.bootstrap_command(args.config) + ', bootstraps it',
                  file=sys.stderr, flush=True)
            return config
        if not Path(config['kubeconfig']).is_file():
            raise ValueError('The kubeconfig does not exist: ' + config['kubeconfig'] + ' (the first up bootstraps the '
                             'operator credential with it)')
        with session_lock(config):
            report = operator_credential.bootstrap(credential, config['kubeconfig'], args.config,
                                                   recorded_cluster_uid(config), sleep=sleep, clock=clock)
    else:
        # status, down --plan and repository rotate --plan are read-only: no
        # TokenRequest, no write.
        read_only = args.action == 'status' or (args.action in ('down', 'rotate') and getattr(args, 'plan', False))
        report = operator_credential.ensure(credential, args.config, read_only=read_only)
    print(json.dumps({'operatorCredential': report}, indent=2), file=sys.stderr, flush=True)
    return dict(config, kubeconfig=str(credential.kubeconfig))


@contextmanager
def bootstrap_administrator(args, config, binaries, runner):
    """The administrator kubeconfig of a bootstrap or revoke: a one-time
    login (--admin-user, the password from stdin or a descriptor, the OAuth
    token revoked on exit) or the configured kubeconfig."""
    if args.admin_user is None:
        if args.password_stdin or args.password_fd is not None or args.oauth_ca_file is not None:
            raise ValueError('--password-stdin, --password-fd and --oauth-ca-file need --admin-user')
        yield config['kubeconfig']
        return
    if not _USER.fullmatch(args.admin_user):
        raise ValueError('--admin-user is not a valid OpenShift user name')
    if args.password_stdin and args.password_fd is not None:
        raise ValueError('Choose one of --password-stdin and --password-fd')
    if not Path(config['kubeconfig']).is_file():
        raise ValueError('The kubeconfig does not exist: ' + config['kubeconfig'] + ' (the login reads the cluster\'s '
                         'server and CA from it; an expired token in it is fine)')
    with operator_credential.administrator_login(
            runner, binaries['kubectl'], config['kubeconfig'], config['context'], args.admin_user,
            lambda: operator_credential.read_password(args.password_stdin, args.password_fd),
            ca_file=args.oauth_ca_file) as kubeconfig:
        yield str(kubeconfig)


def credentials(args, config, binaries, runner, prompt=input, interactive=None, sleep=time.sleep, clock=time.monotonic):
    """./install.sh openshift credentials bootstrap|refresh|status|revoke."""
    if args.plan or args.remove_operators or args.forget_state:
        raise ValueError('credentials takes no --plan, --remove-operators or --forget-state')
    if args.operation != 'revoke' and (args.yes or args.local_only):
        raise ValueError('--yes and --local-only apply to credentials revoke only')
    if args.operation != 'refresh' and args.if_due:
        raise ValueError('--if-due applies to credentials refresh only')
    if args.operation not in ('bootstrap', 'revoke') and args.admin_user is not None:
        raise ValueError('--admin-user applies to credentials bootstrap and revoke only')
    if args.operation == 'bootstrap' and not operator_credential.enabled(config):
        # The block the bootstrap records must be valid for this file.
        operator_credential.validate(dict(config, operatorCredential={}), _integer, _string, _bool, _fields)
    elif not operator_credential.enabled(config):
        raise ValueError('The configuration has no operatorCredential block; run ' + operator_credential.bootstrap_command(
            args.config))
    binaries = binaries or cluster_tools(False)
    credential = operator_credential.Credential(config, binaries['kubectl'], runner)
    if args.operation == 'status':
        report = operator_credential.status(credential)
        print(json.dumps(report, indent=2))
        return 0 if report.get('valid') else 1
    if args.operation == 'refresh':
        if not credential.exists():
            raise ValueError('The operator credential is not bootstrapped (' + str(credential.kubeconfig) + '); run '
                             + operator_credential.bootstrap_command(args.config))
        report = operator_credential.ensure(credential, args.config, force=not args.if_due, if_due=args.if_due)
        print(json.dumps(report, indent=2))
        # A failed renewal fails the command (and the timer's unit), even
        # while the current token stays usable.
        return 1 if 'renewalFailed' in report else 0
    if args.operation == 'bootstrap':
        with session_lock(config), bootstrap_administrator(args, config, binaries, runner) as admin:
            report = operator_credential.bootstrap(credential, admin, args.config, recorded_cluster_uid(config),
                                                   sleep=sleep, clock=clock)
        print(json.dumps(report, indent=2))
        return 0
    if not args.yes:
        interactive = sys.stdin.isatty() if interactive is None else interactive
        if not interactive or args.password_stdin:
            raise ValueError('Refusing to revoke without confirmation: rerun with --yes')
        answer = prompt('Type the cluster name (' + config['cluster'] + ') to revoke its operator credential: ')
        if answer.strip() != config['cluster']:
            raise ValueError('Confirmation did not match; nothing was revoked')
    with session_lock(config):
        if args.local_only:
            report = operator_credential.revoke(credential, local_only=True)
        else:
            with bootstrap_administrator(args, config, binaries, runner) as admin:
                report = operator_credential.revoke(credential, admin)
        report['configBlockRemoved'] = operator_credential.remove_from_config(args.config)
        state_copy = restore_state_after_revoke(config, credential)
        if state_copy:
            report['stateKubeconfig'] = state_copy
    print(json.dumps(report, indent=2))
    return 0


def restore_state_after_revoke(config, credential):
    """The installer's state copy of the kubeconfig names the operator
    token file after up ran with the credential: once revoked, it becomes
    the configured kubeconfig again (as restore_state_kubeconfig does), or
    is reported when that file is gone."""
    target = install.state_dir(config['cluster']) / 'kubeconfig'
    try:
        document = json.loads(target.read_text()) if target.is_file() and not target.is_symlink() else None
    except (OSError, ValueError):
        document = None
    users = document.get('users') if isinstance(document, dict) else None
    named = [((u or {}).get('user') or {}).get('tokenFile') for u in users or [] if isinstance(u, dict)]
    if str(credential.token_file) not in named:
        return None
    if Path(config['kubeconfig']).is_file():
        restore_state_kubeconfig(config)
        return 'restored to the configured kubeconfig (it named the revoked operator token)'
    return ('names the revoked operator token and the configured kubeconfig is missing: ./install.sh console and the '
            'production role fail until the next up')


if __name__ == '__main__':
    try:
        sys.exit(main())
    except (ValueError, OSError, subprocess.SubprocessError) as error:
        print('openshift: ' + install.failure_message(error), file=sys.stderr)
        sys.exit(1)
