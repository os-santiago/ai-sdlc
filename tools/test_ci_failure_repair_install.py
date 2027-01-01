"""CI-failure repair installation (docs/operations/ci-failure-repair.md): off
by default, scoped to publication, merge and independent review, rendered
only into the merge ConfigMap, and visible in the plan only when enabled."""
import json
import subprocess
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import install
import install_config
import openshift_up as up


class CIFailureRepairPolicyTests(unittest.TestCase):
    def test_policy_rendering(self):
        self.assertEqual(install.ci_failure_repair_policy(),
                         {'version': 'ai-sdlc.ci-failure-repair/v1', 'enabled': True, 'deadlineSeconds': 2700})

    def test_policy_matches_the_go_parser_bounds(self):
        # The Go parser (internal/cifailure) admits 300 to 7200 seconds and
        # exactly these fields.
        policy = install.ci_failure_repair_policy()
        self.assertEqual(set(policy), {'version', 'enabled', 'deadlineSeconds'})
        self.assertTrue(300 <= policy['deadlineSeconds'] <= 7200)
        self.assertLessEqual(len(json.dumps(policy, sort_keys=True)), 1024)


class CIFailureRepairConfigurationTests(unittest.TestCase):
    def load(self, **fields):
        fixture = json.loads((install.ROOT / 'examples/homedir.local-install.json').read_text())
        fixture.update(images=str((install.ROOT / 'examples' / fixture['images']).resolve()), **fields)
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'install.json'
            path.write_text(json.dumps(fixture))
            return install_config.load(path)

    def test_requires_publication_merge_and_independent_review(self):
        full = dict(profile='verification', independentReview=True, publication=True, merge=True)
        values, _ = self.load(ciFailureRepair=True, **full)
        self.assertIs(values['ci_failure_repair'], True)
        values, _ = self.load(**full)
        self.assertNotIn('ci_failure_repair', values)
        for missing in ('publication', 'merge', 'independentReview'):
            fields = dict(full)
            fields[missing] = False
            if missing == 'publication':
                fields['merge'] = False
            with self.subTest(missing=missing), self.assertRaises(ValueError):
                self.load(ciFailureRepair=True, **fields)
        with self.assertRaises(ValueError):
            self.load(ciFailureRepair='yes', **full)

    def test_schema_agrees_with_the_parser(self):
        try:
            import jsonschema
        except ImportError:
            self.skipTest('jsonschema is installed by tools/quality-requirements.txt')
        schema = json.loads((install.ROOT / 'spec/local-install.schema.json').read_text())
        fixture = json.loads((install.ROOT / 'examples/homedir.local-install.json').read_text())
        full = dict(fixture, profile='verification', independentReview=True, publication=True, merge=True)
        validator = jsonschema.Draft202012Validator(schema)
        self.assertTrue(validator.is_valid(dict(full, ciFailureRepair=True)))
        self.assertTrue(validator.is_valid(dict(fixture, ciFailureRepair=False)))
        for invalid in (dict(full, ciFailureRepair=True, merge=False), dict(full, ciFailureRepair='yes'),
                        dict(fixture, ciFailureRepair=True)):
            self.assertFalse(validator.is_valid(invalid))


class CIFailureRepairCLITests(unittest.TestCase):
    def plans(self, *extra):
        printed = []

        def run(command, **kwargs):
            return subprocess.CompletedProcess(command, 0, '')
        base = ['plan', '--profile', 'verification', '--repository', 'os-santiago/homedir', '--publication', '--merge', '--independent-review']
        with patch.object(install, 'tools', return_value={'helm': 'helm'}), patch.object(install, 'run', side_effect=run), \
             patch('builtins.print', side_effect=lambda *a, **k: printed.append(a[0])):
            self.assertEqual(install.main(base + list(extra)), 0)
        return json.loads(printed[-1])

    def test_plan_shows_the_feature_only_when_enabled(self):
        default, enabled = self.plans(), self.plans('--ci-failure-repair')
        # The default plan is unchanged: no feature field at all.
        self.assertNotIn('ciFailureRepair', default)
        self.assertEqual(enabled.pop('ciFailureRepair'), {'enabled': True, 'deadlineSeconds': 2700})
        enabled.pop('configurationDigest'), default.pop('configurationDigest')
        self.assertEqual(enabled, default)

    def test_cli_requires_the_same_scope(self):
        with self.assertRaisesRegex(ValueError, 'CI-failure repair requires'):
            install.main(['plan', '--profile', 'verification', '--repository', 'os-santiago/homedir', '--ci-failure-repair'])

    def test_flag_enables_the_shared_derivation(self):
        # A derived CI-failure round needs the repair-external-review grant on
        # the release manager identity and the pull-request write on the
        # publication client, so the flag forwards to external_review at both
        # call sites (docs/operations/ci-failure-repair.md).
        source = (install.ROOT / 'tools/install.py').read_text()
        shared = "external_review=bool(args.external_review_repair or getattr(args, 'ci_failure_repair', None))"
        self.assertEqual(source.count(shared), 2)


class CIFailureRepairChartTests(unittest.TestCase):
    def test_chart_renders_the_policy_only_when_set(self):
        import os
        import hashlib
        import yaml
        import test_publication_install
        if not os.environ.get('AI_SDLC_TEST_HELM') and __import__('shutil').which('helm') is None:
            self.skipTest('helm required')
        renderer = test_publication_install.PublicationInstallTests()

        def merge_config(**merge):
            result = renderer.render(True, merge=dict({'enabled': True, 'configJSON': '{}'}, **merge))
            self.assertEqual(result.returncode, 0, result.stderr)
            docs = [d for d in yaml.safe_load_all(result.stdout) if d]
            cm = next(d for d in docs if d['kind'] == 'ConfigMap' and d['metadata']['name'].endswith('-merge-policy'))
            rm = next(d for d in docs if d['kind'] == 'Deployment' and 'release-manager' in d['metadata']['name'])
            return cm['data'], rm['spec']['template']['metadata']['annotations']['checksum/merge-policy']
        data, checksum = merge_config()
        self.assertEqual(set(data), {'policy.json'})
        # Unset, the checksum is the one earlier releases rendered: no rollout.
        self.assertEqual(checksum, hashlib.sha256(b'{}').hexdigest())
        policy = json.dumps(install.ci_failure_repair_policy(), sort_keys=True)
        data, changed = merge_config(ciFailureRepairJSON=policy)
        self.assertEqual(data['ci-failure-repair.json'], policy)
        self.assertNotEqual(changed, checksum)

    def test_chart_enables_the_shared_derivation_for_ci_rounds(self):
        # ciFailureRepairJSON alone turns on AI_SDLC_EXTERNAL_REVIEW and the
        # repair-external-review relay route, so a recorded round can derive
        # without the external review feature enabled (issue #964).
        import os
        import yaml
        import test_publication_install
        if not os.environ.get('AI_SDLC_TEST_HELM') and __import__('shutil').which('helm') is None:
            self.skipTest('helm required')
        renderer = test_publication_install.PublicationInstallTests()

        def config(**merge):
            result = renderer.render(True, merge=dict({'enabled': True, 'configJSON': '{}'}, **merge))
            self.assertEqual(result.returncode, 0, result.stderr)
            docs = [d for d in yaml.safe_load_all(result.stdout) if d]
            return next(d for d in docs if d['kind'] == 'ConfigMap' and d['metadata']['name'].endswith('-config'))['data']
        data = config()
        self.assertNotIn('AI_SDLC_EXTERNAL_REVIEW', data)
        self.assertNotIn('repair-external-review', json.loads(data['AI_SDLC_RELAY_ROUTES']))
        policy = json.dumps(install.ci_failure_repair_policy(), sort_keys=True)
        data = config(ciFailureRepairJSON=policy)
        self.assertEqual(data['AI_SDLC_EXTERNAL_REVIEW'], 'true')
        self.assertIn('repair-external-review', json.loads(data['AI_SDLC_RELAY_ROUTES']))

    def test_chart_value_is_declared_and_empty_by_default(self):
        root = install.ROOT / 'runtime/k8s/deploy/helm/ai-sdlc-k8s-runtime'
        schema = json.loads((root / 'values.schema.json').read_text())
        self.assertEqual(schema['properties']['merge']['properties']['ciFailureRepairJSON'], {'type': 'string', 'maxLength': 1024})
        self.assertIn('  ciFailureRepairJSON: ""\n', (root / 'values.yaml').read_text())


class CIFailureRepairOpenShiftTests(unittest.TestCase):
    def test_flag_and_scope(self):
        self.assertIn(('ciFailureRepair', '--ci-failure-repair'), up.BOOLEAN_FLAGS)
        schema = json.loads(up.SCHEMA.read_text())['properties']['install']['properties']
        self.assertEqual(schema['ciFailureRepair']['type'], 'boolean')
        with self.assertRaisesRegex(ValueError, 'install.ciFailureRepair requires'):
            up.validate_dependencies_and_repairs({'profile': 'verification', 'ciFailureRepair': True, 'publication': True}, False)
        up.validate_dependencies_and_repairs({'profile': 'verification', 'ciFailureRepair': True, 'publication': True,
                                              'merge': True, 'independentReview': True}, False)


if __name__ == '__main__':
    unittest.main()
