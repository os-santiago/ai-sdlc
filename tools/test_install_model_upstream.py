import json
import tempfile
import unittest
from pathlib import Path

import candidate_install

UPSTREAM = {'adapter': 'openai', 'url': 'http://10.89.0.1:18090/v1/chat/completions', 'model': 'claude-sonnet',
            'cidr': '10.89.0.1/32', 'port': 18090, 'seconds': 300, 'directAnswers': False,
            'callSeconds': 330, 'reviewCallSeconds': 170, 'credentialSecret': ''}


def values():
    profile = {'version': 'ai-sdlc.executor-profile/v1', 'maxSeconds': 600, 'maxSteps': 24, 'maxTokens': 4096}
    model = {'Limits': {'Calls': 16, 'InputBytes': 2097152, 'OutputBytes': 4194304}, 'ResponseLimit': 262144}
    return {'candidate': {'configJSON': json.dumps({'profile': profile, 'model': model})},
            'review': {'configJSON': json.dumps({'profile': dict(profile, maxSeconds=180)})}}


def write(document):
    file = tempfile.NamedTemporaryFile('w', suffix='.json', delete=False)
    file.write(document if isinstance(document, str) else json.dumps(document))
    file.close()
    return Path(file.name)


class ModelUpstreamInstallTests(unittest.TestCase):
    def test_a_reviewed_upstream_sets_the_gateway_and_call_windows(self):
        result = candidate_install.apply_model_upstream(values(), write(UPSTREAM))
        self.assertEqual(result['modelGateway']['adapter'], 'openai')
        self.assertEqual(result['modelGateway']['upstream']['cidr'], '10.89.0.1/32')
        self.assertEqual(json.loads(result['candidate']['configJSON'])['profile']['callSeconds'], 330)
        self.assertEqual(json.loads(result['review']['configJSON'])['profile']['callSeconds'], 170)
        limits = json.loads(result['candidate']['configJSON'])['model']['Limits']
        self.assertEqual(limits, {'Calls': 24, 'InputBytes': 4194304, 'OutputBytes': 24 * 262144})

    def test_unsafe_or_ambiguous_documents_are_refused(self):
        for document in (dict(UPSTREAM, url='http://8.8.8.8:18090/v1/chat/completions', cidr='8.8.8.8/32'),
                         dict(UPSTREAM, credentialSecret='model-service'),
                         dict(UPSTREAM, callSeconds=700),
                         dict(UPSTREAM, extra=True),
                         '{"adapter":"openai","adapter":"openai"}'):
            with self.assertRaises(ValueError):
                candidate_install.apply_model_upstream(values(), write(document))

    def test_each_refusal_names_the_field_and_its_bound_and_the_guide(self):
        https = dict(UPSTREAM, url='https://models.team.example/v1/chat/completions', cidr='', port=443)
        guide = 'docs/operations/bring-your-own-model.md'
        cases = (
            (dict(https, adapter='anthropic'), 'adapter must be "openai"', True),
            ({k: v for k, v in https.items() if k != 'directAnswers'}, 'missing directAnswers', True),
            (dict(https, apiKey='sk-not-a-real-key'), 'unknown apiKey; a credential never goes in this document', True),
            (dict(https, **{'bad name': 1}), 'unknown <invalid name>', True),
            (dict(https, url='https://acme.openai.azure.com/openai/deployments/m/chat/completions?api-version=1'),
             'needs an OpenAI-compatible proxy', True),
            (dict(https, url='https://models.team.example/oai/v1/chat/completions/../x'),
             'https://HOST/PATH/chat/completions', True),
            (dict(https, url='https://models.team.example/v1'), 'https://HOST/PATH/chat/completions', True),
            (dict(https, url='https://models.team.example:8443/v1/chat/completions', port=8443), 'on port 443', True),
            (dict(https, url='https://Models.Team.Example/v1/chat/completions'), 'lowercase fully qualified', True),
            (dict(UPSTREAM, url='http://10.89.0.1:8000/v1/chat/completions'), 'port equal to "port"', True),
            (dict(UPSTREAM, url='http://8.8.8.8:18090/v1/chat/completions', cidr='8.8.8.8/32'),
             'private (RFC 1918 or ULA)', True),
            (dict(https, seconds=600), 'seconds (the per-call upstream ceiling) must be an integer from 30 to 570', True),
            (dict(https, directAnswers='no'), 'directAnswers must be true or false', True),
            (dict(https, callSeconds=300), 'callSeconds must be an integer from max(60, seconds + 20) = 320 to 600', True),
            (dict(https, reviewCallSeconds=200), 'reviewCallSeconds must be an integer from 60 to 180', True),
            (dict(https, model='my model'), 'model must be 1 to 128 characters', True),
            (dict(https, credentialSecret='Bad_Name'), 'credentialSecret must be "" or a Secret name', True),
            (dict(https, maxRequestBytes=1024), 'maxRequestBytes must be an integer from 32768 to 16777216', True),
            (dict(https, url='https://models.team.example/v1/chat/completions '), 'spaces or control characters', True),
            (dict(https, url=['https://models.team.example/v1/chat/completions']), 'bounded string', True),
            (dict(https, cidr=['10.0.0.1/32'] * 2), 'list of up to 8 distinct private', True),
            (dict(https, omitSamplingParameters='yes'), 'omitSamplingParameters must be true or false', True),
        )
        for document, message, names_guide in cases:
            with self.subTest(message=message), self.assertRaises(ValueError) as refused:
                candidate_install.apply_model_upstream(values(), write(document))
            text = str(refused.exception)
            self.assertIn(message, text)
            self.assertEqual(guide in text, names_guide)
            # Field names and bounds only: a value is never echoed.
            self.assertNotIn('sk-not-a-real-key', text)
            self.assertNotIn('my model', text)

    def test_a_token_shaped_field_name_is_never_echoed(self):
        # Dummy key shapes, built from parts so no secret detector matches
        # this source: a pasted key used as a field name stays unprinted.
        https = dict(UPSTREAM, url='https://models.team.example/v1/chat/completions', cidr='', port=443)
        withheld = ('gh' + 'p_' + 'Dummy0Dummy1Dummy2Dummy3Dummy4Dummy5', 'gsk' + '_dummydummydummydummy',
                    'sk' + '_live_' + 'dummydummy', 'dummyNotAKey0123456789', 'AI' + 'za' + 'DummyDummyDummyDummyDummy')
        for name in withheld:
            with self.subTest(name=name), self.assertRaises(ValueError) as refused:
                candidate_install.apply_model_upstream(values(), write(dict(https, **{name: 'x'})))
            text = str(refused.exception)
            self.assertIn('unknown <invalid name>', text)
            self.assertNotIn(name, text)
            for fragment in (name[:4], name[-4:]):
                self.assertNotIn(fragment, text)
        # Ordinary misspelled or extra names are still named, with or
        # without a short digit.
        for name in ('maxRequestByte', 'apiKey', 'extra', 'seconds2', 'reviewCallSecond'):
            with self.subTest(name=name), self.assertRaises(ValueError) as refused:
                candidate_install.apply_model_upstream(values(), write(dict(https, **{name: 1})))
            self.assertIn('unknown ' + name, str(refused.exception))

    def test_reconciliation_cannot_switch_the_model_service(self):
        from unittest.mock import patch
        import install
        installed = {'version': 'ai-sdlc.candidate-runtime/v1', 'profile': {'version': 'ai-sdlc.executor-profile/v1', 'maxSteps': 24, 'maxSeconds': 600, 'maxTokens': 4096}}
        configmap = json.dumps({'data': {'config.json': json.dumps(installed)}})
        desired = {'candidate': {'configJSON': json.dumps({'profile': {'maxSteps': 24, 'maxSeconds': 600, 'maxTokens': 4096, 'callSeconds': 330}})}}
        with patch.object(install, 'run', return_value=type('R', (), {'stdout': configmap})()):
            with self.assertRaisesRegex(ValueError, 'model service differs'):
                candidate_install.require_unchanged_tool_budget(['kubectl'], desired)
            desired['candidate']['configJSON'] = json.dumps({'profile': {'maxSteps': 24, 'maxSeconds': 600, 'maxTokens': 4096}})
            candidate_install.require_unchanged_tool_budget(['kubectl'], desired)
            desired['candidate']['configJSON'] = json.dumps({'profile': {'maxSteps': 24, 'maxSeconds': 600, 'maxTokens': 4096}, 'model': {'Limits': {'Calls': 24}}})
            with self.assertRaisesRegex(ValueError, 'model budget differs'):
                candidate_install.require_unchanged_tool_budget(['kubectl'], desired)

    def test_upstream_calls_follow_the_selected_step_budget(self):
        config = json.loads(values()['candidate']['configJSON'])
        config['profile'].update(maxSteps=32, maxSeconds=900)
        selected = dict(values(), candidate={'configJSON': json.dumps(config)})
        result = json.loads(candidate_install.apply_model_upstream(selected, write(UPSTREAM))['candidate']['configJSON'])
        self.assertEqual((result['profile']['maxSteps'], result['profile']['maxSeconds'], result['profile']['callSeconds']), (32, 900, 330))
        self.assertEqual(result['model']['Limits'], {'Calls': 32, 'InputBytes': 4194304, 'OutputBytes': 32 * 262144})

    def test_the_call_cap_scales_the_byte_quotas(self):
        # 64 steps (#1003; 48 under #968): 64 calls with one
        # request bound (128 KiB) and one response limit (256 KiB) each, the
        # runtime's allocation bounds; up to 32 steps the reviewed 4 MiB input
        # quota is unchanged, and 33 to 48 steps keep the quotas they had.
        for steps, input_bytes in ((24, 4194304), (32, 4194304), (33, 33 * 131072), (48, 6291456), (64, 8388608)):
            config = json.loads(values()['candidate']['configJSON'])
            config['profile'].update(maxSteps=steps, maxSeconds=900)
            selected = dict(values(), candidate={'configJSON': json.dumps(config)})
            result = json.loads(candidate_install.apply_model_upstream(selected, write(UPSTREAM))['candidate']['configJSON'])
            with self.subTest(steps=steps):
                self.assertEqual(result['model']['Limits'], {'Calls': steps, 'InputBytes': input_bytes, 'OutputBytes': steps * 262144})
                self.assertLessEqual(result['model']['Limits']['InputBytes'], 8 * 1024 * 1024)
                self.assertLessEqual(result['model']['Limits']['OutputBytes'], 16 * 1024 * 1024)

    def test_the_benchmark_answer_envelope_follows_the_answer_bound(self):
        # Default: the envelope reviewed before the option existed.
        default = candidate_install.apply_model_upstream(values(), write(UPSTREAM))['modelGateway']
        self.assertEqual(default['benchmark'], {'promptTokens': 16384, 'completionTokens': 4096})
        config = json.loads(values()['candidate']['configJSON'])
        config['profile']['maxTokens'] = 8192
        selected = dict(values(), candidate={'configJSON': json.dumps(config)})
        result = candidate_install.apply_model_upstream(selected, write(UPSTREAM))
        # The derived per-call timeout must cover the longest admitted answer.
        self.assertEqual(result['modelGateway']['benchmark'], {'promptTokens': 16384, 'completionTokens': 8192})
        # Reviewers keep their short-verdict envelope.
        self.assertEqual(result['modelGateway']['reviewBenchmark'], default['reviewBenchmark'])
        limits = json.loads(result['candidate']['configJSON'])['model']
        # Each call still reserves the 256 KiB response limit: 8192 tokens fit
        # within it at up to 32 bytes per token, and 24 calls within 6 MiB
        # (64 calls within the 16 MiB allocation bound).
        self.assertGreaterEqual(limits['ResponseLimit'], 8192 * 32)
        self.assertLessEqual(limits['Limits']['OutputBytes'], 8 * 1024 * 1024)


HTTPS = dict(UPSTREAM, url='https://models.example.com/v1/chat/completions', cidr='', port=443)
# A fake bearer value; never a real credential.
FAKE = 'fake-bearer-' + 'Q' * 24
OWNED = candidate_install.UPSTREAM_CREDENTIAL_SECRET


class FakeCluster:
    """Owned Secrets in memory; run answers resourceVersion reads and patches."""
    def __init__(self, secrets=None):
        self.secrets = dict(secrets or {})
        self.created, self.patched, self.commands = [], [], []

    def owned_secret(self, _kubectl, name, _uid):
        return self.secrets.get(name)

    def create_owned_secret(self, _kubectl, name, values, _uid):
        self.created.append((name, sorted(values)))
        self.secrets[name] = dict(values)

    def run(self, command, **kwargs):
        import subprocess
        self.commands.append(list(command))
        if 'patch' in command:
            self.patched.append((command[3], sorted(json.loads(kwargs['input'])['stringData'])))
            return subprocess.CompletedProcess(command, 0, '')
        return subprocess.CompletedProcess(command, 0, json.dumps({'metadata': {'resourceVersion': '7' if OWNED in command else '3'}}))


class HttpsUpstreamInstallTests(unittest.TestCase):
    def gateway(self, credential=False, document=HTTPS):
        return candidate_install.apply_model_upstream(values(), write(document), credential=credential)['modelGateway']

    def credentials(self, cluster, gateway, auth_file=None, credential_file=None, refresh=False):
        import io
        from contextlib import redirect_stderr, redirect_stdout
        out, err = io.StringIO(), io.StringIO()
        with redirect_stdout(out), redirect_stderr(err):
            try:
                return candidate_install.model_credentials(['kubectl'], 'uid', auth_file, refresh, installer=cluster,
                                                           model_upstream=gateway, upstream_credential_file=credential_file)
            finally:
                # The value is never printed, and no command line carries it.
                self.stderr = err.getvalue()
                self.assertNotIn(FAKE, out.getvalue() + err.getvalue())
                self.assertNotIn(FAKE, json.dumps(cluster.commands))

    def test_an_https_upstream_has_no_cidr_and_no_credential_by_default(self):
        gateway = self.gateway()
        self.assertEqual(gateway['upstream'], {'url': HTTPS['url'], 'model': 'claude-sonnet', 'cidr': '', 'port': 443,
                                               'seconds': 300, 'credentialSecret': '', 'directAnswers': False})

    def test_a_credential_file_wires_the_owned_secret(self):
        self.assertEqual(self.gateway(credential=True)['upstream']['credentialSecret'], OWNED)
        # The document may name the owned Secret (kept from an earlier
        # installation); any other Secret name is refused.
        self.assertEqual(self.gateway(document=dict(HTTPS, credentialSecret=OWNED))['upstream']['credentialSecret'], OWNED)
        for name in ('model-service', 'ai-sdlc-codex-auth'):
            with self.subTest(name=name), self.assertRaisesRegex(ValueError, '--model-credential-file'):
                self.gateway(credential=True, document=dict(HTTPS, credentialSecret=name))

    def test_http_to_a_host_name_is_refused(self):
        for document in (dict(UPSTREAM, url='http://models.example.com:18090/v1/chat/completions'),
                         dict(UPSTREAM, url='http://models.example.com:443/v1/chat/completions', cidr='', port=443)):
            with self.subTest(url=document['url']), self.assertRaises(ValueError):
                candidate_install.apply_model_upstream(values(), write(document))

    def test_the_codex_document_is_not_required_with_an_upstream(self):
        cluster = FakeCluster()
        revision = self.credentials(cluster, self.gateway())
        self.assertEqual(revision, '')
        # Only the gateway client identity: no Codex Secret is created.
        self.assertEqual([name for name, _ in cluster.created], ['ai-sdlc-model-client'])
        # An existing Codex Secret is kept, and still selects the revision as before.
        kept = FakeCluster({'ai-sdlc-codex-auth': {'auth.json': '{}'}})
        self.assertEqual(self.credentials(kept, self.gateway()), '3')
        self.assertEqual([name for name, _ in kept.created], ['ai-sdlc-model-client'])
        # Without an upstream the Codex document is still required.
        with self.assertRaisesRegex(ValueError, '--codex-auth-file'):
            self.credentials(FakeCluster(), None)

    def test_the_credential_file_creates_one_owned_opaque_secret(self):
        source = write(FAKE + '\n')
        cluster = FakeCluster()
        revision = self.credentials(cluster, self.gateway(credential=True), credential_file=source)
        self.assertEqual(revision, '7')
        self.assertEqual(cluster.created, [('ai-sdlc-model-client', ['token']), (OWNED, ['credential'])])
        # The trailing line break is not part of the token.
        self.assertEqual(cluster.secrets[OWNED], {'credential': FAKE})
        # Reconciling with the same file changes nothing; without the file the
        # installed Secret is kept.
        self.assertEqual(self.credentials(cluster, self.gateway(credential=True), credential_file=source), '7')
        self.assertEqual(self.credentials(cluster, self.gateway(document=dict(HTTPS, credentialSecret=OWNED))), '7')
        self.assertEqual((len(cluster.created), cluster.patched), (2, []))

    def test_a_different_credential_needs_an_explicit_refresh(self):
        cluster = FakeCluster({OWNED: {'credential': 'fake-installed-' + 'R' * 20}})
        with self.assertRaisesRegex(ValueError, '--refresh-model-credential') as raised:
            self.credentials(cluster, self.gateway(credential=True), credential_file=write(FAKE))
        self.assertNotIn('fake-installed', str(raised.exception))
        self.assertEqual(self.credentials(cluster, self.gateway(credential=True), credential_file=write(FAKE), refresh=True), '7')
        self.assertEqual(cluster.patched, [(OWNED, ['credential'])])

    def test_a_missing_or_foreign_shaped_secret_is_refused(self):
        with self.assertRaisesRegex(ValueError, '--model-credential-file'):
            self.credentials(FakeCluster(), self.gateway(document=dict(HTTPS, credentialSecret=OWNED)))
        with self.assertRaisesRegex(ValueError, 'shape'):
            self.credentials(FakeCluster({OWNED: {'token': FAKE}}), self.gateway(credential=True), credential_file=write(FAKE))
        # A credential file without an upstream credential is refused before any effect.
        cluster = FakeCluster()
        with self.assertRaisesRegex(ValueError, '--model-upstream'):
            self.credentials(cluster, self.gateway(), credential_file=write(FAKE))
        self.assertEqual(cluster.created, [])

    def test_invalid_credential_files_are_refused_without_echoing_them(self):
        for content in ('', '\n', FAKE + ' tail', 'fake\tvalue', FAKE + '\n\n', ' ' + FAKE, 'f' * 4097, 'fake-\u00e9',
                        'fake\x00value'):
            cluster = FakeCluster()
            with self.subTest(length=len(content)), self.assertRaises(ValueError) as raised:
                self.credentials(cluster, self.gateway(credential=True), credential_file=write(content))
            self.assertNotIn(content.strip() or '\x00', str(raised.exception))
            self.assertEqual([name for name, _ in cluster.created], ['ai-sdlc-model-client'])
        with self.assertRaisesRegex(ValueError, 'not readable'):
            self.credentials(FakeCluster(), self.gateway(credential=True), credential_file=Path('/nonexistent/credential'))
        # The gateway's own bound is accepted.
        self.assertEqual(candidate_install.read_upstream_credential(write('f' * 4096 + '\r\n')), 'f' * 4096)

    def test_a_rerun_that_drops_the_credential_warns_without_the_value(self):
        cluster = FakeCluster({OWNED: {'credential': FAKE}})
        self.assertEqual(self.credentials(cluster, self.gateway()), '')
        self.assertIn('Warning', self.stderr)
        self.assertIn(OWNED, self.stderr)
        # The Secret is kept, and nothing warns when it is still named or absent.
        self.assertEqual(cluster.secrets[OWNED], {'credential': FAKE})
        for cluster, gateway in ((FakeCluster({OWNED: {'credential': FAKE}}), self.gateway(document=dict(HTTPS, credentialSecret=OWNED))),
                                 (FakeCluster(), self.gateway())):
            self.credentials(cluster, gateway)
            self.assertEqual(self.stderr, '')
        # Without an upstream (bundled Codex CLI) there is nothing to warn about.
        self.credentials(FakeCluster({OWNED: {'credential': FAKE}, 'ai-sdlc-codex-auth': {'auth.json': '{}'}}), None)
        self.assertEqual(self.stderr, '')

    def test_the_credential_option_is_refused_for_a_prepared_configuration(self):
        from unittest.mock import patch
        import install
        source = str(write(FAKE))
        prepared = ['local', '--platform', 'konflux', '--cluster', 'c', '--provider', 'podman', '--profile', 'verification',
                    '--repository', 'os-santiago/saferus', '--environment', 'ai-sdlc-production', '--merge', '--publication',
                    '--independent-review', '--github-auth', 'gh-cli', '--build-bundle', source, '--build-images', source,
                    '--provenance-trust', source, '--configure-prepared', '--release-target', source,
                    '--release-images', source, '--browser-profile', source, '--model-upstream', str(write(HTTPS))]
        with patch.object(install, 'tools') as tools:
            with self.assertRaisesRegex(ValueError, 'not a prepared configuration'):
                install.main(prepared + ['--model-credential-file', source])
            tools.assert_not_called()

    def test_the_credential_option_requires_a_local_upstream_installation(self):
        from unittest.mock import patch
        import install
        source = str(write(FAKE))
        with patch.object(install, 'tools') as tools:
            for args in (['local', '--profile', 'candidate', '--model-credential-file', source],
                         ['plan', '--profile', 'candidate', '--model-upstream', str(write(HTTPS)), '--model-credential-file', source],
                         ['local', '--profile', 'shadow', '--model-upstream', str(write(HTTPS)), '--model-credential-file', source]):
                with self.subTest(args=args[:3]), self.assertRaises(ValueError):
                    install.main(args)
            # plan names why: it reads no credential.
            with self.assertRaisesRegex(ValueError, 'plan reads no credential'):
                install.main(['plan', '--profile', 'candidate', '--model-upstream', str(write(HTTPS)),
                              '--model-credential-file', source])
            tools.assert_not_called()


if __name__ == '__main__':
    unittest.main()
