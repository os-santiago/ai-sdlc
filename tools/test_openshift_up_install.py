"""./install.sh openshift up|down|status against a mocked OpenShift cluster."""
import copy
import io
import json
import subprocess
import os
from contextlib import redirect_stdout, redirect_stderr
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import install
import openshift_install
import openshift_up as up
import install_stranding_preflight
import tekton_ci_install

EXAMPLE = install.ROOT / 'examples/openshift-beta.json'
UID = 'kube-system-uid-1'
ALIASES = {'runtimeclass': 'runtimeclasses.node.k8s.io', 'namespace': 'namespaces', 'route': 'routes.route.openshift.io',
           'pod': 'pods'}
KIND_RESOURCE = {'Subscription': up.SUBSCRIPTION, 'Namespace': 'namespaces', 'OperatorGroup': up.OPERATOR_GROUP,
                 'KataConfig': up.KATA_CONFIG, 'RuntimeClass': 'runtimeclasses.node.k8s.io',
                 'ValidatingAdmissionPolicy': 'validatingadmissionpolicies.admissionregistration.k8s.io',
                 'ValidatingAdmissionPolicyBinding': 'validatingadmissionpolicybindings.admissionregistration.k8s.io',
                 'Group': up.GROUP, 'Node': 'nodes',
                 'ServiceAccount': 'serviceaccounts', 'ClusterRole': 'clusterroles.rbac.authorization.k8s.io',
                 'ClusterRoleBinding': 'clusterrolebindings.rbac.authorization.k8s.io',
                 'Role': 'roles.rbac.authorization.k8s.io', 'RoleBinding': 'rolebindings.rbac.authorization.k8s.io',
                 'Pod': 'pods', 'Secret': 'secrets'}
# What the fake TokenRequest API returns: never printed, logged or in an argv.
FAKE_TOKEN = 'eyJhbGciOiJSUzI1NiJ9.installer-token-payload.signature_0123456789'
FAKE_SERVER = 'https://api.beta.example:6443'
# The installer identity's objects (#1205), as mutations name them, for the
# example configuration (Tekton CI, delivery to ai-sdlc-production).
def identity_creates(config=None):
    """The bootstrap tier's identity creates on a fresh cluster: the
    prepared namespaces, then the identity's objects, in order."""
    config = config or dict(json.loads(EXAMPLE.read_text()))
    return ([('create', 'Namespace', i['metadata']['name']) for i in up.prepared_namespace_objects(config)]
            + [('create', i['kind'], i['metadata']['name']) for _, i in up.identity_objects(config).values()])


IDENTITY_CREATES = identity_creates()
IDENTITY_NAMES = {'ai-sdlc-system', 'ai-sdlc-installer', 'ai-sdlc-installer-namespaced', 'ai-sdlc-installer-local',
                  'ai-sdlc-installer-registry-forward', 'ai-sdlc-installer-api-endpoints', 'ai-sdlc-installer-pipelines',
                  *up.installer_identity.GUARD_POLICIES}
PREPARED_NAMESPACES = set(up.installer_identity.INSTALLATION_NAMESPACES) | {'ai-sdlc-production'}


def without_identity(mutations):
    """The mutations other than those of the installer identity and the
    namespaces the bootstrap tier prepares for it."""
    return [m for m in mutations if not (len(m) == 3 and (m[2] in IDENTITY_NAMES or (
        m[:2] == ('create', 'Namespace') and m[2] in PREPARED_NAMESPACES)))]


CRD = 'customresourcedefinitions.apiextensions.k8s.io'
NAMESPACED = {up.SUBSCRIPTION, up.CSV, up.OPERATOR_GROUP, up.INSTALL_PLAN, 'routes.route.openshift.io', 'deployments.apps', 'statefulsets.apps'}


KATA_LABEL = 'node-role.kubernetes.io/kata-oc'
WORKER = 'node-role.kubernetes.io/worker'
MASTER = 'node-role.kubernetes.io/master'


SCHEDULABLE_MASTER = ('master', 'control-plane', 'worker')
MIXED_NODES = (('master-0', SCHEDULABLE_MASTER), ('worker-0', ('worker',)), ('worker-1', ('worker',)))
# The live beta: three schedulable control-plane nodes and three workers.
SIX_NODES = tuple(('control-plane-%d' % i, SCHEDULABLE_MASTER) for i in range(3)) + tuple(
    ('worker-%d' % i, ('worker',)) for i in range(3))
# A compact cluster: every node is a schedulable control-plane node.
COMPACT_NODES = tuple(('master-%d' % i, SCHEDULABLE_MASTER) for i in range(3))


def node(name, *roles):
    return {'kind': 'Node', 'metadata': {'name': name, 'labels': {'node-role.kubernetes.io/' + r: '' for r in roles}}}


def selects(selector, labels):
    """metav1.LabelSelector semantics, as the sandboxed containers operator applies them."""
    selector = selector or {}
    if any(labels.get(k) != v for k, v in (selector.get('matchLabels') or {}).items()):
        return False
    for e in selector.get('matchExpressions') or []:
        present = e['key'] in labels
        if not {'Exists': present, 'DoesNotExist': not present, 'In': present and labels[e['key']] in e.get('values', []),
                'NotIn': not present or labels[e['key']] not in e.get('values', [])}[e['operator']]:
            return False
    return True


def merge_patch(target, patch):
    """RFC 7386 JSON merge patch, as the API server applies --type merge."""
    if not isinstance(patch, dict):
        return copy.deepcopy(patch)
    result = copy.deepcopy(target) if isinstance(target, dict) else {}
    for key, value in patch.items():
        if value is None:
            result.pop(key, None)
        else:
            result[key] = merge_patch(result.get(key), value)
    return result


def completed(stdout='', returncode=0, stderr=''):
    return SimpleNamespace(stdout=stdout, returncode=returncode, stderr=stderr)


# What kubectl prints when the kube-apiserver refuses a JSON patch whose
# test operation fails: its patch handler wraps the json-patch error in a
# generic 422 without the json-patch text.
REJECTED = 'The request is invalid: the server rejected our request due to an error in our request'


def test_op_failed(path=None, missing=False):
    """A failed JSON patch test operation, as kubectl reports it (REJECTED,
    whatever the path or reason)."""
    return completed('', 1, REJECTED)


def route(name, namespace, host, service, admitted=True, part_of=False, admitted_host=None):
    """A Route as the router reports it: admitted for its current spec.host, or not."""
    item = {'kind': 'Route', 'metadata': {'name': name, 'namespace': namespace,
                                          'labels': {'app.kubernetes.io/part-of': 'ai-sdlc'} if part_of else {}},
            'spec': {'host': host, 'to': {'kind': 'Service', 'name': service}, 'tls': {'termination': 'reencrypt'}}}
    if admitted is not None:
        item['status'] = {'ingress': [{'host': admitted_host or host, 'routerName': 'default', 'conditions': [
            {'type': 'Admitted', 'status': 'True' if admitted else 'False'}]}]}
    return item


class FakeCluster:
    """kubectl and helm against an in-memory OpenShift: OLM installs a
    subscribed operator after one poll, the KataConfig yields RuntimeClass
    kata, and every mutating call is recorded. The KataConfig behaves as the
    sandboxed containers operator 1.13 does: it labels every worker its
    kataConfigPoolSelector selects for the RuntimeClass; a labelled
    control-plane node stays in the master pool and waits to install forever."""

    def __init__(self, uid=UID, operators_install=True, kata_installs=True, pipelines_ready=False, release=None, nodes=None):
        self.uid, self.operators_install, self.kata_installs = uid, operators_install, kata_installs
        self.pipelines_ready, self.release = pipelines_ready, release
        self.objects, self.calls, self.mutations = {}, [], []
        # Schedulable control-plane nodes next to workers (#1178).
        for name, roles in nodes or MIXED_NODES:
            self.add(node(name, *roles))
        self.fail_reads, self.recreate_tekton_config, self.catalog_ready = (), False, True
        self.fail_deletes = set()
        # OLM InstallPlans (#1394): a Subscription with Manual approval and no
        # installed CSV gets one unapproved plan for the CSV it resolves
        # (startingCSV, or NAME.v1 as the channel head), and installs only
        # once it is approved. extra_plan_csvs: other CSVs OLM bundles into
        # the same plan (a shared namespace).
        self.extra_plan_csvs, self.plan_counter = [], 0
        # kubectl auth whoami: an identity-provider cluster-admin, whose
        # groups are its Group objects (group_cache: membership the API
        # server does not report yet, polls before it does).
        self.username, self.groups, self.group_lag = 'alice', ['system:authenticated:oauth', 'system:authenticated'], 0
        self.groups_from_objects = True
        # Per-review visibility of the Group objects (#1195: several
        # kube-apiservers, each with its own group cache); None: group_lag.
        self.group_visibility = None
        self.whoami_calls = 0
        # The installer identity: tokens minted, kubeconfig of each call,
        # and whether its RBAC is in effect yet (auth can-i).
        self.tokens_minted, self.kubeconfigs, self.can_i = 0, [], ['yes']
        self.token_error = None
        # The namespace security allocator's MCS level of each namespace it
        # annotates on creation (default: one level for all), and whether
        # the guard policies deny the installer yet (per dry run; None:
        # whenever they exist).
        self.mcs, self.default_mcs, self.guard_effective = {}, 's0:c26,c10', None
        self.dry_runs = []
        # Name-only checks of the console route's cookie Secret (#1351).
        self.secret_checks, self.secret_check_error, self.create_errors = [], None, {}
        # The OAuth server metadata and what getent prints in the console
        # OAuth check's resolver pod (#1315): split-horizon DNS by default.
        self.oauth_discovery = {'token_endpoint': 'https://oauth-openshift.apps.example.net/oauth/token'}
        self.resolver_output = '198.51.100.101    STREAM oauth-openshift.apps.example.net\n'
        if pipelines_ready:
            self.add({'kind': 'CustomResourceDefinition', 'metadata': {'name': 'pipelines.tekton.dev'}}, resource=CRD)
        self.now = 0.0
        # The release manager's stranding inspection (#1674): each kubectl
        # exec, and its answer (None: the exec is not expected).
        self.execs, self.exec_result = [], None

    # helpers
    def add(self, item, resource=None):
        resource = resource or KIND_RESOURCE[item['kind']]
        item = copy.deepcopy(item)
        if item['kind'] == 'Namespace':
            # The namespace security allocator annotates every namespace.
            item['metadata'].setdefault('annotations', {}).setdefault(
                'openshift.io/sa.scc.mcs', self.mcs.get(item['metadata']['name'], self.default_mcs))
            item['metadata']['annotations'].setdefault('openshift.io/sa.scc.uid-range', '1000700000/10000')
        if item['kind'] == 'Pod':
            item['status'] = {'phase': 'Succeeded'}
        self.objects[(resource, item['metadata'].get('namespace', ''), item['metadata']['name'])] = item

    def find(self, resource, name, namespace=''):
        return self.objects.get((resource, namespace or '', name))

    def sleep(self, seconds):
        self.now += seconds

    def clock(self):
        return self.now

    def observe(self, run, kubectl, lock=None, config=None):
        return {'pipelines': ['p'] if self.catalog_ready else [], 'tasks': ['t'], 'ready': self.catalog_ready}

    def gaps(self, run, kubectl, lock=None, config=None):
        return [] if self.pipelines_ready else ['CRD pipelines.tekton.dev', 'deployment openshift-pipelines/tekton-pipelines-controller']

    def progress(self):
        if not self.operators_install:
            return
        for (resource, namespace, name), item in list(self.objects.items()):
            if resource == up.SUBSCRIPTION and not (item.get('status') or {}).get('installedCSV'):
                csv = (item.get('spec') or {}).get('startingCSV') or name + '.v1'
                ref = (item.get('status') or {}).get('installPlanRef')
                plan_item = self.objects.get((up.INSTALL_PLAN, namespace, ref['name'])) if ref else None
                if plan_item is not None and not plan_item['spec']['approved']:
                    # A plan generated as Manual stays unapproved, also after
                    # the Subscription switches to Automatic.
                    continue
                if (item.get('spec') or {}).get('installPlanApproval') == 'Manual':
                    if ref is None:
                        self.plan_counter += 1
                        plan = 'install-%05d' % self.plan_counter
                        self.objects[(up.INSTALL_PLAN, namespace, plan)] = {
                            'kind': 'InstallPlan', 'metadata': {'name': plan, 'namespace': namespace},
                            'spec': {'approval': 'Manual', 'approved': False,
                                     'clusterServiceVersionNames': [csv] + list(self.extra_plan_csvs)}}
                        item['status'] = {'state': 'UpgradePending', 'currentCSV': csv,
                                          'installPlanRef': {'name': plan, 'namespace': namespace}}
                        continue
                item['status'] = {'state': 'AtLatestKnown', 'installedCSV': csv, 'currentCSV': csv}
                self.objects[(up.CSV, namespace, csv)] = {'kind': 'ClusterServiceVersion', 'metadata': {
                    'name': csv, 'namespace': namespace}, 'status': {'phase': 'Succeeded'}}
                if (item.get('spec') or {}).get('name', name) == up.PIPELINES_PACKAGE:
                    self.pipelines_ready = True
                    self.add({'kind': 'CustomResourceDefinition', 'metadata': {'name': 'pipelines.tekton.dev'}}, resource=CRD)
                    self.objects[('tektonconfig.operator.tekton.dev', '', 'config')] = {
                        'kind': 'TektonConfig', 'metadata': {'name': 'config'},
                        'status': {'conditions': [{'type': 'Ready', 'status': 'True'}]}}
            if resource == up.KATA_CONFIG and self.kata_installs and 'status' not in item:
                installed, waiting = [], []
                nodes = [(key[2], other['metadata'].setdefault('labels', {})) for key, other in sorted(self.objects.items())
                         if key[0] == 'nodes']
                # A converged cluster (no worker pool): the operator ignores
                # the selector and installs on the master pool.
                converged = all(MASTER in labels for _, labels in nodes)
                for name, labels in nodes:
                    if converged:
                        installed.append(name)
                    elif WORKER in labels and selects((item.get('spec') or {}).get('kataConfigPoolSelector'), labels):
                        labels[KATA_LABEL] = ''
                        (waiting if MASTER in labels else installed).append(name)
                    else:
                        labels.pop(KATA_LABEL, None)
                item['status'] = {'kataNodes': {'installed': installed, 'waitingToInstall': waiting,
                                                'nodeCount': len(installed + waiting), 'readyNodeCount': len(installed)},
                                  'conditions': [{'type': 'InProgress', 'status': 'False'}]}
                self.objects.setdefault(('runtimeclasses.node.k8s.io', '', 'kata'), {
                    'kind': 'RuntimeClass', 'metadata': {'name': 'kata'}, 'handler': 'kata',
                    'scheduling': {'nodeSelector': {MASTER if converged else KATA_LABEL: ''}}})

    def __call__(self, command, **kwargs):
        argv = [str(c) for c in command]
        self.calls.append(argv)
        self.kubeconfigs.append((argv[2], argv[7] if argv[0] == 'kubectl' else argv[5]))
        if argv[0] == 'helm':
            verb = argv[5]
            if verb == 'list':
                assert kwargs.get('timeout'), 'helm list is bounded'
                return completed(json.dumps([{'name': 'ai-sdlc', 'status': self.release}] if self.release else []))
            if verb == 'uninstall':
                self.mutations.append(('helm-uninstall',))
                self.release = None
                for key, item in list(self.objects.items()):
                    if (item['metadata'].get('annotations') or {}).get('meta.helm.sh/release-name') == 'ai-sdlc' \
                            and (item['metadata'].get('annotations') or {}).get('helm.sh/resource-policy') != 'keep':
                        del self.objects[key]
                return completed()
            raise AssertionError(argv)
        assert argv[:7] == ['kubectl', '--kubeconfig', argv[2], '--context', 'admin', '--request-timeout', '30s'], argv
        args = argv[7:]
        if self.fail_reads and args[0] == 'get' and args[1] in self.fail_reads:
            return completed('', 1, 'Error from server (Forbidden): ' + args[1] + ' is forbidden')
        verb = args[0]
        if args[:2] == ['config', 'view']:
            assert '--minify' in args and any(a.startswith('jsonpath={.clusters[0].cluster.server}') for a in args), args
            return completed(FAKE_SERVER + '\nQ0EtREFUQQ==\n\n\n\n')
        if args[:2] == ['create', 'token']:
            assert args[2:6] == ['ai-sdlc-installer', '-n', 'ai-sdlc-system', '--duration'], args
            assert self.find('serviceaccounts', 'ai-sdlc-installer', 'ai-sdlc-system'), 'mint after the bootstrap'
            if self.token_error:
                return completed('', 1, self.token_error)
            self.tokens_minted += 1
            return completed(FAKE_TOKEN + '\n')
        if args[:2] == ['auth', 'can-i']:
            answer = self.can_i.pop(0) if len(self.can_i) > 1 else self.can_i[0]
            return completed(answer + '\n', 0 if answer == 'yes' else 1)
        if verb == 'apply':
            # The production namespace, as install.ensure_production_namespace
            # applies it (server-side, under the production field manager).
            assert args[1:4] == ['--server-side', '--field-manager', install.PRODUCTION_FIELD_MANAGER], args
            item = json.loads(kwargs['input'])
            self.mutations.append(('apply', item['kind'], item['metadata']['name']))
            if not self.find('namespaces', item['metadata']['name']):
                self.add(item)
            return completed()
        if verb == 'replace':
            item = json.loads(kwargs['input'])
            self.mutations.append(('replace', item['kind'], item['metadata']['name']))
            self.add(item)
            return completed()
        if args[:2] == ['auth', 'whoami']:
            groups = list(self.groups)
            self.whoami_calls += 1
            if self.group_visibility is not None:
                shown = self.group_visibility.pop(0) if len(self.group_visibility) > 1 else self.group_visibility[0]
            else:
                shown = self.groups_from_objects
            if shown:
                if self.group_lag:
                    self.group_lag -= 1
                else:
                    groups += [n for (r, _, n), i in sorted(self.objects.items()) if r == up.GROUP and self.username in (i.get('users') or [])]
            return completed(json.dumps({'kind': 'SelfSubjectReview', 'status': {'userInfo': {
                'username': self.username, 'groups': groups, 'extra': {'scopes.authorization.openshift.io': ['x']}}}}))
        if verb == 'api-versions':
            return completed('v1\nsecurity.openshift.io/v1\nroute.openshift.io/v1\n')
        if verb == 'get' and args[1:3] == ['namespace', 'kube-system']:
            return completed(self.uid)
        if args[:3] == ['get', '--raw', '/.well-known/oauth-authorization-server']:
            return completed(json.dumps(self.oauth_discovery))
        if verb == 'get' and args[1:3] == ['serviceaccount', 'default']:
            # Every namespace's default ServiceAccount, once the namespace exists.
            namespace = args[args.index('-n') + 1]
            return completed(json.dumps({'metadata': {'name': 'default', 'namespace': namespace}})
                             if self.find('namespaces', namespace) else '')
        if verb == 'exec':
            # Only into a ready release manager pod whose image answers.
            assert args[1] == '-n' and args[3].startswith('pod/') and args[4:7] == ['-c', 'release-manager', '--'], args
            pod = self.find('pods', args[3][4:], args[2])
            assert pod and pod['metadata']['annotations'].get(install_stranding_preflight.MARKER) == 'v1', args
            assert args[7:9] == ['/component', 'inspect-stranding-candidates'] and kwargs.get('timeout'), args
            self.execs.append(args[9:])
            assert self.exec_result is not None, 'unexpected exec ' + ' '.join(args)
            return self.exec_result
        if verb == 'logs':
            assert self.find('pods', args[3], args[2]), args
            return completed(self.resolver_output)
        if verb == 'get' and args[1] == 'secret':
            # The console route's cookie Secret (#1351): an existence check
            # by name only, as kubectl's server-side table (no -o), never
            # the object or its data.
            assert args[3:] == ['-n', 'ai-sdlc-runtime', '--ignore-not-found', '--no-headers'], args
            self.secret_checks.append(args[2])
            if self.secret_check_error:
                return completed('', 1, self.secret_check_error)
            item = self.find('secrets', args[2], 'ai-sdlc-runtime')
            return completed(args[2] + '   Opaque   1      5d\n' if item else '')
        if verb == 'get':
            assert 'secret' not in args[1] and 'secrets' not in args[1], 'never read a Secret'
            self.progress()
            resource = ALIASES.get(args[1], args[1])
            rest = args[2:]
            name = rest[0] if rest and not rest[0].startswith('-') else None
            namespace = rest[rest.index('-n') + 1] if '-n' in rest else None
            if namespace is None and '-A' not in rest and resource in NAMESPACED:
                namespace = 'default'  # kubectl's default namespace, as without -A.
            selector = rest[rest.index('-l') + 1] if '-l' in rest else None
            if name:
                item = self.find(resource, name, namespace)
                return completed(json.dumps(item) if item else '')
            items = [i for (r, ns, _), i in sorted(self.objects.items()) if r == resource
                     and (namespace is None or ns == namespace)]
            if selector:
                key, value = selector.split('=')
                items = [i for i in items if (i['metadata'].get('labels') or {}).get(key) == value]
            return completed(json.dumps({'items': items}))
        if '--dry-run=server' in args:
            return self.dry_run(argv, args, kwargs)
        if verb == 'create':
            item = json.loads(kwargs['input'])
            if item['kind'] in self.create_errors:
                return completed('', 1, self.create_errors[item['kind']])
            self.mutations.append(('create', item['kind'], item['metadata']['name']))
            if item['kind'] == 'Group':
                item['metadata'].update(uid='uid-' + item['metadata']['name'], resourceVersion='1')
            self.add(item)
            return completed()
        if verb == 'delete' and args[1] == '--raw':
            name = args[2].rsplit('/', 1)[1]
            assert args[2] == '/apis/user.openshift.io/v1/groups/' + name and args[3:] == ['-f', '-'], args
            options = json.loads(kwargs['input'])
            current = self.find(up.GROUP, name)
            if current is None:
                return completed('', 1, 'Error from server (NotFound): groups.user.openshift.io "%s" not found' % name)
            if current['metadata'].get('uid') != options['preconditions']['uid']:
                return completed('', 1, 'Error from server (Conflict): Precondition failed: UID in precondition')
            self.mutations.append(('delete', up.GROUP, name))
            del self.objects[(up.GROUP, '', name)]
            return completed()
        if verb == 'delete':
            resource, name = ALIASES.get(args[1], args[1]), args[2]
            if (resource, name) in self.fail_deletes:
                raise subprocess.CalledProcessError(1, argv, stderr='Forbidden')
            namespace = args[args.index('-n') + 1] if '-n' in args else ''
            self.mutations.append(('delete', resource, name))
            removed = self.objects.pop((resource, namespace, name), None)
            if (resource == 'tektonconfig.operator.tekton.dev' and self.recreate_tekton_config and removed
                    and (removed['metadata'].get('uid') == 'original')):
                # The running operator recreates its TektonConfig, which then
                # keeps a finalizer nobody removes once the operator is gone.
                self.objects[(resource, '', name)] = {'kind': 'TektonConfig', 'metadata': {'name': name, 'uid': 'recreated'}}
                self.recreate_tekton_config = 'stuck'
            if (resource, name) == ('tektonconfig.operator.tekton.dev', 'config') and self.recreate_tekton_config == 'stuck' \
                    and removed and removed['metadata'].get('uid') == 'recreated':
                self.objects[(resource, '', name)] = removed
            return completed()
        if verb == 'patch':
            self.mutations.append(('patch',) + tuple(args[1:3]))
            namespace = args[args.index('-n') + 1] if '-n' in args else ''
            item = self.find(ALIASES.get(args[1], args[1]), args[2], namespace)
            patch_body = json.loads(args[args.index('-p') + 1])
            if args[1] == up.INSTALL_PLAN:
                assert args[args.index('--type') + 1] == 'json'
                for op in patch_body:
                    key = op['path'].rsplit('/', 1)[1]
                    if op['op'] == 'test' and key not in item['spec']:
                        return test_op_failed(op['path'], missing=True)
                    if op['op'] == 'test' and item['spec'].get(key) != op['value']:
                        return test_op_failed(op['path'])
                    if op['op'] == 'replace':
                        item['spec'][key] = op['value']
                return completed()
            if args[1] == 'namespace' and patch_body[0]['path'] == '/metadata/uid':
                # #1251: the administrator aligns Pod Security labels only,
                # guarded by the UID and the fresh resourceVersion.
                if (patch_body[0]['value'] != item['metadata'].get('uid')
                        or patch_body[1]['value'] != item['metadata'].get('resourceVersion')):
                    return test_op_failed(patch_body[0]['path'])
                for op in patch_body[2:]:
                    assert op['op'] == 'add'
                    if op['path'] == '/metadata/labels':
                        item['metadata'].setdefault('labels', {})
                        continue
                    key = op['path'][len('/metadata/labels/'):].replace('~1', '/').replace('~0', '~')
                    assert key.startswith(up.installer_identity.POD_SECURITY_PREFIX)
                    item['metadata'].setdefault('labels', {})[key] = op['value']
            elif args[1] == 'namespace':
                # openshift_install.align_verifier_mcs: test, then replace.
                assert args[args.index('--type') + 1] == 'json'
                test, change = patch_body
                key = 'openshift.io/sa.scc.mcs'
                assert test['path'] == change['path'] == '/metadata/annotations/' + key.replace('/', '~1')
                if item['metadata']['annotations'].get(key) != test['value']:
                    return test_op_failed(test['path'])
                item['metadata']['annotations'][key] = change['value']
            elif args[1] == up.GROUP:
                assert args[args.index('--type') + 1] == 'json'
                test, change = patch_body
                if test != {'op': 'test', 'path': '/metadata/resourceVersion', 'value': item['metadata'].get('resourceVersion')}:
                    return test_op_failed(test['path'])
                assert change['path'] == '/users'
                item['users'] = change['value']
                item['metadata']['resourceVersion'] = str(int(item['metadata']['resourceVersion']) + 1)
            elif args[1] == up.KATA_CONFIG and getattr(self, 'fail_kata_patch', None):
                return completed('', 1, self.fail_kata_patch)
            elif args[1] == up.KATA_CONFIG:
                # As the API server applies them; the operator reconciles anew.
                kind = args[args.index('--type') + 1]
                if kind == 'merge':
                    merged = merge_patch(item, patch_body)
                    item.clear()
                    item.update(merged)
                else:
                    assert kind == 'json', kind
                    for op in patch_body:
                        *parents, last = op['path'].strip('/').split('/')
                        target = item
                        for part in parents:
                            target = target[part]
                        if op['op'] == 'remove':
                            del target[last]
                        elif op['op'] == 'replace':
                            assert last in target, op
                            target[last] = op['value']
                        else:
                            assert op['op'] == 'add', op
                            target[last] = op['value']
                item.pop('status', None)
            else:
                item['spec'].update(patch_body['spec'])
            return completed()
        raise AssertionError(argv)


    def dry_run(self, argv, args, kwargs):
        """A server-side dry run: only the installer's guard checks use one.
        A guard policy with its binding denies the installer by name."""
        assert up.installer_identity.SESSION_PREFIX in argv[2], 'dry runs are the installer\'s guard checks'
        checks = {(tuple(a), d): policy for a, d, policy in up.installer_identity.guard_checks()}
        policy = checks[(tuple(args), kwargs.get('input'))]
        self.dry_runs.append(policy)
        effective = (self.guard_effective.pop(0) if self.guard_effective and len(self.guard_effective) > 1
                     else self.guard_effective[0] if self.guard_effective else True)
        resource = 'validatingadmissionpolicies.admissionregistration.k8s.io'
        if effective and self.find(resource, policy) and self.find(resource.replace('policies', 'policybindings'), policy):
            return completed('', 1, 'The request is invalid: ValidatingAdmissionPolicy \'%s\' with binding \'%s\' '
                                    'denied request: the installer may not ...' % (policy, policy))
        return completed('created (server dry run)\n')


class Installer:
    def __init__(self, plan_rc=0, local_rc=0, status_out='Installation mode: verification.'):
        self.calls, self.plan_rc, self.local_rc, self.status_out = [], plan_rc, local_rc, status_out

    def __call__(self, argv, capture=False):
        self.calls.append(list(argv))
        if argv[0] == 'plan':
            return completed('{}', self.plan_rc, '' if not self.plan_rc else 'Publication requires independent review')
        if argv[0] == 'status':
            return completed(self.status_out + '\n')
        if not self.local_rc:
            # ./install.sh local records the cluster on first use.
            state = install.state_dir(argv[argv.index('--cluster') + 1])
            state.mkdir(parents=True, exist_ok=True)
            (state / openshift_install.MARKER).write_text(json.dumps(
                {'cluster': state.name, 'platform': 'openshift', 'context': 'admin', 'clusterUID': UID}))
        return completed('', self.local_rc)


class Base(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.dir = Path(self.tmp.name)
        env = patch.dict(os.environ, {'XDG_STATE_HOME': str(self.dir / 'state')})
        env.start()
        self.addCleanup(env.stop)
        for name in ('kubeconfig', 'upstream.json', 'model-token.txt', 'manifest.json'):
            (self.dir / name).write_text('placeholder\n')
        # The stranding guard's GitHub read (#1508) is an external tool:
        # stubbed, with no open publication by default.
        self.open_pulls, self.pull_lookups = [], []

        def lookup(token, repository):
            self.pull_lookups.append(repository)
            if isinstance(self.open_pulls, Exception):
                raise self.open_pulls
            return list(self.open_pulls)
        for name, value in (('from_gh', lambda: 'x' * 40), ('open_publication_pulls', lookup)):
            stub = patch.object(up.github_client, name, value)
            stub.start()
            self.addCleanup(stub.stop)

    def write(self, **changes):
        config = json.loads(EXAMPLE.read_text())
        config.update(kubeconfig='kubeconfig')
        # The mocked cluster models the administrator kubeconfig, not the
        # operator credential (test_openshift_operator_credential_install.py).
        config.pop('operatorCredential', None)
        for key, value in changes.items():
            if key == 'install':
                config['install'].update(value)
            elif value is None:
                config.pop(key, None)
            else:
                config[key] = value
        path = self.dir / 'ocp.json'
        path.write_text(json.dumps(config))
        return path

    def main(self, argv, fake=None, installer=None, **kwargs):
        fake = fake or FakeCluster()
        installer = installer or Installer()
        out, err = io.StringIO(), io.StringIO()
        try:
            with patch.object(up.tekton_ci_install, 'openshift_pipelines_gaps', fake.gaps), \
                    patch.object(up.tekton_ci_install, 'observe_openshift', fake.observe), redirect_stdout(out), redirect_stderr(err):
                code = up.main(argv, binaries={'kubectl': 'kubectl', 'helm': 'helm'}, runner=fake, installer=installer,
                               sleep=fake.sleep, clock=fake.clock, **kwargs)
        finally:
            self.stderr = err.getvalue()
        return code, out.getvalue()

    def record(self, uid=UID, context='admin'):
        state = install.state_dir('ai-sdlc-beta')
        state.mkdir(parents=True, exist_ok=True)
        (state / openshift_install.MARKER).write_text(json.dumps(
            {'cluster': 'ai-sdlc-beta', 'platform': 'openshift', 'context': context, 'clusterUID': uid}))
        (state / 'kubeconfig').write_text('copy\n')
        return state


class ConfigTests(Base):
    def test_example_is_valid_against_the_schema_and_the_loader(self):
        import jsonschema
        schema = json.loads(up.SCHEMA.read_text())
        example = json.loads(EXAMPLE.read_text())
        jsonschema.validate(example, schema)
        config = up.load(self.write())
        self.assertEqual(config['kubeconfig'], str((self.dir / 'kubeconfig').resolve()))
        self.assertEqual(config['install']['modelUpstream'], str((self.dir / 'upstream.json').resolve()))
        # No secret in the example: credentials are named by path only.
        text = EXAMPLE.read_text().lower()
        for word in ('token":', 'password', 'bearer', 'apikey'):
            self.assertNotIn(word, text)

    def test_up_requires_the_team_model_endpoint_for_a_generating_profile(self):
        def without_model(**install):
            path = self.write(install=install)
            config = json.loads(path.read_text())
            for key in ('modelUpstream', 'modelCredentialFile'):
                config['install'].pop(key)
            path.write_text(json.dumps(config))
            return path
        for profile in ('candidate', 'verification'):
            with self.subTest(profile=profile):
                path = without_model(profile=profile)
                with self.assertRaisesRegex(ValueError, r'install\.profile %s generates code with a model: set '
                                            r'install\.modelUpstream.*bring-your-own-model\.md' % profile):
                    up.load(path)
                # An existing installation learns what it may keep, and that
                # a model Secret left in the cluster alone is not enough.
                with self.assertRaisesRegex(ValueError, r'existing development installation that uses a Codex CLI '
                                            r'login can keep install\.codexAuthFile; a model Secret already in the '
                                            r'cluster is not enough on its own$'):
                    up.load(path)
                # down and status need no model.
                for action in ('down', 'status'):
                    self.assertNotIn('modelUpstream', up.load(path, action)['install'])
        # The development Codex login still satisfies it.
        self.assertIn('codexAuthFile', up.load(without_model(codexAuthFile='auth.json'))['install'])
        self.assertEqual(up.require_model({'install': {'profile': 'shadow'}}), None)

    def test_schema_and_loader_agree_on_the_fields(self):
        schema = json.loads(up.SCHEMA.read_text())
        self.assertEqual(set(schema['properties']['install']['properties']), up.INSTALL_FIELDS)
        self.assertEqual(set(schema['properties']['timeouts']['properties']), set(up.DEFAULT_TIMEOUTS))

    def test_structural_errors_are_refused_by_both(self):
        import jsonschema
        schema = json.loads(up.SCHEMA.read_text())
        base = json.loads(EXAMPLE.read_text())
        cases = {
            'unknown field': dict(base, extra=True),
            'wrong api': dict(base, apiVersion='ai-sdlc.io/openshift-beta/v2'),
            'bad cluster': dict(base, cluster='Bad_Name'),
            'bad profile': dict(base, install=dict(base['install'], profile='full')),
            'unknown install field': dict(base, install=dict(base['install'], token='x')),
            'bad sandbox': dict(base, operators={'sandbox': {'mode': 'gvisor'}}),
            'bad pool operator': dict(base, operators={'sandbox': {'mode': 'kata', 'poolSelector': {
                'matchExpressions': [{'key': 'a', 'operator': 'Absent'}]}}}),
            'empty pool selector': dict(base, operators={'sandbox': {'mode': 'kata', 'poolSelector': {}}}),
            'bad timeout': dict(base, timeouts={'operatorSeconds': 5}),
            'registry mode': dict(base, install=dict(base['install'], deliveryRegistry={'mode': 'quay'})),
            'string bool': dict(base, install=dict(base['install'], merge='yes')),
        }
        for name, config in cases.items():
            with self.subTest(name):
                with self.assertRaises(jsonschema.ValidationError):
                    jsonschema.validate(config, schema)
                with self.assertRaises(ValueError):
                    up.validate(config)

    def test_cross_field_rules_are_refused_before_any_change(self):
        cases = [
            ({'operators': {'sandbox': {'mode': 'kata'}}, 'install': {'runtimeClass': 'ai-sdlc-offline'}}, 'runtimeClass to kata'),
            ({'operators': {'sandbox': {'mode': 'crun'}}, 'install': {'runtimeClass': 'ai-sdlc-offline'}}, 'acknowledgeNoKernelSandbox'),
            ({'operators': {'sandbox': {'mode': 'crun', 'acknowledgeNoKernelSandbox': True}}}, 'cannot name its RuntimeClass kata'),
            ({'install': {'tektonCI': False, 'delivery': False, 'deliveryRegistry': None}}, 'requires install.tektonCI'),
            ({'install': {'independentReview': False}}, 'publication requires'),
            ({'install': {'githubAuth': 'none'}}, 'githubAuth gh-cli'),
            ({'install': {'deliveryRegistry': {'mode': 'external'}}}, 'requires: egressCIDRs'),
            ({'install': {'deliveryRegistry': {'mode': 'internal', 'host': 'r.example'}}}, 'external only'),
            ({'configureImageRegistry': True, 'install': {'deliveryRegistry': {'mode': 'zot'}}}, 'mode internal only'),
            ({'install': {'productionUrl': 'https://p.example/', 'flowConsole': False}}, 'requires install.flowConsole'),
        ]
        for changes, message in cases:
            with self.subTest(message):
                config = json.loads(EXAMPLE.read_text())
                for key, value in changes.items():
                    if key == 'install':
                        for k, v in value.items():
                            if v is None:
                                config['install'].pop(k, None)
                            else:
                                config['install'][k] = v
                    else:
                        config[key] = value
                with self.assertRaisesRegex(ValueError, message):
                    up.validate(config)

    def test_duplicate_keys_size_and_missing_files(self):
        path = self.dir / 'dup.json'
        path.write_text('{"apiVersion": "a", "apiVersion": "b"}')
        with self.assertRaisesRegex(ValueError, 'Duplicate'):
            up.load(path)
        path.write_text(' ' * (up.MAX_BYTES + 1))
        with self.assertRaisesRegex(ValueError, '16 KiB'):
            up.load(path)
        (self.dir / 'upstream.json').unlink()
        with self.assertRaisesRegex(ValueError, 'modelUpstream'):
            up.require_files(up.load(self.write()))

    def test_installer_timeout_grammar_and_null_objects(self):
        import jsonschema
        schema = json.loads(up.SCHEMA.read_text())
        base = json.loads(EXAMPLE.read_text())
        for value, valid in (('20m', True), ('900s', True), ('1h', False), ('0m', False)):
            config = dict(base, install=dict(base['install'], timeout=value))
            with self.subTest(value):
                if valid:
                    up.validate(config)
                    jsonschema.validate(config, schema)
                else:
                    with self.assertRaises(ValueError):
                        up.validate(config)
                    with self.assertRaises(jsonschema.ValidationError):
                        jsonschema.validate(config, schema)
        for key in ('deliveryRegistry', 'vulnerabilityIntake'):
            config = dict(base, install=dict(base['install'], **{key: None}))
            with self.subTest(key), self.assertRaisesRegex(ValueError, 'must be an object'):
                up.validate(config)

    def test_relative_kubeconfig_file_references_are_refused(self):
        (self.dir / 'kubeconfig').write_text('clusters:\n- cluster:\n    certificate-authority: ca.pem\n'
                                             '    server: https://api.example:6443\n  name: c\n')
        with self.assertRaisesRegex(ValueError, r'relative path \(certificate-authority\)'):
            up.require_files(up.load(self.write()))
        (self.dir / 'kubeconfig').write_text('clusters:\n- cluster:\n    certificate-authority: /etc/ca.pem\n'
                                             '    certificate-authority-data: AAAA\n')
        up.require_files(up.load(self.write()))

    def test_installer_flags_derive_from_the_configuration(self):
        config = up.load(self.write(install={'deliveryRegistry': {'mode': 'external', 'host': 'registry.example.net/d',
                                                                    'pushSecret': 'push', 'egressCIDRs': ['203.0.113.0/24']},
                                             'tektonCINodeSelector': {'ai-sdlc.io/ci': 'true'},
                                             'vulnerabilityIntake': {'login': 'intake-bot'}}))
        local = up.installer_args(config, 'local')
        self.assertEqual(local[:9], ['local', '--platform', 'openshift', '--cluster', 'ai-sdlc-beta', '--kubeconfig',
                                     config['kubeconfig'], '--context', 'admin'])
        for flag in ('--independent-review', '--publication', '--merge', '--tekton-ci',
                     '--delivery', '--flow-console', '--model-credential-file', '--vulnerability-intake'):
            self.assertIn(flag, local)
        # The TektonConfig patch: the installer's own with kubeconfig mode,
        # the bootstrap tier's with the installer service account.
        self.assertNotIn('--configure-openshift-pipelines', local)
        self.assertIn('--configure-openshift-pipelines',
                      up.installer_args(dict(config, installerIdentity={'mode': 'kubeconfig'}), 'local'))
        self.assertEqual(local[local.index('--runtime-class') + 1], 'kata')
        self.assertEqual(local[local.index('--delivery-registry') + 1], 'external')
        self.assertEqual(local[local.index('--tekton-ci-node-selector') + 1], 'ai-sdlc.io/ci=true')
        self.assertEqual(local[local.index('--timeout') + 1], '20m')
        plan = up.installer_args(config, 'plan')
        for flag in ('--model-credential-file', '--configure-openshift-pipelines', '--timeout', '--codex-auth-file'):
            self.assertNotIn(flag, plan)
        self.assertIn('--model-upstream', plan)
        self.assertEqual(up.installer_args(config, 'status')[0], 'status')
        self.assertNotIn('--profile', up.installer_args(config, 'status'))

    def test_vulnerability_intake_policy_is_a_path_relative_to_the_configuration(self):
        """#1542: install.vulnerabilityIntake.policy names the installed pipeline's issue policy file; up
        resolves it against the configuration's directory and passes it to the installer, which validates
        its content offline before any change (vulnerability_intake_install.installer_policy)."""
        import jsonschema
        schema = json.loads(up.SCHEMA.read_text())
        path = self.write(install={'vulnerabilityIntake': {'login': 'intake-bot', 'policy': 'intake-policy.json'}})
        jsonschema.validate(json.loads(path.read_text()), schema)
        config = up.load(path)
        resolved = str((self.dir / 'intake-policy.json').resolve())
        self.assertEqual(config['install']['vulnerabilityIntake']['policy'], resolved)
        for command in ('local', 'plan'):
            argv = up.installer_args(config, command)
            self.assertEqual(argv[argv.index('--vulnerability-intake-policy') + 1], resolved)
            self.assertEqual(argv[argv.index('--vulnerability-intake-login') + 1], 'intake-bot')
        self.assertNotIn('--vulnerability-intake-policy',
                         up.installer_args(up.load(self.write(install={'vulnerabilityIntake': {'login': 'intake-bot'}}))))
        for intake, message in (({'login': 'intake-bot', 'policy': ''}, 'must be a non-empty string'),
                                ({'login': 'intake-bot', 'policy': 7}, 'must be a non-empty string'),
                                ({'login': 'intake-bot', 'policyDocument': {}}, 'unknown fields: policyDocument')):
            config = json.loads(EXAMPLE.read_text())
            config['install']['vulnerabilityIntake'] = intake
            with self.subTest(intake=intake):
                with self.assertRaisesRegex(ValueError, message):
                    up.validate(config)
                with self.assertRaises(jsonschema.ValidationError):
                    jsonschema.validate(config, schema)

    def test_admission_feedback_is_on_with_publication_unless_opted_out(self):
        # The example enables it explicitly; an absent field defaults to
        # install.publication; false opts out (docs/operations/admission-feedback.md).
        import jsonschema
        schema = json.loads(up.SCHEMA.read_text())
        self.assertIs(json.loads(EXAMPLE.read_text())['install']['admissionFeedback'], True)
        for command in ('local', 'plan'):
            self.assertIn('--admission-feedback', up.installer_args(up.load(self.write()), command))
        path = self.write()
        document = json.loads(path.read_text())
        document['install'].pop('admissionFeedback')
        path.write_text(json.dumps(document))
        defaulted = up.load(path)
        self.assertTrue(up.flag_enabled(defaulted['install'], 'admissionFeedback'))
        for command in ('local', 'plan'):
            self.assertIn('--admission-feedback', up.installer_args(defaulted, command))
        opted_out = up.load(self.write(install={'admissionFeedback': False}))
        jsonschema.validate(json.loads((self.dir / 'ocp.json').read_text()), schema)
        for command in ('local', 'plan'):
            self.assertNotIn('--admission-feedback', up.installer_args(opted_out, command))
        # Without publication there is no credential to comment with: off by
        # default, and an explicit true is refused before any change.
        unpublished = {'publication': False, 'merge': False, 'delivery': False, 'deliveryRegistry': None}
        config = json.loads(EXAMPLE.read_text())
        for key, value in unpublished.items():
            if value is None:
                config['install'].pop(key)
            else:
                config['install'][key] = value
        config['install'].pop('admissionFeedback')
        self.assertNotIn('--admission-feedback', up.installer_args(up.validate(copy.deepcopy(config))))
        config['install']['admissionFeedback'] = True
        with self.assertRaisesRegex(ValueError, 'install.admissionFeedback requires install.publication'):
            up.validate(config)
        # A field that is not a boolean is refused by both.
        config = json.loads(EXAMPLE.read_text())
        config['install']['admissionFeedback'] = 'yes'
        with self.assertRaises(jsonschema.ValidationError):
            jsonschema.validate(config, schema)
        with self.assertRaises(ValueError):
            up.validate(config)

    def test_a_token_rotation_is_an_up_flag_never_a_configuration_field(self):
        config = up.load(self.write())
        self.assertNotIn('--refresh-model-credential', up.installer_args(config, 'local'))
        rotated = dict(config, refreshModelCredential=True)
        self.assertIn('--refresh-model-credential', up.installer_args(rotated, 'local'))
        self.assertNotIn('--refresh-model-credential', up.installer_args(rotated, 'plan'))
        with self.assertRaisesRegex(ValueError, 'applies to up only'):
            up.main(['status', '--config', str(self.write()), '--refresh-model-credential'], runner=None, installer=None)
        path = self.write()
        document = json.loads(path.read_text())
        document['install'].pop('modelCredentialFile')
        path.write_text(json.dumps(document))
        with self.assertRaisesRegex(ValueError, 'needs install.modelCredentialFile'):
            up.main(['up', '--config', str(path), '--refresh-model-credential', '--plan'], runner=None, installer=None)

    def test_installer_parser_accepts_every_derived_flag(self):
        # Parse only: every flag exists in ./install.sh (the parser exits on an unknown flag).
        config = up.load(self.write(install={'deliveryRegistry': {'mode': 'external', 'host': 'r.example.net',
                                                                    'pushSecret': 'push', 'egressCIDRs': ['203.0.113.0/24'],
                                                                    'insecure': True},
                                             'vulnerabilityIntake': {'login': 'bot', 'policy': 'kubeconfig'},
                                             'codexAuthFile': 'kubeconfig',
                                             'generationSteps': 48, 'tektonCINodeSelector': {'k': 'v'},
                                             'productionUrl': 'https://p.example/', 'skipModelProbe': True}))
        captured = {}

        class Stop(Exception):
            pass

        def resolve(args):
            captured['args'] = args
            raise Stop

        with patch.object(install.install_config, 'resolve', resolve):
            with self.assertRaises(Stop):
                install.main(up.installer_args(config, 'local'))
        self.assertEqual(captured['args'].platform, 'openshift')
        self.assertEqual(captured['args'].delivery_registry_egress_cidr, ['203.0.113.0/24'])


class PlanTests(Base):
    def test_up_plan_is_offline(self):
        def refuse(*a, **k):
            raise AssertionError('plan must not run anything')

        out = io.StringIO()
        with redirect_stdout(out), patch.object(up, 'cluster_tools', refuse):
            self.assertEqual(up.main(['up', '--config', str(self.write()), '--plan'], runner=refuse, installer=refuse), 0)
        plan = json.loads(out.getvalue())
        self.assertTrue(plan['offline'])
        steps = [s['step'] for s in plan['steps']]
        self.assertEqual(steps, ['openshift-pipelines', 'sandboxed-containers', 'kataconfig', 'image-registry', 'admin-group',
                                 'installer-identity', 'installer'])
        subscription = plan['steps'][0]['createIfAbsent'][0]
        self.assertEqual(subscription['metadata']['labels'], {up.UP_LABEL: 'owned'})
        self.assertEqual(subscription['spec']['name'], up.PIPELINES_PACKAGE)
        self.assertEqual(plan['steps'][-1]['run'][1], 'local')
        self.assertNotIn('--model-credential-file', plan['steps'][-1]['validateFirst'])
        self.assertTrue(plan['files']['kubeconfig']['exists'])


class UpTests(Base):
    def test_fresh_cluster_installs_every_layer_then_the_installer(self):
        fake, installer = FakeCluster(), Installer()
        fake.add({'kind': 'Config', 'metadata': {'name': 'cluster'}, 'spec': {'managementState': 'Managed', 'storage': {'pvc': {}}}},
                 resource='configs.imageregistry.operator.openshift.io')
        code, out = self.main(['up', '--config', str(self.write())], fake, installer)
        self.assertEqual(code, 0)
        created = [m for m in fake.mutations if m[0] == 'create']
        # The installer identity is the bootstrap tier's last step.
        self.assertEqual(created[-len(IDENTITY_CREATES):], IDENTITY_CREATES)
        created = without_identity(created)
        self.assertEqual([m[1] for m in created], ['Subscription', 'Namespace', 'OperatorGroup', 'Subscription', 'KataConfig',
                                                   'Group'])
        for (resource, _, _), item in fake.objects.items():
            if resource in (up.SUBSCRIPTION, up.KATA_CONFIG, up.OPERATOR_GROUP, up.GROUP):
                self.assertTrue(up.is_up_owned(item, UID, 'ai-sdlc-beta'))
        self.assertEqual([c[0] for c in installer.calls], ['plan', 'local'])
        report = json.loads(out)
        self.assertEqual(report['sandbox']['runtimeClass'], 'RuntimeClass kata present; installed on worker-0, worker-1')
        # #1178: the KataConfig excludes the schedulable control-plane node,
        # so only nodes that install the runtime get the kata label.
        kata = fake.find(up.KATA_CONFIG, 'cluster-kataconfig')
        self.assertEqual(kata['spec']['kataConfigPoolSelector'], {'matchExpressions': [
            {'key': 'node-role.kubernetes.io/master', 'operator': 'DoesNotExist'},
            {'key': 'node-role.kubernetes.io/control-plane', 'operator': 'DoesNotExist'}]})
        self.assertNotIn(KATA_LABEL, fake.find('nodes', 'master-0')['metadata']['labels'])
        self.assertEqual(report['console'], {'access': './install.sh console --cluster ai-sdlc-beta'})
        self.assertFalse(any(m[0] in ('delete', 'patch') for m in fake.mutations))

    def test_configured_pool_selector_is_the_kataconfig_selector(self):
        selector = {'matchLabels': {'example.com/kata': 'true'},
                    'matchExpressions': [{'key': 'zone', 'operator': 'In', 'values': ['a', 'b']}]}
        fake = FakeCluster()
        fake.find('nodes', 'worker-0')['metadata']['labels'].update({'example.com/kata': 'true', 'zone': 'a'})
        code, out = self.main(['up', '--config', str(self.write(operators={'sandbox': {'mode': 'kata', 'poolSelector': selector}},
                                                              install={'deliveryRegistry': {'mode': 'zot'}}))], fake)
        self.assertEqual(code, 0)
        self.assertEqual(fake.find(up.KATA_CONFIG, 'cluster-kataconfig')['spec']['kataConfigPoolSelector'], selector)
        self.assertEqual(json.loads(out)['sandbox']['runtimeClass'], 'RuntimeClass kata present; installed on worker-0')
        plan = up.plan_up(up.validate(json.loads(self.write(operators={'sandbox': {'mode': 'kata', 'poolSelector': selector}})
                                                 .read_text())))
        step = [s for s in plan['steps'] if s['step'] == 'kataconfig'][0]
        self.assertEqual(step['createIfAbsent'][0]['spec']['kataConfigPoolSelector'], selector)

    def test_pool_selector_rules(self):
        cases = (({'mode': 'crun', 'acknowledgeNoKernelSandbox': True, 'poolSelector': {'matchLabels': {'a': 'b'}}},
                  'applies to mode kata only'),
                 ({'mode': 'kata', 'poolSelector': {}}, 'must select'),
                 ({'mode': 'kata', 'poolSelector': {'matchExpressions': [{'key': 'a', 'operator': 'In'}]}}, 'non-empty values'),
                 ({'mode': 'kata', 'poolSelector': {'matchExpressions': [{'key': 'a', 'operator': 'Exists', 'values': ['x']}]}},
                  'takes no values'),
                 ({'mode': 'kata', 'poolSelector': {'matchExpressions': [{'key': 'a', 'operator': 'Gt'}]}}, 'must be In'),
                 ({'mode': 'kata', 'poolSelector': {'matchLabels': {'bad key!': 'x'}}}, 'matchLabels'),
                 ({'mode': 'kata', 'poolSelector': {'matchExpressions': [{'key': 'a', 'operator': 'Exists', 'values': False}]}},
                  'values must be a list'),
                 ({'mode': 'kata', 'poolSelector': {'matchExpressions': [{'key': 'a', 'operator': 'DoesNotExist',
                                                                          'values': ''}]}}, 'values must be a list'))
        for sandbox, message in cases:
            with self.subTest(message):
                config = json.loads(self.write(operators={'sandbox': sandbox}).read_text())
                if sandbox['mode'] == 'crun':
                    config['install']['runtimeClass'] = 'ai-sdlc-offline'
                with self.assertRaisesRegex(ValueError, message):
                    up.validate(config)

    def test_pool_selector_schema_and_loader_agree(self):
        import jsonschema
        schema = json.loads(up.SCHEMA.read_text())
        good = ({'matchLabels': {'example.com/kata': 'true'}},
                {'matchExpressions': [{'key': 'a', 'operator': 'Exists', 'values': []}]},
                {'matchLabels': {'a' * 253 + '/' + 'b' * 63: ''}})
        bad = ({'matchLabels': {'bad key!': 'true'}}, {'matchLabels': {'a': 'bad value!'}},
               {'matchExpressions': [{'key': 'a', 'operator': 'Exists', 'values': False}]},
               {'matchExpressions': [{'key': 'bad key!', 'operator': 'Exists'}]})
        for selector, accepted in [(g, True) for g in good] + [(b, False) for b in bad]:
            with self.subTest(selector=selector):
                config = json.loads(self.write(operators={'sandbox': {'mode': 'kata', 'poolSelector': selector}}).read_text())
                schema_ok = jsonschema.Draft202012Validator(schema).is_valid(config)
                try:
                    up.validate(config)
                    loader_ok = True
                except ValueError:
                    loader_ok = False
                self.assertEqual((schema_ok, loader_ok), (accepted, accepted))

    def stuck_kata_config(self, owned):
        """A KataConfig created before #1178 (no pool selector): the
        control-plane node waits to install forever."""
        fake = FakeCluster()
        kata = up.prerequisite_objects(up.validate(json.loads(EXAMPLE.read_text())), UID)['kataConfig']
        kata['spec'] = {}
        if not owned:
            kata['metadata'] = {'name': 'cluster-kataconfig'}
        fake.add(kata)
        fake.add({'kind': 'Subscription', 'metadata': {'name': 'osc', 'namespace': 'other-osc'}, 'spec': {'name': up.OSC_PACKAGE}})
        return fake

    def test_an_owned_kataconfig_without_the_selector_is_corrected_in_place(self):
        # A KataConfig up created before #1178: 1.13 accepts the changed
        # selector and the operator relabels the nodes.
        fake = self.stuck_kata_config(owned=True)
        code, out = self.main(['up', '--config', str(self.write(install={'deliveryRegistry': {'mode': 'zot'}}))], fake)
        self.assertEqual(code, 0)
        self.assertIn(('patch', up.KATA_CONFIG, 'cluster-kataconfig'), fake.mutations)
        self.assertNotIn(('create', 'KataConfig', 'cluster-kataconfig'), fake.mutations)
        self.assertEqual(fake.find(up.KATA_CONFIG, 'cluster-kataconfig')['spec']['kataConfigPoolSelector'],
                         up.kata_pool_selector({}))
        self.assertNotIn(KATA_LABEL, fake.find('nodes', 'master-0')['metadata']['labels'])
        report = json.loads(out)['sandbox']
        self.assertEqual(report['kataConfig']['action'], 'patched')
        self.assertEqual(report['kataConfig']['poolSelector'], {'from': None, 'to': up.kata_pool_selector({})})
        self.assertIn('reboots', self.stderr)

    def test_a_stale_owned_selector_is_replaced_not_merged(self):
        # A merge patch would keep matchLabels and AND it with the new
        # expressions; the JSON patch replaces the whole selector.
        fake = self.stuck_kata_config(owned=True)
        fake.find(up.KATA_CONFIG, 'cluster-kataconfig')['spec'] = {'kataConfigPoolSelector': {'matchLabels': {WORKER: ''}}}
        code, _ = self.main(['up', '--config', str(self.write(install={'deliveryRegistry': {'mode': 'zot'}}))], fake)
        self.assertEqual(code, 0)
        self.assertEqual(fake.find(up.KATA_CONFIG, 'cluster-kataconfig')['spec']['kataConfigPoolSelector'],
                         up.kata_pool_selector({}))
        self.assertNotIn(KATA_LABEL, fake.find('nodes', 'master-0')['metadata']['labels'])

    def test_a_failed_selector_patch_is_named(self):
        fake = self.stuck_kata_config(owned=True)
        fake.fail_kata_patch = 'Error from server (Forbidden): kataconfigs is forbidden'
        with self.assertRaisesRegex(ValueError, 'Cannot change kataConfigPoolSelector of KataConfig cluster-kataconfig '
                                                r'\(kubectl exit 1\): .*Forbidden'):
            self.main(['up', '--config', str(self.write(install={'deliveryRegistry': {'mode': 'zot'}}))], fake)

    def test_an_owned_kataconfig_with_the_selector_and_stuck_nodes_is_refused(self):
        fake = self.stuck_kata_config(owned=True)
        kata = fake.find(up.KATA_CONFIG, 'cluster-kataconfig')
        kata['spec'] = {'kataConfigPoolSelector': up.kata_pool_selector({})}
        kata['status'] = {'kataNodes': {'installed': ['worker-0'], 'failedToInstall': ['worker-1']},
                          'conditions': [{'type': 'InProgress', 'status': 'False'}]}
        installer = Installer()
        with self.assertRaisesRegex(ValueError, r'failedToInstall: worker-1.*up created it.*--remove-operators.*'
                                                r'Nothing was changed'):
            self.main(['up', '--config', str(self.write())], fake, installer)
        self.assertEqual([c[0] for c in installer.calls], ['plan'])
        self.assertEqual(fake.mutations, [])

    def test_the_six_node_beta_labels_only_workers(self):
        fake = FakeCluster(nodes=SIX_NODES)
        code, out = self.main(['up', '--config', str(self.write(install={'deliveryRegistry': {'mode': 'zot'}}))], fake)
        self.assertEqual(code, 0)
        self.assertEqual(json.loads(out)['sandbox']['runtimeClass'],
                         'RuntimeClass kata present; installed on worker-0, worker-1, worker-2')
        for i in range(3):
            self.assertNotIn(KATA_LABEL, fake.find('nodes', 'control-plane-%d' % i)['metadata']['labels'])

    def stale_waiting_cluster(self, nodes=SIX_NODES):
        """The live beta after the in-place selector patch (#1184): the
        operator removed the kata label from the control-plane nodes and
        installed on the workers, but kept the control-plane nodes in
        waitingToInstall."""
        fake = FakeCluster(nodes=nodes)
        kata = up.prerequisite_objects(up.validate(json.loads(EXAMPLE.read_text())), UID)['kataConfig']
        kata['spec'] = {'kataConfigPoolSelector': up.kata_pool_selector({})}
        fake.add(kata)
        fake.add({'kind': 'Subscription', 'metadata': {'name': 'osc', 'namespace': 'other-osc'}, 'spec': {'name': up.OSC_PACKAGE}})
        fake.progress()
        masters = [n for n, roles in nodes if 'master' in roles]
        stored = fake.find(up.KATA_CONFIG, 'cluster-kataconfig')
        stored['status']['kataNodes']['waitingToInstall'] = list(masters)
        return fake, masters

    def test_a_stale_waiting_list_does_not_stop_a_rerun(self):
        fake, masters = self.stale_waiting_cluster()
        for name in masters:
            self.assertNotIn(KATA_LABEL, fake.find('nodes', name)['metadata']['labels'])
        state = up.kata_nodes(up.Cluster(up.load(self.write()), {'kubectl': 'kubectl', 'helm': 'helm'}, fake, fake.sleep, fake.clock))
        self.assertEqual((state['stale'], state['stuck']), (masters, []))
        code, out = self.main(['up', '--config', str(self.write(install={'deliveryRegistry': {'mode': 'zot'}}))], fake)
        self.assertEqual(code, 0)
        self.assertEqual(json.loads(out)['sandbox']['runtimeClass'],
                         'RuntimeClass kata present; installed on worker-0, worker-1, worker-2')
        self.assertNotIn(('patch', up.KATA_CONFIG, 'cluster-kataconfig'), fake.mutations)

    def test_without_a_pool_selector_no_waiting_node_is_stale(self):
        # No selector selects every node, as the operator reads it.
        fake, masters = self.stale_waiting_cluster()
        fake.find(up.KATA_CONFIG, 'cluster-kataconfig')['spec'] = {}
        state = up.kata_nodes(up.Cluster(up.load(self.write()), {'kubectl': 'kubectl', 'helm': 'helm'}, fake, fake.sleep, fake.clock))
        self.assertEqual((state['stale'], state['stuck']), ([], masters))

    def test_a_labelled_waiting_node_still_counts(self):
        # Only the label and the selector decide: a waiting node that keeps
        # the kata label (kata pods land there) is stuck, as before.
        fake, masters = self.stale_waiting_cluster()
        fake.find('nodes', masters[0])['metadata']['labels'][KATA_LABEL] = ''
        state = up.kata_nodes(up.Cluster(up.load(self.write()), {'kubectl': 'kubectl', 'helm': 'helm'}, fake, fake.sleep, fake.clock))
        self.assertEqual((state['stale'], state['stuck']), (masters[1:], masters[:1]))
        with self.assertRaisesRegex(ValueError, 'waitingToInstall: ' + masters[0] + ';'):
            self.main(['up', '--config', str(self.write())], fake)

    def test_a_compact_cluster_gets_no_pool_selector(self):
        # Every node is a control-plane node: the default selector would
        # match none; the operator uses the master pool there.
        fake = FakeCluster(nodes=COMPACT_NODES)
        code, out = self.main(['up', '--config', str(self.write(install={'deliveryRegistry': {'mode': 'zot'}}))], fake)
        self.assertEqual(code, 0)
        self.assertNotIn('kataConfigPoolSelector', fake.find(up.KATA_CONFIG, 'cluster-kataconfig')['spec'])
        report = json.loads(out)['sandbox']
        self.assertIn('compact or single-node', report['poolSelector'])
        self.assertEqual(report['runtimeClass'], 'RuntimeClass kata present; installed on master-0, master-1, master-2')

    def test_a_selector_matching_no_worker_is_refused_before_any_change(self):
        for nodes in (COMPACT_NODES, SIX_NODES):
            with self.subTest(len(nodes)):
                fake = FakeCluster(nodes=nodes)
                path = str(self.write(operators={'sandbox': {'mode': 'kata', 'poolSelector': {
                    'matchLabels': {'example.com/kata': 'true'}}}}))
                with self.assertRaisesRegex(ValueError, 'matches no worker node.*operators.sandbox.poolSelector'):
                    self.main(['up', '--config', path], fake)
                self.assertEqual(fake.mutations, [])

    def test_a_foreign_kataconfig_with_stuck_nodes_is_refused_and_left_alone(self):
        fake, installer = self.stuck_kata_config(owned=False), Installer()
        with self.assertRaisesRegex(ValueError, r'up did not create it.*its owner sets spec.kataConfigPoolSelector'):
            self.main(['up', '--config', str(self.write())], fake, installer)
        self.assertEqual([c[0] for c in installer.calls], ['plan'])
        # Refused before the Pipelines Subscription (absent here) or any
        # other change: "Nothing was changed" holds.
        self.assertEqual(fake.mutations, [])

    def test_a_rollout_in_progress_is_waited_for_not_refused(self):
        fake = self.stuck_kata_config(owned=True)
        fake.find(up.KATA_CONFIG, 'cluster-kataconfig')['spec'] = {'kataConfigPoolSelector': up.kata_pool_selector({})}
        fake.progress()
        kata = fake.find(up.KATA_CONFIG, 'cluster-kataconfig')
        kata['status']['kataNodes'] = {'installed': ['worker-0'], 'waitingToInstall': ['worker-1']}
        kata['status']['conditions'] = [{'type': 'InProgress', 'status': 'True'}]
        with self.assertRaisesRegex(ValueError, r'Timed out after 3600 s waiting for the kata runtime.*nodes without the '
                                                r'runtime yet: worker-1 \(installed: worker-0\)'):
            self.main(['up', '--config', str(self.write())], fake)

    def test_a_selector_that_labels_control_plane_nodes_fails_fast(self):
        fake = FakeCluster()
        path = str(self.write(operators={'sandbox': {'mode': 'kata', 'poolSelector': {
            'matchExpressions': [{'key': WORKER, 'operator': 'Exists'}]}}}))
        with self.assertRaisesRegex(ValueError, 'waitingToInstall: master-0.*up created it'):
            self.main(['up', '--config', path], fake)
        self.assertLess(fake.now, up.KATA_STUCK_SECONDS + 3 * up.POLL_SECONDS, 'refused after the grace, not kataSeconds')

    def test_any_node_left_failed_after_the_rollout_fails_fast(self):
        fake = FakeCluster()
        fake.progress()
        original = fake.progress

        def progress():
            original()
            kata = fake.find(up.KATA_CONFIG, 'cluster-kataconfig')
            if kata and kata.get('status'):
                kata['status']['kataNodes'] = {'installed': ['worker-0'], 'failedToInstall': ['worker-1']}
        fake.progress = progress
        with self.assertRaisesRegex(ValueError, 'failedToInstall: worker-1'):
            self.main(['up', '--config', str(self.write(install={'deliveryRegistry': {'mode': 'zot'}}))], fake)
        self.assertLess(fake.now, up.KATA_STUCK_SECONDS + 3 * up.POLL_SECONDS)

    def test_rerun_is_idempotent_and_never_adopts(self):
        fake, installer = FakeCluster(), Installer()
        fake.add({'kind': 'Config', 'metadata': {'name': 'cluster'}, 'spec': {'storage': {'pvc': {}}}},
                 resource='configs.imageregistry.operator.openshift.io')
        path = str(self.write())
        self.main(['up', '--config', path], fake, installer)
        before = list(fake.mutations)
        code, out = self.main(['up', '--config', path], fake, installer)
        self.assertEqual(code, 0)
        self.assertEqual(fake.mutations, before)
        report = json.loads(out)
        self.assertEqual(report['sandbox']['kataConfig']['action'], 'present')

    def test_an_existing_operator_installed_by_someone_else_is_left_alone(self):
        fake = FakeCluster(pipelines_ready=True)
        path = str(self.write(operators={'pipelines': {'install': True}, 'sandbox': {'mode': 'existing'}},
                              install={'deliveryRegistry': {'mode': 'zot'}}))
        fake.add({'kind': 'RuntimeClass', 'metadata': {'name': 'kata'}, 'handler': 'kata'})
        fake.add({'kind': 'Subscription', 'metadata': {'name': up.PIPELINES_PACKAGE, 'namespace': up.OPERATORS_NAMESPACE},
                  'spec': {'name': up.PIPELINES_PACKAGE, 'channel': 'pipelines-1.18'}})
        code, out = self.main(['up', '--config', path], fake)
        self.assertEqual(code, 0)
        self.assertEqual(json.loads(out)['openshiftPipelines']['action'], 'present-not-owned')
        self.assertEqual([m for m in fake.mutations if m[0] == 'create'], [('create', 'Group', 'ai-sdlc-admins')] + IDENTITY_CREATES)

    def test_operator_timeout_stops_before_the_installer(self):
        fake, installer = FakeCluster(operators_install=False), Installer()
        with self.assertRaisesRegex(ValueError, 'Timed out after 900 s waiting for the openshift-pipelines-operator-rh'):
            self.main(['up', '--config', str(self.write())], fake, installer)
        self.assertEqual([c[0] for c in installer.calls], ['plan'])

    def test_installer_refusal_happens_before_any_change(self):
        fake, installer = FakeCluster(), Installer(plan_rc=1)
        with self.assertRaisesRegex(ValueError, 'before any change: Publication requires independent review'):
            self.main(['up', '--config', str(self.write())], fake, installer)
        self.assertEqual(fake.mutations, [])
        self.assertEqual(fake.calls, [])

    def test_a_recorded_different_cluster_is_refused(self):
        self.record(uid='old-cluster')
        fake = FakeCluster()
        with self.assertRaisesRegex(ValueError, 'different OpenShift cluster'):
            self.main(['up', '--config', str(self.write())], fake)
        self.assertEqual(fake.mutations, [])

    def test_crun_and_existing_runtime_classes(self):
        fake = FakeCluster(pipelines_ready=True)
        path = str(self.write(operators={'pipelines': {'install': False},
                                         'sandbox': {'mode': 'crun', 'acknowledgeNoKernelSandbox': True}},
                              install={'runtimeClass': 'ai-sdlc-offline', 'deliveryRegistry': {'mode': 'zot'}}))
        self.main(['up', '--config', path], fake)
        runtime = fake.find('runtimeclasses.node.k8s.io', 'ai-sdlc-offline')
        self.assertEqual(runtime['handler'], 'crun')
        self.assertTrue(up.is_up_owned(runtime, UID, 'ai-sdlc-beta'))
        self.assertIn('no kernel sandbox', self.stderr)
        path = str(self.write(operators={'sandbox': {'mode': 'existing'}}, install={'runtimeClass': 'missing',
                                                                                  'deliveryRegistry': {'mode': 'zot'}}))
        with self.assertRaisesRegex(ValueError, 'RuntimeClass missing does not exist'):
            self.main(['up', '--config', path], FakeCluster(pipelines_ready=True))

    def test_pipelines_not_installed_and_not_requested(self):
        path = str(self.write(operators={'pipelines': {'install': False}, 'sandbox': {'mode': 'existing'}}))
        with self.assertRaisesRegex(ValueError, 'operators.pipelines.install is false'):
            self.main(['up', '--config', path], FakeCluster())

    def test_image_registry_patch_is_opt_in(self):
        registry = {'kind': 'Config', 'metadata': {'name': 'cluster'},
                    'spec': {'managementState': 'Managed', 'storage': {'s3': {'bucket': 'b'}}}}
        fake = FakeCluster()
        fake.add(registry, resource='configs.imageregistry.operator.openshift.io')
        with self.assertRaisesRegex(ValueError, 'redirects on'):
            self.main(['up', '--config', str(self.write())], fake)
        fake = FakeCluster()
        fake.add(registry, resource='configs.imageregistry.operator.openshift.io')
        code, out = self.main(['up', '--config', str(self.write(configureImageRegistry=True))], fake)
        self.assertEqual(json.loads(out)['imageRegistry']['patched'], {'disableRedirect': True})
        self.assertIn(('patch', 'configs.imageregistry.operator.openshift.io', 'cluster'), fake.mutations)
        self.assertIn('cluster-wide', self.stderr)

    def test_any_trace_of_an_existing_operator_prevents_a_duplicate_subscription(self):
        path = str(self.write(install={'deliveryRegistry': {'mode': 'zot'}}))
        # A differently named Subscription of the package, with Tekton not ready yet.
        fake = FakeCluster()
        fake.add({'kind': 'Subscription', 'metadata': {'name': 'pipelines', 'namespace': 'custom-ns'},
                  'spec': {'name': up.PIPELINES_PACKAGE}})
        fake.add({'kind': 'Subscription', 'metadata': {'name': 'osc', 'namespace': 'other-osc'},
                  'spec': {'name': up.OSC_PACKAGE}})
        code, out = self.main(['up', '--config', path], fake)
        report = json.loads(out)
        self.assertEqual(report['openshiftPipelines']['action'], 'present-not-owned')
        self.assertEqual(report['sandbox']['subscription']['action'], 'present-not-owned')
        # Only the KataConfig (and the administrator Group) is new: no
        # Subscription, Namespace or OperatorGroup.
        self.assertEqual([m[1] for m in without_identity(fake.mutations) if m[0] == 'create'], ['KataConfig', 'Group'])
        # TektonConfig or an operator CSV without any Subscription: preinstalled.
        for resource, item in (('tektonconfig.operator.tekton.dev', {'kind': 'TektonConfig', 'metadata': {'name': 'config'}}),
                               (up.CSV, {'kind': 'ClusterServiceVersion', 'metadata': {
                                   'name': up.PIPELINES_PACKAGE + '.v1.20.0', 'namespace': up.OPERATORS_NAMESPACE}})):
            with self.subTest(resource):
                fake = FakeCluster()
                fake.add(item, resource=resource)
                original = fake.gaps
                calls = {'n': 0}

                def gaps(run, kubectl, lock=None, config=None):
                    calls['n'] += 1
                    return original(run, kubectl) if calls['n'] < 2 else []

                fake.gaps = gaps
                code, out = self.main(['up', '--config', path], fake)
                self.assertEqual(json.loads(out)['openshiftPipelines'], {'action': 'preinstalled'})
                self.assertNotIn(('create', 'Subscription', up.PIPELINES_PACKAGE), fake.mutations)

    def test_the_created_subscription_records_that_tektonconfig_did_not_exist(self):
        fake = FakeCluster()
        self.main(['up', '--config', str(self.write(install={'deliveryRegistry': {'mode': 'zot'}}))], fake)
        stored = fake.find(up.SUBSCRIPTION, up.PIPELINES_PACKAGE, up.OPERATORS_NAMESPACE)
        annotations = stored['metadata']['annotations']
        self.assertEqual(annotations[up.TEKTON_CONFIG_PREEXISTED], 'false')
        self.assertEqual(annotations[up.UP_CLUSTER_ANNOTATION], 'ai-sdlc-beta')

    def test_a_failed_read_is_not_taken_for_absence(self):
        fake = FakeCluster(pipelines_ready=True)
        fake.fail_reads = (up.OPERATOR_GROUP,)
        with self.assertRaisesRegex(ValueError, 'Cannot read operatorgroups.*Forbidden'):
            self.main(['up', '--config', str(self.write(install={'deliveryRegistry': {'mode': 'zot'}}))], fake)
        self.assertNotIn('OperatorGroup', [m[1] for m in fake.mutations if m[0] == 'create'])

    def test_same_cluster_under_another_context_name_gets_a_specific_message(self):
        self.record(context='old-admin')
        with self.assertRaisesRegex(ValueError, 'set context to "old-admin"') as caught:
            self.main(['up', '--config', str(self.write())], FakeCluster())
        self.assertNotIn('--forget-state --', str(caught.exception))

    def test_a_failed_tekton_read_is_not_permission_to_subscribe(self):
        fake = FakeCluster()
        fake.fail_reads = (CRD,)
        with self.assertRaisesRegex(ValueError, 'Cannot read customresourcedefinitions'):
            self.main(['up', '--config', str(self.write(install={'deliveryRegistry': {'mode': 'zot'}}))], fake)
        self.assertEqual(fake.mutations, [])

    def test_other_platform_state_another_record_or_a_foreign_release_is_refused(self):
        path = str(self.write())
        state = install.state_dir('ai-sdlc-beta')
        state.mkdir(parents=True)
        (state / 'ownership.json').write_text('{}')
        with self.assertRaisesRegex(ValueError, 'kind or Konflux'):
            self.main(['up', '--config', path], FakeCluster())
        (state / 'ownership.json').unlink()
        other = install.state_dir('beta-a')
        other.mkdir(parents=True)
        (other / openshift_install.MARKER).write_text(json.dumps({'clusterUID': UID, 'context': 'admin'}))
        for action in (['up'], ['down', '--yes']):
            fake = FakeCluster()
            with self.subTest(action[0]), self.assertRaisesRegex(ValueError, 'already recorded under cluster name beta-a'):
                self.main(action + ['--config', path], fake)
            self.assertEqual(fake.mutations, [])
        (other / openshift_install.MARKER).unlink()
        fake = FakeCluster(release='deployed')
        with self.assertRaisesRegex(ValueError, 'cannot prove it owns'):
            self.main(['up', '--config', path], fake)
        self.assertEqual(fake.mutations, [])


def installed_cluster():
    """An installed beta: owned and foreign objects side by side."""
    fake = FakeCluster(pipelines_ready=True, release='deployed')
    helm = {'meta.helm.sh/release-name': 'ai-sdlc', 'meta.helm.sh/release-namespace': 'ai-sdlc-runtime'}
    for name, labels, annotations in (
            ('ai-sdlc-runtime', {'app.kubernetes.io/part-of': 'ai-sdlc'}, {}),
            ('ai-sdlc-ci', {}, {up.OWNER_ANNOTATION: UID}),
            ('ai-sdlc-vuln-intake', {}, {up.OWNER_ANNOTATION: UID}),
            ('ai-sdlc-executors', {}, dict(helm)),
            ('ai-sdlc-reviewers', {}, dict(helm, **{'helm.sh/resource-policy': 'keep'})),
            ('ai-sdlc-production', {'app.kubernetes.io/part-of': 'ai-sdlc'}, {}),
            ('someone-else', {}, {}),
            ('other-cluster-ns', {}, {up.OWNER_ANNOTATION: 'other-uid'})):
        fake.add({'kind': 'Namespace', 'metadata': {'name': name, 'labels': labels, 'annotations': annotations}})
    fake.add({'kind': 'ValidatingAdmissionPolicy', 'metadata': {'name': 'ai-sdlc-ci-runs', 'annotations': {up.OWNER_ANNOTATION: UID}}})
    fake.add({'kind': 'ValidatingAdmissionPolicy', 'metadata': {'name': 'foreign-policy', 'annotations': {}}})
    objects = up.prerequisite_objects(up.validate(json.loads(EXAMPLE.read_text())), UID)
    objects['pipelinesSubscription']['metadata']['annotations'][up.TEKTON_CONFIG_PREEXISTED] = 'false'
    for key, item in objects.items():
        fake.add(item)
    for item in (objects['pipelinesSubscription'], objects['sandboxSubscription']):
        stored = fake.find(up.SUBSCRIPTION, item['metadata']['name'], item['metadata']['namespace'])
        stored['status'] = {'installedCSV': item['metadata']['name'] + '.v1'}
        fake.add({'kind': 'ClusterServiceVersion', 'metadata': {'name': item['metadata']['name'] + '.v1',
                                                               'namespace': item['metadata']['namespace']}}, resource=up.CSV)
    fake.add({'kind': 'Subscription', 'metadata': {'name': 'cert-manager', 'namespace': 'openshift-operators'},
              'spec': {'name': 'cert-manager'}})
    fake.add({'kind': 'TektonConfig', 'metadata': {'name': 'config'}}, resource='tektonconfig.operator.tekton.dev')
    return fake


def owned_subscription(package, namespace, approval=None, installed=True):
    """A Subscription an earlier up of ai-sdlc-beta created on cluster UID."""
    item = up._owned({'kind': 'Subscription', 'metadata': {'name': package, 'namespace': namespace},
                      'spec': dict({'name': package, 'channel': 'latest'},
                                   **({'installPlanApproval': approval} if approval else {}))}, UID, 'ai-sdlc-beta')
    if installed:
        item['status'] = {'state': 'AtLatestKnown', 'installedCSV': package + '.v1', 'currentCSV': package + '.v1'}
    return item


def installed_csv(fake, package, namespace):
    fake.objects[(up.CSV, namespace, package + '.v1')] = {
        'kind': 'ClusterServiceVersion', 'metadata': {'name': package + '.v1', 'namespace': namespace},
        'status': {'phase': 'Succeeded'}}


def tekton_config(ready='True', params=None, message=None):
    item = {'kind': 'TektonConfig', 'metadata': {'name': 'config'}, 'spec': {}, 'status': {'conditions': [
        dict({'type': 'Ready', 'status': ready}, **({'message': message} if message else {}))]}}
    if params is not None:
        item['spec']['addon'] = {'params': params}
    return item


MANUAL = {'pipelines': {'install': True, 'installPlanApproval': 'Manual'},
          'sandbox': {'mode': 'kata', 'channel': 'stable', 'installPlanApproval': 'Manual'}}
TEMPLATES_REFUSED = ('admission webhook "validation.webhook.pipeline.tekton.dev" denied the request: validation failed: '
                     'resolver params requires "enable-api-fields" feature gate to be "alpha" or "beta" but it is "stable"')
PARAMS_1_17 = [{'name': 'clusterTasks', 'value': 'true'}, {'name': 'communityClusterTasks', 'value': 'true'},
               {'name': 'pipelineTemplates', 'value': 'true'}]


def templates_set(fake, message=TEMPLATES_REFUSED):
    fake.add({'kind': 'TektonInstallerSet', 'metadata': {'name': 'addon-custom-pipelinestemplate-x7k2p'},
              'status': {'conditions': [{'type': 'Ready', 'status': 'False', 'message': message}]}},
             resource=up.TEKTON_INSTALLER_SET)


class StrandingGuardTests(Base):
    """#1508: up refuses, before any change, while published ai-sdlc pull
    requests still wait for their merge, unless --accept-stranding."""

    def installed(self, **install):
        fake, installer = FakeCluster(), Installer()
        fake.add({'kind': 'Config', 'metadata': {'name': 'cluster'}, 'spec': {'storage': {'pvc': {}}}},
                 resource='configs.imageregistry.operator.openshift.io')
        path = str(self.write(install=install) if install else self.write())
        self.assertEqual(self.main(['up', '--config', path], fake, installer)[0], 0)
        # The first up installs: there is nothing to strand yet, so it never reads GitHub.
        self.assertEqual(self.pull_lookups, [])
        return fake, installer, path

    def test_open_publications_refuse_the_upgrade_before_any_change(self):
        fake, installer, path = self.installed()
        self.open_pulls = [{'pullRequest': 7, 'issue': 5}, {'pullRequest': 9, 'issue': 8}]
        mutations, calls = list(fake.mutations), list(installer.calls)
        with self.assertRaises(ValueError) as refused:
            self.main(['up', '--config', path], fake, installer)
        message = str(refused.exception)
        for text in ('#7 (issue #5)', '#9 (issue #8)', '--accept-stranding', 'Nothing was changed', 'stranded-publications'):
            self.assertIn(text, message)
        # Refused before any change: no cluster write, and no installer call
        # but its read-only plan validation; GitHub was read once (#1674:
        # the check runs once the recorded cluster identity is proven).
        self.assertEqual(fake.mutations, mutations)
        self.assertEqual([c[0] for c in installer.calls[len(calls):]], ['plan'])
        self.assertEqual(self.pull_lookups, ['OWNER/REPO'])

    def test_accepted_stranding_proceeds_and_reports_the_publications(self):
        fake, installer, path = self.installed()
        self.open_pulls = [{'pullRequest': 7, 'issue': 5}]
        code, out = self.main(['up', '--accept-stranding', '--config', path], fake, installer)
        self.assertEqual(code, 0)
        self.assertEqual(installer.calls[-1][0], 'local')
        report = json.loads(out)
        self.assertEqual(report['strandedPublications']['open'], [{'pullRequest': 7, 'issue': 5}])
        self.assertTrue(any('#7 (issue #5)' in w for w in report['warnings']))
        self.assertIn('WARNING: accepted stranding', self.stderr)

    def test_no_open_publication_or_an_unreadable_list_does_not_refuse(self):
        fake, installer, path = self.installed()
        code, out = self.main(['up', '--config', path], fake, installer)
        self.assertEqual(code, 0)
        self.assertEqual(json.loads(out)['strandedPublications'], {'checked': True, 'open': []})
        self.open_pulls = ValueError('GitHub CLI credential unavailable; authenticate gh first')
        code, out = self.main(['up', '--config', path], fake, installer)
        self.assertEqual(code, 0)
        report = json.loads(out)
        self.assertFalse(report['strandedPublications']['checked'])
        self.assertTrue(any('cannot list the open ai-sdlc pull requests' in w for w in report['warnings']))

    def test_merge_off_or_a_fresh_install_never_reads_github(self):
        def lookup(repository):
            raise AssertionError('read GitHub')
        config = up.validate(json.loads(self.write().read_text()))
        self.assertIsNone(up.stranding_check(config, installed=False, lookup=lookup))
        config['install']['merge'] = False
        self.assertIsNone(up.stranding_check(config, installed=True, lookup=lookup))

    # #1674: which open publication pull requests the merge controller would
    # strand comes from the release manager itself.
    def release_manager(self, fake, annotated=True, ready=True, report=None, rc=0, stderr=''):
        annotations = {install_stranding_preflight.MARKER: 'v1'} if annotated else {}
        fake.objects[('pods', 'ai-sdlc-runtime', 'ai-sdlc-release-manager-7c9d')] = {
            'kind': 'Pod', 'metadata': {'name': 'ai-sdlc-release-manager-7c9d', 'namespace': 'ai-sdlc-runtime',
                                        'labels': {'app.kubernetes.io/component': 'release-manager'},
                                        'annotations': annotations},
            'status': {'phase': 'Running', 'conditions': [{'type': 'Ready', 'status': 'True' if ready else 'False'}]}}
        if report is not None:
            candidates, superseding = report
            fake.exec_result = completed(json.dumps({
                'version': install_stranding_preflight.VERSION, 'candidates': len(candidates), 'candidatePullRequests': candidates,
                'superseding': len(superseding), 'supersedingPullRequests': superseding}) + '\n', rc, stderr)
        elif rc:
            fake.exec_result = completed('', rc, stderr)

    def test_orphaned_publications_do_not_block_the_upgrade(self):
        # Run 5: #98 (closed issue #95), #100 (closed issue #96) and #116
        # (issue #110 without the label) are out of the controller's reach.
        fake, installer, path = self.installed()
        self.open_pulls = [{'pullRequest': 98, 'issue': 95}, {'pullRequest': 100, 'issue': 96},
                           {'pullRequest': 116, 'issue': 110}]
        self.release_manager(fake, report=([], []))
        code, out = self.main(['up', '--config', path], fake, installer)
        self.assertEqual(code, 0)
        self.assertEqual(installer.calls[-1][0], 'local')
        self.assertEqual(fake.execs, [['OWNER/REPO']])
        stranded = json.loads(out)['strandedPublications']
        self.assertEqual((stranded['source'], stranded['candidates'], stranded['superseding']), ('release-manager', [], []))
        self.assertEqual(stranded['orphaned'], self.open_pulls)
        self.assertNotIn('accepted', stranded)
        warning = 'orphaned publications, not affected by this upgrade, are open in OWNER/REPO: #98 (issue #95), ' \
                  '#100 (issue #96), #116 (issue #110)'
        self.assertIn(warning, stranded['warning'])
        self.assertIn('orphaned-publication-pull-requests', stranded['warning'])
        self.assertIn('WARNING: ' + warning, self.stderr)
        self.assertNotIn('closes it with a comment', self.stderr)

    def test_a_running_work_item_publication_still_requires_the_override(self):
        fake, installer, path = self.installed()
        self.open_pulls = [{'pullRequest': 7, 'issue': 5}, {'pullRequest': 98, 'issue': 95}, {'pullRequest': 18, 'issue': 3}]
        self.release_manager(fake, report=([7], [18]))
        mutations, calls = list(fake.mutations), list(installer.calls)
        with self.assertRaises(ValueError) as refused:
            self.main(['up', '--config', path], fake, installer)
        message = str(refused.exception)
        self.assertIn('running work items are still waiting for their merge in OWNER/REPO: #7 (issue #5).', message)
        self.assertIn('orphaned publications, not affected by this upgrade, are open in OWNER/REPO: #98 (issue #95)', message)
        self.assertIn('superseding these retried publications in OWNER/REPO whatever the upgrade: #18 (issue #3)', message)
        self.assertNotIn('every open publication pull request is listed', message)
        self.assertTrue(message.endswith('Nothing was changed'))
        self.assertEqual(fake.mutations, mutations)
        self.assertEqual([c[0] for c in installer.calls[len(calls):]], ['plan'])
        code, out = self.main(['up', '--accept-stranding', '--config', path], fake, installer)
        self.assertEqual(code, 0)
        stranded = json.loads(out)['strandedPublications']
        self.assertEqual(stranded['candidates'], [{'pullRequest': 7, 'issue': 5}])
        self.assertEqual(stranded['orphaned'], [{'pullRequest': 98, 'issue': 95}])
        self.assertEqual(stranded['superseding'], [{'pullRequest': 18, 'issue': 3}])
        self.assertTrue(stranded['accepted'])
        self.assertTrue(stranded['warning'].startswith('accepted stranding of the published pull requests of running work '
                                                       'items waiting for their merge in OWNER/REPO: #7 (issue #5) ('))

    def test_without_the_release_manager_answer_every_open_publication_counts(self):
        # Fallback: an installed release manager that cannot answer (an
        # older image without the annotation is never executed, a pod not
        # ready, a refused or malformed answer) keeps the #1508 behavior,
        # and says why; the exec's stderr is never echoed.
        cases = (
            ('unannotated', dict(annotated=False, report=([], [])), 'predates the stranding inspection', False),
            ('not ready', dict(ready=False, report=([], [])), 'no release manager pod is ready', False),
            ('refused', dict(rc=1, stderr='postgres://ai_sdlc:secret-sentinel@db/ai_sdlc'),
             'refused the stranding inspection (exit 1)', True),
            ('malformed', dict(report=([98, 98], [])), 'invalid stranding report', True),
        )
        fake, installer, path = self.installed()
        self.open_pulls = [{'pullRequest': 98, 'issue': 95}]
        for name, setup, reason, executed in cases:
            with self.subTest(name):
                fake.execs, fake.exec_result = [], None
                self.release_manager(fake, **setup)
                with self.assertRaises(ValueError) as refused:
                    self.main(['up', '--config', path], fake, installer)
                message = str(refused.exception)
                self.assertIn('#98 (issue #95) (up could not ask the release manager which of them it would strand: '
                              + ('the installed release manager ' if name == 'unannotated' else ''), message)
                self.assertIn(reason, message)
                self.assertIn('every open publication pull request is listed', message)
                self.assertNotIn('secret-sentinel', message + self.stderr)
                self.assertEqual(bool(fake.execs), executed)
        # Accepted, the fallback is reported as such.
        code, out = self.main(['up', '--accept-stranding', '--config', path], fake, installer)
        self.assertEqual(code, 0)
        stranded = json.loads(out)['strandedPublications']
        self.assertEqual((stranded['source'], stranded['candidates']), ('fallback', [{'pullRequest': 98, 'issue': 95}]))
        self.assertIn('invalid stranding report', stranded['fallback'])

    def test_another_cluster_is_never_inspected(self):
        # The release manager is asked only after the recorded cluster
        # identity is proven: a kubeconfig pointing at another cluster is
        # refused first, without GitHub, pods or exec.
        fake, installer, path = self.installed()
        self.open_pulls = [{'pullRequest': 7, 'issue': 5}]
        self.release_manager(fake, report=([7], []))
        self.record(uid='another-cluster-uid')
        calls = len(fake.calls)
        with self.assertRaises(ValueError) as refused:
            self.main(['up', '--config', path], fake, installer)
        self.assertNotIn('stranding', str(refused.exception))
        self.assertEqual(fake.execs, [])
        self.assertEqual(self.pull_lookups, [])
        self.assertFalse(any('pods' in c for c in fake.calls[calls:]))

    def test_no_release_manager_pod_falls_back(self):
        fake, installer, path = self.installed()
        self.open_pulls = [{'pullRequest': 7, 'issue': 5}]
        with self.assertRaisesRegex(ValueError, 'no release manager pod is ready'):
            self.main(['up', '--config', path], fake, installer)
        self.assertEqual(fake.execs, [])

    def test_accept_stranding_applies_to_up_only(self):
        path = str(self.write())
        for argv in (['down', '--yes'], ['status'], ['up', '--plan']):
            with self.subTest(argv[0]), self.assertRaisesRegex(ValueError, '--accept-stranding applies to up only'):
                self.main(argv + ['--accept-stranding', '--config', path])


class OperatorApprovalTests(Base):
    """#1394: owned Subscriptions are Automatic unless Manual is opted in;
    with Manual, up approves exactly the first InstallPlan of the expected
    CSV, never an upgrade, and states the namespace-wide effect."""

    def cluster(self, fake, config=None):
        config = config or {'kubeconfig': str(self.dir / 'kubeconfig'), 'context': 'admin'}
        return up.Cluster(config, {'kubectl': 'kubectl', 'helm': 'helm'}, runner=fake, sleep=fake.sleep, clock=fake.clock)

    def test_owned_subscriptions_are_automatic_by_default(self):
        fake = FakeCluster()
        path = self.write(install={'deliveryRegistry': {'mode': 'zot'}})
        code, out = self.main(['up', '--config', str(path)], fake)
        self.assertEqual(code, 0)
        for key in ((up.SUBSCRIPTION, 'openshift-operators', up.PIPELINES_PACKAGE),
                    (up.SUBSCRIPTION, up.OSC_NAMESPACE, up.OSC_PACKAGE)):
            self.assertEqual(fake.objects[key]['spec']['installPlanApproval'], 'Automatic')
        self.assertFalse([k for k in fake.objects if k[0] == up.INSTALL_PLAN])
        self.assertNotIn('patch', [m[0] for m in fake.mutations])
        self.assertNotIn('warning', json.loads(out)['openshiftPipelines'])
        steps = up.plan_up(up.validate(json.loads(path.read_text())))['steps']
        self.assertFalse([s for s in steps if 'namespaceWideEffect' in s])

    def test_opted_in_manual_approves_exactly_one_plan_each_and_states_the_namespace_wide_effect(self):
        fake = FakeCluster()
        path = str(self.write(operators=MANUAL, install={'deliveryRegistry': {'mode': 'zot'}}))
        code, out = self.main(['up', '--config', path], fake)
        self.assertEqual(code, 0)
        report = json.loads(out)
        self.assertEqual(report['openshiftPipelines']['installPlan'],
                         {'name': 'install-00001', 'namespace': 'openshift-operators', 'csv': up.PIPELINES_PACKAGE + '.v1',
                          'action': 'approved'})
        self.assertEqual(report['sandbox']['subscription']['installPlan']['csv'], up.OSC_PACKAGE + '.v1')
        plans = {k: v for k, v in fake.objects.items() if k[0] == up.INSTALL_PLAN}
        self.assertEqual(len(plans), 2)
        self.assertTrue(all(p['spec']['approved'] for p in plans.values()))
        self.assertEqual([m for m in fake.mutations if m[0] == 'patch'],
                         [('patch', up.INSTALL_PLAN, 'install-00001'), ('patch', up.INSTALL_PLAN, 'install-00002')])
        # openshift-operators is shared: stated; the sandbox namespace is not.
        self.assertIn('generates every InstallPlan in namespace openshift-operators as Manual',
                      report['openshiftPipelines']['warning'])
        self.assertIn('WARNING: installPlanApproval Manual on Subscription openshift-operators/', self.stderr)
        self.assertNotIn('warning', report['sandbox']['subscription'])
        # Idempotent: a rerun approves and patches nothing.
        before = len(fake.mutations)
        code, out = self.main(['up', '--config', path], fake)
        self.assertEqual(code, 0)
        self.assertEqual([m for m in fake.mutations[before:] if m[0] == 'patch'], [])
        self.assertNotIn('installPlan', json.loads(out)['openshiftPipelines'])
        step = [s for s in up.plan_up(up.validate(json.loads(Path(path).read_text())))['steps']
                if s['step'] == 'openshift-pipelines'][0]
        self.assertIn('namespace-wide', step['namespaceWideEffect'])
        self.assertIn('openshift-operators', step['namespaceWideEffect'])

    def test_a_shared_sandbox_namespace_is_stated_too(self):
        fake = FakeCluster()
        fake.add({'kind': 'Namespace', 'metadata': {'name': up.OSC_NAMESPACE}})
        fake.add({'kind': 'Subscription', 'metadata': {'name': 'other', 'namespace': up.OSC_NAMESPACE},
                  'spec': {'name': 'other-operator'}})
        code, out = self.main(['up', '--config', str(self.write(operators=MANUAL, install={'deliveryRegistry': {'mode': 'zot'}}))],
                              fake)
        self.assertEqual(code, 0)
        self.assertIn('so the 1 other Subscription(s)', json.loads(out)['sandbox']['subscription']['warning'])

    def test_starting_csv_is_the_expected_csv(self):
        fake = FakeCluster()
        csv = up.PIPELINES_PACKAGE + '.v1.24.4'
        path = str(self.write(operators={'pipelines': {'install': True, 'installPlanApproval': 'Manual', 'startingCSV': csv},
                                         'sandbox': {'mode': 'existing'}},
                              install={'deliveryRegistry': {'mode': 'zot'}}))
        fake.add({'kind': 'RuntimeClass', 'metadata': {'name': 'kata'}, 'handler': 'kata'})
        code, out = self.main(['up', '--config', path], fake)
        self.assertEqual(code, 0)
        subscription = fake.find(up.SUBSCRIPTION, up.PIPELINES_PACKAGE, 'openshift-operators')
        self.assertEqual(subscription['spec']['startingCSV'], csv)
        self.assertEqual(json.loads(out)['openshiftPipelines']['installPlan']['csv'], csv)
        self.assertEqual(subscription['status']['installedCSV'], csv)

    def test_a_plan_that_carries_other_csvs_is_refused_and_left_unapproved(self):
        # In a shared namespace OLM may bundle other Subscriptions' upgrades.
        fake = FakeCluster()
        fake.extra_plan_csvs = ['other-operator.v2.0.0\x1b[31m']
        installer = Installer()
        with self.assertRaises(ValueError) as raised:
            self.main(['up', '--config', str(self.write(operators=MANUAL))], fake, installer)
        message = str(raised.exception)
        self.assertIn('InstallPlan openshift-operators/install-00001 of Subscription openshift-operators/'
                      'openshift-pipelines-operator-rh installs openshift-pipelines-operator-rh.v1, other-operator.v2.0.0 '
                      '[31m, not exactly openshift-pipelines-operator-rh.v1; up approves only that one CSV and approved no '
                      'InstallPlan', message)
        self.assertNotIn('changed nothing', message)
        self.assertNotIn('\x1b', message)
        self.assertIn('oc patch installplans', message)
        self.assertFalse(fake.find(up.INSTALL_PLAN, 'install-00001', 'openshift-operators')['spec']['approved'])
        self.assertNotIn(('patch', up.INSTALL_PLAN, 'install-00001'), fake.mutations)
        self.assertEqual([c[0] for c in installer.calls], ['plan'])

    def test_only_an_owned_subscription_of_the_expected_package_is_approved(self):
        fake = FakeCluster()
        cluster = self.cluster(fake)
        for item, owner in ((owned_subscription(up.PIPELINES_PACKAGE, 'openshift-operators', 'Manual', installed=False),
                             (UID, 'other-config', up.PIPELINES_PACKAGE)),
                            (owned_subscription(up.PIPELINES_PACKAGE, 'openshift-operators', 'Manual', installed=False),
                             (UID, 'ai-sdlc-beta', up.OSC_PACKAGE)),
                            ({'kind': 'Subscription', 'metadata': {'name': up.PIPELINES_PACKAGE, 'namespace': 'openshift-operators'},
                              'spec': {'name': up.PIPELINES_PACKAGE, 'installPlanApproval': 'Manual'}},
                             (UID, 'ai-sdlc-beta', up.PIPELINES_PACKAGE))):
            item['status'] = {'currentCSV': up.PIPELINES_PACKAGE + '.v1',
                              'installPlanRef': {'name': 'p', 'namespace': 'openshift-operators'}}
            fake.objects[(up.INSTALL_PLAN, 'openshift-operators', 'p')] = {
                'kind': 'InstallPlan', 'metadata': {'name': 'p', 'namespace': 'openshift-operators'},
                'spec': {'approved': False, 'clusterServiceVersionNames': [up.PIPELINES_PACKAGE + '.v1']}}
            with self.subTest(owner=owner):
                self.assertIsNone(up.initial_install_plan(cluster, item, *owner))
        self.assertNotIn('patch', [m[0] for m in fake.mutations])

    def test_an_unresolved_csv_or_a_regenerated_plan_waits_and_reads_again(self):
        # M-A: the kube-apiserver answers a failed JSON patch test only with a
        # generic 422 (REJECTED); up re-reads the plan to tell a change from a
        # real refusal. Each step changes the plan between up's read and its
        # patch, as OLM or another administrator would.
        class Racing(FakeCluster):
            races = []

            def __call__(self, command, **kwargs):
                if 'patch' in command and up.INSTALL_PLAN in command and self.races:
                    race = self.races.pop(0)
                    if race == 'forbidden':
                        return completed('', 1, 'Error from server (Forbidden): installplans.operators.coreos.com "p" is '
                                                'forbidden\x1b[31m')
                    if race == 'rejected':
                        return completed('', 1, REJECTED)
                    race(self)
                    if self.find(up.INSTALL_PLAN, 'p', 'openshift-operators') is None:
                        return completed('', 1, REJECTED)
                return super().__call__(command, **kwargs)

        fake = Racing()
        cluster = self.cluster(fake)
        plan = {'kind': 'InstallPlan', 'metadata': {'name': 'p', 'namespace': 'openshift-operators'},
                'spec': {'approved': False, 'clusterServiceVersionNames': [up.PIPELINES_PACKAGE + '.v1']}}
        key = (up.INSTALL_PLAN, 'openshift-operators', 'p')
        fake.objects[key] = copy.deepcopy(plan)
        item = owned_subscription(up.PIPELINES_PACKAGE, 'openshift-operators', 'Manual', installed=False)
        item['status'] = {'installPlanRef': {'name': 'p', 'namespace': 'openshift-operators'}}
        owner = (UID, 'ai-sdlc-beta', up.PIPELINES_PACKAGE)
        # No currentCSV yet: nothing approved, no refusal.
        self.assertIsNone(up.initial_install_plan(cluster, item, *owner))
        item['status']['currentCSV'] = up.PIPELINES_PACKAGE + '.v1'

        def regenerate(fake_):  # OLM replaced the plan: gone.
            del fake_.objects[key]

        def approve_elsewhere(fake_):  # someone approved it meanwhile
            fake_.objects[key]['spec']['approved'] = True

        def new_csvs(fake_):  # the plan now carries another CSV
            fake_.objects[key]['spec']['clusterServiceVersionNames'] = [up.PIPELINES_PACKAGE + '.v2']

        for race in (regenerate, new_csvs):
            with self.subTest(race=race.__name__):
                fake.objects[key] = copy.deepcopy(plan)
                fake.races = [race]
                self.assertIsNone(up.initial_install_plan(cluster, item, *owner))
                self.assertEqual(fake.races, [])
        # The patch landed although kubectl reported a failure (its answer was
        # lost), or another actor approved the same plan first — the re-read
        # cannot tell them apart, so the approval is recorded as this run's
        # rather than looking external (#1397).
        fake.objects[key] = copy.deepcopy(plan)
        fake.races = [approve_elsewhere]
        self.assertEqual(up.initial_install_plan(cluster, item, *owner),
                         {'name': 'p', 'namespace': 'openshift-operators',
                          'csv': up.PIPELINES_PACKAGE + '.v1', 'action': 'approved'})
        self.assertEqual(fake.races, [])
        # Nothing changed, and the same generic 422 (or any other refusal): an error.
        for race, message in (('rejected', 'the server rejected our request'), ('forbidden', 'Forbidden')):
            with self.subTest(race=race):
                fake.objects[key] = copy.deepcopy(plan)
                fake.races = [race]
                with self.assertRaises(ValueError) as raised:
                    up.initial_install_plan(cluster, item, *owner)
                self.assertIn('Cannot approve InstallPlan openshift-operators/p (kubectl exit 1): ', str(raised.exception))
                self.assertIn(message, str(raised.exception))
                self.assertNotIn('\x1b', str(raised.exception))
                self.assertFalse(fake.objects[key]['spec']['approved'])
        # Unchanged and accepted: approved.
        fake.objects[key] = copy.deepcopy(plan)
        self.assertEqual(up.initial_install_plan(cluster, item, *owner)['action'], 'approved')
        self.assertTrue(fake.objects[key]['spec']['approved'])

    def test_a_switch_never_approves_an_upgrade(self):
        # L-C (a): switched, but a CSV is installed: the plan is an upgrade.
        fake = FakeCluster()
        cluster = self.cluster(fake)
        item = owned_subscription(up.PIPELINES_PACKAGE, 'openshift-operators', 'Automatic')
        item['status'].update(currentCSV=up.PIPELINES_PACKAGE + '.v2',
                              installPlanRef={'name': 'p', 'namespace': 'openshift-operators'})
        fake.objects[(up.INSTALL_PLAN, 'openshift-operators', 'p')] = {
            'kind': 'InstallPlan', 'metadata': {'name': 'p', 'namespace': 'openshift-operators'},
            'spec': {'approved': False, 'clusterServiceVersionNames': [up.PIPELINES_PACKAGE + '.v2']}}
        self.assertIsNone(up.initial_install_plan(cluster, item, UID, 'ai-sdlc-beta', up.PIPELINES_PACKAGE, switched=True))
        self.assertNotIn('patch', [m[0] for m in fake.mutations])

    def test_an_automatic_subscription_not_switched_never_approves_a_manual_plan(self):
        # L-C (b): an Automatic owned Subscription not switched in this run,
        # whose first plan is Manual because another Subscription of
        # openshift-operators is Manual: never approved, the timeout explains.
        fake = FakeCluster()
        item = owned_subscription(up.PIPELINES_PACKAGE, 'openshift-operators', 'Automatic', installed=False)
        item['status'] = {'state': 'UpgradePending', 'currentCSV': up.PIPELINES_PACKAGE + '.v1',
                          'installPlanRef': {'name': 'p', 'namespace': 'openshift-operators'}}
        fake.add(item)
        fake.add({'kind': 'Subscription', 'metadata': {'name': 'other', 'namespace': 'openshift-operators'},
                  'spec': {'name': 'other-operator', 'installPlanApproval': 'Manual'}})
        fake.objects[(up.INSTALL_PLAN, 'openshift-operators', 'p')] = {
            'kind': 'InstallPlan', 'metadata': {'name': 'p', 'namespace': 'openshift-operators'},
            'spec': {'approval': 'Manual', 'approved': False, 'clusterServiceVersionNames': [up.PIPELINES_PACKAGE + '.v1']}}
        with self.assertRaises(ValueError) as raised:
            self.main(['up', '--config', str(self.write(install={'deliveryRegistry': {'mode': 'zot'}}))], fake)
        message = str(raised.exception)
        self.assertIn('InstallPlan openshift-operators/p (openshift-pipelines-operator-rh.v1) awaits approval; the '
                      'Subscription is Automatic but this plan was generated as Manual', message)
        self.assertIn('interrupted', message)
        self.assertFalse(fake.find(up.INSTALL_PLAN, 'p', 'openshift-operators')['spec']['approved'])
        self.assertNotIn('patch', [m[0] for m in fake.mutations])

    def test_a_later_upgrade_is_never_approved_and_is_reported(self):
        fake = FakeCluster(pipelines_ready=True)
        path = str(self.write(operators={'pipelines': {'install': True, 'installPlanApproval': 'Manual'},
                                         'sandbox': {'mode': 'existing'}},
                              install={'deliveryRegistry': {'mode': 'zot'}}))
        fake.add({'kind': 'RuntimeClass', 'metadata': {'name': 'kata'}, 'handler': 'kata'})
        subscription = owned_subscription(up.PIPELINES_PACKAGE, 'openshift-operators', 'Manual')
        subscription['status'].update(state='UpgradePending', currentCSV=up.PIPELINES_PACKAGE + '.v2',
                                      installPlanRef={'name': 'install-upgrade', 'namespace': 'openshift-operators'})
        fake.add(subscription)
        installed_csv(fake, up.PIPELINES_PACKAGE, 'openshift-operators')
        fake.add(tekton_config(), resource='tektonconfig.operator.tekton.dev')
        fake.objects[(up.INSTALL_PLAN, 'openshift-operators', 'install-upgrade')] = {
            'kind': 'InstallPlan', 'metadata': {'name': 'install-upgrade', 'namespace': 'openshift-operators'},
            'spec': {'approval': 'Manual', 'approved': False, 'clusterServiceVersionNames': [up.PIPELINES_PACKAGE + '.v2']}}
        code, out = self.main(['up', '--config', path], fake)
        self.assertEqual(code, 0)
        pending = json.loads(out)['openshiftPipelines']['upgradePending']
        self.assertEqual(pending['csvs'], [up.PIPELINES_PACKAGE + '.v2'])
        self.assertEqual(pending['approve'], 'oc patch installplans.operators.coreos.com install-upgrade -n '
                                             'openshift-operators --type merge -p \'{"spec":{"approved":true}}\'')
        self.assertFalse(fake.find(up.INSTALL_PLAN, 'install-upgrade', 'openshift-operators')['spec']['approved'])
        self.assertNotIn('patch', [m[0] for m in fake.mutations])
        self.assertIn('up never approves upgrades', self.stderr)
        # status shows it too, read-only, with the TektonConfig informational lines.
        before = len(fake.mutations)
        code, out = self.main(['status', '--config', path], fake)
        report = json.loads(out)
        self.assertEqual(report['tektonConfig'], {'ready': True, 'state': 'TektonConfig Ready True',
                                                  'pipelineTemplates': 'operator default (on)'})
        status = report['operators']['openshiftPipelines']
        self.assertEqual(status['installPlanApproval'], 'Manual')
        self.assertEqual(status['upgradePending']['name'], 'install-upgrade')
        self.assertEqual(fake.mutations[before:], [])

    def test_an_owned_subscription_changes_approval_only_when_configured(self):
        fake = FakeCluster(pipelines_ready=True)
        fake.add(owned_subscription(up.PIPELINES_PACKAGE, 'openshift-operators', 'Automatic'))
        installed_csv(fake, up.PIPELINES_PACKAGE, 'openshift-operators')
        fake.add(tekton_config(), resource='tektonconfig.operator.tekton.dev')
        foreign = {'kind': 'Subscription', 'metadata': {'name': 'osc', 'namespace': 'other-osc'},
                   'spec': {'name': up.OSC_PACKAGE, 'installPlanApproval': 'Automatic'}}
        fake.add(foreign)
        # Not configured: the owned Subscription keeps Automatic.
        code, out = self.main(['up', '--config', str(self.write(install={'deliveryRegistry': {'mode': 'zot'}}))], fake)
        self.assertEqual(code, 0)
        self.assertNotIn('installPlanApproval', json.loads(out)['openshiftPipelines'])
        self.assertNotIn('patch', [m[0] for m in fake.mutations])
        # Opted in: converted and reported; the foreign one is untouched.
        operators = {'pipelines': {'install': True, 'installPlanApproval': 'Manual'},
                     'sandbox': {'mode': 'kata', 'installPlanApproval': 'Manual'}}
        path = str(self.write(operators=operators, install={'deliveryRegistry': {'mode': 'zot'}}))
        code, out = self.main(['up', '--config', path], fake)
        self.assertEqual(code, 0)
        self.assertEqual(json.loads(out)['openshiftPipelines']['installPlanApproval'], {'from': 'Automatic', 'to': 'Manual'})
        self.assertEqual(fake.find(up.SUBSCRIPTION, up.PIPELINES_PACKAGE, 'openshift-operators')['spec']['installPlanApproval'],
                         'Manual')
        self.assertEqual(fake.find(up.SUBSCRIPTION, 'osc', 'other-osc')['spec']['installPlanApproval'], 'Automatic')
        self.assertEqual([m for m in fake.mutations if m[0] == 'patch'], [('patch', up.SUBSCRIPTION, up.PIPELINES_PACKAGE)])
        self.assertIn('from Automatic to Manual', self.stderr)
        # Idempotent: the next up patches nothing.
        before = len(fake.mutations)
        self.main(['up', '--config', path], fake)
        self.assertEqual([m for m in fake.mutations[before:] if m[0] == 'patch'], [])

    def test_an_owned_kata_subscription_follows_a_configured_approval(self):
        fake = FakeCluster(pipelines_ready=True)
        fake.add(owned_subscription(up.OSC_PACKAGE, up.OSC_NAMESPACE))
        installed_csv(fake, up.OSC_PACKAGE, up.OSC_NAMESPACE)
        code, out = self.main(['up', '--config', str(self.write(install={'deliveryRegistry': {'mode': 'zot'}}))], fake)
        self.assertNotIn('installPlanApproval', json.loads(out)['sandbox']['subscription'])
        code, out = self.main(['up', '--config', str(self.write(operators=MANUAL, install={'deliveryRegistry': {'mode': 'zot'}}))],
                              fake)
        self.assertEqual(code, 0)
        self.assertEqual(json.loads(out)['sandbox']['subscription']['installPlanApproval'],
                         {'from': 'Automatic', 'to': 'Manual'})

    def test_a_sandbox_operator_csv_without_subscription_is_preinstalled(self):
        fake = FakeCluster()
        installed_csv(fake, up.OSC_PACKAGE, up.OSC_NAMESPACE)
        code, out = self.main(['up', '--config', str(self.write(install={'deliveryRegistry': {'mode': 'zot'}}))], fake)
        self.assertEqual(code, 0)
        self.assertEqual(json.loads(out)['sandbox']['subscription'], {'action': 'preinstalled'})
        created = [m[1] for m in without_identity(fake.mutations) if m[0] == 'create']
        self.assertEqual(created, ['Subscription', 'KataConfig', 'Group'])
        self.assertIsNone(fake.find(up.SUBSCRIPTION, up.OSC_PACKAGE, up.OSC_NAMESPACE))

    def test_a_foreign_manual_subscription_is_never_approved(self):
        fake = FakeCluster()
        fake.add({'kind': 'Subscription', 'metadata': {'name': 'pipelines', 'namespace': 'custom-ns'},
                  'spec': {'name': up.PIPELINES_PACKAGE, 'installPlanApproval': 'Manual'}})
        with self.assertRaisesRegex(ValueError, r'Timed out after 900 s waiting for the pipelines operator .*InstallPlan '
                                                r'custom-ns/install-00001 .*awaits approval; up did not create this '
                                                r'Subscription, so an administrator approves it'):
            self.main(['up', '--config', str(self.write(operators=MANUAL))], fake)
        self.assertFalse(fake.find(up.INSTALL_PLAN, 'install-00001', 'custom-ns')['spec']['approved'])
        self.assertNotIn('patch', [m[0] for m in fake.mutations])

    def test_approval_options_rules_and_schema_agree(self):
        import jsonschema
        schema = json.loads(up.SCHEMA.read_text())
        valid = ({'pipelines': {'installPlanApproval': 'Manual', 'startingCSV': up.PIPELINES_PACKAGE + '.v1.24.4'},
                  'sandbox': {'mode': 'kata', 'installPlanApproval': 'Automatic', 'startingCSV': up.OSC_PACKAGE + '.v1.13.0'}},)
        invalid = (({'pipelines': {'installPlanApproval': 'manual'}}, 'must be Manual or Automatic'),
                   ({'pipelines': {'startingCSV': up.OSC_PACKAGE + '.v1.13.0'}}, 'must name a ClusterServiceVersion of'),
                   ({'pipelines': {'startingCSV': up.PIPELINES_PACKAGE + '.'}}, 'must name a ClusterServiceVersion of'),
                   ({'pipelines': {'startingCSV': up.PIPELINES_PACKAGE + '.-v1'}}, 'must name a ClusterServiceVersion of'),
                   ({'sandbox': {'mode': 'existing', 'installPlanApproval': 'Manual'}}, 'applies to mode kata only'),
                   ({'sandbox': {'mode': 'crun', 'acknowledgeNoKernelSandbox': True,
                                 'startingCSV': up.OSC_PACKAGE + '.v1.13.0'}}, 'applies to mode kata only'))
        base = json.loads(EXAMPLE.read_text())
        for operators in valid:
            config = dict(base, operators=operators)
            jsonschema.validate(config, schema)
            up.validate(copy.deepcopy(config))
        for operators, message in invalid:
            with self.subTest(operators=operators):
                config = dict(base, operators=dict(base['operators'], **operators))
                with self.assertRaisesRegex(ValueError, message):
                    up.validate(copy.deepcopy(config))
                if 'kata only' not in message:
                    with self.assertRaises(jsonschema.ValidationError):
                        jsonschema.validate(config, schema)
        objects = up.prerequisite_objects(up.validate(copy.deepcopy(base)))
        self.assertEqual(objects['pipelinesSubscription']['spec']['installPlanApproval'], 'Automatic')
        self.assertEqual(objects['sandboxSubscription']['spec']['installPlanApproval'], 'Automatic')
        self.assertNotIn('startingCSV', objects['pipelinesSubscription']['spec'])
        step = [s for s in up.plan_up(up.validate(copy.deepcopy(base)))['steps'] if s['step'] == 'openshift-pipelines'][0]
        self.assertIn('Automatic unless operators.*.installPlanApproval is Manual', step['installPlanApproval'])
        self.assertIn('installerIdentity.mode serviceaccount', step['tektonConfigPatch'])
        self.assertIn('installerIdentity.mode kubeconfig up never patches early', step['tektonConfigPatch'])

    def test_switching_to_automatic_approves_the_pending_owned_first_plan(self):
        # L-C: OLM does not approve the Manual plan generated before the switch.
        fake = FakeCluster()
        item = owned_subscription(up.PIPELINES_PACKAGE, 'openshift-operators', 'Manual', installed=False)
        fake.add(item)
        operators = {'pipelines': {'install': True, 'installPlanApproval': 'Automatic'}, 'sandbox': {'mode': 'existing'}}
        fake.add({'kind': 'RuntimeClass', 'metadata': {'name': 'kata'}, 'handler': 'kata'})
        fake.progress()  # OLM generates the Manual first plan.
        self.assertFalse(fake.find(up.INSTALL_PLAN, 'install-00001', 'openshift-operators')['spec']['approved'])
        code, out = self.main(['up', '--config', str(self.write(operators=operators,
                                                              install={'deliveryRegistry': {'mode': 'zot'}}))], fake)
        self.assertEqual(code, 0)
        report = json.loads(out)['openshiftPipelines']
        self.assertEqual(report['installPlanApproval'], {'from': 'Manual', 'to': 'Automatic'})
        self.assertEqual(report['installPlan']['name'], 'install-00001')
        self.assertTrue(fake.find(up.INSTALL_PLAN, 'install-00001', 'openshift-operators')['spec']['approved'])

    def test_the_pending_plan_hint_names_this_runs_switch(self):
        # This run switches Manual→Automatic, so a still-pending
        # Manual-generated plan was not left by an interrupted earlier run —
        # the timeout hint says so (#1397). The expected CSV is unresolved
        # (no startingCSV, no currentCSV yet), so up cannot approve the plan
        # in the switching run either.
        fake = FakeCluster()
        item = owned_subscription(up.PIPELINES_PACKAGE, 'openshift-operators', 'Manual', installed=False)
        item['status'] = {'state': 'UpgradePending',
                          'installPlanRef': {'name': 'p', 'namespace': 'openshift-operators'}}
        fake.add(item)
        fake.objects[(up.INSTALL_PLAN, 'openshift-operators', 'p')] = {
            'kind': 'InstallPlan', 'metadata': {'name': 'p', 'namespace': 'openshift-operators'},
            'spec': {'approved': False, 'clusterServiceVersionNames': [up.PIPELINES_PACKAGE + '.v1']}}
        fake.add({'kind': 'RuntimeClass', 'metadata': {'name': 'kata'}, 'handler': 'kata'})
        operators = {'pipelines': {'install': True, 'installPlanApproval': 'Automatic'}, 'sandbox': {'mode': 'existing'}}
        with self.assertRaises(ValueError) as raised:
            self.main(['up', '--config', str(self.write(operators=operators,
                                                        install={'deliveryRegistry': {'mode': 'zot'}}))], fake)
        message = str(raised.exception)
        self.assertIn('this run switched this Subscription from Manual after the plan was generated', message)
        self.assertNotIn('earlier switch', message)
        self.assertFalse(fake.find(up.INSTALL_PLAN, 'p', 'openshift-operators')['spec']['approved'])

    def test_a_preinstalled_sandbox_csv_must_succeed(self):
        fake = FakeCluster()
        installed_csv(fake, up.OSC_PACKAGE, up.OSC_NAMESPACE)
        fake.objects[(up.CSV, up.OSC_NAMESPACE, up.OSC_PACKAGE + '.v1')]['status']['phase'] = 'Failed'
        with self.assertRaisesRegex(ValueError, 'preinstalled ClusterServiceVersion openshift-sandboxed-containers-operator/'
                                                'sandboxed-containers-operator.v1 failed to install.*Nothing was changed'):
            self.main(['up', '--config', str(self.write(install={'deliveryRegistry': {'mode': 'zot'}}))], fake)
        self.assertEqual(fake.mutations, [], 'refused before the Pipelines Subscription or any other change')
        fake = FakeCluster()
        installed_csv(fake, up.OSC_PACKAGE, up.OSC_NAMESPACE)
        fake.objects[(up.CSV, up.OSC_NAMESPACE, up.OSC_PACKAGE + '.v1')]['status']['phase'] = 'Installing'
        with self.assertRaisesRegex(ValueError, r'Timed out after 900 s waiting for the preinstalled '
                                                r'sandboxed-containers-operator operator .*phase Installing'):
            self.main(['up', '--config', str(self.write(install={'deliveryRegistry': {'mode': 'zot'}}))], fake)

    def test_an_approved_upgrade_is_waited_for_until_the_new_csv_succeeds(self):
        class Upgrading(FakeCluster):
            polls = 0

            def progress(self):
                super().progress()
                item = self.find(up.SUBSCRIPTION, up.PIPELINES_PACKAGE, 'openshift-operators')
                self.polls += 1
                if item and self.polls == 4:  # OLM finishes the approved upgrade
                    item['status'].update(installedCSV=up.PIPELINES_PACKAGE + '.v2', state='AtLatestKnown')
                    self.objects[(up.CSV, 'openshift-operators', up.PIPELINES_PACKAGE + '.v2')] = {
                        'kind': 'ClusterServiceVersion', 'metadata': {'name': up.PIPELINES_PACKAGE + '.v2',
                                                                      'namespace': 'openshift-operators'},
                        'status': {'phase': 'Succeeded'}}

        fake = Upgrading(pipelines_ready=True)
        item = owned_subscription(up.PIPELINES_PACKAGE, 'openshift-operators', 'Manual')
        item['status'].update(state='UpgradePending', currentCSV=up.PIPELINES_PACKAGE + '.v2',
                              installPlanRef={'name': 'upgrade', 'namespace': 'openshift-operators'})
        fake.add(item)
        installed_csv(fake, up.PIPELINES_PACKAGE, 'openshift-operators')
        fake.objects[(up.INSTALL_PLAN, 'openshift-operators', 'upgrade')] = {
            'kind': 'InstallPlan', 'metadata': {'name': 'upgrade', 'namespace': 'openshift-operators'},
            'spec': {'approved': True, 'clusterServiceVersionNames': [up.PIPELINES_PACKAGE + '.v2']},
            'status': {'phase': 'Installing'}}
        detail = up.wait_csv(self.cluster(fake), item, 900, (UID, 'ai-sdlc-beta', up.PIPELINES_PACKAGE), {})
        self.assertEqual(detail, 'ClusterServiceVersion ' + up.PIPELINES_PACKAGE + '.v2 phase Succeeded')
        self.assertGreaterEqual(fake.polls, 4)
        # A failed upgrade plan is refused.
        fake = FakeCluster(pipelines_ready=True)
        fake.add(item)
        item['status']['installedCSV'] = up.PIPELINES_PACKAGE + '.v1'
        fake.add(item)
        installed_csv(fake, up.PIPELINES_PACKAGE, 'openshift-operators')
        fake.objects[(up.INSTALL_PLAN, 'openshift-operators', 'upgrade')] = {
            'kind': 'InstallPlan', 'metadata': {'name': 'upgrade', 'namespace': 'openshift-operators'},
            'spec': {'approved': True, 'clusterServiceVersionNames': [up.PIPELINES_PACKAGE + '.v2']},
            'status': {'phase': 'Failed'}}
        with self.assertRaisesRegex(ValueError, 'InstallPlan openshift-operators/upgrade of the upgrade to '
                                                'openshift-pipelines-operator-rh.v2 failed'):
            up.wait_csv(self.cluster(fake), item, 900, None, {})

    def test_a_configured_approval_applies_to_an_owned_subscription_with_install_false(self):
        fake = FakeCluster(pipelines_ready=True)
        fake.add(owned_subscription(up.PIPELINES_PACKAGE, 'openshift-operators', 'Automatic'))
        installed_csv(fake, up.PIPELINES_PACKAGE, 'openshift-operators')
        fake.add(tekton_config(), resource='tektonconfig.operator.tekton.dev')
        fake.add({'kind': 'RuntimeClass', 'metadata': {'name': 'kata'}, 'handler': 'kata'})
        operators = {'pipelines': {'install': False, 'installPlanApproval': 'Manual'}, 'sandbox': {'mode': 'existing'}}
        code, out = self.main(['up', '--config', str(self.write(operators=operators,
                                                              install={'deliveryRegistry': {'mode': 'zot'}}))], fake)
        self.assertEqual(code, 0)
        self.assertEqual(json.loads(out)['openshiftPipelines']['installPlanApproval'], {'from': 'Automatic', 'to': 'Manual'})
        self.assertEqual([m for m in fake.mutations if m[0] in ('create', 'patch') and m[1] == up.SUBSCRIPTION],
                         [('patch', up.SUBSCRIPTION, up.PIPELINES_PACKAGE)])

    def test_a_preinstalled_sandbox_csv_is_refused_when_failed_and_none_succeeded(self):
        # A Succeeded CSV of the package clears a sibling's Failed (#1397: the
        # preflight and the wait refuse a Failed CSV only while none has
        # succeeded, so the refusal happens before any change).
        fake = FakeCluster()
        installed_csv(fake, up.OSC_PACKAGE, up.OSC_NAMESPACE)
        fake.objects[(up.CSV, up.OSC_NAMESPACE, up.OSC_PACKAGE + '.v1')]['status']['phase'] = 'Failed'
        fake.objects[(up.CSV, up.OSC_NAMESPACE, up.OSC_PACKAGE + '.v2')] = {
            'kind': 'ClusterServiceVersion', 'metadata': {'name': up.OSC_PACKAGE + '.v2', 'namespace': up.OSC_NAMESPACE},
            'status': {'phase': 'Succeeded'}}
        code, out = self.main(['up', '--config', str(self.write(install={'deliveryRegistry': {'mode': 'zot'}}))], fake)
        self.assertEqual(code, 0)
        self.assertEqual(json.loads(out)['sandbox']['csv'], 'ClusterServiceVersion ' + up.OSC_PACKAGE + '.v2 phase Succeeded')
        # Failed + Installing: the wait would refuse the mix, so the read-only
        # preflight refuses it first — before the Pipelines Subscription.
        fake = FakeCluster()
        installed_csv(fake, up.OSC_PACKAGE, up.OSC_NAMESPACE)
        fake.objects[(up.CSV, up.OSC_NAMESPACE, up.OSC_PACKAGE + '.v1')]['status']['phase'] = 'Failed'
        fake.objects[(up.CSV, up.OSC_NAMESPACE, up.OSC_PACKAGE + '.v2')] = {
            'kind': 'ClusterServiceVersion', 'metadata': {'name': up.OSC_PACKAGE + '.v2', 'namespace': up.OSC_NAMESPACE},
            'status': {'phase': 'Installing'}}
        with self.assertRaisesRegex(ValueError, 'preinstalled ClusterServiceVersion openshift-sandboxed-containers-operator/'
                                                'sandboxed-containers-operator.v1 failed to install.*Nothing was changed'):
            self.main(['up', '--config', str(self.write(install={'deliveryRegistry': {'mode': 'zot'}}))], fake)
        self.assertEqual(fake.mutations, [], 'refused before the Pipelines Subscription or any other change')
        # The wait applies the same rule when the mix shows up while up waits.
        with self.assertRaisesRegex(ValueError, 'preinstalled ClusterServiceVersion '
                                                'openshift-sandboxed-containers-operator/'
                                                'sandboxed-containers-operator.v1 failed to install'):
            up.wait_preinstalled_csv(self.cluster(fake), up.OSC_PACKAGE, up.OSC_NAMESPACE, 900)

    def blocked_tekton(self, fake, params=PARAMS_1_17, version='v0.68.2'):
        fake.add(tekton_config('False', params=params, message='Components not in ready state: TektonAddon: reconcile '
                                                                'again'), resource='tektonconfig.operator.tekton.dev')
        templates_set(fake)
        fake.add({'kind': 'ConfigMap', 'metadata': {'name': 'pipelines-info', 'namespace': 'openshift-pipelines'},
                  'data': {'version': version}}, resource='configmap')

    def test_tekton_config_timeout_names_the_failing_components_bounded_and_sanitized(self):
        fake = FakeCluster()
        fake.add(tekton_config('False', params=PARAMS_1_17,
                               message='Components not in ready state: TektonAddon: reconcile again'),
                 resource='tektonconfig.operator.tekton.dev')
        fake.add({'kind': 'TektonAddon', 'metadata': {'name': 'addon'}, 'status': {'conditions': [
            {'type': 'InstallerSetReady', 'status': 'False',
             'message': 'Installer set not ready: pipelines templates not yet ready'},
            {'type': 'DependenciesInstalled', 'status': 'True'}]}}, resource=up.TEKTON_ADDON)
        templates_set(fake, TEMPLATES_REFUSED + '\x1b[31m\n' + 'x' * 2000)
        for index in range(6):
            fake.add({'kind': 'TektonInstallerSet', 'metadata': {'name': 'zz-set-%d' % index},
                      'status': {'conditions': [{'type': 'Ready', 'status': 'False\x07', 'message': 'not ready'}]}},
                     resource=up.TEKTON_INSTALLER_SET)
        fake.add({'kind': 'TektonInstallerSet', 'metadata': {'name': 'healthy'},
                  'status': {'conditions': [{'type': 'Ready', 'status': 'True'}]}}, resource=up.TEKTON_INSTALLER_SET)
        config = {'kubeconfig': str(self.dir / 'kubeconfig'), 'context': 'admin', 'install': {'tektonCI': True}}
        with self.assertRaises(ValueError) as raised:
            up.wait_tekton_config(self.cluster(fake, config), config, 30, {})
        message = str(raised.exception)
        self.assertTrue(message.startswith('Timed out after 30 s waiting for TektonConfig config to be Ready (last state: '
                                           'TektonConfig Ready False); failing components: TektonConfig config Ready False: '
                                           'Components not in ready state'), message)
        self.assertIn('TektonAddon addon InstallerSetReady False: Installer set not ready: pipelines templates not yet ready',
                      message)
        self.assertNotIn('DependenciesInstalled', message)
        self.assertIn('TektonInstallerSet addon-custom-pipelinestemplate-x7k2p Ready False: ' + TEMPLATES_REFUSED, message)
        self.assertNotIn('\x1b', message)
        self.assertNotIn('\x07', message)
        self.assertNotIn('x' * 300, message)
        self.assertIn('3 more TektonInstallerSets not ready', message)
        self.assertNotIn('healthy', message)
        self.assertIn('The pipelines templates addon is refused', message)
        self.assertIn(up.tekton_ci_install.tekton_config_command(None, config['kubeconfig'], 'admin', PARAMS_1_17), message)
        self.assertIn('up applies it itself', message)
        self.assertLess(len(message), 4000)
        self.assertNotIn('patch', [m[0] for m in fake.mutations], 'without configureOpenShiftPipelines nothing is patched')
        # Templates still installing: no hint.
        fake = FakeCluster()
        fake.add(tekton_config('False', params=PARAMS_1_17), resource='tektonconfig.operator.tekton.dev')
        templates_set(fake, 'reconcile again and proceed')
        with self.assertRaises(ValueError) as raised:
            up.wait_tekton_config(self.cluster(fake, config), config, 30, {})
        self.assertNotIn('templates addon is refused', str(raised.exception))

    def configure_config(self, mode='serviceaccount'):
        return {'kubeconfig': str(self.dir / 'kubeconfig'), 'context': 'admin', 'installerIdentity': {'mode': mode},
                'install': {'tektonCI': True, 'configureOpenShiftPipelines': True}}

    def test_with_configure_the_reviewed_patch_unblocks_only_the_templates_deadlock(self):
        class Reconciling(FakeCluster):
            def __call__(self, command, **kwargs):
                result = super().__call__(command, **kwargs)
                item = self.find('tektonconfig.operator.tekton.dev', 'config')
                params = ((item or {}).get('spec') or {}).get('addon', {}).get('params') or []
                if {'name': 'pipelineTemplates', 'value': 'false'} in params:
                    item['status']['conditions'][0]['status'] = 'True'
                return result

        fake = Reconciling()
        self.blocked_tekton(fake)
        config, report = self.configure_config(), {}
        gaps = [['configuration TektonConfig config addon (pipelineTemplates)'], []]
        with patch.object(up.tekton_ci_install, 'openshift_pipelines_gaps', lambda *a, **k: gaps.pop(0) if len(gaps) > 1 else gaps[0]), \
                redirect_stderr(io.StringIO()) as err:
            self.assertEqual(up.wait_tekton_config(self.cluster(fake, config), config, 900, report), 'TektonConfig Ready True')
        self.assertEqual([m for m in fake.mutations if m[0] == 'patch'],
                         [('patch', 'tektonconfig.operator.tekton.dev', 'config')])
        params = fake.find('tektonconfig.operator.tekton.dev', 'config')['spec']['addon']['params']
        self.assertEqual(params, up.tekton_ci_install.openshift_addon_params(PARAMS_1_17))
        self.assertEqual(params[:2], PARAMS_1_17[:2], '1.17 parameters are kept')
        self.assertEqual(report['tektonConfigPatch']['patched'], True)
        self.assertIn('cluster-wide', err.getvalue())

    def test_the_early_patch_is_never_applied_outside_the_deadlock(self):
        cases = (('ready', tekton_config('True', params=PARAMS_1_17), None, self.configure_config()),
                 ('installing', tekton_config('False', params=PARAMS_1_17), 'reconcile again and proceed',
                  self.configure_config()),
                 ('addon off', tekton_config('False', params=[{'name': 'pipelineTemplates', 'value': 'false'}]),
                  TEMPLATES_REFUSED, self.configure_config()),
                 ('kubeconfig mode', tekton_config('False', params=PARAMS_1_17), TEMPLATES_REFUSED,
                  self.configure_config('kubeconfig')))
        for name, item, message, config in cases:
            with self.subTest(name), patch.object(up.tekton_ci_install, 'configure_openshift_pipelines',
                                                  side_effect=AssertionError('patched')):
                fake = FakeCluster()
                fake.add(item, resource='tektonconfig.operator.tekton.dev')
                if message:
                    templates_set(fake, message)
                try:
                    up.wait_tekton_config(self.cluster(fake, config), config, 20, {})
                except ValueError as error:
                    self.assertTrue(str(error).startswith('Timed out'), error)
                    if name == 'kubeconfig mode':
                        self.assertIn('up applies it itself', str(error))
                self.assertNotIn('patch', [m[0] for m in fake.mutations])

    def test_the_tekton_minimum_version_is_refused_before_the_early_patch(self):
        fake = FakeCluster()
        self.blocked_tekton(fake, version='v0.59.3')
        config = self.configure_config()
        with patch.object(up.tekton_ci_install, 'configure_openshift_pipelines', side_effect=AssertionError('patched')), \
                self.assertRaisesRegex(ValueError, r'too old: Tekton Pipelines version v0.59.3 \(needs v0.65 or later\)'):
            up.wait_tekton_config(self.cluster(fake, config), config, 900, {})
        self.assertNotIn('patch', [m[0] for m in fake.mutations])

    def test_the_early_patch_keeps_the_operator_readiness_refusal(self):
        fake = FakeCluster()
        self.blocked_tekton(fake)
        config = self.configure_config()
        with patch.object(up.tekton_ci_install, 'openshift_pipelines_gaps',
                          lambda *a, **k: ['deployment openshift-pipelines/tekton-pipelines-webhook',
                                           'configuration TektonConfig config addon (pipelineTemplates)']), \
                redirect_stderr(io.StringIO()), self.assertRaises(ValueError) as raised:
            up.wait_tekton_config(self.cluster(fake, config), config, 900, {})
        self.assertIn('not installed or not ready', str(raised.exception))
        self.assertIn('the TektonConfig was not changed', str(raised.exception))
        self.assertNotIn('nothing was changed', str(raised.exception))
        self.assertNotIn('patch', [m[0] for m in fake.mutations])


class DownTests(Base):
    def test_down_removes_only_installer_owned_objects_and_keeps_operators(self):
        state = self.record()
        fake = installed_cluster()
        code, out = self.main(['down', '--config', str(self.write()), '--yes'], fake)
        self.assertEqual(code, 0)
        deleted = {m[2] for m in fake.mutations if m[0] == 'delete'}
        self.assertIn(('helm-uninstall',), fake.mutations)
        self.assertEqual(deleted, {'ai-sdlc-runtime', 'ai-sdlc-ci', 'ai-sdlc-vuln-intake', 'ai-sdlc-reviewers', 'ai-sdlc-ci-runs'})
        for kept in ('ai-sdlc-production', 'someone-else', 'other-cluster-ns', up.OSC_NAMESPACE):
            self.assertIsNotNone(fake.find('namespaces', kept), kept)
        self.assertIsNotNone(fake.find(up.SUBSCRIPTION, up.PIPELINES_PACKAGE, up.OPERATORS_NAMESPACE))
        self.assertFalse(state.exists())
        plan = json.loads(out.split('\n}\n')[0] + '\n}')
        self.assertEqual(len(plan['operatorsKept']), 8)

    def test_remove_operators_deletes_only_what_up_created(self):
        self.record()
        fake = installed_cluster()
        self.main(['down', '--config', str(self.write()), '--yes', '--remove-operators'], fake)
        deleted = [m[1:] for m in fake.mutations if m[0] == 'delete']
        self.assertEqual(deleted[-8:], [
            (up.KATA_CONFIG, 'cluster-kataconfig'), ('tektonconfig.operator.tekton.dev', 'config'),
            (up.SUBSCRIPTION, up.PIPELINES_PACKAGE), (up.CSV, up.PIPELINES_PACKAGE + '.v1'),
            (up.SUBSCRIPTION, up.OSC_PACKAGE), (up.CSV, up.OSC_PACKAGE + '.v1'),
            (up.OPERATOR_GROUP, 'sandboxed-containers-operator'), ('namespaces', up.OSC_NAMESPACE)])
        self.assertIsNotNone(fake.find(up.SUBSCRIPTION, 'cert-manager', 'openshift-operators'))
        self.assertIsNone(fake.find(up.SUBSCRIPTION, up.OSC_PACKAGE, up.OSC_NAMESPACE))
        self.assertIsNone(fake.find('namespaces', up.OSC_NAMESPACE))

    def test_warnings_for_kataconfig_and_the_kept_backup_claim(self):
        self.record()
        fake = installed_cluster()
        code, out = self.main(['down', '--config', str(self.write()), '--plan', '--remove-operators'], fake)
        plan = json.loads(out)
        self.assertEqual(plan['warnings'], [up.BACKUP_WARNING, up.KATA_WARNING])
        self.assertIn('backup PersistentVolumeClaim', plan['destroyed'][0])
        prompts = []
        self.main(['down', '--config', str(self.write()), '--remove-operators'], fake, interactive=True,
                  prompt=lambda text: prompts.append(text) or 'ai-sdlc-beta')
        self.assertIn('reboots every node', self.stderr)
        self.assertIn('backups are lost', self.stderr)

    def test_a_shared_package_or_preexisting_tektonconfig_is_never_removed(self):
        self.record()
        fake = installed_cluster()
        fake.add({'kind': 'Subscription', 'metadata': {'name': 'pipelines-too', 'namespace': 'elsewhere'},
                  'spec': {'name': up.PIPELINES_PACKAGE}})
        self.main(['down', '--config', str(self.write()), '--yes', '--remove-operators'], fake)
        deleted = [m[1:] for m in fake.mutations if m[0] == 'delete']
        self.assertIn((up.SUBSCRIPTION, up.PIPELINES_PACKAGE), deleted)
        self.assertNotIn((up.CSV, up.PIPELINES_PACKAGE + '.v1'), deleted)
        self.assertNotIn(('tektonconfig.operator.tekton.dev', 'config'), deleted)
        self.assertIn((up.CSV, up.OSC_PACKAGE + '.v1'), deleted)
        self.record()
        fake = installed_cluster()
        fake.find(up.SUBSCRIPTION, up.PIPELINES_PACKAGE, up.OPERATORS_NAMESPACE)['metadata']['annotations'][
            up.TEKTON_CONFIG_PREEXISTED] = 'true'
        self.main(['down', '--config', str(self.write()), '--yes', '--remove-operators'], fake)
        self.assertNotIn(('delete', 'tektonconfig.operator.tekton.dev', 'config'), fake.mutations)
        self.assertIn(('delete', up.CSV, up.PIPELINES_PACKAGE + '.v1'), fake.mutations)

    def test_objects_of_another_configuration_are_kept(self):
        self.record()
        fake = installed_cluster()
        kata = fake.find(up.KATA_CONFIG, 'cluster-kataconfig')
        kata['metadata']['annotations'][up.UP_CLUSTER_ANNOTATION] = 'another-beta'
        self.main(['down', '--config', str(self.write()), '--yes', '--remove-operators'], fake)
        self.assertIsNotNone(fake.find(up.KATA_CONFIG, 'cluster-kataconfig'))

    def test_a_recreated_tektonconfig_is_not_taken_for_the_original(self):
        self.record()
        fake = installed_cluster()
        fake.find('tektonconfig.operator.tekton.dev', 'config')['metadata']['uid'] = 'original'
        fake.recreate_tekton_config = True
        code, out = self.main(['down', '--config', str(self.write()), '--yes', '--remove-operators'], fake)
        deleted = [m[1:] for m in fake.mutations if m[0] == 'delete']
        tekton = ('tektonconfig.operator.tekton.dev', 'config')
        # The original first, then the operator, then the recreated copy.
        self.assertEqual([d for d in deleted if d == tekton], [tekton, tekton])
        self.assertLess(deleted.index(tekton), deleted.index((up.SUBSCRIPTION, up.PIPELINES_PACKAGE)))
        self.assertGreater(len(deleted) - 1 - deleted[::-1].index(tekton), deleted.index((up.CSV, up.PIPELINES_PACKAGE + '.v1')))
        result = json.loads(out[out.rindex('{\n  "deleted"'):])
        self.assertIn('finalizer', result['leftovers'][0])

    def test_an_interrupted_down_still_removes_the_csv_on_retry(self):
        self.record()
        fake = installed_cluster()
        fake.fail_deletes = {(up.CSV, up.OSC_PACKAGE + '.v1')}
        with self.assertRaises(subprocess.CalledProcessError):
            self.main(['down', '--config', str(self.write()), '--yes', '--remove-operators'], fake)
        self.assertIsNone(fake.find(up.SUBSCRIPTION, up.OSC_PACKAGE, up.OSC_NAMESPACE))
        self.assertTrue((install.state_dir('ai-sdlc-beta') / up.PENDING).exists())
        fake.fail_deletes = set()
        code, _ = self.main(['down', '--config', str(self.write()), '--yes', '--remove-operators'], fake)
        self.assertEqual(code, 0)
        self.assertIsNone(fake.find(up.CSV, up.OSC_PACKAGE + '.v1', up.OSC_NAMESPACE))
        self.assertFalse(install.state_dir('ai-sdlc-beta').exists())

    def test_operator_namespace_in_use_by_another_subscription_is_kept(self):
        self.record()
        fake = installed_cluster()
        fake.add({'kind': 'Subscription', 'metadata': {'name': 'other-operator', 'namespace': up.OSC_NAMESPACE},
                  'spec': {'name': 'other-operator'}})
        code, out = self.main(['down', '--config', str(self.write()), '--yes', '--remove-operators'], fake)
        self.assertIsNotNone(fake.find('namespaces', up.OSC_NAMESPACE))
        self.assertIsNotNone(fake.find(up.OPERATOR_GROUP, 'sandboxed-containers-operator', up.OSC_NAMESPACE))
        self.assertIsNotNone(fake.find(up.SUBSCRIPTION, 'other-operator', up.OSC_NAMESPACE))
        result = json.loads(out[out.rindex('{\n  "deleted"'):])
        self.assertTrue(all('other-operator' in k for k in result['keptInUse']))

    def test_confirmation_is_required(self):
        self.record()
        fake = installed_cluster()
        with self.assertRaisesRegex(ValueError, '--yes'):
            self.main(['down', '--config', str(self.write())], fake, interactive=False)
        self.assertEqual(fake.mutations, [])
        with self.assertRaisesRegex(ValueError, 'did not match'):
            self.main(['down', '--config', str(self.write())], fake, interactive=True, prompt=lambda _: 'nope')
        self.assertEqual(fake.mutations, [])
        code, _ = self.main(['down', '--config', str(self.write())], fake, interactive=True, prompt=lambda _: 'ai-sdlc-beta')
        self.assertEqual(code, 0)
        self.assertIn(('helm-uninstall',), fake.mutations)

    def test_plan_is_read_only(self):
        self.record()
        fake = installed_cluster()
        code, out = self.main(['down', '--config', str(self.write()), '--plan', '--remove-operators'], fake)
        self.assertEqual(code, 0)
        self.assertEqual(fake.mutations, [])
        plan = json.loads(out)
        self.assertEqual(plan['helmRelease'], 'deployed')
        self.assertNotIn('ai-sdlc-production', plan['namespaces'])

    def test_a_different_cluster_is_refused_and_forget_state_touches_no_cluster(self):
        state = self.record(uid='destroyed-cluster')
        fake = installed_cluster()
        with self.assertRaisesRegex(ValueError, 'different OpenShift cluster'):
            self.main(['down', '--config', str(self.write()), '--yes'], fake)
        self.assertEqual(fake.mutations, [])
        calls = len(fake.calls)
        code, _ = self.main(['down', '--config', str(self.write()), '--forget-state', '--yes'], fake)
        self.assertEqual(code, 0)
        self.assertFalse(state.exists())
        self.assertEqual(len(fake.calls), calls)

    def test_forget_state_refuses_a_kind_state(self):
        state = install.state_dir('ai-sdlc-beta')
        state.mkdir(parents=True)
        (state / 'ownership.json').write_text('{}')
        with self.assertRaisesRegex(ValueError, 'not an OpenShift installation'):
            self.main(['down', '--config', str(self.write()), '--forget-state', '--yes'])
        self.assertTrue(state.exists())

    def test_without_a_record_only_operators_are_candidates(self):
        fake = installed_cluster()
        code, out = self.main(['down', '--config', str(self.write()), '--yes'], fake)
        self.assertEqual(code, 0)
        self.assertEqual(fake.mutations, [])

    def test_down_options_are_down_only(self):
        with self.assertRaisesRegex(ValueError, 'down only'):
            self.main(['up', '--config', str(self.write()), '--remove-operators'])


def add_workloads(fake, ready=True, skip=()):
    for name in up.expected_workloads(up.validate(json.loads(EXAMPLE.read_text()))):
        kind, workload = name.split('/')
        if name in skip:
            continue
        fake.add({'kind': kind.capitalize(), 'metadata': {'name': workload, 'namespace': 'ai-sdlc-runtime'},
                  'spec': {'replicas': 1}, 'status': {'readyReplicas': 1 if ready else 0}}, resource=kind + 's.apps')


class StatusTests(Base):
    def setUp(self):
        super().setUp()
        self.installer = Installer()

    def status(self, fake):
        state = install.state_dir('ai-sdlc-beta')
        before = {p.name: p.read_bytes() for p in state.iterdir()} if state.exists() else {}
        code, out = self.main(['status', '--config', str(self.write())], fake, self.installer)
        after = {p.name: p.read_bytes() for p in state.iterdir()} if state.exists() else {}
        self.assertEqual(before, after, 'status must not change the local state')
        self.assertEqual(self.installer.calls, [], 'status never runs the installer')
        self.assertEqual(fake.mutations, [])
        return code, json.loads(out)

    def test_status_reports_each_layer_read_only(self):
        self.record()
        fake = installed_cluster()
        add_workloads(fake)
        fake.add({'kind': 'RuntimeClass', 'metadata': {'name': 'kata'}, 'handler': 'kata',
                  'scheduling': {'nodeSelector': {KATA_LABEL: ''}}})
        fake.add(route('console', 'ai-sdlc-runtime', 'console.apps.example', 'ai-sdlc-flow-console'),
                 resource='routes.route.openshift.io')
        fake.add(route('rest-villains', 'ai-sdlc-production', 'villains.apps.example', 'rest-villains', part_of=True),
                 resource='routes.route.openshift.io')
        fake.add({'kind': 'Route', 'metadata': {'name': 'admission', 'namespace': 'ai-sdlc-runtime'},
                  'spec': {'host': 'other.apps.example', 'to': {'kind': 'Service', 'name': 'ai-sdlc-admission-controller'}}},
                 resource='routes.route.openshift.io')
        fake.add({'kind': 'Config', 'metadata': {'name': 'cluster'}, 'spec': {'managementState': 'Managed',
                  'storage': {'s3': {}}, 'disableRedirect': True}}, resource='configs.imageregistry.operator.openshift.io')
        code, report = self.status(fake)
        self.assertEqual(code, 0)
        self.assertTrue(report['ready'])
        self.assertTrue(report['installer']['installed'])
        self.assertTrue(report['operators']['openshiftPipelines']['createdByUp'])
        self.assertEqual(report['tektonGaps'], [])
        self.assertEqual(report['runtimeClass'], {'name': 'kata', 'present': True, 'handler': 'kata'})
        self.assertEqual(report['consoleRoutes'], ['https://console.apps.example/'])
        self.assertEqual(report['console'], {'url': 'https://console.apps.example/'})
        self.assertEqual(report['production'], {'exposure': 'route', 'routes': [
            {'name': 'rest-villains', 'url': 'https://villains.apps.example/'}]})
        self.assertTrue(report['imageRegistry']['disableRedirect'])

    def test_status_reports_the_repository_the_live_policy_serves(self):
        # An interrupted rotation may already serve its target before any
        # served record exists: the live policy is the binding (#1644).
        self.record()
        fake = installed_cluster()
        add_workloads(fake)
        fake.add({'kind': 'ConfigMap', 'metadata': {'name': 'ai-sdlc-authority', 'namespace': 'ai-sdlc-runtime'},
                  'data': {'policy.json': json.dumps({'repository': 'os-santiago/ai-sdlc-eval-go-20261222a'})}},
                 resource='configmap')
        _, report = self.status(fake)
        self.assertEqual(report['repository']['served'], 'os-santiago/ai-sdlc-eval-go-20261222a')
        self.assertIsNone(report['repository']['interrupted'])

    def test_status_reports_nodes_waiting_to_install_kata(self):
        self.record()
        fake = installed_cluster()
        add_workloads(fake)
        fake.find(up.KATA_CONFIG, 'cluster-kataconfig')['spec'] = {}
        code, report = self.status(fake)
        self.assertEqual(code, 1)
        self.assertFalse(report['ready'])
        kata = report['kata']
        self.assertEqual((kata['installed'], kata['waitingToInstall'], kata['scheduledWithoutRuntime']),
                         (['worker-0', 'worker-1'], ['master-0'], ['master-0']))
        self.assertTrue(any('failed to find runtime handler kata' in p for p in kata['problems']))
        # With the default selector, every scheduled node has the runtime.
        fake = installed_cluster()
        add_workloads(fake)
        code, report = self.status(fake)
        self.assertEqual((code, report['kata']['waitingToInstall'], report['kata']['problems']), (0, [], []))

    def test_status_ignores_a_stale_waiting_list(self):
        # #1184: after the selector patch the operator kept the unlabelled
        # control-plane node in waitingToInstall.
        self.record()
        fake = installed_cluster()
        add_workloads(fake)
        fake.progress()
        fake.find(up.KATA_CONFIG, 'cluster-kataconfig')['status']['kataNodes']['waitingToInstall'] = ['master-0']
        code, report = self.status(fake)
        self.assertEqual((code, report['kata']['problems'], report['kata']['staleWaiting']), (0, [], ['master-0']))
        self.assertTrue(report['ready'])

    def test_status_is_not_ready_when_kata_can_run_nowhere(self):
        self.record()
        fake = installed_cluster()
        add_workloads(fake)
        fake.progress()
        fake.find(up.KATA_CONFIG, 'cluster-kataconfig')['status']['kataNodes'] = {'installed': []}
        fake.find('runtimeclasses.node.k8s.io', 'kata')['scheduling'] = {'nodeSelector': {'example.com/none': ''}}
        code, report = self.status(fake)
        self.assertEqual((code, report['ready']), (1, False))
        self.assertEqual(report['kata']['problems'], ['no node has the kata runtime installed', 'RuntimeClass kata selects no node'])

    def test_a_connection_record_without_ready_workloads_is_not_ready(self):
        self.record()
        fake = installed_cluster()
        fake.add({'kind': 'RuntimeClass', 'metadata': {'name': 'kata'}, 'handler': 'kata'})
        code, report = self.status(fake)
        self.assertEqual(code, 1)
        self.assertIn('statefulset/ai-sdlc-postgres', report['installer']['missing'])
        add_workloads(fake, ready=False)
        code, report = self.status(fake)
        self.assertEqual(code, 1)
        self.assertIn('deployment/ai-sdlc-flow-console', report['installer']['notReady'])
        add_workloads(fake)
        fake.catalog_ready = False
        code, report = self.status(fake)
        self.assertEqual((code, report['tektonCI']['ready']), (1, False))

    def test_status_without_installation_is_not_ready(self):
        code, report = self.status(FakeCluster())
        self.assertEqual(code, 1)
        self.assertFalse(report['installer']['installed'])
        self.assertFalse(report['runtimeClass']['present'])


IMAGE = 'registry.redhat.io/openshift4/ose-oauth-proxy@sha256:' + 'b' * 64
CONSOLE = {'route': {'group': 'ai-sdlc-console', 'proxyImage': IMAGE, 'oauthCIDRs': ['203.0.113.10/32'],
                     'apiServerCIDRs': ['10.0.0.10/32'], 'cookieSecret': 'console-cookie', 'host': 'console.apps.example.net',
                     'cookieExpireHours': 4}}
CHART_SCHEMA = install.ROOT / 'runtime/k8s/deploy/helm/ai-sdlc-k8s-runtime/values.schema.json'


class RouteConfigTests(Base):
    """console.route, production and storage (#1155)."""

    def test_schema_and_loader_agree_on_the_new_blocks(self):
        schema = json.loads(up.SCHEMA.read_text())['properties']
        self.assertEqual(set(schema['console']['properties']['route']['properties']),
                         set(up.CONSOLE_ROUTE_REQUIRED + up.CONSOLE_ROUTE_OPTIONAL))
        self.assertEqual(set(schema['console']['properties']['route']['required']), set(up.CONSOLE_ROUTE_REQUIRED))
        self.assertEqual(set(schema['storage']['properties']), {k for k, _ in up.STORAGE_FLAGS})
        self.assertEqual(set(schema['production']['properties']['exposure']['enum']), set(up.PRODUCTION_EXPOSURES))
        # The console route patterns are the chart's own.
        chart = json.loads(CHART_SCHEMA.read_text())['properties']['console']['properties']['route']['properties']
        route = schema['console']['properties']['route']['properties']
        for key in ('group', 'proxyImage', 'cookieSecret', 'host'):
            self.assertEqual(route[key]['pattern'], chart[key]['pattern'], key)
        for key in ('oauthCIDRs', 'apiServerCIDRs'):
            self.assertEqual(route[key]['items']['pattern'], chart[key]['items']['pattern'], key)

    def test_valid_blocks_pass_both(self):
        import jsonschema
        schema = json.loads(up.SCHEMA.read_text())
        base = json.loads(EXAMPLE.read_text())
        for config in (dict(base, console=CONSOLE, production={'exposure': 'route', 'appsDomain': 'apps.example.net',
                                                               'linkModule': 'rest-villains'},
                            storage={'storageClass': 'gp3-csi', 'sharedStorageClass': 'ocs-storagecluster-cephfs'}),
                       dict(base, production={'exposure': 'nodeport'}, storage={})):
            jsonschema.validate(config, schema)
            up.validate(config)

    def test_invalid_blocks_are_refused_by_both(self):
        import jsonschema
        schema = json.loads(up.SCHEMA.read_text())
        base = json.loads(EXAMPLE.read_text())
        route = CONSOLE['route']
        cases = {
            'route unknown field': {'console': {'route': dict(route, token='x')}},
            'route without group': {'console': {'route': {k: v for k, v in route.items() if k != 'group'}}},
            'tag-only image': {'console': {'route': dict(route, proxyImage='registry.example/oauth-proxy:v4.4')}},
            'any network': {'console': {'route': dict(route, oauthCIDRs=['0.0.0.0/0'])}},
            'empty networks': {'console': {'route': dict(route, oauthCIDRs=[])}},
            'duplicate network': {'console': {'route': dict(route, apiServerCIDRs=['10.0.0.1/32', '10.0.0.1/32'])}},
            'bad secret': {'console': {'route': dict(route, cookieSecret='Bad_Name')}},
            'hours': {'console': {'route': dict(route, cookieExpireHours=48)}},
            'exposure': {'production': {'exposure': 'ingress'}},
            'apps domain with nodeport': {'production': {'exposure': 'nodeport', 'appsDomain': 'apps.example.net'}},
            'bad apps domain': {'production': {'exposure': 'route', 'appsDomain': 'Apps.Example'}},
            'storage unknown': {'storage': {'class': 'gp3'}},
            'bad storage class': {'storage': {'storageClass': 'Gp3_CSI'}},
        }
        for name, changes in cases.items():
            config = dict(base, **changes)
            with self.subTest(name):
                with self.assertRaises(jsonschema.ValidationError):
                    jsonschema.validate(config, schema)
                with self.assertRaises(ValueError):
                    up.validate(config)

    def test_console_route_requires_the_console(self):
        config = json.loads(EXAMPLE.read_text())
        config.update(console=CONSOLE)
        config['install']['flowConsole'] = False
        with self.assertRaisesRegex(ValueError, 'console.route requires install.flowConsole'):
            up.validate(config)

    def test_flags_derive_from_the_blocks(self):
        config = up.load(self.write(console=CONSOLE, storage={'storageClass': 'gp3-csi', 'sharedStorageClass': 'cephfs'}))
        for command in ('local', 'plan'):
            argv = up.installer_args(config, command)
            self.assertEqual(argv[argv.index('--storage-class') + 1], 'gp3-csi')
            self.assertEqual(argv[argv.index('--shared-storage-class') + 1], 'cephfs')
            tail = argv[argv.index('--console-route'):]
            self.assertEqual(tail, ['--console-route', '--console-route-group', 'ai-sdlc-console', '--console-route-proxy-image',
                                    IMAGE, '--console-route-cookie-secret', 'console-cookie', '--console-route-host',
                                    'console.apps.example.net', '--console-route-oauth-cidr', '203.0.113.10/32',
                                    '--console-route-api-cidr', '10.0.0.10/32', '--console-route-cookie-expire-hours', '4'])
        plain = up.load(self.write())
        self.assertNotIn('--console-route', up.installer_args(plain))
        self.assertNotIn('--storage-class', up.installer_args(plain))
        self.assertEqual(up.production_role_vars(plain), {'ai_sdlc_production_exposure': 'route',
                                                          'ai_sdlc_production_namespace': 'ai-sdlc-production',
                                                          'ai_sdlc_production_apps_domain': ''})
        self.assertIsNone(up.production_role_vars(up.load(self.write(production=None))))

    def test_the_real_installer_plan_accepts_the_derived_flags(self):
        """Offline ./install.sh plan --platform openshift with the derived argv:
        the installer's own validation, and the chart render when the pinned
        helm is available (AI_SDLC_TEST_HELM or helm on PATH)."""
        import shutil
        helm = os.environ.get('AI_SDLC_TEST_HELM', 'helm')
        minimal = {'apiVersion': up.API_VERSION, 'kind': up.KIND, 'cluster': 'ai-sdlc-beta', 'kubeconfig': 'kubeconfig',
                   'context': 'admin', 'operators': {'sandbox': {'mode': 'existing'}}, 'console': CONSOLE,
                   'storage': {'storageClass': 'gp3-csi', 'sharedStorageClass': 'cephfs'},
                   'production': {'exposure': 'route'},
                   'install': {'repository': 'OWNER/REPO', 'profile': 'maintenance',
                               'images': str(install.LOCAL / 'images.lock.json'), 'flowConsole': True}}
        path = self.dir / 'minimal.json'
        path.write_text(json.dumps(minimal))
        config = up.load(path)
        rendered = []

        def run(command, **kwargs):
            files = [str(command[i + 1]) for i, arg in enumerate(command) if arg == '-f']
            rendered.append(json.loads(Path(files[-1]).read_text()))
            if shutil.which(helm):
                result = subprocess.run([str(c) for c in command], check=True, capture_output=True, text=True)
                rendered.append(result.stdout)
            return completed()

        out = io.StringIO()
        with patch.object(install, 'tools', return_value={'helm': helm}), patch.object(install, 'run', side_effect=run), \
                redirect_stdout(out), redirect_stderr(io.StringIO()):
            self.assertEqual(install.main(up.installer_args(config, 'plan')), 0)
        plan = json.loads(out.getvalue())
        self.assertEqual(plan['platform'], 'openshift')
        self.assertEqual(plan['consoleRoute']['group'], 'ai-sdlc-console')
        self.assertEqual(plan['storage']['storageClass'], 'gp3-csi')
        self.assertEqual(rendered[0]['console']['route']['apiServerCIDRs'], ['10.0.0.10/32'])
        if len(rendered) > 1:
            self.assertIn('kind: Route', rendered[1])
            self.assertIn('host: console.apps.example.net', rendered[1])

    def test_kind_refuses_the_console_route_flags(self):
        with patch.object(install, 'tools') as tools, self.assertRaisesRegex(ValueError, 'openshift platform'):
            install.main(['plan', '--flow-console', '--console-route', '--console-route-group', 'g',
                          '--console-route-proxy-image', IMAGE, '--console-route-oauth-cidr', '203.0.113.10/32'])
        tools.assert_not_called()

    def test_up_plan_names_the_console_route_and_the_production_role(self):
        out = io.StringIO()
        with redirect_stdout(out):
            up.main(['up', '--config', str(self.write(console=CONSOLE)), '--plan'], runner=None, installer=None)
        plan = json.loads(out.getvalue())
        self.assertEqual(plan['console']['group'], 'ai-sdlc-console')
        self.assertIn('--console-route', plan['steps'][-1]['run'])
        self.assertEqual(plan['production']['roleVars']['ai_sdlc_production_exposure'], 'route')
        self.assertIn('admitted production Route', plan['production']['consoleLink'])


def registry_cluster():
    fake = FakeCluster()
    fake.add({'kind': 'Config', 'metadata': {'name': 'cluster'}, 'spec': {'managementState': 'Managed', 'storage': {'pvc': {}}}},
             resource='configs.imageregistry.operator.openshift.io')
    return fake


class RouteUpTests(Base):
    def test_up_derives_the_production_url_and_prints_the_admitted_urls(self):
        fake, installer = registry_cluster(), Installer()
        fake.add(route('ai-sdlc-flow-console', 'ai-sdlc-runtime', 'console.apps.example.net', 'ai-sdlc-flow-console'),
                 resource='routes.route.openshift.io')
        fake.add(route('rest-heroes', 'ai-sdlc-production', 'rest-heroes-ai-sdlc-production.apps.example.net', 'rest-heroes',
                       part_of=True), resource='routes.route.openshift.io')
        fake.add(route('not-ours', 'ai-sdlc-production', 'x.apps.example.net', 'x'), resource='routes.route.openshift.io')
        code, out = self.main(['up', '--config', str(self.write(console=CONSOLE))], fake, installer)
        self.assertEqual(code, 0)
        local = installer.calls[-1]
        self.assertEqual(local[local.index('--production-url') + 1], 'https://rest-heroes-ai-sdlc-production.apps.example.net/')
        self.assertNotIn('--production-url', installer.calls[0], 'the plan validates the file as written')
        report = json.loads(out)
        self.assertEqual(report['console'], {'url': 'https://console.apps.example.net/'})
        self.assertEqual([r['name'] for r in report['production']['routes']], ['rest-heroes'])
        self.assertEqual(report['production']['consoleLink']['source'], 'route')

    def test_several_modules_without_link_module_link_nothing(self):
        fake, installer = registry_cluster(), Installer()
        for name in ('rest-villains', 'rest-heroes'):
            fake.add(route(name, 'ai-sdlc-production', name + '.apps.example.net', name, part_of=True),
                     resource='routes.route.openshift.io')
        code, out = self.main(['up', '--config', str(self.write())], fake, installer)
        self.assertEqual(code, 0)
        self.assertNotIn('--production-url', installer.calls[-1])
        link = json.loads(out)['production']['consoleLink']
        self.assertEqual(link['source'], 'none')
        self.assertIn('set production.linkModule', link['reason'])

    def test_routes_outside_the_role_shape_are_skipped_never_linked_or_fatal(self):
        fake, installer = registry_cluster(), Installer()
        routes = [
            # Labelled, but targets another Service: an editor steering the link.
            route('rest-heroes', 'ai-sdlc-production', 'evil.example.net', 'phishing', part_of=True),
            # Malformed: an admitted host that is not a DNS name.
            route('rest-fights', 'ai-sdlc-production', 'Bad_Host', 'rest-fights', part_of=True),
            # Not named like a module.
            route('Weird', 'ai-sdlc-production', 'w.apps.example.net', 'Weird', part_of=True),
            # Host outside <module>-<namespace>.<appsDomain>.
            route('rest-villains', 'ai-sdlc-production', 'villains.elsewhere.net', 'rest-villains', part_of=True),
        ]
        for item in routes:
            fake.add(item, resource='routes.route.openshift.io')
        fake.objects[('routes.route.openshift.io', 'ai-sdlc-production', 'broken')] = {
            'kind': 'Route', 'metadata': {'name': 'broken', 'namespace': 'ai-sdlc-production',
                                          'labels': {'app.kubernetes.io/part-of': 'ai-sdlc'}}, 'spec': 'not-an-object'}
        config = self.write(production={'exposure': 'route', 'appsDomain': 'apps.example.net'})
        code, out = self.main(['up', '--config', str(config)], fake, installer)
        self.assertEqual(code, 0)
        self.assertEqual([c[0] for c in installer.calls], ['plan', 'local'], 'the installer still runs')
        self.assertNotIn('--production-url', installer.calls[-1])
        production = json.loads(out)['production']
        self.assertEqual(production['routes'], [])
        self.assertEqual(sorted(s['name'] for s in production['skipped']),
                         ['Weird', 'broken', 'rest-fights', 'rest-heroes', 'rest-villains'])
        self.assertIn('rest-heroes', ' '.join(s['reason'] for s in production['skipped']))
        # The role's own shape on the configured domain is linked.
        fake.add(route('rest-villains', 'ai-sdlc-production', 'rest-villains-ai-sdlc-production.apps.example.net',
                       'rest-villains', part_of=True), resource='routes.route.openshift.io')
        installer = Installer()
        self.main(['up', '--config', str(config)], fake, installer)
        local = installer.calls[-1]
        self.assertEqual(local[local.index('--production-url') + 1],
                         'https://rest-villains-ai-sdlc-production.apps.example.net/')
        # status reads the same Routes without failing.
        self.record()
        code, out = self.main(['status', '--config', str(config)], fake, Installer())
        self.assertEqual(len(json.loads(out)['production']['skipped']), 4)
        # Without an apps domain, an unusable admitted host is skipped too.
        code, out = self.main(['status', '--config', str(self.write(production={'exposure': 'route'}))], fake, Installer())
        reasons = {s['name']: s['reason'] for s in json.loads(out)['production']['skipped']}
        self.assertIn('invalid host', reasons['rest-fights'])

    def test_link_module_explicit_url_and_no_route_yet(self):
        fake = registry_cluster()
        for name in ('rest-villains', 'rest-heroes'):
            fake.add(route(name, 'ai-sdlc-production', name + '.apps.example.net', name, part_of=True),
                     resource='routes.route.openshift.io')
        installer = Installer()
        self.main(['up', '--config', str(self.write(production={'exposure': 'route', 'linkModule': 'rest-villains'}))],
                  fake, installer)
        local = installer.calls[-1]
        self.assertEqual(local[local.index('--production-url') + 1], 'https://rest-villains.apps.example.net/')
        installer = Installer()
        self.main(['up', '--config', str(self.write(install={'productionUrl': 'https://shop.example/'}))], fake, installer)
        self.assertEqual(installer.calls[-1].count('--production-url'), 1)
        self.assertIn('https://shop.example/', installer.calls[-1])
        # First up, before the production role exposed anything: no link, and a hint.
        installer = Installer()
        code, out = self.main(['up', '--config', str(self.write())], registry_cluster(), installer)
        self.assertNotIn('--production-url', installer.calls[-1])
        self.assertIn('rerun up', json.loads(out)['production']['consoleLink']['reason'])
        # nodeport exposure never derives a link.
        installer = Installer()
        self.main(['up', '--config', str(self.write(production={'exposure': 'nodeport'}))], fake, installer)
        self.assertNotIn('--production-url', installer.calls[-1])

    def test_a_route_no_router_admitted_is_not_a_url(self):
        fake, installer = registry_cluster(), Installer()
        fake.add(route('ai-sdlc-flow-console', 'ai-sdlc-runtime', 'console.apps.example.net', 'ai-sdlc-flow-console',
                       admitted=False), resource='routes.route.openshift.io')
        # Admitted for an earlier host only: not the production address.
        fake.add(route('rest-villains', 'ai-sdlc-production', 'new.apps.example.net', 'rest-villains', part_of=True,
                       admitted_host='old.apps.example.net'), resource='routes.route.openshift.io')
        code, out = self.main(['up', '--config', str(self.write(console=CONSOLE))], fake, installer)
        report = json.loads(out)
        self.assertEqual(report['console']['routeNotAdmitted'], ['ai-sdlc-flow-console'])
        self.assertNotIn('--production-url', installer.calls[-1])
        self.assertEqual(report['production']['notAdmitted'], ['rest-villains'])


class ConsoleOAuthReachTests(Base):
    """#1315: with console.route, up resolves the OAuth host from inside the
    cluster and warns when console.route.oauthCIDRs misses an address."""

    def test_up_warns_when_the_in_cluster_address_is_outside_the_networks_and_changes_nothing(self):
        fake, installer = registry_cluster(), Installer()
        code, out = self.main(['up', '--config', str(self.write(console=CONSOLE))], fake, installer)
        self.assertEqual(code, 0)
        report = json.loads(out)
        oauth = report['consoleOAuth']
        self.assertEqual(oauth['warning'], up.route_dns.UNCOVERED)
        self.assertEqual(oauth['host'], 'oauth-openshift.apps.example.net')
        self.assertEqual(oauth['resolvedInCluster'], ['198.51.100.101'])
        self.assertIn('"198.51.100.101/32"', oauth['remedy'])
        self.assertIn(up.route_dns.warning_line(oauth), report['warnings'])
        self.assertIn('WARNING: ' + up.route_dns.UNCOVERED, self.stderr)
        # The installer still runs with exactly the configured networks.
        local = installer.calls[-1]
        self.assertEqual([local[i + 1] for i, a in enumerate(local) if a == '--console-route-oauth-cidr'],
                         ['203.0.113.10/32'])
        # One resolver pod, in the network probe namespace the bootstrap tier
        # prepared, as the administrator, before the installer; then deleted.
        pods = [m for m in fake.mutations if m[1] == 'Pod']
        self.assertEqual([m[0] for m in pods], ['create'])
        self.assertTrue(pods[0][2].startswith(up.route_dns.POD_PREFIX))
        self.assertIn(('delete', 'pods', pods[0][2]), fake.mutations)
        self.assertIsNone(fake.find('pods', pods[0][2], 'ai-sdlc-netcheck'))
        logs = [call for call in fake.calls if call[7:8] == ['logs']]
        self.assertEqual([call[8:11] for call in logs], [['-n', 'ai-sdlc-netcheck', pods[0][2]]])
        # As the administrator (the configured kubeconfig), not the installer session.
        self.assertEqual(logs[0][2], fake.calls[0][2])
        self.assertLess(fake.calls.index(logs[0]), fake.calls.index(next(c for c in fake.calls if 'ai-sdlc-installer-' in c[2]
                                                                         or up.installer_identity.SESSION_PREFIX in c[2])))

    def test_a_covering_network_passes_and_no_route_means_no_check(self):
        fake = registry_cluster()
        console = {'route': dict(CONSOLE['route'], oauthCIDRs=['203.0.113.10/32', '198.51.100.0/24'])}
        code, out = self.main(['up', '--config', str(self.write(console=console))], fake, Installer())
        report = json.loads(out)
        self.assertEqual(code, 0)
        self.assertNotIn('warning', report['consoleOAuth'])
        self.assertTrue(report['consoleOAuth']['checked'])
        self.assertFalse(any(up.route_dns.UNCOVERED in w for w in report.get('warnings', [])))
        fake = registry_cluster()
        code, out = self.main(['up', '--config', str(self.write())], fake, Installer())
        self.assertNotIn('consoleOAuth', json.loads(out))
        self.assertFalse(any(m[1] == 'Pod' for m in fake.mutations))
        self.assertFalse(any(c[7:9] == ['get', '--raw'] for c in fake.calls))

    def test_a_failed_check_is_a_warning_never_a_failed_up(self):
        fake, installer = registry_cluster(), Installer()
        fake.oauth_discovery = {'issuer': 'https://oauth-openshift.apps.example.net'}
        code, out = self.main(['up', '--config', str(self.write(console=CONSOLE))], fake, installer)
        self.assertEqual(code, 0)
        self.assertEqual([c[0] for c in installer.calls], ['plan', 'local'])
        report = json.loads(out)
        self.assertEqual(report['consoleOAuth']['warning'], up.route_dns.UNCHECKED)
        self.assertIn('getent ahostsv4', report['consoleOAuth']['remedy'])

    def test_plan_names_the_check(self):
        out = io.StringIO()
        with redirect_stdout(out):
            up.main(['up', '--config', str(self.write(console=CONSOLE)), '--plan'], runner=None, installer=None)
        steps = {step['step']: step for step in json.loads(out.getvalue())['steps']}
        self.assertIn('ai-sdlc-netcheck', steps['console-oauth-reach']['check'])
        self.assertEqual(steps['console-oauth-reach']['identity'], 'admin')
        out = io.StringIO()
        with redirect_stdout(out):
            up.main(['up', '--config', str(self.write()), '--plan'], runner=None, installer=None)
        self.assertNotIn('console-oauth-reach', [step['step'] for step in json.loads(out.getvalue())['steps']])


class LowItemTests(Base):
    def test_down_never_lists_kept_operators_as_deleted(self):
        self.record()
        fake = installed_cluster()
        fake.add({'kind': 'Subscription', 'metadata': {'name': 'other-operator', 'namespace': up.OSC_NAMESPACE},
                  'spec': {'name': 'other-operator'}})
        code, out = self.main(['down', '--config', str(self.write()), '--yes', '--remove-operators'], fake)
        result = json.loads(out[out.rindex('{\n  "deleted"'):])
        deleted = {(i['resource'], i['name']) for i in result['deleted']['operators']}
        self.assertNotIn((up.OPERATOR_GROUP, 'sandboxed-containers-operator'), deleted)
        self.assertNotIn(('namespaces', up.OSC_NAMESPACE), deleted)
        self.assertTrue(all('kept' not in i for i in result['deleted']['operators']))
        self.assertEqual(len(result['keptInUse']), 2)

    def test_a_non_owned_sandbox_subscription_keeps_the_namespace_and_group(self):
        self.record()
        fake = installed_cluster()
        fake.add({'kind': 'Subscription', 'metadata': {'name': 'osc-by-someone', 'namespace': up.OSC_NAMESPACE},
                  'spec': {'name': up.OSC_PACKAGE}})
        code, out = self.main(['down', '--config', str(self.write()), '--yes', '--remove-operators'], fake)
        self.assertEqual(code, 0)
        self.assertIsNotNone(fake.find('namespaces', up.OSC_NAMESPACE))
        self.assertIsNotNone(fake.find(up.OPERATOR_GROUP, 'sandboxed-containers-operator', up.OSC_NAMESPACE))
        # Another Subscription of the package still uses the operator: its CSV stays.
        self.assertIsNotNone(fake.find(up.CSV, up.OSC_PACKAGE + '.v1', up.OSC_NAMESPACE))
        self.assertIsNotNone(fake.find(up.SUBSCRIPTION, 'osc-by-someone', up.OSC_NAMESPACE))

    def test_forget_state_accepts_a_pending_only_state(self):
        state = install.state_dir('ai-sdlc-beta')
        state.mkdir(parents=True)
        (state / up.PENDING).write_text('[]\n')
        code, out = self.main(['down', '--config', str(self.write()), '--forget-state', '--yes'])
        self.assertEqual(code, 0)
        self.assertFalse(state.exists())
        # Anything beside it is not ours to remove.
        state.mkdir(parents=True)
        (state / up.PENDING).write_text('[]\n')
        (state / 'other.json').write_text('{}')
        with self.assertRaisesRegex(ValueError, 'not an OpenShift installation'):
            self.main(['down', '--config', str(self.write()), '--forget-state', '--yes'])
        self.assertTrue((state / 'other.json').exists())


# The documented demo's installer options (#1164), as the kind evaluation's
# Ansible variables set them; --workers has no OpenShift field.
DEMO = {'repositoryManager': {'mode': 'nexus', 'acceptTerms': True}, 'dependencyProxy': 'maven',
        'dependencyOverlay': True, 'dependencyCacheAuto': True, 'generationSeconds': 1800, 'generationSteps': 64,
        'generationAnswerTokens': 8192, 'externalReviewRepair': {'actors': ['coderabbitai']},
        'generationToolCalls': 4, 'generationToolSeconds': 240, 'reviewVerdictReask': True,
        'reviewRepair': True, 'verificationRepair': True, 'verificationDependencyMaintenance': True}
DEMO_FLAGS = ['--repository-manager', 'nexus', '--repository-manager-accept-terms', '--dependency-proxy', 'maven',
              '--external-review-repair', '--external-review-actor', 'coderabbitai']
DEMO_SWITCHES = ('--dependency-overlay', '--dependency-cache-auto', '--review-repair', '--review-verdict-reask', '--verification-repair',
                 '--verification-dependency-maintenance')
NEW_FLAGS = ('--repository-manager', '--repository-manager-accept-terms', '--repository-manager-egress-cidr',
             '--dependency-proxy', '--dependency-overlay', '--dependency-cache-auto', '--external-review-repair',
             '--external-review-actor', '--external-review-resolve-not-applicable', '--generation-tool-calls',
             '--generation-tool-seconds', '--verification-dependency-maintenance')


class DemoOptionsTests(Base):
    """install.repositoryManager, dependencyProxy, dependencyOverlay,
    dependencyCacheAuto, generationTool*, externalReviewRepair and
    verificationDependencyMaintenance (#1164)."""

    def demo(self, **changes):
        config = json.loads(EXAMPLE.read_text())
        config['install'].update(DEMO, **changes)
        return config

    def test_schema_and_loader_agree_on_the_nested_fields(self):
        install_schema = json.loads(up.SCHEMA.read_text())['properties']['install']['properties']
        manager = install_schema['repositoryManager']
        self.assertEqual(set(manager['properties']), {'mode', 'acceptTerms', 'url', 'credentialFile', 'egressCIDRs'})
        self.assertEqual(set(manager['required']), {'mode'})
        self.assertEqual(tuple(manager['properties']['mode']['enum']), up.REPOSITORY_MANAGER_MODES)
        self.assertEqual(manager['properties']['egressCIDRs']['maxItems'], up.MAX_REPOSITORY_MANAGER_CIDRS)
        self.assertEqual(tuple(install_schema['dependencyProxy']['enum']), up.DEPENDENCY_PROXY)
        review = install_schema['externalReviewRepair']
        self.assertEqual(set(review['properties']), {'actors', 'resolveNotApplicable'})
        self.assertEqual(review['properties']['actors']['maxItems'], up.MAX_EXTERNAL_REVIEW_ACTORS)
        # The installer's own actor grammar.
        self.assertEqual(review['properties']['actors']['items']['pattern'],
                         '^' + install.EXTERNAL_REVIEW_LOGIN.pattern + '$')
        for key, (low, high) in up.INTEGER_BOUNDS.items():
            self.assertEqual((install_schema[key]['minimum'], install_schema[key]['maximum']), (low, high), key)
        # Each value the schema allows is one the installer parses.
        for value in up.DEPENDENCY_PROXY:
            up.dependency_proxy_install.parse(value)

    def test_the_demo_passes_both_and_derives_its_flags(self):
        import jsonschema
        schema = json.loads(up.SCHEMA.read_text())
        config = self.demo()
        jsonschema.validate(config, schema)
        up.validate(config)
        config = up.load(self.write(install=DEMO))
        for command in ('local', 'plan'):
            argv = up.installer_args(config, command)
            with self.subTest(command):
                tail = argv[argv.index('--repository-manager'):argv.index('--repository-manager') + len(DEMO_FLAGS)]
                self.assertEqual(tail, DEMO_FLAGS)
                for flag in DEMO_SWITCHES:
                    self.assertIn(flag, argv)
                for flag, value in (('--generation-seconds', '1800'), ('--generation-steps', '64'),
                                    ('--generation-answer-tokens', '8192'), ('--generation-tool-calls', '4'),
                                    ('--generation-tool-seconds', '240')):
                    self.assertEqual(argv[argv.index(flag) + 1], value)
                self.assertNotIn('--workers', argv)
        egress = up.load(self.write(install=dict(DEMO, repositoryManager={'mode': 'nexus', 'acceptTerms': True,
                                                                           'egressCIDRs': ['151.101.0.0/16', '199.232.0.0/16']},
                                                 externalReviewRepair={'actors': ['coderabbitai', 'reviewbot[bot]'],
                                                                       'resolveNotApplicable': True},
                                                 dependencyProxy='maven,npm')))
        argv = up.installer_args(egress)
        self.assertEqual([argv[i + 1] for i, a in enumerate(argv) if a == '--repository-manager-egress-cidr'],
                         ['151.101.0.0/16', '199.232.0.0/16'])
        self.assertEqual([argv[i + 1] for i, a in enumerate(argv) if a == '--external-review-actor'],
                         ['coderabbitai', 'reviewbot[bot]'])
        self.assertIn('--external-review-resolve-not-applicable', argv)
        self.assertEqual(argv[argv.index('--dependency-proxy') + 1], 'maven,npm')

    def test_absent_fields_leave_the_derived_flags_unchanged(self):
        argv = up.installer_args(up.load(self.write()))
        for flag in NEW_FLAGS:
            self.assertNotIn(flag, argv)
        # False booleans derive nothing either.
        argv = up.installer_args(up.load(self.write(install={'dependencyOverlay': False, 'dependencyCacheAuto': False,
                                                              'verificationDependencyMaintenance': False})))
        for flag in NEW_FLAGS:
            self.assertNotIn(flag, argv)

    def test_the_dependency_cache_is_warmed_by_default_with_auto(self):
        # #1184: with dependencyCacheAuto, up passes the warm flags unless
        # dependencyCacheWarm.enabled is false.
        flags = lambda argv: argv[argv.index('--dependency-cache-warm-seconds'):] if '--dependency-cache-warm-seconds' in argv else []
        for command in ('local', 'plan'):
            argv = up.installer_args(up.load(self.write(install=DEMO)), command)
            self.assertEqual(flags(argv)[:2], ['--dependency-cache-warm-seconds', '1800'])
            self.assertNotIn('--dependency-cache-warm-required', argv)
        argv = up.installer_args(up.load(self.write(install=dict(DEMO, dependencyCacheWarm={'seconds': 3600, 'required': True}))))
        self.assertEqual(argv[argv.index('--dependency-cache-warm-seconds') + 1], '3600')
        # #1192: the Tekton CI cache fill's own wait, 3600 s by default.
        self.assertEqual(argv[argv.index('--dependency-cache-warm-ci-seconds') + 1], '3600')
        self.assertIn('--dependency-cache-warm-required', argv)
        argv = up.installer_args(up.load(self.write(install=dict(DEMO, dependencyCacheWarm={'ciSeconds': 0}))))
        self.assertEqual(argv[argv.index('--dependency-cache-warm-ci-seconds') + 1], '0')
        for install_fields in (dict(DEMO, dependencyCacheWarm={'enabled': False}), dict(DEMO, dependencyCacheAuto=False)):
            argv = up.installer_args(up.load(self.write(install=install_fields)))
            self.assertNotIn('--dependency-cache-warm-seconds', argv)
        step = up.plan_up(up.load(self.write(install=DEMO)))['steps'][-1]
        self.assertEqual(step['step'], 'installer')
        self.assertEqual((step['dependencyCacheWarm']['seconds'], step['dependencyCacheWarm']['required']), (1800, False))
        self.assertIn('continues in background', step['dependencyCacheWarm']['note'])
        self.assertNotIn('dependencyCacheWarm', up.plan_up(up.load(self.write()))['steps'][-1])

    def test_invalid_dependency_cache_warm_is_refused_by_both(self):
        import jsonschema
        schema = json.loads(up.SCHEMA.read_text())
        for name, warm in {'short': {'seconds': 59}, 'long': {'seconds': 3601}, 'string': {'seconds': '600'},
                           'unknown': {'wait': 600}, 'enabled string': {'enabled': 'yes'},
                           'required string': {'required': 'yes'}, 'ci negative': {'ciSeconds': -1},
                           'ci long': {'ciSeconds': 3601}, 'ci string': {'ciSeconds': '60'}}.items():
            with self.subTest(name):
                config = self.demo(dependencyCacheWarm=warm)
                with self.assertRaises(jsonschema.ValidationError):
                    jsonschema.validate(config, schema)
                with self.assertRaises(ValueError):
                    up.validate(config)
        with self.assertRaisesRegex(ValueError, 'dependencyCacheWarm requires install.dependencyCacheAuto'):
            up.validate(self.demo(dependencyCacheAuto=False, dependencyCacheWarm={'seconds': 600}))
        with self.assertRaisesRegex(ValueError, 'apply only when it is enabled'):
            up.validate(self.demo(dependencyCacheWarm={'enabled': False, 'seconds': 600}))
        self.assertEqual(set(json.loads(up.SCHEMA.read_text())['properties']['install']['properties']['dependencyCacheWarm']
                             ['properties']), {'enabled', 'seconds', 'required', 'ciSeconds'})

    def test_invalid_values_are_refused_by_both(self):
        import jsonschema
        schema = json.loads(up.SCHEMA.read_text())
        nexus = DEMO['repositoryManager']
        cases = {
            'terms not accepted': {'repositoryManager': dict(nexus, acceptTerms=False)},
            'terms missing': {'repositoryManager': {'mode': 'nexus'}},
            'manager mode': {'repositoryManager': dict(nexus, mode='artifactory')},
            'manager unknown field': {'repositoryManager': dict(nexus, url='https://nexus.example.com/repository/m/')},
            'manager null': {'repositoryManager': None},
            'egress not a network': {'repositoryManager': dict(nexus, egressCIDRs=['151.101.0.0'])},
            'egress empty': {'repositoryManager': dict(nexus, egressCIDRs=[])},
            'egress repeated': {'repositoryManager': dict(nexus, egressCIDRs=['151.101.0.0/16', '151.101.0.0/16'])},
            'proxy ecosystem': {'dependencyProxy': 'gradle'},
            'proxy list': {'dependencyProxy': ['maven']},
            'overlay string': {'dependencyOverlay': 'yes'},
            'tool calls high': {'generationToolCalls': 9},
            'tool calls zero': {'generationToolCalls': 0},
            'tool seconds low': {'generationToolSeconds': 60},
            'tool seconds high': {'generationToolSeconds': 901},
            'no actors': {'externalReviewRepair': {'actors': []}},
            'actors missing': {'externalReviewRepair': {}},
            'bad actor': {'externalReviewRepair': {'actors': ['coder rabbit']}},
            'repeated actor': {'externalReviewRepair': {'actors': ['coderabbitai', 'coderabbitai']}},
            'nine actors': {'externalReviewRepair': {'actors': ['bot%d' % i for i in range(9)]}},
            'review unknown field': {'externalReviewRepair': {'actors': ['coderabbitai'], 'maxRounds': 2}},
            'resolve string': {'externalReviewRepair': {'actors': ['coderabbitai'], 'resolveNotApplicable': 'yes'}},
        }
        for name, changes in cases.items():
            config = self.demo(**changes)
            with self.subTest(name):
                with self.assertRaises(jsonschema.ValidationError):
                    jsonschema.validate(config, schema)
                with self.assertRaises(ValueError):
                    up.validate(config)

    def test_cross_field_rules_are_refused_before_any_change(self):
        nexus = DEMO['repositoryManager']
        # Without independent review: no publication chain and no review-dependent option.
        NO_REVIEW = {'independentReview': False, 'publication': False, 'merge': False, 'delivery': False,
                     'deliveryRegistry': None, 'externalReviewRepair': None, 'reviewRepair': False,
                     'reviewVerdictReask': False, 'verificationRepair': False, 'verificationDependencyMaintenance': False,
                     'admissionFeedback': False}
        cases = [
            ({'repositoryManager': dict(nexus, egressCIDRs=['10.0.0.0/8'])}, 'public IPv4 networks'),
            ({'repositoryManager': None}, 'dependencyOverlay requires'),
            ({'dependencyOverlay': False, 'repositoryManager': None}, 'dependencyCacheAuto requires'),
            ({'tektonCI': False, 'configureOpenShiftPipelines': None, 'delivery': False, 'deliveryRegistry': None},
             'requires install.profile verification'),
            ({'projectManifest': None, 'delivery': False, 'deliveryRegistry': None}, 'requires install.profile verification'),
            ({'merge': False, 'delivery': False, 'deliveryRegistry': None}, 'externalReviewRepair requires'),
            ({**NO_REVIEW, 'verificationDependencyMaintenance': True}, 'verificationDependencyMaintenance requires'),
            ({**NO_REVIEW, 'reviewRepair': True}, 'reviewRepair requires install.independentReview'),
            ({**NO_REVIEW, 'reviewVerdictReask': True}, 'reviewVerdictReask requires install.independentReview'),
            ({'generationToolCalls': None}, 'generationToolSeconds requires install.generationToolCalls'),
            ({'reviewRepair': False}, 'verificationRepair requires install.profile verification and install.reviewRepair'),
            ({'dependencyOverlay': False, 'dependencyCacheAuto': False, 'tektonCI': False,
              'configureOpenShiftPipelines': None, 'delivery': False, 'deliveryRegistry': None},
             'generationToolCalls requires install.tektonCI'),
        ]
        for changes, message in cases:
            with self.subTest(message):
                config = self.demo()
                for key, value in changes.items():
                    if value is None:
                        config['install'].pop(key, None)
                    else:
                        config['install'][key] = value
                with self.assertRaisesRegex(ValueError, message):
                    up.validate(config)
        config = self.demo()
        config['install']['profile'] = 'candidate'
        with self.assertRaisesRegex(ValueError, 'requires install.profile verification'):
            up.validate(config)

    def test_up_plan_and_up_pass_the_demo_flags_to_the_installer(self):
        out = io.StringIO()
        with redirect_stdout(out):
            self.assertEqual(up.main(['up', '--config', str(self.write(install=DEMO)), '--plan'], runner=None, installer=None), 0)
        step = json.loads(out.getvalue())['steps'][-1]
        for key in ('validateFirst', 'run'):
            for flag in DEMO_FLAGS + list(DEMO_SWITCHES):
                self.assertIn(flag, step[key])
        self.assertIn('Sonatype Nexus Repository Community Edition EULA', step['notice'])
        out = io.StringIO()
        with redirect_stdout(out):
            up.main(['up', '--config', str(self.write()), '--plan'], runner=None, installer=None)
        self.assertNotIn('notice', json.loads(out.getvalue())['steps'][-1])
        fake, installer = registry_cluster(), Installer()
        code, _ = self.main(['up', '--config', str(self.write(install=DEMO))], fake, installer)
        self.assertEqual(code, 0)
        self.assertEqual([c[0] for c in installer.calls], ['plan', 'local'])
        for call in installer.calls:
            for flag in DEMO_FLAGS + list(DEMO_SWITCHES):
                self.assertIn(flag, call)

    def test_the_real_installer_plan_accepts_the_demo_flags(self):
        """Offline ./install.sh plan --platform openshift with the argv the
        demo block derives: the installer's own validation of every option
        (the manifest's overlay path, modules and tools included), and the
        chart render when the pinned helm is available."""
        import shutil
        helm = os.environ.get('AI_SDLC_TEST_HELM', 'helm')
        manifest = json.loads((install.ROOT / 'runtime/k8s/internal/execution/testdata/generator-tools-project.json').read_text())
        manifest['verification']['dependencies']['overlayPath'] = '/overlay'
        (self.dir / 'demo-manifest.json').write_text(json.dumps(manifest))
        # generationSteps 64 needs a model upstream (the bundled adapter keeps a 16-call ledger).
        (self.dir / 'demo-upstream.json').write_text(json.dumps(
            {'adapter': 'openai', 'url': 'http://10.89.0.1:18090/v1/chat/completions', 'model': 'local-model',
             'cidr': '10.89.0.1/32', 'port': 18090, 'seconds': 300, 'directAnswers': True, 'callSeconds': 600,
             'reviewCallSeconds': 170, 'credentialSecret': ''}))
        demo = {'apiVersion': up.API_VERSION, 'kind': up.KIND, 'cluster': 'ai-sdlc-beta', 'kubeconfig': 'kubeconfig',
                'context': 'admin', 'operators': {'sandbox': {'mode': 'existing'}},
                'install': dict(DEMO, repository=manifest['repository'], profile='verification',
                                images=str(install.LOCAL / 'images.lock.json'), tektonCI=True,
                                projectManifest='demo-manifest.json', modelUpstream='demo-upstream.json',
                                independentReview=True, publication=True,
                                merge=True, githubAuth='gh-cli')}
        path = self.dir / 'demo.json'
        path.write_text(json.dumps(demo))
        config = up.load(path)
        rendered = []

        def run(command, **kwargs):
            if shutil.which(helm) and 'template' in command:
                result = subprocess.run([str(c) for c in command], check=True, capture_output=True, text=True)
                rendered.append(result.stdout)
            return completed()

        out = io.StringIO()
        with patch.object(install, 'tools', return_value={'helm': helm}), patch.object(install, 'run', side_effect=run), \
                redirect_stdout(out), redirect_stderr(io.StringIO()):
            self.assertEqual(install.main(up.installer_args(config, 'plan')), 0)
        plan = json.loads(out.getvalue())
        self.assertEqual(plan['platform'], 'openshift')
        self.assertEqual(plan['repositoryManager']['mode'], 'nexus')
        self.assertIn('dependencyOverlay', plan)
        self.assertIn('dependencyCacheAuto', plan)
        # The installer validates and plans up's default warm fill (#1184).
        self.assertEqual((plan['dependencyCacheWarm']['seconds'], plan['dependencyCacheWarm']['required']), (1800, False))
        self.assertEqual(plan['externalReviewRepair'], {'enabled': True, 'actors': ['coderabbitai'],
                                                         'resolveNotApplicable': False})
        self.assertEqual((plan['generatorTools']['calls'], plan['generatorTools']['seconds']), (4, 240))
        self.assertTrue(plan['verificationRepairEnabled'])
        self.assertTrue(plan['verificationDependencyMaintenanceEnabled'])
        if shutil.which(helm):
            self.assertTrue(rendered, 'the pinned helm rendered the chart')
            self.assertIn('ai-sdlc-dependencies', rendered[0])


class OptionRegistryGapTests(Base):
    """Epic #1597 step 2: the installer options openshift-beta could not
    express (F2) and now derives from the option registry: an external
    repository manager, Tekton CI pod quotas and caches, dependency overlay
    and cache sizes and waits, the delivery approval timeout, the delivery and
    console image pins and the Pipelines operator user."""

    EXTERNAL = {'mode': 'external', 'url': 'https://nexus.example.com/repository/maven-public/',
                'credentialFile': 'nexus.txt', 'egressCIDRs': ['10.20.0.0/24']}

    def config(self, **install_fields):
        return up.load(self.write(install=install_fields))

    def test_an_external_repository_manager_derives_the_url_and_a_local_only_credential(self):
        (self.dir / 'nexus.txt').write_text('placeholder\n')
        config = self.config(repositoryManager=dict(self.EXTERNAL), dependencyCacheAuto=True)
        self.assertEqual(config['install']['repositoryManager']['credentialFile'], str((self.dir / 'nexus.txt').resolve()))
        local, plan = up.installer_args(config, 'local'), up.installer_args(config, 'plan')
        for argv in (local, plan):
            self.assertEqual(argv[argv.index('--repository-manager-url') + 1], self.EXTERNAL['url'])
            self.assertEqual(argv[argv.index('--repository-manager-egress-cidr') + 1], '10.20.0.0/24')
            self.assertNotIn('--repository-manager', argv)
            self.assertNotIn('--repository-manager-accept-terms', argv)
        # A credential, like the model's: local reads it, the offline plan never does.
        self.assertEqual(local[local.index('--repository-manager-credential-file') + 1],
                         config['install']['repositoryManager']['credentialFile'])
        self.assertNotIn('--repository-manager-credential-file', plan)
        self.assertTrue(up.local_files(config)['repositoryManager.credentialFile']['exists'])
        # The Nexus EULA notice belongs to mode nexus only.
        self.assertNotIn('notice', up.plan_up(config)['steps'][-1])

    def test_the_repository_manager_modes_take_only_their_own_fields(self):
        import jsonschema
        schema = json.loads(up.SCHEMA.read_text())
        nexus = {'mode': 'nexus', 'acceptTerms': True}
        cases = {
            'nexus with a url': dict(nexus, url=self.EXTERNAL['url']),
            'nexus with a credential': dict(nexus, credentialFile='nexus.txt'),
            'nexus without the terms': {'mode': 'nexus'},
            'external with the terms': dict(self.EXTERNAL, acceptTerms=True),
            'external without a url': {'mode': 'external'},
            'a credential without egress': {key: value for key, value in self.EXTERNAL.items() if key != 'egressCIDRs'},
            'an unknown mode': {'mode': 'artifactory', 'url': self.EXTERNAL['url']},
        }
        for name, manager in cases.items():
            config = json.loads(EXAMPLE.read_text())
            config['install']['repositoryManager'] = manager
            with self.subTest(name):
                with self.assertRaises(jsonschema.ValidationError):
                    jsonschema.validate(config, schema)
                with self.assertRaises(ValueError):
                    up.validate(config)
        for url in ('http://nexus.example.com/maven/', 'https://user:pass@nexus.example.com/maven/',
                    'https://nexus.example.com/maven'):
            with self.subTest(url=url), self.assertRaisesRegex(ValueError, 'repositoryManager.url'):
                self.config(repositoryManager=dict(self.EXTERNAL, url=url))
        # An external manager may be on a private network; the in-cluster
        # manager's upstream never is.
        self.config(repositoryManager=dict(self.EXTERNAL))
        with self.assertRaisesRegex(ValueError, 'public IPv4'):
            self.config(repositoryManager=dict(nexus, egressCIDRs=['10.20.0.0/24']))
        with self.assertRaisesRegex(ValueError, 'never loopback'):
            self.config(repositoryManager=dict(self.EXTERNAL, egressCIDRs=['127.0.0.0/8']))

    def test_the_installer_rules_for_an_external_manager_are_checked_before_anything_runs(self):
        with self.assertRaisesRegex(ValueError, 'dependencyOverlay reads the repository manager anonymously'):
            self.config(repositoryManager=dict(self.EXTERNAL), dependencyOverlay=True)
        unpinned = {'mode': 'external', 'url': self.EXTERNAL['url']}
        with self.assertRaisesRegex(ValueError, 'egress is pinned'):
            self.config(repositoryManager=unpinned, dependencyCacheAuto=True)
        # Without a credential the overlay reads it anonymously, as the installer allows.
        argv = up.installer_args(self.config(repositoryManager=unpinned, dependencyOverlay=True))
        self.assertIn('--dependency-overlay', argv)

    GENERIC = {'deliveryApprovalTimeoutHours': ('--delivery-approval-timeout-hours', 48),
               'tektonCICandidatePods': ('--tekton-ci-candidate-pods', 2),
               'tektonCIFetchPods': ('--tekton-ci-fetch-pods', 3),
               'dependencyOverlaySize': ('--dependency-overlay-size', '4Gi'),
               'dependencyOverlayWait': ('--dependency-overlay-wait', 1500),
               'dependencyCacheAutoSize': ('--dependency-cache-auto-size', '16Gi'),
               'dependencyCacheAutoWait': ('--dependency-cache-auto-wait', 1800),
               'tektonCIPipelinesOperatorUser': ('--tekton-ci-pipelines-operator-user',
                                                 'system:serviceaccount:pipelines:pipelines-operator')}

    def test_the_sizes_waits_quotas_and_timeout_derive_their_flags(self):
        fields = {key: value for key, (_, value) in self.GENERIC.items()}
        config = self.config(**DEMO, **fields, deliveryApproval=True,
                             tektonCIRepositories=['owner/repo', 'owner/other'])
        for command in ('local', 'plan'):
            argv = up.installer_args(config, command)
            with self.subTest(command):
                for key, (flag, value) in self.GENERIC.items():
                    self.assertEqual(argv[argv.index(flag) + 1], str(value), key)
                self.assertEqual([argv[i + 1] for i, a in enumerate(argv) if a == '--tekton-ci-repository'],
                                 ['owner/repo', 'owner/other'])
        # Absent, they derive nothing: the installer keeps its defaults.
        argv = up.installer_args(self.config(**DEMO))
        for flag, _ in self.GENERIC.values():
            self.assertNotIn(flag, argv)
        self.assertNotIn('--tekton-ci-repository', argv)

    def test_each_refinement_requires_its_feature_and_bounds(self):
        requires = {'deliveryApprovalTimeoutHours': ('deliveryApproval', 24),
                    'deliveryImages': ('delivery', 'delivery-images.json'),
                    'consoleImages': ('flowConsole', 'console-images.json'),
                    'dependencyOverlaySize': ('dependencyOverlay', '2Gi'),
                    'dependencyOverlayWait': ('dependencyOverlay', 1200),
                    'dependencyCacheAutoSize': ('dependencyCacheAuto', '8Gi'),
                    'dependencyCacheAutoWait': ('dependencyCacheAuto', 1200),
                    'tektonCICandidatePods': ('tektonCI', 1), 'tektonCIFetchPods': ('tektonCI', 1),
                    'tektonCIRepositories': ('tektonCI', ['owner/repo']),
                    'tektonCIPipelinesOperatorUser': ('tektonCI', self.GENERIC['tektonCIPipelinesOperatorUser'][1]),
                    'repairBudget': ('verificationRepair', 'per-kind')}
        self.assertEqual(set(requires), set(up.REFINES))
        for key, (feature, value) in requires.items():
            with self.subTest(key), self.assertRaisesRegex(ValueError, 'install.' + key + ' requires install.' + feature):
                self.config(**{feature: False, key: value})
        invalid = {'deliveryApprovalTimeoutHours': 169, 'tektonCICandidatePods': 33, 'tektonCIFetchPods': 0,
                   'dependencyOverlayWait': 59, 'dependencyCacheAutoWait': 3601, 'dependencyOverlaySize': '2G',
                   'dependencyCacheAutoSize': '1000Gi', 'tektonCIPipelinesOperatorUser': 'pipelines-operator',
                   'tektonCIRepositories': ['not a repository'], 'repairBudget': 'per-kinds'}
        for key, value in invalid.items():
            with self.subTest(key=key, value=value), self.assertRaisesRegex(ValueError, 'install.' + key):
                self.config(**DEMO, deliveryApproval=True, **{key: value})
        # The installer's own grammars: CI cache repositories are lowercase
        # (tekton_ci_install.REPOSITORY), the operator user may be as long as
        # its grammar allows.
        invalid = {'tektonCIRepositories': ['OWNER/REPO'],
                   'tektonCIPipelinesOperatorUser': 'system:serviceaccount:' + 'n' * 63 + ':' + 's' * 254}
        self.config(**DEMO, tektonCIPipelinesOperatorUser='system:serviceaccount:' + 'n' * 63 + ':' + 's' * 253)
        for key, value in invalid.items():
            with self.subTest(key=key, value=value), self.assertRaisesRegex(ValueError, 'install.' + key):
                self.config(**DEMO, deliveryApproval=True, **{key: value})

    def test_generator_tools_need_the_repository_among_the_ci_caches(self):
        with self.assertRaisesRegex(ValueError, 'include install.repository in install.tektonCIRepositories'):
            self.config(**DEMO, tektonCIRepositories=['owner/other'])
        self.config(**DEMO, tektonCIRepositories=['owner/repo', 'owner/other'])

    def test_the_real_installer_plan_accepts_the_new_flags(self):
        """Offline ./install.sh plan --platform openshift with an external
        manager, the sizes, waits, quotas, CI caches and operator user: the
        installer's own validation of each derived option."""
        manifest = json.loads((install.ROOT / 'runtime/k8s/internal/execution/testdata/generator-tools-project.json').read_text())
        manifest['verification']['dependencies']['overlayPath'] = '/overlay'
        (self.dir / 'demo-manifest.json').write_text(json.dumps(manifest))
        (self.dir / 'demo-upstream.json').write_text(json.dumps(
            {'adapter': 'openai', 'url': 'http://10.89.0.1:18090/v1/chat/completions', 'model': 'local-model',
             'cidr': '10.89.0.1/32', 'port': 18090, 'seconds': 300, 'directAnswers': True, 'callSeconds': 600,
             'reviewCallSeconds': 170, 'credentialSecret': ''}))
        fields = {key: value for key, (_, value) in self.GENERIC.items() if key != 'deliveryApprovalTimeoutHours'}
        demo = {'apiVersion': up.API_VERSION, 'kind': up.KIND, 'cluster': 'ai-sdlc-beta', 'kubeconfig': 'kubeconfig',
                'context': 'admin', 'operators': {'sandbox': {'mode': 'existing'}},
                'install': dict(DEMO, **fields, repository=manifest['repository'], profile='verification',
                                images=str(install.LOCAL / 'images.lock.json'), tektonCI=True,
                                projectManifest='demo-manifest.json', modelUpstream='demo-upstream.json',
                                independentReview=True, publication=True, merge=True, githubAuth='gh-cli',
                                tektonCIRepositories=[manifest['repository'], 'owner/other'],
                                repositoryManager={'mode': 'external', 'url': self.EXTERNAL['url'],
                                                   'egressCIDRs': ['10.20.0.0/24']})}
        path = self.dir / 'demo.json'
        path.write_text(json.dumps(demo))
        out = io.StringIO()
        with patch.object(install, 'tools', return_value={'helm': 'helm'}), \
                patch.object(install, 'run', return_value=completed()), \
                redirect_stdout(out), redirect_stderr(io.StringIO()):
            self.assertEqual(install.main(up.installer_args(up.load(path), 'plan')), 0)
        plan = json.loads(out.getvalue())
        self.assertEqual(plan['repositoryManager']['mode'], 'external')
        self.assertEqual(plan['repositoryManager']['url'], self.EXTERNAL['url'])
        for key, size, wait in (('dependencyOverlay', '4Gi', 1500), ('dependencyCacheAuto', '16Gi', 1800)):
            self.assertEqual((plan[key]['storageSize'], plan[key]['waitSeconds']), (size, wait), key)
        self.assertEqual(plan['tektonCI']['pipelinesOperatorUser'], self.GENERIC['tektonCIPipelinesOperatorUser'][1])
        self.assertEqual(plan['tektonCI']['podQuotas'], {'candidate': 2, 'fetch': 3})

    def test_the_image_pins_are_paths_relative_to_the_configuration(self):
        config = self.config(deliveryImages='pins/delivery-images.json', consoleImages='pins/console-images.json')
        for key, flag in (('deliveryImages', '--delivery-images'), ('consoleImages', '--console-images')):
            self.assertEqual(config['install'][key], str((self.dir / 'pins' / (flag[2:] + '.json')).resolve()))
            argv = up.installer_args(config, 'plan')
            self.assertEqual(argv[argv.index(flag) + 1], config['install'][key])
            self.assertFalse(up.local_files(config)[key]['exists'])


class DispatchTests(unittest.TestCase):
    def test_install_sh_openshift_dispatches_before_any_installer_step(self):
        with patch.object(up, 'main', return_value=0) as main, patch.object(install, 'tools') as tools, \
                patch.object(install, 'run') as run:
            self.assertEqual(install.main(['openshift', 'status', '--config', 'ocp.json']), 0)
        main.assert_called_once_with(['status', '--config', 'ocp.json'])
        tools.assert_not_called()
        run.assert_not_called()



class AdminGroupTests(Base):
    """#1170: the Group the Tekton CI admission policies exempt as
    administrator, for an identity-provider cluster-admin."""

    NO_TEKTON = ('tektonCI', 'configureOpenShiftPipelines', 'delivery', 'deliveryRegistry')

    def write_without_tekton(self, **changes):
        path = self.write(**changes)
        config = json.loads(path.read_text())
        for key in self.NO_TEKTON:
            config['install'].pop(key, None)
        path.write_text(json.dumps(config))
        return path

    def up(self, fake=None, installer=None, tekton=True, **changes):
        fake, installer = fake or FakeCluster(pipelines_ready=True), installer or Installer()
        fake.add({'kind': 'RuntimeClass', 'metadata': {'name': 'kata'}, 'handler': 'kata'})
        changes.setdefault('operators', {'pipelines': {'install': False}, 'sandbox': {'mode': 'existing'}})
        changes['install'] = dict({'deliveryRegistry': {'mode': 'zot'}}, **changes.get('install', {}))
        path = self.write(**changes) if tekton else self.write_without_tekton(**changes)
        code, out = self.main(['up', '--config', str(path)], fake, installer)
        return fake, installer, json.loads(out)

    def test_up_creates_an_owned_group_with_the_installing_identity_before_the_installer(self):
        fake, installer, report = self.up(admins={'users': ['bob@example.com']})
        group = fake.find(up.GROUP, 'ai-sdlc-admins')
        self.assertEqual(group['apiVersion'], 'user.openshift.io/v1')
        self.assertEqual(group['users'], ['alice', 'bob@example.com'])
        self.assertTrue(up.is_up_owned(group, UID, 'ai-sdlc-beta'))
        self.assertEqual(report['adminGroup'], {'group': 'ai-sdlc-admins', 'username': 'alice', 'action': 'created',
                                                'users': ['alice', 'bob@example.com'], 'administratorGroups': ['ai-sdlc-admins']})
        self.assertEqual(fake.mutations, [('create', 'Group', 'ai-sdlc-admins')] + IDENTITY_CREATES)
        local = installer.calls[-1]
        self.assertEqual(local[0], 'local')
        self.assertEqual(local[local.index('--admin-group') + 1], 'ai-sdlc-admins')
        plan = installer.calls[0]
        self.assertEqual(plan[plan.index('--admin-group') + 1], 'ai-sdlc-admins', 'the installer validates it offline first')
        self.assertNotIn('scopes', json.dumps(report), 'only the user name and groups of the review are kept')

    def test_up_waits_for_the_membership_and_names_external_oidc_on_timeout(self):
        fake = FakeCluster(pipelines_ready=True)
        fake.group_lag = 3
        _, installer, report = self.up(fake)
        self.assertEqual(report['adminGroup']['administratorGroups'], ['ai-sdlc-admins'])
        fake = FakeCluster(pipelines_ready=True)
        fake.groups_from_objects = False  # external OIDC: Group objects are not consulted
        installer = Installer()
        with self.assertRaisesRegex(ValueError, r'No review showed an administrator group within 180 s .*external OIDC.*admins.group'):
            self.up(fake, installer)
        self.assertEqual([c[0] for c in installer.calls], ['plan'], 'the installer never runs')
        self.assertLess(fake.now, up.ADMIN_GROUP_SECONDS, 'an unseen Group refuses early (#1246)')

    def test_a_failed_review_keeps_its_own_message(self):
        fake = FakeCluster(pipelines_ready=True)
        fake.group_lag = 3
        calls = []
        real = up.tekton_ci_install.whoami

        def flaky(run, kubectl):
            calls.append(1)
            if len(calls) == 2:
                raise ValueError('Cannot read the installing identity with kubectl auth whoami (SelfSubjectReview); '
                                 'nothing was changed')
            return real(run, kubectl)
        up.tekton_ci_install.whoami = flaky
        try:
            with self.assertRaises(ValueError) as caught:
                self.up(fake, Installer())
        finally:
            up.tekton_ci_install.whoami = real
        self.assertIn('Cannot read the installing identity', str(caught.exception))
        self.assertNotIn('external OIDC', str(caught.exception))
        self.assertNotIn('Some reviews already show', str(caught.exception))

    def test_plan_names_the_group_wait_bound(self):
        self.assertEqual((up.ADMIN_GROUP_SECONDS, up.ADMIN_GROUP_UNSEEN_SECONDS), (600, 180))

    def test_up_requires_consecutive_reviews_for_a_created_group(self):
        # #1195: a fresh install recreated the Group; one review showed it,
        # the installer's next one (another kube-apiserver) did not.
        fake = FakeCluster(pipelines_ready=True)
        # Plan review, then: shown, stale, shown x3.
        fake.group_visibility = [False, True, False, True, True, True]
        installer = Installer()
        _, installer, report = self.up(fake, installer)
        self.assertEqual(report['adminGroup']['action'], 'created')
        self.assertEqual(report['adminGroup']['administratorGroups'], ['ai-sdlc-admins'])
        self.assertEqual(fake.whoami_calls, 6, 'a single review that shows the Group is not enough')
        self.assertEqual(installer.calls[-1][0], 'local')
        # The same wait guards a Group that only gained members, and one already there.
        fake.group_visibility = [False, True, False, True, True, True]
        fake.whoami_calls = 0
        _, _, report = self.up(fake, admins={'users': ['carol']})
        self.assertEqual(report['adminGroup']['action'], 'members-added')
        self.assertEqual(fake.whoami_calls, 6)
        # Never shown consistently: bounded, the installer never runs.
        fake = FakeCluster(pipelines_ready=True)
        fake.group_visibility = [False] + [True, True, False] * 100
        installer = Installer()
        with self.assertRaisesRegex(ValueError, r'Timed out after 600 s .*3 consecutive reviews.*last state: [12] of 3.*Some reviews already show the Group'):
            self.up(fake, installer)
        self.assertLessEqual(fake.now, up.ADMIN_GROUP_SECONDS)
        self.assertEqual([c[0] for c in installer.calls], ['plan'], 'the installer never runs')
        # #1246: the last kube-apiserver needed more than 120 s; the wait now covers it.
        fake = FakeCluster(pipelines_ready=True)
        fake.group_visibility = [False] + [True, True, False] * 5 + [True] * 3
        _, installer, report = self.up(fake, Installer())
        self.assertEqual(report['adminGroup']['administratorGroups'], ['ai-sdlc-admins'])
        self.assertEqual(installer.calls[-1][0], 'local')

    def test_up_reviews_with_the_kubeconfig_and_context_it_passes_to_the_installer(self):
        # installerIdentity kubeconfig: the installer runs as the reviewed
        # identity, so the Group must cover it. With the service account
        # (the default) the installer is exempt by its user name instead.
        fake, installer, _ = self.up(installerIdentity={'mode': 'kubeconfig'})
        local = installer.calls[-1]
        reviews = [c for c in fake.calls if c[7:9] == ['auth', 'whoami']]
        self.assertTrue(reviews)
        for review in reviews:
            self.assertEqual((review[2], review[4]), (local[local.index('--kubeconfig') + 1], local[local.index('--context') + 1]))

    def test_a_selected_group_rerun_and_added_members(self):
        fake, installer, _ = self.up(admins={'group': 'platform-admins'})
        self.assertIsNone(fake.find(up.GROUP, 'ai-sdlc-admins'))
        self.assertEqual(fake.find(up.GROUP, 'platform-admins')['users'], ['alice'])
        local = installer.calls[-1]
        self.assertEqual(local[local.index('--admin-group') + 1], 'platform-admins')
        before = list(fake.mutations)
        _, _, report = self.up(fake, admins={'group': 'platform-admins'})
        self.assertEqual(fake.mutations, before, 'an idempotent rerun changes nothing')
        self.assertEqual(report['adminGroup']['action'], 'present')
        _, _, report = self.up(fake, admins={'group': 'platform-admins', 'users': ['carol']})
        self.assertEqual(fake.mutations[-1], ('patch', up.GROUP, 'platform-admins'))
        self.assertEqual(fake.find(up.GROUP, 'platform-admins')['users'], ['alice', 'carol'])
        self.assertEqual(report['adminGroup']['action'], 'members-added')

    def test_a_group_up_did_not_create_is_refused_unless_adopted_and_never_changed(self):
        fake = FakeCluster(pipelines_ready=True)
        fake.add({'kind': 'Group', 'metadata': {'name': 'ai-sdlc-admins', 'uid': 'foreign'}, 'users': ['someone', 'alice']})
        installer = Installer()
        with self.assertRaisesRegex(ValueError, r'up did not create it \(members: someone, alice\).*Nothing was changed'
                                                r'.*admins.adoptExisting'):
            self.up(fake, installer)
        self.assertEqual(fake.mutations, [])
        self.assertEqual([c[0] for c in installer.calls], ['plan'])
        # Adopted but without the installing user: still refused.
        fake.find(up.GROUP, 'ai-sdlc-admins')['users'] = ['someone']
        with self.assertRaisesRegex(ValueError, 'adopted, never changed by up.*does not list "alice".*oc --kubeconfig \\S+kubeconfig '
                                                '--context admin adm groups add-users ai-sdlc-admins alice'):
            self.up(fake, admins={'adoptExisting': True})
        self.assertEqual(fake.mutations, [])
        fake.find(up.GROUP, 'ai-sdlc-admins')['users'].append('alice')
        _, _, report = self.up(fake, admins={'adoptExisting': True, 'users': ['carol']})
        self.assertEqual(report['adminGroup']['action'], 'adopted')
        self.assertEqual(report['adminGroup']['adoptedMembers'], ['someone', 'alice'])
        self.assertIn('WARNING: Group ai-sdlc-admins was not created by up', self.stderr)
        self.assertIn('someone, alice', self.stderr)
        self.assertEqual(without_identity(fake.mutations), [], 'an adopted Group is never changed (admins.users not added)')
        self.assertEqual(fake.find(up.GROUP, 'ai-sdlc-admins')['users'], ['someone', 'alice'])
        # down never deletes it.
        code, out = self.main(['down', '--config', str(self.write(admins={'adoptExisting': True})), '--plan'], fake)
        self.assertEqual(json.loads(out)['adminGroups'], [])

    def test_member_add_is_guarded_by_the_resource_version(self):
        fake, _, _ = self.up()
        group = fake.find(up.GROUP, 'ai-sdlc-admins')
        # Someone adds a member after up planned: the patch re-reads first,
        # so the concurrent member is kept.
        original = up.plan_admin_group

        def plan_then_concurrent_add(cluster, config, cluster_uid):
            planned = original(cluster, config, cluster_uid)
            group['users'].append('dave')
            group['metadata']['resourceVersion'] = '7'
            return planned

        with patch.object(up, 'plan_admin_group', plan_then_concurrent_add):
            _, _, report = self.up(fake, admins={'users': ['carol']})
        self.assertEqual(group['users'], ['alice', 'dave', 'carol'])
        patches = [c for c in fake.calls if c[7:9] == ['patch', up.GROUP]]
        self.assertEqual(json.loads(patches[-1][patches[-1].index('-p') + 1])[0],
                         {'op': 'test', 'path': '/metadata/resourceVersion', 'value': '7'})
        # A change between the re-read and the patch fails the test operation.
        real_get = up.Cluster.get

        def stale_get(cluster, resource, name=None, *args, **kwargs):
            item = real_get(cluster, resource, name, *args, **kwargs)
            if resource == up.GROUP and name and item:
                item = copy.deepcopy(item)
                item['metadata']['resourceVersion'] = 'stale'
            return item

        with patch.object(up.Cluster, 'get', stale_get), self.assertRaisesRegex(ValueError, 'nothing was overwritten'):
            self.up(fake, admins={'users': ['carol', 'erin']})
        self.assertNotIn('erin', group['users'])

    def test_built_in_administrators_and_identities_that_cannot_be_members(self):
        fake = FakeCluster(pipelines_ready=True)
        fake.username, fake.groups = 'kube:admin', ['system:cluster-admins', 'system:authenticated']
        _, _, report = self.up(fake)
        self.assertEqual(fake.find(up.GROUP, 'ai-sdlc-admins')['users'], [], 'kube:admin cannot be a Group member')
        self.assertEqual(report['adminGroup']['administratorGroups'], ['system:cluster-admins'])
        self.assertIn('treat write access to it like cluster-admin', report['adminGroup']['note'])
        fake = FakeCluster(pipelines_ready=True)
        fake.username = 'system:serviceaccount:ops:installer'
        with self.assertRaisesRegex(ValueError, 'cannot be a Group member.*Nothing was changed'):
            self.up(fake)
        self.assertEqual(fake.mutations, [])
        # Already reported in the configured Group (an adopted one, or a
        # token group): accepted as the installer's preflight accepts it.
        fake = FakeCluster(pipelines_ready=True)
        fake.username = 'oidc:alice'
        fake.groups = ['ai-sdlc-admins', 'system:authenticated']
        fake.add({'kind': 'Group', 'metadata': {'name': 'ai-sdlc-admins', 'uid': 'foreign'}, 'users': ['someone']})
        _, _, report = self.up(fake, admins={'adoptExisting': True})
        self.assertEqual(report['adminGroup']['administratorGroups'], ['ai-sdlc-admins'])
        self.assertEqual(without_identity(fake.mutations), [])
        fake = FakeCluster(pipelines_ready=True)
        fake.username, fake.groups = 'oidc:alice', ['ai-sdlc-admins']
        _, _, report = self.up(fake)
        self.assertEqual(fake.find(up.GROUP, 'ai-sdlc-admins')['users'], [], 'the name up cannot list is not added')

    def test_without_tekton_ci_there_is_no_group(self):
        fake, installer, report = self.up(tekton=False, admins=None)
        self.assertNotIn('adminGroup', report)
        self.assertNotIn('--admin-group', installer.calls[-1])
        self.assertFalse([c for c in fake.calls if 'whoami' in c])

    def test_configuration_rules(self):
        cases = (({'admins': {'group': 'system:cluster-admins'}}, 'admins.group'),
                 ({'admins': {'group': "x' || true"}}, 'admins.group'),
                 ({'admins': {'users': ['a:b']}}, 'admins.users'),
                 ({'admins': {'users': ['a', 'a']}}, 'must not repeat'),
                 ({'admins': {'other': 1}}, 'admins'),
                 ({'admins': {'adoptExisting': 'yes'}}, 'admins.adoptExisting'))
        import jsonschema
        schema = json.loads(up.SCHEMA.read_text())
        for changes, message in cases:
            with self.subTest(changes=changes):
                with self.assertRaisesRegex(ValueError, message):
                    up.load(self.write(**changes))
        with self.assertRaisesRegex(ValueError, 'admins requires install.tektonCI'):
            up.load(self.write_without_tekton(admins={}))
        for changes, _ in cases:
            with self.subTest(schema=changes), self.assertRaises(jsonschema.ValidationError):
                jsonschema.validate(dict(json.loads(EXAMPLE.read_text()), **changes), schema)
        self.assertEqual(set(schema['properties']['admins']['properties']), {'group', 'users', 'adoptExisting'})

    def test_up_plan_shows_the_group_step(self):
        code, out = self.main(['up', '--plan', '--config', str(self.write(admins={'users': ['bob']}))], FakeCluster())
        self.assertEqual(code, 0)
        step = next(s for s in json.loads(out)['steps'] if s['step'] == 'admin-group')
        self.assertEqual(step['createIfAbsent'][0]['users'], ['INSTALLING_USER', 'bob'])
        self.assertEqual(step['administratorGroups'][-1], 'ai-sdlc-admins')
        self.assertIn('groups.user.openshift.io', step['warning'])
        self.assertNotIn('adoptExisting', step)
        installer = next(s for s in json.loads(out)['steps'] if s['step'] == 'installer')
        self.assertIn('--admin-group', installer['run'])

    def test_down_removes_the_owned_group_last_and_never_another(self):
        fake, _, _ = self.up()
        fake.add({'kind': 'Group', 'metadata': {'name': 'other-admins', 'labels': {up.UP_LABEL: up.UP_LABEL_VALUE},
                                                'annotations': {up.OWNER_ANNOTATION: 'other-cluster'}}, 'users': ['x']})
        code, out = self.main(['down', '--config', str(self.write()), '--plan'], fake)
        self.assertEqual(json.loads(out)['adminGroups'], [{'resource': up.GROUP, 'name': 'ai-sdlc-admins',
                                                           'uid': 'uid-ai-sdlc-admins'}])
        code, out = self.main(['down', '--config', str(self.write()), '--yes'], fake)
        self.assertEqual(code, 0)
        # The Group is the last of the installation; the installer identity
        # that removed it goes after it.
        self.assertEqual(without_identity(fake.mutations)[-1], ('delete', up.GROUP, 'ai-sdlc-admins'))
        self.assertEqual(fake.mutations[-1], ('delete', 'namespaces', 'ai-sdlc-system'))
        delete = next(c for c in fake.calls if c[7:9] == ['delete', '--raw'])
        self.assertEqual(delete[-4:], ['delete', '--raw', '/apis/user.openshift.io/v1/groups/ai-sdlc-admins', '-f', '-'][-4:])
        self.assertIsNone(fake.find(up.GROUP, 'ai-sdlc-admins'))
        self.assertIsNotNone(fake.find(up.GROUP, 'other-admins'))

    def test_down_keeps_a_group_that_changed_since_the_plan(self):
        fake, _, _ = self.up()
        self.record()
        plan = up.plan_down(up.load(self.write()), up.Cluster(up.load(self.write()), {'kubectl': 'kubectl', 'helm': 'helm'},
                                                              fake, fake.sleep, fake.clock))
        # Recreated under the same name (another uid) between plan and delete.
        fake.find(up.GROUP, 'ai-sdlc-admins')['metadata']['uid'] = 'recreated'
        cluster = up.Cluster(up.load(self.write()), {'kubectl': 'kubectl', 'helm': 'helm'}, fake, fake.sleep, fake.clock)
        with patch.object(up.tekton_ci_install, 'observe_openshift', fake.observe), redirect_stderr(io.StringIO()):
            result = up.down(up.load(self.write()), cluster, plan)
        self.assertIn('kept', result['adminGroupResults']['ai-sdlc-admins'])
        # Between the re-read and the delete: the uid precondition (409) and
        # an already deleted Group (404) are reported, not raised; any other
        # failure is a named error.
        owned = up._owned({'kind': 'Group', 'metadata': {'name': 'g', 'uid': 'u1'}, 'users': []}, UID, 'ai-sdlc-beta')
        item = {'resource': up.GROUP, 'name': 'g', 'uid': 'u1'}
        for stderr, expected in (('Error from server (Conflict): Precondition failed: UID in precondition', 'kept'),
                                 ('Error from server (NotFound): groups.user.openshift.io "g" not found', 'absent')):
            stub = SimpleNamespace(get=lambda *a, **k: owned, kubectl=['kubectl'],
                                   run=lambda *a, stderr=stderr, **k: completed('', 1, stderr))
            self.assertTrue(up.delete_admin_group(stub, item, UID, 'ai-sdlc-beta').startswith(expected))
        stub = SimpleNamespace(get=lambda *a, **k: owned, kubectl=['kubectl'],
                               run=lambda *a, **k: completed('', 1, 'Error from server (Forbidden): no'))
        with self.assertRaisesRegex(ValueError, 'Cannot delete Group g .*Forbidden'):
            up.delete_admin_group(stub, item, UID, 'ai-sdlc-beta')
        self.assertIsNotNone(fake.find(up.GROUP, 'ai-sdlc-admins'))
        self.assertNotIn(('delete', up.GROUP, 'ai-sdlc-admins'), fake.mutations)



class CopyingInstaller(Installer):
    """As ./install.sh local does: a private copy of the kubeconfig it is
    given, in its state directory; and what that kubeconfig held while the
    installer ran."""

    def __init__(self, *args, **kwargs):
        super().__init__(*args, **kwargs)
        self.seen = None

    def __call__(self, argv, capture=False):
        if argv[0] == 'local':
            source = Path(argv[argv.index('--kubeconfig') + 1])
            document = json.loads(source.read_text()) if source.suffix == '' and source.name == 'kubeconfig' \
                and source.parent.name.startswith('ai-sdlc-installer-') else None
            token_file = Path(document['users'][0]['user']['tokenFile']) if document else None
            self.seen = {'kubeconfig': source, 'document': document,
                         'kubeconfigMode': source.stat().st_mode & 0o777,
                         'directoryMode': source.parent.stat().st_mode & 0o777,
                         'tokenMode': token_file.stat().st_mode & 0o777 if token_file else None,
                         'token': token_file.read_text() if token_file else None}
            state = install.state_dir(argv[argv.index('--cluster') + 1])
            state.mkdir(parents=True, exist_ok=True)
            openshift_install.private_copy(source, state / 'kubeconfig')
        return super().__call__(argv, capture)


INTEGRATED = 'image-registry.openshift-image-registry.svc:5000/ai-sdlc-production'
SEEDER_SA = ('serviceaccounts', 'ai-sdlc-production', up.BASE_SEEDER)
SEEDER_BINDING = ('rolebindings.rbac.authorization.k8s.io', 'ai-sdlc-production', up.BASE_SEEDER)


class FakeRole:
    """ansible-playbook as up runs it: production-seed.yml (before the
    installer) records the base the registry serves under the tag, pushing
    only when it does not serve the digest it was told it knows;
    production.yml runs after the installer. Each run is an event."""

    def __init__(self, fake, events, digest='a' * 64, seed_rc=0, role_rc=0):
        self.fake, self.events, self.digest, self.seed_rc, self.role_rc = fake, events, digest, seed_rc, role_rc
        self.pushes, self.interrupt, self.routes = 0, None, []

    def __call__(self, argv):
        values = json.loads(argv[argv.index('-e') + 1])
        if argv[1] == str(up.SEED_PLAYBOOK):
            self.events.append(('seed', values))
            # The push identity exists and is bound while (and only while) the seed runs.
            account = self.fake.objects.get(SEEDER_SA)
            binding = self.fake.objects.get(SEEDER_BINDING)
            assert account and binding, 'the seeder exists during the seed'
            assert binding['roleRef'] == {'apiGroup': 'rbac.authorization.k8s.io', 'kind': 'ClusterRole',
                                          'name': 'system:image-builder'}, binding
            assert binding['subjects'] == [{'kind': 'ServiceAccount', 'name': up.BASE_SEEDER,
                                            'namespace': 'ai-sdlc-production'}], binding
            if self.interrupt:
                raise self.interrupt
            if self.seed_rc:
                return completed(returncode=self.seed_rc)
            keep = values.get('ai_sdlc_production_base_keep_digest')
            digest = keep or 'sha256:' + self.digest
            if not keep and values.get('ai_sdlc_production_base_known_digest') != digest:
                self.pushes += 1
            record = install.state_dir(values['ai_sdlc_cluster']) / 'production/base-image.json'
            record.parent.mkdir(parents=True, exist_ok=True)
            record.write_text(json.dumps({'tag': '0123456789abcdef', 'digest': digest, 'registry': INTEGRATED,
                                          'image': INTEGRATED + '/superheroes-jvm-base@' + digest, 'kept': bool(keep),
                                          'stale': bool(keep) and keep != 'sha256:' + self.digest}))
            return completed()
        assert argv[1] == str(up.PRODUCTION_PLAYBOOK), argv
        self.events.append(('role', values))
        for item in self.routes:
            # The Routes the role creates (and a router admits).
            self.fake.add(item, resource='routes.route.openshift.io')
        return completed(returncode=self.role_rc)


class RecordingInstaller(CopyingInstaller):
    """The installer, recording each call with the project manifest it
    reads (content as of the call) and whether the seeder still exists."""

    def __init__(self, fake, events, *args, **kwargs):
        super().__init__(*args, **kwargs)
        self.fake, self.events = fake, events

    def __call__(self, argv, capture=False):
        manifest = argv[argv.index('--project-manifest') + 1] if '--project-manifest' in argv else None
        self.events.append((argv[0], manifest, json.loads(Path(manifest).read_text()) if manifest else None,
                            SEEDER_SA in self.fake.objects or SEEDER_BINDING in self.fake.objects))
        return super().__call__(argv, capture)


class ProductionBootstrapTests(Base):
    """production.bootstrap: up seeds the base image before the installer,
    installs the variant that names it on the same run (#1210), and runs the
    production role on OpenShift after the installer (#1165)."""

    BOOTSTRAP = {'exposure': 'route', 'appsDomain': 'apps.example.net',
                 'bootstrap': {'imageRegistryEndpoint': 'default-route-openshift-image-registry.apps.example.net',
                               'routeCAFile': 'router-ca.pem', 'revision': 'a' * 40}}

    def setUp(self):
        super().setUp()
        (self.dir / 'router-ca.pem').write_text('placeholder\n')
        # The kind manifest (zot registry, node ports): the variant replaces both.
        self.source = json.loads((install.ROOT / 'examples/quarkus-super-heroes-rest-villains.project.json').read_text())
        (self.dir / 'manifest.json').write_text(json.dumps(self.source))
        self.variant = self.dir / ('ocp' + up.MANIFEST_SUFFIX)

    def base(self, digest):
        return INTEGRATED + '/superheroes-jvm-base@sha256:' + digest

    def run_up(self, fake=None, digest='a' * 64, seed_rc=0, role_rc=0, production=None, routes=(), local_rc=0, **changes):
        fake = fake or registry_cluster()
        self.events = []
        self.role = FakeRole(fake, self.events, digest, seed_rc, role_rc)
        self.role.routes = list(routes)
        self.installer = RecordingInstaller(fake, self.events, local_rc=local_rc)
        with patch.object(up, 'run_production_bootstrap', side_effect=self.role):
            return self.main(['up', '--config', str(self.write(production=production or self.BOOTSTRAP, **changes))],
                             fake, self.installer)

    def test_schema_and_loader_agree_on_the_bootstrap(self):
        import jsonschema
        schema = json.loads(up.SCHEMA.read_text())
        self.assertEqual(set(schema['properties']['production']['properties']['bootstrap']['properties']),
                         set(up.PRODUCTION_BOOTSTRAP_FIELDS))
        base = json.loads(EXAMPLE.read_text())
        for production in (self.BOOTSTRAP, {'exposure': 'route', 'bootstrap': {}},
                           {'exposure': 'route', 'bootstrap': {'manifestOutput': 'out/variant.json'}}):
            config = dict(base, production=production)
            jsonschema.validate(config, schema)
            up.validate(config)
        for name, production in {'nodeport': {'exposure': 'nodeport', 'bootstrap': {}},
                                 'unknown field': {'exposure': 'route', 'bootstrap': {'token': 'x'}},
                                 'endpoint scheme': {'exposure': 'route', 'bootstrap': {'imageRegistryEndpoint': 'https://r.example'}},
                                 'short revision': {'exposure': 'route', 'bootstrap': {'revision': 'main'}},
                                 'empty output': {'exposure': 'route', 'bootstrap': {'manifestOutput': ''}}}.items():
            with self.subTest(name):
                with self.assertRaises(jsonschema.ValidationError):
                    jsonschema.validate(dict(base, production=production), schema)
                with self.assertRaises(ValueError):
                    up.validate(dict(base, production=production))
        # The role needs the image pipeline and the delivery pusher of the internal registry.
        # (install.delivery itself requires install.tektonCI.)
        for change in ({'delivery': False, 'deliveryRegistry': None},
                       {'deliveryRegistry': {'mode': 'zot'}}):
            config = copy.deepcopy(dict(base, production=self.BOOTSTRAP))
            config['install'].update(change)
            config['install'] = {k: v for k, v in config['install'].items() if v is not None}
            with self.subTest(change), self.assertRaisesRegex(ValueError, 'production.bootstrap requires install.tektonCI'):
                up.validate(config)

    OTEL = {'repository': 'os-santiago/otel-example-quarkus',
            'catalog': 'runtime/k8s/deploy/tekton-ci/projects/otel-example-quarkus.json',
            'modules': [{'name': 'otel-example-quarkus', 'path': '.', 'port': 8080, 'smoke': '/api/users', 'page': ''}]}

    def test_schema_refuses_a_module_name_with_a_trailing_newline(self):
        import jsonschema
        schema = json.loads(up.SCHEMA.read_text())
        name_schema = schema['properties']['production']['properties']['modules']['items']['properties']['name']
        validator = jsonschema.Draft202012Validator(name_schema)
        self.assertTrue(validator.is_valid('otel-example'))
        self.assertFalse(validator.is_valid('otel-example\n'))

    def test_another_repository_selects_the_roles_modules(self):
        """production.repository, catalog and modules select another
        repository's database-free modules for the role (#otel-example-quarkus)."""
        import jsonschema
        schema = json.loads(up.SCHEMA.read_text())
        base = json.loads(EXAMPLE.read_text())
        production = dict(self.BOOTSTRAP, linkModule='otel-example-quarkus', **copy.deepcopy(self.OTEL))
        jsonschema.validate(dict(base, production=production), schema)
        up.validate(dict(base, production=production))
        config = up.load(self.write(production=production))
        values = up.production_role_vars(config)
        self.assertEqual((values['ai_sdlc_production_repository'], values['ai_sdlc_production_project']),
                         (self.OTEL['repository'], self.OTEL['catalog']))
        self.assertEqual(values['ai_sdlc_production_modules'],
                         [{'name': 'otel-example-quarkus', 'port': 8080, 'smoke': '/api/users', 'path': '.', 'page': ''}])
        argv = up.production_bootstrap_argv(config)
        self.assertEqual(json.loads(argv[-1])['ai_sdlc_production_modules'], values['ai_sdlc_production_modules'])
        self.assertEqual(up.production_modules(config), ('otel-example-quarkus',))
        # The Route of the selected module is predictable; a default module is not deployed.
        self.assertEqual(up.predicted_production_link(config)['url'],
                         'https://otel-example-quarkus-ai-sdlc-production.apps.example.net/')
        other = up.load(self.write(production=dict(production, linkModule='rest-villains')))
        self.assertIsNone(up.predicted_production_link(other))
        self.assertEqual(up.production_modules(up.load(self.write(production=self.BOOTSTRAP))),
                         up.installer_identity.PRODUCTION_MODULES)
        # Without the block, the role's defaults: nothing is passed.
        self.assertNotIn('ai_sdlc_production_modules', up.production_role_vars(up.load(self.write(production=self.BOOTSTRAP))))
        # nodeport exposure names each module's NodePort.
        nodeport = dict({'exposure': 'nodeport'}, **copy.deepcopy(self.OTEL))
        nodeport['modules'][0]['nodePort'] = 30080
        up.validate(dict(base, production=nodeport))
        jsonschema.validate(dict(base, production=nodeport), schema)
        self.assertEqual(up.production_role_vars(up.load(self.write(production=nodeport)))['ai_sdlc_production_modules'][0]['node_port'],
                         30080)

    def test_another_repository_is_refused_outside_the_review(self):
        import jsonschema
        schema = json.loads(up.SCHEMA.read_text())
        base = json.loads(EXAMPLE.read_text())
        module = self.OTEL['modules'][0]

        def change(**fields):
            production = dict(self.BOOTSTRAP, **copy.deepcopy(self.OTEL))
            for key, value in fields.items():
                if key.startswith('module_'):
                    if value is None:
                        production['modules'][0].pop(key[7:], None)
                    else:
                        production['modules'][0][key[7:]] = value
                elif value is None:
                    production.pop(key)
                else:
                    production[key] = value
            return production
        cases = {
            'modules alone': (change(repository=None, catalog=None), 'set together'),
            'no modules': (change(modules=None), 'set together'),
            'catalog outside the projects': (change(catalog='examples/otel-example-quarkus.project.json'), 'production.catalog is invalid'),
            'absent catalog': (change(catalog='runtime/k8s/deploy/tekton-ci/projects/absent.json'), 'not a valid Tekton CI catalog'),
            'catalog of another repository': (change(catalog='runtime/k8s/deploy/tekton-ci/projects/quarkus-super-heroes.json'),
                                              'not production.repository'),
            'undeclared directory': (change(module_path='src'), 'not a supported module'),
            'traversal': (change(module_path='../x'), 'relative directory without dot segments'),
            'dot segment': (change(module_path='./x'), 'relative directory without dot segments'),
            'database': (change(module_database_service='otel-db'), 'unknown fields: database_service'),
            'node port with route': (change(module_nodePort=30080), 'nodeport only'),
            'bad smoke': (change(module_smoke='api/users'), 'smoke is invalid'),
            'bad page': (change(module_page='index'), 'page is invalid'),
            'no port': (change(module_port=None), 'requires: port'),
            'twice': (change(modules=[dict(module), dict(module)]), 'repeats'),
            'empty': (change(modules=[]), '1 to 8 modules'),
            'underscore name': (change(module_name='otel_example'), 'name is invalid'),
            'dotted name': (change(module_name='otel.example'), 'name is invalid'),
            'digit-first name': (change(module_name='1otel'), 'name is invalid'),
            'double hyphen name': (change(module_name='a--b'), 'name is invalid'),
            'leading hyphen name': (change(module_name='-otel'), 'name is invalid'),
            'trailing hyphen name': (change(module_name='otel-'), 'name is invalid'),
            'long name': (change(module_name='o' * 64), 'must be a non-empty string'),
            'long route host label': (change(module_name='o' * 45), 'Route host label over 63'),
            'no system label': (change(repository='os-santiago/_otel'), 'system label'),
            'long system label': (change(repository='os-santiago/' + 'o' * 64), 'system label'),
        }
        for name, (production, message) in cases.items():
            with self.subTest(name), self.assertRaisesRegex(ValueError, message):
                up.validate(dict(base, production=production))
        # Unsupported catalog modules are refused: the role would refuse them later.
        unverified = dict(self.BOOTSTRAP, repository='os-santiago/quarkus-super-heroes',
                          catalog='runtime/k8s/deploy/tekton-ci/projects/quarkus-super-heroes.json',
                          modules=[{'name': 'rest-narration', 'port': 8095, 'smoke': '/api/narration/hello'}])
        with self.assertRaisesRegex(ValueError, 'not a supported module'):
            up.validate(dict(base, production=unverified))
        for name in ('modules alone', 'no modules', 'catalog outside the projects', 'database', 'bad smoke', 'bad page', 'empty',
                     'underscore name', 'dotted name', 'digit-first name', 'double hyphen name', 'leading hyphen name',
                     'trailing hyphen name', 'long name'):
            with self.subTest('schema ' + name), self.assertRaises(jsonschema.ValidationError):
                jsonschema.validate(dict(base, production=cases[name][0]), schema)

    def test_the_variant_lives_outside_the_state_directory(self):
        # Default: beside the configuration file.
        config = up.load(self.write(production=self.BOOTSTRAP))
        self.assertEqual(up.production_manifest_variant(config), self.variant.resolve())
        # An explicit path resolves against the file.
        (self.dir / 'out').mkdir()
        production = copy.deepcopy(self.BOOTSTRAP)
        production['bootstrap']['manifestOutput'] = 'out/variant.json'
        config = up.load(self.write(production=production))
        self.assertEqual(up.production_manifest_variant(config), (self.dir / 'out/variant.json').resolve())
        # Neither the variant nor the source may live where down deletes them (#1210 comment).
        state = install.state_dir('ai-sdlc-beta')
        state.mkdir(parents=True)
        (state / 'production').mkdir()
        (state / 'production/project-manifest.openshift.json').write_text(json.dumps(self.source))
        production['bootstrap']['manifestOutput'] = str(state / 'production/variant.json')
        with self.assertRaisesRegex(ValueError, 'production.bootstrap.manifestOutput must not be inside the state directory'):
            up.load(self.write(production=production))
        with self.assertRaisesRegex(ValueError, 'install.projectManifest must not be inside the state directory'):
            up.load(self.write(production=self.BOOTSTRAP,
                               install={'projectManifest': str(state / 'production/project-manifest.openshift.json')}))

    def test_a_symlinked_missing_directory_or_non_variant_output_is_refused_before_any_change(self):
        production = copy.deepcopy(self.BOOTSTRAP)
        (self.dir / 'elsewhere.json').write_text(json.dumps(self.source))
        os.symlink(self.dir / 'elsewhere.json', self.dir / 'link.json')
        cases = (('link.json', 'must not be a symbolic link'),
                 ('missing/variant.json', 'directory of production.bootstrap.manifestOutput does not exist'),
                 ('elsewhere.json', 'exists and is not a project manifest variant'),
                 ('.', 'exists and is not a project manifest variant'))
        for target, message in cases:
            production['bootstrap']['manifestOutput'] = target
            path = self.write(production=production)
            with self.subTest(target), self.assertRaisesRegex(ValueError, message):
                up.load(path)
            fake = registry_cluster()
            with self.subTest(target + ' up'), self.assertRaisesRegex(ValueError, message):
                self.run_up(fake, production=production)
            self.assertEqual(fake.mutations, [])
            self.assertEqual(self.events, [])
            # down and status never write the variant: no refusal there.
            self.assertEqual(up.load(path, 'down')['production']['bootstrap']['manifestOutput'],
                             str((self.dir / target).parent.resolve() / Path(target).name) if target != '.'
                             else str(self.dir.resolve() / '.'))
        self.assertEqual((self.dir / 'elsewhere.json').read_text(), json.dumps(self.source))
        # An existing variant is accepted.
        production['bootstrap']['manifestOutput'] = 'variant.json'
        (self.dir / 'variant.json').write_text(json.dumps(dict(self.source, delivery=dict(
            self.source['delivery'], registry=INTEGRATED, baseImage=self.base('c' * 64)))))
        up.load(self.write(production=production))

    def test_the_variant_never_overwrites_the_configuration_or_a_file_it_names(self):
        for name, target in (('the configuration file', 'ocp.json'), ('kubeconfig', 'kubeconfig'),
                             ('production.bootstrap.routeCAFile', 'router-ca.pem'),
                             ('install.modelUpstream', 'upstream.json')):
            production = copy.deepcopy(self.BOOTSTRAP)
            production['bootstrap']['manifestOutput'] = target
            with self.subTest(name), self.assertRaisesRegex(ValueError, 'manifestOutput must not be ' + name):
                up.load(self.write(production=production))

    def test_a_duplicate_field_in_the_source_is_refused_before_any_change(self):
        text = json.dumps(self.source)
        (self.dir / 'manifest.json').write_text('{"version": "x", ' + text[1:])
        fake = registry_cluster()
        with self.assertRaisesRegex(ValueError, 'Duplicate project manifest field'):
            self.run_up(fake)
        self.assertEqual(self.events, [])
        self.assertEqual(fake.mutations, [])

    def test_bootstrap_passes_the_installer_storage_class_to_the_database_claims(self):
        config = self.write(production=self.BOOTSTRAP, storage={'storageClass': 'gp3-csi'})
        out = io.StringIO()
        with redirect_stdout(out):
            up.main(['up', '--config', str(config), '--plan'], runner=None, installer=None)
        run = json.loads(out.getvalue())['production']['bootstrap']['run']
        values = json.loads(run[run.index('-e') + 1])
        self.assertEqual(values['ai_sdlc_production_database_storage_class'], 'gp3-csi')

    def test_plan_seeds_before_the_installer_and_names_each_identity(self):
        out = io.StringIO()
        with redirect_stdout(out):
            up.main(['up', '--config', str(self.write(production=self.BOOTSTRAP)), '--plan'], runner=None, installer=None)
        plan = json.loads(out.getvalue())
        names = [s['step'] for s in plan['steps']]
        self.assertEqual(names[-3:], ['installer-identity', 'production-seed', 'installer'])
        seed = plan['steps'][-2]
        self.assertEqual(seed['identity'], 'admin')
        self.assertIn('system:serviceaccount:ai-sdlc-production:' + up.BASE_SEEDER, seed['pushesAs'])
        self.assertIn('system:image-builder in ai-sdlc-production only', seed['pushesAs'])
        self.assertEqual([(i['kind'], i['metadata']['namespace'], i['metadata']['name']) for i in seed['createIfAbsent']],
                         [('ServiceAccount', 'ai-sdlc-production', up.BASE_SEEDER),
                          ('RoleBinding', 'ai-sdlc-production', up.BASE_SEEDER)])
        self.assertEqual(seed['createIfAbsent'][1]['roleRef']['name'], 'system:image-builder')
        self.assertEqual(len(seed['deleteAfter']), 2)
        self.assertEqual(seed['run'][:2], ['ansible-playbook', str(up.SEED_PLAYBOOK)])
        values = json.loads(seed['run'][seed['run'].index('-e') + 1])
        self.assertEqual(values['ai_sdlc_production_base_pusher'], 'ai-sdlc-production/' + up.BASE_SEEDER)
        self.assertEqual(values['ai_sdlc_production_seed_kubeconfig'], str((self.dir / 'kubeconfig').resolve()))
        self.assertEqual(values['ai_sdlc_production_seed_context'], 'admin')
        self.assertNotIn('ai_sdlc_production_base_known_digest', values, 'no variant yet')
        self.assertTrue(seed['writes'].startswith(str(self.variant.resolve())))
        # The installer installs the variant on this run; the plan identities name the push identity.
        installer_step = plan['steps'][-1]
        self.assertEqual(installer_step['identity'], 'installer')
        run = installer_step['run']
        self.assertEqual(run[run.index('--project-manifest') + 1], str(self.variant.resolve()))
        self.assertIn('baseImagePush', plan['identities'])
        production = plan['production']
        run = production['bootstrap']['run']
        self.assertEqual(run[:2], ['ansible-playbook', str(up.PRODUCTION_PLAYBOOK)])
        values = json.loads(run[run.index('-e') + 1])
        self.assertEqual(values, {
            'ai_sdlc_cluster': 'ai-sdlc-beta', 'ai_sdlc_production_platform': 'openshift',
            'ai_sdlc_production_exposure': 'route', 'ai_sdlc_production_namespace': 'ai-sdlc-production',
            'ai_sdlc_production_apps_domain': 'apps.example.net', 'ai_sdlc_production_runtime_class': 'kata',
            'ai_sdlc_production_image_registry_endpoint': 'default-route-openshift-image-registry.apps.example.net',
            'ai_sdlc_production_route_ca_file': str((self.dir / 'router-ca.pem').resolve()),
            'ai_sdlc_production_revision': 'a' * 40})
        self.assertEqual(production['bootstrap']['projectManifest'], str(self.variant.resolve()))
        self.assertTrue(up.PRODUCTION_PLAYBOOK.is_file() and up.SEED_PLAYBOOK.is_file())
        # Once a variant exists, the plan names the digest the seed reuses.
        self.variant.write_text(json.dumps(dict(self.source, delivery=dict(self.source['delivery'], registry=INTEGRATED,
                                                                            baseImage=self.base('c' * 64)))))
        out = io.StringIO()
        with redirect_stdout(out):
            up.main(['up', '--config', str(self.write(production=self.BOOTSTRAP)), '--plan'], runner=None, installer=None)
        seed = json.loads(out.getvalue())['steps'][-2]
        values = json.loads(seed['run'][seed['run'].index('-e') + 1])
        self.assertEqual(values['ai_sdlc_production_base_known_digest'], 'sha256:' + 'c' * 64)

    def test_one_up_seeds_then_installs_the_variant_then_runs_the_role(self):
        fake = registry_cluster()
        code, out = self.run_up(fake)
        self.assertEqual(code, 0, self.stderr)
        self.assertEqual([e[0] for e in self.events], ['plan', 'seed', 'local', 'role'])
        # The offline validation read a temporary variant (the integrated
        # registry, a placeholder digest), removed afterwards.
        _, checked, content, _ = self.events[0]
        self.assertNotEqual(checked, str(self.variant))
        self.assertFalse(Path(checked).exists())
        self.assertEqual(content['delivery']['registry'], INTEGRATED)
        self.assertEqual(content['delivery']['baseImage'], INTEGRATED + '/superheroes-jvm-base@' + up.PLACEHOLDER_DIGEST)
        # The seed: as the administrator, before any installer token, as the seeder.
        values = self.events[1][1]
        self.assertEqual(values['ai_sdlc_production_seed_kubeconfig'], str((self.dir / 'kubeconfig').resolve()))
        self.assertEqual((values['ai_sdlc_production_seed_context'], values['ai_sdlc_production_seed_cluster_uid']),
                         ('admin', UID))
        self.assertEqual(values['ai_sdlc_production_base_pusher'], 'ai-sdlc-production/' + up.BASE_SEEDER)
        self.assertNotIn('ai_sdlc_production_project_manifest', values)
        # The role after the installer keeps the digest the installer just bound.
        self.assertEqual(self.events[3][1]['ai_sdlc_production_base_keep_digest'], 'sha256:' + 'a' * 64)
        # The installer's first install already binds the seeded digest; the seeder is gone by then.
        _, installed, content, seeder_present = self.events[2]
        self.assertEqual(installed, str(self.variant.resolve()))
        self.assertFalse(seeder_present)
        self.assertEqual(content['delivery']['baseImage'], self.base('a' * 64))
        self.assertEqual(content['delivery']['registry'], INTEGRATED)
        self.assertNotIn('nodePort', content['delivery']['modules'][0])
        self.assertEqual(content['delivery']['modules'][0]['name'], self.source['delivery']['modules'][0]['name'])
        # The seeder: created (account, then binding), waited for, deleted (binding, then account).
        seeder = [m for m in fake.mutations if len(m) == 3 and m[2] == up.BASE_SEEDER]
        self.assertEqual(seeder, [('create', 'ServiceAccount', up.BASE_SEEDER), ('create', 'RoleBinding', up.BASE_SEEDER),
                                  ('delete', 'rolebindings.rbac.authorization.k8s.io', up.BASE_SEEDER),
                                  ('delete', 'serviceaccounts', up.BASE_SEEDER)])
        checks = [c for c in fake.calls if c[7:9] == ['auth', 'can-i'] and '--as' in c]
        self.assertEqual(checks[0][9:], ['update', 'imagestreams.image.openshift.io', '--subresource', 'layers', '-n',
                                         'ai-sdlc-production', '--as',
                                         'system:serviceaccount:ai-sdlc-production:' + up.BASE_SEEDER])
        self.assertEqual(len(checks), up.ADMIN_GROUP_CONFIRMATIONS, 'consecutive checks after a create')
        # The source manifest is never touched; the summary asks for nothing more.
        self.assertEqual(json.loads((self.dir / 'manifest.json').read_text()), self.source)
        report = json.loads(out)
        seed = report['productionSeed']
        self.assertEqual((seed['baseImage'], seed['projectManifest'], seed['changed'], seed['installationExisted']),
                         (self.base('a' * 64), str(self.variant.resolve()), True, False))
        self.assertNotIn('next', report['productionBootstrap'])
        self.assertEqual(report['productionBootstrap']['projectManifest'], str(self.variant.resolve()))
        self.assertNotIn('projectManifest', ' '.join(report['next']))
        self.assertEqual(self.role.pushes, 1)

    def test_a_rerun_pushes_nothing_and_changes_nothing(self):
        fake = registry_cluster()
        self.assertEqual(self.run_up(fake)[0], 0, self.stderr)
        written = self.variant.read_text()
        fake.release = 'deployed'
        # Even with the state directory gone, the variant names the digest to reuse.
        (install.state_dir('ai-sdlc-beta') / 'production/base-image.json').unlink()
        code, out = self.run_up(fake)
        self.assertEqual(code, 0, self.stderr)
        self.assertEqual(self.events[1][1]['ai_sdlc_production_base_known_digest'], 'sha256:' + 'a' * 64)
        self.assertEqual(self.role.pushes, 0)
        self.assertEqual(self.variant.read_text(), written)
        seed = json.loads(out)['productionSeed']
        self.assertEqual((seed['changed'], seed['installationExisted']), (False, True))
        self.assertEqual(self.events[2][1], str(self.variant.resolve()))
        # Only one confirmation once the seeder's binding was not just created.
        self.assertEqual(json.loads(out)['productionSeed']['seeder'], {
            'RoleBinding ai-sdlc-production/' + up.BASE_SEEDER: 'deleted',
            'ServiceAccount ai-sdlc-production/' + up.BASE_SEEDER: 'deleted'})

    def test_install_project_manifest_naming_the_variant_converges(self):
        """An operator who pointed install.projectManifest at the variant
        (the earlier two-step flow) keeps working: it is its own source."""
        fake = registry_cluster()
        self.assertEqual(self.run_up(fake)[0], 0, self.stderr)
        written = self.variant.read_text()
        fake.release = 'deployed'
        code, out = self.run_up(fake, install={'projectManifest': self.variant.name})
        self.assertEqual(code, 0, self.stderr)
        self.assertEqual(self.variant.read_text(), written)
        self.assertFalse(json.loads(out)['productionSeed']['changed'])

    def test_a_base_tag_change_on_an_existing_installation_keeps_the_installed_digest(self):
        """A new Containerfile (another tag) while an installation binds the
        variant: the installed digest is kept (no build), both the seed and
        the role are told so, and up warns that the base is stale."""
        fake = registry_cluster()
        self.assertEqual(self.run_up(fake)[0], 0, self.stderr)
        written = self.variant.read_text()
        fake.release = 'deployed'
        code, out = self.run_up(fake, digest='b' * 64)
        self.assertEqual(code, 0, self.stderr)
        self.assertEqual(self.role.pushes, 0, 'nothing built or copied')
        self.assertEqual(self.variant.read_text(), written, 'the variant keeps naming the installed base')
        self.assertEqual(self.events[1][1]['ai_sdlc_production_base_keep_digest'], 'sha256:' + 'a' * 64)
        self.assertEqual(self.events[3][0], 'role')
        self.assertEqual(self.events[3][1]['ai_sdlc_production_base_keep_digest'], 'sha256:' + 'a' * 64)
        report = json.loads(out)
        self.assertEqual(report['productionSeed']['keptBase'], self.base('a' * 64))
        self.assertIn('is not the current base image', report['productionSeed']['baseWarning'])
        self.assertIn(report['productionSeed']['baseWarning'], report['warnings'])
        self.assertIn('down, then up', report['productionSeed']['baseWarning'])
        # Without an installation (after down) the current base is built and written.
        fake.release = None
        code, out = self.run_up(fake, digest='b' * 64)
        self.assertEqual(code, 0, self.stderr)
        self.assertNotIn('ai_sdlc_production_base_keep_digest', self.events[1][1])
        self.assertEqual(self.role.pushes, 1)
        self.assertEqual(json.loads(self.variant.read_text())['delivery']['baseImage'], self.base('b' * 64))

    def test_an_interrupted_seed_removes_the_seeder_and_writes_no_variant(self):
        for interrupt in (KeyboardInterrupt(), SystemExit(143)):
            with self.subTest(type(interrupt).__name__):
                fake = registry_cluster()
                self.events = []
                self.role = FakeRole(fake, self.events)
                self.role.interrupt = interrupt
                with patch.object(up, 'run_production_bootstrap', side_effect=self.role), \
                        self.assertRaises(type(interrupt)):
                    self.main(['up', '--config', str(self.write(production=self.BOOTSTRAP))], fake,
                              RecordingInstaller(fake, self.events))
                self.assertEqual([e[0] for e in self.events], ['plan', 'seed'])
                self.assertNotIn(SEEDER_SA, fake.objects)
                self.assertNotIn(SEEDER_BINDING, fake.objects)
                self.assertFalse(self.variant.exists())

    def test_a_failed_seeder_removal_never_hides_the_seed_failure(self):
        fake = registry_cluster()
        fake.fail_deletes = {('rolebindings.rbac.authorization.k8s.io', up.BASE_SEEDER)}
        with self.assertRaisesRegex(ValueError, r'failed \(exit 4\) before the installer'):
            self.run_up(fake, seed_rc=4)
        self.assertIn('cannot remove the base image seeder', self.stderr)
        self.assertIn('down or the next up removes it', self.stderr)

    def test_a_failed_seed_stops_before_the_installer_and_removes_the_seeder(self):
        fake = registry_cluster()
        with self.assertRaisesRegex(ValueError, r'base image seed \(production-seed.yml\) failed \(exit 4\) before the installer'):
            self.run_up(fake, seed_rc=4)
        self.assertEqual([e[0] for e in self.events], ['plan', 'seed'])
        self.assertNotIn(SEEDER_SA, fake.objects)
        self.assertNotIn(SEEDER_BINDING, fake.objects)
        self.assertFalse(self.variant.exists())

    def test_a_seeder_up_did_not_create_is_refused_before_the_seed(self):
        fake = registry_cluster()
        fake.add({'kind': 'ServiceAccount', 'metadata': {'name': up.BASE_SEEDER, 'namespace': 'ai-sdlc-production'}})
        with self.assertRaisesRegex(ValueError, 'exists but up did not create it, so it cannot be the base image seeder'):
            self.run_up(fake)
        self.assertEqual([e[0] for e in self.events], ['plan'])
        self.assertIn(SEEDER_SA, fake.objects, 'never deleted')
        self.assertNotIn(SEEDER_BINDING, fake.objects)

    def test_kubeconfig_mode_applies_the_production_namespace_before_the_seed(self):
        fake = registry_cluster()
        code, _ = self.run_up(fake, installerIdentity={'mode': 'kubeconfig'})
        self.assertEqual(code, 0, self.stderr)
        self.assertIn(('apply', 'Namespace', 'ai-sdlc-production'), fake.mutations)
        self.assertLess(fake.mutations.index(('apply', 'Namespace', 'ai-sdlc-production')),
                        fake.mutations.index(('create', 'ServiceAccount', up.BASE_SEEDER)))
        self.assertEqual([e[0] for e in self.events], ['plan', 'seed', 'local', 'role'])

    def test_the_role_runs_as_the_installer_identity_and_its_kubeconfig_is_removed_on_failure(self):
        seen = []
        fake = registry_cluster()
        events = []
        seed = FakeRole(fake, events)

        def bootstrapper(argv):
            if argv[1] == str(up.SEED_PLAYBOOK):
                # Before the installer: no installer token exists yet.
                self.assertEqual(fake.tokens_minted, 0)
                return seed(argv)
            # The role reads the installer's kubeconfig copy (roles/common):
            # the installer identity's, whose token file still exists.
            copy = json.loads((install.state_dir('ai-sdlc-beta') / 'kubeconfig').read_text())
            token_file = Path(copy['users'][0]['user']['tokenFile'])
            seen.append((token_file, token_file.read_text().strip()))
            return completed(returncode=3)

        with patch.object(up, 'run_production_bootstrap', side_effect=bootstrapper), \
                self.assertRaisesRegex(ValueError, r'production bootstrap \(production.yml\) failed \(exit 3\)'):
            self.main(['up', '--config', str(self.write(production=self.BOOTSTRAP))], fake, CopyingInstaller())
        self.assertEqual(len(seen), 1)
        token_file, token = seen[0]
        self.assertEqual(token, FAKE_TOKEN)
        self.assertFalse(token_file.parent.exists())
        self.assertEqual((install.state_dir('ai-sdlc-beta') / 'kubeconfig').read_text(), 'placeholder\n')

    def test_a_failed_role_run_fails_up_after_the_installer(self):
        with self.assertRaisesRegex(ValueError, 'production bootstrap .* failed .exit 2.'):
            self.run_up(role_rc=2)
        self.assertEqual([e[0] for e in self.events], ['plan', 'seed', 'local', 'role'])

    def test_down_keeps_the_variant_and_removes_a_leftover_seeder(self):
        fake = registry_cluster()
        self.assertEqual(self.run_up(fake)[0], 0, self.stderr)
        written = self.variant.read_text()
        fake.release = 'deployed'
        # An interrupted seed left its account behind.
        fake.add(up.seeder_objects(up.load(self.dir / 'ocp.json'), UID)[0][1])
        code, out = self.main(['down', '--config', str(self.dir / 'ocp.json'), '--yes'], fake)
        self.assertEqual(code, 0, self.stderr)
        plan = json.loads(out[:out.index('\n}\n') + 2])
        self.assertTrue(any(str(self.variant.resolve()) in kept for kept in plan['kept']))
        self.assertEqual(plan['baseSeeder'], [{'resource': 'serviceaccounts', 'name': up.BASE_SEEDER,
                                               'namespace': 'ai-sdlc-production'}])
        self.assertNotIn(SEEDER_SA, fake.objects)
        self.assertFalse(install.state_dir('ai-sdlc-beta').exists(), 'down forgets the state directory')
        self.assertEqual(self.variant.read_text(), written, 'down keeps the variant the next up reuses')
        # The next up, on the same cluster, reuses the base the variant names.
        code, _ = self.run_up(fake)
        self.assertEqual(code, 0, self.stderr)
        self.assertEqual(self.role.pushes, 0)
        self.assertEqual(self.events[2][1], str(self.variant.resolve()))

    def test_down_removes_a_leftover_seeder_after_bootstrap_is_dropped(self):
        fake = registry_cluster()
        self.assertEqual(self.run_up(fake)[0], 0, self.stderr)
        config = up.load(self.dir / 'ocp.json')
        for _, item in up.seeder_objects(config, UID):
            fake.add(item)
        # The file no longer selects production.bootstrap.
        code, out = self.main(['down', '--config', str(self.write(production={'exposure': 'route'})), '--yes'], fake)
        self.assertEqual(code, 0, self.stderr)
        plan = json.loads(out[:out.index('\n}\n') + 2])
        self.assertEqual([i['resource'] for i in plan['baseSeeder']],
                         ['rolebindings.rbac.authorization.k8s.io', 'serviceaccounts'])
        self.assertNotIn(SEEDER_SA, fake.objects)
        self.assertNotIn(SEEDER_BINDING, fake.objects)

    # -- the console's production link on the first up (#1217) -------------

    PREDICTED = 'https://rest-villains-ai-sdlc-production.apps.example.net/'

    def module_route(self, name='rest-villains', host=None, admitted=True):
        return route(name, 'ai-sdlc-production', host or name + '-ai-sdlc-production.apps.example.net', name,
                     admitted=admitted, part_of=True)

    def local_production_url(self):
        argv = self.installer.calls[[c[0] for c in self.installer.calls].index('local')]
        return argv[argv.index('--production-url') + 1] if '--production-url' in argv else None

    def test_the_first_up_links_the_predicted_route_and_confirms_it_after_the_role(self):
        code, out = self.run_up(routes=[self.module_route()])
        self.assertEqual(code, 0, self.stderr)
        self.assertEqual(self.local_production_url(), self.PREDICTED)
        report = json.loads(out)
        link = report['production']['consoleLink']
        self.assertEqual((link['source'], link['route'], link['url'], link['confirmed']),
                         ('predicted', 'rest-villains', self.PREDICTED, True))
        self.assertEqual(link['from'], 'the project manifest\'s only delivery module')
        self.assertNotIn('warnings', report)
        self.assertNotIn('rerun up', out)

    def test_a_predicted_route_the_role_did_not_serve_is_a_warning_naming_it(self):
        for routes, state in (((), 'absent'), ((self.module_route(admitted=False),), 'not admitted by a router yet'),
                              ((self.module_route(host='elsewhere.apps.example.net'),), 'skipped: host is not')):
            with self.subTest(state):
                code, out = self.run_up(routes=routes)
                self.assertEqual(code, 0, self.stderr)
                report = json.loads(out)
                self.assertFalse(report['production']['consoleLink']['confirmed'])
                warning = [w for w in report['warnings'] if 'predicted' in w]
                self.assertEqual(len(warning), 1, report.get('warnings'))
                self.assertIn('the production Route rest-villains is ' + state, warning[0])
                self.assertIn(self.PREDICTED, warning[0])

    def test_the_link_precedence(self):
        # install.productionUrl first.
        code, out = self.run_up(install={'productionUrl': 'https://shop.example.net/'})
        self.assertEqual(code, 0, self.stderr)
        self.assertEqual(self.local_production_url(), 'https://shop.example.net/')
        self.assertNotIn('consoleLink', json.loads(out)['production'])
        # Then an admitted Route of the role's shape (here, the same host).
        fake = registry_cluster()
        fake.add(self.module_route(), resource='routes.route.openshift.io')
        code, out = self.run_up(fake)
        self.assertEqual(code, 0, self.stderr)
        self.assertEqual(self.local_production_url(), self.PREDICTED)
        self.assertEqual(json.loads(out)['production']['consoleLink']['source'], 'route')
        # An admitted Route of the predicted module itself still wins over
        # the prediction, even among Routes of other modules.
        fake = registry_cluster()
        for name in ('rest-heroes', 'rest-villains'):
            fake.add(self.module_route(name), resource='routes.route.openshift.io')
        code, out = self.run_up(fake)
        self.assertEqual(code, 0, self.stderr)
        self.assertEqual(self.local_production_url(), self.PREDICTED)
        self.assertEqual(json.loads(out)['production']['consoleLink']['source'], 'route')

    def test_a_lone_admitted_route_of_another_module_does_not_beat_the_prediction(self):
        # #1225: the Route production.bootstrap creates on this up (the
        # project manifest's only module) is the link, not a lone admitted
        # Route of another module.
        fake = registry_cluster()
        fake.add(self.module_route('rest-heroes'), resource='routes.route.openshift.io')
        code, out = self.run_up(fake, routes=[self.module_route()])
        self.assertEqual(code, 0, self.stderr)
        self.assertEqual(self.local_production_url(), self.PREDICTED)
        link = json.loads(out)['production']['consoleLink']
        self.assertEqual((link['source'], link['route'], link['confirmed']),
                         ('predicted', 'rest-villains', True))

    def test_the_predicted_host_is_the_roles_route_host_expression(self):
        # roles/production/tasks/module.yml: the Route host the role sets is
        # ai_sdlc_production_module.name + '-' + ai_sdlc_production_namespace
        # + '.' + ai_sdlc_production_apps_domain; the prediction must render
        # the same host (#1225 drift guard).
        tasks = (install.ROOT / 'deploy/ansible/local-evaluation/roles/production/tasks/module.yml').read_text()
        self.assertIn("ai_sdlc_production_module.name + '-' + ai_sdlc_production_namespace + '.' "
                      '+ ai_sdlc_production_apps_domain', tasks)
        config = up.load(self.write(production=self.BOOTSTRAP))
        predicted = up.predicted_production_link(config)
        self.assertEqual(predicted['host'], 'rest-villains-ai-sdlc-production.apps.example.net')
        self.assertEqual(predicted['url'], self.PREDICTED)

    def test_a_module_the_role_does_not_deploy_is_not_predicted(self):
        # #1225: the manifest's only delivery module is not one of the role's
        # ai_sdlc_production_modules, so up predicts nothing and keeps the
        # old rerun-up reason instead of linking a dead URL.
        outside = copy.deepcopy(self.source)
        outside['delivery']['modules'][0].update(name='rest-fights', deployment='rest-fights')
        (self.dir / 'manifest.json').write_text(json.dumps(outside))
        code, out = self.run_up()
        self.assertEqual(code, 0, self.stderr)
        self.assertIsNone(self.local_production_url())
        link = json.loads(out)['production']['consoleLink']
        self.assertEqual(link['source'], 'none')
        self.assertIn('rerun up to link it', link['reason'])
        # An admitted Route of a role module still links (the pre-#1217 rule).
        fake = registry_cluster()
        fake.add(self.module_route(), resource='routes.route.openshift.io')
        code, out = self.run_up(fake)
        self.assertEqual(code, 0, self.stderr)
        self.assertEqual(self.local_production_url(), self.PREDICTED)
        self.assertEqual(json.loads(out)['production']['consoleLink']['source'], 'route')

    def test_a_link_module_the_role_does_not_deploy_warns_in_the_plan(self):
        # #1225: production.linkModule outside ai_sdlc_production_modules is
        # not predicted either; --plan warns and keeps the old reason.
        production = dict(self.BOOTSTRAP, linkModule='rest-fights')
        code, out = self.run_up(production=production)
        self.assertEqual(code, 0, self.stderr)
        self.assertIsNone(self.local_production_url())
        link = json.loads(out)['production']['consoleLink']
        self.assertEqual(link['source'], 'none')
        self.assertIn('rerun up to link it', link['reason'])
        out = io.StringIO()
        with redirect_stdout(out):
            up.main(['up', '--config', str(self.write(production=production)), '--plan'],
                    runner=None, installer=None)
        plan = json.loads(out.getvalue())
        self.assertNotIn('--production-url', plan['steps'][-1]['run'])
        warning = plan['production']['warning']
        self.assertIn('rest-fights', warning)
        self.assertIn('production.linkModule', warning)
        self.assertIn('ai_sdlc_production_modules', warning)
        self.assertIn('rerun up', plan['production']['consoleLink'])
        # An explicit install.productionUrl is the link: no Route is
        # awaited, so the plan does not warn about one.
        out = io.StringIO()
        with redirect_stdout(out):
            up.main(['up', '--config', str(self.write(production=production,
                                                      install={'productionUrl': 'https://shop.example.net/'})), '--plan'],
                    runner=None, installer=None)
        plan = json.loads(out.getvalue())
        self.assertNotIn('warning', plan['production'])
        self.assertTrue(plan['production']['consoleLink'].startswith('https://shop.example.net/'))

    def test_without_a_deterministic_host_nothing_is_predicted(self):
        two = copy.deepcopy(self.source)
        two['delivery']['modules'].append(dict(two['delivery']['modules'][0], name='rest-heroes'))
        no_domain = copy.deepcopy(self.BOOTSTRAP)
        del no_domain['appsDomain']
        no_bootstrap = {'exposure': 'route', 'appsDomain': 'apps.example.net'}
        for name, production, manifest in (('no apps domain', no_domain, self.source),
                                           ('two modules, no linkModule', self.BOOTSTRAP, two),
                                           ('no bootstrap', no_bootstrap, self.source)):
            with self.subTest(name):
                (self.dir / 'manifest.json').write_text(json.dumps(manifest))
                fake = registry_cluster()
                if 'bootstrap' in production:
                    code, out = self.run_up(fake, production=production)
                    calls = self.installer.calls
                else:
                    installer = Installer()
                    code, out = self.main(['up', '--config', str(self.write(production=production))], fake, installer)
                    calls = installer.calls
                self.assertEqual(code, 0, self.stderr)
                local = calls[[c[0] for c in calls].index('local')]
                self.assertNotIn('--production-url', local)
                link = json.loads(out)['production']['consoleLink']
                self.assertEqual(link['source'], 'none')
                self.assertIn('rerun up to link it', link['reason'])
        # production.linkModule makes the module deterministic again.
        (self.dir / 'manifest.json').write_text(json.dumps(two))
        production = copy.deepcopy(self.BOOTSTRAP)
        production['linkModule'] = 'rest-heroes'
        code, out = self.run_up(production=production, routes=[self.module_route('rest-heroes')])
        self.assertEqual(code, 0, self.stderr)
        self.assertEqual(self.local_production_url(), 'https://rest-heroes-ai-sdlc-production.apps.example.net/')
        link = json.loads(out)['production']['consoleLink']
        self.assertEqual((link['from'], link['confirmed']), ('production.linkModule', True))

    def test_the_plan_names_the_predicted_link(self):
        out = io.StringIO()
        with redirect_stdout(out):
            up.main(['up', '--config', str(self.write(production=self.BOOTSTRAP)), '--plan'], runner=None, installer=None)
        plan = json.loads(out.getvalue())
        run = plan['steps'][-1]['run']
        self.assertEqual(run[run.index('--production-url') + 1], self.PREDICTED)
        self.assertIn('predicted', plan['steps'][-1]['productionUrl'])
        self.assertTrue(plan['production']['consoleLink'].startswith('predicted as --production-url ' + self.PREDICTED))
        self.assertIn('unless an admitted production Route is chosen first', plan['production']['consoleLink'])
        self.assertNotIn('rerun up', plan['production']['consoleLink'])

    # -- #1213 delta audit nits --------------------------------------------

    def test_an_installer_failure_on_an_existing_installation_names_the_reinstall(self):
        fake = registry_cluster()
        self.assertEqual(self.run_up(fake)[0], 0, self.stderr)
        fake.release = 'deployed'
        with self.assertRaisesRegex(ValueError, r'for an existing installation: .*down, then up'):
            self.run_up(fake, local_rc=1)
        self.assertFalse(json.loads(self.variant.read_text()) is None)

    def test_a_variant_of_another_production_namespace_is_named(self):
        other = 'image-registry.openshift-image-registry.svc:5000/old-production'
        self.variant.write_text(json.dumps(dict(self.source, delivery=dict(
            self.source['delivery'], registry=other, baseImage=other + '/superheroes-jvm-base@sha256:' + 'c' * 64))))
        with self.assertRaisesRegex(ValueError, r'variant of another production namespace \(old-production, not '
                                                r'ai-sdlc-production of install.environment\)'):
            up.load(self.write(production=self.BOOTSTRAP))

    def test_without_bootstrap_up_never_runs_the_role(self):
        with patch.object(up, 'run_production_bootstrap') as run:
            code, out = self.main(['up', '--config', str(self.write())], registry_cluster(), Installer())
        self.assertEqual(code, 0)
        run.assert_not_called()
        self.assertNotIn('productionBootstrap', json.loads(out))
        self.assertNotIn('productionSeed', json.loads(out))

    def test_a_missing_ansible_playbook_is_named(self):
        with patch.object(up.shutil, 'which', return_value=None), self.assertRaisesRegex(ValueError, 'ansible-playbook on PATH'):
            up.run_production_bootstrap(['ansible-playbook', 'production.yml'])


class InstallerIdentityTests(Base):
    """#1205: the bootstrap tier as the configured administrator, the
    install tier as the installer service account with a short-lived token."""

    def up(self, fake=None, installer=None, **changes):
        fake, installer = fake or FakeCluster(pipelines_ready=True), installer or CopyingInstaller()
        fake.add({'kind': 'RuntimeClass', 'metadata': {'name': 'kata'}, 'handler': 'kata'})
        changes.setdefault('operators', {'pipelines': {'install': False}, 'sandbox': {'mode': 'existing'}})
        changes['install'] = dict({'deliveryRegistry': {'mode': 'zot'}}, **changes.get('install', {}))
        code, out = self.main(['up', '--config', str(self.write(**changes))], fake, installer)
        self.assertEqual(code, 0)
        self.out = out
        return fake, installer, json.loads(out)

    def admin_kubeconfig(self):
        return str((self.dir / 'kubeconfig').resolve())

    def assert_no_token_leak(self, fake, installer, *texts):
        for argv in fake.calls + installer.calls:
            self.assertFalse(any(FAKE_TOKEN in a for a in argv), argv)
        for text in texts + (getattr(self, 'stderr', ''),):
            self.assertNotIn(FAKE_TOKEN, text)
        # The token's only file was the session's: no other file under the
        # test directory holds it (state directory, kubeconfig copy).
        for path in self.dir.rglob('*'):
            if path.is_file():
                self.assertNotIn(FAKE_TOKEN, path.read_text(errors='replace'), path)

    def test_bootstrap_as_administrator_then_the_installer_as_the_service_account(self):
        fake, installer, report = self.up()
        admin = self.admin_kubeconfig()
        local = installer.calls[-1]
        session = local[local.index('--kubeconfig') + 1]
        self.assertNotEqual(session, admin)
        self.assertTrue(Path(session).parent.name.startswith('ai-sdlc-installer-'))
        self.assertEqual(local[local.index('--context') + 1], 'admin')
        self.assertEqual(local[local.index('--admin-user') + 1], 'system:serviceaccount:ai-sdlc-system:ai-sdlc-installer')
        # The offline validation names the same exemption.
        plan = installer.calls[0]
        self.assertEqual(plan[0], 'plan')
        self.assertEqual(plan[plan.index('--admin-user') + 1], 'system:serviceaccount:ai-sdlc-system:ai-sdlc-installer')
        # Every bootstrap change and the token request: the administrator.
        # The installer's only calls that look like changes are the guard
        # checks' server-side dry runs.
        for call in fake.calls:
            if call[0] == 'kubectl' and call[7] in ('create', 'patch', 'replace', 'delete'):
                self.assertEqual(call[2], session if '--dry-run=server' in call else admin, call[7:9])
        # Before the installer: every guard policy denied the installer's
        # dry run, three consecutive times (just created).
        checked = [policy for _, _, policy in up.installer_identity.guard_checks()]
        self.assertEqual(set(checked), set(up.installer_identity.GUARD_POLICIES))
        self.assertEqual(fake.dry_runs, checked * up.ADMIN_GROUP_CONFIRMATIONS)
        self.assertEqual(fake.tokens_minted, 1)
        # Every binding in effect, checked as the service account, three
        # times each for just created bindings.
        config = up.load(self.write())
        checks = [c[9:] for c in fake.calls if c[7:9] == ['auth', 'can-i'] and c[2] == session]
        expected = [check for check, _ in up.access_checks(config, report['installerIdentity'])]
        self.assertEqual(checks, expected * up.ADMIN_GROUP_CONFIRMATIONS)
        # #1248: TYPE/NAME is how kubectl auth can-i reads 'pods/portforward';
        # the subresource goes as --subresource.
        self.assertIn(['create', 'pods', '--subresource', 'portforward', '-n', 'openshift-image-registry'], expected)
        for key, namespace, _, rules in up.installer_identity.EXTERNAL_ROLES:
            resource, _, sub = rules[-1][1][0].partition('/')
            mine = [c for c in expected if c[-1] == namespace and c[1].split('/')[0] == resource]
            if sub:
                self.assertTrue(mine, key)
                self.assertNotIn(resource + '/' + sub, [arg for c in expected for arg in c], key)
                for check in mine:
                    self.assertIn(['--subresource', sub], [check[i:i + 2] for i in range(len(check))], key)
        self.assertIn(['create', 'configmaps', '-n', 'ai-sdlc-production'], expected)
        self.assertIn(['create', 'secrets', '-n', 'ai-sdlc-ci'], expected)
        prepared = sorted(i['metadata']['name'] for i in up.prepared_namespace_objects(config))
        self.assertEqual(report['installerIdentity'], dict({k: 'created' for k in up.identity_objects(config)},
                                                           namespaces={n: 'created' for n in prepared}))
        # The prepared namespaces: the installation's (cluster UID, never
        # up's created-by marker), Helm's adoptable, production unowned.
        for name in prepared:
            namespace = fake.find('namespaces', name)
            annotations = namespace['metadata'].get('annotations') or {}
            self.assertNotIn(up.CREATED_BY_ANNOTATION, annotations, name)
            self.assertFalse(up.is_up_owned(namespace, UID, 'ai-sdlc-beta'))
            if name == 'ai-sdlc-production':
                self.assertNotIn(up.OWNER_ANNOTATION, annotations)
            else:
                self.assertTrue(up.installer_owned(namespace, UID), name)
        self.assertEqual(fake.find('namespaces', 'ai-sdlc-verifiers')['metadata']['labels']['app.kubernetes.io/managed-by'],
                         'Helm')
        self.assertLess(fake.mutations.index(('create', 'Namespace', 'ai-sdlc-ci')),
                        fake.mutations.index(('create', 'RoleBinding', 'ai-sdlc-installer')))
        self.assertEqual(report['installedBy'], {'mode': 'serviceaccount',
                                                 'username': 'system:serviceaccount:ai-sdlc-system:ai-sdlc-installer'})
        for _, (resource, item) in up.installer_identity_objects(up.load(self.write()), UID).items():
            current = fake.find(resource, item['metadata']['name'], item['metadata'].get('namespace', ''))
            self.assertTrue(up.is_up_owned(current, UID, 'ai-sdlc-beta'), resource)
        binding = fake.find('clusterrolebindings.rbac.authorization.k8s.io', 'ai-sdlc-installer')
        self.assertEqual(binding['subjects'], [{'kind': 'ServiceAccount', 'name': 'ai-sdlc-installer',
                                                'namespace': 'ai-sdlc-system'}])
        self.assertEqual(binding['roleRef']['name'], 'ai-sdlc-installer')

    def test_the_private_kubeconfig_is_0600_names_the_token_by_file_and_is_removed(self):
        fake, installer, _ = self.up()
        seen = installer.seen
        self.assertEqual((seen['kubeconfigMode'], seen['directoryMode'], seen['tokenMode']), (0o600, 0o700, 0o600))
        self.assertEqual(seen['token'].strip(), FAKE_TOKEN)
        document = seen['document']
        self.assertEqual(document['current-context'], 'admin')
        self.assertEqual(document['contexts'], [{'name': 'admin', 'context': {'cluster': 'ai-sdlc-installer',
                                                                             'user': 'ai-sdlc-installer'}}])
        self.assertEqual(document['clusters'][0]['cluster'], {'server': FAKE_SERVER,
                                                               'certificate-authority-data': 'Q0EtREFUQQ=='})
        self.assertEqual(set(document['users'][0]['user']), {'tokenFile'}, 'the token is never inline')
        self.assertFalse(seen['kubeconfig'].parent.exists(), 'the private directory is removed on exit')
        # The installer's state copy is the configured kubeconfig again.
        state = install.state_dir('ai-sdlc-beta')
        self.assertEqual((state / 'kubeconfig').read_text(), 'placeholder\n')
        self.assertEqual((state / 'kubeconfig').stat().st_mode & 0o777, 0o600)
        self.assert_no_token_leak(fake, installer, self.out)

    def test_the_private_kubeconfig_is_removed_when_the_installer_fails(self):
        fake, installer = FakeCluster(pipelines_ready=True), CopyingInstaller(local_rc=2)
        with self.assertRaisesRegex(ValueError, r'./install.sh local failed \(exit 2\)'):
            self.up(fake, installer)
        self.assertIsNotNone(installer.seen)
        self.assertFalse(installer.seen['kubeconfig'].parent.exists())
        self.assertEqual((install.state_dir('ai-sdlc-beta') / 'kubeconfig').read_text(), 'placeholder\n')
        self.assert_no_token_leak(fake, installer)

    def test_a_token_request_failure_stops_before_the_installer_and_names_no_token(self):
        fake, installer = FakeCluster(pipelines_ready=True), CopyingInstaller()
        fake.token_error = 'Error from server (Forbidden): serviceaccounts "ai-sdlc-installer" is forbidden'
        with self.assertRaisesRegex(ValueError, 'Cannot mint a token for system:serviceaccount:ai-sdlc-system:'
                                                'ai-sdlc-installer with the TokenRequest API .*Forbidden'):
            self.up(fake, installer)
        self.assertEqual([c[0] for c in installer.calls], ['plan'])
        self.assertEqual(list(Path(tempfile.gettempdir()).glob('ai-sdlc-installer-*')), [])

    def test_the_rbac_wait_tolerates_a_stale_api_server_and_times_out(self):
        fake = FakeCluster(pipelines_ready=True)
        fake.can_i = ['yes', 'no', 'yes', 'yes', 'yes']
        _, installer, _ = self.up(fake)
        self.assertEqual(installer.calls[-1][0], 'local')
        fake = FakeCluster(pipelines_ready=True)
        fake.can_i = ['no']
        installer = CopyingInstaller()
        with self.assertRaisesRegex(ValueError, "Timed out .* the installer identity's roles and guard policies to take effect"):
            self.up(fake, installer)
        self.assertEqual([c[0] for c in installer.calls], ['plan'])
        # A guard policy that does not deny yet (an API server whose policy
        # cache lags) restarts the streak; one that never does stops up
        # before the installer.
        fake = FakeCluster(pipelines_ready=True)
        fake.guard_effective = [True, False] + [True] * 20
        _, installer, _ = self.up(fake)
        self.assertEqual(installer.calls[-1][0], 'local')
        self.assertGreater(len(fake.dry_runs), len(up.installer_identity.guard_checks()) * up.ADMIN_GROUP_CONFIRMATIONS)
        fake = FakeCluster(pipelines_ready=True)
        fake.guard_effective = [False]
        installer = CopyingInstaller()
        with self.assertRaisesRegex(ValueError, 'guard policy ai-sdlc-installer-guard-namespaces does not deny the installer yet'):
            self.up(fake, installer)
        self.assertEqual([c[0] for c in installer.calls], ['plan'])

    def test_rerun_keeps_the_owned_identity_and_updates_drifted_rules(self):
        fake, installer, _ = self.up()
        role = fake.find('clusterroles.rbac.authorization.k8s.io', 'ai-sdlc-installer')
        role['rules'] = [{'apiGroups': ['*'], 'resources': ['*'], 'verbs': ['*']}]
        role['metadata']['resourceVersion'] = '7'
        fake.mutations.clear()
        _, _, report = self.up(fake)
        self.assertEqual(report['installerIdentity']['clusterRole'], 'updated (rules)')
        self.assertEqual(report['installerIdentity']['serviceAccount'], 'present')
        self.assertIn(('replace', 'ClusterRole', 'ai-sdlc-installer'), fake.mutations)
        replaced = next(c for c in fake.calls if c[7:8] == ['replace'])
        self.assertEqual(replaced[2], self.admin_kubeconfig())
        role = fake.find('clusterroles.rbac.authorization.k8s.io', 'ai-sdlc-installer')
        self.assertEqual(role['rules'], up.identity_objects(up.load(self.write()))['clusterRole'][1]['rules'])
        self.assertEqual(role['metadata']['resourceVersion'], '7')
        self.assertEqual(fake.tokens_minted, 2, 'a token per run')

    def test_a_namespace_that_is_not_the_installations_is_refused_before_any_change(self):
        fake = FakeCluster(pipelines_ready=True)
        fake.add({'kind': 'Namespace', 'metadata': {'name': 'ai-sdlc-dependencies', 'annotations': {up.OWNER_ANNOTATION: 'other'}}})
        with self.assertRaisesRegex(ValueError, 'Namespace ai-sdlc-dependencies exists but is not this installation.*'
                                                'Nothing was changed'):
            self.up(fake)
        self.assertEqual(fake.mutations, [])
        # This installation's namespaces (an earlier install's) are kept as they are.
        fake = FakeCluster(pipelines_ready=True)
        fake.add({'kind': 'Namespace', 'metadata': {'name': 'ai-sdlc-ci', 'annotations': {up.OWNER_ANNOTATION: UID}}})
        fake.add({'kind': 'Namespace', 'metadata': {'name': 'ai-sdlc-executors', 'annotations': {
            'meta.helm.sh/release-name': 'ai-sdlc', 'meta.helm.sh/release-namespace': 'ai-sdlc-runtime'}}})
        fake.add({'kind': 'Namespace', 'metadata': {'name': 'ai-sdlc-production', 'labels': {'team': 'x'}}})
        _, _, report = self.up(fake)
        self.assertEqual({k: v for k, v in report['installerIdentity']['namespaces'].items() if v.startswith('present')},
                         {'ai-sdlc-ci': 'present (pod security labels aligned: pod-security.kubernetes.io/audit, '
                                        'pod-security.kubernetes.io/enforce, pod-security.kubernetes.io/enforce-version, '
                                        'pod-security.kubernetes.io/warn)',
                          'ai-sdlc-executors': 'present',
                          'ai-sdlc-production': 'present (pod security labels aligned: pod-security.kubernetes.io/audit, '
                                                'pod-security.kubernetes.io/warn)'})
        # Only warn and audit change (#1251): an operator's enforce choice is kept.
        labels = fake.find('namespaces', 'ai-sdlc-production')['metadata']['labels']
        self.assertEqual(labels['team'], 'x')
        self.assertEqual({k: v for k, v in labels.items() if k.startswith('pod-security')},
                         {'pod-security.kubernetes.io/warn': 'restricted', 'pod-security.kubernetes.io/audit': 'restricted'})
        fake = FakeCluster(pipelines_ready=True)
        fake.add({'kind': 'Namespace', 'metadata': {'name': 'ai-sdlc-production', 'labels': {
            'pod-security.kubernetes.io/enforce': 'baseline', 'pod-security.kubernetes.io/warn': 'baseline'}}})
        _, _, report = self.up(fake)
        labels = fake.find('namespaces', 'ai-sdlc-production')['metadata']['labels']
        self.assertEqual(labels['pod-security.kubernetes.io/enforce'], 'baseline', 'never tightened silently')
        self.assertEqual(labels['pod-security.kubernetes.io/warn'], 'restricted')

    def test_a_namespace_prepared_by_an_earlier_up_is_not_a_foreign_installation(self):
        fake = FakeCluster(pipelines_ready=True)
        config = up.load(self.write())
        prepared = next(i for i in up.prepared_namespace_objects(config, UID) if i['metadata']['name'] == 'ai-sdlc-runtime')
        fake.add(prepared)
        cluster = up.Cluster(config, {'kubectl': 'kubectl', 'helm': 'helm'}, fake, fake.sleep, fake.clock)
        self.assertFalse(up.foreign_installation(cluster, UID))
        self.assertTrue(up.foreign_installation(cluster, 'another-cluster'))
        fake.add({'kind': 'Namespace', 'metadata': {'name': 'ai-sdlc-runtime', 'annotations': {up.OWNER_ANNOTATION: UID}}})
        self.assertTrue(up.foreign_installation(cluster, UID), 'only up\'s preparation is excused')

    def test_every_server_side_applied_namespace_is_prepared_with_its_pod_security_labels(self):
        # #1251, drift-proof: each Namespace the installer applies server-side
        # with Pod Security labels, rendered from its own source.
        import vulnerability_intake_install
        intake = Path(vulnerability_intake_install.DESIRED, 'namespace.yaml').read_text()
        sources = {'ai-sdlc-vuln-intake': intake, 'ai-sdlc-production': None}
        config = up.load(self.write())
        prepared = {i['metadata']['name']: i for i in up.prepared_namespace_objects(config, UID)}
        psa = lambda labels: {k: v for k, v in labels.items() if k.partition('/')[0] == PSA_DOMAIN}
        for name, text in sources.items():
            with self.subTest(name):
                expected = (dict(line.strip().split(': ', 1) for line in text.splitlines()
                                 if line.strip().partition('/')[0] == PSA_DOMAIN)
                            if text else psa(up.install.PRODUCTION_NAMESPACE_LABELS))
                self.assertEqual(psa(prepared[name]['metadata']['labels']), expected)

    def test_the_ci_namespace_is_prepared_with_the_catalog_pod_security_labels(self):
        # #1251: created without them, OpenShift's label synchronizer takes
        # warn and audit and the installer's server-side apply conflicts.
        import tekton_ci_install
        raw, _ = tekton_ci_install.ci_manifests('openshift', **tekton_ci_install.openshift_options(
            'kata', None, None, ['ai-sdlc-admins'], ['system:serviceaccount:ai-sdlc-system:ai-sdlc-installer']))
        catalog = [line.strip().split(': ', 1) for line in raw['namespace.yaml'].decode().splitlines()
                   if line.strip().partition('/')[0] == PSA_DOMAIN]
        config = up.load(self.write())
        ci = next(i for i in up.prepared_namespace_objects(config, UID) if i['metadata']['name'] == 'ai-sdlc-ci')
        self.assertEqual({k: v for k, v in ci['metadata']['labels'].items() if k.partition('/')[0] == PSA_DOMAIN},
                         dict(catalog))

    def test_a_prepared_ci_namespace_synchronized_to_baseline_is_aligned_by_the_administrator(self):
        fake = FakeCluster(pipelines_ready=True)
        config = up.load(self.write())
        for item in up.prepared_namespace_objects(config, UID):
            item = copy.deepcopy(item)
            if item['metadata']['name'] == 'ai-sdlc-ci':
                for key in ('pod-security.kubernetes.io/warn', 'pod-security.kubernetes.io/audit'):
                    item['metadata']['labels'][key] = 'baseline'
            fake.add(item)
        _, _, report = self.up(fake)
        state = report['installerIdentity']['namespaces']['ai-sdlc-ci']
        self.assertIn('pod security labels aligned', state)
        labels = fake.find('namespaces', 'ai-sdlc-ci')['metadata']['labels']
        self.assertEqual((labels['pod-security.kubernetes.io/warn'], labels['pod-security.kubernetes.io/audit']),
                         ('restricted', 'restricted'))
        self.assertEqual(report['installerIdentity']['namespaces']['ai-sdlc-runtime'], 'present')

    def test_forced_label_sync_is_refused_and_a_replaced_namespace_is_not_patched(self):
        for case in ('forced', 'replaced', 'synchronized', 'unlabelled'):
            with self.subTest(case):
                fake = FakeCluster(pipelines_ready=True)
                config = up.load(self.write())
                for item in up.prepared_namespace_objects(config, UID):
                    item = copy.deepcopy(item)
                    if item['metadata']['name'] == 'ai-sdlc-ci':
                        item['metadata']['labels']['pod-security.kubernetes.io/warn'] = 'baseline'
                        item['metadata'].update(resourceVersion='5', uid='ci-1')
                        if case == 'forced':
                            item['metadata']['labels'][up.PSA_LABEL_SYNC] = 'true'
                        if case == 'unlabelled':
                            del item['metadata']['labels']
                    fake.add(item)
                real = up.ensure_installer_identity

                def meanwhile(cluster, planned):
                    ns = fake.find('namespaces', 'ai-sdlc-ci')['metadata']
                    if case == 'replaced':
                        ns.update(uid='ci-2', resourceVersion='9')
                    if case == 'synchronized':
                        ns['resourceVersion'] = '6'  # a controller's update
                    return real(cluster, planned)
                up.ensure_installer_identity = meanwhile
                try:
                    if case in ('forced', 'replaced'):
                        with self.assertRaisesRegex(ValueError, 'podSecurityLabelSync=true' if case == 'forced'
                                                    else 'deleted or replaced since up read it'):
                            self.up(fake)
                        labels = fake.find('namespaces', 'ai-sdlc-ci')['metadata']['labels']
                        self.assertEqual(labels['pod-security.kubernetes.io/warn'], 'baseline')
                    else:
                        _, _, report = self.up(fake)
                        self.assertIn('aligned', report['installerIdentity']['namespaces']['ai-sdlc-ci'])
                        labels = fake.find('namespaces', 'ai-sdlc-ci')['metadata']['labels']
                        self.assertEqual(labels['pod-security.kubernetes.io/warn'], 'restricted')
                finally:
                    up.ensure_installer_identity = real

    def test_an_identity_object_up_did_not_create_is_refused_before_any_change(self):
        for kind, name, namespace in (('Namespace', 'ai-sdlc-system', None), ('ServiceAccount', 'ai-sdlc-installer', 'ai-sdlc-system'),
                                      ('ClusterRoleBinding', 'ai-sdlc-installer', None)):
            with self.subTest(kind):
                fake = FakeCluster(pipelines_ready=True)
                fake.add({'kind': kind, 'metadata': dict({'name': name}, **({'namespace': namespace} if namespace else {}))})
                with self.assertRaisesRegex(ValueError, kind + ' .*exists but up did not create it.*Nothing was changed'):
                    self.up(fake)
                self.assertEqual(fake.mutations, [])

    def test_kubeconfig_mode_runs_everything_as_the_configured_identity(self):
        fake, installer, report = self.up(installerIdentity={'mode': 'kubeconfig'})
        local = installer.calls[-1]
        self.assertEqual(local[local.index('--kubeconfig') + 1], self.admin_kubeconfig())
        self.assertNotIn('--admin-user', local)
        self.assertEqual(fake.tokens_minted, 0)
        self.assertEqual(without_identity(fake.mutations), fake.mutations)
        self.assertNotIn('installerIdentity', report)
        self.assertEqual(report['installedBy'], {'mode': 'kubeconfig', 'context': 'admin', 'username': 'alice'})

    def test_the_ownership_record_names_the_installing_identity_and_status_reports_it(self):
        fake, installer, _ = self.up()
        marker = json.loads((install.state_dir('ai-sdlc-beta') / openshift_install.MARKER).read_text())
        self.assertEqual(marker['installedBy'], {'mode': 'serviceaccount',
                                                 'username': 'system:serviceaccount:ai-sdlc-system:ai-sdlc-installer'})
        self.assertEqual({k: marker[k] for k in ('cluster', 'platform', 'context', 'clusterUID')},
                         {'cluster': 'ai-sdlc-beta', 'platform': 'openshift', 'context': 'admin', 'clusterUID': UID})
        code, out = self.main(['status', '--config', str(self.write(
            operators={'pipelines': {'install': False}, 'sandbox': {'mode': 'existing'}}))], fake)
        identity = json.loads(out)['installerIdentity']
        self.assertEqual(identity['mode'], 'serviceaccount')
        self.assertEqual(identity['installedBy'], marker['installedBy'])
        self.assertEqual(set(identity['objects'].values()), {'present'})
        # status is read-only and mints no token.
        self.assertEqual(fake.tokens_minted, 1)

    def test_the_installer_accepts_its_record_with_the_installing_identity(self):
        state = install.state_dir('ai-sdlc-beta')
        state.mkdir(parents=True)
        (state / openshift_install.MARKER).write_text(json.dumps({
            'cluster': 'ai-sdlc-beta', 'platform': 'openshift', 'context': 'admin', 'clusterUID': UID,
            'installedBy': {'mode': 'serviceaccount', 'username': 'system:serviceaccount:ai-sdlc-system:ai-sdlc-installer'}}))
        def fake(command, **kwargs):
            return completed(UID if 'kube-system' in command else 'v1\nsecurity.openshift.io/v1\n')
        args = SimpleNamespace(kubeconfig=str(self.dir / 'kubeconfig'), context='admin', cluster='ai-sdlc-beta', command='local')
        _, _, uid, created = openshift_install.connect(fake, {'kubectl': 'kubectl'}, state, args)
        self.assertEqual((uid, created), (UID, False))
        (state / openshift_install.MARKER).write_text(json.dumps({
            'cluster': 'ai-sdlc-beta', 'platform': 'openshift', 'context': 'other', 'clusterUID': UID,
            'installedBy': {'mode': 'kubeconfig'}}))
        with self.assertRaisesRegex(ValueError, 'different OpenShift cluster or context'):
            openshift_install.connect(fake, {'kubectl': 'kubectl'}, state, args)

    def test_down_removes_the_installation_as_the_service_account_and_the_identity_last(self):
        fake, _, _ = self.up()
        path = str(self.write(operators={'pipelines': {'install': False}, 'sandbox': {'mode': 'existing'}}))
        fake.release = 'deployed'
        fake.add({'kind': 'Namespace', 'metadata': {'name': 'ai-sdlc-runtime', 'annotations': {up.OWNER_ANNOTATION: UID}}})
        code, out = self.main(['down', '--config', path, '--plan'], fake)
        plan = json.loads(out)
        username = 'system:serviceaccount:ai-sdlc-system:ai-sdlc-installer'
        self.assertEqual(plan['identities'], {'helmRelease': username, 'clusterScoped': username, 'namespaces': username,
                                              'operators': 'admin', 'adminGroups': 'admin', 'installerIdentity': 'admin (last)'})
        objects = up.identity_objects(up.load(path))
        order = up.installer_identity.teardown_order(objects)
        self.assertEqual([i['name'] for i in plan['installerIdentity']], [objects[k][1]['metadata']['name'] for k in order])
        self.assertEqual([objects[k][1]['kind'] for k in order][:2], ['ClusterRoleBinding', 'RoleBinding'])
        kinds = [objects[k][1]['kind'] for k in order]
        guards = len(up.installer_identity.GUARD_POLICIES)
        self.assertEqual(guards, 6)
        # The guard policies go only after the identity holds nothing.
        self.assertEqual(kinds[kinds.index('ServiceAccount') - 1:],
                         ['ClusterRole', 'ServiceAccount'] + ['ValidatingAdmissionPolicyBinding'] * guards
                         + ['ValidatingAdmissionPolicy'] * guards + ['Namespace'])
        self.assertEqual(fake.tokens_minted, 1, '--plan mints no token')
        fake.calls.clear()
        fake.kubeconfigs.clear()
        fake.mutations.clear()
        code, out = self.main(['down', '--config', path, '--yes'], fake)
        self.assertEqual(code, 0)
        result = json.loads(out.split('\n}\n', 1)[1])
        self.assertEqual(result['removedAs'], username)
        admin = self.admin_kubeconfig()
        uninstall = next(c for c in fake.calls if c[0] == 'helm' and c[5] == 'uninstall')
        # Helm 4's default watcher lists each kind cluster-wide; the legacy
        # wait reads only the release's objects.
        self.assertIn('--wait=legacy', uninstall)
        self.assertNotIn('--wait', uninstall)
        self.assertNotEqual(uninstall[2], admin)
        self.assertTrue(Path(uninstall[2]).parent.name.startswith('ai-sdlc-installer-'))
        self.assertFalse(Path(uninstall[2]).parent.exists())
        # The service account deletes the installation's namespaces, the
        # prepared ones included, never production.
        # (The fake's helm uninstall removes the Helm-annotated ones.)
        deleted = {c[9]: c[2] for c in fake.calls if c[7:9] == ['delete', 'namespace']}
        self.assertEqual(set(deleted.values()), {uninstall[2]})
        self.assertGreaterEqual(set(deleted), {'ai-sdlc-runtime', 'ai-sdlc-ci', 'ai-sdlc-netcheck', 'ai-sdlc-vuln-intake'})
        for name in up.installer_identity.INSTALLATION_NAMESPACES:
            self.assertIsNone(fake.find('namespaces', name), name)
        self.assertFalse([c for c in fake.calls if c[7:10] == ['delete', 'namespace', 'ai-sdlc-production']])
        self.assertIsNotNone(fake.find('namespaces', 'ai-sdlc-production'))
        # The administrator: the Group, then the identity, in order, last.
        tail = fake.mutations[-(len(order) + 1):]
        self.assertEqual(tail, [('delete', up.GROUP, 'ai-sdlc-admins')]
                         + [('delete', objects[k][0], objects[k][1]['metadata']['name']) for k in order])
        for call in fake.calls:
            if call[0] == 'kubectl' and call[7] == 'delete' and any(n in call for n in IDENTITY_NAMES | {'ai-sdlc-admins'}) \
                    or '/apis/user.openshift.io/v1/groups/ai-sdlc-admins' in call:
                self.assertEqual(call[2], admin, call)
        self.assertIsNone(fake.find('serviceaccounts', 'ai-sdlc-installer', 'ai-sdlc-system'))
        self.assert_no_token_leak(fake, Installer(), out)

    def test_down_closes_the_installer_session_before_the_administrator_steps(self):
        fake, _, _ = self.up()
        fake.release = 'deployed'
        path = str(self.write(operators={'pipelines': {'install': False}, 'sandbox': {'mode': 'existing'}}))
        seen = []
        original = up.down_bootstrap

        def bootstrap(config, cluster, plan, namespaces, removed_as=None):
            uninstall = next(c for c in fake.calls if c[0] == 'helm' and c[5] == 'uninstall')
            seen.append((Path(uninstall[2]).parent.exists(), removed_as, len(fake.calls)))
            return original(config, cluster, plan, namespaces, removed_as)

        with patch.object(up, 'down_bootstrap', side_effect=bootstrap):
            code, out = self.main(['down', '--config', path, '--yes'], fake)
        self.assertEqual(code, 0)
        self.assertEqual(seen[0][:2], (False, 'system:serviceaccount:ai-sdlc-system:ai-sdlc-installer'))
        # Every call after the session closed is the administrator's.
        for call in fake.calls[seen[0][2]:]:
            self.assertEqual(call[2], self.admin_kubeconfig(), call)

    def test_sigterm_and_sighup_end_the_run_through_the_cleanup(self):
        import signal
        for number in (signal.SIGTERM, signal.SIGHUP):
            with self.subTest(number):
                class Killed(CopyingInstaller):
                    def __call__(self, argv, capture=False):
                        result = super().__call__(argv, capture)
                        if argv[0] == 'local':
                            os.kill(os.getpid(), number)
                        return result

                before = signal.getsignal(number)
                installer = Killed()
                fake = FakeCluster(pipelines_ready=True)
                fake.add({'kind': 'RuntimeClass', 'metadata': {'name': 'kata'}, 'handler': 'kata'})
                with self.assertRaises(SystemExit) as raised:
                    self.main(['up', '--config', str(self.write(
                        operators={'pipelines': {'install': False}, 'sandbox': {'mode': 'existing'}},
                        install={'deliveryRegistry': {'mode': 'zot'}}))], fake, installer)
                self.assertEqual(raised.exception.code, 128 + number)
                self.assertFalse(installer.seen['kubeconfig'].parent.exists())
                self.assertEqual((install.state_dir('ai-sdlc-beta') / 'kubeconfig').read_text(), 'placeholder\n')
                self.assertEqual(signal.getsignal(number), before, 'the previous handler is restored')

    def test_a_failed_restore_does_not_mask_the_installer_failure(self):
        fake = FakeCluster(pipelines_ready=True)
        fake.add({'kind': 'RuntimeClass', 'metadata': {'name': 'kata'}, 'handler': 'kata'})
        with patch.object(up, 'restore_state_kubeconfig', side_effect=OSError('disk full')), \
                self.assertRaisesRegex(ValueError, r'./install.sh local failed \(exit 4\)'):
            self.main(['up', '--config', str(self.write(
                operators={'pipelines': {'install': False}, 'sandbox': {'mode': 'existing'}},
                install={'deliveryRegistry': {'mode': 'zot'}}))], fake, CopyingInstaller(local_rc=4))
        self.assertIn('cannot restore the installer state kubeconfig', self.stderr)
        self.assertIn('disk full', self.stderr)

    def test_a_signal_while_restoring_never_replaces_the_installer_failure(self):
        import signal
        fake = FakeCluster(pipelines_ready=True)
        fake.add({'kind': 'RuntimeClass', 'metadata': {'name': 'kata'}, 'handler': 'kata'})
        original = up.restore_state_kubeconfig

        def interrupted(config):
            os.kill(os.getpid(), signal.SIGTERM)
            original(config)

        before = signal.getsignal(signal.SIGTERM)
        with patch.object(up, 'restore_state_kubeconfig', side_effect=interrupted), \
                self.assertRaisesRegex(ValueError, r'./install.sh local failed \(exit 4\)'):
            self.main(['up', '--config', str(self.write(
                operators={'pipelines': {'install': False}, 'sandbox': {'mode': 'existing'}},
                install={'deliveryRegistry': {'mode': 'zot'}}))], fake, CopyingInstaller(local_rc=4))
        self.assertIn('signal %d received while restoring' % signal.SIGTERM, self.stderr)
        # The restore itself completed, and the handlers are main()'s again.
        self.assertEqual((install.state_dir('ai-sdlc-beta') / 'kubeconfig').read_text(), 'placeholder\n')
        self.assertEqual(signal.getsignal(signal.SIGTERM), before)
        # After a successful install, a signal during the restore ends the
        # run once the restore is done.
        fake = FakeCluster(pipelines_ready=True)
        fake.add({'kind': 'RuntimeClass', 'metadata': {'name': 'kata'}, 'handler': 'kata'})
        with patch.object(up, 'restore_state_kubeconfig', side_effect=interrupted), self.assertRaises(SystemExit) as raised:
            self.main(['up', '--config', str(self.write(
                operators={'pipelines': {'install': False}, 'sandbox': {'mode': 'existing'}},
                install={'deliveryRegistry': {'mode': 'zot'}}))], fake, CopyingInstaller())
        self.assertEqual(raised.exception.code, 128 + signal.SIGTERM)
        self.assertEqual((install.state_dir('ai-sdlc-beta') / 'kubeconfig').read_text(), 'placeholder\n')

    def test_the_bootstrap_tier_patches_tektonconfig_and_aligns_the_verifier_mcs(self):
        """The installer holds neither TektonConfig patch nor the namespace
        security keys: the administrator applies both before it runs."""
        fake = FakeCluster(pipelines_ready=True)
        fake.mcs = {'ai-sdlc-ci': 's0:c26,c10', 'ai-sdlc-verifiers': 's0:c27,c4'}
        fake.add({'kind': 'TektonConfig', 'metadata': {'name': 'config'}, 'spec': {}}, resource='tektonconfig.operator.tekton.dev')
        # The reviewed configuration is missing until the TektonConfig patch.
        def gaps(*args, **kwargs):
            patched = ('patch', 'tektonconfig.operator.tekton.dev', 'config') in fake.mutations
            return [] if patched else ['configuration feature-flags enable-api-fields']

        installer = CopyingInstaller()
        with patch.object(up.tekton_ci_install, 'openshift_pipelines_gaps', side_effect=gaps), \
                patch.object(up.tekton_ci_install.time, 'sleep'):
            fake.add({'kind': 'RuntimeClass', 'metadata': {'name': 'kata'}, 'handler': 'kata'})
            code, out = self.main_unpatched_gaps(['up', '--config', str(self.write(
                operators={'pipelines': {'install': False}, 'sandbox': {'mode': 'existing'}},
                install={'deliveryRegistry': {'mode': 'zot'}}))], fake, installer)
        self.assertEqual(code, 0)
        admin = self.admin_kubeconfig()
        patches = {tuple(c[8:10]): c[2] for c in fake.calls if c[7:8] == ['patch'] and '--dry-run=server' not in c}
        self.assertEqual(patches, {('tektonconfig.operator.tekton.dev', 'config'): admin, ('namespace', 'ai-sdlc-verifiers'): admin})
        self.assertEqual(fake.find('namespaces', 'ai-sdlc-verifiers')['metadata']['annotations']['openshift.io/sa.scc.mcs'],
                         's0:c26,c10')
        report = json.loads(out)
        local = installer.calls[-1]
        self.assertNotIn('--configure-openshift-pipelines', local)
        # Both before the installer's session.
        mint = next(i for i, c in enumerate(fake.calls) if c[7:9] == ['create', 'token'])
        self.assertLess(max(i for i, c in enumerate(fake.calls) if c[7:8] == ['patch'] and '--dry-run=server' not in c), mint)
        del report

    def main_unpatched_gaps(self, argv, fake, installer):
        out, err = io.StringIO(), io.StringIO()
        try:
            with patch.object(up.tekton_ci_install, 'observe_openshift', fake.observe), redirect_stdout(out), redirect_stderr(err):
                code = up.main(argv, binaries={'kubectl': 'kubectl', 'helm': 'helm'}, runner=fake, installer=installer,
                               sleep=fake.sleep, clock=fake.clock)
        finally:
            self.stderr = err.getvalue()
        return code, out.getvalue()

    def test_a_changed_environment_removes_the_previous_production_binding(self):
        fake, _, _ = self.up()
        rb, role = 'rolebindings.rbac.authorization.k8s.io', 'roles.rbac.authorization.k8s.io'
        self.assertIsNotNone(fake.find(rb, 'ai-sdlc-installer', 'ai-sdlc-production'))
        # Someone else's RoleBinding of that name elsewhere is never touched.
        fake.add({'kind': 'RoleBinding', 'metadata': {'name': 'ai-sdlc-installer', 'namespace': 'team',
                                                      'labels': {up.UP_LABEL: up.UP_LABEL_VALUE}}})
        fake.add({'kind': 'Namespace', 'metadata': {'name': 'shop-production'}})
        fake.mutations.clear()
        _, _, report = self.up(fake, install={'environment': 'shop-production'})
        self.assertEqual(report['installerIdentity']['roleBinding:shop-production'], 'created')
        self.assertEqual(set(report['installerIdentity']['staleRemoved'].values()), {'deleted'})
        for resource, name in ((rb, 'ai-sdlc-installer'), (rb, 'ai-sdlc-installer-local'), (role, 'ai-sdlc-installer-local')):
            self.assertIsNone(fake.find(resource, name, 'ai-sdlc-production'), (resource, name))
        self.assertIsNotNone(fake.find(rb, 'ai-sdlc-installer', 'team'))
        # The stale objects go after the new bindings exist, as the administrator.
        created = fake.mutations.index(('create', 'RoleBinding', 'ai-sdlc-installer'))
        removed = fake.mutations.index(('delete', rb, 'ai-sdlc-installer'))
        self.assertLess(created, removed)
        # down also removes a stale production binding left behind.
        fake.add({'kind': 'Namespace', 'metadata': {'name': 'old-production'}})
        stale = copy.deepcopy(fake.find(rb, 'ai-sdlc-installer', 'shop-production'))
        stale['metadata']['namespace'] = 'old-production'
        fake.add(stale)
        path = str(self.write(operators={'pipelines': {'install': False}, 'sandbox': {'mode': 'existing'}},
                              install={'environment': 'shop-production', 'deliveryRegistry': {'mode': 'zot'}}))
        code, out = self.main(['down', '--config', path, '--plan'], fake)
        listed = [(i['resource'], i.get('namespace'), i['name']) for i in json.loads(out)['installerIdentity']]
        self.assertIn((rb, 'old-production', 'ai-sdlc-installer'), listed)
        self.assertLess(listed.index((rb, 'old-production', 'ai-sdlc-installer')),
                        listed.index(('roles.rbac.authorization.k8s.io', 'ai-sdlc-ci', 'ai-sdlc-installer-local')))
        self.assertNotIn((rb, 'team', 'ai-sdlc-installer'), listed)

    def test_guard_policy_drift_is_replaced_and_server_defaults_are_not_drift(self):
        fake, _, _ = self.up()
        resource = 'validatingadmissionpolicies.admissionregistration.k8s.io'
        policy = fake.find(resource, 'ai-sdlc-installer-guard-bindings')
        # Defaults the API server adds: not drift.
        policy['spec'].update(matchPolicy='Equivalent', namespaceSelector={}, objectSelector={})
        for rule in policy['spec']['matchConstraints']['resourceRules']:
            rule['scope'] = '*'
        fake.mutations.clear()
        _, _, report = self.up(fake)
        self.assertEqual(report['installerIdentity']['guardPolicy:bindings'], 'present')
        self.assertFalse([m for m in fake.mutations if m[0] == 'replace'])
        # A weakened validation: brought back.
        policy = fake.find(resource, 'ai-sdlc-installer-guard-bindings')
        policy['spec']['validations'] = [{'expression': 'true'}]
        policy['metadata']['resourceVersion'] = '3'
        _, _, report = self.up(fake)
        self.assertEqual(report['installerIdentity']['guardPolicy:bindings'], 'updated (spec)')
        self.assertEqual(fake.find(resource, 'ai-sdlc-installer-guard-bindings')['spec']['validations'],
                         up.installer_identity.guard_objects()['ai-sdlc-installer-guard-bindings'][0]['spec']['validations'])

    def test_up_recovers_what_a_killed_run_left(self):
        config = up.load(self.write())
        state = install.state_dir('ai-sdlc-beta')
        state.mkdir(parents=True, exist_ok=True)
        gone = Path(tempfile.gettempdir()) / (up.installer_identity.SESSION_PREFIX + 'gone-test') / 'token'
        self.assertFalse(gone.exists())
        stale = {'apiVersion': 'v1', 'kind': 'Config', 'users': [{'name': 'x', 'user': {'tokenFile': str(gone)}}]}
        (state / 'kubeconfig').write_text(json.dumps(stale))
        with patch.object(up.installer_identity, 'sweep_stale_sessions', return_value=['/tmp/ai-sdlc-installer-old']) as sweep, \
                redirect_stderr(io.StringIO()) as err:
            done = up.recover_previous_session(config)
        sweep.assert_called_once_with()
        self.assertEqual(set(done), {'stateKubeconfig', 'staleSessions'})
        self.assertEqual((state / 'kubeconfig').read_text(), 'placeholder\n')
        self.assertIn('recovered', err.getvalue())
        # A live session's token file, a token file outside a session
        # directory, or a copy that is not JSON: left alone.
        live = self.dir / (up.installer_identity.SESSION_PREFIX + 'live')
        live.mkdir()
        (live / 'token').write_text('x')
        for content in (json.dumps({'users': [{'user': {'tokenFile': str(live / 'token')}}]}),
                        json.dumps({'users': [{'user': {'tokenFile': str(self.dir / 'other' / 'token')}}]}),
                        'apiVersion: v1\nusers: []\n'):
            (state / 'kubeconfig').write_text(content)
            with patch.object(up.installer_identity, 'sweep_stale_sessions', return_value=[]):
                self.assertEqual(up.recover_previous_session(config), {})
            self.assertEqual((state / 'kubeconfig').read_text(), content)
        # up recovers before anything else.
        order = []
        with patch.object(up, 'recover_previous_session', side_effect=lambda c: order.append('recover')), \
                patch.object(up, 'require_files', side_effect=lambda c: order.append('files')):
            installer = Installer(plan_rc=1)
            installer_call = installer.__call__
            with self.assertRaises(ValueError):
                self.main(['up', '--config', str(self.write())], FakeCluster(), lambda a, capture=False: (
                    order.append(a[0]), installer_call(a, capture))[1])
        self.assertEqual(order, ['files', 'recover', 'plan'])

    def test_down_falls_back_to_the_administrator_without_the_identity(self):
        fake, _, _ = self.up(installerIdentity={'mode': 'kubeconfig'})
        fake.release = 'deployed'
        path = str(self.write(operators={'pipelines': {'install': False}, 'sandbox': {'mode': 'existing'}}))
        code, out = self.main(['down', '--config', path, '--plan'], fake)
        plan = json.loads(out)
        self.assertEqual(plan['identities']['helmRelease'], 'admin')
        self.assertIn('installer service account', plan['identityNote'])
        code, out = self.main(['down', '--config', path, '--yes'], fake)
        self.assertNotIn('removedAs', json.loads(out.split('\n}\n', 1)[1]))
        self.assertEqual(fake.tokens_minted, 0)
        uninstall = next(c for c in fake.calls if c[0] == 'helm' and c[5] == 'uninstall')
        self.assertEqual(uninstall[2], self.admin_kubeconfig())

    def test_plan_names_the_identity_of_every_step(self):
        out = io.StringIO()
        with redirect_stdout(out):
            self.assertEqual(up.main(['up', '--config', str(self.write()), '--plan'], runner=None, installer=None), 0)
        plan = json.loads(out.getvalue())
        self.assertEqual(plan['identities']['mode'], 'serviceaccount')
        self.assertEqual(plan['identities']['installer'], 'system:serviceaccount:ai-sdlc-system:ai-sdlc-installer')
        self.assertIn('TokenRequest', plan['identities']['token'])
        by_step = {s['step']: s['identity'] for s in plan['steps']}
        self.assertEqual(by_step.pop('installer'), 'installer')
        self.assertEqual(set(by_step.values()), {'admin'})
        identity = next(s for s in plan['steps'] if s['step'] == 'installer-identity')
        config = up.load(self.write())
        self.assertEqual(identity['createIfAbsent'], [item for _, item in up.installer_identity_objects(config).values()])
        self.assertEqual(identity['namespacesIfAbsent'], list(up.installer_identity.INSTALLATION_NAMESPACES)
                         + ['ai-sdlc-production'])
        # The guard policies exist before any role or binding.
        guards = len(up.installer_identity.GUARD_POLICIES)
        self.assertEqual([i['kind'] for i in identity['createIfAbsent']][:5 + 2 * guards],
                         ['Namespace', 'ServiceAccount'] + ['ValidatingAdmissionPolicy', 'ValidatingAdmissionPolicyBinding'] * guards
                         + ['ClusterRole', 'ClusterRole', 'ClusterRoleBinding'])
        self.assertEqual(identity['guardPolicies'], list(up.installer_identity.GUARD_POLICIES))
        self.assertEqual(len(identity['thenAsAdmin']), 2)
        self.assertIn('TektonConfig', identity['thenAsAdmin'][0])
        self.assertIn('MCS', identity['thenAsAdmin'][1])
        self.assertIn('holds no escalate', identity['escalationNote'])
        run = next(s for s in plan['steps'] if s['step'] == 'installer')['run']
        self.assertEqual(run[run.index('--kubeconfig') + 1], 'INSTALLER_KUBECONFIG')
        self.assertEqual(run[run.index('--admin-user') + 1], 'system:serviceaccount:ai-sdlc-system:ai-sdlc-installer')
        out = io.StringIO()
        with redirect_stdout(out):
            up.main(['up', '--config', str(self.write(installerIdentity={'mode': 'kubeconfig'})), '--plan'],
                    runner=None, installer=None)
        plan = json.loads(out.getvalue())
        self.assertEqual({s['identity'] for s in plan['steps']}, {'admin'})
        self.assertNotIn('installer-identity', [s['step'] for s in plan['steps']])

    def test_configuration_rules(self):
        import jsonschema
        schema = json.loads(up.SCHEMA.read_text())
        base = json.loads(EXAMPLE.read_text())
        base.pop('operatorCredential')  # which requires mode serviceaccount
        for value in ({'mode': 'serviceaccount', 'tokenSeconds': 600}, {'mode': 'kubeconfig'}, {}, {'tokenSeconds': 86400}):
            with self.subTest(value):
                jsonschema.validate(dict(base, installerIdentity=value), schema)
                up.validate(dict(base, installerIdentity=value))
        for value in ({'mode': 'token'}, {'tokenSeconds': 599}, {'tokenSeconds': 86401}, {'tokenSeconds': '3600'},
                      {'extra': 1}):
            with self.subTest(value):
                with self.assertRaises(jsonschema.ValidationError):
                    jsonschema.validate(dict(base, installerIdentity=value), schema)
                with self.assertRaises(ValueError):
                    up.validate(dict(base, installerIdentity=value))
        with self.assertRaisesRegex(ValueError, 'tokenSeconds applies to mode serviceaccount only'):
            up.validate(dict(base, installerIdentity={'mode': 'kubeconfig', 'tokenSeconds': 600}))
        # The schema says the same, so an editor never accepts what up refuses.
        with self.assertRaises(jsonschema.ValidationError):
            jsonschema.validate(dict(base, installerIdentity={'mode': 'kubeconfig', 'tokenSeconds': 600}), schema)
        jsonschema.validate(dict(base, installerIdentity={'tokenSeconds': 600}), schema)

    def test_the_state_copy_cannot_be_the_configured_kubeconfig(self):
        """The installer overwrites its state copy with the session's
        kubeconfig; restoring it from itself would lose the administrator's."""
        state = install.state_dir('ai-sdlc-beta')
        state.mkdir(parents=True, exist_ok=True)
        (state / 'kubeconfig').write_text('admin\n')
        fake = FakeCluster(pipelines_ready=True)
        with self.assertRaisesRegex(ValueError, 'kubeconfig is the installer\'s own state copy'):
            self.main(['up', '--config', str(self.write(kubeconfig=str(state / 'kubeconfig')))], fake)
        self.assertEqual(fake.mutations, [])
        self.assertEqual((state / 'kubeconfig').read_text(), 'admin\n')
        # kubeconfig mode never overwrites it with a session: allowed as before.
        up.require_files(up.load(self.write(kubeconfig=str(state / 'kubeconfig'), installerIdentity={'mode': 'kubeconfig'})))


class InstallerSessionTests(unittest.TestCase):
    """The token's life cycle, without a cluster."""

    def runner(self, tokens, cluster=FAKE_SERVER + '\nQ0E=\n\n\n\n'):
        calls = []

        def run(command, **kwargs):
            calls.append([str(c) for c in command])
            if command[1:3] == ['config', 'view']:
                return completed(cluster)
            value = tokens.pop(0) if len(tokens) > 1 else tokens[0]
            return value if isinstance(value, SimpleNamespace) else completed(value + '\n')
        return run, calls

    def test_refresh_rewrites_the_token_file_before_expiry_and_cleans_up(self):
        import threading
        import time as clock
        run, calls = self.runner([FAKE_TOKEN, FAKE_TOKEN + 'second', FAKE_TOKEN + 'third'])
        logged = []
        with up.installer_identity.Session(run, ['kubectl'], 'admin', 600, refresh_seconds=0.01, log=logged.append) as session:
            deadline = clock.monotonic() + 5
            while session.minted < 3 and clock.monotonic() < deadline:
                clock.sleep(0.01)
            self.assertGreaterEqual(session.minted, 3)
            self.assertTrue(session.token_file.read_text().startswith(FAKE_TOKEN))
            self.assertEqual(session.token_file.stat().st_mode & 0o777, 0o600)
            directory = session.directory
        self.assertFalse(directory.exists())
        self.assertEqual(logged, [])
        mints = [c for c in calls if c[1:3] == ['create', 'token']]
        self.assertEqual(mints[0], ['kubectl', 'create', 'token', 'ai-sdlc-installer', '-n', 'ai-sdlc-system', '--duration', '600s'])
        self.assertFalse(any(FAKE_TOKEN in a for c in calls for a in c))
        self.assertFalse([t for t in threading.enumerate() if t.name == 'ai-sdlc-installer-token'])

    def test_a_failed_refresh_keeps_the_token_and_warns_without_it(self):
        import time as clock
        run, _ = self.runner([FAKE_TOKEN, completed(FAKE_TOKEN, 1, 'Error from server (Forbidden)')])
        logged = []
        with up.installer_identity.Session(run, ['kubectl'], 'admin', 600, refresh_seconds=0.01, log=logged.append) as session:
            deadline = clock.monotonic() + 5
            while not logged and clock.monotonic() < deadline:
                clock.sleep(0.01)
            self.assertEqual(session.token_file.read_text().strip(), FAKE_TOKEN)
        self.assertTrue(logged)
        self.assertIn('Forbidden', logged[0])
        self.assertNotIn(FAKE_TOKEN, ' '.join(logged))

    def test_refresh_follows_the_expiry_the_server_granted(self):
        """The exp claim of the token, decoded in memory, sets the cadence:
        a server that grants less than requested is refreshed sooner."""
        import base64

        def jwt(claims):
            body = base64.urlsafe_b64encode(json.dumps(claims).encode()).decode().rstrip('=')
            return 'eyJhbGciOiJSUzI1NiJ9.' + body + '.signature_0123456789'

        now = 1_800_000_000
        identity = up.installer_identity
        self.assertEqual(identity.token_expiry(jwt({'exp': now + 900})), now + 900)
        for token in (FAKE_TOKEN, jwt({'exp': 'soon'}), jwt({'exp': True}), 'a.b', jwt([1])):
            self.assertIsNone(identity.token_expiry(token), token)
        self.assertEqual(identity.token_lifetime(jwt({'exp': now + 900, 'iat': now})), 900)
        for claims in ({'exp': now + 900}, {'iat': now}, {'exp': now, 'iat': now}, {'exp': now - 1, 'iat': now},
                       {'exp': now + 900, 'iat': True}, {'exp': now + 900, 'iat': 'now'}):
            self.assertIsNone(identity.token_lifetime(jwt(claims)), claims)
        # exp - iat, both from the server's clock: an issue time far from the
        # local clock (a skewed workstation) gives the same cadence.
        for issued in (now, 0, 4_000_000_000):
            for granted, expected in ((3600, 1200), (900, 300), (120, identity.MIN_REFRESH_SECONDS)):
                run, _ = self.runner([jwt({'exp': issued + granted, 'iat': issued})])
                with identity.Session(run, ['kubectl'], 'admin', 3600, refresher=False) as session:
                    self.assertEqual(session.next_refresh, expected, (issued, granted))
        # No readable exp and iat: a third of the requested duration.
        for token in (FAKE_TOKEN, jwt({'exp': now + 900})):
            run, _ = self.runner([token])
            with identity.Session(run, ['kubectl'], 'admin', 1800, refresher=False) as session:
                self.assertEqual(session.next_refresh, 600)

    def test_a_refresh_in_flight_at_close_writes_nothing(self):
        """close() removes the directory under the lock; a TokenRequest that
        returns after it never recreates the token file."""
        import threading
        started, release = threading.Event(), threading.Event()
        state = {'mints': 0}

        def run(command, **kwargs):
            if command[1:3] == ['config', 'view']:
                return completed(FAKE_SERVER + '\nQ0E=\n\n\n\n')
            state['mints'] += 1
            if state['mints'] > 1:
                started.set()
                release.wait(5)
            return completed(FAKE_TOKEN + '\n')

        logged = []
        session = up.installer_identity.Session(run, ['kubectl'], 'admin', 600, refresh_seconds=0.01, log=logged.append)
        session.__enter__()
        directory, token_file = session.directory, session.token_file
        self.assertTrue(started.wait(5))
        closer = threading.Thread(target=session.close)
        with patch.object(up.installer_identity, 'TOKEN_REQUEST_SECONDS', -4.9):
            closer.start()  # The join gives up at once: the refresh is still in flight.
            closer.join(5)
        self.assertFalse(directory.exists())
        release.set()
        deadline = __import__('time').monotonic() + 5
        while state['mints'] < 2 and __import__('time').monotonic() < deadline:
            pass
        __import__('time').sleep(0.05)
        self.assertFalse(token_file.exists())
        self.assertFalse(directory.exists())
        self.assertEqual(session.minted, 1)
        self.assertEqual(logged, [], 'the late refresh returns quietly: no failed write into the removed directory')
        # A TokenRequest that completes after close() returns None and
        # writes nothing, rather than failing on the removed directory.
        self.assertIsNone(session.mint())
        self.assertFalse(directory.exists())
        self.assertEqual(session.minted, 1)

    def test_stale_session_directories_are_swept_and_live_ones_kept(self):
        identity = up.installer_identity
        with tempfile.TemporaryDirectory() as root:
            root = Path(root)
            dead, live, fresh, old, link = (root / (identity.SESSION_PREFIX + n) for n in ('dead', 'live', 'fresh', 'old', 'link'))
            for path, owner in ((dead, 111), (live, 222), (fresh, None), (old, None)):
                path.mkdir(mode=0o700)
                (path / 'token').write_text('x')
                if owner is not None:
                    (path / 'owner').write_text('%d\n' % owner)
            os.utime(old, (1000, 1000))
            other = root / 'elsewhere'
            other.mkdir()
            link.symlink_to(other)
            removed = identity.sweep_stale_sessions(root, alive=lambda pid: pid == 222,
                                                    now=fresh.stat().st_mtime + 1)
            self.assertEqual(sorted(removed), sorted([str(dead), str(old)]))
            self.assertTrue(live.exists() and fresh.exists() and other.exists() and link.is_symlink())
            # Another user's directory is never touched.
            self.assertEqual(identity.sweep_stale_sessions(root, uid=os.getuid() + 1, alive=lambda pid: False, now=10 ** 10), [])
        # A session records its process as the owner.
        run, _ = self.runner([FAKE_TOKEN])
        with identity.Session(run, ['kubectl'], 'admin', 600, refresher=False) as session:
            self.assertEqual((session.directory / 'owner').read_text().strip(), str(os.getpid()))
            self.assertNotIn(str(session.directory), identity.sweep_stale_sessions(session.directory.parent))

    def test_the_cluster_must_be_https_and_a_failure_leaves_nothing(self):
        import tempfile as temp
        before = set(Path(temp.gettempdir()).glob('ai-sdlc-installer-*'))
        for cluster, message in (('http://api.example:6443\n\n\n\n\n', 'no https server'),
                                 ('https://api.example:6443\n\n\n\nmaybe\n', 'not a boolean'), ('', 'Cannot read the cluster')):
            run, _ = self.runner([FAKE_TOKEN], cluster)
            with self.subTest(message), self.assertRaisesRegex(ValueError, message):
                with up.installer_identity.Session(run, ['kubectl'], 'admin', 600, refresher=False):
                    pass
        self.assertEqual(set(Path(temp.gettempdir()).glob('ai-sdlc-installer-*')), before)

    def test_insecure_skip_and_tls_name_are_kept(self):
        run, _ = self.runner([FAKE_TOKEN], 'https://api.example:6443\n\napi.internal\nhttp://proxy:3128\ntrue\n')
        stanza = up.installer_identity.cluster_stanza(run, ['kubectl'])
        self.assertEqual(stanza, {'server': 'https://api.example:6443', 'tls-server-name': 'api.internal',
                                  'proxy-url': 'http://proxy:3128', 'insecure-skip-tls-verify': True})


def gone(pid, clock, seconds=10):
    """pid ended within seconds (a zombie awaiting init counts as ended)."""
    deadline = clock.monotonic() + seconds
    while clock.monotonic() < deadline:
        try:
            os.kill(pid, 0)
        except ProcessLookupError:
            return True
        stat = Path('/proc/%d/stat' % pid)
        try:
            if stat.read_text().split(') ', 1)[1].startswith('Z'):
                return True
        except (OSError, IndexError):
            return True
        clock.sleep(0.05)
    return False


class ProcessGroupTests(unittest.TestCase):
    """The installer and the production role run in their own process
    group: when up ends while they run, no helm or kubectl grandchild keeps
    acting with the installer identity."""

    def test_output_and_exit_code(self):
        import sys
        result = up.run_process_group([sys.executable, '-c', 'import sys; print("out"); print("err", file=sys.stderr); sys.exit(3)'],
                                      capture=True)
        self.assertEqual((result.returncode, result.stdout, result.stderr), (3, 'out\n', 'err\n'))
        # stdin is closed: nothing it runs can wait for a prompt.
        result = up.run_process_group([sys.executable, '-c', 'import sys; print(repr(sys.stdin.read()))'], capture=True)
        self.assertEqual(result.stdout, "''\n")

    def test_a_normal_return_stops_what_the_child_left_behind(self):
        import sys
        import time as clock
        with tempfile.TemporaryDirectory() as directory:
            marker = Path(directory) / 'grandchild'
            # The child starts a grandchild in its group (no pipes, so the
            # child's return does not wait for it), records its pid, exits 0.
            script = ('import subprocess, sys\n'
                      'g = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(60)"], '
                      'stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)\n'
                      'open(sys.argv[1], "w").write(str(g.pid))\n')
            result = up.run_process_group([sys.executable, '-c', script, str(marker)], capture=True)
            self.assertEqual(result.returncode, 0)
            grandchild = int(marker.read_text())
            self.assertTrue(gone(grandchild, clock), 'the grandchild outlived the finished run')
        # A child without members left: the SIGTERM finds no group, quietly.
        self.assertEqual(up.run_process_group([sys.executable, '-c', 'pass']).returncode, 0)

    def test_a_normal_return_kills_what_ignores_sigterm(self):
        import sys
        import time as clock
        with tempfile.TemporaryDirectory() as directory:
            marker = Path(directory) / 'grandchild'
            # The grandchild ignores SIGTERM (as a stuck helm might); the
            # child waits until it has set that up, then exits 0.
            script = ('import subprocess, sys, time\n'
                      'g = subprocess.Popen([sys.executable, "-c", "import signal, sys, time; '
                      'signal.signal(signal.SIGTERM, signal.SIG_IGN); print(1, flush=True); time.sleep(60)"], '
                      'stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)\n'
                      'g.stdout.readline()\n'
                      'open(sys.argv[1], "w").write(str(g.pid))\n')
            with patch.object(up, 'GROUP_STOP_SECONDS', 0.5):
                started = clock.monotonic()
                result = up.run_process_group([sys.executable, '-c', script, str(marker)], capture=True)
            self.assertEqual(result.returncode, 0)
            self.assertLess(clock.monotonic() - started, 9)
            self.assertTrue(gone(int(marker.read_text()), clock), 'the grandchild outlived the grace period')

    def test_a_leftover_group_id_another_user_holds_is_left_alone(self):
        import signal
        sent = []

        def killpg(group, number):
            sent.append(number)
            raise PermissionError()

        # Once the leader is reaped its group id may be reused: kill says EPERM.
        with patch.object(up.os, 'killpg', killpg):
            up.stop_leftover_group(4242, grace=0.2)
        self.assertEqual(sent, [signal.SIGTERM])
        # The group survives SIGTERM, then the probe meets another user's
        # group: nothing is killed.
        sent.clear()

        def survives_then_reused(group, number):
            sent.append(number)
            if number == 0:
                raise PermissionError()

        with patch.object(up.os, 'killpg', survives_then_reused):
            up.stop_leftover_group(4242, grace=0.2)
        self.assertEqual(sent, [signal.SIGTERM, 0])
        # The group outlives the grace period: SIGKILL follows.
        sent.clear()
        with patch.object(up.os, 'killpg', lambda group, number: sent.append(number)):
            up.stop_leftover_group(4242, grace=0.2)
        self.assertEqual((sent[0], sent[-1]), (signal.SIGTERM, signal.SIGKILL))
        self.assertTrue(set(sent[1:-1]) <= {0})

    def test_an_interrupted_run_stops_the_grandchildren(self):
        import signal
        import sys
        import time as clock
        with tempfile.TemporaryDirectory() as directory:
            marker = Path(directory) / 'grandchild'
            # The child starts a grandchild that ignores SIGTERM (as a
            # stuck helm might), records its pid, and waits.
            script = ('import subprocess, sys, time\n'
                      'g = subprocess.Popen([sys.executable, "-c", "import signal, time; '
                      'signal.signal(signal.SIGTERM, signal.SIG_IGN); time.sleep(60)"])\n'
                      'open(sys.argv[1], "w").write(str(g.pid))\n'
                      'time.sleep(60)\n')

            class Interrupted(Exception):
                pass

            def interrupt(number, frame):
                raise Interrupted()

            previous = signal.signal(signal.SIGALRM, interrupt)
            try:
                with patch.object(up, 'GROUP_STOP_SECONDS', 0.5):
                    # Interrupt only once the grandchild has recorded its pid.
                    def arm():
                        deadline = clock.monotonic() + 10
                        while not (marker.exists() and marker.read_text()) and clock.monotonic() < deadline:
                            clock.sleep(0.02)
                        os.kill(os.getpid(), signal.SIGALRM)
                    import threading
                    threading.Thread(target=arm, daemon=True).start()
                    with self.assertRaises(Interrupted):
                        up.run_process_group([sys.executable, '-c', script, str(marker)])
            finally:
                signal.signal(signal.SIGALRM, previous)
            grandchild = int(marker.read_text())
            deadline = clock.monotonic() + 10
            while clock.monotonic() < deadline:
                try:
                    os.kill(grandchild, 0)
                except ProcessLookupError:
                    break
                # Reaped by init once killed; a zombie still answers kill 0.
                if Path('/proc/%d/stat' % grandchild).exists() and \
                        Path('/proc/%d/stat' % grandchild).read_text().split(') ', 1)[1].startswith('Z'):
                    break
                clock.sleep(0.05)
            else:
                self.fail('the grandchild outlived the interrupted run')

    def test_the_installer_and_the_role_use_it(self):
        with patch.object(up, 'run_process_group', return_value='done') as group:
            self.assertEqual(up.run_installer(['plan'], capture=True), 'done')
            self.assertEqual(group.call_args.args[0][-1], 'plan')
            self.assertTrue(group.call_args.kwargs['capture'])
            with patch.object(up.shutil, 'which', return_value='/usr/bin/ansible-playbook'):
                self.assertEqual(up.run_production_bootstrap(['ansible-playbook', 'production.yml']), 'done')
            self.assertEqual(group.call_args.kwargs['cwd'], str(up.PRODUCTION_PLAYBOOK.parent))


class InstallerClusterRoleTests(unittest.TestCase):
    """The installer identity's roles against what the chart, the Tekton CI
    catalog and up's installer tier create; and the documented table."""

    KINDS = {'v1': {'ConfigMap': 'configmaps', 'Namespace': 'namespaces', 'PersistentVolumeClaim': 'persistentvolumeclaims',
                    'ResourceQuota': 'resourcequotas', 'Service': 'services', 'ServiceAccount': 'serviceaccounts',
                    'Secret': 'secrets', 'LimitRange': 'limitranges', 'Pod': 'pods'},
             'apps': {'Deployment': 'deployments', 'StatefulSet': 'statefulsets'},
             'batch': {'CronJob': 'cronjobs', 'Job': 'jobs'},
             'networking.k8s.io': {'NetworkPolicy': 'networkpolicies'},
             'rbac.authorization.k8s.io': {'Role': 'roles', 'RoleBinding': 'rolebindings', 'ClusterRole': 'clusterroles',
                                           'ClusterRoleBinding': 'clusterrolebindings'},
             'admissionregistration.k8s.io': {'ValidatingAdmissionPolicy': 'validatingadmissionpolicies',
                                              'ValidatingAdmissionPolicyBinding': 'validatingadmissionpolicybindings'},
             'scheduling.k8s.io': {'PriorityClass': 'priorityclasses'},
             'route.openshift.io': {'Route': 'routes'},
             'tekton.dev': {'Task': 'tasks', 'Pipeline': 'pipelines', 'PipelineRun': 'pipelineruns'},
             'monitoring.coreos.com': {'PodMonitor': 'podmonitors'},
             'postgresql.cnpg.io': {'Cluster': 'clusters'}}
    CLUSTER_KINDS = {'Namespace', 'ClusterRole', 'ClusterRoleBinding', 'ValidatingAdmissionPolicy',
                     'ValidatingAdmissionPolicyBinding', 'PriorityClass'}
    # Granted by name (or created only through the installer's own code
    # paths, checked in test_what_the_installer_tier_does); a rendered one is
    # checked by name (by_name_gaps).
    BY_NAME = {'Secret', 'Pod', 'LimitRange', 'Namespace'}
    # What Helm does to a rendered object of the kind: create on install,
    # get and patch (or update) on upgrade, delete on uninstall.
    BY_NAME_VERBS = {'Secret': ('create', 'get', 'update', 'patch', 'delete'), 'Pod': ('create', 'get', 'delete'),
                     'LimitRange': ('create', 'get', 'update', 'patch', 'delete')}

    def by_name_gaps(self, doc, production):
        """The (verb, resource, namespace, name) a rendered BY_NAME object
        needs and the installer does not hold for that name."""
        identity = up.installer_identity
        kind, meta = doc['kind'], doc['metadata']
        if kind == 'Namespace':
            verbs = ('get', 'update', 'patch') + (('delete',) if meta['name'] != production else ())
            return [(v, 'namespaces', None, meta['name']) for v in verbs
                    if not identity.covers('', 'namespaces', v, name=meta['name'], production=production)]
        resource = self.KINDS['v1'][kind]
        return [(v, resource, meta['namespace'], meta['name']) for v in self.BY_NAME_VERBS[kind]
                if not identity.covers('', resource, v, name=meta['name'], namespace=meta['namespace'], production=production)]

    def test_by_name_objects_are_checked_against_the_named_grants(self):
        """The chart's pusher token Secret (#1207, #1209) is held by name;
        any other rendered Secret, or a LimitRange, is a named gap."""
        secret = lambda name, namespace: {'kind': 'Secret', 'metadata': {'name': name, 'namespace': namespace}}
        self.assertEqual(self.by_name_gaps(secret('ai-sdlc-delivery-pusher-token', 'ai-sdlc-ci'), 'ai-sdlc-production'), [])
        self.assertEqual(self.by_name_gaps(secret('anything', 'ai-sdlc-runtime'), 'ai-sdlc-production'),
                         [('patch', 'secrets', 'ai-sdlc-runtime', 'anything')])
        self.assertEqual([g[0] for g in self.by_name_gaps(secret('other', 'ai-sdlc-ci'), 'ai-sdlc-production')],
                         ['get', 'update', 'patch', 'delete'])
        self.assertEqual(len(self.by_name_gaps({'kind': 'LimitRange', 'metadata': {'name': 'l', 'namespace': 'ai-sdlc-ci'}},
                                               'ai-sdlc-production')), 5)
        self.assertEqual(self.by_name_gaps({'kind': 'Namespace', 'metadata': {'name': 'ai-sdlc-verifiers'}}, 'ai-sdlc-production'), [])
        self.assertEqual(self.by_name_gaps({'kind': 'Namespace', 'metadata': {'name': 'shop'}}, 'shop'), [])
        self.assertEqual([g[0] for g in self.by_name_gaps({'kind': 'Namespace', 'metadata': {'name': 'other'}}, 'shop')],
                         ['update', 'patch', 'delete'])

    def rendered_kinds(self):
        import re
        kinds = set()
        for directory in ('runtime/k8s/deploy/helm/ai-sdlc-k8s-runtime/templates', 'runtime/k8s/deploy/tekton-ci'):
            for path in sorted((install.ROOT / directory).rglob('*.yaml')):
                version = None
                for line in path.read_text().splitlines():
                    found = re.match(r'apiVersion:\s*(\S+)\s*$', line)
                    if found:
                        version = found.group(1)
                    found = re.match(r'kind:\s*([A-Za-z]+)\s*$', line)
                    if found and version:
                        kinds.add((version.rsplit('/', 1)[0] if '/' in version else 'v1', found.group(1)))
                        version = None
        return kinds

    def test_every_kind_the_chart_and_the_catalog_render_is_covered(self):
        covers = up.installer_identity.covers
        kinds = self.rendered_kinds()
        self.assertIn(('rbac.authorization.k8s.io', 'ClusterRole'), kinds)
        self.assertIn(('tekton.dev', 'Pipeline'), kinds)
        for group, kind in sorted(kinds):
            with self.subTest(kind=kind):
                self.assertIn(kind, self.KINDS.get(group, {}), 'map the new kind %s/%s and grant it' % (group, kind))
                if kind in self.BY_NAME:
                    continue
                resource, group = self.KINDS[group][kind], '' if group == 'v1' else group
                if kind in self.CLUSTER_KINDS:
                    for verb in ('get', 'list', 'create'):
                        self.assertTrue(covers(group, resource, verb), (group, resource, verb))
                    continue
                for verb in ('get', 'list', 'create', 'update', 'patch', 'delete'):
                    for namespace in ('ai-sdlc-runtime', 'ai-sdlc-ci', 'ai-sdlc-production'):
                        self.assertTrue(covers(group, resource, verb, namespace=namespace), (group, resource, verb, namespace))
                    self.assertFalse(covers(group, resource, verb, namespace='kube-system'), (group, resource, verb))

    # --- the rendered chart: every Role and binding without escalate -------

    DIGEST = 'sha256:' + 'f' * 64

    def chart_values(self, registry_mode='internal', production='ai-sdlc-production', console_route=True,
                     generator_tools=True, refresh=True):
        import hashlib
        registry = {'internal': 'image-registry.openshift-image-registry.svc:5000/' + production,
                    'zot': 'registry.ai-sdlc-delivery.svc.cluster.local:5000',
                    'external': 'quay.example.net/team'}[registry_mode]
        section = {'namespace': production, 'registry': registry, 'baseImage': registry + '/superheroes-jvm-base@' + self.DIGEST,
                   'rolloutSeconds': 300, 'smokeSeconds': 120,
                   'modules': [{'name': 'rest-villains', 'paths': ['rest-villains/**'], 'deployment': 'rest-villains',
                                'container': 'rest-villains', 'port': 8084, 'smoke': ['/q/health/ready']}]}
        manifest = json.dumps({'version': 'ai-sdlc.project/v1', 'repository': 'example/service', 'delivery': section,
                               'verification': {'dependencies': {'cachePath': '/deps', 'keyGlobs': ['**/pom.xml'],
                                                                 'overlayPath': '/deps-overlay'},
                                                'format': {'command': ['mvn', '-B', '-o', 'spotless:apply'],
                                                           'timeoutSeconds': 180, 'paths': ['src/main/java/**']}},
                               'tekton': {'modules': {'rest-villains': {'services': ['postgres'], 'browser': True},
                                                      'rest-heroes': {'services': ['none']}}}}, separators=(',', ':'))
        policy = {'repository': 'example/service', 'projectSHA256': hashlib.sha256(manifest.encode()).hexdigest(),
                  'environment': production}
        delivery = {'enabled': True, 'digest': self.DIGEST, 'registryMode': registry_mode, 'registry': registry,
                    'dependencyRefresh': refresh}
        if registry_mode == 'zot':
            delivery['registryAddress'] = '10.0.0.20:5000'
        if registry_mode == 'external':
            delivery.update(registryPushSecret='push-secret', registryEgressCIDRs=['198.51.100.10/32'])
        console = {'enabled': True, 'outerLoop': True, 'productionUrl': 'https://x.apps.example.net/', 'digest': self.DIGEST}
        if console_route:
            console['route'] = {'enabled': True, 'group': 'ai-sdlc-console', 'apiServerCIDRs': ['10.0.0.10/32'],
                                'proxyImage': 'registry.redhat.io/openshift4/ose-oauth-proxy@' + self.DIGEST,
                                'oauthCIDRs': ['203.0.113.10/32']}
        return {'runtime': {'mode': 'verification'}, 'verifier': {'digest': self.DIGEST},
                'review': {'enabled': True, 'configJSON': '{}'}, 'publication': {'enabled': True},
                'merge': {'enabled': True, 'configJSON': '{}'},
                'candidate': {'apiServerCIDRs': ['10.0.0.10/32'], 'generatorTools': generator_tools},
                'project': {'manifestJSON': manifest}, 'authority': {'policyJSON': json.dumps(policy)},
                'openshift': {'enabled': True}, 'delivery': delivery, 'console': console,
                'dependencyCacheAuto': {'enabled': True}, 'dependencyOverlay': {'enabled': True}, 'backup': {'enabled': True},
                'dependencyProxy': {'enabled': True}, 'repositoryManager': {'enabled': True, 'acceptTerms': True}}

    def render(self, values):
        import shutil
        import yaml
        helm = os.environ.get('AI_SDLC_TEST_HELM', 'helm')
        if not shutil.which(helm):
            self.skipTest('helm is not available (AI_SDLC_TEST_HELM or helm on PATH)')
        chart = install.ROOT / 'runtime/k8s/deploy/helm/ai-sdlc-k8s-runtime'
        with tempfile.NamedTemporaryFile('w', suffix='.json') as file:
            json.dump(values, file)
            file.flush()
            result = subprocess.run([helm, 'template', 'ai-sdlc', str(chart), '--namespace', 'ai-sdlc-runtime', '-f',
                                     str(install.ROOT / 'runtime/k8s/deploy/local/values.yaml'), '-f', file.name],
                                    capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        return [d for d in yaml.safe_load_all(result.stdout) if d]

    VARIANTS = {'internal registry, console route, generator tools, dependency refresh': {},
                'zot registry, no console route, no generator tools': dict(registry_mode='zot', console_route=False,
                                                                         generator_tools=False, refresh=False),
                'external registry': dict(registry_mode='external'),
                'another production namespace': dict(production='shop-production')}

    def test_the_chart_rbac_is_created_and_bound_without_escalate(self):
        """Every rule of every chart Role (in its namespace) and ClusterRole
        (cluster-wide) is held by the installer, so the API server accepts
        them without escalate; every ClusterRole a binding names is the
        chart's (held) or in BIND_CLUSTER_ROLES; and every object lands in a
        namespace the installer is bound in."""
        identity = up.installer_identity
        bound_roles = set()
        for label, options in self.VARIANTS.items():
            production = options.get('production', 'ai-sdlc-production')
            docs = self.render(self.chart_values(**options))
            namespaces = set(identity.bound_namespaces(production))
            chart_cluster_roles = {d['metadata']['name']: d for d in docs if d['kind'] == 'ClusterRole'}
            chart_roles = {(d['metadata']['namespace'], d['metadata']['name']): d for d in docs if d['kind'] == 'Role'}
            for doc in docs:
                kind, meta = doc['kind'], doc['metadata']
                where = (label, kind, meta.get('namespace'), meta['name'])
                with self.subTest(where=where):
                    if kind == 'Namespace':
                        self.assertIn(meta['name'], namespaces, 'the bootstrap tier prepares it')
                    elif meta.get('namespace'):
                        self.assertIn(meta['namespace'], namespaces)
                    if kind in self.BY_NAME:
                        self.assertEqual(self.by_name_gaps(doc, production), [])
                    if kind == 'Role':
                        for rule in doc['rules']:
                            self.assertTrue(identity.covers_rule(rule, meta['namespace'], production), rule)
                    elif kind == 'ClusterRole':
                        self.assertIn(meta['name'], identity.CLUSTER_ROLES)
                        for rule in doc['rules']:
                            self.assertTrue(identity.covers_rule(rule, None, production), rule)
                    elif kind in ('RoleBinding', 'ClusterRoleBinding'):
                        ref = doc['roleRef']
                        if ref['kind'] == 'Role':
                            self.assertIn((meta['namespace'], ref['name']), chart_roles)
                        elif ref['name'] in chart_cluster_roles:
                            scope = meta.get('namespace')
                            for rule in chart_cluster_roles[ref['name']]['rules']:
                                self.assertTrue(identity.covers_rule(rule, scope, production), rule)
                        else:
                            # A platform ClusterRole: bind, only in a RoleBinding.
                            self.assertEqual(kind, 'RoleBinding')
                            self.assertIn(ref['name'], identity.BIND_CLUSTER_ROLES)
                            self.assertTrue(identity.covers('rbac.authorization.k8s.io', 'clusterroles', 'bind',
                                                            name=ref['name'], namespace=meta['namespace'],
                                                            production=production))
                            bound_roles.add(ref['name'])
                    if kind in self.CLUSTER_KINDS - {'Namespace'}:
                        group = doc['apiVersion'].split('/')[0]
                        resource = self.KINDS[group][kind]
                        for verb in ('create', 'get', 'patch', 'update', 'delete'):
                            self.assertTrue(identity.covers(group, resource, verb, name=meta['name'], production=production),
                                            (verb, resource, meta['name']))
        self.assertEqual(bound_roles, set(identity.BIND_CLUSTER_ROLES), 'every bind grant is used')

    CHART_RBAC_FIXTURE = install.ROOT / 'runtime/k8s/internal/tektontasks/testdata/openshift-installer-chart-rbac.yaml'

    def chart_guarded_objects(self):
        """Every distinct Role, ClusterRole, binding and service account token
        Secret the chart renders across VARIANTS, as the Go CEL test's
        fixture text."""
        documents = set()
        for options in self.VARIANTS.values():
            for doc in self.render(self.chart_values(**options)):
                if doc['kind'] in ('Role', 'ClusterRole', 'RoleBinding', 'ClusterRoleBinding') or (
                        doc['kind'] == 'Secret' and doc.get('type') == up.installer_identity.ACCOUNT_REQUEST_TYPE):
                    # Without the chart version labels: a release bump is no fixture change.
                    for key in ('app.kubernetes.io/version', 'helm.sh/chart'):
                        doc['metadata'].get('labels', {}).pop(key, None)
                    documents.add(json.dumps(doc, indent=2, sort_keys=True))
        return documents

    INSTALLER_RBAC_FIXTURE = install.ROOT / 'runtime/k8s/internal/tektontasks/testdata/openshift-installer-applied-rbac.yaml'
    RBAC_KINDS = ('Role', 'ClusterRole', 'RoleBinding', 'ClusterRoleBinding')

    def installer_applied_rbac(self):
        """Every Role, ClusterRole and binding the installer applies outside
        the chart on OpenShift, as the Go CEL test's fixture text: the
        vulnerability intake's (install.vulnerabilityIntake), as
        vulnerability_intake_install.install applies it (ownership metadata
        aside). test_only_the_known_installers_apply_rbac keeps this the
        complete set."""
        import yaml
        import vulnerability_intake_install as intake
        text = intake.render('os-santiago/example', intake_login='intake-bot', platform='openshift')
        return {json.dumps(doc, indent=2, sort_keys=True)
                for doc in yaml.safe_load_all(text) if doc and doc['kind'] in self.RBAC_KINDS}

    def test_only_the_known_installers_apply_rbac(self):
        """The installer applies RBAC outside the chart only through the
        vulnerability intake: no other installer module names an RBAC kind
        and no other committed manifest outside the chart holds one, and
        the Tekton CI catalog (committed and as OpenShift renders it)
        carries none and refuses one."""
        import re
        import tekton_ci_install
        kinds = re.compile(r"""['"](Cluster)?Role(Binding)?['"]|^kind: (Cluster)?Role(Binding)?$""", re.M)
        tools = install.ROOT / 'tools'
        modules = sorted(p.name for p in list(tools.glob('*_install.py')) + [tools / 'install.py']
                         if not p.name.startswith('test_') and kinds.search(p.read_text()))
        self.assertEqual(modules, ['tekton_ci_install.py', 'vulnerability_intake_install.py'])
        deploy = install.ROOT / 'runtime/k8s/deploy'
        manifests = sorted(str(p.relative_to(deploy)) for p in deploy.rglob('*.yaml')
                           if 'helm' not in p.relative_to(deploy).parts and kinds.search(p.read_text()))
        self.assertEqual(manifests, ['vulnerability-intake/serviceaccounts.yaml'])
        for platform in ('kind', 'openshift'):
            files, _ = tekton_ci_install.ci_manifests(platform)
            self.assertTrue(files)
            for name, data in files.items():
                self.assertIsNone(kinds.search(data.decode('utf-8')), (platform, name))
        with self.assertRaisesRegex(ValueError, 'must not grant API access'):
            tekton_ci_install.desired_ci([{'apiVersion': 'rbac.authorization.k8s.io/v1', 'kind': 'RoleBinding',
                                           'metadata': {'name': 'x', 'namespace': tekton_ci_install.CI_NAMESPACE}}], 'uid')

    def test_the_role_reference_allowlist_is_what_the_installer_binds(self):
        """The role-references guard's allowlist is exactly the roles the
        chart's bindings (all supported option combinations) and the
        installer-applied bindings name, each Role with its namespace
        (production's as PRODUCTION_ROLES); none of them is the installer's
        own, cluster-admin, admin or edit, and the installer holds every
        rule of the installer-applied Roles where it creates them. The Go
        CEL test evaluates the guards against every rendered and applied
        RBAC object (CHART_RBAC_FIXTURE and INSTALLER_RBAC_FIXTURE, kept
        equal to the renderings here)."""
        identity = up.installer_identity
        self.assertIn(identity.PUSHER_REQUEST, identity.CI_SECRETS)
        roles, cluster_roles, platform = set(), set(), set()
        documents = self.chart_guarded_objects()
        applied = self.installer_applied_rbac()
        production = {'ai-sdlc-production', 'shop-production'}
        for text in sorted(documents) + sorted(applied):
            doc = json.loads(text)
            if doc['kind'] == 'Secret':
                # Only the pusher's token request; the token controller fills it.
                self.assertEqual((doc['metadata']['namespace'], doc['metadata']['name']),
                                 (identity.CI_NAMESPACE, identity.PUSHER_REQUEST))
                self.assertNotIn('data', doc)
                self.assertNotIn('stringData', doc)
                continue
            if doc['kind'] == 'Role' and text in applied:
                for rule in doc['rules']:
                    self.assertTrue(identity.covers_rule(rule, doc['metadata']['namespace']), rule)
            if doc['kind'] not in ('RoleBinding', 'ClusterRoleBinding'):
                continue
            ref = doc['roleRef']
            if doc['kind'] == 'ClusterRoleBinding':
                self.assertEqual(ref['kind'], 'ClusterRole')
                cluster_roles.add(ref['name'])
            elif ref['kind'] == 'Role':
                namespace = doc['metadata']['namespace']
                roles.add(('PRODUCTION' if namespace in production else namespace, ref['name']))
            else:
                platform.add(ref['name'])
        self.assertIn((identity.VULNERABILITY_INTAKE_NAMESPACE, 'vulnerability-intake-scheduler'), roles)
        self.assertEqual(roles, set(identity.ROLE_REFERENCES) | {('PRODUCTION', r) for r in identity.PRODUCTION_ROLES})
        self.assertEqual(len(identity.ROLE_REFERENCES), len(set(identity.ROLE_REFERENCES)))
        for namespace, _ in identity.ROLE_REFERENCES:
            self.assertIn(namespace, identity.INSTALLATION_NAMESPACES)
        self.assertEqual(cluster_roles, set(identity.CLUSTER_ROLES))
        self.assertEqual(platform, set(identity.BIND_CLUSTER_ROLES))
        names = tuple(r for _, r in identity.ROLE_REFERENCES) + identity.PRODUCTION_ROLES
        for name in names + identity.CLUSTER_ROLES + identity.BIND_CLUSTER_ROLES:
            self.assertFalse(name.startswith(identity.NAME), name)
            self.assertNotIn(name, ('cluster-admin', 'admin', 'edit', 'view'))
        expression = identity.ROLE_REFERENCE_EXPRESSION
        for namespace, name in identity.ROLE_REFERENCES:
            self.assertIn("'" + namespace + '/' + name + "'", expression)
        for name in identity.PRODUCTION_ROLES + identity.CLUSTER_ROLES + identity.BIND_CLUSTER_ROLES:
            self.assertIn("'" + name + "'", expression)
        self.assertNotIn("'" + identity.NAME + "'", expression)
        self.assertEqual(self.CHART_RBAC_FIXTURE.read_text(), ''.join('---\n' + text + '\n' for text in sorted(documents)),
                         'regenerate the fixture from chart_guarded_objects()')
        self.assertEqual(self.INSTALLER_RBAC_FIXTURE.read_text(), ''.join('---\n' + text + '\n' for text in sorted(applied)),
                         'regenerate the fixture from installer_applied_rbac()')

    def test_the_guard_policies_close_the_delegation_paths(self):
        """The third audit's path: bind what the installer holds to another
        identity, mint its token, act unguarded. Every role the installer
        could bind is one the chart renders, every rule it could grant is
        one that names no RBAC, namespace, admission, Secret or token
        change beyond the chart's own, and the only token Secret it may
        create is the pusher's."""
        identity = up.installer_identity
        guards = identity.guard_objects()
        self.assertEqual(set(guards), set(identity.GUARD_POLICIES))
        for name in guards:
            self.assertNotIn(name, identity.ADMISSION_POLICIES)
        references = guards[identity.GUARD_PREFIX + 'role-references'][0]['spec']
        self.assertEqual(references['matchConstraints']['resourceRules'][0]['resources'], ['rolebindings', 'clusterrolebindings'])
        rules = guards[identity.GUARD_PREFIX + 'role-rules'][0]['spec']
        self.assertEqual(rules['matchConstraints']['resourceRules'][0]['resources'], ['roles', 'clusterroles'])
        tokens = guards[identity.GUARD_PREFIX + 'service-account-tokens'][0]['spec']
        self.assertEqual(tokens['matchConstraints']['resourceRules'][0]['resources'], ['secrets'])
        for spec in (references, rules, tokens):
            self.assertEqual(spec['matchConstraints']['resourceRules'][0]['operations'], ['CREATE', 'UPDATE'])
        # Each refused grant the installer holds somewhere is in the guard.
        refused = {(g, r) for groups, resources, _, _ in identity.REFUSED_GRANTS
                   for g in (groups or ('*',)) for r in (resources or ('*',))}
        for pair in (('', 'namespaces'), ('rbac.authorization.k8s.io', '*'), ('admissionregistration.k8s.io', '*'),
                     ('', 'serviceaccounts/token'), ('', 'secrets'), ('', 'persistentvolumes')):
            self.assertIn(pair, refused)
        # The exemptions are the chart's own rules (the rendered chart test
        # checks every chart rule against the guard in Go).
        self.assertEqual([(k, n) for k, n, _ in identity.CHART_GUARDED_RULES],
                         [('ClusterRole', ('ai-sdlc-ci-cache-sealer', 'ai-sdlc-ci-overlay-sealer'))])

    def test_the_catalog_objects_are_named_in_the_change_grants(self):
        import yaml
        identity = up.installer_identity
        for path in sorted((install.ROOT / 'runtime/k8s/deploy/tekton-ci/ci').glob('*.yaml')):
            for doc in yaml.safe_load_all(path.read_text()):
                if not doc:
                    continue
                kind, meta = doc['kind'], doc['metadata']
                with self.subTest(kind=kind, name=meta['name']):
                    if kind in ('ValidatingAdmissionPolicy', 'ValidatingAdmissionPolicyBinding'):
                        self.assertIn(meta['name'], identity.ADMISSION_POLICIES)
                    elif kind == 'PriorityClass':
                        self.assertIn(meta['name'], identity.PRIORITY_CLASSES)
                    elif kind == 'Namespace':
                        self.assertIn(meta['name'], identity.INSTALLATION_NAMESPACES)
                    else:
                        self.assertEqual(meta['namespace'], 'ai-sdlc-ci')

    def test_the_production_secret_names_are_the_roles_modules(self):
        import yaml
        defaults = yaml.safe_load((install.ROOT / 'deploy/ansible/local-evaluation/roles/production/defaults/main.yml').read_text())
        modules = tuple(m['name'] for m in defaults['ai_sdlc_production_modules'])
        self.assertEqual(up.installer_identity.PRODUCTION_MODULES, modules)
        self.assertEqual(up.installer_identity.PRODUCTION_SECRETS,
                         tuple(name + '-database' for name in modules))

    def test_what_the_installer_tier_does(self):
        """The operations of ./install.sh local, the production role and
        down's installer tier that the rendered chart does not show."""
        covers = up.installer_identity.covers
        rbac = 'rbac.authorization.k8s.io'
        for group, resource, verb, name, namespace in (
                ('', 'namespaces', 'get', 'kube-system', None), ('', 'namespaces', 'list', None, None),
                ('', 'namespaces', 'patch', 'ai-sdlc-verifiers', None), ('', 'namespaces', 'delete', 'ai-sdlc-runtime', None),
                ('', 'namespaces', 'delete', 'ai-sdlc-reviewers', None), ('', 'namespaces', 'patch', 'ai-sdlc-production', None),
                ('', 'secrets', 'list', None, 'ai-sdlc-runtime'), ('', 'secrets', 'get', None, 'ai-sdlc-runtime'),
                ('', 'secrets', 'create', None, 'ai-sdlc-runtime'), ('', 'secrets', 'update', None, 'ai-sdlc-runtime'),
                ('', 'secrets', 'delete', None, 'ai-sdlc-runtime'),
                ('', 'secrets', 'patch', 'ai-sdlc-codex-auth', 'ai-sdlc-runtime'),
                ('', 'secrets', 'create', None, 'ai-sdlc-ci'),
                ('', 'secrets', 'update', 'ai-sdlc-repository-manager-credential', 'ai-sdlc-ci'),
                ('', 'secrets', 'get', 'repository-manager-admin', 'ai-sdlc-dependencies'),
                ('', 'secrets', 'get', 'rest-villains-database', 'ai-sdlc-production'),
                ('', 'secrets', 'create', None, 'ai-sdlc-production'),
                ('', 'serviceaccounts/token', 'create', 'ai-sdlc-delivery-pusher', 'ai-sdlc-ci'),
                ('', 'pods', 'create', None, 'ai-sdlc-netcheck'), ('', 'pods/exec', 'create', None, 'ai-sdlc-netcheck'),
                ('', 'pods', 'list', None, None), ('', 'nodes', 'list', None, None),
                ('', 'pods/portforward', 'create', None, 'openshift-image-registry'),
                ('', 'services', 'get', 'image-registry', 'openshift-image-registry'),
                ('', 'services', 'get', 'kubernetes', 'default'), ('', 'endpoints', 'get', 'kubernetes', 'default'),
                ('apps', 'deployments', 'get', 'tekton-pipelines-controller', 'openshift-pipelines'),
                ('', 'configmaps', 'get', 'feature-flags', 'openshift-pipelines'),
                ('operator.tekton.dev', 'tektonconfigs', 'get', 'config', None),
                ('', 'secrets', 'get', 'ai-sdlc-delivery-pusher-token', 'ai-sdlc-ci'),
                ('config.openshift.io', 'featuregates', 'get', 'cluster', None),
                ('imageregistry.operator.openshift.io', 'configs', 'get', 'cluster', None),
                ('apiextensions.k8s.io', 'customresourcedefinitions', 'get', 'pipelines.tekton.dev', None),
                ('node.k8s.io', 'runtimeclasses', 'get', 'kata', None),
                ('tekton.dev', 'pipelineruns', 'create', None, 'ai-sdlc-ci'),
                ('apps', 'statefulsets', 'delete', None, 'ai-sdlc-ci'),
                ('batch', 'cronjobs', 'get', None, 'ai-sdlc-vuln-intake'), (rbac, 'roles', 'create', None, 'ai-sdlc-vuln-intake'),
                ('route.openshift.io', 'routes/custom-host', 'create', None, 'ai-sdlc-production')):
            self.assertTrue(covers(group, resource, verb, name=name, namespace=namespace),
                            (group, resource, verb, name, namespace))

    def test_it_is_least_privilege(self):
        identity = up.installer_identity
        covers = identity.covers
        rbac = 'rbac.authorization.k8s.io'
        objects = identity.bootstrap_objects('ai-sdlc-production', True)
        for _, item in objects.values():
            for rule in item.get('rules', []):
                for key in ('apiGroups', 'resources', 'verbs'):
                    self.assertNotIn('*', rule[key])
                self.assertNotIn('escalate', rule['verbs'])
        for group, resource, verb, name, namespace in (
                (rbac, 'clusterroles', 'escalate', None, None), (rbac, 'roles', 'escalate', None, 'ai-sdlc-runtime'),
                (rbac, 'clusterroles', 'bind', 'system:openshift:scc:nonroot-v2', None),
                (rbac, 'clusterroles', 'bind', 'cluster-admin', 'ai-sdlc-runtime'),
                (rbac, 'clusterroles', 'bind', 'admin', 'ai-sdlc-ci'),
                (rbac, 'clusterroles', 'update', 'admin', None), (rbac, 'clusterrolebindings', 'delete', 'cluster-admins', None),
                (rbac, 'rolebindings', 'create', None, 'kube-system'), (rbac, 'roles', 'create', None, 'openshift-config'),
                ('', 'namespaces', 'create', None, None), ('', 'namespaces', 'delete', 'ai-sdlc-production', None),
                ('', 'namespaces', 'delete', 'kube-system', None), ('', 'namespaces', 'patch', 'openshift-config', None),
                ('', 'secrets', 'get', None, None), ('', 'secrets', 'list', None, None),
                ('', 'secrets', 'get', None, 'kube-system'), ('', 'secrets', 'watch', None, 'ai-sdlc-runtime'),
                ('', 'secrets', 'patch', 'other', 'ai-sdlc-runtime'), ('', 'secrets', 'list', None, 'ai-sdlc-ci'),
                ('', 'secrets', 'get', 'push-secret', 'ai-sdlc-ci'), ('', 'secrets', 'get', 'other', 'ai-sdlc-production'),
                ('', 'secrets', 'get', None, 'ai-sdlc-verifiers'),
                ('', 'serviceaccounts/token', 'create', None, None),
                ('', 'serviceaccounts/token', 'create', 'ai-sdlc-ci-runner', 'ai-sdlc-ci'),
                ('', 'serviceaccounts/token', 'create', 'ai-sdlc-delivery-pusher', 'ai-sdlc-runtime'),
                ('', 'pods', 'create', None, None), ('', 'pods', 'create', None, 'kube-system'),
                ('', 'pods/exec', 'create', None, 'openshift-image-registry'), ('', 'pods/exec', 'create', None, None),
                ('', 'pods/portforward', 'create', None, 'ai-sdlc-runtime'),
                ('apps', 'deployments', 'patch', None, 'openshift-pipelines'),
                ('', 'configmaps', 'get', 'other', 'openshift-pipelines'),
                ('admissionregistration.k8s.io', 'validatingadmissionpolicies', 'delete', 'openshift-policy', None),
                ('scheduling.k8s.io', 'priorityclasses', 'delete', 'system-cluster-critical', None),
                ('', 'nodes', 'patch', None, None), ('', 'persistentvolumes', 'delete', None, None),
                ('operators.coreos.com', 'subscriptions', 'create', None, None),
                ('user.openshift.io', 'groups', 'update', None, None),
                ('security.openshift.io', 'securitycontextconstraints', 'use', None, None),
                ('apiextensions.k8s.io', 'customresourcedefinitions', 'create', None, None),
                ('node.k8s.io', 'runtimeclasses', 'create', None, None), ('node.k8s.io', 'runtimeclasses', 'delete', 'kata', None),
                ('config.openshift.io', 'featuregates', 'patch', 'cluster', None),
                ('imageregistry.operator.openshift.io', 'configs', 'patch', 'cluster', None),
                ('operator.tekton.dev', 'tektonconfigs', 'patch', 'other', None),
                ('operator.tekton.dev', 'tektonconfigs', 'patch', 'config', None),
                ('operator.tekton.dev', 'tektonconfigs', 'update', 'config', None),
                ('admissionregistration.k8s.io', 'validatingadmissionpolicies', 'delete', 'ai-sdlc-installer-guard-namespaces', None),
                ('admissionregistration.k8s.io', 'validatingadmissionpolicybindings', 'patch', 'ai-sdlc-installer-guard-bindings', None),
                ('kataconfiguration.openshift.io', 'kataconfigs', 'create', None, None)):
            self.assertFalse(covers(group, resource, verb, name=name, namespace=namespace),
                             (group, resource, verb, name, namespace))
        self.assertEqual(objects['serviceAccount'][1]['automountServiceAccountToken'], False)
        # The namespaced role is bound only by RoleBindings, in the prepared namespaces.
        bindings = [i for _, i in objects.values() if i['kind'] in ('RoleBinding', 'ClusterRoleBinding')]
        self.assertEqual([b['metadata']['name'] for b in bindings if b['kind'] == 'ClusterRoleBinding'], ['ai-sdlc-installer'])
        self.assertEqual(sorted(b['metadata']['namespace'] for b in bindings
                                if b['roleRef']['name'] == identity.NAMESPACED_ROLE),
                         sorted(identity.bound_namespaces('ai-sdlc-production')))
        # No Tekton CI: no Role in openshift-pipelines.
        self.assertNotIn('pipelinesRole', identity.bootstrap_objects('ai-sdlc-production', False))
        self.assertNotIn('roleBinding:ai-sdlc-production', identity.bootstrap_objects(None, False))

    def test_the_guard_policies_are_out_of_the_installers_reach(self):
        identity = up.installer_identity
        objects = identity.bootstrap_objects('ai-sdlc-production', True)
        guards = [item for _, item in objects.values() if item['kind'].startswith('ValidatingAdmissionPolicy')]
        self.assertEqual(sorted({g['metadata']['name'] for g in guards}), sorted(identity.GUARD_POLICIES))
        for item in guards:
            name = item['metadata']['name']
            self.assertNotIn(name, identity.ADMISSION_POLICIES)
            for verb in ('update', 'patch', 'delete'):
                for resource in ('validatingadmissionpolicies', 'validatingadmissionpolicybindings'):
                    self.assertFalse(identity.covers('admissionregistration.k8s.io', resource, verb, name=name), (verb, name))
            if item['kind'] == 'ValidatingAdmissionPolicy':
                self.assertEqual(item['spec']['failurePolicy'], 'Fail')
                self.assertEqual(item['spec']['matchConditions'],
                                 [{'name': 'installer-service-account',
                                   'expression': "request.userInfo.username == '" + identity.USERNAME + "'"}])
            else:
                self.assertEqual(item['spec'], {'policyName': name, 'validationActions': ['Deny']})
        # Created before any role or binding of the identity.
        keys = list(objects)
        self.assertLess(max(keys.index(k) for k in keys if k.startswith('guardPolicy')), keys.index('clusterRole'))
        # Each guard check is a server-side dry run of a change RBAC allows
        # (with escalation: the installer holds every rule a role grants,
        # or bind on it), and every guard has one.
        checks = identity.guard_checks()
        self.assertEqual({policy for _, _, policy in checks}, set(identity.GUARD_POLICIES))
        rbac = 'rbac.authorization.k8s.io'
        bootstrap = {item['metadata']['name']: item for _, item in objects.values() if item['kind'] == 'ClusterRole'}
        for arguments, document, policy in checks:
            self.assertIn('--dry-run=server', arguments)
            self.assertIn(policy, identity.GUARD_POLICIES)
            item = json.loads(document) if document else None
            kind = item['kind'] if item else 'Namespace'
            namespace = item['metadata'].get('namespace') if item else None
            with self.subTest(kind=kind, policy=policy):
                if kind in ('RoleBinding', 'ClusterRoleBinding'):
                    self.assertTrue(identity.covers(rbac, kind.lower() + 's', 'create', namespace=namespace))
                    ref = item['roleRef']['name']
                    if ref in bootstrap:
                        # The delegation path: the installer's own ClusterRoles.
                        self.assertNotIn(ref, identity.CLUSTER_ROLES + identity.BIND_CLUSTER_ROLES + identity.PRODUCTION_ROLES
                                         + tuple(r for _, r in identity.ROLE_REFERENCES))
                        self.assertEqual(item['subjects'][0]['kind'], 'ServiceAccount')
                    else:
                        self.assertTrue(identity.covers(rbac, 'clusterroles', 'bind', name=ref, namespace=namespace))
                elif kind in ('Role', 'ClusterRole'):
                    self.assertTrue(identity.covers(rbac, kind.lower() + 's', 'create', namespace=namespace))
                    for rule in item['rules']:
                        self.assertTrue(identity.covers_rule(rule, namespace), rule)
                elif kind == 'Secret':
                    self.assertEqual(item['type'], identity.ACCOUNT_REQUEST_TYPE)
                    self.assertTrue(identity.covers('', 'secrets', 'create', namespace=namespace))
                    self.assertNotEqual(item['metadata']['annotations'][identity.ACCOUNT_ANNOTATION], identity.DELIVERY_PUSHER)
                else:
                    self.assertTrue(identity.covers('', 'namespaces', 'patch', name=arguments[2]))
        # The installer holds every rule of the ClusterRoles the delegation
        # checks bind, where they bind them: RBAC alone would allow them.
        for _, document, policy in checks:
            item = json.loads(document) if document else {}
            if item.get('kind') in ('RoleBinding', 'ClusterRoleBinding') and item['roleRef']['name'] in bootstrap:
                for rule in bootstrap[item['roleRef']['name']]['rules']:
                    self.assertTrue(identity.covers_rule(rule, item['metadata'].get('namespace')), rule)

    def test_go_cel_guard_fixture_is_the_current_rendering(self):
        # runtime/k8s/internal/tektontasks/openshift_installer_guard_cel_test.go
        # compiles and evaluates this fixture with the API server's CEL.
        fixture = install.ROOT / 'runtime/k8s/internal/tektontasks/testdata/openshift-installer-guard.yaml'
        self.assertEqual(fixture.read_text(), ''.join(
            '---\n' + json.dumps(policy, indent=2, sort_keys=True) + '\n'
            for policy, _ in up.installer_identity.guard_objects().values()),
            'regenerate the fixture from openshift_installer_identity.guard_objects()')

    def test_the_documented_table_is_the_cluster_role(self):
        text = (install.ROOT / 'docs/operations/openshift.md').read_text()
        for row in up.installer_identity.rules_table():
            self.assertIn(row, text)
        # The residual paths, as the plan prints them (escalationNote).
        self.assertIn('**Residual escalation paths.** ' + up.installer_identity.ESCALATION_NOTE + '\n', text)
        self.assertIn('State: unit-tested only', text)


PSA_DOMAIN = up.installer_identity.POD_SECURITY_PREFIX.rstrip('/')


class TransientReadRetryTests(unittest.TestCase):
    """#1243: a host resolver or network blip must not end a long, idempotent
    up; reads retry transient connectivity errors, nothing else."""

    DNS = ('Unable to connect to the server: dial tcp: lookup api.example on 127.0.0.53:53: '
           'server misbehaving\n')

    def cluster(self, results, clock=lambda: 0):
        calls, sleeps = [], []

        def run(command, **options):
            calls.append((command, options))
            code, out, err = results.pop(0) if len(results) > 1 else results[0]
            return SimpleNamespace(returncode=code, stdout=out, stderr=err)
        config = {'kubeconfig': '/k', 'context': 'c'}
        return up.Cluster(config, {'kubectl': 'kubectl', 'helm': 'helm'}, run, sleeps.append, clock), calls, sleeps

    def test_transient_dns_error_then_success_returns_the_object(self):
        cluster, calls, sleeps = self.cluster([(1, '', self.DNS), (0, json.dumps({'kind': 'KataConfig'}), '')])
        with redirect_stderr(io.StringIO()) as err:
            self.assertEqual(cluster.get('kataconfigs', 'example'), {'kind': 'KataConfig'})
        self.assertEqual(len(calls), 2)
        self.assertEqual(sleeps, [up.READ_BACKOFF_SECONDS[0]])
        self.assertIn('transient API error, retrying the read', err.getvalue())

    def test_persistent_transient_error_raises_after_the_bound(self):
        cluster, calls, sleeps = self.cluster([(1, '', self.DNS)])
        with redirect_stderr(io.StringIO()), self.assertRaisesRegex(ValueError, 'server misbehaving'):
            cluster.get('kataconfigs', 'example')
        self.assertEqual(len(calls), up.READ_ATTEMPTS)
        self.assertEqual(sleeps, list(up.READ_BACKOFF_SECONDS[:up.READ_ATTEMPTS - 1]))

    def test_forbidden_is_not_retried(self):
        cluster, calls, sleeps = self.cluster([(1, '', 'Error from server (Forbidden): kataconfigs is forbidden\n')])
        with self.assertRaisesRegex(ValueError, 'Forbidden'):
            cluster.get('kataconfigs', 'example')
        self.assertEqual((len(calls), sleeps), (1, []))

    def test_missing_resource_type_is_still_absent_without_retry(self):
        cluster, calls, _ = self.cluster([(1, '', 'error: the server doesn\'t have a resource type "kataconfigs"\n')])
        self.assertIsNone(cluster.get('kataconfigs', 'example'))
        self.assertEqual(len(calls), 1)

    def test_identity_retries_a_transient_error(self):
        cluster, calls, _ = self.cluster([(1, '', 'dial tcp 10.0.0.1:6443: connect: connection refused\n'),
                                          (0, 'uid-1', ''), (0, 'v1\nsecurity.openshift.io/v1\n', '')])
        with redirect_stderr(io.StringIO()):
            self.assertEqual(cluster.identity(), 'uid-1')
        self.assertEqual(len(calls), 3)

    def test_backoff_covers_every_retry(self):
        self.assertEqual(len(up.READ_BACKOFF_SECONDS), up.READ_ATTEMPTS - 1)
        self.assertLessEqual(sum(up.READ_BACKOFF_SECONDS), up.READ_RETRY_SECONDS)

    def test_retries_stop_at_the_time_budget(self):
        now = [0]
        cluster, calls, sleeps = self.cluster([(1, '', 'dial tcp: i/o timeout\n')], clock=lambda: now[0])
        cluster.sleep = lambda s: (sleeps.append(s), now.__setitem__(0, now[0] + s + 30))
        with redirect_stderr(io.StringIO()), self.assertRaisesRegex(ValueError, 'i/o timeout'):
            cluster.get('nodes')
        # Each attempt costs its backoff plus a 30 s request: the budget ends the retries early.
        self.assertLess(sum(sleeps) + 30 * len(sleeps), up.READ_RETRY_SECONDS + 30)
        self.assertLess(len(calls), up.READ_ATTEMPTS)

    def test_reads_inside_a_wait_stop_retrying_at_its_deadline(self):
        now = [0]
        cluster, calls, sleeps = self.cluster([(1, '', 'lookup api: server misbehaving\n')], clock=lambda: now[0])
        cluster.sleep = lambda s: (sleeps.append(s), now.__setitem__(0, now[0] + s))

        def check():
            try:
                cluster.get('runtimeclasses', 'kata')
            except ValueError as error:
                return False, str(error)
            return True, 'ok'
        with redirect_stderr(io.StringIO()), self.assertRaisesRegex(ValueError, 'Timed out after 30 s'):
            cluster.wait('kata', 30, check)
        self.assertLessEqual(now[0], 30 + up.POLL_SECONDS, 'reads never retry past the wait deadline')
        self.assertEqual(cluster.deadlines, [], 'the deadline is released')

    def test_identity_names_the_last_error(self):
        cluster, _, _ = self.cluster([(1, '', 'lookup api: server misbehaving\n')] * 5
                                     + [(1, '', 'dial tcp: connect: connection refused\n')])
        with redirect_stderr(io.StringIO()), self.assertRaisesRegex(ValueError, 'cluster identity.*connection refused'):
            cluster.identity()

    def test_list_reads_retry(self):
        cluster, calls, _ = self.cluster([(1, '', 'Unable to connect to the server: EOF\n'),
                                          (0, json.dumps({'items': [{'kind': 'Node'}]}), '')])
        with redirect_stderr(io.StringIO()):
            self.assertEqual(cluster.get('nodes'), [{'kind': 'Node'}])
        self.assertEqual(len(calls), 2)

    def test_api_groups_failure_is_named_not_reported_as_not_openshift(self):
        cluster, _, _ = self.cluster([(0, 'uid-1', ''), (1, '', 'error: You must be logged in to the server\n')])
        with self.assertRaisesRegex(ValueError, 'Cannot read the API groups'):
            cluster.identity()

    def test_helm_release_retries_a_transient_error(self):
        cluster, calls, _ = self.cluster([(1, '', 'Error: Kubernetes cluster unreachable: dial tcp: lookup api: '
                                                  'no such host\n'), (0, json.dumps([{'status': 'deployed'}]), '')])
        with redirect_stderr(io.StringIO()):
            self.assertEqual(up.helm_release(cluster), 'deployed')
        self.assertEqual(len(calls), 2)
        self.assertEqual([options.get('timeout') for _, options in calls], [up.HELM_LIST_SECONDS] * 2)

    def test_whoami_reads_through_the_retry(self):
        review = {'status': {'userInfo': {'username': 'admin', 'groups': ['system:authenticated']}}}
        cluster, calls, _ = self.cluster([(1, '', 'dial tcp: connect: connection refused\n'), (0, json.dumps(review), '')])
        with redirect_stderr(io.StringIO()):
            self.assertEqual(tekton_ci_install.whoami(cluster.read_runner, cluster.kubectl),
                             ('admin', ['system:authenticated']))
        self.assertEqual(len(calls), 2)
        self.assertEqual([options.get('timeout') for _, options in calls],
                         [tekton_ci_install.IDENTITY_PROCESS_SECONDS] * 2)

    def test_whoami_timeout_is_still_the_identity_value_error(self):
        cluster, calls, _ = self.cluster([(0, '', '')])

        def timed_out(command, **options):
            raise subprocess.TimeoutExpired(command, options.get('timeout'))
        cluster.run = timed_out
        with self.assertRaisesRegex(ValueError, 'Cannot read the installing identity'):
            tekton_ci_install.whoami(cluster.read_runner, cluster.kubectl)
        self.assertEqual(len(calls), 0, 'the runner never returned a result')

    def test_read_runner_refuses_check_true(self):
        cluster, calls, _ = self.cluster([(0, '', '')])
        with self.assertRaisesRegex(ValueError, 'check'):
            cluster.read_runner(cluster.kubectl + ['get', 'nodes'], check=True)
        self.assertEqual(calls, [])
        # check=False is exactly how read runs the command: accepted.
        cluster.read_runner(cluster.kubectl + ['get', 'nodes'], check=False)
        self.assertEqual(len(calls), 1)

    def test_a_bound_copy_reads_within_the_enclosing_waits_deadline(self):
        now = [0]
        cluster, calls, sleeps = self.cluster([(1, '', 'lookup api: server misbehaving\n')], clock=lambda: now[0])
        cluster.sleep = lambda s: (sleeps.append(s), now.__setitem__(0, now[0] + s))
        bound = cluster.bound({'kubeconfig': '/installer', 'context': 'installer'})
        self.assertIs(bound.deadlines, cluster.deadlines)

        def check():
            try:
                bound.get('runtimeclasses', 'kata')
            except ValueError as error:
                return False, str(error)
            return True, 'ok'
        with redirect_stderr(io.StringIO()), self.assertRaisesRegex(ValueError, 'Timed out after 30 s'):
            cluster.wait('kata', 30, check)
        self.assertLessEqual(now[0], 30 + up.POLL_SECONDS,
                             'a bound copy\'s reads never retry past the wait deadline')
        self.assertEqual(cluster.deadlines, [], 'the deadline is released')

    def test_nested_waits_release_their_deadlines(self):
        cluster, _, _ = self.cluster([(0, '', '')])

        def outer():
            self.assertEqual(cluster.wait('inner', 30, lambda: (True, 'inner done')), 'inner done')
            self.assertEqual(len(cluster.deadlines), 1, 'the inner wait released its deadline')
            return True, 'outer done'
        self.assertEqual(cluster.wait('outer', 30, outer), 'outer done')
        self.assertEqual(cluster.deadlines, [])

    def test_a_check_that_raises_releases_the_deadline(self):
        cluster, _, _ = self.cluster([(0, '', '')])

        def check():
            raise RuntimeError('the probe failed')
        with self.assertRaisesRegex(RuntimeError, 'the probe failed'):
            cluster.wait('a probe', 30, check)
        self.assertEqual(cluster.deadlines, [], 'the deadline is released')


# kubectl's stderr when the API server cannot call the sandboxed containers
# operator's webhook (its CSV Succeeded, its controller-manager not serving).
WEBHOOK_DOWN = ('Error from server (InternalError): error when creating "STDIN": Internal error occurred: failed calling '
                'webhook "vkataconfig.kb.io": failed to call webhook: Post "https://webhook-service.openshift-sandboxed-'
                'containers-operator.svc:443/validate-kataconfiguration-openshift-io-v1-kataconfig?timeout=10s": no '
                'endpoints available for service "webhook-service"\n')
API_DOWN = 'The connection to the server api.example.net:6443 was refused - did you specify the right host or port?\n'
SINGLE_NODE = (('sno-0', SCHEDULABLE_MASTER),)


class WebhookFake(FakeCluster):
    """The KataConfig create fails with create_failures (stderr, one per
    attempt, the last one repeated when sticky) before it succeeds."""

    def __init__(self, failures, sticky=False, **kwargs):
        super().__init__(**kwargs)
        self.failures, self.sticky, self.kata_attempts = list(failures), sticky, 0

    def __call__(self, command, **kwargs):
        argv = [str(c) for c in command]
        if argv[0] == 'kubectl' and argv[7:8] == ['create'] and 'input' in kwargs \
                and json.loads(kwargs['input'])['kind'] == 'KataConfig':
            self.kata_attempts += 1
            if self.failures:
                stderr = self.failures[0] if self.sticky else self.failures.pop(0)
                self.calls.append(argv)
                return completed('', 1, stderr)
        return super().__call__(command, **kwargs)


class RebootFake(FakeCluster):
    """The KataConfig rollout reboots the node(s): every kubectl call is
    refused for outage_seconds after the KataConfig is created."""

    def __init__(self, outage_seconds, **kwargs):
        super().__init__(**kwargs)
        self.outage_seconds, self.outage_until, self.refused = outage_seconds, None, 0

    def __call__(self, command, **kwargs):
        argv = [str(c) for c in command]
        if self.outage_until is not None and self.now < self.outage_until and argv[0] == 'kubectl':
            self.refused += 1
            self.calls.append(argv)
            return completed('', 1, API_DOWN)
        result = super().__call__(command, **kwargs)
        if (argv[0] == 'kubectl' and argv[7:8] == ['create'] and self.outage_until is None
                and json.loads(kwargs['input'])['kind'] == 'KataConfig' and result.returncode == 0):
            self.outage_until = self.now + self.outage_seconds
        return result


class SingleNodeKataTests(Base):
    """#1605: the first up on a fresh cluster with sandbox.mode kata creates
    the KataConfig as soon as the operator's CSV Succeeded, before its
    webhook serves (D1), and on single-node OpenShift the rollout reboots the
    only control-plane node, so the API server is down for minutes (D2)."""

    def up(self, fake):
        path = self.write(install={'deliveryRegistry': {'mode': 'zot'}})
        return self.main(['up', '--config', str(path)], fake)

    def test_a_create_refused_while_the_webhook_does_not_serve_is_retried(self):
        fake = WebhookFake([WEBHOOK_DOWN, WEBHOOK_DOWN])
        code, out = self.up(fake)
        self.assertEqual(code, 0)
        self.assertEqual(fake.kata_attempts, 3)
        self.assertIsNotNone(fake.find(up.KATA_CONFIG, 'cluster-kataconfig'))
        self.assertEqual(json.loads(out)['sandbox']['kataConfig']['action'], 'created')
        self.assertIn('admission webhook not serving yet, retrying the create of KataConfig cluster-kataconfig', self.stderr)
        self.assertIn('no endpoints available for service "webhook-service"', self.stderr)

    def test_a_webhook_that_never_serves_fails_within_the_bound_with_kubectl_stderr(self):
        fake = WebhookFake([WEBHOOK_DOWN], sticky=True)
        with self.assertRaises(ValueError) as caught:
            self.up(fake)
        message = str(caught.exception)
        self.assertIn('Cannot create KataConfig cluster-kataconfig (kubectl exit 1)', message)
        self.assertIn('failed calling webhook "vkataconfig.kb.io"', message)
        self.assertLessEqual(fake.kata_attempts, up.WEBHOOK_UNAVAILABLE_SECONDS // up.POLL_SECONDS + 1)
        self.assertGreater(fake.kata_attempts, 1)

    def test_a_webhook_denial_is_not_retried_and_shows_its_reason(self):
        denied = ('Error from server (Forbidden): error when creating "STDIN": admission webhook "vkataconfig.kb.io" '
                  'denied the request: KataConfig cluster-kataconfig already exists\n')
        fake = WebhookFake([denied], sticky=True)
        with self.assertRaisesRegex(ValueError, r'Cannot create KataConfig cluster-kataconfig \(kubectl exit 1\): .*'
                                                r'denied the request: KataConfig cluster-kataconfig already exists'):
            self.up(fake)
        self.assertEqual(fake.kata_attempts, 1)

    def test_create_keeps_secret_stderr_structural(self):
        fake = FakeCluster()
        fake.create_errors['Secret'] = ('The Secret "s" is invalid: data.token: Invalid value: "c2VjcmV0": bad\n'
                                        'Error from server (Invalid): error when creating "STDIN"\n')
        cluster = up.Cluster(up.load(self.write()), {'kubectl': 'kubectl', 'helm': 'helm'}, fake, fake.sleep, fake.clock)
        with self.assertRaises(ValueError) as caught:
            cluster.create({'kind': 'Secret', 'metadata': {'name': 's', 'namespace': 'n'}, 'data': {'token': 'c2VjcmV0'}})
        self.assertNotIn('c2VjcmV0', str(caught.exception))
        self.assertIn('Cannot create Secret n/s (kubectl exit 1): Error from server (Invalid) (detail withheld)',
                      str(caught.exception))

    def test_single_node_up_waits_through_the_reboot_outage(self):
        fake = RebootFake(600, nodes=SINGLE_NODE)
        code, out = self.up(fake)
        self.assertEqual(code, 0)
        self.assertGreater(fake.refused, 0)
        self.assertGreaterEqual(fake.now, 600, 'the wait outlasted the outage')
        self.assertGreater(600, up.READ_RETRY_SECONDS, 'longer than one read may retry')
        self.assertEqual(json.loads(out)['sandbox']['runtimeClass'], 'RuntimeClass kata present; installed on sno-0')
        self.assertIn('reboots the only control-plane node', self.stderr)
        self.assertIn('the API server is back after', self.stderr)

    def test_single_node_outage_longer_than_kata_seconds_times_out(self):
        fake = RebootFake(10 ** 6, nodes=SINGLE_NODE)
        with self.assertRaisesRegex(ValueError, r'Timed out after 3600 s waiting for the kata runtime.*API server '
                                                r'unavailable for \d+ s .*was refused'):
            self.up(fake)
        self.assertLess(fake.now, up.DEFAULT_TIMEOUTS['kataSeconds'] + up.READ_RETRY_SECONDS + 2 * up.POLL_SECONDS)

    def test_a_cluster_with_several_control_plane_nodes_still_fails_on_an_outage(self):
        # The reboots go one node at a time there: an unreachable API server
        # is a failure, as before.
        for nodes in (COMPACT_NODES, MIXED_NODES):
            with self.subTest(len(nodes)):
                fake = RebootFake(600, nodes=nodes)
                with self.assertRaisesRegex(ValueError, 'Cannot read .*was refused'):
                    self.up(fake)
                self.assertNotIn('reboots the only control-plane node', self.stderr)

    def test_reboots_api_server(self):
        master = node('m', *SCHEDULABLE_MASTER)
        worker = node('w', 'worker')
        selector = {'matchExpressions': [{'key': 'node-role.kubernetes.io/master', 'operator': 'DoesNotExist'}]}
        self.assertTrue(up.reboots_api_server([master], None))
        self.assertTrue(up.reboots_api_server([master, worker], {'matchLabels': {'node-role.kubernetes.io/worker': ''}}))
        self.assertFalse(up.reboots_api_server([master, worker], selector))
        self.assertFalse(up.reboots_api_server([node('m%d' % i, *SCHEDULABLE_MASTER) for i in range(3)], None))
        self.assertFalse(up.reboots_api_server([worker], None))

    def test_the_plan_states_the_webhook_retry_and_the_single_node_wait(self):
        code, out = self.main(['up', '--config', str(self.write()), '--plan'])
        self.assertEqual(code, 0)
        step = next(s for s in json.loads(out)['steps'] if s['step'] == 'kataconfig')
        self.assertIn('single-node', step['note'])
        self.assertIn('%d s' % up.WEBHOOK_UNAVAILABLE_SECONDS, step['webhook'])


if __name__ == '__main__':
    unittest.main()
