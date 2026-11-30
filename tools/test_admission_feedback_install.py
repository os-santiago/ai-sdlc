"""Admission feedback installation: off by default, requires publication, and
renders AI_SDLC_ADMISSION_FEEDBACK for the components and the migrator only
when enabled (docs/operations/admission-feedback.md)."""
import json
import os
import shutil
import subprocess
import unittest
from unittest.mock import patch

import install

BASE = ['plan', '--profile', 'verification', '--repository', 'os-santiago/homedir', '--publication', '--independent-review']


class AdmissionFeedbackInstallTests(unittest.TestCase):
    def render(self, publication, feedback):
        import test_publication_install
        if not os.environ.get('AI_SDLC_TEST_HELM') and shutil.which('helm') is None:
            self.skipTest('helm required')
        import yaml
        changes = {} if feedback is None else {'admissionFeedback': {'enabled': feedback}}
        result = test_publication_install.PublicationInstallTests().render(publication, **changes)
        self.assertEqual(result.returncode, 0, result.stderr)
        docs = [d for d in yaml.safe_load_all(result.stdout) if d]
        config = next(d['data'] for d in docs if d['kind'] == 'ConfigMap' and 'AI_SDLC_RELAY_ROUTES' in d.get('data', {}))
        job = next(d for d in docs if d['kind'] == 'Job' and any(c['name'] == 'migrator' for c in d['spec']['template']['spec']['containers']))
        container = next(c for c in job['spec']['template']['spec']['containers'] if c['name'] == 'migrator')
        return config, {e['name']: e.get('value') for e in container['env']}

    def test_chart_enables_the_feature_only_with_publication(self):
        for publication, feedback in ((True, None), (True, False), (False, True)):
            config, migrator = self.render(publication, feedback)
            self.assertNotIn('AI_SDLC_ADMISSION_FEEDBACK', config, (publication, feedback))
            self.assertNotIn('AI_SDLC_ADMISSION_FEEDBACK', migrator, (publication, feedback))
        config, migrator = self.render(True, True)
        self.assertEqual(config['AI_SDLC_ADMISSION_FEEDBACK'], 'true')
        self.assertEqual(migrator['AI_SDLC_ADMISSION_FEEDBACK'], 'true')

    def test_plan_shows_the_feature_only_when_enabled(self):
        printed = []
        def run(command, **kwargs):
            return subprocess.CompletedProcess(command, 0, '')
        with patch.object(install, 'tools', return_value={'helm': 'helm'}), patch.object(install, 'run', side_effect=run), \
             patch('builtins.print', side_effect=lambda *a, **k: printed.append(a[0])):
            self.assertEqual(install.main(BASE), 0)
            default = json.loads(printed[-1])
            self.assertEqual(install.main(BASE + ['--admission-feedback']), 0)
            enabled = json.loads(printed[-1])
        self.assertNotIn('admissionFeedbackEnabled', default)
        self.assertIs(enabled.pop('admissionFeedbackEnabled'), True)
        enabled.pop('configurationDigest'), default.pop('configurationDigest')
        self.assertEqual(enabled, default)

    def test_cli_requires_publication_and_an_installation_scope(self):
        with self.assertRaisesRegex(ValueError, 'Admission feedback requires publication'):
            install.main(['plan', '--profile', 'verification', '--repository', 'os-santiago/homedir', '--independent-review', '--admission-feedback'])
        with self.assertRaisesRegex(ValueError, '--admission-feedback requires plan or local'):
            install.main(['status', '--repository', 'os-santiago/homedir', '--publication', '--independent-review', '--admission-feedback'])


if __name__ == '__main__':
    unittest.main()
