"""Test rendered installation contracts rather than template text."""
import hashlib
import json
import os
from pathlib import Path
import subprocess
import tempfile
import copy
import unittest
import yaml

ROOT = Path(__file__).resolve().parents[1]
CHART = ROOT / 'runtime/k8s/deploy/helm/ai-sdlc-k8s-runtime'
LOCAL = ROOT / 'runtime/k8s/deploy/local/values.yaml'
HELM = os.environ.get('AI_SDLC_TEST_HELM', 'helm')


class ChartTests(unittest.TestCase):
    def render(self, *args):
        return subprocess.run([HELM, 'template', 'ai-sdlc', str(CHART), '--namespace', 'ai-sdlc-runtime', '-f', str(LOCAL), *args], capture_output=True, text=True)

    def build_values(self):
        inner = {'repository': 'os-santiago/saferus', 'environment': 'ai-sdlc-production', 'autonomy': 'auto-merge-low', 'freeze': False}
        outer = dict(inner, autonomy='auto-deploy')
        installed = {'version': 'ai-sdlc.build-installation/v1', 'inner': inner, 'outer': outer,
                     'profile': {'deniedTargets': [{'host': '10.96.0.1', 'port': 443}, {'host': '10.96.0.2', 'port': 443}]}}
        return {'runtime': {'mode': 'verification'}, 'verifier': {'digest': 'sha256:'+'a'*64},
                'review': {'enabled': True, 'configJSON': '{}'}, 'publication': {'enabled': True},
                'merge': {'enabled': True, 'configJSON': '{}'}, 'authority': {'policyJSON': json.dumps(inner)},
                'build': {'enabled': True, 'digest': 'sha256:'+'b'*64, 'configJSON': json.dumps(installed), 'outerPolicyJSON': json.dumps(outer)}}

    def render_build(self, values, *args):
        with tempfile.NamedTemporaryFile(mode='w', suffix='.json') as file:
            json.dump(values, file); file.flush()
            return self.render('-f', file.name, *args)

    def test_build_controller_has_only_original_workload_authority_and_private_identity(self):
        for global_policy in ('true', 'false'):
            result = self.render_build(self.build_values(), '--set', 'networkPolicy.enabled='+global_policy)
            self.assertEqual(result.returncode, 0, result.stderr)
            docs = [d for d in yaml.safe_load_all(result.stdout) if d]
            deployment = next(d for d in docs if d['kind']=='Deployment' and d['metadata']['name']=='ai-sdlc-build-controller')
            pod = deployment['spec']['template']['spec']; container = pod['containers'][0]
            self.assertEqual(len(pod['containers']), 1)
            self.assertEqual(pod['serviceAccountName'], 'ai-sdlc-build-controller')
            self.assertFalse(pod['automountServiceAccountToken'])
            self.assertTrue(container['securityContext']['readOnlyRootFilesystem'])
            self.assertEqual(container['image'], 'quay.io/os-santiago/ai-sdlc@sha256:'+'b'*64)
            self.assertEqual({v['secret']['secretName'] for v in pod['volumes'] if 'secret' in v}, {'ai-sdlc-identity-build-controller'})
            self.assertEqual(next(e for e in container['env'] if e['name']=='DATABASE_URL')['valueFrom']['secretKeyRef']['name'], 'ai-sdlc-database-build-controller')
            roles=[d for d in docs if d['kind'] in ('Role','ClusterRole') and d['metadata']['name'] in ('ai-sdlc-build-controller','ai-sdlc-build-inventory')]
            writes=[]
            for role in roles:
                for rule in role['rules']:
                    self.assertFalse(set(rule['verbs']) & {'patch','update','*','deletecollection'})
                    if set(rule['verbs']) & {'create','delete'}: writes.append((role['metadata']['namespace'],rule['resources']))
                    if 'secrets' in rule['resources']: self.assertEqual(rule['resourceNames'],['registry-auth'])
            self.assertEqual(writes,[('ai-sdlc-builds',['pipelineruns'])])
            policy=next(d for d in docs if d['kind']=='NetworkPolicy' and d['metadata']['name']=='ai-sdlc-build-controller')
            self.assertEqual(policy['spec']['ingress'][0]['from'][0]['podSelector']['matchLabels']['app.kubernetes.io/component'],'relay')
            self.assertEqual({p['ipBlock']['cidr'] for r in policy['spec']['egress'] for p in r['to'] if 'ipBlock' in p},{'10.96.0.1/32','10.96.0.2/32'})
            if global_policy=='true':
                general=next(d for d in docs if d['kind']=='NetworkPolicy' and d['metadata']['name']=='ai-sdlc-internal')
                self.assertIn({'key':'app.kubernetes.io/component','operator':'NotIn','values':['build-controller']},general['spec']['podSelector']['matchExpressions'])
            config=next(d['data'] for d in docs if d['kind']=='ConfigMap' and 'AI_SDLC_RELAY_ROUTES' in d.get('data',{}))
            self.assertEqual(config['AI_SDLC_BUILD'],'true')
            self.assertEqual(json.loads(config['AI_SDLC_RELAY_ROUTES'])['build-merged'],'http://ai-sdlc-build-controller:8088/internal/build-merged')

    def test_build_rejects_partial_authority_configuration(self):
        for fault in ('review','publication','merge','digest','outer','repository'):
            values=self.build_values()
            if fault in ('review','publication','merge'): values[fault]['enabled']=False
            elif fault=='digest': values['build']['digest']=''
            elif fault=='outer': values['build']['outerPolicyJSON']='{}'
            else: values['authority']['policyJSON']=json.dumps({'repository':'os-santiago/homedir'})
            self.assertNotEqual(self.render_build(values).returncode,0,fault)

    def test_released_openshift_route_value_still_renders_unchanged(self):
        # deploy/local/values.yaml of every release up to v0.2.0-beta.1 carried this
        # fragment; Helm keeps it as a supplied value and the upgrade tools re-render
        # recorded installations with the current chart (#1597 step 3).
        released = {'openshift': {'route': {'enabled': False}}}
        profile = ['-f', str(ROOT / 'runtime/k8s/deploy/local/profiles/verification.json'),
                   '--set-string', 'verifier.digest=sha256:'+'a'*64]
        with tempfile.NamedTemporaryFile(mode='w', suffix='.json') as file:
            json.dump(released, file); file.flush()
            for openshift in ('false', 'true'):
                with self.subTest(openshift=openshift):
                    platform = ['--set', 'openshift.enabled='+openshift]
                    baseline = self.render(*profile, *platform)
                    recorded = self.render(*profile, '-f', file.name, *platform)
                    self.assertEqual(baseline.returncode, 0, baseline.stderr)
                    self.assertEqual(recorded.returncode, 0, recorded.stderr)
                    self.assertEqual(recorded.stdout, baseline.stdout)
                    self.assertNotIn('route.openshift.io', recorded.stdout)
            host = self.render(*profile, '-f', file.name, '--set', 'openshift.route.host=admission.example.test')
            self.assertEqual(host.returncode, 0, host.stderr)
            self.assertNotIn('admission.example.test', host.stdout)
        refused = self.render(*profile, '--set', 'openshift.route.enabled=true')
        self.assertNotEqual(refused.returncode, 0)
        self.assertIn('/openshift/route/enabled', refused.stderr)

    def test_verifier_effective_namespace_and_required_egress_without_global_policy(self):
        result = self.render('-f', str(ROOT / 'runtime/k8s/deploy/local/profiles/verification.json'),
                             '--set-string', 'verifier.digest=sha256:'+'a'*64,
                             '--set', 'namespace.name=effective-runtime', '--set', 'networkPolicy.enabled=false',
                             '--set', 'networkPolicy.databaseEgressCIDRs[0]=192.0.2.1/32')
        self.assertEqual(result.returncode, 0, result.stderr)
        docs = [d for d in yaml.safe_load_all(result.stdout) if d]
        for doc in docs:
            if doc['metadata']['name'] in ('ai-sdlc-verifier', 'ai-sdlc-verification-controller', 'ai-sdlc-verifier-egress'):
                self.assertEqual(doc['metadata']['namespace'], 'effective-runtime')
        binding = next(d for d in docs if d['kind']=='RoleBinding' and d['metadata']['namespace']=='ai-sdlc-verifiers')
        self.assertEqual(binding['subjects'][0]['namespace'], 'effective-runtime')
        policy = next(d for d in docs if d['kind']=='NetworkPolicy' and d['metadata']['name']=='ai-sdlc-verifier-egress')
        ports = {(p['protocol'],p['port']) for rule in policy['spec']['egress'] for p in rule['ports']}
        self.assertTrue({('UDP',53),('TCP',53),('TCP',5432)} <= ports)
        self.assertTrue(any(peer.get('ipBlock',{}).get('cidr')=='192.0.2.1/32'
                            for rule in policy['spec']['egress'] for peer in rule['to']))

    def test_independent_components_persistence_and_policy(self):
        result = self.render()
        self.assertEqual(result.returncode, 0, result.stderr)
        docs = [d for d in yaml.safe_load_all(result.stdout) if d]
        deployments = [d for d in docs if d['kind'] == 'Deployment']
        self.assertEqual(len(deployments), 6)
        services = {d['metadata']['name'] for d in docs if d['kind'] == 'Service'}
        for deployment in deployments:
            pod = deployment['spec']['template']['spec']
            self.assertEqual(len(pod['containers']), 1)
            self.assertFalse(pod['automountServiceAccountToken'])
            container = pod['containers'][0]
            self.assertTrue(container['securityContext']['readOnlyRootFilesystem'])
            self.assertFalse(container['securityContext']['allowPrivilegeEscalation'])
            self.assertIn(deployment['metadata']['name'], services)
            self.assertTrue(any(v['name'] == 'contract' for v in container['volumeMounts']))
            component = deployment['metadata']['labels']['app.kubernetes.io/component']
            database = next(e for e in container['env'] if e['name'] == 'DATABASE_URL')
            self.assertEqual(database['valueFrom']['secretKeyRef']['name'], 'ai-sdlc-database-' + component)
            identity = next(v for v in pod['volumes'] if v['name'] == 'identity')
            self.assertEqual(identity['secret']['secretName'], 'ai-sdlc-identity-' + component)
            self.assertFalse(any(v.get('secret', {}).get('secretName') == 'ai-sdlc-database-roles' for v in pod['volumes']))
        migrator = next(d for d in docs if d['kind'] == 'Job')
        pod = migrator['spec']['template']['spec']
        self.assertFalse(pod['automountServiceAccountToken'])
        self.assertEqual(pod['containers'][0]['args'], ['migrate'])
        self.assertEqual(migrator['spec']['activeDeadlineSeconds'], 300)
        postgres = next(d for d in docs if d['kind'] == 'StatefulSet')
        self.assertEqual(postgres['spec']['persistentVolumeClaimRetentionPolicy']['whenDeleted'], 'Retain')
        config = next(d['data'] for d in docs if d['kind'] == 'ConfigMap' and 'AI_SDLC_RELAY_ROUTES' in d.get('data', {}))
        self.assertEqual(config['AI_SDLC_RUNTIME_MODE'], 'maintenance')
        for url in json.loads(config['AI_SDLC_RELAY_ROUTES']).values():
            self.assertNotIn('localhost', url)
            self.assertIn(url.split('/')[2].split(':')[0], services)
        self.assertFalse(any(d['kind'] == 'Secret' for d in docs))

    def test_candidate_isolates_gateway_credentials_and_executor_authority(self):
        result = self.render('-f', str(ROOT / 'runtime/k8s/deploy/local/profiles/candidate.json'),
                             '-f', str(ROOT / 'runtime/k8s/deploy/local/images.lock.json'))
        self.assertEqual(result.returncode, 0, result.stderr)
        docs = [d for d in yaml.safe_load_all(result.stdout) if d]
        worker = next(d for d in docs if d['kind'] == 'Deployment' and d['metadata']['name'] == 'ai-sdlc-worker')
        pod = worker['spec']['template']['spec']
        self.assertEqual(pod['serviceAccountName'], 'ai-sdlc-execution-controller')
        self.assertFalse(pod['automountServiceAccountToken'])
        controller, gateway = pod['containers']
        self.assertEqual(gateway['name'], 'model-gateway')
        self.assertEqual({v['name'] for v in gateway['volumeMounts']}, {'model-auth', 'model-home'})
        self.assertNotIn('model-auth', {v['name'] for v in controller['volumeMounts']})
        self.assertNotIn('DATABASE_URL', {v['name'] for v in gateway['env']})
        role = next(d for d in docs if d['kind'] == 'Role')
        self.assertEqual(role['metadata']['namespace'], 'ai-sdlc-executors')
        exec_rule = next(r for r in role['rules'] if r['resources'] == ['pods/exec'])
        self.assertEqual(set(exec_rule['verbs']), {'get', 'create'})
        for rule in role['rules']:
            self.assertFalse(set(rule['resources']) & {'secrets', '*', 'deployments'})
            self.assertFalse(set(rule['verbs']) & {'*', 'update', 'patch', 'list'})
        policy = next(d for d in docs if d['kind'] == 'NetworkPolicy' and d['metadata']['namespace'] == 'ai-sdlc-executors')
        self.assertEqual(policy['spec']['policyTypes'], ['Ingress', 'Egress'])
        self.assertNotIn('egress', policy['spec'])
        self.assertTrue(any(d['kind'] == 'ResourceQuota' for d in docs))

    def test_unsupported_live_mode_and_conflicting_databases_fail(self):
        for args in (['--set', 'runtime.mode=active'], ['--set', 'postgres.cloudNativePG.enabled=true'], ['--set', 'runtime.typo=true']):
            self.assertNotEqual(self.render(*args).returncode, 0)

    def test_published_lock_uses_exact_digests(self):
        lock = ROOT / 'runtime/k8s/deploy/local/images.lock.json'
        if not lock.exists(): self.skipTest('Image publication not completed yet')
        result = self.render('-f', str(lock))
        self.assertEqual(result.returncode, 0, result.stderr)
        docs = [d for d in yaml.safe_load_all(result.stdout) if d and d['kind'] in ('Deployment', 'Job')]
        self.assertEqual(len(docs), 7)
        for doc in docs:
            image = doc['spec']['template']['spec']['containers'][0]['image']
            self.assertRegex(image, r'^quay.io/os-santiago/ai-sdlc@sha256:[a-f0-9]{64}$')

    def test_shadow_github_credential_is_mounted_only_in_intake(self):
        result = self.render('-f', str(ROOT / 'runtime/k8s/deploy/local/profiles/shadow.json'))
        self.assertEqual(result.returncode, 0, result.stderr)
        docs = [d for d in yaml.safe_load_all(result.stdout) if d and d['kind'] == 'Deployment']
        for doc in docs:
            name = doc['metadata']['labels']['app.kubernetes.io/component']
            pod = doc['spec']['template']['spec']
            secrets = [v.get('secret', {}).get('secretName') for v in pod['volumes']]
            self.assertEqual('ai-sdlc-github-client' in secrets, name == 'intake')
            env = pod['containers'][0]['env']
            self.assertFalse(any(e['name'] == 'MODEL_API_KEY' for e in env))

    def test_public_https_egress_is_limited_to_shadow_intake(self):
        for profile in ('maintenance', 'shadow'):
            result = self.render('-f', str(ROOT / ('runtime/k8s/deploy/local/profiles/' + profile + '.json')))
            self.assertEqual(result.returncode, 0, result.stderr)
            policies = [d for d in yaml.safe_load_all(result.stdout) if d and d['kind'] == 'NetworkPolicy']
            public = [(p, rule) for p in policies for rule in p['spec'].get('egress', [])
                      if any(peer.get('ipBlock', {}).get('cidr') == '0.0.0.0/0' for peer in rule.get('to', []))]
            self.assertEqual(len(public), 1 if profile == 'shadow' else 0)
            for policy, rule in public:
                self.assertEqual(policy['spec']['podSelector']['matchLabels']['app.kubernetes.io/component'], 'intake')
                self.assertEqual(rule['ports'], [{'protocol': 'TCP', 'port': 443}])
                self.assertIn('169.254.0.0/16', rule['to'][0]['ipBlock']['except'])

    def test_credential_refresh_replaces_only_worker_pod_template(self):
        templates = []
        for revision in ('101', '102'):
            result = self.render('-f', str(ROOT / 'runtime/k8s/deploy/local/profiles/candidate.json'),
                                 '--set-string', 'candidate.credentialRevision=' + revision)
            self.assertEqual(result.returncode, 0, result.stderr)
            docs = [d for d in yaml.safe_load_all(result.stdout) if d and d['kind'] == 'Deployment']
            templates.append({d['metadata']['name']: d['spec']['template'] for d in docs})
        changed = {name for name in templates[0] if templates[0][name] != templates[1][name]}
        self.assertEqual(changed, {'ai-sdlc-worker'})

    def test_verifier_is_separate_and_can_only_manage_offline_validation(self):
        self.assertNotEqual(self.render('--set', 'runtime.mode=verification').returncode, 0)
        result = self.render('--set', 'runtime.mode=verification', '--set', 'verifier.digest=sha256:' + 'a' * 64)
        self.assertEqual(result.returncode, 0, result.stderr)
        docs = [d for d in yaml.safe_load_all(result.stdout) if d]
        verifier = next(d for d in docs if d['kind'] == 'Deployment' and d['metadata']['name'] == 'ai-sdlc-verifier')
        pod = verifier['spec']['template']['spec']
        self.assertEqual(pod['serviceAccountName'], 'ai-sdlc-verification-controller')
        self.assertFalse(pod['automountServiceAccountToken'])
        self.assertEqual(len(pod['containers']), 1)
        secrets = {v.get('secret', {}).get('secretName') for v in pod['volumes']} - {None}
        self.assertEqual(secrets, {'ai-sdlc-identity-verifier'})
        for rule in next(d for d in docs if d['kind'] == 'Role' and d['metadata']['namespace'] == 'ai-sdlc-verifiers')['rules']:
            self.assertFalse(set(rule['resources']) & {'secrets', 'pods/exec', '*', 'deployments'})
            self.assertFalse(set(rule['verbs']) & {'*', 'patch', 'update'})
        policy = next(d for d in docs if d['kind'] == 'NetworkPolicy' and d['metadata']['namespace'] == 'ai-sdlc-verifiers')
        self.assertEqual(policy['spec'], {'podSelector': {}, 'policyTypes': ['Ingress', 'Egress']})
        config = next(d['data'] for d in docs if d['kind'] == 'ConfigMap' and 'AI_SDLC_RELAY_ROUTES' in d.get('data', {}))
        routes = json.loads(config['AI_SDLC_RELAY_ROUTES'])
        self.assertEqual(set(routes), {'admit-issue', 'plan-admission', 'execute-work', 'verify-artifact'})
        self.assertEqual(routes['verify-artifact'], 'http://ai-sdlc-verifier:8087/internal/verify-artifact')

    def sandbox_docs(self, values=None):
        values = dict(values or {}, runtime={'mode': 'verification'}, verifier={'digest': 'sha256:' + 'a' * 64})
        result = self.render_build(values)
        return result, [d for d in yaml.safe_load_all(result.stdout) if d] if result.returncode == 0 else []

    def test_sandbox_runtime_class_preflight_is_one_read_only_name(self):
        result, docs = self.sandbox_docs()
        self.assertEqual(result.returncode, 0, result.stderr)
        role = next(d for d in docs if d['kind'] == 'ClusterRole' and d['metadata']['name'] == 'ai-sdlc-sandbox-runtime-class')
        self.assertEqual(role['rules'], [{'apiGroups': ['node.k8s.io'], 'resources': ['runtimeclasses'],
                                          'resourceNames': ['ai-sdlc-offline'], 'verbs': ['get']}])
        binding = next(d for d in docs if d['kind'] == 'ClusterRoleBinding' and d['metadata']['name'] == 'ai-sdlc-sandbox-runtime-class')
        self.assertEqual(binding['roleRef'], {'apiGroup': 'rbac.authorization.k8s.io', 'kind': 'ClusterRole', 'name': 'ai-sdlc-sandbox-runtime-class'})
        self.assertEqual({(s['name'], s['namespace']) for s in binding['subjects']},
                         {('ai-sdlc-execution-controller', 'ai-sdlc-runtime'), ('ai-sdlc-verification-controller', 'ai-sdlc-runtime')})
        # Candidate binds only the worker; maintenance creates no sandbox pods.
        candidate = self.render('-f', str(ROOT / 'runtime/k8s/deploy/local/profiles/candidate.json'))
        self.assertEqual(candidate.returncode, 0, candidate.stderr)
        binding = next(d for d in yaml.safe_load_all(candidate.stdout) if d and d['kind'] == 'ClusterRoleBinding' and d['metadata']['name'] == 'ai-sdlc-sandbox-runtime-class')
        self.assertEqual([s['name'] for s in binding['subjects']], ['ai-sdlc-execution-controller'])
        maintenance = self.render()
        self.assertEqual(maintenance.returncode, 0, maintenance.stderr)
        self.assertNotIn('sandbox-runtime-class', maintenance.stdout)

    def test_generator_tools_role_is_opt_in_and_scoped_to_the_ci_namespace(self):
        profile = str(ROOT / 'runtime/k8s/deploy/local/profiles/candidate.json')
        plain = self.render('-f', profile)
        self.assertEqual(plain.returncode, 0, plain.stderr)
        self.assertNotIn('ai-sdlc-generator-tools', plain.stdout)
        enabled = self.render('-f', profile, '--set', 'candidate.generatorTools=true')
        self.assertEqual(enabled.returncode, 0, enabled.stderr)
        docs = [d for d in yaml.safe_load_all(enabled.stdout) if d and d['metadata'].get('name') == 'ai-sdlc-generator-tools']
        self.assertEqual(sorted((d['kind'], d['metadata']['namespace']) for d in docs), [('Role', 'ai-sdlc-ci'), ('RoleBinding', 'ai-sdlc-ci')])
        role = next(d for d in docs if d['kind'] == 'Role')
        self.assertEqual(role['rules'], [{'apiGroups': ['tekton.dev'], 'resources': ['pipelineruns'], 'verbs': ['create', 'get', 'patch', 'list']},
                                         {'apiGroups': [''], 'resources': ['configmaps'], 'verbs': ['create', 'patch', 'delete', 'list']}])
        binding = next(d for d in docs if d['kind'] == 'RoleBinding')
        self.assertEqual(binding['subjects'], [{'kind': 'ServiceAccount', 'name': 'ai-sdlc-execution-controller', 'namespace': 'ai-sdlc-runtime'}])
        maintenance = self.render('--set', 'candidate.generatorTools=true')
        self.assertEqual(maintenance.returncode, 0, maintenance.stderr)
        self.assertNotIn('ai-sdlc-generator-tools', maintenance.stdout)

    def test_configured_sandbox_runtime_class_must_match_installed_documents(self):
        kata = {'candidate': {'configJSON': json.dumps({'placement': {'RuntimeClass': 'kata'}})}}
        default = {'candidate': {'configJSON': json.dumps({'placement': {}})}}
        result, docs = self.sandbox_docs(dict(kata, sandbox={'runtimeClassName': 'kata'},
                                              review={'enabled': True, 'configJSON': json.dumps({'runtimeClass': 'kata'})}))
        self.assertEqual(result.returncode, 0, result.stderr)
        role = next(d for d in docs if d['kind'] == 'ClusterRole' and d['metadata']['name'] == 'ai-sdlc-sandbox-runtime-class')
        self.assertEqual(role['rules'][0]['resourceNames'], ['kata'])
        # Default documents omit the class; they match only the default value.
        result = self.sandbox_docs(dict(default, review={'enabled': True, 'configJSON': '{}'}))[0]
        self.assertEqual(result.returncode, 0, result.stderr)
        # The runtime matches field names case-insensitively; so does the chart.
        lower = {'candidate': {'configJSON': json.dumps({'placement': {'runtimeClass': 'kata'}})}}
        result = self.sandbox_docs(dict(lower, sandbox={'runtimeClassName': 'kata'},
                                        review={'enabled': True, 'configJSON': json.dumps({'RUNTIMECLASS': 'kata'})}))[0]
        self.assertEqual(result.returncode, 0, result.stderr)
        result = self.sandbox_docs({'candidate': {'configJSON': json.dumps({'Placement': {'RuntimeClass': 'kata'}})},
                                    'sandbox': {'runtimeClassName': 'kata'}})[0]
        self.assertEqual(result.returncode, 0, result.stderr)
        # Go folds U+017F and U+212A onto "s" and "k"; Sprig's lower does not
        # fold U+017F. Such a spelling is refused instead of being missed.
        long_s = {'candidate': {'configJSON': json.dumps({'placement': {'RuntimeClaſs': 'kata'}})}}
        long_s_review = dict(default, review={'enabled': True, 'configJSON': json.dumps({'runtimeclaſs': 'ai-sdlc-offline'})})
        long_s_both = {'candidate': {'configJSON': json.dumps({'placement': {'RuntimeClass': 'kata', 'RuntimeClasſ': 'kata'}})}}
        for values in (long_s, dict(long_s, sandbox={'runtimeClassName': 'kata'}), long_s_review,
                       dict(long_s_both, sandbox={'runtimeClassName': 'kata'})):
            with self.subTest(values=values):
                result = self.sandbox_docs(values)[0]
                self.assertNotEqual(result.returncode, 0)
                self.assertIn('non-ASCII spelling', result.stderr)
        # A non-ASCII key that folds to no field is left alone, as in Go and
        # the installer; that includes U+0130, which Sprig's lower (not Go's
        # JSON decoder) maps to "i".
        for key in ('RuntimeClasś', 'runtİmeClass'):
            other = {'candidate': {'configJSON': json.dumps({'placement': {key: 'kata'}})}}
            with self.subTest(key=key):
                result = self.sandbox_docs(other)[0]
                self.assertEqual(result.returncode, 0, result.stderr)
        both = {'candidate': {'configJSON': json.dumps({'placement': {'RuntimeClass': 'kata', 'runtimeclass': 'kata'}})}}
        two_placements = {'candidate': {'configJSON': json.dumps({'placement': {}, 'PLACEMENT': {'RuntimeClass': 'kata'}})}}
        for values in (lower, dict(default, review={'enabled': True, 'configJSON': json.dumps({'RuntimeClass': 'kata'})}),
                       dict(both, sandbox={'runtimeClassName': 'kata'}),
                       dict(two_placements, sandbox={'runtimeClassName': 'kata'}), two_placements,
                       {'candidate': {'configJSON': json.dumps({'placement': []})}},
                       dict(default, sandbox={'runtimeClassName': 'kata'}), kata,
                       dict(kata, sandbox={'runtimeClassName': 'kata'}, review={'enabled': True, 'configJSON': '{}'}),
                       {'sandbox': {'runtimeClassName': 'Kata'}}, {'sandbox': {'runtimeClassName': 'kata/../x'}},
                       {'sandbox': {'runtimeClassName': ''}}, {'sandbox': {'runtimeClassName': None}}):
            with self.subTest(values=values):
                self.assertNotEqual(self.sandbox_docs(values)[0].returncode, 0)

    def test_openshift_quotas_reserve_the_platform_configmaps(self):
        # OpenShift injects openshift-service-ca.crt and OpenShift Pipelines
        # config-service-cabundle and config-trusted-cabundle into every
        # namespace; without a reserve they fill the workload quota and every
        # verification ConfigMap create is refused (issue #1186).
        review = {'review': {'enabled': True, 'configJSON': '{}'}}
        counts = {}
        for openshift in (False, True):
            result, docs = self.sandbox_docs(dict(review, openshift={'enabled': openshift}))
            self.assertEqual(result.returncode, 0, result.stderr)
            counts[openshift] = {d['metadata']['name']: d['spec']['hard']['configmaps'] for d in docs if d['kind'] == 'ResourceQuota' and 'configmaps' in d['spec']['hard']}
        self.assertEqual(counts[False], {'executor-bounds': '8', 'verifier-bounds': '4', 'reviewer-bounds': '4'})
        self.assertEqual(counts[True], {'executor-bounds': '11', 'verifier-bounds': '7', 'reviewer-bounds': '7'})
        # A project verifier quota and a sandbox overhead keep the reserve.
        project = {'requests.cpu': '1500m', 'requests.memory': '3Gi', 'limits.cpu': '6', 'limits.memory': '6Gi'}
        for values in ({'project': {'verifierQuota': project}}, {'sandbox': {'podOverhead': {'cpu': '100m', 'memory': '50Mi'}}}):
            with self.subTest(values=values):
                result, docs = self.sandbox_docs(dict(values, openshift={'enabled': True}))
                self.assertEqual(result.returncode, 0, result.stderr)
                hard = next(d['spec']['hard'] for d in docs if d['kind'] == 'ResourceQuota' and d['metadata']['name'] == 'verifier-bounds')
                self.assertEqual(hard['configmaps'], '7')

    def test_sandbox_pod_overhead_adds_exact_quota_headroom(self):
        result, docs = self.sandbox_docs({'review': {'enabled': True, 'configJSON': '{}'},
                                          'sandbox': {'podOverhead': {'cpu': '250m', 'memory': '350Mi'}}})
        self.assertEqual(result.returncode, 0, result.stderr)
        quotas = {d['metadata']['name']: d['spec']['hard'] for d in docs if d['kind'] == 'ResourceQuota'}
        self.assertEqual(quotas['executor-bounds'], {'pods': '4', 'configmaps': '8', 'requests.cpu': '2000m', 'requests.memory': '2424Mi', 'limits.cpu': '7000m', 'limits.memory': '5496Mi'})
        self.assertEqual(quotas['verifier-bounds'], {'pods': '4', 'configmaps': '4', 'requests.cpu': '2000m', 'requests.memory': '2424Mi', 'limits.cpu': '5000m', 'limits.memory': '3448Mi'})
        self.assertEqual(quotas['reviewer-bounds'], {'pods': '2', 'configmaps': '4', 'requests.cpu': '1500m', 'requests.memory': '1724Mi', 'limits.cpu': '4500m', 'limits.memory': '2748Mi'})
        config = next(d['data'] for d in docs if d['kind'] == 'ConfigMap' and 'AI_SDLC_RUNTIME_MODE' in d.get('data', {}))
        self.assertEqual((config['AI_SDLC_SANDBOX_POD_OVERHEAD_CPU'], config['AI_SDLC_SANDBOX_POD_OVERHEAD_MEMORY']), ('250m', '350Mi'))
        # A project quota is extended too; without an overhead nothing changes.
        project = {'requests.cpu': '1500m', 'requests.memory': '3Gi', 'limits.cpu': '6', 'limits.memory': '6Gi'}
        result, docs = self.sandbox_docs({'project': {'verifierQuota': project}, 'sandbox': {'podOverhead': {'cpu': '100m', 'memory': ''}}})
        self.assertEqual(result.returncode, 0, result.stderr)
        hard = next(d['spec']['hard'] for d in docs if d['kind'] == 'ResourceQuota' and d['metadata']['name'] == 'verifier-bounds')
        self.assertEqual(hard, {'pods': '4', 'configmaps': '4', 'requests.cpu': '1900m', 'requests.memory': '3072Mi', 'limits.cpu': '6400m', 'limits.memory': '6144Mi'})
        result, docs = self.sandbox_docs()
        self.assertNotIn('SANDBOX_POD_OVERHEAD', result.stdout)
        hard = next(d['spec']['hard'] for d in docs if d['kind'] == 'ResourceQuota' and d['metadata']['name'] == 'executor-bounds')
        self.assertEqual(hard['requests.cpu'], '1')
        for values in ({'sandbox': {'podOverhead': {'cpu': '0.25'}}}, {'sandbox': {'podOverhead': {'memory': '1Gi'}}},
                       {'sandbox': {'podOverhead': {'cpu': '100m', 'other': '1'}}},
                       {'project': {'verifierQuota': dict(project, **{'requests.memory': '3G'})}, 'sandbox': {'podOverhead': {'memory': '10Mi'}}}):
            with self.subTest(values=values):
                self.assertNotEqual(self.sandbox_docs(values)[0].returncode, 0)

    def test_readiness_probe_timeout_renders_only_when_set(self):
        def probes(docs):
            return {(d['metadata']['name'], c['name']): c['readinessProbe']
                    for d in docs if d['kind'] == 'Deployment'
                    for c in d['spec']['template']['spec']['containers'] if 'readinessProbe' in c}
        base = self.build_values()
        before = self.render_build(base)
        self.assertEqual(before.returncode, 0, before.stderr)
        # Absent or 0: recorded installations render byte-identically, with
        # the kubelet default timeout.
        zero = self.render_build(dict(base, probes={'readinessTimeoutSeconds': 0}))
        self.assertEqual(zero.stdout, before.stdout)
        docs = [d for d in yaml.safe_load_all(before.stdout) if d]
        self.assertTrue(probes(docs))
        self.assertFalse(any('timeoutSeconds' in p for p in probes(docs).values()))
        # Set: every runtime component's readiness probe (each component,
        # the verifier and the build controller) waits that long; nothing
        # else changes.
        five = self.render_build(dict(base, probes={'readinessTimeoutSeconds': 5}))
        self.assertEqual(five.returncode, 0, five.stderr)
        set_docs = [d for d in yaml.safe_load_all(five.stdout) if d]
        timed = probes(set_docs)
        self.assertEqual(set(timed), set(probes(docs)))
        self.assertIn(('ai-sdlc-verifier', 'verifier'), timed)
        self.assertIn(('ai-sdlc-build-controller', 'build-controller'), timed)
        self.assertIn(('ai-sdlc-worker', 'worker'), timed)
        for key, probe in timed.items():
            self.assertEqual(probe, dict(probes(docs)[key], timeoutSeconds=5), key)
        strip = lambda d: [c.pop('readinessProbe', None) for x in d if x['kind'] == 'Deployment' for c in x['spec']['template']['spec']['containers']]
        strip(docs); strip(set_docs)
        self.assertEqual(set_docs, docs)
        for bad in ('5', -1, 31, 1.5):
            with self.subTest(bad=bad):
                self.assertNotEqual(self.render_build(dict(base, probes={'readinessTimeoutSeconds': bad})).returncode, 0)
        self.assertNotEqual(self.render_build(dict(base, probes={'other': 1})).returncode, 0)

    def test_metrics_render_only_when_enabled_and_admit_only_the_metrics_port(self):
        base = self.build_values()
        before = self.render_build(base)
        self.assertEqual(before.returncode, 0, before.stderr)
        # Off (absent or false): recorded installations render byte-identically.
        off = self.render_build(dict(base, metrics={'enabled': False, 'scrapeFrom': [], 'podMonitor': {'enabled': True}}))
        self.assertEqual(off.stdout, before.stdout)
        self.assertNotIn('AI_SDLC_METRICS_ADDRESS', before.stdout)
        peer = {'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'monitoring'}}}
        on = self.render_build(dict(base, metrics={'enabled': True, 'scrapeFrom': [peer]}))
        self.assertEqual(on.returncode, 0, on.stderr)
        docs = [d for d in yaml.safe_load_all(on.stdout) if d]
        old = [d for d in yaml.safe_load_all(before.stdout) if d]
        # Every runtime container gains only the metrics listener and port.
        listeners = {}
        for d in docs:
            if d['kind'] != 'Deployment':
                continue
            for c in d['spec']['template']['spec']['containers']:
                env = {e['name']: e.get('value') for e in c.get('env', [])}
                if 'AI_SDLC_HTTP_ADDRESS' in env:
                    listeners[d['metadata']['name']] = (env['AI_SDLC_METRICS_ADDRESS'], [p for p in c['ports'] if p['name'] == 'metrics'])
                else:
                    self.assertNotIn('AI_SDLC_METRICS_ADDRESS', env)
        self.assertIn('ai-sdlc-worker', listeners)
        self.assertIn('ai-sdlc-verifier', listeners)
        self.assertIn('ai-sdlc-build-controller', listeners)
        for name, listener in listeners.items():
            self.assertEqual(listener, (':9090', [{'name': 'metrics', 'containerPort': 9090}]), name)
        policy = next(d for d in docs if d['kind'] == 'NetworkPolicy' and d['metadata']['name'] == 'ai-sdlc-metrics')
        self.assertEqual(policy['spec']['policyTypes'], ['Ingress'])
        self.assertEqual(policy['spec']['ingress'], [{'from': [peer], 'ports': [{'protocol': 'TCP', 'port': 'metrics'}]}])
        self.assertNotIn('PodMonitor', [d['kind'] for d in docs])
        def strip(items):
            out = []
            for d in items:
                if d['kind'] == 'NetworkPolicy' and d['metadata']['name'] == 'ai-sdlc-metrics':
                    continue
                for c in d.get('spec', {}).get('template', {}).get('spec', {}).get('containers', []) if d['kind'] == 'Deployment' else []:
                    c['env'] = [e for e in c.get('env', []) if e['name'] != 'AI_SDLC_METRICS_ADDRESS']
                    if 'ports' in c:
                        c['ports'] = [p for p in c['ports'] if p['name'] != 'metrics']
                out.append(d)
            return out
        self.assertEqual(strip(docs), old)
        # The PodMonitor is a separate opt-in.
        monitored = self.render_build(dict(base, metrics={'enabled': True, 'scrapeFrom': [peer], 'podMonitor': {'enabled': True, 'interval': '1m'}}))
        self.assertEqual(monitored.returncode, 0, monitored.stderr)
        monitor = next(d for d in yaml.safe_load_all(monitored.stdout) if d and d['kind'] == 'PodMonitor')
        self.assertEqual(monitor['spec']['podMetricsEndpoints'], [{'port': 'metrics', 'path': '/metrics', 'scheme': 'http', 'interval': '1m'}])
        # Without the global policy the components are open to every source,
        # so scrapeFrom could not be honoured: the chart refuses.
        plain = self.render_build(dict(base, networkPolicy={'enabled': False, 'databaseEgressCIDRs': []}, metrics={'enabled': True, 'scrapeFrom': [peer]}))
        self.assertNotEqual(plain.returncode, 0)
        self.assertIn('metrics.enabled requires networkPolicy.enabled', plain.stderr)
        # An empty peer list would admit every source; a shared port would break a component.
        for bad in ({'enabled': True}, {'enabled': True, 'scrapeFrom': [{}]}, {'enabled': True, 'scrapeFrom': [peer], 'port': 8087},
                    {'enabled': True, 'scrapeFrom': [peer], 'port': 8083}, {'enabled': True, 'scrapeFrom': [peer], 'port': 80},
                    {'enabled': 'yes', 'scrapeFrom': [peer]}, {'enabled': True, 'scrapeFrom': [peer], 'other': 1}):
            with self.subTest(bad=bad):
                self.assertNotEqual(self.render_build(dict(base, metrics=bad)).returncode, 0)

    def test_flow_console_renders_only_when_enabled_read_only_and_isolated(self):
        base = self.build_values()
        before = self.render_build(base)
        self.assertEqual(before.returncode, 0, before.stderr)
        # Off (absent or false): recorded installations render byte-identically.
        off = self.render_build(dict(base, console={'enabled': False, 'accessFrom': [{'podSelector': {}}]}))
        self.assertEqual(off.stdout, before.stdout)
        self.assertNotIn('flow-console', before.stdout)
        on = self.render_build(dict(base, console={'enabled': True}))
        self.assertEqual(on.returncode, 0, on.stderr)
        docs = [d for d in yaml.safe_load_all(on.stdout) if d]
        old = [d for d in yaml.safe_load_all(before.stdout) if d]
        console = [d for d in docs if d['metadata'].get('labels', {}).get('app.kubernetes.io/component') == 'flow-console'
                   or d['metadata']['name'] == 'ai-sdlc-flow-console']
        self.assertEqual(sorted(d['kind'] for d in console), ['Deployment', 'NetworkPolicy', 'Service'])
        deployment = next(d for d in console if d['kind'] == 'Deployment')
        pod = deployment['spec']['template']['spec']
        self.assertFalse(pod['automountServiceAccountToken'])
        self.assertEqual(pod['securityContext'], {'runAsNonRoot': True, 'runAsUser': 65532, 'runAsGroup': 65532, 'seccompProfile': {'type': 'RuntimeDefault'}})
        [container] = pod['containers']
        self.assertEqual(container['securityContext'], {'allowPrivilegeEscalation': False, 'capabilities': {'drop': ['ALL']}, 'readOnlyRootFilesystem': True})
        self.assertNotIn('volumeMounts', container)
        self.assertNotIn('volumes', pod)
        self.assertNotIn('envFrom', container)
        self.assertEqual(container['image'], 'quay.io/os-santiago/ai-sdlc:flow-console-unpublished')
        # Only the read-only role's URL; never the bootstrap or a component credential.
        secrets = [e['valueFrom']['secretKeyRef'] for e in container['env'] if 'valueFrom' in e]
        self.assertEqual(secrets, [{'name': 'ai-sdlc-flow-console-database', 'key': 'uri'}])
        service = next(d for d in console if d['kind'] == 'Service')
        self.assertEqual(service['spec']['type'], 'ClusterIP')
        self.assertEqual(service['spec']['ports'], [{'name': 'http', 'port': 8091, 'targetPort': 'http', 'protocol': 'TCP'}])
        policy = next(d for d in console if d['kind'] == 'NetworkPolicy')
        self.assertEqual(policy['spec']['policyTypes'], ['Ingress', 'Egress'])
        self.assertEqual(policy['spec']['ingress'], [])
        egress_ports = sorted((p['protocol'], p['port']) for rule in policy['spec']['egress'] for p in rule['ports'])
        self.assertEqual(set(egress_ports), {('UDP', 53), ('TCP', 53), ('TCP', 5432)})
        # The internal component policy excludes the console, so it gains no component peer.
        internal = next(d for d in docs if d['kind'] == 'NetworkPolicy' and d['metadata']['name'] == 'ai-sdlc-internal')
        self.assertIn({'key': 'app.kubernetes.io/component', 'operator': 'NotIn', 'values': ['flow-console']}, internal['spec']['podSelector']['matchExpressions'])
        def strip(items):
            out = []
            for d in items:
                if d in console:
                    continue
                if d['kind'] == 'NetworkPolicy' and d['metadata']['name'] == 'ai-sdlc-internal':
                    d = copy.deepcopy(d)
                    d['spec']['podSelector']['matchExpressions'] = [e for e in d['spec']['podSelector']['matchExpressions'] if e['values'] != ['flow-console']]
                out.append(d)
            return out
        self.assertEqual(strip(docs), old)
        # Named peers open the console port, nothing else.
        peer = {'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'operators'}}}
        opened = self.render_build(dict(base, console={'enabled': True, 'accessFrom': [peer], 'digest': 'sha256:' + 'c' * 64}))
        self.assertEqual(opened.returncode, 0, opened.stderr)
        opened_docs = [d for d in yaml.safe_load_all(opened.stdout) if d]
        policy = next(d for d in opened_docs if d['kind'] == 'NetworkPolicy' and d['metadata']['name'] == 'ai-sdlc-flow-console')
        self.assertEqual(policy['spec']['ingress'], [{'from': [peer], 'ports': [{'protocol': 'TCP', 'port': 'http'}]}])
        image = next(d for d in opened_docs if d['kind'] == 'Deployment' and d['metadata']['name'] == 'ai-sdlc-flow-console')['spec']['template']['spec']['containers'][0]['image']
        self.assertEqual(image, 'quay.io/os-santiago/ai-sdlc@sha256:' + 'c' * 64)
        for bad in ({'enabled': True, 'port': 8083}, {'enabled': True, 'databaseSecret': 'Bad Name'}, {'enabled': 'yes'},
                    {'enabled': True, 'digest': 'latest'}, {'enabled': True, 'accessFrom': [{}]}, {'enabled': True, 'other': 1},
                    {'enabled': True, 'pollSeconds': 0}):
            with self.subTest(bad=bad):
                self.assertNotEqual(self.render_build(dict(base, console=bad)).returncode, 0)
        # OpenShift assigns the UID: no fixed user there.
        shifted = self.render_build(dict(base, console={'enabled': True}, openshift={'enabled': True}))
        self.assertEqual(shifted.returncode, 0, shifted.stderr)
        shifted_pod = next(d for d in yaml.safe_load_all(shifted.stdout) if d and d['kind'] == 'Deployment' and d['metadata']['name'] == 'ai-sdlc-flow-console')['spec']['template']['spec']
        self.assertEqual(shifted_pod['securityContext'], {'runAsNonRoot': True, 'seccompProfile': {'type': 'RuntimeDefault'}})
        # The progress bar's outer loop and production link (issue #933): absent
        # by default, set only from their values, and only an http(s) URL.
        env = {e['name']: e.get('value') for e in container['env']}
        self.assertNotIn('AI_SDLC_FLOW_CONSOLE_OUTER_LOOP', env)
        self.assertNotIn('AI_SDLC_FLOW_CONSOLE_PRODUCTION_URL', env)
        delivery = self.render_build(dict(base, console={'enabled': True, 'outerLoop': True, 'productionUrl': 'https://heroes.example.test/api'}))
        self.assertEqual(delivery.returncode, 0, delivery.stderr)
        delivery_env = {e['name']: e.get('value') for e in next(d for d in yaml.safe_load_all(delivery.stdout) if d and d['kind'] == 'Deployment' and d['metadata']['name'] == 'ai-sdlc-flow-console')['spec']['template']['spec']['containers'][0]['env']}
        self.assertEqual(delivery_env['AI_SDLC_FLOW_CONSOLE_OUTER_LOOP'], 'true')
        self.assertEqual(delivery_env['AI_SDLC_FLOW_CONSOLE_PRODUCTION_URL'], 'https://heroes.example.test/api')
        self.assertEqual(self.render_build(dict(base, console={'enabled': True, 'outerLoop': False, 'productionUrl': ''})).stdout, on.stdout)
        for bad in ({'enabled': True, 'outerLoop': 'yes'}, {'enabled': True, 'productionUrl': 'javascript:alert(1)'},
                    {'enabled': True, 'productionUrl': 'https://user:pass@heroes.example.test/'}, {'enabled': True, 'productionUrl': 'https://h.example.test/#x'},
                    {'enabled': True, 'productionUrl': 'https://h.example.test/"><x'}, {'enabled': True, 'productionUrl': 'https://h/' + 'a' * 520},
                    {'enabled': True, 'productionUrl': 'HTTPS://h.example.test/'}, {'enabled': True, 'productionUrl': 'https://h.example.test:65536/'},
                    {'enabled': True, 'productionUrl': 'https://h.example.test/#'}, {'enabled': True, 'productionUrl': 'https://h.example.test/a\\b'},
                    {'enabled': True, 'productionUrl': 'https://hé.example.test/'}, {'enabled': True, 'productionUrl': 'https://h.example.test/%zz'}):
            with self.subTest(bad=bad):
                self.assertNotEqual(self.render_build(dict(base, console=bad)).returncode, 0)
        # Without the policy any pod could reach the console: the chart refuses.
        plain = self.render_build(dict(base, networkPolicy={'enabled': False, 'databaseEgressCIDRs': []}, console={'enabled': True}))
        self.assertNotEqual(plain.returncode, 0)
        self.assertIn('console.enabled requires networkPolicy.enabled', plain.stderr)

    def test_source_credential_mounts_only_into_the_verifier_container_when_set(self):
        base = self.build_values()
        before = self.render_build(base)
        self.assertEqual(before.returncode, 0, before.stderr)
        # Absent or false: recorded installations render byte-identically.
        off = self.render_build(dict(base, verifier=dict(base['verifier'], sourceCredential=False)))
        self.assertEqual(off.stdout, before.stdout)
        self.assertNotIn('ai-sdlc-source-reader', before.stdout)
        self.assertNotIn('AI_SDLC_SOURCE_CREDENTIAL_FILE', before.stdout)
        for review in (True, False):
            with self.subTest(review=review):
                # With review: the maximal build installation; without: the
                # verifier alone (no model gateway sidecar).
                values = base if review else {'runtime': {'mode': 'verification'}, 'verifier': base['verifier']}
                values = dict(values, verifier=dict(base['verifier'], sourceCredential=True))
                on = self.render_build(values)
                self.assertEqual(on.returncode, 0, on.stderr)
                docs = [d for d in yaml.safe_load_all(on.stdout) if d]
                # Exactly one workload references the Secret: the verifier
                # Deployment, whose own container alone mounts it. The model
                # gateway sidecar and every other workload never see it.
                holders = []
                for doc in docs:
                    if doc['kind'] not in ('Deployment', 'StatefulSet', 'Job', 'Pod', 'DaemonSet', 'CronJob'):
                        continue
                    pod = doc['spec']['template']['spec']
                    volumes = {v['name'] for v in pod.get('volumes', []) if v.get('secret', {}).get('secretName') == 'ai-sdlc-source-reader'}
                    for container in pod.get('containers', []) + pod.get('initContainers', []):
                        mounts = [m for m in container.get('volumeMounts', []) if m['name'] in volumes]
                        env = [e for e in container.get('env', []) if e['name'] == 'AI_SDLC_SOURCE_CREDENTIAL_FILE']
                        if mounts or env:
                            holders.append((doc['metadata']['name'], container['name'], mounts, env))
                    if volumes:
                        self.assertEqual(doc['metadata']['name'], 'ai-sdlc-verifier')
                        volume = next(v for v in pod['volumes'] if v['name'] in volumes)
                        self.assertEqual(volume['secret'], {'secretName': 'ai-sdlc-source-reader', 'defaultMode': 0o440,
                                                            'items': [{'key': 'credential.json', 'path': 'credential.json'}]})
                self.assertEqual(holders, [('ai-sdlc-verifier', 'verifier',
                                            [{'name': 'source-credential', 'mountPath': '/var/run/ai-sdlc/source', 'readOnly': True}],
                                            [{'name': 'AI_SDLC_SOURCE_CREDENTIAL_FILE', 'value': '/var/run/ai-sdlc/source/credential.json'}])])
                # Not through configuration either: no ConfigMap (including the
                # ones the verifier's pods read) names the credential.
                for doc in docs:
                    if doc['kind'] == 'ConfigMap':
                        self.assertNotIn('ai-sdlc-source-reader', json.dumps(doc))
                        self.assertNotIn('/var/run/ai-sdlc/source', json.dumps(doc))
                # Nothing else changes: no RBAC (the kubelet mounts the Secret).
                plain = self.render_build(dict(values, verifier=base['verifier']))
                strip = lambda text: (text
                    .replace('\n            - {name: AI_SDLC_SOURCE_CREDENTIAL_FILE, value: /var/run/ai-sdlc/source/credential.json}', '')
                    .replace('\n            - {name: source-credential, mountPath: /var/run/ai-sdlc/source, readOnly: true}', '')
                    .replace('\n        - name: source-credential\n          secret: {secretName: ai-sdlc-source-reader, defaultMode: 0440, items: [{key: credential.json, path: credential.json}]}', ''))
                self.assertEqual(strip(on.stdout), plain.stdout)
        # Outside verification mode there is no verifier; the setting renders nothing.
        for profile in ({}, {'runtime': {'mode': 'shadow'}}):
            plain = self.render_build(profile)
            ignored = self.render_build(dict(profile, verifier={'digest': '', 'sourceCredential': True}))
            self.assertEqual((plain.returncode, ignored.stdout), (0, plain.stdout))
        for bad in ('yes', 1, 'ai-sdlc-publication-client'):
            with self.subTest(bad=bad):
                self.assertNotEqual(self.render_build(dict(base, verifier=dict(base['verifier'], sourceCredential=bad))).returncode, 0)

    def test_review_gateway_tool_allowlist_renders_only_when_set_and_review_is_enabled(self):
        upstream = {'adapter': 'openai', 'upstream': {'url': 'http://192.0.2.10:8080', 'model': 'qwen3-coder', 'cidr': '192.0.2.10/32'}}
        review = {'enabled': True, 'configJSON': '{}'}
        def env(docs, deployment, container):
            pod = next(d for d in docs if d['kind'] == 'Deployment' and d['metadata']['name'] == deployment)['spec']['template']['spec']
            return {e['name']: e.get('value') for e in next(c for c in pod['containers'] if c['name'] == container).get('env', [])}
        for gateway in ({}, {'modelGateway': upstream}):
            with self.subTest(adapter=gateway.get('modelGateway', {}).get('adapter', 'agent-cli')):
                before, _ = self.sandbox_docs(dict(gateway, review=review))
                self.assertEqual(before.returncode, 0, before.stderr)
                self.assertNotIn('AI_SDLC_MODEL_GATEWAY_TOOLS', before.stdout)
                off, _ = self.sandbox_docs(dict(gateway, review=dict(review, narrowModelTools=False)))
                self.assertEqual(off.stdout, before.stdout)
                on, docs = self.sandbox_docs(dict(gateway, review=dict(review, narrowModelTools=True)))
                self.assertEqual(on.returncode, 0, on.stderr)
                self.assertEqual(env(docs, 'ai-sdlc-verifier', 'model-gateway')['AI_SDLC_MODEL_GATEWAY_TOOLS'],
                                 'read_file,list_dir,search_text,code_query')
                # Only the review gateway: the generation gateway and every other container are unchanged.
                self.assertEqual(on.stdout.count('AI_SDLC_MODEL_GATEWAY_TOOLS'), 1)
                self.assertNotIn('AI_SDLC_MODEL_GATEWAY_TOOLS', env(docs, 'ai-sdlc-worker', 'model-gateway'))
                strip = lambda text: text.replace('\n            - {name: AI_SDLC_MODEL_GATEWAY_TOOLS, value: "read_file,list_dir,search_text,code_query"}', '')
                self.assertEqual(strip(on.stdout), before.stdout)
                # Without independent review there is no review gateway; the setting renders nothing.
                plain, _ = self.sandbox_docs(gateway)
                ignored, _ = self.sandbox_docs(dict(gateway, review={'enabled': False, 'configJSON': '', 'narrowModelTools': True}))
                self.assertEqual((plain.returncode, ignored.stdout), (0, plain.stdout))
        self.assertNotEqual(self.sandbox_docs({'review': dict(review, narrowModelTools='yes')})[0].returncode, 0)
        for profile in ('maintenance', 'shadow', 'candidate', 'verification'):
            rendered = self.render('-f', str(ROOT / 'runtime/k8s/deploy/local/profiles' / (profile + '.json')),
                                   '--set', 'verifier.digest=sha256:' + 'a' * 64)
            self.assertEqual(rendered.returncode, 0, rendered.stderr)
            self.assertNotIn('AI_SDLC_MODEL_GATEWAY_TOOLS', rendered.stdout)

    def test_rewrite_guard_is_on_for_generation_and_off_for_review_gateways(self):
        upstream = {'adapter': 'openai', 'upstream': {'url': 'http://192.0.2.10:8080', 'model': 'qwen3-coder', 'cidr': '192.0.2.10/32'}}
        review = {'enabled': True, 'configJSON': '{}'}
        def env(docs, deployment):
            pod = next(d for d in docs if d['kind'] == 'Deployment' and d['metadata']['name'] == deployment)['spec']['template']['spec']
            return {e['name']: e.get('value') for e in next(c for c in pod['containers'] if c['name'] == 'model-gateway').get('env', [])}
        rendered, docs = self.sandbox_docs({'modelGateway': upstream, 'review': review})
        self.assertEqual(rendered.returncode, 0, rendered.stderr)
        self.assertEqual(env(docs, 'ai-sdlc-worker')['AI_SDLC_MODEL_GATEWAY_REWRITE_GUARD'], 'true')
        self.assertEqual(env(docs, 'ai-sdlc-verifier')['AI_SDLC_MODEL_GATEWAY_REWRITE_GUARD'], 'false')
        self.assertEqual(rendered.stdout.count('AI_SDLC_MODEL_GATEWAY_REWRITE_GUARD'), 2)
        # The stall cap (issue #1857): only the review gateway, fixed.
        self.assertEqual(env(docs, 'ai-sdlc-verifier')['AI_SDLC_MODEL_STALL_CAP'], 'derived')
        self.assertNotIn('AI_SDLC_MODEL_STALL_CAP', env(docs, 'ai-sdlc-worker'))
        self.assertEqual(rendered.stdout.count('AI_SDLC_MODEL_STALL_CAP'), 1)
        # The agent-cli gateway (codex_gateway.py) has no adapters: nothing renders.
        cli, _ = self.sandbox_docs({'review': review})
        self.assertEqual(cli.returncode, 0, cli.stderr)
        self.assertNotIn('AI_SDLC_MODEL_GATEWAY_REWRITE_GUARD', cli.stdout)
        self.assertNotIn('AI_SDLC_MODEL_STALL_CAP', cli.stdout)

    def test_the_upstream_request_limit_renders_only_when_declared(self):
        # #1015: an optional declaration reaches both gateways; without it no
        # variable renders, so existing installations render unchanged.
        upstream = {'url': 'http://10.89.0.1:18090/v1/chat/completions', 'model': 'm', 'cidr': '10.89.0.1/32', 'port': 18090}
        review = {'enabled': True, 'configJSON': '{}'}
        def env(docs, deployment):
            pod = next(d for d in docs if d['kind'] == 'Deployment' and d['metadata']['name'] == deployment)['spec']['template']['spec']
            return {e['name']: e.get('value') for e in next(c for c in pod['containers'] if c['name'] == 'model-gateway').get('env', [])}
        rendered, docs = self.sandbox_docs({'modelGateway': {'adapter': 'openai', 'upstream': dict(upstream, maxRequestBytes=131072)}, 'review': review})
        self.assertEqual(rendered.returncode, 0, rendered.stderr)
        for deployment in ('ai-sdlc-worker', 'ai-sdlc-verifier'):
            self.assertEqual(env(docs, deployment)['AI_SDLC_MODEL_UPSTREAM_MAX_REQUEST_BYTES'], '131072')
        absent, _ = self.sandbox_docs({'modelGateway': {'adapter': 'openai', 'upstream': upstream}, 'review': review})
        self.assertEqual(absent.returncode, 0, absent.stderr)
        self.assertNotIn('AI_SDLC_MODEL_UPSTREAM_MAX_REQUEST_BYTES', absent.stdout)
        for bad in (1024, 16777217, '131072'):
            refused, _ = self.sandbox_docs({'modelGateway': {'adapter': 'openai', 'upstream': dict(upstream, maxRequestBytes=bad)}})
            self.assertNotEqual(refused.returncode, 0, bad)

    def test_the_retry_window_reaches_both_gateways_and_is_bounded(self):
        # #1634: one chart setting for every installation mode; both
        # adapter gateways get it, the agent-cli gateway (no upstream retry)
        # does not, and absent it the gateway keeps its own 60 s.
        upstream = {'url': 'http://10.89.0.1:18090/v1/chat/completions', 'model': 'm', 'cidr': '10.89.0.1/32', 'port': 18090}
        review = {'enabled': True, 'configJSON': '{}'}
        def env(docs, deployment):
            pod = next(d for d in docs if d['kind'] == 'Deployment' and d['metadata']['name'] == deployment)['spec']['template']['spec']
            return {e['name']: e.get('value') for e in next(c for c in pod['containers'] if c['name'] == 'model-gateway').get('env', [])}
        for values, expected in (({}, '60'), ({'retryWindowSeconds': 0}, '0'), ({'retryWindowSeconds': 180}, '180')):
            rendered, docs = self.sandbox_docs({'modelGateway': dict(values, adapter='openai', upstream=upstream), 'review': review})
            self.assertEqual(rendered.returncode, 0, rendered.stderr)
            for deployment in ('ai-sdlc-worker', 'ai-sdlc-verifier'):
                self.assertEqual(env(docs, deployment)['AI_SDLC_MODEL_RETRY_WINDOW_SECONDS'], expected, values)
        cli, _ = self.sandbox_docs({'review': review})
        self.assertEqual(cli.returncode, 0, cli.stderr)
        self.assertNotIn('AI_SDLC_MODEL_RETRY_WINDOW_SECONDS', cli.stdout)
        for bad in (-1, 601, '60', 1.5):
            refused, _ = self.sandbox_docs({'modelGateway': {'adapter': 'openai', 'upstream': upstream, 'retryWindowSeconds': bad}})
            self.assertNotEqual(refused.returncode, 0, bad)

    def test_the_review_gateway_is_told_the_reviewer_call_window(self):
        # #1650: the startup benchmark event names the per-call timeout calls
        # really get; the review gateway reads the reviewer profile's window
        # from the review configuration, and renders nothing without one.
        upstream = {'url': 'http://10.89.0.1:18090/v1/chat/completions', 'model': 'm', 'cidr': '10.89.0.1/32', 'port': 18090}
        def env(docs, deployment):
            pod = next(d for d in docs if d['kind'] == 'Deployment' and d['metadata']['name'] == deployment)['spec']['template']['spec']
            return {e['name']: e.get('value') for e in next(c for c in pod['containers'] if c['name'] == 'model-gateway').get('env', [])}
        review = {'enabled': True, 'configJSON': json.dumps({'profile': {'callSeconds': 170}})}
        rendered, docs = self.sandbox_docs({'modelGateway': {'adapter': 'openai', 'upstream': upstream}, 'review': review})
        self.assertEqual(rendered.returncode, 0, rendered.stderr)
        self.assertEqual(env(docs, 'ai-sdlc-verifier')['AI_SDLC_MODEL_CALL_WINDOW_SECONDS'], '170')
        absent, docs = self.sandbox_docs({'modelGateway': {'adapter': 'openai', 'upstream': upstream},
                                          'review': {'enabled': True, 'configJSON': '{}'}})
        self.assertEqual(absent.returncode, 0, absent.stderr)
        self.assertNotIn('AI_SDLC_MODEL_CALL_WINDOW_SECONDS', env(docs, 'ai-sdlc-verifier'))

    def test_model_gateways_report_their_exit_reason_as_the_termination_message(self):
        # #1103: kubectl describe and the installer's rollout failure report
        # read the gateway's one-line exit reason (or an older image's last
        # log lines) for both adapters.
        review = {'enabled': True, 'configJSON': '{}'}
        upstream = {'url': 'http://10.89.0.1:18090/v1/chat/completions', 'model': 'm', 'cidr': '10.89.0.1/32', 'port': 18090}
        for values in ({'modelGateway': {'adapter': 'openai', 'upstream': upstream}, 'review': review}, {'review': review}):
            rendered, docs = self.sandbox_docs(values)
            self.assertEqual(rendered.returncode, 0, rendered.stderr)
            gateways = {d['metadata']['name']: c for d in docs if d['kind'] == 'Deployment'
                        for c in d['spec']['template']['spec']['containers'] if c['name'] == 'model-gateway'}
            self.assertEqual(set(gateways), {'ai-sdlc-worker', 'ai-sdlc-verifier'})
            for name, container in gateways.items():
                self.assertEqual(container.get('terminationMessagePolicy'), 'FallbackToLogsOnError', name)
            self.assertEqual(rendered.stdout.count('terminationMessagePolicy'), 2)

    def test_https_model_upstream_uses_the_public_443_rule_unless_one_private_address_is_set(self):
        # #918: HTTPS to a DNS name. Without a CIDR no upstream rule renders:
        # the worker and verifier keep only the existing public TCP 443 rule.
        https = {'url': 'https://models.example.com/v1/chat/completions', 'model': 'm', 'cidr': '', 'port': 443,
                 'credentialSecret': 'ai-sdlc-model-upstream-credential'}
        review = {'enabled': True, 'configJSON': '{}'}
        public = {'to': [{'ipBlock': {'cidr': '0.0.0.0/0', 'except': ['0.0.0.0/8', '10.0.0.0/8', '100.64.0.0/10', '127.0.0.0/8',
                  '169.254.0.0/16', '172.16.0.0/12', '192.168.0.0/16', '224.0.0.0/4', '240.0.0.0/4']}}],
                  'ports': [{'protocol': 'TCP', 'port': 443}]}
        def egress(docs):
            return {d['metadata']['name']: d['spec']['egress'] for d in docs if d['kind'] == 'NetworkPolicy'
                    and d['metadata']['name'] in ('ai-sdlc-controller-egress', 'ai-sdlc-verifier-egress')}
        def gateway(docs, deployment):
            pod = next(d for d in docs if d['kind'] == 'Deployment' and d['metadata']['name'] == deployment)['spec']['template']['spec']
            container = next(c for c in pod['containers'] if c['name'] == 'model-gateway')
            return ({e['name']: e.get('value') for e in container.get('env', [])},
                    {v['name']: v for v in pod['volumes']}.get('model-upstream-credential'))
        rendered, docs = self.sandbox_docs({'modelGateway': {'adapter': 'openai', 'upstream': https}, 'review': review})
        self.assertEqual(rendered.returncode, 0, rendered.stderr)
        rules = egress(docs)
        self.assertEqual(set(rules), {'ai-sdlc-controller-egress', 'ai-sdlc-verifier-egress'})
        _, cli_docs = self.sandbox_docs({'review': review})
        # Exactly the egress of the default adapter, which has no upstream.
        self.assertEqual(rules, egress(cli_docs))
        for name, rule in rules.items():
            self.assertIn(public, rule, name)
        for deployment in ('ai-sdlc-worker', 'ai-sdlc-verifier'):
            env, volume = gateway(docs, deployment)
            self.assertEqual(env['AI_SDLC_MODEL_UPSTREAM_URL'], https['url'])
            self.assertEqual(env['AI_SDLC_MODEL_UPSTREAM_CREDENTIAL_FILE'], '/var/run/ai-sdlc/model-upstream/credential')
            self.assertEqual(volume['secret']['secretName'], 'ai-sdlc-model-upstream-credential')
        # A name that resolves to a private address opens exactly that address on 443.
        private, private_docs = self.sandbox_docs({'modelGateway': {'adapter': 'openai', 'upstream': dict(https, cidr='10.89.0.1/32')}, 'review': review})
        self.assertEqual(private.returncode, 0, private.stderr)
        upstream_rule = {'to': [{'ipBlock': {'cidr': '10.89.0.1/32'}}], 'ports': [{'protocol': 'TCP', 'port': 443}]}
        for name, rule in egress(private_docs).items():
            self.assertEqual([r for r in rule if r not in rules[name]], [upstream_rule], name)
        # Plain HTTP still requires its CIDR, and keeps its rule unchanged.
        plain = {'url': 'http://10.89.0.1:18090/v1/chat/completions', 'model': 'm', 'cidr': '', 'port': 18090}
        refused, _ = self.sandbox_docs({'modelGateway': {'adapter': 'openai', 'upstream': plain}})
        self.assertNotEqual(refused.returncode, 0)
        self.assertIn('modelGateway.upstream.cidr is required', refused.stderr)
        # An uppercase scheme is not the HTTPS form either.
        upper, _ = self.sandbox_docs({'modelGateway': {'adapter': 'openai', 'upstream': dict(https, url=https['url'].replace('https', 'HTTPS'))}})
        self.assertNotEqual(upper.returncode, 0)
        kept, kept_docs = self.sandbox_docs({'modelGateway': {'adapter': 'openai', 'upstream': dict(plain, cidr='10.89.0.1/32')}})
        self.assertEqual(kept.returncode, 0, kept.stderr)
        for rule in egress(kept_docs).values():
            self.assertIn({'to': [{'ipBlock': {'cidr': '10.89.0.1/32'}}], 'ports': [{'protocol': 'TCP', 'port': 18090}]}, rule)

    def test_a_hosted_upstream_opens_every_listed_address_and_may_omit_sampling(self):
        # #1603: an HTTPS name behind load-balanced DNS lists every address;
        # one shared helper renders them into both gateway egress policies.
        https = {'url': 'https://models.example.com/oai/v1/chat/completions', 'model': 'm', 'cidr': '', 'port': 443,
                 'cidrs': ['10.89.0.11/32', '10.89.0.12/32', '10.89.1.0/24']}
        review = {'enabled': True, 'configJSON': '{}'}

        def egress(docs):
            return {d['metadata']['name']: d['spec']['egress'] for d in docs if d['kind'] == 'NetworkPolicy'
                    and d['metadata']['name'] in ('ai-sdlc-controller-egress', 'ai-sdlc-verifier-egress')}

        def gateway_env(docs):
            env = {}
            for name in ('ai-sdlc-worker', 'ai-sdlc-verifier'):
                pod = next(d for d in docs if d['kind'] == 'Deployment' and d['metadata']['name'] == name)
                container = next(c for c in pod['spec']['template']['spec']['containers'] if c['name'] == 'model-gateway')
                env[name] = {e['name']: e.get('value') for e in container.get('env', [])}
            return env
        _, cli_docs = self.sandbox_docs({'review': review})
        baseline = egress(cli_docs)
        rendered, docs = self.sandbox_docs({'modelGateway': {'adapter': 'openai', 'upstream': https}, 'review': review})
        self.assertEqual(rendered.returncode, 0, rendered.stderr)
        rule = {'to': [{'ipBlock': {'cidr': c}} for c in https['cidrs']], 'ports': [{'protocol': 'TCP', 'port': 443}]}
        rules = egress(docs)
        self.assertEqual(set(rules), {'ai-sdlc-controller-egress', 'ai-sdlc-verifier-egress'})
        for name, egress_rules in rules.items():
            self.assertEqual([r for r in egress_rules if r not in baseline[name]], [rule], name)
        # cidr and cidrs together: cidr first, a repeated entry once.
        both, both_docs = self.sandbox_docs({'modelGateway': {'adapter': 'openai', 'upstream': dict(
            https, cidr='10.89.0.12/32')}, 'review': review})
        self.assertEqual(both.returncode, 0, both.stderr)
        expected = {'to': [{'ipBlock': {'cidr': c}} for c in ('10.89.0.12/32', '10.89.0.11/32', '10.89.1.0/24')],
                    'ports': [{'protocol': 'TCP', 'port': 443}]}
        for name, egress_rules in egress(both_docs).items():
            self.assertEqual([r for r in egress_rules if r not in baseline[name]], [expected], name)
        # The sampling switch renders only when set, on both gateways.
        for env in gateway_env(docs).values():
            self.assertNotIn('AI_SDLC_MODEL_UPSTREAM_OMIT_SAMPLING', env)
            self.assertEqual(env['AI_SDLC_MODEL_UPSTREAM_URL'], https['url'])
        omitted, omitted_docs = self.sandbox_docs({'modelGateway': {'adapter': 'openai', 'upstream': dict(
            https, omitSamplingParameters=True)}, 'review': review})
        self.assertEqual(omitted.returncode, 0, omitted.stderr)
        for env in gateway_env(omitted_docs).values():
            self.assertEqual(env['AI_SDLC_MODEL_UPSTREAM_OMIT_SAMPLING'], 'true')
        # The schema bounds the list.
        for bad in (['10.89.0.11/32'] * 2, ['10.89.0.%d/32' % n for n in range(9)], [''], 'not-a-list',
                    ['8.8.8.8/32'], ['10.89.0.11'], ['2001:db8::1/128']):
            refused, _ = self.sandbox_docs({'modelGateway': {'adapter': 'openai', 'upstream': dict(https, cidrs=bad)}})
            self.assertNotEqual(refused.returncode, 0, bad)

    def test_a_private_ca_bundle_reaches_only_the_model_gateways_read_only(self):
        # #1594: the bundle renders one ConfigMap, mounted read-only into the
        # two model-gateway containers only, with its digest on both pod
        # templates (a rotation rolls them). Without it nothing changes.
        pem = '-----BEGIN CERTIFICATE-----\nTUlJQ0FBQUE=\n-----END CERTIFICATE-----\n'
        https = {'url': 'https://models.example.com/v1/chat/completions', 'model': 'm', 'cidr': '', 'port': 443}
        review = {'enabled': True, 'configJSON': '{}'}
        digest = hashlib.sha256(pem.encode()).hexdigest()
        rendered, docs = self.sandbox_docs({'modelGateway': {'adapter': 'openai', 'upstream': dict(https, caBundle=pem)},
                                            'review': review})
        self.assertEqual(rendered.returncode, 0, rendered.stderr)
        maps = [d for d in docs if d['kind'] == 'ConfigMap' and d['metadata']['name'] == 'ai-sdlc-model-upstream-ca']
        self.assertEqual(len(maps), 1)
        self.assertEqual(maps[0]['data'], {'ca.crt': pem})
        self.assertEqual(maps[0]['metadata']['namespace'], 'ai-sdlc-runtime')
        self.assertEqual(maps[0]['metadata']['annotations']['ai-sdlc.io/model-upstream-ca-sha256'], digest)
        mounted = []
        for deployment in (d for d in docs if d['kind'] == 'Deployment'):
            template = deployment['spec']['template']
            pod = template['spec']
            volumes = {v['name']: v for v in pod.get('volumes', [])}
            for container in pod['containers'] + pod.get('initContainers', []):
                for mount in container.get('volumeMounts', []):
                    if mount['name'] == 'model-upstream-ca':
                        mounted.append((deployment['metadata']['name'], container['name']))
                        self.assertTrue(mount['readOnly'])
                        self.assertEqual(mount['mountPath'], '/var/run/ai-sdlc/model-upstream-ca')
                        env = {e['name']: e.get('value') for e in container['env']}
                        self.assertEqual(env['AI_SDLC_MODEL_UPSTREAM_CA_FILE'], '/var/run/ai-sdlc/model-upstream-ca/ca.crt')
                        self.assertEqual(volumes['model-upstream-ca']['configMap'],
                                         {'name': 'ai-sdlc-model-upstream-ca', 'defaultMode': 0o444,
                                          'items': [{'key': 'ca.crt', 'path': 'ca.crt'}]})
                        self.assertEqual(template['metadata']['annotations']['checksum/model-upstream-ca'], digest)
        self.assertEqual(sorted(mounted), [('ai-sdlc-verifier', 'model-gateway'), ('ai-sdlc-worker', 'model-gateway')])
        self.assertEqual(rendered.stdout.count('AI_SDLC_MODEL_UPSTREAM_CA_FILE'), 2)
        # Absent (the default), nothing renders: no ConfigMap, variable, mount or annotation.
        plain, _ = self.sandbox_docs({'modelGateway': {'adapter': 'openai', 'upstream': https}, 'review': review})
        self.assertEqual(plain.returncode, 0, plain.stderr)
        self.assertNotIn('model-upstream-ca', plain.stdout)
        self.assertNotIn('AI_SDLC_MODEL_UPSTREAM_CA_FILE', plain.stdout)
        # The agent-cli adapter has no upstream: a stray bundle renders nothing.
        cli, _ = self.sandbox_docs({'modelGateway': {'upstream': dict(https, caBundle=pem)}, 'review': review})
        self.assertEqual(cli.returncode, 0, cli.stderr)
        self.assertNotIn('model-upstream-ca', cli.stdout)
        # Plain HTTP with a bundle is refused, and so is a value that is not PEM certificates.
        plain_http = {'url': 'http://10.89.0.1:18090/v1/chat/completions', 'model': 'm', 'cidr': '10.89.0.1/32',
                      'port': 18090, 'caBundle': pem}
        refused, _ = self.sandbox_docs({'modelGateway': {'adapter': 'openai', 'upstream': plain_http}, 'review': review})
        self.assertNotEqual(refused.returncode, 0)
        self.assertIn('caBundle requires an https://', refused.stderr)
        for bad in ('not a certificate', pem + '-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n',
                    pem.replace('\n', '\r\n')):
            refused, _ = self.sandbox_docs({'modelGateway': {'adapter': 'openai', 'upstream': dict(https, caBundle=bad)}})
            self.assertNotEqual(refused.returncode, 0, bad)

    CONSOLE_ROUTE = {'enabled': True, 'group': 'ai-sdlc-console',
                     'proxyImage': 'registry.redhat.io/openshift4/ose-oauth-proxy@sha256:' + 'd' * 64,
                     # Endpoint addresses (policy is matched after DNAT), never the
                     # kubernetes Service IP.
                     'apiServerCIDRs': ['10.0.0.10/32'], 'oauthCIDRs': ['203.0.113.10/32']}

    def console_route(self, route=None, **console):
        values = dict(self.build_values(), openshift={'enabled': True},
                      console=dict({'enabled': True, 'route': dict(self.CONSOLE_ROUTE, **(route or {}))}, **console))
        return self.render_build(values)

    def test_console_route_is_openshift_only_authenticated_tls_and_ingress_restricted(self):
        result = self.console_route()
        self.assertEqual(result.returncode, 0, result.stderr)
        docs = [d for d in yaml.safe_load_all(result.stdout) if d]
        console = {d['kind']: d for d in docs if d['metadata']['name'].startswith('ai-sdlc-flow-console')}
        self.assertEqual(sorted(console), ['Deployment', 'NetworkPolicy', 'Role', 'RoleBinding', 'Route', 'Service', 'ServiceAccount'])
        self.assertNotIn('NodePort', result.stdout)
        self.assertNotIn('nodePort', result.stdout)
        # The Route: TLS reencrypt to the proxy port only, HTTP redirected, router-assigned host by default.
        route = console['Route']
        self.assertEqual(route['apiVersion'], 'route.openshift.io/v1')
        self.assertEqual(route['spec'], {'to': {'kind': 'Service', 'name': 'ai-sdlc-flow-console', 'weight': 100},
                                         'port': {'targetPort': 'https'},
                                         'tls': {'termination': 'reencrypt', 'insecureEdgeTerminationPolicy': 'Redirect'},
                                         'wildcardPolicy': 'None'})
        service = console['Service']
        self.assertEqual(service['spec']['type'], 'ClusterIP')
        self.assertEqual(service['metadata']['annotations'], {'service.beta.openshift.io/serving-cert-secret-name': 'ai-sdlc-flow-console-tls'})
        self.assertEqual([p['name'] for p in service['spec']['ports']], ['http', 'https'])
        # The pod: the console unchanged and tokenless; the proxy alone mounts a token.
        pod = console['Deployment']['spec']['template']['spec']
        self.assertFalse(pod['automountServiceAccountToken'])
        self.assertEqual(pod['serviceAccountName'], 'ai-sdlc-flow-console')
        consoleContainer, proxy = pod['containers']
        self.assertEqual(consoleContainer['name'], 'flow-console')
        self.assertNotIn('volumeMounts', consoleContainer)
        self.assertEqual(proxy['image'], self.CONSOLE_ROUTE['proxyImage'])
        args = proxy['args']
        for expected in ('--provider=openshift', '--https-address=:8443', '--upstream=http://127.0.0.1:8091',
                         '--openshift-service-account=ai-sdlc-flow-console', '--cookie-secure=true',
                         '--cookie-secret-file=/etc/proxy/cookie/session_secret', '--pass-access-token=false',
                         '--cookie-samesite=lax', '--cookie-expire=8h0m0s',
                         '--tls-cert=/etc/tls/private/tls.crt'):
            self.assertIn(expected, args)
        sar = json.loads(next(a for a in args if a.startswith('--openshift-sar='))[len('--openshift-sar='):])
        self.assertEqual(sar, {'namespace': 'ai-sdlc-runtime', 'resourceAPIGroup': 'ai-sdlc.os-santiago.dev', 'resource': 'flowconsoles',
                               'resourceName': 'ai-sdlc', 'verb': 'get'})
        self.assertFalse([a for a in args if 'skip-auth' in a or 'delegate' in a or 'htpasswd' in a])
        # HTTPS only: no plain HTTP listener that could collide with proxyPort 4180.
        self.assertIn('--http-address=', args)
        self.assertFalse([a for a in args if a.startswith('--http-address=') and a != '--http-address='])
        self.assertEqual(self.console_route({'proxyPort': 4180}).returncode, 0)
        self.assertEqual(proxy['securityContext'], {'allowPrivilegeEscalation': False, 'capabilities': {'drop': ['ALL']}, 'readOnlyRootFilesystem': True})
        self.assertEqual(proxy['readinessProbe']['httpGet'], {'path': '/oauth/healthz', 'port': 'https', 'scheme': 'HTTPS'})
        volumes = {v['name']: v for v in pod['volumes']}
        self.assertEqual(volumes['proxy-tls']['secret'], {'secretName': 'ai-sdlc-flow-console-tls'})
        self.assertEqual(volumes['proxy-cookie']['secret']['secretName'], 'ai-sdlc-flow-console-proxy')
        self.assertEqual(volumes['proxy-api-access']['projected']['sources'][0], {'serviceAccountToken': {'path': 'token', 'expirationSeconds': 3607}})
        # The access review: get on the console Service, granted to the configured group only.
        # A virtual resource no built-in or aggregated role grants: only the group (and cluster-admin) passes.
        self.assertEqual(console['Role']['rules'], [{'apiGroups': ['ai-sdlc.os-santiago.dev'], 'resources': ['flowconsoles'], 'resourceNames': ['ai-sdlc'], 'verbs': ['get']}])
        self.assertEqual(console['RoleBinding']['subjects'], [{'apiGroup': 'rbac.authorization.k8s.io', 'kind': 'Group', 'name': 'ai-sdlc-console'}])
        self.assertEqual(json.loads(console['ServiceAccount']['metadata']['annotations']['serviceaccounts.openshift.io/oauth-redirectreference.primary'])['reference'],
                         {'kind': 'Route', 'name': 'ai-sdlc-flow-console'})
        self.assertFalse(console['ServiceAccount']['automountServiceAccountToken'])
        # Ingress: only the router's namespace, only the proxy port; the console port admits nothing.
        policy = console['NetworkPolicy']['spec']
        self.assertEqual(policy['ingress'], [{'from': [{'namespaceSelector': {'matchLabels': {'network.openshift.io/policy-group': 'ingress'}}},
                                                       {'namespaceSelector': {'matchLabels': {'policy-group.network.openshift.io/ingress': ''}}}],
                                              'ports': [{'protocol': 'TCP', 'port': 'https'}]}])
        egress = [(r['to'], sorted(p['port'] for p in r['ports'])) for r in policy['egress']]
        self.assertIn(([{'ipBlock': {'cidr': '10.0.0.10/32'}}], [443, 6443]), egress)
        self.assertIn(([{'ipBlock': {'cidr': '203.0.113.10/32'}}], [443]), egress)
        # A configured host and accessFrom peers keep their own rules.
        peer = {'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'operators'}}}
        hosted = self.console_route({'host': 'console.apps.beta.example', 'cookieExpireHours': 2}, accessFrom=[peer])
        self.assertEqual(hosted.returncode, 0, hosted.stderr)
        hosted_docs = {d['kind']: d for d in yaml.safe_load_all(hosted.stdout) if d and d['metadata']['name'].startswith('ai-sdlc-flow-console')}
        self.assertEqual(hosted_docs['Route']['spec']['host'], 'console.apps.beta.example')
        self.assertIn('--cookie-expire=2h0m0s', hosted_docs['Deployment']['spec']['template']['spec']['containers'][1]['args'])
        self.assertEqual(hosted_docs['NetworkPolicy']['spec']['ingress'][0], {'from': [peer], 'ports': [{'protocol': 'TCP', 'port': 'http'}]})
        self.assertEqual(len(hosted_docs['NetworkPolicy']['spec']['ingress']), 2)

    def test_console_route_refuses_any_unauthenticated_or_unpinned_exposure(self):
        for route, message in (({'group': ''}, 'console.route.group'), ({'proxyImage': ''}, 'console.route.proxyImage'),
                               ({'oauthCIDRs': []}, 'console.route.oauthCIDRs'), ({'cookieSecret': ''}, 'cookieSecret'),
                               ({'proxyPort': 8091}, 'proxyPort must differ'), ({'proxyPort': 8083}, 'proxyPort must differ')):
            with self.subTest(route=route):
                result = self.console_route(route)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(message, result.stderr)
        for route in ({'proxyImage': 'registry.redhat.io/openshift4/ose-oauth-proxy:latest'}, {'apiServerCIDRs': ['0.0.0.0/0']},
                      {'oauthCIDRs': ['10.0.0.0/0']}, {'host': 'Console.Example'}, {'host': 'console.example/x'},
                      {'group': 'a b'}, {'enabled': 'yes'}, {'other': 1}, {'cookieExpireHours': 0}, {'cookieExpireHours': 25},
                      {'cookieExpireHours': '8h'}):
            with self.subTest(route=route):
                self.assertNotEqual(self.console_route(route).returncode, 0)
        # Without an API egress (neither the route's nor candidate.apiServerCIDRs) the proxy could not log anyone in.
        without = self.console_route({'apiServerCIDRs': []})
        self.assertNotEqual(without.returncode, 0)
        self.assertIn('candidate.apiServerCIDRs', without.stderr)
        # kind (no OpenShift profile) never renders a Route.
        values = dict(self.build_values(), console={'enabled': True, 'route': self.CONSOLE_ROUTE})
        kind = self.render_build(values)
        self.assertNotEqual(kind.returncode, 0)
        self.assertIn('console.route.enabled requires openshift.enabled', kind.stderr)

    def test_console_route_disabled_renders_byte_identically(self):
        base = self.build_values()
        for openshift in (False, True):
            with self.subTest(openshift=openshift):
                plain = self.render_build(dict(base, openshift={'enabled': openshift}, console={'enabled': True}))
                self.assertEqual(plain.returncode, 0, plain.stderr)
                off = self.render_build(dict(base, openshift={'enabled': openshift},
                                             console={'enabled': True, 'route': dict(self.CONSOLE_ROUTE, enabled=False, host='c.apps.example')}))
                self.assertEqual(off.stdout, plain.stdout)
                self.assertNotIn('route.openshift.io', plain.stdout)

    def test_openshift_profile_binds_only_nonroot_scc_and_sets_platform(self):
        base = ['--set', 'runtime.mode=verification', '--set', 'verifier.digest=sha256:' + 'a' * 64]
        plain = [d for d in yaml.safe_load_all(self.render(*base).stdout) if d]
        self.assertFalse([d for d in plain if d['kind'] == 'RoleBinding' and d['metadata']['name'] == 'ai-sdlc-scc-nonroot-v2'])
        self.assertFalse([d for d in plain if d['kind'] == 'ConfigMap' and 'AI_SDLC_PLATFORM' in d.get('data', {})])
        result = self.render(*base, '--set', 'openshift.enabled=true')
        self.assertEqual(result.returncode, 0, result.stderr)
        docs = [d for d in yaml.safe_load_all(result.stdout) if d]
        bindings = {d['metadata']['namespace']: d for d in docs if d['kind'] == 'RoleBinding' and d['metadata']['name'] == 'ai-sdlc-scc-nonroot-v2'}
        self.assertEqual(set(bindings), {'ai-sdlc-runtime', 'ai-sdlc-executors', 'ai-sdlc-verifiers'})
        for namespace, binding in bindings.items():
            self.assertEqual(binding['roleRef'], {'apiGroup': 'rbac.authorization.k8s.io', 'kind': 'ClusterRole', 'name': 'system:openshift:scc:nonroot-v2'})
            if namespace == 'ai-sdlc-runtime':
                self.assertEqual(binding['subjects'], [{'apiGroup': 'rbac.authorization.k8s.io', 'kind': 'Group', 'name': 'system:serviceaccounts:ai-sdlc-runtime'}])
            else:
                self.assertEqual(binding['subjects'], [{'kind': 'ServiceAccount', 'name': 'default', 'namespace': namespace}])
        config = next(d['data'] for d in docs if d['kind'] == 'ConfigMap' and 'AI_SDLC_RUNTIME_MODE' in d.get('data', {}))
        self.assertEqual(config['AI_SDLC_PLATFORM'], 'openshift')
        self.assertNotEqual(self.render(*base, '--set', 'openshift.enabled=yes').returncode, 0)
        def dns_rules(documents):
            return {(d['metadata']['name'], json.dumps(r['to'], sort_keys=True), json.dumps(r['ports'], sort_keys=True))
                    for d in documents if d['kind'] == 'NetworkPolicy' for r in d['spec'].get('egress', [])
                    if any(p.get('port') in (53, 5353) for p in r.get('ports', []))}
        openshift_dns = dns_rules(docs)
        self.assertTrue(openshift_dns)
        for _, to, ports in openshift_dns:
            self.assertEqual(json.loads(to), [{'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'openshift-dns'}},
                                               'podSelector': {'matchLabels': {'dns.operator.openshift.io/daemonset-dns': 'default'}}}])
            self.assertEqual(json.loads(ports), [{'protocol': 'UDP', 'port': 5353}, {'protocol': 'TCP', 'port': 5353}])
        for _, to, _ in dns_rules(plain):
            self.assertIn('kube-system', to)



class ProjectManifestChartTests(unittest.TestCase):
    def test_project_manifest_is_rendered_only_when_set_and_immutable(self):
        tests = ChartTests()
        default = tests.render()
        self.assertEqual(default.returncode, 0, default.stderr)
        self.assertNotIn('name: ai-sdlc-project', default.stdout)
        manifest = '{"version":"ai-sdlc.project/v1"}'
        name = 'ai-sdlc-project-' + hashlib.sha256(manifest.encode()).hexdigest()[:12]
        with tempfile.NamedTemporaryFile('w', suffix='.yaml') as values:
            yaml.safe_dump({'project': {'manifestJSON': '{"version":"ai-sdlc.project/v1"}'}}, values)
            values.flush()
            rendered = tests.render('-f', values.name)
        self.assertEqual(rendered.returncode, 0, rendered.stderr)
        documents = [d for d in yaml.safe_load_all(rendered.stdout) if d and d.get('kind') == 'ConfigMap'
                     and d['metadata']['name'] == name]
        self.assertEqual(len(documents), 1)
        self.assertIs(documents[0]['immutable'], True)
        self.assertEqual(documents[0]['data'], {'manifest.json': '{"version":"ai-sdlc.project/v1"}'})
        pods = [d['spec']['template']['spec'] for d in yaml.safe_load_all(rendered.stdout)
                if d and d.get('kind') in ('Deployment', 'StatefulSet')]
        checked = 0
        for pod in pods:
            mounts = {m['name']: m for c in pod.get('containers', []) for m in c.get('volumeMounts', [])}
            if 'authority' not in mounts:
                continue
            checked += 1
            self.assertEqual(mounts['project']['mountPath'], '/etc/ai-sdlc/project')
            self.assertIs(mounts['project']['readOnly'], True)
            volumes = {v['name']: v for v in pod.get('volumes', [])}
            self.assertEqual(volumes['project']['configMap']['name'], name)
        self.assertGreater(checked, 0)
        self.assertNotIn('/etc/ai-sdlc/project', default.stdout)


    def test_repository_tests_get_exec_and_a_sized_quota_only_with_a_manifest(self):
        tests = ChartTests()
        base = ['--set', 'runtime.mode=verification', '--set', 'verifier.digest=sha256:' + 'a' * 64]
        def verifier_objects(rendered):
            docs = [d for d in yaml.safe_load_all(rendered.stdout) if d]
            role = next(d for d in docs if d['kind'] == 'Role' and d['metadata']['name'] == 'verification-controller')
            quota = next(d for d in docs if d['kind'] == 'ResourceQuota' and d['metadata']['name'] == 'verifier-bounds')
            return [r for rule in role['rules'] for r in rule['resources']], quota['spec']['hard']
        default = tests.render(*base)
        self.assertEqual(default.returncode, 0, default.stderr)
        resources, hard = verifier_objects(default)
        self.assertNotIn('pods/exec', resources)
        self.assertEqual(hard['requests.cpu'], '1')
        values = {'project': {'manifestJSON': '{"version":"ai-sdlc.project/v1"}', 'verifierQuota': {
            'requests.cpu': '1560m', 'requests.memory': '1632Mi', 'limits.cpu': '2100m', 'limits.memory': '1728Mi'}}}
        with tempfile.NamedTemporaryFile('w', suffix='.yaml') as file:
            yaml.safe_dump(values, file)
            file.flush()
            rendered = tests.render(*base, '-f', file.name)
        self.assertEqual(rendered.returncode, 0, rendered.stderr)
        resources, hard = verifier_objects(rendered)
        self.assertIn('pods/exec', resources)
        self.assertEqual((hard['requests.cpu'], hard['requests.memory'], hard['limits.cpu'], hard['limits.memory'], hard['pods']),
                         ('1560m', '1632Mi', '2100m', '1728Mi', '4'))
        values['project']['verifierQuota']['requests.cpu'] = '1; rm'
        with tempfile.NamedTemporaryFile('w', suffix='.yaml') as file:
            yaml.safe_dump(values, file)
            file.flush()
            self.assertNotEqual(tests.render(*base, '-f', file.name).returncode, 0)

    def test_executor_quota_grows_only_with_a_generation_toolchain(self):
        """The quota derives from manifestJSON itself, so an upgrade that keeps
        an older values file can never run a toolchain pod under the old quota."""
        tests = ChartTests()
        def manifest(generation):
            m = {'version': 'ai-sdlc.project/v1', 'repository': 'example/service'}
            if generation is not None:
                m['generation'] = generation
            return json.dumps(m, separators=(',', ':'))
        def executor_hard(values):
            rendered, docs = tests.sandbox_docs(values)
            self.assertEqual(rendered.returncode, 0, rendered.stderr)
            return next(d for d in docs if d['kind'] == 'ResourceQuota' and d['metadata']['name'] == 'executor-bounds')['spec']['hard']
        original = {'pods': '4', 'configmaps': '8', 'requests.cpu': '1', 'requests.memory': '1Gi', 'limits.cpu': '6', 'limits.memory': '4Gi'}
        self.assertEqual(executor_hard({}), original)
        self.assertEqual(executor_hard({'project': {'manifestJSON': manifest(None)}}), original)
        toolchain = {'toolchain': {'root': '/usr/local/go', 'path': ['bin']}}
        # executor.ToolchainExecutorQuota: four pods with 512Mi more worker memory each.
        self.assertEqual(executor_hard({'project': {'manifestJSON': manifest(toolchain)}}), dict(original, **{'limits.memory': '6Gi'}))
        for odd in ({}, {'toolchain': None}, {'toolchain': 'x'}):
            self.assertEqual(executor_hard({'project': {'manifestJSON': manifest(odd)}}), original, odd)
        # The RuntimeClass overhead (#769) composes: four pods' overhead is added on top.
        hard = executor_hard({'project': {'manifestJSON': manifest(toolchain)}, 'sandbox': {'podOverhead': {'cpu': '100m', 'memory': '64Mi'}}})
        self.assertEqual(hard, {'pods': '4', 'configmaps': '8', 'requests.cpu': '1400m', 'requests.memory': '1280Mi', 'limits.cpu': '6400m', 'limits.memory': '6400Mi'})
        # A malformed or non-object manifest fails the render instead of silently sizing 4Gi.
        for bad in ('{"version":', '[1]', '"x"', '{"generation":{"toolchain":{}}}'):
            self.assertNotEqual(tests.sandbox_docs({'project': {'manifestJSON': bad}})[0].returncode, 0, bad)
        self.assertNotIn('executorQuota', (ROOT / 'runtime/k8s/deploy/helm/ai-sdlc-k8s-runtime/values.yaml').read_text())

    def test_verifier_reads_dependency_caches_only_with_a_dependencies_section(self):
        """The claim read is granted only when manifestJSON declares
        verification.dependencies, and it is get-only."""
        tests = ChartTests()
        base = ['--set', 'runtime.mode=verification', '--set', 'verifier.digest=sha256:' + 'a' * 64]
        def rules(verification):
            manifest = {'version': 'ai-sdlc.project/v1', 'repository': 'example/service'}
            if verification is not None:
                manifest['verification'] = verification
            with tempfile.NamedTemporaryFile('w', suffix='.yaml') as file:
                yaml.safe_dump({'project': {'manifestJSON': json.dumps(manifest, separators=(',', ':'))}}, file)
                file.flush()
                rendered = tests.render(*base, '-f', file.name)
            self.assertEqual(rendered.returncode, 0, rendered.stderr)
            role = next(d for d in yaml.safe_load_all(rendered.stdout)
                        if d and d['kind'] == 'Role' and d['metadata']['name'] == 'verification-controller')
            return [rule for rule in role['rules'] if 'persistentvolumeclaims' in rule['resources']]
        self.assertEqual(rules(None), [])
        self.assertEqual(rules({'image': 'x'}), [])
        self.assertEqual(rules({'dependencies': None}), [])
        self.assertEqual(rules({'dependencies': {'cachePath': '/deps', 'keyGlobs': ['**/pom.xml']}}),
                         [{'apiGroups': [''], 'resources': ['persistentvolumeclaims'], 'verbs': ['get']}])
        self.assertNotEqual(tests.render(*base, '--set-string', 'project.manifestJSON=[1]').returncode, 0)

    def test_dependency_proxy_is_the_only_egress_and_renders_only_when_enabled(self):
        tests = ChartTests()
        def docs(*args):
            rendered = tests.render(*args)
            self.assertEqual(rendered.returncode, 0, rendered.stderr)
            return [d for d in yaml.safe_load_all(rendered.stdout) if d and d['metadata'].get('namespace', d['metadata']['name']) == 'ai-sdlc-dependencies']
        self.assertEqual(docs(), [])
        objects = {d['kind'] + '/' + d['metadata']['name']: d for d in docs(
            '--set', 'dependencyProxy.enabled=true', '--set', 'dependencyProxy.npm.enabled=true')}
        self.assertEqual(set(objects), {'ConfigMap/dependency-proxy', 'Deployment/dependency-proxy', 'Namespace/ai-sdlc-dependencies',
                                           'NetworkPolicy/dependency-proxy', 'NetworkPolicy/deny-all',
                                           'PersistentVolumeClaim/dependency-proxy-cache', 'Service/dependency-proxy'})
        self.assertEqual(objects['NetworkPolicy/deny-all']['spec'], {'podSelector': {}, 'policyTypes': ['Ingress', 'Egress']})
        policy = objects['NetworkPolicy/dependency-proxy']['spec']
        self.assertEqual(policy['ingress'], [{'from': [{'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'ai-sdlc-ci'}},
                                                        'podSelector': {'matchLabels': {'ai-sdlc.io/ci-egress': 'dependency-proxy'}}}],
                                              'ports': [{'protocol': 'TCP', 'port': 8080}, {'protocol': 'TCP', 'port': 8081}]}])
        https = [rule for rule in policy['egress'] if any('ipBlock' in peer for peer in rule['to'])]
        self.assertEqual(len(https), 1)
        self.assertEqual(https[0]['ports'], [{'protocol': 'TCP', 'port': 443}])
        self.assertIn('10.0.0.0/8', https[0]['to'][0]['ipBlock']['except'])
        pod = objects['Deployment/dependency-proxy']['spec']['template']['spec']
        self.assertIs(pod['automountServiceAccountToken'], False)
        self.assertRegex(pod['containers'][0]['image'], r'@sha256:[a-f0-9]{64}$')
        self.assertIs(pod['containers'][0]['securityContext']['readOnlyRootFilesystem'], True)
        data = objects['ConfigMap/dependency-proxy']['data']
        config = data['nginx.conf']
        for line in ('proxy_ssl_verify on;', 'proxy_pass_request_headers off;', 'proxy_pass_request_body off;',
                     'limit_except GET { deny all; }', 'location / { return 403; }', 'include /tmp/resolver.conf;',
                     'set $upstream https://repo.maven.apache.org;', 'set $upstream https://registry.npmjs.org;',
                     'location ^~ /-/ { return 403; }'):
            self.assertIn(line, config)
        self.assertNotIn('advisories/bulk', config)
        self.assertIn('resolver ${NGINX_LOCAL_RESOLVERS}', data['resolver.conf.template'])
        # Every proxying location forwards the normalized URI through the
        # re-resolving variable and includes its ecosystem's header reset,
        # so no client header or credential reaches the upstream or the cache.
        blocks = config.split('location ')
        proxying = [b for b in blocks if 'proxy_pass ' in b.split('location ~ /maven-metadata')[0]]
        self.assertEqual(len(proxying), 4)
        for block in blocks:
            body = block.split('location ~ /maven-metadata')[0]
            if 'proxy_pass ' not in body:
                continue
            self.assertIn('proxy_pass $upstream$uri;', body)
            self.assertRegex(body, r'include /etc/nginx/ai-sdlc/(maven|npm)-request\.conf;')
        for name, host in (('maven-request.conf', 'repo.maven.apache.org'), ('npm-request.conf', 'registry.npmjs.org')):
            for line in ('proxy_set_header Host %s;' % host, 'proxy_set_header Authorization "";', 'proxy_set_header Cookie "";',
                         'proxy_set_header Accept-Encoding "";'):
                self.assertIn(line, data[name])
        self.assertEqual(config.count('include /etc/nginx/ai-sdlc/request-filter.conf;'), 2)
        self.assertIn('if ($request_uri ~ "[?#]") { return 403; }', data['request-filter.conf'])
        self.assertIn('if ($bodied_read) { return 403; }', data['request-filter.conf'])
        self.assertIn('"~^(GET|HEAD):.+" 1;', config)
        self.assertIn('max_size=18432m', config)
        self.assertEqual(config.count('proxy_cache_key "maven$upstream$uri";'), 2)
        self.assertIn('proxy_cache_key "npm$upstream$uri";', config)
        self.assertIn('proxy_cache_key "npm$upstream$uri|$http_accept";', config)
        self.assertEqual(pod['securityContext']['runAsUser'], 101)
        openshift = {d['kind'] + '/' + d['metadata']['name']: d for d in docs(
            '--set', 'dependencyProxy.enabled=true', '--set', 'openshift.enabled=true')}
        self.assertEqual(openshift['Deployment/dependency-proxy']['spec']['template']['spec']['securityContext'],
                         {'runAsNonRoot': True, 'seccompProfile': {'type': 'RuntimeDefault'}})
        container = pod['containers'][0]
        self.assertEqual(container['args'][:3], ['nginx', '-c', '/etc/nginx/ai-sdlc/nginx.conf'])
        self.assertIn({'name': 'NGINX_ENTRYPOINT_LOCAL_RESOLVERS', 'value': '1'}, container['env'])
        self.assertIn('198.18.0.0/15', https[0]['to'][0]['ipBlock']['except'])
        self.assertEqual([p['port'] for p in objects['Service/dependency-proxy']['spec']['ports']], [8080, 8081])
        maven_only = {d['kind'] + '/' + d['metadata']['name']: d for d in docs('--set', 'dependencyProxy.enabled=true',
                      '--set', 'dependencyProxy.maven.allowedPaths={io/quarkus/,org/apache/maven/}')}
        config = maven_only['ConfigMap/dependency-proxy']['data']['nginx.conf']
        self.assertNotIn('npm-request.conf', maven_only['ConfigMap/dependency-proxy']['data'])
        self.assertIn('location ~ ^/maven2/(io/quarkus/|org/apache/maven/) {', config)
        self.assertNotIn('listen 8081', config)
        self.assertEqual([p['port'] for p in maven_only['Service/dependency-proxy']['spec']['ports']], [8080])
        audit = {d['kind'] + '/' + d['metadata']['name']: d for d in docs('--set', 'dependencyProxy.enabled=true', '--set', 'dependencyProxy.maven.enabled=false',
                 '--set', 'dependencyProxy.npm.enabled=true', '--set', 'dependencyProxy.npm.audit=true', '--set', 'dependencyProxy.npm.allowedPackages={react,@types/*}')}
        config = audit['ConfigMap/dependency-proxy']['data']['nginx.conf']
        self.assertIn('location = /-/npm/v1/security/advisories/bulk {', config)
        self.assertIn('location ~ ^/(react|@types/[^/]+)$ {', config)
        self.assertNotIn('listen 8080', config)
        for bad in (['--set', 'dependencyProxy.image=nginx:latest'], ['--set', 'dependencyProxy.maven.upstreamHost=evil/path'],
                    ['--set', 'dependencyProxy.maven.allowedPaths={../x/}'], ['--set', 'dependencyProxy.maven.enabled=false'],
                    ['--set', 'dependencyProxy.npm.allowedPackages={a|b}'], ['--set', 'dependencyProxy.storageSize=1Ti']):
            self.assertNotEqual(tests.render('--set', 'dependencyProxy.enabled=true', *bad).returncode, 0, bad)

    def test_repository_manager_is_isolated_bounded_and_renders_only_when_enabled(self):
        tests = ChartTests()
        def docs(*args):
            rendered = tests.render(*args)
            self.assertEqual(rendered.returncode, 0, rendered.stderr)
            return {d['kind'] + '/' + d['metadata']['name']: d for d in yaml.safe_load_all(rendered.stdout)
                    if d and d['metadata'].get('namespace', d['metadata']['name']) == 'ai-sdlc-dependencies'}
        self.assertEqual(docs(), {})
        objects = docs('--set', 'repositoryManager.enabled=true', '--set', 'repositoryManager.acceptTerms=true')
        self.assertEqual(set(objects), {'Namespace/ai-sdlc-dependencies', 'NetworkPolicy/deny-all',
                                        'NetworkPolicy/repository-manager', 'ConfigMap/repository-manager-provision',
                                        'PersistentVolumeClaim/repository-manager-data', 'Service/repository-manager',
                                        'Deployment/repository-manager'})
        self.assertEqual(objects['NetworkPolicy/deny-all']['spec'], {'podSelector': {}, 'policyTypes': ['Ingress', 'Egress']})
        policy = objects['NetworkPolicy/repository-manager']['spec']
        self.assertEqual(policy['podSelector'], {'matchLabels': {'app.kubernetes.io/component': 'repository-manager'}})
        self.assertEqual(policy['ingress'], [{'from': [{'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'ai-sdlc-ci'}},
                                                        'podSelector': {'matchLabels': {'ai-sdlc.io/ci-egress': 'repository-manager'}}}],
                                              'ports': [{'protocol': 'TCP', 'port': 8081}]}])
        self.assertEqual(len(policy['egress']), 2)
        self.assertEqual(policy['egress'][0]['ports'], [{'protocol': 'UDP', 'port': 53}, {'protocol': 'TCP', 'port': 53}])
        self.assertEqual(policy['egress'][1]['ports'], [{'protocol': 'TCP', 'port': 443}])
        public = policy['egress'][1]['to'][0]['ipBlock']
        self.assertEqual(public['cidr'], '0.0.0.0/0')
        for private in ('10.0.0.0/8', '172.16.0.0/12', '192.168.0.0/16', '169.254.0.0/16', '100.64.0.0/10'):
            self.assertIn(private, public['except'])
        narrowed = docs('--set', 'repositoryManager.enabled=true', '--set', 'repositoryManager.upstreamCIDRs={151.101.0.0/16,199.232.0.0/16}')
        self.assertEqual(narrowed['NetworkPolicy/repository-manager']['spec']['egress'][1]['to'],
                         [{'ipBlock': {'cidr': '151.101.0.0/16'}}, {'ipBlock': {'cidr': '199.232.0.0/16'}}])
        self.assertEqual(objects['Service/repository-manager']['spec']['ports'],
                         [{'name': 'http', 'port': 8081, 'targetPort': 8081, 'protocol': 'TCP'}])
        self.assertEqual(objects['PersistentVolumeClaim/repository-manager-data']['spec']['resources'], {'requests': {'storage': '20Gi'}})
        pod = objects['Deployment/repository-manager']['spec']['template']['spec']
        self.assertEqual(objects['Deployment/repository-manager']['spec']['strategy'], {'type': 'Recreate'})
        self.assertIs(pod['automountServiceAccountToken'], False)
        self.assertEqual(pod['securityContext'], {'runAsNonRoot': True, 'runAsUser': 200, 'runAsGroup': 200, 'fsGroup': 200,
                                                  'seccompProfile': {'type': 'RuntimeDefault'}})
        containers = {c['name']: c for c in pod['containers']}
        self.assertEqual(set(containers), {'nexus', 'provisioner'})
        for container in containers.values():
            self.assertRegex(container['image'], r'^docker\.io/[a-z0-9/._-]+@sha256:[a-f0-9]{64}$')
            self.assertEqual(container['securityContext'], {'allowPrivilegeEscalation': False, 'capabilities': {'drop': ['ALL']},
                                                            'readOnlyRootFilesystem': True})
        nexus = containers['nexus']
        self.assertEqual(nexus['resources'], {'requests': {'cpu': '250m', 'memory': '2048Mi'},
                                              'limits': {'cpu': '2', 'memory': '2048Mi', 'ephemeral-storage': '1Gi'}})
        jvm = next(e['value'] for e in nexus['env'] if e['name'] == 'INSTALL4J_ADD_VM_PARAMS').split()
        for flag in ('-Xms768m', '-Xmx768m', '-XX:MaxDirectMemorySize=512m', '-Dnexus.skipDefaultRepositories=true',
                     '-Djava.io.tmpdir=/tmp'):
            self.assertIn(flag, jvm)
        self.assertEqual(nexus['readinessProbe']['httpGet'], {'path': '/service/rest/v1/status/writable', 'port': 8081})
        self.assertIn('startupProbe', nexus)
        self.assertEqual({m['mountPath'] for m in nexus['volumeMounts']}, {'/nexus-data', '/tmp'})
        provisioner = containers['provisioner']
        self.assertEqual(provisioner['resources']['limits']['memory'], '64Mi')
        self.assertEqual(provisioner['command'], ['python3', '-I', '/etc/ai-sdlc/repository-manager/provision.py'])
        self.assertEqual(provisioner['readinessProbe']['exec']['command'], ['test', '-f', '/tmp/ready/provisioned'])
        mounts = {m['name']: m for m in provisioner['volumeMounts']}
        self.assertIs(mounts['data']['readOnly'], True)
        self.assertIs(mounts['admin']['readOnly'], True)
        # The admin Secret is the only Secret, mounted only into the sidecar,
        # and the chart never carries its value.
        secrets = [v for v in pod['volumes'] if 'secret' in v]
        self.assertEqual(secrets, [{'name': 'admin', 'secret': {'secretName': 'repository-manager-admin', 'defaultMode': 0o440,
                                                                 'items': [{'key': 'password', 'path': 'password'}]}}])
        self.assertNotIn('admin', {m['name'] for m in nexus['volumeMounts']})
        self.assertFalse([d for d in docs('--set', 'repositoryManager.enabled=true').values() if d['kind'] == 'Secret'])
        for container in containers.values():
            self.assertFalse([e for e in container.get('env', []) if 'valueFrom' in e])
        data = objects['ConfigMap/repository-manager-provision']['data']
        self.assertEqual(data['provision.py'].rstrip('\n'), (CHART / 'files/repository-manager-provision.py').read_text().rstrip('\n'))
        self.assertEqual(json.loads(data['config.json']), {'upstreamURL': 'https://repo.maven.apache.org/maven2/',
                                                           'contentMaxAgeMinutes': -1, 'metadataMaxAgeMinutes': 60,
                                                           'negativeCacheMinutes': 10, 'acceptTerms': True})
        self.assertIs(json.loads(docs('--set', 'repositoryManager.enabled=true')['ConfigMap/repository-manager-provision']
                                 ['data']['config.json'])['acceptTerms'], False)
        openshift = docs('--set', 'repositoryManager.enabled=true', '--set', 'openshift.enabled=true')
        self.assertEqual(openshift['Deployment/repository-manager']['spec']['template']['spec']['securityContext'],
                         {'runAsNonRoot': True, 'seccompProfile': {'type': 'RuntimeDefault'}})
        self.assertEqual(openshift['NetworkPolicy/repository-manager']['spec']['egress'][0]['ports'],
                         [{'protocol': 'UDP', 'port': 5353}, {'protocol': 'TCP', 'port': 5353}])
        # With the dependency proxy too, one namespace and one deny-all.
        both = tests.render('--set', 'repositoryManager.enabled=true', '--set', 'dependencyProxy.enabled=true')
        self.assertEqual(both.returncode, 0, both.stderr)
        kinds = [(d['kind'], d['metadata']['name']) for d in yaml.safe_load_all(both.stdout) if d]
        self.assertEqual(kinds.count(('Namespace', 'ai-sdlc-dependencies')), 1)
        self.assertEqual(kinds.count(('NetworkPolicy', 'deny-all')), 1)
        self.assertIn(('Deployment', 'dependency-proxy'), kinds)
        for bad in (['--set', 'repositoryManager.image=sonatype/nexus3:latest'],
                    ['--set', 'repositoryManager.provisionerImage=python:3'],
                    ['--set', 'repositoryManager.upstreamURL=http://repo.maven.apache.org/maven2/'],
                    ['--set', 'repositoryManager.upstreamURL=https://repo.maven.apache.org/maven2'],
                    ['--set', 'repositoryManager.upstreamCIDRs={10.0.0.0/33}'],
                    ['--set', 'repositoryManager.memoryMiB=1500'],
                    ['--set', 'repositoryManager.heapMiB=256'],
                    ['--set', 'repositoryManager.storageSize=1Ti'],
                    ['--set', 'repositoryManager.metadataMaxAgeMinutes=0']):
            self.assertNotEqual(tests.render('--set', 'repositoryManager.enabled=true', *bad).returncode, 0, bad)

    def test_publication_accepts_only_the_policy_bound_manifest_repository(self):
        tests = ChartTests()
        manifest = json.dumps({'version': 'ai-sdlc.project/v1', 'repository': 'example/service'}, separators=(',', ':'))
        digest = hashlib.sha256(manifest.encode()).hexdigest()
        def render(repository, bound):
            values = {'runtime': {'mode': 'verification'}, 'verifier': {'digest': 'sha256:' + 'a' * 64},
                      'review': {'enabled': True, 'configJSON': '{}'}, 'publication': {'enabled': True},
                      'project': {'manifestJSON': manifest},
                      'authority': {'policyJSON': json.dumps({'repository': repository, 'projectSHA256': bound})}}
            with tempfile.NamedTemporaryFile('w', suffix='.json') as file:
                json.dump(values, file)
                file.flush()
                return tests.render('-f', file.name)
        accepted = render('example/service', digest)
        self.assertEqual(accepted.returncode, 0, accepted.stderr)
        nameless = json.dumps({'version': 'ai-sdlc.project/v1'}, separators=(',', ':'))
        manifest_backup = manifest
        for repository, bound in (('example/other', digest), ('example/service', 'b' * 64), ('example/service', '')):
            refused = render(repository, bound)
            self.assertIn('supports only reviewed', refused.stderr, (repository, bound))
        # Neither the policy nor the manifest names a repository.
        values = {'runtime': {'mode': 'verification'}, 'verifier': {'digest': 'sha256:' + 'a' * 64},
                  'review': {'enabled': True, 'configJSON': '{}'}, 'publication': {'enabled': True},
                  'project': {'manifestJSON': nameless},
                  'authority': {'policyJSON': json.dumps({'projectSHA256': hashlib.sha256(nameless.encode()).hexdigest()})}}
        with tempfile.NamedTemporaryFile('w', suffix='.json') as file:
            json.dump(values, file)
            file.flush()
            self.assertIn('supports only reviewed', tests.render('-f', file.name).stderr)


    DELIVERY_REGISTRY = 'registry.ai-sdlc-delivery.svc.cluster.local:5000'
    DELIVERY_SECTION = {'namespace': 'ai-sdlc-production', 'registry': DELIVERY_REGISTRY,
                        'baseImage': DELIVERY_REGISTRY + '/superheroes-jvm-base@sha256:' + 'f' * 64,
                        'rolloutSeconds': 300, 'smokeSeconds': 120,
                        'modules': [{'name': 'rest-villains', 'paths': ['rest-villains/**'], 'deployment': 'rest-villains', 'container': 'rest-villains',
                                     'port': 8084, 'smoke': ['/q/health/ready', '/api/villains/random']},
                                    {'name': 'rest-heroes', 'paths': ['rest-heroes/**'], 'deployment': 'rest-heroes', 'container': 'rest-heroes',
                                     'port': 8083, 'smoke': ['/q/health/ready', '/api/heroes/random']}]}

    def delivery_values(self, delivery=None, environment='ai-sdlc-production', manifest_json=None, merge=True, section=None):
        if manifest_json is None:
            manifest_json = json.dumps({'version': 'ai-sdlc.project/v1', 'repository': 'example/service',
                                        'delivery': section or self.DELIVERY_SECTION}, separators=(',', ':'))
        policy = {'repository': 'example/service', 'projectSHA256': hashlib.sha256(manifest_json.encode()).hexdigest()}
        if environment is not None:
            policy['environment'] = environment
        result = {'runtime': {'mode': 'verification'}, 'verifier': {'digest': 'sha256:' + 'a' * 64},
                  'review': {'enabled': True, 'configJSON': '{}'}, 'publication': {'enabled': True},
                  'merge': {'enabled': merge, 'configJSON': '{}'}, 'candidate': {'apiServerCIDRs': ['10.96.0.1/32']},
                  'project': {'manifestJSON': manifest_json}, 'authority': {'policyJSON': json.dumps(policy)}}
        if delivery is not None:
            result['delivery'] = delivery
        return result

    def overlay_values(self, overlay=None, dependencies=None, **extra):
        manifest = {'version': 'ai-sdlc.project/v1', 'repository': 'example/service',
                    'verification': {'dependencies': dependencies if dependencies is not None else
                                     {'cachePath': '/deps', 'keyGlobs': ['**/pom.xml'], 'overlayPath': '/deps-overlay'}}}
        values = {'runtime': {'mode': 'verification'}, 'verifier': {'digest': 'sha256:' + 'a' * 64},
                  'candidate': {'apiServerCIDRs': ['172.18.0.2/32']},
                  'project': {'manifestJSON': json.dumps(manifest, separators=(',', ':'))}}
        if overlay is not None:
            values['dependencyOverlay'] = dict({'enabled': True, 'storageSize': '2Gi', 'storageClass': '',
                                                'accessMode': 'ReadWriteOnce', 'waitSeconds': 600}, **overlay)
        values.update(extra)
        return values

    def test_dependency_overlay_is_off_by_default_and_grants_only_bounded_writes(self):
        """#1042: enabled, the verifier may only create and read overlay runs,
        and the sealer account may only write deps-overlay-* claims (bounded
        by admission) and move volumes; off, the render is unchanged."""
        before = self.render_values(self.overlay_values())
        self.assertEqual(before.returncode, 0, before.stderr)
        off = self.render_values(self.overlay_values({'enabled': False}))
        self.assertEqual(off.stdout, before.stdout, 'off renders byte-identically')
        on = self.render_values(self.overlay_values({}))
        self.assertEqual(on.returncode, 0, on.stderr)
        old = {(d['kind'], d['metadata'].get('namespace'), d['metadata']['name']) for d in yaml.safe_load_all(before.stdout) if d}
        docs = {(d['kind'], d['metadata'].get('namespace'), d['metadata']['name']): d for d in yaml.safe_load_all(on.stdout) if d}
        added = set(docs) - old
        sealer = 'ai-sdlc-ci-overlay-sealer'
        policies = {'ai-sdlc-verifier-dependency-overlay-runs', 'ai-sdlc-ci-overlay-sealer-claims',
                    'ai-sdlc-ci-overlay-sealer-volumes', 'ai-sdlc-ci-overlay-sealer-runs', 'ai-sdlc-ci-overlay-sealer-pods',
                    'ai-sdlc-verifier-pipelineruns'}
        self.assertEqual(added, {('ServiceAccount', 'ai-sdlc-ci', sealer), ('ClusterRole', None, sealer), ('ClusterRoleBinding', None, sealer),
                                 ('Role', 'ai-sdlc-ci', sealer), ('RoleBinding', 'ai-sdlc-ci', sealer),
                                 ('Role', 'ai-sdlc-verifiers', sealer), ('RoleBinding', 'ai-sdlc-verifiers', sealer),
                                 ('Role', 'ai-sdlc-ci', 'ai-sdlc-verification-controller'),
                                 ('RoleBinding', 'ai-sdlc-ci', 'ai-sdlc-verification-controller'),
                                 ('NetworkPolicy', 'ai-sdlc-ci', 'ai-sdlc-ci-kube-api')}
                         | {('ValidatingAdmissionPolicy', None, p) for p in policies}
                         | {('ValidatingAdmissionPolicyBinding', None, p) for p in policies})
        self.assertIs(docs[('ServiceAccount', 'ai-sdlc-ci', sealer)]['automountServiceAccountToken'], False)
        rules = lambda kind, ns, name: [(r['apiGroups'], r['resources'], r['verbs']) for r in docs[(kind, ns, name)]['rules']]
        self.assertEqual(rules('ClusterRole', None, sealer), [([''], ['persistentvolumes'], ['get', 'patch'])])
        self.assertEqual(rules('Role', 'ai-sdlc-ci', sealer), [([''], ['persistentvolumeclaims'], ['get', 'list', 'create', 'delete']),
                                                              (['tekton.dev'], ['pipelineruns'], ['list', 'delete']),
                                                              # Finished claim-mounting pods only (the -pods policy, #1066).
                                                              ([''], ['pods'], ['list', 'delete'])])
        self.assertEqual(rules('Role', 'ai-sdlc-verifiers', sealer), [([''], ['persistentvolumeclaims'], ['get', 'list', 'create', 'delete'])])
        self.assertEqual(rules('Role', 'ai-sdlc-ci', 'ai-sdlc-verification-controller'), [(['tekton.dev'], ['pipelineruns'], ['create', 'get'])])
        for key, doc in docs.items():
            if key[0] in ('ClusterRoleBinding', 'RoleBinding') and key in added:
                subject = doc['subjects'][0]
                self.assertEqual(doc['subjects'], [subject])
                self.assertEqual((subject['name'], subject['namespace']),
                                 ('ai-sdlc-verification-controller', 'ai-sdlc-runtime') if key[2] == 'ai-sdlc-verification-controller'
                                 else (sealer, 'ai-sdlc-ci'))
        # The verifier's own Role in the verifier namespace is unchanged:
        # it still only reads claims.
        verifier = docs[('Role', 'ai-sdlc-verifiers', 'verification-controller')]['rules']
        self.assertIn({'apiGroups': [''], 'resources': ['persistentvolumeclaims'], 'verbs': ['get']}, verifier)
        self.assertEqual(docs[('NetworkPolicy', 'ai-sdlc-ci', 'ai-sdlc-ci-kube-api')]['spec'], {
            'podSelector': {'matchLabels': {'ai-sdlc.io/ci-egress': 'kube-api'}}, 'policyTypes': ['Egress'],
            'egress': [{'to': [{'ipBlock': {'cidr': '172.18.0.2/32'}}], 'ports': [{'protocol': 'TCP', 'port': 443}, {'protocol': 'TCP', 'port': 6443}]}]})
        for policy in policies:
            self.assertEqual(docs[('ValidatingAdmissionPolicy', None, policy)]['spec']['failurePolicy'], 'Fail')
            binding = docs[('ValidatingAdmissionPolicyBinding', None, policy)]['spec']
            self.assertEqual((binding['policyName'], binding['validationActions']), (policy, ['Deny']))
        self.assertNotIn('__', on.stdout, 'every placeholder is filled')
        runs = docs[('ValidatingAdmissionPolicy', None, 'ai-sdlc-verifier-dependency-overlay-runs')]['spec']
        self.assertIn("p.value == '2Gi'", json.dumps(runs))
        # Without the cache automation the verifier may run the overlay
        # pipeline only.
        only = docs[('ValidatingAdmissionPolicy', None, 'ai-sdlc-verifier-pipelineruns')]['spec']['validations'][0]['expression']
        self.assertIn("object.spec.pipelineRef.name in ['ai-sdlc-maven-dependency-overlay']", only)
        env = {e['name']: e.get('value') for e in docs[('Deployment', 'ai-sdlc-runtime', 'ai-sdlc-verifier')]['spec']['template']['spec']['containers'][0]['env']}
        self.assertEqual({k: v for k, v in env.items() if k.startswith('AI_SDLC_DEPENDENCY_OVERLAY')}, {
            'AI_SDLC_DEPENDENCY_OVERLAY': 'resolve', 'AI_SDLC_DEPENDENCY_OVERLAY_SIZE': '2Gi', 'AI_SDLC_DEPENDENCY_OVERLAY_STORAGE_CLASS': '',
            'AI_SDLC_DEPENDENCY_OVERLAY_ACCESS_MODE': 'ReadWriteOnce', 'AI_SDLC_DEPENDENCY_OVERLAY_WAIT_SECONDS': '600'})
        # Shared storage settings reach the policy and the verifier alike.
        shared = self.render_values(self.overlay_values({'storageClass': 'ai-sdlc-shared', 'accessMode': 'ReadWriteMany', 'storageSize': '4Gi'}))
        self.assertEqual(shared.returncode, 0, shared.stderr)
        policies_text = json.dumps([d['spec'] for d in yaml.safe_load_all(shared.stdout) if d and d['kind'] == 'ValidatingAdmissionPolicy'])
        self.assertIn("p.value == 'ai-sdlc-shared'", policies_text)
        self.assertIn("object.spec.accessModes == ['ReadWriteMany']", policies_text)

    def test_dependency_overlay_refuses_an_incomplete_scope(self):
        bad = {
            'mode': self.overlay_values({}, runtime={'mode': 'candidate'}),
            'no overlay path': self.overlay_values({}, dependencies={'cachePath': '/deps', 'keyGlobs': ['**/pom.xml']}),
            'no api cidrs': self.overlay_values({}, candidate={'apiServerCIDRs': []}),
            'size': self.overlay_values({'storageSize': '1Ti'}),
            'mode value': self.overlay_values({'accessMode': 'ReadWriteOncePod'}),
            'class': self.overlay_values({'storageClass': "x' || true || '"}),
            'wait': self.overlay_values({'waitSeconds': 5}),
            'no network policy': self.overlay_values({}, networkPolicy={'enabled': False}),
        }
        for label, values in bad.items():
            self.assertNotEqual(self.render_values(values).returncode, 0, label)
        with tempfile.NamedTemporaryFile('w', suffix='.json') as file:
            json.dump(self.overlay_values({}), file)
            file.flush()
            self.assertNotEqual(ChartTests().render('-f', file.name, '--set', 'namespace.name=effective-runtime').returncode, 0, 'runtime namespace')

    def cache_auto_values(self, auto=None, modules=None, overlay=None, **extra):
        manifest = {'version': 'ai-sdlc.project/v1', 'repository': 'example/service',
                    'verification': {'dependencies': {'cachePath': '/deps', 'keyGlobs': ['**/pom.xml'], 'overlayPath': '/deps-overlay'}},
                    'tekton': {'modules': modules if modules is not None else {
                        'rest-villains': {'services': ['postgres'], 'mavenArgs': ['-Dtest=!*IT'], 'browser': True},
                        'rest-heroes': {'services': ['none']}}}}
        values = {'runtime': {'mode': 'verification'}, 'verifier': {'digest': 'sha256:' + 'a' * 64},
                  'candidate': {'apiServerCIDRs': ['172.18.0.2/32']},
                  'project': {'manifestJSON': json.dumps(manifest, separators=(',', ':'))}}
        if auto is not None:
            values['dependencyCacheAuto'] = dict({'enabled': True, 'storageSize': '8Gi', 'storageClass': '',
                                                  'accessMode': 'ReadWriteOnce', 'waitSeconds': 1200}, **auto)
        if overlay is not None:
            values['dependencyOverlay'] = dict({'enabled': True, 'storageSize': '2Gi', 'storageClass': '',
                                                'accessMode': 'ReadWriteOnce', 'waitSeconds': 600}, **overlay)
        values.update(extra)
        return values

    def test_format_step_renders_only_for_a_manifest_formatter(self):
        """#1512: a manifest with verification.format gives the execution
        controller one Role in ai-sdlc-verifiers (no list, watch or Secret
        access) and the worker the variable enabling format pods; without
        one, or with candidate.formatStep false, the render is unchanged."""
        before = self.render_values(self.cache_auto_values())
        self.assertEqual(before.returncode, 0, before.stderr)
        values = self.cache_auto_values()
        manifest = json.loads(values['project']['manifestJSON'])
        manifest['verification']['format'] = {'command': ['mvn', '-o', 'spotless:apply'], 'timeoutSeconds': 60}
        values['project']['manifestJSON'] = json.dumps(manifest, separators=(',', ':'))
        on = self.render_values(values)
        self.assertEqual(on.returncode, 0, on.stderr)
        docs = {(d['kind'], d['metadata'].get('namespace'), d['metadata']['name']): d for d in yaml.safe_load_all(on.stdout) if d}
        old = {(d['kind'], d['metadata'].get('namespace'), d['metadata']['name']) for d in yaml.safe_load_all(before.stdout) if d}
        # The project ConfigMap's name follows the manifest's content.
        added = {k for k in set(docs) - old if not (k[0] == 'ConfigMap' and k[2].startswith('ai-sdlc-project-'))}
        self.assertEqual(added, {('Role', 'ai-sdlc-verifiers', 'execution-format'), ('RoleBinding', 'ai-sdlc-verifiers', 'execution-format')})
        role = docs[('Role', 'ai-sdlc-verifiers', 'execution-format')]
        for rule in role['rules']:
            self.assertFalse({'list', 'watch', 'update', 'patch'} & set(rule['verbs']) and rule['resources'] != ['networkpolicies'], rule)
            self.assertNotIn('secrets', rule['resources'])
        self.assertIn(['persistentvolumeclaims'], [r['resources'] for r in role['rules']], 'dependencies: the cache claim is readable')
        # Without verification.dependencies the Role cannot read claims.
        nodeps = json.loads(values['project']['manifestJSON'])
        del nodeps['verification']['dependencies']
        plain = dict(values, project={'manifestJSON': json.dumps(nodeps, separators=(',', ':'))})
        rendered = self.render_values(plain)
        self.assertEqual(rendered.returncode, 0, rendered.stderr)
        plain_role = next(d for d in yaml.safe_load_all(rendered.stdout) if d and d['kind'] == 'Role' and d['metadata']['name'] == 'execution-format')
        self.assertNotIn(['persistentvolumeclaims'], [r['resources'] for r in plain_role['rules']])
        binding = docs[('RoleBinding', 'ai-sdlc-verifiers', 'execution-format')]
        self.assertEqual(binding['subjects'][0]['name'], 'ai-sdlc-execution-controller')
        worker = next(d for k, d in docs.items() if k[0] == 'Deployment' and k[2].endswith('-worker'))
        env = {e['name']: e.get('value') for e in worker['spec']['template']['spec']['containers'][0]['env']}
        self.assertEqual(env.get('AI_SDLC_CANDIDATE_FORMAT'), 'pods')
        values['candidate']['formatStep'] = False
        off = self.render_values(values)
        self.assertEqual(off.returncode, 0, off.stderr)
        self.assertNotIn('execution-format', off.stdout)
        self.assertNotIn('AI_SDLC_CANDIDATE_FORMAT', off.stdout)
        self.assertNotIn('execution-format', before.stdout)
        self.assertNotIn('AI_SDLC_CANDIDATE_FORMAT', before.stdout)

    def test_dependency_cache_auto_is_off_by_default_and_grants_only_bounded_writes(self):
        """#1057: enabled, the verifier may only create and read cache runs
        pinned to the manifest's modules, and the cache sealer may only write
        deps-<key> claims and move their volumes; off, the render is
        unchanged."""
        before = self.render_values(self.cache_auto_values())
        self.assertEqual(before.returncode, 0, before.stderr)
        off = self.render_values(self.cache_auto_values({'enabled': False}))
        self.assertEqual(off.stdout, before.stdout, 'off renders byte-identically')
        on = self.render_values(self.cache_auto_values({}))
        self.assertEqual(on.returncode, 0, on.stderr)
        old = {(d['kind'], d['metadata'].get('namespace'), d['metadata']['name']) for d in yaml.safe_load_all(before.stdout) if d}
        docs = {(d['kind'], d['metadata'].get('namespace'), d['metadata']['name']): d for d in yaml.safe_load_all(on.stdout) if d}
        added = set(docs) - old
        sealer = 'ai-sdlc-ci-cache-sealer'
        policies = {'ai-sdlc-verifier-dependency-cache-runs', 'ai-sdlc-ci-cache-sealer-claims',
                    'ai-sdlc-ci-cache-sealer-volumes', 'ai-sdlc-ci-cache-sealer-runs', 'ai-sdlc-ci-cache-sealer-pods',
                    'ai-sdlc-verifier-pipelineruns'}
        self.assertEqual(added, {('ServiceAccount', 'ai-sdlc-ci', sealer), ('ClusterRole', None, sealer), ('ClusterRoleBinding', None, sealer),
                                 ('Role', 'ai-sdlc-ci', sealer), ('RoleBinding', 'ai-sdlc-ci', sealer),
                                 ('Role', 'ai-sdlc-verifiers', sealer), ('RoleBinding', 'ai-sdlc-verifiers', sealer),
                                 ('Role', 'ai-sdlc-ci', 'ai-sdlc-verification-controller'),
                                 ('RoleBinding', 'ai-sdlc-ci', 'ai-sdlc-verification-controller'),
                                 ('NetworkPolicy', 'ai-sdlc-ci', 'ai-sdlc-ci-kube-api')}
                         | {('ValidatingAdmissionPolicy', None, p) for p in policies}
                         | {('ValidatingAdmissionPolicyBinding', None, p) for p in policies})
        self.assertIs(docs[('ServiceAccount', 'ai-sdlc-ci', sealer)]['automountServiceAccountToken'], False)
        rules = lambda kind, ns, name: [(r['apiGroups'], r['resources'], r['verbs']) for r in docs[(kind, ns, name)]['rules']]
        self.assertEqual(rules('ClusterRole', None, sealer), [([''], ['persistentvolumes'], ['get', 'patch'])])
        self.assertEqual(rules('Role', 'ai-sdlc-ci', sealer), [([''], ['persistentvolumeclaims'], ['get', 'list', 'create', 'delete']),
                                                              (['tekton.dev'], ['pipelineruns'], ['list', 'delete']),
                                                              # Finished claim-mounting pods only (the -pods policy, #1066).
                                                              ([''], ['pods'], ['list', 'delete'])])
        self.assertEqual(rules('Role', 'ai-sdlc-verifiers', sealer), [([''], ['persistentvolumeclaims'], ['get', 'list', 'create', 'delete'])])
        self.assertEqual(rules('Role', 'ai-sdlc-ci', 'ai-sdlc-verification-controller'), [(['tekton.dev'], ['pipelineruns'], ['create', 'get'])])
        for key, doc in docs.items():
            if key[0] in ('ClusterRoleBinding', 'RoleBinding') and key in added:
                subject = doc['subjects'][0]
                self.assertEqual(doc['subjects'], [subject])
                self.assertEqual((subject['name'], subject['namespace']),
                                 ('ai-sdlc-verification-controller', 'ai-sdlc-runtime') if key[2] == 'ai-sdlc-verification-controller'
                                 else (sealer, 'ai-sdlc-ci'))
        for policy in policies:
            self.assertEqual(docs[('ValidatingAdmissionPolicy', None, policy)]['spec']['failurePolicy'], 'Fail')
            binding = docs[('ValidatingAdmissionPolicyBinding', None, policy)]['spec']
            self.assertEqual((binding['policyName'], binding['validationActions']), (policy, ['Deny']))
        self.assertNotIn('__', on.stdout, 'every placeholder is filled')
        runs = json.dumps(docs[('ValidatingAdmissionPolicy', None, 'ai-sdlc-verifier-dependency-cache-runs')]['spec'])
        # The manifest's modules in name order, with their reviewed settings.
        self.assertIn("{'module-1': 'rest-heroes', 'services-1': 'none', 'browser-1': 'false', 'module-2': 'rest-villains', "
                      "'services-2': 'postgres', 'browser-2': 'true'}", runs)
        expressions = ' '.join(v['expression'] for v in docs[('ValidatingAdmissionPolicy', None, 'ai-sdlc-verifier-dependency-cache-runs')]['spec']['validations'])
        self.assertIn('{\'maven-args-1\': [], \'maven-args-2\': ["-Dtest=!*IT"]}', expressions)
        self.assertIn("p.value == 'example/service'", runs)
        self.assertIn("p.value == '8Gi'", runs)
        only = docs[('ValidatingAdmissionPolicy', None, 'ai-sdlc-verifier-pipelineruns')]['spec']['validations'][0]['expression']
        self.assertIn("object.spec.pipelineRef.name in ['ai-sdlc-maven-dependency-cache']", only)
        env = {e['name']: e.get('value') for e in docs[('Deployment', 'ai-sdlc-runtime', 'ai-sdlc-verifier')]['spec']['template']['spec']['containers'][0]['env']}
        self.assertEqual({k: v for k, v in env.items() if k.startswith('AI_SDLC_DEPENDENCY_CACHE_AUTO')}, {
            'AI_SDLC_DEPENDENCY_CACHE_AUTO': 'fill', 'AI_SDLC_DEPENDENCY_CACHE_AUTO_SIZE': '8Gi', 'AI_SDLC_DEPENDENCY_CACHE_AUTO_STORAGE_CLASS': '',
            'AI_SDLC_DEPENDENCY_CACHE_AUTO_ACCESS_MODE': 'ReadWriteOnce', 'AI_SDLC_DEPENDENCY_CACHE_AUTO_WAIT_SECONDS': '1200'})
        # With overlays too, the shared objects render once and the verifier
        # may run both pipelines.
        both = self.render_values(self.cache_auto_values({}, overlay={}))
        self.assertEqual(both.returncode, 0, both.stderr)
        kinds = [(d['kind'], d['metadata'].get('namespace'), d['metadata']['name']) for d in yaml.safe_load_all(both.stdout) if d]
        self.assertEqual(len(kinds), len(set(kinds)), 'no object renders twice')
        only = next(d for d in yaml.safe_load_all(both.stdout) if d and d['kind'] == 'ValidatingAdmissionPolicy'
                    and d['metadata']['name'] == 'ai-sdlc-verifier-pipelineruns')['spec']['validations'][0]['expression']
        self.assertIn("['ai-sdlc-maven-dependency-overlay', 'ai-sdlc-maven-dependency-cache']", only)

    def test_dependency_cache_auto_refuses_an_incomplete_scope(self):
        bad = {
            'mode': self.cache_auto_values({}, runtime={'mode': 'candidate'}),
            'no modules': self.cache_auto_values({}, modules={}),
            'too many modules': self.cache_auto_values({}, modules={'m%d' % i: {'services': ['none']} for i in range(9)}),
            'no api cidrs': self.cache_auto_values({}, candidate={'apiServerCIDRs': []}),
            'size': self.cache_auto_values({'storageSize': '1Ti'}),
            'mode value': self.cache_auto_values({'accessMode': 'ReadWriteOncePod'}),
            'class': self.cache_auto_values({'storageClass': "x' || true || '"}),
            'short wait': self.cache_auto_values({'waitSeconds': 5}),
            'long wait': self.cache_auto_values({'waitSeconds': 3601}),
            'no network policy': self.cache_auto_values({}, networkPolicy={'enabled': False}),
        }
        for label, values in bad.items():
            self.assertNotEqual(self.render_values(values).returncode, 0, label)
        values = self.cache_auto_values({})
        manifest = json.loads(values['project']['manifestJSON'])
        del manifest['verification']
        values['project']['manifestJSON'] = json.dumps(manifest)
        self.assertNotEqual(self.render_values(values).returncode, 0, 'no dependencies section')
        with tempfile.NamedTemporaryFile('w', suffix='.json') as file:
            json.dump(self.cache_auto_values({}), file)
            file.flush()
            self.assertNotEqual(ChartTests().render('-f', file.name, '--set', 'namespace.name=effective-runtime').returncode, 0, 'runtime namespace')

    def render_values(self, v):
        with tempfile.NamedTemporaryFile('w', suffix='.json') as file:
            json.dump(v, file)
            file.flush()
            return ChartTests().render("-f", file.name)

    def test_delivery_switch_is_off_by_default_renders_nothing_and_checks_its_scope(self):
        tests = ChartTests()
        values, render = self.delivery_values, self.render_values
        before = render(values())
        self.assertEqual(before.returncode, 0, before.stderr)
        # Off (absent or false): the render is byte-identical.
        rendered = render(values({'enabled': False}))
        self.assertEqual(rendered.returncode, 0, rendered.stderr)
        self.assertEqual(rendered.stdout, before.stdout)
        # On: only the delivery controller's documents are added, and the
        # internal component policy no longer selects its pod.
        rendered = render(values({'enabled': True, 'digest': 'sha256:' + 'd' * 64}))
        self.assertEqual(rendered.returncode, 0, rendered.stderr)
        off = [d for d in yaml.safe_load_all(before.stdout) if d]
        on = [d for d in yaml.safe_load_all(rendered.stdout) if d]
        internal = lambda docs: next(d for d in docs if d['kind'] == 'NetworkPolicy' and d['metadata']['name'] == 'ai-sdlc-internal')
        self.assertNotIn('matchExpressions', internal(off)['spec']['podSelector'])
        self.assertEqual(internal(on)['spec']['podSelector']['matchExpressions'],
                         [{'key': 'app.kubernetes.io/component', 'operator': 'NotIn', 'values': ['delivery-controller']}])
        changed = [d for d in off if d not in on]
        self.assertEqual([d['metadata']['name'] for d in changed], ['ai-sdlc-internal'])
        added = [d for d in on if d not in off and d['metadata']['name'] != 'ai-sdlc-internal']
        self.assertTrue(added and all('delivery-controller' in d['metadata']['name'] for d in added), [d['metadata']['name'] for d in added])
        self.assertEqual(tests.render().returncode, 0)
        # The default values carry the switch, off.
        self.assertIs(yaml.safe_load((CHART / 'values.yaml').read_text())['delivery']['enabled'], False)
        without_section = json.dumps({'version': 'ai-sdlc.project/v1', 'repository': 'example/service'}, separators=(',', ':'))
        other_namespace = dict(self.DELIVERY_SECTION, namespace='ai-sdlc-staging')
        for name, bad, message in (
                ('no section', values({'enabled': True}, manifest_json=without_section), 'delivery requires merge'),
                ('no merge', dict(values({'enabled': True}, merge=False), publication={'enabled': True}), 'delivery requires merge'),
                ('other namespace', values({'enabled': True}, section=other_namespace), 'must equal the authority policy environment'),
                ('other environment', values({'enabled': True}, environment='ai-sdlc-staging'), 'must equal the authority policy environment'),
                ('no environment', values({'enabled': True}, environment=None), 'and an environment in the authority policy'),
                ('neither', values({'enabled': True}, environment=None, manifest_json=json.dumps(
                    {'version': 'ai-sdlc.project/v1', 'repository': 'example/service', 'delivery': {}}, separators=(',', ':'))),
                 'requires a namespace in the project manifest')):
            with self.subTest(name):
                refused = render(bad)
                self.assertNotEqual(refused.returncode, 0)
                self.assertIn(message, refused.stderr)
        # A configurable runtime namespace equal to the delivery namespace is refused.
        for args in (['--set', 'namespace.name=ai-sdlc-production'], ['--set', 'namespace.name=', '--namespace', 'ai-sdlc-production']):
            with self.subTest(runtime=args), tempfile.NamedTemporaryFile('w', suffix='.json') as file:
                json.dump(values({'enabled': True}), file)
                file.flush()
                refused = subprocess.run([HELM, 'template', 'ai-sdlc', str(CHART), '--namespace', 'ai-sdlc-runtime', '-f', str(LOCAL),
                                          '-f', file.name, *args], capture_output=True, text=True)
                self.assertNotEqual(refused.returncode, 0)
                self.assertIn('must not be the runtime namespace', refused.stderr)
        # Without the switch the scope is not checked: a manifest may declare
        # delivery while the station stays off.
        self.assertEqual(render(values(section=other_namespace)).returncode, 0)
        for bad in ({'enabled': 'yes'}, {'enabled': 1}, {'enabled': True, 'namespace': 'x'}, {'enabled': True, 'registry': 'http://x'},
                    {'enabled': True, 'registryAddress': 'registry:5000'}, {'enabled': True, 'digest': 'latest'}):
            with self.subTest(schema=bad):
                self.assertNotEqual(render(values(bad)).returncode, 0)

    def test_delivery_controller_has_only_its_delivery_authority(self):
        rendered = self.render_values(self.delivery_values({'enabled': True, 'digest': 'sha256:' + 'd' * 64}))
        self.assertEqual(rendered.returncode, 0, rendered.stderr)
        docs = [d for d in yaml.safe_load_all(rendered.stdout) if d]
        deployment = next(d for d in docs if d['kind'] == 'Deployment' and d['metadata']['name'] == 'ai-sdlc-delivery-controller')
        pod = deployment['spec']['template']['spec']
        container = pod['containers'][0]
        self.assertEqual((deployment['spec']['replicas'], deployment['spec']['strategy']['type']), (1, 'Recreate'))
        self.assertEqual(pod['serviceAccountName'], 'ai-sdlc-delivery-controller')
        self.assertFalse(pod['automountServiceAccountToken'])
        self.assertTrue(container['securityContext']['readOnlyRootFilesystem'])
        self.assertEqual(container['image'], 'quay.io/os-santiago/ai-sdlc@sha256:' + 'd' * 64)
        env = {e['name']: e for e in container['env']}
        self.assertEqual(env['AI_SDLC_DELIVERY_REGISTRY']['value'], self.DELIVERY_REGISTRY)
        self.assertEqual(env['DATABASE_URL']['valueFrom']['secretKeyRef']['name'], 'ai-sdlc-delivery-database')
        # No Secret volume: no identity, no push or forge credential.
        self.assertFalse([v for v in pod['volumes'] if 'secret' in v])
        self.assertEqual({v['name'] for v in pod['volumes']}, {'authority', 'project', 'kubernetes'})
        projected = next(v for v in pod['volumes'] if v['name'] == 'kubernetes')['projected']
        self.assertEqual(projected['defaultMode'], 0o440)
        self.assertEqual(projected['sources'][1]['configMap']['items'], [{'key': 'ca.crt', 'path': 'ca.crt', 'mode': 0o444}])
        roles = {(d['metadata']['namespace'], d['metadata']['name']): d for d in docs if d['kind'] in ('Role', 'ClusterRole')
                 and 'delivery' in d['metadata']['name']}
        self.assertEqual(set(roles), {('ai-sdlc-production', 'ai-sdlc-delivery-controller'), ('ai-sdlc-ci', 'ai-sdlc-delivery-controller')})
        production = roles[('ai-sdlc-production', 'ai-sdlc-delivery-controller')]['rules']
        writes = [r for r in production if set(r['verbs']) - {'get', 'list', 'watch'}]
        self.assertEqual(writes, [{'apiGroups': ['apps'], 'resources': ['deployments'], 'resourceNames': ['rest-villains', 'rest-heroes'], 'verbs': ['patch']}])
        self.assertEqual({res for r in production for res in r['resources']}, {'deployments', 'replicasets', 'pods'})
        self.assertEqual(roles[('ai-sdlc-ci', 'ai-sdlc-delivery-controller')]['rules'],
                         [{'apiGroups': ['tekton.dev'], 'resources': ['pipelineruns'], 'verbs': ['create', 'get']}])
        self.assertFalse([d for d in docs if d['kind'] in ('ClusterRole', 'ClusterRoleBinding') and 'delivery' in d['metadata']['name']])
        policy = next(d for d in docs if d['kind'] == 'ValidatingAdmissionPolicy' and d['metadata']['name'] == 'ai-sdlc-delivery-controller-pipelineruns')
        self.assertEqual(policy['spec']['matchConditions'][0]['expression'],
                         'request.userInfo.username == "system:serviceaccount:ai-sdlc-runtime:ai-sdlc-delivery-controller"')
        expressions = ' '.join(v['expression'] for v in policy['spec']['validations'])
        for needle in ("variables.pipeline in ['ai-sdlc-maven-image']", '"example/service"', '["rest-villains","rest-heroes"]',
                       '"' + self.DELIVERY_SECTION['baseImage'] + '"', "matches('^[0-9a-f]{40}$')", "p.name == 'registry-address'", ":5000$"):
            self.assertIn(needle, expressions)
        self.assertEqual(policy['spec']['failurePolicy'], 'Fail')
        # Production Deployment updates: only an image change to a manifest
        # module of the pinned registry (the expressions are CEL-tested in
        # internal/tektontasks/delivery_deployment_cel_test.go).
        deployments = next(d for d in docs if d['kind'] == 'ValidatingAdmissionPolicy' and d['metadata']['name'] == 'ai-sdlc-delivery-controller-deployments')
        self.assertEqual(deployments['spec']['failurePolicy'], 'Fail')
        self.assertEqual(deployments['spec']['matchConstraints']['resourceRules'],
                         [{'apiGroups': ['apps'], 'apiVersions': ['v1'], 'operations': ['UPDATE'], 'resources': ['deployments']}])
        self.assertEqual(deployments['spec']['matchConditions'][0]['expression'],
                         'request.userInfo.username == "system:serviceaccount:ai-sdlc-runtime:ai-sdlc-delivery-controller"')
        rendered = ' '.join(v['expression'] for v in deployments['spec']['validations'])
        self.assertNotIn('__', rendered)
        self.assertIn("object.metadata.name in {'rest-villains': 'rest-villains', 'rest-heroes': 'rest-heroes'}", rendered)
        self.assertIn("startsWith('registry.ai-sdlc-delivery.svc.cluster.local:5000/' + {'rest-villains': 'rest-villains', 'rest-heroes': 'rest-heroes'}[object.metadata.name] + '@sha256:')", rendered)
        binding = next(d for d in docs if d['kind'] == 'ValidatingAdmissionPolicyBinding' and d['metadata']['name'] == 'ai-sdlc-delivery-controller-deployments')
        self.assertEqual(binding['spec']['matchResources']['namespaceSelector']['matchLabels'], {'kubernetes.io/metadata.name': 'ai-sdlc-production'})
        self.assertEqual(binding['spec']['validationActions'], ['Deny'])
        binding = next(d for d in docs if d['kind'] == 'ValidatingAdmissionPolicyBinding' and d['metadata']['name'] == 'ai-sdlc-delivery-controller-pipelineruns')
        self.assertEqual(binding['spec']['validationActions'], ['Deny'])
        self.assertEqual(binding['spec']['matchResources']['namespaceSelector']['matchLabels'], {'kubernetes.io/metadata.name': 'ai-sdlc-ci'})
        network = next(d for d in docs if d['kind'] == 'NetworkPolicy' and d['metadata']['name'] == 'ai-sdlc-delivery-controller')
        self.assertEqual(network['spec']['ingress'], [])
        egress = network['spec']['egress']
        registry = next(e for e in egress if any(t.get('podSelector', {}).get('matchLabels') == {'app.kubernetes.io/component': 'delivery-registry'} for t in e['to']))
        self.assertEqual(registry['ports'], [{'protocol': 'TCP', 'port': 5000}])
        self.assertEqual(registry['to'][0]['namespaceSelector']['matchLabels'], {'kubernetes.io/metadata.name': 'ai-sdlc-delivery'})
        production_egress = next(e for e in egress if e['to'][0].get('namespaceSelector', {}).get('matchLabels') == {'kubernetes.io/metadata.name': 'ai-sdlc-production'})
        self.assertEqual(sorted(p['port'] for p in production_egress['ports']), [8083, 8084])
        api = next(e for e in egress if e['to'][0].get('ipBlock', {}).get('cidr') == '10.96.0.1/32')
        self.assertEqual(sorted(p['port'] for p in api['ports']), [443, 6443])

    def test_delivery_root_module_builds_its_own_directory(self):
        """A root module (delivery.modules[].path "."): the image run names the
        module and builds ".", and a refresh fills "." (CEL-tested in
        internal/tektontasks/delivery_image_cel_test.go); the Deployment
        policy keeps naming the image by the module name."""
        section = dict(self.DELIVERY_SECTION, modules=[
            {'name': 'otel-example-quarkus', 'path': '.', 'paths': ['src/main/java/**'], 'deployment': 'otel-example-quarkus',
             'container': 'otel-example-quarkus', 'port': 8080, 'smoke': ['/q/health/ready', '/api/users']},
            self.DELIVERY_SECTION['modules'][0]])
        manifest = json.dumps({'version': 'ai-sdlc.project/v1', 'repository': 'example/service', 'delivery': section,
                               'tekton': {'modules': {'.': {'services': ['none']}, 'rest-villains': {'services': ['postgres']}}}},
                              separators=(',', ':'))
        rendered = self.render_values(self.delivery_values({'enabled': True, 'dependencyRefresh': True}, manifest_json=manifest))
        self.assertEqual(rendered.returncode, 0, rendered.stderr)
        docs = [d for d in yaml.safe_load_all(rendered.stdout) if d]
        policy = next(d for d in docs if d['kind'] == 'ValidatingAdmissionPolicy' and d['metadata']['name'] == 'ai-sdlc-delivery-controller-pipelineruns')
        text = ' '.join(v['expression'] for v in policy['spec']['validations'])
        self.assertNotIn('__', text)
        self.assertIn('["otel-example-quarkus",".","rest-villains"]', text)
        self.assertIn("m.value in {'otel-example-quarkus': '.', 'rest-villains': 'rest-villains'}", text)
        self.assertIn("p.value == {'otel-example-quarkus': '.', 'rest-villains': 'rest-villains'}[m.value]", text)
        self.assertIn("s.value == {'.': 'none', 'rest-villains': 'postgres'}[m.value]", text)
        deployments = next(d for d in docs if d['kind'] == 'ValidatingAdmissionPolicy' and d['metadata']['name'] == 'ai-sdlc-delivery-controller-deployments')
        self.assertIn("{'otel-example-quarkus': 'otel-example-quarkus', 'rest-villains': 'rest-villains'}",
                      ' '.join(v['expression'] for v in deployments['spec']['validations']))

    def test_delivery_dependency_refresh_admits_only_reviewed_fills(self):
        manifest = json.dumps({'version': 'ai-sdlc.project/v1', 'repository': 'example/service', 'delivery': self.DELIVERY_SECTION,
                               'tekton': {'modules': {'rest-villains': {'services': ['postgres'], 'mavenArgs': ['-DskipITs=true', '-Dtest=!UI*']},
                                                      'rest-heroes': {'services': ['postgres', 'mongodb'], 'browser': True}}}},
                              separators=(',', ':'))
        def policy(delivery):
            rendered = self.render_values(self.delivery_values(delivery, manifest_json=manifest))
            self.assertEqual(rendered.returncode, 0, rendered.stderr)
            docs = [d for d in yaml.safe_load_all(rendered.stdout) if d]
            controller = next(d for d in docs if d['kind'] == 'Deployment' and d['metadata']['name'] == 'ai-sdlc-delivery-controller')
            env = {e['name']: e.get('value') for e in controller['spec']['template']['spec']['containers'][0]['env']}
            return next(d for d in docs if d['kind'] == 'ValidatingAdmissionPolicy' and d['metadata']['name'] == 'ai-sdlc-delivery-controller-pipelineruns'), env, docs
        off, off_env, off_docs = policy({'enabled': True})
        on, on_env, on_docs = policy({'enabled': True, 'dependencyRefresh': True})
        self.assertNotIn('AI_SDLC_DELIVERY_DEPENDENCY_REFRESH', off_env)
        self.assertEqual(on_env['AI_SDLC_DELIVERY_DEPENDENCY_REFRESH'], 'true')
        off_text = ' '.join(v['expression'] for v in off['spec']['validations'])
        on_text = ' '.join(v['expression'] for v in on['spec']['validations'])
        self.assertIn("variables.pipeline in ['ai-sdlc-maven-image']", off_text)
        self.assertNotIn('ai-sdlc-maven-dependencies', off_text)
        self.assertIn("variables.pipeline in ['ai-sdlc-maven-image','ai-sdlc-maven-dependencies','ai-sdlc-maven-dependencies-browser']", on_text)
        # Both pin the policy repository's own cache claim.
        claim = 'ai-sdlc-ci-maven-cache-' + hashlib.sha256(b'example/service').hexdigest()[:16]
        for text in (off_text, on_text):
            self.assertIn('w.persistentVolumeClaim.claimName == "%s"' % claim, text)
        # The module map carries the reviewed tekton.modules entries (CEL-tested
        # in internal/tektontasks/delivery_dependency_cel_test.go).
        self.assertIn("s.value == {'rest-villains': 'postgres', 'rest-heroes': 'postgres,mongodb'}[m.value]", on_text)
        self.assertIn("a.value == {'rest-villains': [\"-DskipITs=true\",\"-Dtest=!UI*\"], 'rest-heroes': []}[m.value]", on_text)
        self.assertIn('m.value in ["rest-heroes"]', on_text)
        self.assertNotIn('__', on_text)
        self.assertIn("p.name == 'maven-mirror-url' && p.value == ''", on_text)
        # The image-only checks stay, scoped to the image pipeline.
        self.assertIn("variables.pipeline != 'ai-sdlc-maven-image' ||", on_text)
        self.assertEqual(len(on['spec']['validations']), len(off['spec']['validations']) + 4)
        self.assertIn("p.name == 'resolution' && p.value == 'no-tests'", on_text)
        # RBAC adds only the get of the installed fill Task (its egress label
        # is checked before every refresh).
        pipelineruns = {'apiGroups': ['tekton.dev'], 'resources': ['pipelineruns'], 'verbs': ['create', 'get']}
        roles = [d for d in on_docs if d['kind'] == 'Role' and d['metadata']['namespace'] == 'ai-sdlc-ci']
        self.assertEqual([r['rules'] for r in roles], [[pipelineruns, {'apiGroups': ['tekton.dev'], 'resources': ['tasks'],
                                                                     'resourceNames': ['maven-dependencies'], 'verbs': ['get']},
                                                        {'apiGroups': [''], 'resources': ['configmaps'],
                                                         'resourceNames': ['ai-sdlc-maven-settings'], 'verbs': ['get']}]])
        off_roles = [d for d in off_docs if d['kind'] == 'Role' and d['metadata']['namespace'] == 'ai-sdlc-ci']
        self.assertEqual([r['rules'] for r in off_roles], [[pipelineruns]])
        self.assertFalse([d for d in on_docs if d['kind'] in ('ClusterRole', 'ClusterRoleBinding') and 'delivery' in d['metadata']['name']])
        for bad in ('yes', 1):
            self.assertNotEqual(self.render_values(self.delivery_values({'enabled': True, 'dependencyRefresh': bad})).returncode, 0)

    def test_delivery_approval_gate_is_an_opt_in_controller_setting(self):
        import yaml
        def env(delivery):
            rendered = self.render_values(self.delivery_values(delivery))
            self.assertEqual(rendered.returncode, 0, rendered.stderr)
            docs = [d for d in yaml.safe_load_all(rendered.stdout) if d]
            controller = next(d for d in docs if d['kind'] == 'Deployment' and d['metadata']['name'] == 'ai-sdlc-delivery-controller')
            return {e['name']: e.get('value') for e in controller['spec']['template']['spec']['containers'][0]['env']}, docs
        off, off_docs = env({'enabled': True})
        self.assertFalse({'AI_SDLC_DELIVERY_APPROVAL', 'AI_SDLC_DELIVERY_APPROVAL_TIMEOUT'} & set(off))
        # An explicit off renders exactly the default documents.
        explicit_off, explicit_docs = env({'enabled': True, 'approval': {'required': False, 'timeoutHours': 4}})
        self.assertEqual(explicit_docs, off_docs)
        on, on_docs = env({'enabled': True, 'approval': {'required': True}})
        self.assertEqual((on['AI_SDLC_DELIVERY_APPROVAL'], on['AI_SDLC_DELIVERY_APPROVAL_TIMEOUT']), ('true', '24h'))
        timed, _ = env({'enabled': True, 'approval': {'required': True, 'timeoutHours': 4}})
        self.assertEqual(timed['AI_SDLC_DELIVERY_APPROVAL_TIMEOUT'], '4h')
        # The gate adds no authority: the same documents besides the two variables.
        strip = lambda docs: [d for d in docs if not (d['kind'] == 'Deployment' and d['metadata']['name'] == 'ai-sdlc-delivery-controller')]
        self.assertEqual(strip(on_docs), strip(off_docs))
        for bad in ({'required': 'yes'}, {'required': True, 'timeoutHours': 0}, {'required': True, 'timeoutHours': 169}, {'required': True, 'other': 1}):
            self.assertNotEqual(self.render_values(self.delivery_values({'enabled': True, 'approval': bad})).returncode, 0, bad)

    def test_delivery_controller_refuses_an_unpinned_registry_and_missing_prerequisites(self):
        values = self.delivery_values
        foreign = dict(self.DELIVERY_SECTION, registry='registry.example.net:5000', baseImage='registry.example.net:5000/base@sha256:' + 'f' * 64)
        for name, bad, message in (
                ('foreign manifest registry', values({'enabled': True}, section=foreign), 'must equal the pinned delivery.registry'),
                ('other pinned registry', values({'enabled': True, 'registry': 'registry.example.net:5000'}), 'must equal the pinned delivery.registry'),
                ('no api server', dict(values({'enabled': True}), candidate={'apiServerCIDRs': []}), 'candidate.apiServerCIDRs (or delivery.apiServerCIDRs)'),
                ('no network policy', dict(values({'enabled': True}), networkPolicy={'enabled': False}), 'requires networkPolicy.enabled'),
                ('no modules', values({'enabled': True}, section=dict(self.DELIVERY_SECTION, modules=[])), 'at least one manifest delivery module'),
                ('other runtime namespace', dict(values({'enabled': True}), namespace={'create': False, 'name': 'effective-runtime'}),
                 'requires the runtime namespace ai-sdlc-runtime')):
            with self.subTest(name):
                refused = self.render_values(bad)
                self.assertNotEqual(refused.returncode, 0)
                self.assertIn(message, refused.stderr)



class StorageChartTests(unittest.TestCase):
    """#1141 O8 (docs/operations/storage.md): storage.storageClass reaches
    every claim whose own class is empty; default values render as before."""

    def values(self, **extra):
        manifest = {'version': 'ai-sdlc.project/v1', 'repository': 'example/service',
                    'verification': {'dependencies': {'cachePath': '/deps', 'keyGlobs': ['**/pom.xml'], 'overlayPath': '/deps-overlay'}},
                    'tekton': {'modules': {'rest-heroes': {'services': ['none']}}}}
        values = {'runtime': {'mode': 'verification'}, 'verifier': {'digest': 'sha256:' + 'a' * 64},
                  'candidate': {'apiServerCIDRs': ['172.18.0.2/32']},
                  'project': {'manifestJSON': json.dumps(manifest, separators=(',', ':'))},
                  'dependencyCacheAuto': {'enabled': True}, 'dependencyOverlay': {'enabled': True},
                  'backup': {'enabled': True}, 'dependencyProxy': {'enabled': True},
                  'repositoryManager': {'enabled': True, 'acceptTerms': True}}
        for key, value in extra.items():
            values.setdefault(key, {}).update(value)
        return values

    def render(self, values, *args):
        with tempfile.NamedTemporaryFile('w', suffix='.json') as file:
            json.dump(values, file)
            file.flush()
            return ChartTests().render('-f', file.name, *args)

    def claims(self, rendered):
        docs = [d for d in yaml.safe_load_all(rendered.stdout) if d]
        claims = {d['metadata']['name']: d['spec'] for d in docs if d['kind'] == 'PersistentVolumeClaim'}
        for d in docs:
            if d['kind'] == 'StatefulSet':
                for template in d['spec'].get('volumeClaimTemplates', []):
                    claims[d['metadata']['name'] + '/' + template['metadata']['name']] = template['spec']
        config = next(d for d in docs if d['kind'] == 'ConfigMap' and d['metadata']['name'] == 'ai-sdlc-config')['data']
        verifier = next(d for d in docs if d['kind'] == 'Deployment' and d['metadata']['name'] == 'ai-sdlc-verifier')
        env = {e['name']: e.get('value') for c in verifier['spec']['template']['spec']['containers'] for e in c.get('env', [])}
        return docs, claims, config, env

    def test_default_class_is_unchanged_and_one_value_reaches_every_claim(self):
        default = self.render(self.values())
        self.assertEqual(default.returncode, 0, default.stderr)
        self.assertEqual(self.render(self.values(storage={'storageClass': ''})).stdout, default.stdout)
        docs, claims, config, env = self.claims(default)
        self.assertEqual(set(claims), {'ai-sdlc-backup', 'dependency-proxy-cache', 'repository-manager-data', 'ai-sdlc-postgres/data'})
        for name, spec in claims.items():
            self.assertEqual(spec['accessModes'], ['ReadWriteOnce'], name)
            self.assertNotIn('storageClassName', spec, name)
        self.assertNotIn('AI_SDLC_WORKSPACE_STORAGE_CLASS', config)
        self.assertEqual((env['AI_SDLC_DEPENDENCY_OVERLAY_STORAGE_CLASS'], env['AI_SDLC_DEPENDENCY_CACHE_AUTO_STORAGE_CLASS']), ('', ''))

        named = self.render(self.values(storage={'storageClass': 'gp3-csi'}))
        self.assertEqual(named.returncode, 0, named.stderr)
        docs, claims, config, env = self.claims(named)
        for name, spec in claims.items():
            self.assertEqual((spec['storageClassName'], spec['accessModes']), ('gp3-csi', ['ReadWriteOnce']), name)
        self.assertEqual(config['AI_SDLC_WORKSPACE_STORAGE_CLASS'], 'gp3-csi')
        self.assertEqual((env['AI_SDLC_DEPENDENCY_OVERLAY_STORAGE_CLASS'], env['AI_SDLC_DEPENDENCY_CACHE_AUTO_STORAGE_CLASS']),
                         ('gp3-csi', 'gp3-csi'))
        policies = json.dumps([d for d in docs if d['kind'] == 'ValidatingAdmissionPolicy'])
        self.assertEqual(policies.count("object.spec.storageClassName == 'gp3-csi'"), 4, 'cache and overlay claim rules')
        # The class is part of the claims and the configuration only: the
        # workload pod templates (checksums included) stay the same.
        pods = lambda r: {d['metadata']['name']: d['spec']['template'] for d in yaml.safe_load_all(r.stdout)
                          if d and d['kind'] in ('Deployment', 'StatefulSet') and d['metadata']['name'] in
                          ('dependency-proxy', 'repository-manager')}
        self.assertEqual(len(pods(default)), 2)
        self.assertEqual(pods(named), pods(default))

    def test_own_class_and_access_mode_win(self):
        rendered = self.render(self.values(
            storage={'storageClass': 'gp3-csi'},
            dependencyOverlay={'storageClass': 'cephfs', 'accessMode': 'ReadWriteMany'},
            backup={'storage': {'existingClaim': '', 'size': '5Gi', 'storageClass': 'backup-retain', 'accessMode': 'ReadWriteOncePod'}},
            postgres={'local': {'enabled': True, 'image': 'docker.io/library/postgres:17-alpine@sha256:' + '0' * 64,
                                'storageSize': '2Gi', 'storageClass': '', 'accessMode': 'ReadWriteOncePod'}}))
        self.assertEqual(rendered.returncode, 0, rendered.stderr)
        docs, claims, config, env = self.claims(rendered)
        self.assertEqual((claims['ai-sdlc-backup']['storageClassName'], claims['ai-sdlc-backup']['accessModes']),
                         ('backup-retain', ['ReadWriteOncePod']))
        self.assertEqual((claims['ai-sdlc-postgres/data']['storageClassName'], claims['ai-sdlc-postgres/data']['accessModes']),
                         ('gp3-csi', ['ReadWriteOncePod']))
        self.assertEqual((env['AI_SDLC_DEPENDENCY_OVERLAY_STORAGE_CLASS'], env['AI_SDLC_DEPENDENCY_OVERLAY_ACCESS_MODE']),
                         ('cephfs', 'ReadWriteMany'))
        self.assertEqual(env['AI_SDLC_DEPENDENCY_CACHE_AUTO_STORAGE_CLASS'], 'gp3-csi')

    def test_cloudnativepg_cluster_class(self):
        tests = ChartTests()
        for args, want in ((['--set', 'postgres.local.enabled=false', '--set', 'postgres.cloudNativePG.enabled=true'], None),
                           (['--set', 'postgres.local.enabled=false', '--set', 'postgres.cloudNativePG.enabled=true',
                             '--set', 'storage.storageClass=gp3-csi'], 'gp3-csi'),
                           (['--set', 'postgres.local.enabled=false', '--set', 'postgres.cloudNativePG.enabled=true',
                             '--set', 'storage.storageClass=gp3-csi', '--set', 'postgres.cloudNativePG.storageClass=io2'], 'io2')):
            rendered = tests.render(*args)
            self.assertEqual(rendered.returncode, 0, rendered.stderr)
            cluster = next(d for d in yaml.safe_load_all(rendered.stdout) if d and d['kind'] == 'Cluster')
            self.assertEqual(cluster['spec']['storage'].get('storageClass'), want)

    def test_invalid_class_and_access_mode_are_refused(self):
        tests = ChartTests()
        for args in (['--set', 'storage.storageClass=Bad_Class'], ['--set', 'backup.storage.accessMode=ReadOnlyMany'],
                     ['--set', 'postgres.local.storageClass=a/b'], ['--set', 'dependencyProxy.accessMode=ReadWriteOncePod2']):
            with self.subTest(args=args):
                self.assertNotEqual(tests.render(*args).returncode, 0)



class UnboundChartTests(unittest.TestCase):
    """runtime.unbound (issue #1757, S4): the disconnect-only end state."""

    @staticmethod
    def frozen(values):
        values = copy.deepcopy(values)
        inner = dict(json.loads(values['authority']['policyJSON']), freeze=True)
        values['authority']['policyJSON'] = json.dumps(inner)
        if values.get('build', {}).get('enabled'):
            outer = dict(json.loads(values['build']['outerPolicyJSON']), freeze=True)
            values['build']['outerPolicyJSON'] = json.dumps(outer)
            installed = json.loads(values['build']['configJSON'])
            installed.update(inner=inner, outer=outer)
            values['build']['configJSON'] = json.dumps(installed)
        return values

    def docs(self, values, unbound):
        values = dict(copy.deepcopy(values), runtime=dict(values['runtime'], unbound=unbound))
        rendered = ChartTests().render_build(values)
        self.assertEqual(rendered.returncode, 0, rendered.stderr)
        return [d for d in yaml.safe_load_all(rendered.stdout) if d]

    @staticmethod
    def replicas(docs):
        return {d['metadata']['name']: d['spec']['replicas'] for d in docs if d['kind'] in ('Deployment', 'StatefulSet')}

    @staticmethod
    def bound_repository(docs):
        console = next(d for d in docs if d['kind'] == 'Deployment' and d['metadata']['name'] == 'ai-sdlc-flow-console')
        env = console['spec']['template']['spec']['containers'][0]['env']
        return next(e['value'] for e in env if e['name'] == 'AI_SDLC_FLOW_CONSOLE_BOUND_REPOSITORY')

    @staticmethod
    def unbound_signal(docs):
        console = next(d for d in docs if d['kind'] == 'Deployment' and d['metadata']['name'] == 'ai-sdlc-flow-console')
        env = console['spec']['template']['spec']['containers'][0]['env']
        return [e['value'] for e in env if e['name'] == 'AI_SDLC_FLOW_CONSOLE_UNBOUND']

    def test_unbound_scales_intake_and_delivery_to_zero_and_keeps_postgres_and_console(self):
        values = self.frozen(dict(ChartTests().build_values(), console={'enabled': True}))
        bound, unbound = self.docs(values, False), self.docs(values, True)
        before, after = self.replicas(bound), self.replicas(unbound)
        kept = {'ai-sdlc-flow-console', 'ai-sdlc-postgres'}
        self.assertTrue(kept <= set(after), sorted(after))
        self.assertIn('ai-sdlc-intake', after)
        self.assertIn('ai-sdlc-build-controller', after)
        self.assertEqual(set(before), set(after))
        self.assertTrue(all(n == 1 for n in before.values()), before)
        self.assertEqual({name: n for name, n in after.items() if name not in kept}, {name: 0 for name in after if name not in kept})
        self.assertEqual({name: after[name] for name in kept}, {name: 1 for name in kept})
        # Only the replica counts and the console's binding differ: the
        # explicit unbound signal, so the page tells unbound from unknown.
        self.assertEqual(self.bound_repository(bound), 'os-santiago/saferus')
        self.assertEqual(self.bound_repository(unbound), '')
        self.assertEqual((self.unbound_signal(bound), self.unbound_signal(unbound)), ([], ['true']))
        def strip(docs):
            docs = copy.deepcopy(docs)
            for d in docs:
                if d['kind'] in ('Deployment', 'StatefulSet'):
                    d['spec'].pop('replicas')
                if d['kind'] == 'Deployment' and d['metadata']['name'] == 'ai-sdlc-flow-console':
                    container = d['spec']['template']['spec']['containers'][0]
                    container['env'] = [e for e in container['env'] if e['name'] != 'AI_SDLC_FLOW_CONSOLE_UNBOUND']
                    for e in container['env']:
                        if e['name'] == 'AI_SDLC_FLOW_CONSOLE_BOUND_REPOSITORY':
                            e['value'] = None
            return docs
        self.assertEqual(strip(bound), strip(unbound))

    def test_unbound_scales_the_delivery_controller_to_zero(self):
        import test_delivery_registry_install as registry
        values = self.frozen(registry.ChartTests().values({'apiServerCIDRs': ['192.0.2.1/32']}))
        controller = 'ai-sdlc-delivery-controller'
        self.assertEqual(self.replicas(self.docs(values, False))[controller], 1)
        self.assertEqual(self.replicas(self.docs(values, True))[controller], 0)
        # Without unbound, an unfrozen policy still renders the controller,
        # as before: only unbound needs the freeze.
        unfrozen = copy.deepcopy(values)
        unfrozen['authority']['policyJSON'] = json.dumps(dict(json.loads(values['authority']['policyJSON']), freeze=False))
        self.assertEqual(self.replicas(self.docs(unfrozen, False))[controller], 1)
        unfrozen['runtime'] = dict(unfrozen['runtime'], unbound=True)
        failed = ChartTests().render_build(unfrozen)
        self.assertNotEqual(failed.returncode, 0)
        self.assertIn('unbound installation requires explicit frozen inner authority', failed.stderr)

    def test_unbound_without_frozen_authority_fails(self):
        values = self.frozen(dict(ChartTests().build_values(), console={'enabled': True}))
        for fault in ('inner-unfrozen', 'inner-missing', 'outer-unfrozen'):
            with self.subTest(fault=fault):
                broken = copy.deepcopy(values)
                if fault == 'outer-unfrozen':
                    broken['build']['outerPolicyJSON'] = json.dumps(dict(json.loads(broken['build']['outerPolicyJSON']), freeze=False))
                    want = 'unbound installation requires explicit frozen outer authority'
                else:
                    inner = json.loads(broken['authority']['policyJSON'])
                    if fault == 'inner-unfrozen':
                        inner['freeze'] = False
                    else:
                        inner.pop('freeze')
                    broken['authority']['policyJSON'] = json.dumps(inner)
                    want = 'unbound installation requires explicit frozen inner authority'
                broken['runtime'] = dict(broken['runtime'], unbound=True)
                result = ChartTests().render_build(broken)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(want, result.stderr)
        # paused keeps its own message.
        paused = copy.deepcopy(values)
        paused['authority']['policyJSON'] = json.dumps(dict(json.loads(paused['authority']['policyJSON']), freeze=False))
        paused['runtime'] = dict(paused['runtime'], paused=True, unbound=True)
        result = ChartTests().render_build(paused)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('paused installation requires explicit frozen inner authority', result.stderr)

    def test_unbound_is_a_schema_boolean(self):
        values = self.frozen(ChartTests().build_values())
        values['runtime'] = dict(values['runtime'], unbound='yes')
        self.assertNotEqual(ChartTests().render_build(values).returncode, 0)


if __name__ == '__main__': unittest.main()
