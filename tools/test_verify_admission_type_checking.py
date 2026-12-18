import json
import pathlib
import re
import tempfile
import unittest

import verify_admission_type_checking as gate


class NodeImageTest(unittest.TestCase):
    def test_targets_read_their_committed_sources(self):
        images = {target: gate.node_image(target) for target in ('floor', 'local', 'current')}
        floor = json.loads(gate.FLOOR.read_text())
        self.assertEqual(images['floor'], floor['kindNodeImage'])
        # The floor node is the Kubernetes minor of the floor's k8s.io/api.
        self.assertTrue(images['floor'].startswith('kindest/node:v1.%s.' % floor['version'].split('.')[1]))
        self.assertIn(images['local'], gate.LOCAL_KIND.read_text())
        self.assertEqual(images['current'], json.loads(gate.KONFLUX_LOCK.read_text())['nodeImage'])
        for image in images.values():
            self.assertRegex(image, gate.NODE_IMAGE)

    def test_refuses_an_unpinned_image(self):
        with tempfile.TemporaryDirectory() as root:
            local = pathlib.Path(root, 'runtime/k8s/deploy/local')
            local.mkdir(parents=True)
            (local / 'kind.yaml').write_text('nodes:\n  - role: control-plane\n    image: kindest/node:v1.35.8\n')
            with self.assertRaises(ValueError):
                gate.node_image('local', pathlib.Path(root))
            (local / 'kind.yaml').write_text('nodes:\n  - role: control-plane\n')
            with self.assertRaises(ValueError):
                gate.node_image('local', pathlib.Path(root))


class PolicyTest(unittest.TestCase):
    def test_delivery_policy_mirrors_the_chart_template(self):
        text = gate.delivery_policy_yaml('name-x', 'n', gate.DELIVERY_VALIDATIONS.read_text())
        self.assertNotIn('__REGISTRY_PREFIX__', text)
        self.assertNotIn('__DEPLOYMENT_MODULES__', text)
        # Every generated validation is installed, indented under validations.
        validations = gate.DELIVERY_VALIDATIONS.read_text()
        self.assertEqual(text.count('\n    - expression:'), validations.count('\n- expression:'))
        self.assertIn('dyn(object.spec.template.spec).schedulingGroup', text)
        # The chart matches the same UPDATE of apps Deployments, with a
        # wildcard version the type checker skips; the gate names apps/v1.
        template = (gate.K8S / 'deploy/helm/ai-sdlc-k8s-runtime/templates/delivery.yaml').read_text()
        section = template[template.index('name: ai-sdlc-delivery-controller-deployments'):]
        section = section[:section.index('validations:')]
        for line in ('- apiGroups: [apps]', 'apiVersions: ["*"]', 'operations: [UPDATE]', 'resources: [deployments]'):
            self.assertIn(line, section)
        self.assertIn('apiVersions: [v1]', text)
        self.assertNotIn('"*"', text)

    def test_delivery_policy_refuses_an_unfilled_placeholder(self):
        with self.assertRaises(ValueError):
            gate.delivery_policy_yaml('x', 'n', '- expression: __OTHER__ == 1\n')

    def test_build_policies_and_input(self):
        listing = {'kind': 'List', 'items': [{'kind': 'ValidatingAdmissionPolicy'}, {'kind': 'ValidatingAdmissionPolicyBinding'},
                                             {'kind': 'MutatingAdmissionPolicy'}]}
        self.assertEqual(gate.build_policies(listing), [{'kind': 'ValidatingAdmissionPolicy'}])
        with self.assertRaises(ValueError):
            gate.build_policies({'kind': 'List', 'items': []})
        value = gate.build_admission_input()
        self.assertEqual(value['admission']['version'], 'ai-sdlc.build-admission-input/v1')
        self.assertEqual(len(value['slots']), 1)

    def test_canaries_read_an_unknown_pod_spec_field(self):
        for match in gate.CANARIES:
            policy = gate.canary_policy('c', 'n', match)
            rule = policy['spec']['matchConstraints']['resourceRules'][0]
            self.assertNotIn('*', json.dumps(rule))
            self.assertIn(gate.CANARY_FIELD, policy['spec']['validations'][0]['expression'])


class TypeCheckabilityTest(unittest.TestCase):
    @staticmethod
    def policy(**rule):
        base = {'apiGroups': [''], 'apiVersions': ['v1'], 'operations': ['CREATE'], 'resources': ['pods', 'pods/ephemeralcontainers']}
        base.update(rule)
        return {'metadata': {'name': 'p'}, 'spec': {'matchConstraints': {'resourceRules': [base]}}}

    def test_concrete_rules_are_type_checkable(self):
        self.assertEqual(gate.type_checkability_problems(self.policy()), [])
        self.assertEqual(gate.type_checkability_problems(self.policy(apiGroups=['apps'], resources=['deployments'])), [])

    def test_refuses_what_the_server_skips(self):
        # The mutation of #1428's audit: the build policy on apiVersions ["*"].
        for rule in ({'apiVersions': ['*']}, {'apiGroups': ['*']}, {'apiVersions': []},
                     {'resources': ['*']}, {'resources': ['pods/ephemeralcontainers']}, {'resources': ['*/status']}):
            self.assertTrue(gate.type_checkability_problems(self.policy(**rule)), rule)
        self.assertTrue(gate.type_checkability_problems({'metadata': {'name': 'p'}, 'spec': {}}))

    def test_refuses_a_resource_the_server_does_not_serve(self):
        served = {('', 'v1'): {'pods', 'pods/ephemeralcontainers'}, ('apps', 'v1'): {'deployments'}}
        self.assertEqual(gate.unserved_resources(self.policy(), served), [])
        self.assertEqual(gate.unserved_resources(self.policy(apiGroups=['apps'], resources=['deployments']), served), [])
        # A misspelled resource resolves no kind (#1428 review).
        self.assertEqual(gate.unserved_resources(self.policy(resources=['poods']), served),
                         ['p: rule 0 resource poods is not served by v1'])
        self.assertTrue(gate.unserved_resources(self.policy(apiVersions=['v2']), served))
        self.assertEqual(gate.discovery_path('', 'v1'), '/api/v1')
        self.assertEqual(gate.discovery_path('apps', 'v1'), '/apis/apps/v1')

    def test_the_delivery_policy_the_gate_installs_is_type_checkable(self):
        text = gate.delivery_policy_yaml('x', 'n', gate.DELIVERY_VALIDATIONS.read_text())
        header = text[:text.index('  matchConditions:')]
        self.assertIn('- apiGroups: [apps]\n        apiVersions: [v1]\n', header)
        self.assertIn('resources: [deployments]', header)


class EvaluateTest(unittest.TestCase):
    canary = [{'fieldRef': 'spec.validations[0].expression', 'warning': "undefined field '%s'" % gate.CANARY_FIELD}]

    def test_passes_only_with_warned_canaries_and_clean_policies(self):
        self.assertEqual(gate.evaluate({'build': [], 'c1': self.canary, 'c2': self.canary}, ['c1', 'c2']), [])
        problems = gate.evaluate({'build': [{'warning': "undefined field 'schedulingGroup'"}], 'c1': self.canary}, ['c1'])
        self.assertEqual(problems, ['build: 1 type-checking warning(s)'])
        problems = gate.evaluate({'build': [], 'c1': []}, ['c1'])
        self.assertTrue(re.match('c1 has no type-checking warning', problems[0]))

    def test_type_checked_needs_the_current_generation(self):
        self.assertFalse(gate.type_checked({'metadata': {'generation': 1}, 'status': {}}))
        self.assertFalse(gate.type_checked({'metadata': {'generation': 2}, 'status': {'observedGeneration': 1, 'typeChecking': {}}}))
        self.assertTrue(gate.type_checked({'metadata': {'generation': 1}, 'status': {'observedGeneration': 1, 'typeChecking': {}}}))


if __name__ == '__main__':
    unittest.main()
