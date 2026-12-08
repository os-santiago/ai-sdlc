"""Dependency maintenance verification installation
(docs/architecture/generic-inner-loop.md#dependency-maintenance): off by
default, installation policy only, requires the verification profile and
independent review, and renders AI_SDLC_VERIFICATION_DEPENDENCY_MAINTENANCE
in the shared configuration (verifier and release manager) only when enabled."""
import json
import os
import shutil
import subprocess
import unittest
from unittest.mock import patch

import install

BASE = ['plan', '--profile', 'verification', '--repository', 'os-santiago/homedir', '--independent-review']
ENV = 'AI_SDLC_VERIFICATION_DEPENDENCY_MAINTENANCE'


class DependencyMaintenanceInstallTests(unittest.TestCase):
    def test_cli_requires_review_verification_and_a_plan_scope(self):
        with self.assertRaisesRegex(ValueError, 'Dependency maintenance verification requires --independent-review and the verification profile'):
            install.main(['plan', '--profile', 'verification', '--repository', 'os-santiago/homedir', '--verification-dependency-maintenance'])
        with self.assertRaisesRegex(ValueError, 'Dependency maintenance verification requires --independent-review and the verification profile'):
            install.main(['plan', '--profile', 'candidate', '--repository', 'os-santiago/homedir', '--independent-review',
                          '--verification-dependency-maintenance'])
        with self.assertRaisesRegex(ValueError, '--verification-dependency-maintenance requires plan or local'):
            install.main(['status', '--repository', 'os-santiago/homedir', '--independent-review', '--verification-dependency-maintenance'])

    def test_plan_shows_the_feature_only_when_enabled(self):
        printed = []

        def run(command, **kwargs):
            return subprocess.CompletedProcess(command, 0, '')
        with patch.object(install, 'tools', return_value={'helm': 'helm'}), patch.object(install, 'run', side_effect=run), \
             patch('builtins.print', side_effect=lambda *a, **k: printed.append(a[0])):
            self.assertEqual(install.main(BASE), 0)
            default = json.loads(printed[-1])
            self.assertEqual(install.main(BASE + ['--verification-dependency-maintenance']), 0)
            enabled = json.loads(printed[-1])
        self.assertNotIn('verificationDependencyMaintenanceEnabled', default)
        self.assertIs(enabled.pop('verificationDependencyMaintenanceEnabled'), True)
        enabled.pop('configurationDigest'), default.pop('configurationDigest')
        self.assertEqual(enabled, default)

    def render(self, **changes):
        import test_publication_install
        if not os.environ.get('AI_SDLC_TEST_HELM') and shutil.which('helm') is None:
            self.skipTest('helm required')
        return test_publication_install.PublicationInstallTests().render(False, **changes)

    def test_chart_renders_the_policy_in_the_shared_configuration_only(self):
        import yaml
        for changes in ({'review': {'enabled': False, 'configJSON': '{}'}}, {'runtime': {'mode': 'candidate'}, 'review': {'enabled': False, 'configJSON': '{}'}}):
            failed = self.render(verificationDependencyMaintenance={'enabled': True}, **changes)
            self.assertNotEqual(failed.returncode, 0, changes)
            self.assertIn('dependency maintenance verification requires verification mode and independent review', failed.stderr)
        for enabled in (None, False, True):
            changes = {} if enabled is None else {'verificationDependencyMaintenance': {'enabled': enabled}}
            result = self.render(**changes)
            self.assertEqual(result.returncode, 0, result.stderr)
            docs = [d for d in yaml.safe_load_all(result.stdout) if d]
            holders = []
            for doc in docs:
                if doc['kind'] in ('ConfigMap', 'Secret') and ENV in (doc.get('data') or {}):
                    holders.append(doc['kind'])
                spec = doc.get('spec', {}).get('template', {}).get('spec', {})
                for container in spec.get('containers', []) + spec.get('initContainers', []):
                    if any(e['name'] == ENV for e in container.get('env', [])):
                        holders.append(doc['metadata']['name'] + '/' + container['name'])
            # Only the shared configuration every component reads (the
            # verifier decides, the release manager publishes and merges).
            self.assertEqual(holders, ['ConfigMap'] if enabled else [], (enabled, holders))
            config = next(d['data'] for d in docs if d['kind'] == 'ConfigMap' and 'AI_SDLC_RELAY_ROUTES' in d.get('data', {}))
            self.assertEqual(config.get(ENV), 'true' if enabled else None)


if __name__ == '__main__':
    unittest.main()
