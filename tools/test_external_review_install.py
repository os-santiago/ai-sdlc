"""External review repair installation: off by default, scoped, and the
publication credential's pull_requests write is verified only when enabled."""
import json
import subprocess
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
        values, _ = self.load(externalReviewRepair=True, externalReviewActors=['coderabbitai'], **full)
        self.assertIs(values['external_review_repair'], True)
        self.assertEqual(values['external_review_actor'], ['coderabbitai'])
        with self.assertRaises(ValueError):
            self.load(externalReviewRepair=True, **full)  # no actors
        with self.assertRaises(ValueError):
            self.load(externalReviewActors=['coderabbitai'], **full)  # actors without the feature
        with self.assertRaises(ValueError):
            self.load(externalReviewRepair=True, externalReviewActors=['coderabbitai'], externalReviewResolveNotApplicable='yes', **full)
        values, _ = self.load(**full)
        self.assertNotIn('external_review_repair', values)
        for missing in ('publication', 'merge', 'independentReview'):
            fields = dict(full)
            fields[missing] = False
            if missing == 'publication':
                fields['merge'] = False
            with self.assertRaises(ValueError):
                self.load(externalReviewRepair=True, externalReviewActors=['coderabbitai'], **fields)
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
        self.assertTrue(validator.is_valid(dict(full, externalReviewRepair=True, externalReviewActors=['coderabbitai'])))
        self.assertTrue(validator.is_valid(dict(fixture, externalReviewRepair=False)))
        for invalid in (dict(full, externalReviewRepair=True, externalReviewActors=['coderabbitai'], merge=False), dict(full, externalReviewRepair='yes'),
                        dict(fixture, externalReviewRepair=True), dict(full, externalReviewRepair=True),
                        dict(full, externalReviewRepair=True, externalReviewActors=['bad login!']),
                        dict(full, externalReviewRepair=True, externalReviewActors=[]),
                        # The associated options require the feature, as the parser does.
                        dict(full, externalReviewActors=['coderabbitai']),
                        dict(full, externalReviewResolveNotApplicable=False),
                        dict(full, externalReviewRepair=False, externalReviewActors=['coderabbitai'])):
            self.assertFalse(validator.is_valid(invalid))
        enabled = dict(profile='verification', independentReview=True, publication=True, merge=True)
        for options in ({'externalReviewActors': ['coderabbitai']}, {'externalReviewResolveNotApplicable': False},
                        {'externalReviewRepair': False, 'externalReviewActors': ['coderabbitai']}):
            with self.subTest(options=options), self.assertRaises(ValueError):
                self.load(**enabled, **options)

    def test_policy_rendering(self):
        policy = install.external_review_policy(['coderabbitai'])
        self.assertEqual(policy, {'version': 'ai-sdlc.external-review/v1', 'enabled': True, 'actors': ['coderabbitai'], 'maxThreads': 5,
                                  'maxRounds': 1, 'deadlineSeconds': 2700, 'resolveNotApplicable': False})
        self.assertTrue(install.external_review_policy(['coderabbitai'], True)['resolveNotApplicable'])
        for bad in ([], None, ['a', 'a'], ['bad login!'], ['x'] * 9):
            with self.assertRaises(ValueError):
                install.external_review_policy(bad)

    def test_chart_renders_the_policy_only_when_set(self):
        import os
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
        import hashlib
        data, checksum = merge_config()
        self.assertEqual(set(data), {'policy.json'})
        self.assertEqual(checksum, hashlib.sha256(b'{}').hexdigest())
        policy = json.dumps(install.external_review_policy(['coderabbitai']), sort_keys=True)
        data, changed = merge_config(externalReviewJSON=policy)
        self.assertEqual(data['external-review.json'], policy)
        self.assertNotEqual(changed, checksum)

    def test_chart_enables_the_derivation_route_only_with_the_policy(self):
        import os
        import yaml
        import test_publication_install
        if not os.environ.get('AI_SDLC_TEST_HELM') and __import__('shutil').which('helm') is None:
            self.skipTest('helm required')
        renderer = test_publication_install.PublicationInstallTests()
        def shared_config(**merge):
            result = renderer.render(True, merge=dict({'enabled': True, 'configJSON': '{}'}, **merge))
            self.assertEqual(result.returncode, 0, result.stderr)
            docs = [d for d in yaml.safe_load_all(result.stdout) if d]
            return next(d['data'] for d in docs if d['kind'] == 'ConfigMap' and 'AI_SDLC_RELAY_ROUTES' in d.get('data', {}))
        data = shared_config()
        self.assertNotIn('AI_SDLC_EXTERNAL_REVIEW', data)
        self.assertNotIn('repair-external-review', json.loads(data['AI_SDLC_RELAY_ROUTES']))
        policy = json.dumps(install.external_review_policy(['coderabbitai']), sort_keys=True)
        data = shared_config(externalReviewJSON=policy)
        self.assertEqual(data['AI_SDLC_EXTERNAL_REVIEW'], 'true')
        self.assertEqual(json.loads(data['AI_SDLC_RELAY_ROUTES'])['repair-external-review'],
                         'http://ai-sdlc-orchestrator:8082/internal/repair-external-review')

    def test_feature_on_runtime_config_matches_the_go_boundary_fixture(self):
        # The Go contract tests replay this exact rendered configuration: every
        # relay route must pass its receiver's runtime boundary and reach the
        # signed inbox (runtime/k8s/internal/platform/service/testdata).
        # Regenerate the fixture from this render when the chart changes it.
        import os
        import yaml
        import test_publication_install
        if not os.environ.get('AI_SDLC_TEST_HELM') and __import__('shutil').which('helm') is None:
            self.skipTest('helm required')
        renderer = test_publication_install.PublicationInstallTests()
        policy = json.dumps(install.external_review_policy(['coderabbitai']), sort_keys=True)
        result = renderer.render(True, merge={'enabled': True, 'configJSON': '{}', 'externalReviewJSON': policy})
        self.assertEqual(result.returncode, 0, result.stderr)
        docs = [d for d in yaml.safe_load_all(result.stdout) if d]
        data = next(d['data'] for d in docs if d['kind'] == 'ConfigMap' and 'AI_SDLC_RELAY_ROUTES' in d.get('data', {}))
        fixture = install.ROOT / 'runtime/k8s/internal/platform/service/testdata/external-review-install-config.json'
        self.assertEqual(data, json.loads(fixture.read_text()))
        for operation, route in json.loads(data['AI_SDLC_RELAY_ROUTES']).items():
            self.assertTrue(route.endswith('/internal/' + operation), operation)

    def test_migrator_grants_the_feature_only_with_the_policy(self):
        import os
        import yaml
        import test_publication_install
        if not os.environ.get('AI_SDLC_TEST_HELM') and __import__('shutil').which('helm') is None:
            self.skipTest('helm required')
        renderer = test_publication_install.PublicationInstallTests()
        def migrator_env(**merge):
            result = renderer.render(True, merge=dict({'enabled': True, 'configJSON': '{}'}, **merge))
            self.assertEqual(result.returncode, 0, result.stderr)
            docs = [d for d in yaml.safe_load_all(result.stdout) if d]
            job = next(d for d in docs if d['kind'] == 'Job' and any(c['name'] == 'migrator' for c in d['spec']['template']['spec']['containers']))
            container = next(c for c in job['spec']['template']['spec']['containers'] if c['name'] == 'migrator')
            return {e['name']: e.get('value') for e in container['env']}
        self.assertNotIn('AI_SDLC_EXTERNAL_REVIEW', migrator_env())
        policy = json.dumps(install.external_review_policy(['coderabbitai']), sort_keys=True)
        self.assertEqual(migrator_env(externalReviewJSON=policy)['AI_SDLC_EXTERNAL_REVIEW'], 'true')

    def test_plan_shows_the_feature_only_when_enabled(self):
        printed = []
        def run(command, **kwargs):
            return subprocess.CompletedProcess(command, 0, '')
        base = ['plan', '--profile', 'verification', '--repository', 'os-santiago/homedir', '--publication', '--merge', '--independent-review']
        with patch.object(install, 'tools', return_value={'helm': 'helm'}), patch.object(install, 'run', side_effect=run), \
             patch('builtins.print', side_effect=lambda *a, **k: printed.append(a[0])):
            self.assertEqual(install.main(base), 0)
            default = json.loads(printed[-1])
            self.assertEqual(install.main(base + ['--external-review-repair', '--external-review-actor', 'coderabbitai',
                                                  '--external-review-actor', 'reviewbot[bot]']), 0)
            enabled = json.loads(printed[-1])
            self.assertEqual(install.main(base + ['--external-review-repair', '--external-review-actor', 'coderabbitai',
                                                  '--external-review-resolve-not-applicable']), 0)
            resolving = json.loads(printed[-1])
        # The default plan is unchanged: no feature field at all.
        self.assertNotIn('externalReviewRepair', default)
        self.assertEqual(enabled.pop('externalReviewRepair'),
                         {'enabled': True, 'actors': ['coderabbitai', 'reviewbot[bot]'], 'resolveNotApplicable': False})
        self.assertEqual(resolving['externalReviewRepair']['resolveNotApplicable'], True)
        enabled.pop('configurationDigest'), default.pop('configurationDigest')
        self.assertEqual(enabled, default)

    def test_cli_requires_the_same_scope(self):
        with self.assertRaisesRegex(ValueError, 'require --external-review-repair'):
            install.main(['plan', '--external-review-actor', 'coderabbitai'])
        with self.assertRaisesRegex(ValueError, 'External review repair requires'):
            install.main(['plan', '--profile', 'verification', '--repository', 'os-santiago/homedir', '--external-review-repair'])


if __name__ == '__main__':
    unittest.main()
