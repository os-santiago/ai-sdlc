"""Admission feedback installation: off by default, requires publication, and
renders AI_SDLC_ADMISSION_FEEDBACK for the components and the migrator only
when enabled (docs/operations/admission-feedback.md)."""
import json
import os
import shutil
import subprocess
import unittest
from types import SimpleNamespace
from unittest.mock import Mock, patch

import github_client as client
import install

TOKEN = 'fixture_credential_value_not_a_real_token'
REPO = 'example/project'

BASE = ['plan', '--profile', 'verification', '--repository', 'os-santiago/homedir', '--publication', '--independent-review']


class AdmissionFeedbackInstallTests(unittest.TestCase):
    def render(self, publication, feedback, expect_failure=False):
        import test_publication_install
        if not os.environ.get('AI_SDLC_TEST_HELM') and shutil.which('helm') is None:
            self.skipTest('helm required')
        import yaml
        changes = {} if feedback is None else {'admissionFeedback': {'enabled': feedback}}
        result = test_publication_install.PublicationInstallTests().render(publication, **changes)
        if expect_failure:
            return result
        self.assertEqual(result.returncode, 0, result.stderr)
        docs = [d for d in yaml.safe_load_all(result.stdout) if d]
        config = next(d['data'] for d in docs if d['kind'] == 'ConfigMap' and 'AI_SDLC_RELAY_ROUTES' in d.get('data', {}))
        job = next(d for d in docs if d['kind'] == 'Job' and any(c['name'] == 'migrator' for c in d['spec']['template']['spec']['containers']))
        container = next(c for c in job['spec']['template']['spec']['containers'] if c['name'] == 'migrator')
        return config, {e['name']: e.get('value') for e in container['env']}

    def test_chart_enables_the_feature_only_with_publication(self):
        failed = self.render(False, True, expect_failure=True)
        self.assertNotEqual(failed.returncode, 0)
        self.assertIn('admissionFeedback requires explicit verified publication', failed.stderr)
        for publication, feedback in ((True, None), (True, False), (False, False)):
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


class IssueWriteTests(unittest.TestCase):
    def test_issue_write_needs_reported_repo_scope_and_push(self):
        repo = {'full_name': REPO, 'private': True, 'archived': False, 'permissions': {'push': True}}
        with patch.object(client, 'request', return_value=(repo, {'x-oauth-scopes': 'repo, gist'})):
            self.assertTrue(client.verify_issue_write(TOKEN, REPO))
        for body, headers in [(repo, {}), (repo, {'x-oauth-scopes': 'gist'}),
                              (dict(repo, permissions={'push': False}), {'x-oauth-scopes': 'repo'})]:
            with patch.object(client, 'request', return_value=(body, headers)):
                with self.assertRaisesRegex(ValueError, 'Admission feedback needs') as error:
                    client.verify_issue_write(TOKEN, REPO)
            self.assertNotIn(TOKEN, str(error.exception))
            # The refusal names the scope it needs and every path's opt-out.
            self.assertEqual(str(error.exception), client.ISSUE_WRITE_REFUSED)
            self.assertEqual(client.ISSUE_WRITE_REFUSED, (
                'Admission feedback needs a publication credential verified to comment on issues: a gh OAuth or '
                'classic token with the repo scope (public_repo for a public repository) and write access to the '
                'repository. Use such a credential, or turn admission feedback off: install.admissionFeedback false '
                '(OpenShift up), --no-admission-feedback (quickstart), or omit --admission-feedback (local); '
                'docs/operations/admission-feedback.md#turn-it-off'))

    def test_configure_verifies_only_when_enabled(self):
        stored = {'credential.json': json.dumps({'token': TOKEN})}
        api = SimpleNamespace(owned_secret=Mock(return_value=stored))
        with patch.object(client, '_configure', return_value={'credentialReady': True}), \
             patch.object(client, 'verify_issue_write') as verify:
            self.assertNotIn('issueWriteVerified', client.configure(api, [], 'uid', REPO, name='ai-sdlc-publication-client'))
            verify.assert_not_called()
            report = client.configure(api, [], 'uid', REPO, name='ai-sdlc-publication-client', issue_write=True)
            verify.assert_called_once_with(TOKEN, REPO)
            self.assertTrue(report['issueWriteVerified'])
            with self.assertRaises(ValueError):
                client.configure(api, [], 'uid', REPO, issue_write=True)

    def test_publication_client_passes_the_flag(self):
        api = SimpleNamespace(owned_secret=Mock(return_value={'credential.json': '{}'}),
                              read_resource=Mock(return_value={'metadata': {'resourceVersion': '7'}}))
        with patch.object(install.project_install, 'reviewed', return_value=True), \
             patch.object(install.github_client, 'configure') as configure:
            install.configure_publication_client(['kubectl'], 'uid', 'os-santiago/homedir', 'gh-cli', installer=api)
            self.assertFalse(configure.call_args.kwargs['issue_write'])
            install.configure_publication_client(['kubectl'], 'uid', 'os-santiago/homedir', 'gh-cli', installer=api, admission_feedback=True)
            self.assertTrue(configure.call_args.kwargs['issue_write'])


if __name__ == '__main__':
    unittest.main()
