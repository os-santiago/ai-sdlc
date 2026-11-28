"""External review repair installation: off by default, scoped, and the
publication credential's pull_requests write is verified only when enabled."""
import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

import github_client as client
import install
import install_config

TOKEN = 'fixture_credential_value_not_a_real_token'
REPO = 'example/project'


def repo(private=True, push=True):
    return {'full_name': REPO, 'private': private, 'archived': False, 'permissions': {'push': push}}


class PullRequestWriteTests(unittest.TestCase):
    def verify(self, body, headers):
        with patch.object(client, 'request', return_value=(body, headers)) as request:
            result = client.verify_pull_request_write(TOKEN, REPO)
        self.assertEqual(request.call_args.args[1], '/repos/' + REPO)
        self.assertTrue(request.call_args.kwargs['headers'])
        return result

    def test_scoped_writer_is_verified(self):
        self.assertTrue(self.verify(repo(), {'x-oauth-scopes': 'gist, read:org, repo, workflow'}))
        self.assertTrue(self.verify(repo(private=False), {'x-oauth-scopes': 'public_repo'}))

    def test_unverifiable_or_insufficient_credentials_are_refused(self):
        for body, headers in [(repo(), {}),                                    # no scopes reported (fine-grained)
                              (repo(), {'x-oauth-scopes': ''}),
                              (repo(), {'x-oauth-scopes': 'read:org, gist'}),
                              (repo(private=True), {'x-oauth-scopes': 'public_repo'}),
                              (repo(push=False), {'x-oauth-scopes': 'repo'}),
                              (dict(repo(), archived=True), {'x-oauth-scopes': 'repo'}),
                              (dict(repo(), full_name='other/project'), {'x-oauth-scopes': 'repo'})]:
            with self.assertRaises(ValueError) as error:
                self.verify(body, headers)
            self.assertNotIn(TOKEN, str(error.exception))

    def test_configure_verifies_only_when_enabled_and_only_the_publication_credential(self):
        stored = {'credential.json': json.dumps({'token': TOKEN})}
        api = SimpleNamespace(owned_secret=Mock(return_value=stored))
        status = {'mode': 'gh-cli', 'credentialReady': True}
        with patch.object(client, '_configure', return_value=dict(status)), patch.object(client, 'verify_pull_request_write') as verify:
            self.assertNotIn('pullRequestWriteVerified', client.configure(api, [], 'uid', REPO, name='ai-sdlc-publication-client'))
            verify.assert_not_called()
            report = client.configure(api, [], 'uid', REPO, name='ai-sdlc-publication-client', pull_request_write=True)
            verify.assert_called_once_with(TOKEN, REPO)
            self.assertTrue(report['pullRequestWriteVerified'])
            self.assertNotIn(TOKEN, json.dumps(report))
            with self.assertRaises(ValueError):
                client.configure(api, [], 'uid', REPO, pull_request_write=True)

    def test_publication_client_passes_the_flag(self):
        api = SimpleNamespace(owned_secret=Mock(return_value={'credential.json': '{}'}),
                              read_resource=Mock(return_value={'metadata': {'resourceVersion': '7'}}))
        with patch.object(install.project_install, 'reviewed', return_value=True), \
             patch.object(install.github_client, 'configure') as configure:
            install.configure_publication_client(['kubectl'], 'uid', 'os-santiago/homedir', 'gh-cli', installer=api)
            self.assertFalse(configure.call_args.kwargs['pull_request_write'])
            install.configure_publication_client(['kubectl'], 'uid', 'os-santiago/homedir', 'gh-cli', installer=api, external_review=True)
            self.assertTrue(configure.call_args.kwargs['pull_request_write'])


    def test_credentials_path_verifies_the_existing_publication_credential(self):
        missing = SimpleNamespace(owned_secret=Mock(return_value=None))
        with patch.object(install.github_client, 'configure') as configure:
            with self.assertRaisesRegex(ValueError, 'install publication first'):
                install.verify_publication_pull_request_write(['kubectl'], 'uid', REPO, installer=missing)
            configure.assert_not_called()
        present = SimpleNamespace(owned_secret=Mock(return_value={'credential.json': '{}'}))
        with patch.object(install.github_client, 'configure', return_value={'pullRequestWriteVerified': True}) as configure:
            self.assertTrue(install.verify_publication_pull_request_write(['kubectl'], 'uid', REPO, installer=present))
            self.assertEqual(configure.call_args.kwargs, {'name': 'ai-sdlc-publication-client', 'pull_request_write': True})
            # refresh is never requested: no new credential is imported.
            self.assertEqual(len(configure.call_args.args), 4)

    def test_prepared_path_forwards_the_option(self):
        source = (install.ROOT / 'tools/prepared_configuration.py').read_text()
        self.assertIn("external_review=bool(getattr(args,'external_review_repair',None))", source)


class ExternalReviewConfigurationTests(unittest.TestCase):
    def load(self, **fields):
        fixture = json.loads((install.ROOT / 'examples/homedir.local-install.json').read_text())
        fixture.update(images=str((install.ROOT / 'examples' / fixture['images']).resolve()), **fields)
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'install.json'
            path.write_text(json.dumps(fixture))
            return install_config.load(path)

    def test_requires_publication_merge_and_independent_review(self):
        full = dict(profile='verification', independentReview=True, publication=True, merge=True)
        values, _ = self.load(externalReviewRepair=True, **full)
        self.assertIs(values['external_review_repair'], True)
        values, _ = self.load(**full)
        self.assertNotIn('external_review_repair', values)
        for missing in ('publication', 'merge', 'independentReview'):
            fields = dict(full)
            fields[missing] = False
            if missing == 'publication':
                fields['merge'] = False
            with self.assertRaises(ValueError):
                self.load(externalReviewRepair=True, **fields)
        with self.assertRaises(ValueError):
            self.load(externalReviewRepair='yes', **full)

    def test_schema_agrees_with_the_parser(self):
        try:
            import jsonschema
        except ImportError:
            self.skipTest('jsonschema is installed by tools/quality-requirements.txt')
        schema = json.loads((install.ROOT / 'spec/local-install.schema.json').read_text())
        fixture = json.loads((install.ROOT / 'examples/homedir.local-install.json').read_text())
        full = dict(fixture, profile='verification', independentReview=True, publication=True, merge=True)
        validator = jsonschema.Draft202012Validator(schema)
        self.assertTrue(validator.is_valid(dict(full, externalReviewRepair=True)))
        self.assertTrue(validator.is_valid(dict(fixture, externalReviewRepair=False)))
        for invalid in (dict(full, externalReviewRepair=True, merge=False), dict(full, externalReviewRepair='yes'),
                        dict(fixture, externalReviewRepair=True)):
            self.assertFalse(validator.is_valid(invalid))

    def test_cli_requires_the_same_scope(self):
        with self.assertRaisesRegex(ValueError, 'External review repair requires'):
            install.main(['plan', '--profile', 'verification', '--repository', 'os-santiago/homedir', '--external-review-repair'])


if __name__ == '__main__':
    unittest.main()
