"""Verification repair installation (docs/operations/verification-repair.md):
off by default, requires review repair and the verification profile, binds
the opt-in into the generation profile (never the reviewer's), enables
failure summaries with it, and renders AI_SDLC_VERIFICATION_REPAIR for the
components and the migrator only with its prerequisites."""
import json
import os
import shutil
import subprocess
import unittest
from unittest.mock import patch

import candidate_install
import install

BASE = ['plan', '--profile', 'verification', '--repository', 'os-santiago/homedir', '--independent-review']


class VerificationRepairInstallTests(unittest.TestCase):
    def values(self, **kwargs):
        lock_path = install.LOCAL / 'images.lock.json'
        return candidate_install.desired_values(install.ROOT, lock_path, install.image_lock(lock_path), **kwargs)

    def test_profile_opt_in_requires_review_repair_and_verification(self):
        default = self.values(verification=True, review=True, repair=True)
        self.assertNotIn('verificationRepair', default)
        self.assertNotIn('verificationFailureSummary', default)
        self.assertNotIn('verificationRepair', json.loads(default['candidate']['configJSON'])['profile'])
        enabled = self.values(verification=True, review=True, repair=True, verification_repair=True)
        profile = json.loads(enabled['candidate']['configJSON'])['profile']
        self.assertIs(profile['verificationRepair'], True)
        self.assertEqual(profile['maxRepairs'], 1)
        # The reviewer never gets it.
        self.assertNotIn('verificationRepair', json.loads(enabled['review']['configJSON'])['profile'])
        self.assertEqual(enabled['verificationRepair'], {'enabled': True})
        self.assertEqual(enabled['verificationFailureSummary'], {'enabled': True})
        # Everything else is byte-identical to review repair alone.
        for key in ('verificationRepair', 'verificationFailureSummary'):
            enabled.pop(key)
        del profile['verificationRepair']
        self.assertEqual(profile, json.loads(default['candidate']['configJSON'])['profile'])
        for kwargs in ({'verification': True, 'review': True}, {'review': True, 'repair': True}):
            with self.assertRaisesRegex(ValueError, 'Verification repair requires review repair and verification'):
                self.values(verification_repair=True, **kwargs)
        with self.assertRaises(ValueError):
            self.values(verification=True, review=True, repair=True, verification_repair='yes')

    def test_cli_requires_review_repair_and_a_plan_scope(self):
        with self.assertRaisesRegex(ValueError, 'Verification repair requires --review-repair'):
            install.main(BASE + ['--verification-repair'])
        with self.assertRaisesRegex(ValueError, '--verification-repair requires plan or local'):
            install.main(['status', '--repository', 'os-santiago/homedir', '--independent-review', '--review-repair', '--verification-repair'])

    def test_plan_shows_the_feature_only_when_enabled(self):
        printed = []

        def run(command, **kwargs):
            return subprocess.CompletedProcess(command, 0, '')
        with patch.object(install, 'tools', return_value={'helm': 'helm'}), patch.object(install, 'run', side_effect=run), \
             patch('builtins.print', side_effect=lambda *a, **k: printed.append(a[0])):
            self.assertEqual(install.main(BASE + ['--review-repair']), 0)
            default = json.loads(printed[-1])
            self.assertEqual(install.main(BASE + ['--review-repair', '--verification-repair']), 0)
            enabled = json.loads(printed[-1])
        self.assertNotIn('verificationRepairEnabled', default)
        self.assertIs(enabled.pop('verificationRepairEnabled'), True)
        enabled.pop('configurationDigest'), default.pop('configurationDigest')
        self.assertEqual(enabled, default)

    def render(self, **changes):
        import test_publication_install
        if not os.environ.get('AI_SDLC_TEST_HELM') and shutil.which('helm') is None:
            self.skipTest('helm required')
        return test_publication_install.PublicationInstallTests().render(False, **changes)

    def test_chart_requires_failure_summaries_and_review(self):
        import yaml
        failed = self.render(verificationRepair={'enabled': True})
        self.assertNotEqual(failed.returncode, 0)
        self.assertIn('verification repair requires verification mode, independent review and verification failure summaries', failed.stderr)
        for changes in ({}, {'verificationRepair': {'enabled': False}, 'verificationFailureSummary': {'enabled': True}},
                        {'verificationRepair': {'enabled': True}, 'verificationFailureSummary': {'enabled': True}}):
            result = self.render(**changes)
            self.assertEqual(result.returncode, 0, result.stderr)
            docs = [d for d in yaml.safe_load_all(result.stdout) if d]
            config = next(d['data'] for d in docs if d['kind'] == 'ConfigMap' and 'AI_SDLC_RELAY_ROUTES' in d.get('data', {}))
            job = next(d for d in docs if d['kind'] == 'Job' and any(c['name'] == 'migrator' for c in d['spec']['template']['spec']['containers']))
            migrator = {e['name']: e.get('value') for c in job['spec']['template']['spec']['containers'] if c['name'] == 'migrator' for e in c['env']}
            enabled = changes.get('verificationRepair', {}).get('enabled', False)
            self.assertEqual(config.get('AI_SDLC_VERIFICATION_REPAIR'), 'true' if enabled else None, changes)
            self.assertEqual(migrator.get('AI_SDLC_VERIFICATION_REPAIR'), 'true' if enabled else None, changes)


if __name__ == '__main__':
    unittest.main()
