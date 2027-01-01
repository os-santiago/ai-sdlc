"""OpenShift restricted-v2 admission, emulated on the OpenShift renderings (#1141 O11).

Renders the chart with openshift.enabled in several feature combinations, the
Tekton CI catalog and the vulnerability intake for --platform openshift, and
the OpenShift PipelineRun templates, and checks every pod template with
tools/openshift_admission.py. ServerDryRunTests replays the same pods against
a kind API server (Pod Security restricted + a restricted-v2 policy) when
AI_SDLC_OPENSHIFT_EMULATION_KUBECONFIG is set; the installer workflow's
helm-kind job sets it. Uses the pinned helm from AI_SDLC_TEST_HELM.
"""
import copy
import functools
import json
import os
from pathlib import Path
import subprocess
import sys
import unittest

import yaml

import delivery_registry
import openshift_admission as admission
import tekton_ci_install
import tekton_ci_run
# Modules, not classes: importing a TestCase class would make unittest run it here again.
import test_delivery_registry_install as delivery_tests
import test_helm
import test_release_helm
import vulnerability_intake

TOOLS = Path(__file__).resolve().parent
REVISION = 'a' * 40
REPOSITORY = 'os-santiago/saferus'


def documents(text):
    return [d for d in yaml.safe_load_all(text) if d]


def render_chart(values, *args):
    result = test_helm.ChartTests().render_build(values, *args)
    if result.returncode != 0:
        raise AssertionError(result.stderr)
    return documents(result.stdout)


@functools.lru_cache(maxsize=None)
def chart_scenarios():
    """name -> rendered documents, each with openshift.enabled=true."""
    broad = test_release_helm.ReleaseChartTests().values()   # verification, review, publication, merge, build, provenance, release
    broad.update({'openshift': {'enabled': True},
                  'dependencyProxy': {'enabled': True}, 'repositoryManager': {'enabled': True, 'acceptTerms': True},
                  'backup': {'enabled': True}, 'console': {'enabled': True, 'digest': 'sha256:' + 'c' * 64},
                  'metrics': {'enabled': True, 'scrapeFrom': [
                      {'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'monitoring'}}}]},
                  'postgres': {'local': {'enabled': True}, 'cloudNativePG': {'enabled': False}}})
    scenarios = {'chart (broad)': render_chart(broad)}
    # The flow console Route adds the oauth-proxy sidecar to the console pod.
    routed = copy.deepcopy(broad)
    routed['console']['route'] = {
        'enabled': True, 'group': 'ai-sdlc-console', 'cookieSecret': 'ai-sdlc-flow-console-proxy',
        'proxyImage': 'registry.redhat.io/openshift4/ose-oauth-proxy@sha256:' + 'd' * 64,
        'apiServerCIDRs': ['10.0.0.10/32'], 'oauthCIDRs': ['203.0.113.10/32']}
    scenarios['chart (console route)'] = render_chart(routed, '--api-versions', 'route.openshift.io/v1')
    deliveries = delivery_tests.ChartTests()
    for mode, selection in (('zot', delivery_registry.select()), ('internal', delivery_tests.internal()),
                            ('external', delivery_tests.external())):
        values = deliveries.values(delivery_registry.chart_values(selection), prefix=selection['registry'], openshift=True)
        scenarios['chart (delivery %s)' % mode] = render_chart(values)
    return scenarios


def catalog_runs(platform='openshift'):
    """One run of every catalog pipeline, from the run client."""
    return [tekton_ci_run.for_platform(tekton_ci_run.pipeline_run(
        pipeline, REPOSITORY, REVISION, [], [], 'probe',
        runtime_class='kata' if pipeline in tekton_ci_run.SANDBOXED_TASKS else None), platform)
        for pipeline in tekton_ci_install.PIPELINES]


def intake_run():
    return vulnerability_intake.pipeline_run({'namespace': 'ai-sdlc-vuln-intake', 'repository': REPOSITORY,
                                              'platform': 'openshift'})


def cli(*args):
    return subprocess.run([sys.executable, *args], capture_output=True, text=True, check=True, cwd=TOOLS.parent).stdout


@functools.lru_cache(maxsize=None)
def tekton_scenarios():
    """name -> (documents, pod security of their runs)."""
    catalog = documents(cli('tools/tekton_ci_install.py', 'render', '--platform', 'openshift', '--runtime-class', 'kata'))
    intake = documents(cli('tools/vulnerability_intake_install.py', 'render', '--platform', 'openshift',
                           '--repository', REPOSITORY, '--intake-login', 'intake-bot',
                           '--api-endpoint', '10.96.0.1:443', '--api-endpoint', '172.18.0.2:6443'))
    runs = catalog_runs()
    # Each pipeline task's Task is judged with that pipeline's run pod template.
    scenarios = {'tekton-ci catalog': (catalog, admission.run_pod_security(catalog, runs)),
                 'vulnerability intake': (intake, admission.run_pod_security(intake, [intake_run()])),
                 'openshift PipelineRun templates': (runs + [intake_run()], None)}
    for mode, selection in (('internal', delivery_tests.internal()), ('external', delivery_tests.external())):
        items, _ = tekton_ci_install.delivery_catalog(copy.deepcopy(catalog), selection, True)
        scenarios['tekton-ci catalog (delivery %s)' % mode] = (items, admission.run_pod_security(items, runs))
    return scenarios


def all_scenarios():
    scenarios = {name: (docs, None) for name, docs in chart_scenarios().items()}
    scenarios.update(tekton_scenarios())
    return scenarios


def compliant_pod():
    return {'securityContext': {'runAsNonRoot': True, 'seccompProfile': {'type': 'RuntimeDefault'}},
            'containers': [{'name': 'app', 'image': 'example.invalid/app@sha256:' + 'a' * 64, 'securityContext': {
                'allowPrivilegeEscalation': False, 'capabilities': {'drop': ['ALL']}, 'readOnlyRootFilesystem': True}}],
            'volumes': [{'name': 'tmp', 'emptyDir': {}}]}


def deployment(pod, name='app', namespace='ai-sdlc-runtime'):
    return {'apiVersion': 'apps/v1', 'kind': 'Deployment', 'metadata': {'name': name, 'namespace': namespace},
            'spec': {'template': {'metadata': {}, 'spec': pod}}}


class RestrictedRenderTests(unittest.TestCase):
    def test_openshift_chart_namespaces_are_left_to_down(self):
        """#1262: Helm deleting a namespace mid-uninstall removes the
        installer's RoleBinding inside, and Helm's own deletion of the rest
        is then forbidden; on OpenShift down deletes them after the release."""
        import openshift_installer_identity as identity
        docs = chart_scenarios()['chart (broad)']
        namespaces = {d['metadata']['name']: d['metadata'] for d in docs if d['kind'] == 'Namespace'}
        self.assertEqual(set(identity.HELM_NAMESPACES) - set(namespaces), set())
        for name in identity.HELM_NAMESPACES:
            self.assertEqual((namespaces[name].get('annotations') or {}).get('helm.sh/resource-policy'), 'keep', name)
        kind = test_release_helm.ReleaseChartTests().values()
        kind.update({'dependencyProxy': {'enabled': True}})
        for doc in render_chart(kind):
            if doc['kind'] == 'Namespace' and doc['metadata']['name'] in ('ai-sdlc-executors', 'ai-sdlc-verifiers',
                                                                          'ai-sdlc-dependencies'):
                self.assertNotIn('annotations', doc['metadata'], doc['metadata']['name'])

    def test_the_console_route_scenario_covers_the_oauth_proxy_sidecar(self):
        docs = chart_scenarios()['chart (console route)']
        console = next(d for d in docs if d['kind'] == 'Deployment' and d['metadata']['name'] == 'ai-sdlc-flow-console')
        names = [c['name'] for c in console['spec']['template']['spec']['containers']]
        self.assertEqual(len(names), 2, names)
        self.assertTrue(any(d['kind'] == 'Route' for d in docs))
        self.assertEqual(admission.violations(docs), [])

    def test_openshift_renderings_are_restricted_v2_compatible(self):
        used = set()
        counted = {}
        for name, (docs, security) in all_scenarios().items():
            with self.subTest(scenario=name):
                counted[name] = len(admission.pod_templates(docs, security))
                self.assertGreater(counted[name], 0, name)
                problems = admission.violations(docs, security, used=used)
                self.assertEqual(problems, [], '\n' + '\n'.join(problems))
        # The broad chart scenario renders every workload this check knows.
        self.assertGreaterEqual(counted['chart (broad)'], 15)
        self.assertGreaterEqual(counted['tekton-ci catalog'], 9)
        self.assertEqual(used, set(admission.NONROOT_V2), 'NONROOT_V2 entries no rendering uses')

    def test_nonroot_v2_entries_are_explicit_non_root_and_reasoned(self):
        for key, (allowed, reason) in admission.NONROOT_V2.items():
            self.assertTrue(set(allowed) <= set(admission.FIXED_IDENTITY), key)
            self.assertTrue(all(isinstance(v, int) and v > 0 for v in allowed.values()), key)
            self.assertGreater(len(reason), 40, key)
            self.assertIn('nonroot-v2', reason, key)
        self.assertEqual(admission.ALLOWED_CAPABILITY_ADDS, {})

    def test_the_chart_binds_nonroot_v2_only_in_the_release_and_workload_namespaces(self):
        for name, docs in chart_scenarios().items():
            bound = {d['metadata']['namespace'] for d in docs if d['kind'] == 'RoleBinding'
                     and d.get('roleRef', {}).get('name') == admission.NONROOT_V2_ROLE}
            self.assertIn('ai-sdlc-runtime', bound, name)
            self.assertTrue(bound <= {'ai-sdlc-runtime', 'ai-sdlc-executors', 'ai-sdlc-verifiers', 'ai-sdlc-reviewers',
                                      'ai-sdlc-browser'}, name)

    def test_kind_renderings_fail_the_check(self):
        # The check is not vacuous: the kind catalog and chart keep fixed identities.
        catalog = documents(cli('tools/tekton_ci_install.py', 'render', '--platform', 'kind'))
        problems = admission.violations(catalog, admission.run_pod_security(catalog, catalog_runs('kind')))
        self.assertTrue(any('fixed runAsUser 65532' in p for p in problems), problems[:5])
        self.assertTrue(any('DNS egress targets kube-dns' in p for p in problems), problems[:5])
        values = test_release_helm.ReleaseChartTests().values()
        values['dependencyProxy'] = {'enabled': True}
        problems = admission.violations(render_chart(values))
        self.assertTrue(any('dependency-proxy' in p and 'fixed runAsUser 101' in p for p in problems), problems[:5])
        self.assertTrue(any('not bound to system:openshift:scc:nonroot-v2' in p for p in problems), problems[:5])

    def test_each_restricted_v2_rule_is_detected(self):
        self.assertEqual(admission.violations([deployment(compliant_pod())], allowlist={}), [])

        def mutate(change):
            pod = compliant_pod()
            change(pod, pod['containers'][0].setdefault('securityContext', {}))
            return admission.violations([deployment(pod)], allowlist={})

        cases = {
            'hostNetwork': lambda p, c: p.update(hostNetwork=True),
            'hostPID': lambda p, c: p.update(hostPID=True),
            'hostIPC': lambda p, c: p.update(hostIPC=True),
            'uses hostPath': lambda p, c: p['volumes'].append({'name': 'host', 'hostPath': {'path': '/'}}),
            'privileged': lambda p, c: c.update(privileged=True),
            'allowPrivilegeEscalation is not false': lambda p, c: c.pop('allowPrivilegeEscalation'),
            'capabilities do not drop ALL': lambda p, c: c.update(capabilities={'drop': ['NET_RAW']}),
            'adds capability NET_BIND_SERVICE': lambda p, c: c['capabilities'].update(add=['NET_BIND_SERVICE']),
            'runAsNonRoot is not true': lambda p, c: p['securityContext'].pop('runAsNonRoot'),
            'seccomp profile is not RuntimeDefault': lambda p, c: c.update(seccompProfile={'type': 'Unconfined'}),
            'fixed runAsUser 1000': lambda p, c: c.update(runAsUser=1000),
            'fixed fsGroup 1000': lambda p, c: p['securityContext'].update(fsGroup=1000),
            'runAsUser 0 is root': lambda p, c: p['securityContext'].update(runAsUser=0),
            'hostPort 80': lambda p, c: p['containers'][0].update(ports=[{'containerPort': 80, 'hostPort': 80}]),
            'seLinuxOptions sets type': lambda p, c: c.update(seLinuxOptions={'type': 'spc_t'}),
            'seLinuxOptions sets level': lambda p, c: p['securityContext'].update(seLinuxOptions={'level': 's0:c1,c2'}),
            'appArmorProfile is Unconfined': lambda p, c: c.update(appArmorProfile={'type': 'Unconfined'}),
            'appArmorProfile is Localhost': lambda p, c: p['securityContext'].update(
                appArmorProfile={'type': 'Localhost', 'localhostProfile': 'x'}),
            'no SCC strategy admits it': lambda p, c: c.update(runAsGroup=1000),
            'procMount Unmasked': lambda p, c: c.update(procMount='Unmasked'),
            'sysctls': lambda p, c: p['securityContext'].update(sysctls=[{'name': 'net.core.somaxconn', 'value': '1'}]),
        }
        for expected, change in cases.items():
            with self.subTest(rule=expected):
                problems = mutate(change)
                self.assertTrue(any(expected in p for p in problems), problems)
        # RuntimeDefault AppArmor and a null windowsOptions are fine.
        self.assertEqual(mutate(lambda p, c: c.update(appArmorProfile={'type': 'RuntimeDefault'}, windowsOptions=None)), [])

    def test_the_allowlist_admits_only_its_exact_values_and_bound_accounts(self):
        pod = compliant_pod()
        pod['securityContext'].update(runAsUser=1000, fsGroup=1000)
        pod['serviceAccountName'] = 'app'
        allow = {('ai-sdlc-runtime', 'Deployment', 'app'): ({'runAsUser': 1000, 'fsGroup': 1000}, 'reason')}
        binding = {'kind': 'RoleBinding', 'metadata': {'name': 'scc', 'namespace': 'ai-sdlc-runtime'},
                   'roleRef': {'kind': 'ClusterRole', 'name': admission.NONROOT_V2_ROLE},
                   'subjects': [{'kind': 'Group', 'name': 'system:serviceaccounts:ai-sdlc-runtime'}]}
        self.assertEqual(admission.violations([deployment(pod), binding], allowlist=allow), [])
        unbound = admission.violations([deployment(pod)], allowlist=allow)
        self.assertTrue(any('is not bound' in p for p in unbound), unbound)
        other = copy.deepcopy(pod)
        other['securityContext']['runAsUser'] = 1001
        self.assertTrue(any('fixed runAsUser 1001' in p
                            for p in admission.violations([deployment(other), binding], allowlist=allow)))
        group = copy.deepcopy(pod)
        group['securityContext']['runAsGroup'] = 1000
        self.assertTrue(any('fixed runAsGroup 1000' in p
                            for p in admission.violations([deployment(group), binding], allowlist=allow)))
        # A namespaced Role of the same name grants no SCC.
        role = copy.deepcopy(binding)
        role['roleRef']['kind'] = 'Role'
        self.assertTrue(any('is not bound' in p for p in admission.violations([deployment(pod), role], allowlist=allow)))

    def test_dns_egress_must_target_openshift_dns_on_5353(self):
        def policy(to, port):
            return {'kind': 'NetworkPolicy', 'metadata': {'name': 'p', 'namespace': 'n'}, 'spec': {'egress': [
                {'to': to, 'ports': [{'protocol': 'UDP', 'port': port}]}]}}
        openshift = [{'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'openshift-dns'}},
                      'podSelector': {'matchLabels': {'dns.operator.openshift.io/daemonset-dns': 'default'}}}]
        kube = [{'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'kube-system'}},
                 'podSelector': {'matchLabels': {'k8s-app': 'kube-dns'}}}]
        self.assertEqual(admission.violations([policy(openshift, 5353)]), [])
        self.assertTrue(admission.violations([policy(kube, 53)]))
        self.assertTrue(admission.violations([policy(openshift, 53)]))
        self.assertTrue(admission.violations([policy([{'ipBlock': {'cidr': '0.0.0.0/0'}}], 5353)]))

    def test_unknown_pod_template_locations_and_inline_task_specs_are_refused(self):
        odd = {'kind': 'Rollout', 'metadata': {'name': 'r', 'namespace': 'n'},
               'spec': {'template': {'spec': compliant_pod()}}}
        with self.assertRaisesRegex(ValueError, 'Unrecognised pod template'):
            admission.violations([odd])
        meta = {'name': 'p', 'namespace': 'n'}
        opaque = {
            'taskSpec is not checked': [
                {'kind': 'Pipeline', 'metadata': meta, 'spec': {'tasks': [{'name': 't', 'taskSpec': {'steps': []}}]}},
                {'kind': 'TaskRun', 'metadata': meta, 'spec': {'taskSpec': {'steps': []}}}],
            'pipelineSpec is not checked': [
                {'kind': 'PipelineRun', 'metadata': meta, 'spec': {'pipelineSpec': {}}},
                {'kind': 'PipelineRun', 'metadata': meta, 'spec': {'pipelineSpec': {'tasks': [
                    {'name': 't', 'taskSpec': {'steps': []}}]}}}],
            'resolver is not checked': [{'kind': 'Pipeline', 'metadata': meta, 'spec': {'tasks': [
                {'name': 't', 'taskRef': {'resolver': 'git'}}]}}],
            'bundle is not checked': [{'kind': 'Pipeline', 'metadata': meta, 'spec': {'tasks': [
                {'name': 't', 'taskRef': {'bundle': 'registry.invalid/b', 'name': 'x'}}]}}],
            'StepAction references': [{'kind': 'Task', 'metadata': meta, 'spec': {'steps': [
                {'name': 's', 'ref': {'name': 'action'}}]}}],
            'Unrecognised pod template': [
                {'kind': 'StepAction', 'metadata': meta, 'spec': {'image': 'x', 'script': 'true'}},
                {'kind': 'CustomRun', 'metadata': meta, 'spec': {'steps': [{'name': 's', 'image': 'x'}]}}],
        }
        security = {'runAsNonRoot': True, 'seccompProfile': {'type': 'RuntimeDefault'}}
        for message, cases in opaque.items():
            for case in cases:
                with self.subTest(kind=case['kind'], message=message):
                    with self.assertRaisesRegex(ValueError, message):
                        admission.violations([case], security)

    def test_run_pod_templates_are_judged_at_pod_level_and_tasks_per_pipeline(self):
        def run(pipeline, security, specific=None):
            spec = {'pipelineRef': {'name': pipeline}, 'taskRunTemplate': {'podTemplate': {'securityContext': security}}}
            if specific:
                spec['taskRunSpecs'] = [{'pipelineTaskName': 'build', 'podTemplate': {'securityContext': specific}}]
            return {'kind': 'PipelineRun', 'metadata': {'generateName': pipeline + '-', 'namespace': 'ai-sdlc-ci'},
                    'spec': spec}
        good = {'runAsNonRoot': True, 'seccompProfile': {'type': 'RuntimeDefault'}}
        self.assertEqual(admission.violations([run('p', good)]), [])
        problems = admission.violations([run('p', {'seccompProfile': {'type': 'RuntimeDefault'}})])
        self.assertTrue(any('runAsNonRoot is not true' in p for p in problems), problems)
        problems = admission.violations([run('p', {'runAsNonRoot': True})])
        self.assertTrue(any('seccomp' in p for p in problems), problems)
        task = {'kind': 'Task', 'metadata': {'name': 't', 'namespace': 'ai-sdlc-ci'}, 'spec': {'steps': [
            {'name': 'a', 'image': 'x', 'securityContext': {'allowPrivilegeEscalation': False,
                                                           'capabilities': {'drop': ['ALL']}}}]}}
        pipelines = [{'kind': 'Pipeline', 'metadata': {'name': name, 'namespace': 'ai-sdlc-ci'},
                      'spec': {'tasks': [{'name': 'build', 'taskRef': {'name': 't'}}]}} for name in ('p', 'q')]
        # Only q's run lacks runAsNonRoot, for its build task: the Task is judged per pipeline.
        per_task = admission.run_pod_security(pipelines, [run('p', good), run('q', good, {'runAsUser': 65532})])
        problems = admission.violations([task] + pipelines, per_task)
        self.assertTrue(problems)
        self.assertTrue(all('@q/build' in p for p in problems), problems)
        self.assertTrue(any('fixed runAsUser 65532' in p for p in problems), problems)
        with self.assertRaisesRegex(ValueError, 'No pipeline'):
            admission.violations([task], admission.PerTask())
        with self.assertRaisesRegex(ValueError, 'unknown pipeline'):
            admission.run_pod_security([], [run('p', good)])

    def test_tekton_steps_inherit_the_step_template_and_the_run_pod_security(self):
        task = {'kind': 'Task', 'metadata': {'name': 't', 'namespace': 'ai-sdlc-ci'}, 'spec': {
            'stepTemplate': {'securityContext': {'allowPrivilegeEscalation': False, 'capabilities': {'drop': ['ALL']}}},
            'steps': [{'name': 'a', 'image': '$(params.step-image)', 'script': 'true'},
                      {'name': 'b', 'image': 'x', 'securityContext': {'runAsUser': 65532}}],
            'sidecars': [{'name': 's', 'image': 'y'}]}}
        problems = admission.violations([task], {'runAsNonRoot': True, 'seccompProfile': {'type': 'RuntimeDefault'}})
        self.assertFalse([p for p in problems if 'step-a' in p], problems)
        self.assertTrue([p for p in problems if 'step-b' in p and 'fixed runAsUser 65532' in p], problems)
        self.assertTrue([p for p in problems if 'sidecar-s' in p and 'allowPrivilegeEscalation' in p], problems)
        with self.assertRaisesRegex(ValueError, 'pod security'):
            admission.violations([task])


class FakeKubectl:
    """Answers like an API server with both layers active after one retry."""
    def __init__(self, deny=()):
        self.calls, self.deny, self.controls = [], set(deny), 0

    def __call__(self, args, input=None, **kwargs):
        self.calls.append(args)
        document = json.loads(input) if input else {}
        name = document.get('metadata', {}).get('name', '')
        stderr, code = '', 0
        if '--dry-run=server' in args:
            if name.startswith('control-'):
                self.controls += 1
                if self.controls > 2:
                    code = 1
                    stderr = ('restricted-v2 emulation' if name == 'control-fixed-uid' else 'violates PodSecurity')
            elif name in self.deny:
                code, stderr = 1, 'Error from server (Forbidden): violates PodSecurity "restricted:latest"'
        return subprocess.CompletedProcess(args, code, '', stderr)


class EmulationDriverTests(unittest.TestCase):
    def pods(self, namespace):
        return [('Deployment/x/ok', admission.dry_run_pod(namespace, 'emulated-000', compliant_pod(), False)),
                ('Deployment/x/bad', admission.dry_run_pod(namespace, 'emulated-001', compliant_pod(), False))]

    def test_controls_gate_the_run_and_everything_created_is_deleted(self):
        fake = FakeKubectl(deny={'emulated-001'})
        denials = admission.emulate(['kubectl'], {'chart': self.pods}, run=fake, sleep=lambda s: None,
                                    log=lambda m: None, run_id='abcd1234')
        self.assertEqual(len(denials), 1)
        self.assertIn('Deployment/x/bad', denials[0])
        name = 'ai-sdlc-openshift-emulation-abcd1234'
        deletes = [c[2:4] for c in fake.calls if c[1] == 'delete']
        self.assertEqual(deletes, [['validatingadmissionpolicybinding', name], ['validatingadmissionpolicy', name],
                                   ['namespace', name]])
        creates = [c for c in fake.calls if c[1] == 'create' and '--dry-run=server' not in c]
        self.assertEqual(len(creates), 3)

    def test_an_inactive_emulation_fails_and_still_cleans_up(self):
        fake = FakeKubectl()
        fake.controls = -10**6   # never denies
        with self.assertRaisesRegex(RuntimeError, 'emulation not active'):
            admission.emulate(['kubectl'], {'chart': self.pods}, run=fake, sleep=lambda s: None, log=lambda m: None,
                              run_id='abcd1234', ready_seconds=4)
        self.assertEqual(sum(1 for c in fake.calls if c[1] == 'delete'), 3)

    def test_policy_and_namespace_shape(self):
        namespace, policy, binding = admission.emulation_objects('abcd1234')
        labels = namespace['metadata']['labels']
        self.assertEqual(labels['pod-security.kubernetes.io/enforce'], 'restricted')
        self.assertEqual(policy['spec']['matchConstraints']['namespaceSelector'],
                         {'matchLabels': {admission.EMULATION_LABEL: 'abcd1234'}})
        self.assertEqual(binding['spec']['validationActions'], ['Deny'])
        self.assertEqual(binding['spec']['policyName'], policy['metadata']['name'])

    def test_dry_run_pods_drop_cluster_references_and_label_only_allowlisted_pods(self):
        docs = chart_scenarios()['chart (broad)']
        pods = dict(admission.dry_run_pods(docs, None, 'emulation'))
        verifier = pods['Deployment/ai-sdlc-runtime/ai-sdlc-verifier']
        self.assertEqual(verifier['metadata']['labels'][admission.SCC_LABEL], 'nonroot-v2')
        for key in admission.POD_SPEC_DROPPED:
            self.assertNotIn(key, verifier['spec'])
        console = pods['Deployment/ai-sdlc-runtime/ai-sdlc-flow-console']
        self.assertNotIn(admission.SCC_LABEL, console['metadata']['labels'])
        postgres = pods['StatefulSet/ai-sdlc-runtime/ai-sdlc-postgres']
        self.assertIn('persistentVolumeClaim', json.dumps(postgres['spec']['volumes']))


@unittest.skipUnless(os.environ.get('AI_SDLC_OPENSHIFT_EMULATION_KUBECONFIG') or
                     os.environ.get('AI_SDLC_OPENSHIFT_EMULATION_REQUIRED'),
                     'set AI_SDLC_OPENSHIFT_EMULATION_KUBECONFIG (and _CONTEXT) to run against a disposable cluster')
class ServerDryRunTests(unittest.TestCase):
    def test_every_openshift_pod_is_admitted_by_pod_security_restricted_and_the_restricted_v2_policy(self):
        kubeconfig = os.environ.get('AI_SDLC_OPENSHIFT_EMULATION_KUBECONFIG')
        self.assertTrue(kubeconfig, 'AI_SDLC_OPENSHIFT_EMULATION_REQUIRED is set but no kubeconfig was given')
        kubectl = [os.environ.get('AI_SDLC_TEST_KUBECTL', 'kubectl'), '--kubeconfig', kubeconfig,
                   '--request-timeout=20s']
        if os.environ.get('AI_SDLC_OPENSHIFT_EMULATION_CONTEXT'):
            kubectl += ['--context', os.environ['AI_SDLC_OPENSHIFT_EMULATION_CONTEXT']]
        sources = {name: functools.partial(admission.dry_run_pods, docs, security)
                   for name, (docs, security) in all_scenarios().items()}
        denials = admission.emulate(kubectl, sources, log=lambda m: print(m, file=sys.stderr))
        self.assertEqual(denials, [], '\n' + '\n'.join(denials))


if __name__ == '__main__':
    unittest.main()
