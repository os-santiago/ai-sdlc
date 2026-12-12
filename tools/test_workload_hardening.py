"""Static workload hardening contracts (#1141 O12).

Every container that the chart, the kind registry chart, the Tekton CI
catalog, the vulnerability intake and the kustomize base render, on kind and
on OpenShift, must:

- declare CPU and memory requests and limits, so quota, scheduling and
  eviction behave the same on every cluster (a namespace LimitRange or
  ResourceQuota on a managed cluster otherwise rejects or rewrites it);
- run with a read-only root filesystem, except the reasoned entries of
  READ_WRITE_ROOT (each entry must still match a rendered container).

Workloads that may run more than one replica must have a PodDisruptionBudget
selecting them. Today every chart workload is single-replica by design
(Recreate strategy, single writer), so none renders a budget: a budget with
minAvailable 1 on one replica would block every node drain.

The pods the controllers compile at runtime (executor, verification, review,
browser) are covered by the Go transport tests. Uses the pinned helm from
AI_SDLC_TEST_HELM.
"""
import copy
import functools
import subprocess
import unittest

import openshift_admission as admission
import test_helm
import test_release_helm
# A module, not its classes: importing a TestCase class would run it here again.
import test_openshift_restricted_render as renders

REGISTRY_CHART = test_helm.ROOT / 'runtime/k8s/deploy/helm/ai-sdlc-registry'
KUSTOMIZE_BASE = test_helm.ROOT / 'runtime/k8s/deploy/kustomize/base'
RESOURCE_KEYS = (('requests', 'cpu'), ('requests', 'memory'), ('limits', 'cpu'), ('limits', 'memory'))

# (pod template reference prefix, container name) -> why its root filesystem
# must stay writable. Keep empty unless a container really needs it.
READ_WRITE_ROOT = {}


@functools.lru_cache(maxsize=None)
def kind_chart():
    """The broad feature combination of the OpenShift scenarios, on kind."""
    values = test_release_helm.ReleaseChartTests().values()
    values.update({'dependencyProxy': {'enabled': True}, 'repositoryManager': {'enabled': True, 'acceptTerms': True},
                   'backup': {'enabled': True}, 'console': {'enabled': True, 'digest': 'sha256:' + 'c' * 64},
                   'metrics': {'enabled': True, 'scrapeFrom': [
                       {'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'monitoring'}}}]},
                   'postgres': {'local': {'enabled': True}, 'cloudNativePG': {'enabled': False}}})
    return renders.render_chart(copy.deepcopy(values))


@functools.lru_cache(maxsize=None)
def registry_chart():
    result = subprocess.run([test_helm.HELM, 'template', 'ai-sdlc-registry', str(REGISTRY_CHART),
                             '--set', 'clusterUID=00000000-0000-0000-0000-000000000000',
                             '--set', 'creationNonce=' + 'a' * 48, '--set', 'credentialRevision=' + 'b' * 64],
                            capture_output=True, text=True)
    if result.returncode != 0:
        raise AssertionError(result.stderr)
    return renders.documents(result.stdout)


@functools.lru_cache(maxsize=None)
def kind_catalog():
    catalog = renders.documents(renders.cli('tools/tekton_ci_install.py', 'render'))
    return catalog, admission.run_pod_security(catalog, renders.catalog_runs('kind'))


def chart_scenarios():
    scenarios = {'chart (kind broad)': kind_chart(), 'registry chart (kind)': registry_chart(),
                 'kustomize base': [d for f in sorted(KUSTOMIZE_BASE.glob('*.yaml')) if f.name != 'kustomization.yaml'
                                    for d in renders.documents(f.read_text())]}
    scenarios.update(renders.chart_scenarios())
    return scenarios


def all_scenarios():
    scenarios = {name: (docs, None) for name, docs in chart_scenarios().items()}
    scenarios['tekton-ci catalog (kind)'] = kind_catalog()
    scenarios.update(renders.tekton_scenarios())
    return scenarios


def containers(docs, security):
    """(pod template reference, container) for every container, including
    init and ephemeral containers. PipelineRun pod templates carry only a
    probe container and are skipped."""
    for ref, kind, _, _, pod in admission.pod_templates(docs, security):
        if kind in ('PipelineRun', 'TaskRun'):
            continue
        for key in ('initContainers', 'containers', 'ephemeralContainers'):
            for container in pod.get(key) or []:
                yield ref, container


def missing_resources(container):
    resources = container.get('resources') or {}
    return ['%s.%s' % pair for pair in RESOURCE_KEYS if pair[1] not in (resources.get(pair[0]) or {})]


def read_write_root(ref, container):
    security = container.get('securityContext') or {}
    if security.get('readOnlyRootFilesystem') is True:
        return None
    for (prefix, name), _ in READ_WRITE_ROOT.items():
        if ref.startswith(prefix) and container['name'] == name:
            return (prefix, name)
    return False


def _matches(selector, labels):
    if not selector:
        return False
    if any(labels.get(k) != v for k, v in (selector.get('matchLabels') or {}).items()):
        return False
    for expression in selector.get('matchExpressions') or []:
        value, operator = labels.get(expression['key']), expression['operator']
        if ((operator == 'In' and value not in expression['values'])
                or (operator == 'NotIn' and value in expression['values'])
                or (operator == 'Exists' and value is None) or (operator == 'DoesNotExist' and value is not None)):
            return False
    return True


def unprotected_replicated(docs):
    """Workloads that render more than one replica without a
    PodDisruptionBudget in their namespace that selects their pods."""
    budgets = [d for d in docs if d.get('kind') == 'PodDisruptionBudget']
    found = []
    for document in docs:
        if document.get('kind') not in ('Deployment', 'StatefulSet') or (document['spec'].get('replicas', 1) or 0) <= 1:
            continue
        namespace = document['metadata'].get('namespace')
        labels = document['spec']['template']['metadata'].get('labels') or {}
        if not any(b['metadata'].get('namespace') == namespace and _matches(b['spec'].get('selector'), labels)
                   for b in budgets):
            found.append(admission._ref(document))
    return found


class WorkloadHardeningTests(unittest.TestCase):
    def test_every_container_declares_cpu_and_memory_requests_and_limits(self):
        counted = 0
        for name, (docs, security) in all_scenarios().items():
            with self.subTest(scenario=name):
                gaps = ['%s %s: %s' % (ref, c['name'], ', '.join(missing))
                        for ref, c in containers(docs, security) for missing in [missing_resources(c)] if missing]
                self.assertEqual(gaps, [])
                counted += sum(1 for _ in containers(docs, security))
        self.assertGreater(counted, 150)   # the scenarios really expand every workload and Task

    def test_every_container_has_a_read_only_root_filesystem_or_a_reasoned_exception(self):
        used = set()
        for name, (docs, security) in all_scenarios().items():
            with self.subTest(scenario=name):
                writable = []
                for ref, container in containers(docs, security):
                    entry = read_write_root(ref, container)
                    if entry is False:
                        writable.append('%s %s' % (ref, container['name']))
                    elif entry:
                        used.add(entry)
                self.assertEqual(writable, [])
        self.assertEqual(set(READ_WRITE_ROOT) - used, set(), 'stale READ_WRITE_ROOT entries')
        for reason in READ_WRITE_ROOT.values():
            self.assertTrue(reason.strip())

    def test_replicated_workloads_have_a_disruption_budget(self):
        for name, docs in chart_scenarios().items():
            with self.subTest(scenario=name):
                self.assertEqual(unprotected_replicated(docs), [])

    def test_the_checks_catch_their_gaps(self):
        pod = renders.compliant_pod()
        ref, container = next(containers([renders.deployment(pod)], None))
        self.assertEqual(missing_resources(container), ['requests.cpu', 'requests.memory', 'limits.cpu', 'limits.memory'])
        container['resources'] = {'requests': {'cpu': '1', 'memory': '1Mi'}, 'limits': {'memory': '1Mi'}}
        self.assertEqual(missing_resources(container), ['limits.cpu'])
        self.assertIsNone(read_write_root(ref, container))
        container['securityContext'].pop('readOnlyRootFilesystem')
        self.assertIs(read_write_root(ref, container), False)

        replicated = renders.deployment(pod)
        replicated['spec']['replicas'] = 2
        replicated['spec']['template']['metadata']['labels'] = {'app': 'x'}
        self.assertEqual(unprotected_replicated([replicated]), ['Deployment/ai-sdlc-runtime/app'])
        budget = {'kind': 'PodDisruptionBudget', 'metadata': {'name': 'x', 'namespace': 'ai-sdlc-runtime'},
                  'spec': {'maxUnavailable': 1, 'selector': {'matchLabels': {'app': 'x'}}}}
        self.assertEqual(unprotected_replicated([replicated, budget]), [])
        budget['metadata']['namespace'] = 'elsewhere'
        self.assertEqual(len(unprotected_replicated([replicated, budget])), 1)

    def test_every_chart_workload_template_is_rendered(self):
        rendered = {ref.split('/')[-1] for docs in chart_scenarios().values() for ref, *_ in admission.pod_templates(docs)}
        for name in ('ai-sdlc-backup', 'dependency-proxy', 'repository-manager', 'ai-sdlc-postgres', 'ai-sdlc-migrate-1',
                     'ai-sdlc-flow-console', 'ai-sdlc-deployer', 'ai-sdlc-provenance-verifier', 'ai-sdlc-build-controller',
                     'ai-sdlc-delivery-controller', 'ai-sdlc-verifier', 'ai-sdlc-worker', 'registry'):
            self.assertIn(name, rendered)


if __name__ == '__main__':
    unittest.main()
