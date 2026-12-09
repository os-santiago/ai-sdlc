"""Model upstream presets (tools/install_model_presets.py, epic #1113 Q4):
every preset writes a document the installer accepts and a credential file
its reader accepts, with mode 0600, and never exposes the key."""
import contextlib
import io
import json
import os
from pathlib import Path
import stat
import tempfile
import unittest
from unittest.mock import patch

import candidate_install
import install_model_presets as presets

KEY = 'fixture-not-a-real-key-0123456789abcdef'


def installer_accepts(path, credential=False):
    """The installer's own reading of --model-upstream (candidate_install)."""
    values = {'candidate': {'configJSON': json.dumps({
        'profile': {'maxSeconds': 600, 'maxSteps': 24, 'maxTokens': 4096},
        'model': {'ResponseLimit': 262144}})},
        'review': {'configJSON': json.dumps({'profile': {'maxSeconds': 180}})}}
    return candidate_install.apply_model_upstream(values, path, credential)


class BuildTests(unittest.TestCase):
    def test_presets_are_valid_reviewed_documents(self):
        anthropic = presets.build_upstream('anthropic', credential=True)
        self.assertEqual(anthropic, {
            'adapter': 'openai', 'url': 'https://api.anthropic.com/v1/chat/completions', 'model': 'claude-opus-5-5',
            'cidr': '', 'port': 443, 'seconds': 300, 'callSeconds': 330, 'reviewCallSeconds': 170,
            'directAnswers': False, 'credentialSecret': 'ai-sdlc-model-upstream-credential'})
        bridge = presets.build_upstream('local-bridge')
        # The measured evaluation upstream.
        self.assertEqual(bridge, {
            'adapter': 'openai', 'url': 'http://10.89.0.1:18090/v1/chat/completions', 'model': 'claude-sonnet',
            'cidr': '10.89.0.1/32', 'port': 18090, 'seconds': 250, 'directAnswers': True, 'callSeconds': 300,
            'reviewCallSeconds': 170, 'credentialSecret': ''})
        private = presets.build_upstream('openai-compatible', url='http://192.168.1.20:8080/v1/chat/completions',
                                         model='gemma-4-26b-a4b', directAnswers=True)
        self.assertEqual((private['cidr'], private['port'], private['directAnswers']), ('192.168.1.20/32', 8080, True))
        hosted = presets.build_upstream('openai-compatible', url='https://models.example.com/v1/chat/completions',
                                        model='your-model', credential=True)
        self.assertEqual((hosted['cidr'], hosted['port']), ('', 443))

    def test_window_overrides_keep_the_installer_bounds(self):
        document = presets.build_upstream('local-bridge', seconds=400)
        self.assertEqual((document['seconds'], document['callSeconds']), (400, 420))
        with self.assertRaises(ValueError):
            presets.build_upstream('local-bridge', reviewCallSeconds=200)
        with self.assertRaises(ValueError):
            presets.build_upstream('local-bridge', seconds=20)

    def test_refused_endpoints(self):
        for url in ('http://models.example.com:80/v1/chat/completions',  # plain HTTP to a DNS name
                    'http://8.8.8.8:80/v1/chat/completions',             # public address
                    'https://models.example.com:8443/v1/chat/completions',
                    'https://user:pass@models.example.com/v1/chat/completions',
                    'https://models.example.com/v1/completions',
                    'ftp://10.0.0.1/v1/chat/completions', ''):
            with self.subTest(url=url), self.assertRaises(ValueError):
                presets.build_upstream('openai-compatible', url=url, model='m')
        with self.assertRaisesRegex(ValueError, 'needs an API key'):
            presets.build_upstream('anthropic')
        with self.assertRaisesRegex(ValueError, '--model'):
            presets.build_upstream('openai-compatible', url='https://models.example.com/v1/chat/completions')
        with self.assertRaisesRegex(ValueError, 'Unknown model preset'):
            presets.build_upstream('bedrock')


class KeyTests(unittest.TestCase):
    def test_sources(self):
        self.assertEqual(presets.read_key(env='K', environ={'K': KEY}), KEY)
        self.assertIsNone(presets.read_key(env='K', environ={}))
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory, 'key')
            path.write_text(KEY + '\n')
            self.assertEqual(presets.read_key(env='K', file=path, environ={'K': 'other'}), KEY)

    def test_prompt_only_on_a_terminal_and_never_echoed(self):
        class Terminal(io.StringIO):
            def isatty(self):
                return True
        with patch.object(presets.getpass, 'getpass', return_value=KEY) as prompt:
            self.assertEqual(presets.read_key(prompt='Key: ', environ={}, stdin=Terminal()), KEY)
        prompt.assert_called_once_with('Key: ')
        with patch.object(presets.getpass, 'getpass', return_value=''):
            self.assertIsNone(presets.read_key(prompt='Key: ', environ={}, stdin=Terminal()))
        with self.assertRaisesRegex(ValueError, 'No terminal'):
            presets.read_key(prompt='Key: ', environ={}, stdin=io.StringIO())

    def test_invalid_keys_are_refused_without_the_value(self):
        for value in ('with space ' + KEY, 'x' * 4097, KEY + 'é'):
            with self.subTest(length=len(value)):
                with self.assertRaises(ValueError) as caught:
                    presets.read_key(env='K', environ={'K': value})
                self.assertNotIn(KEY, str(caught.exception))


class GenerateTests(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.output = Path(self.directory.name, 'model')

    def tearDown(self):
        self.directory.cleanup()

    def test_anthropic_files_are_accepted_by_the_installer(self):
        summary = presets.generate('anthropic', self.output, key=KEY)
        credential = Path(summary['credential'])
        self.assertEqual(stat.S_IMODE(credential.stat().st_mode), 0o600)
        self.assertEqual(candidate_install.read_upstream_credential(credential), KEY)
        self.assertEqual(summary['installArgs'], ['--model-upstream', summary['upstream'],
                                                  '--model-credential-file', summary['credential']])
        values = installer_accepts(summary['upstream'], credential=True)
        self.assertEqual(values['modelGateway']['upstream']['url'], presets.ANTHROPIC_URL)
        self.assertEqual(values['modelGateway']['upstream']['credentialSecret'], presets.CREDENTIAL_SECRET)
        self.assertNotIn(KEY, json.dumps(summary))
        self.assertNotIn(KEY, Path(summary['upstream']).read_text())

    def test_openai_compatible_without_a_key_has_no_credential(self):
        summary = presets.generate('openai-compatible', self.output, url='https://models.example.com/v1/chat/completions',
                                   model='your-model')
        self.assertIsNone(summary['credential'])
        self.assertEqual(summary['document']['credentialSecret'], '')
        self.assertEqual(summary['installArgs'], ['--model-upstream', summary['upstream']])
        installer_accepts(summary['upstream'])

    def test_local_bridge_writes_a_service_config_the_service_loads(self):
        summary = presets.generate('local-bridge', self.output, bridge_clients=['10.89.0.5'],
                                   environment=['CLAUDE_CODE_USE_VERTEX'])
        config_path, token_path = Path(summary['bridgeConfig']), Path(summary['credential'])
        config = json.loads(config_path.read_text())
        self.assertEqual(config['address'], '10.89.0.1')
        self.assertEqual(config['tokenFile'], str(token_path.resolve()))
        self.assertEqual(config['allowedClients'], ['10.89.0.5'])
        self.assertEqual(config['models'], {'claude-sonnet': 'sonnet'})
        # The service finishes (retry included) before the gateway's deadline (#1054).
        self.assertLess(config['seconds'], summary['document']['seconds'])
        for path in (config_path, token_path):
            self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o600)
        token = candidate_install.read_upstream_credential(token_path)
        self.assertGreaterEqual(len(token), 32)
        self.assertNotIn(token, json.dumps(summary))
        installer_accepts(summary['upstream'], credential=True)
        with self.assertRaisesRegex(ValueError, 'takes no provider key'):
            presets.generate('local-bridge', Path(self.directory.name, 'other'), key=KEY)

    def test_local_bridge_by_address_only(self):
        summary = presets.generate('local-bridge', self.output, bridge_token=False, bridge_clients=['10.89.0.5'])
        self.assertIsNone(summary['credential'])
        self.assertEqual(summary['document']['credentialSecret'], '')
        other = Path(self.directory.name, 'other')
        with self.assertRaisesRegex(ValueError, 'token file or allowed client'):
            presets.generate('local-bridge', other, bridge_token=False)
        # Refused before any file is written, so a corrected retry needs no --force.
        self.assertFalse(other.exists() and any(other.iterdir()))
        presets.generate('local-bridge', other, bridge_token=False, bridge_clients=['10.89.0.5'])

    def test_never_overwrites_or_follows_links(self):
        presets.generate('anthropic', self.output, key=KEY)
        with self.assertRaisesRegex(ValueError, 'Refusing to overwrite'):
            presets.generate('anthropic', self.output, key='another-fixture-key-0123456789')
        self.assertEqual(candidate_install.read_upstream_credential(self.output / 'model-credential'), KEY)
        presets.generate('anthropic', self.output, key='another-fixture-key-0123456789', force=True)
        target = Path(self.directory.name, 'elsewhere')
        link = Path(self.directory.name, 'linked')
        link.mkdir()
        (link / 'model-credential').symlink_to(target)
        with self.assertRaisesRegex(ValueError, 'symbolic link'):
            presets.write_credential(link / 'model-credential', KEY, force=True)
        self.assertFalse(target.exists())

    def test_a_destination_created_concurrently_is_not_replaced(self):
        path = self.output / 'model-credential'
        real_link = os.link

        def racing_link(source, destination):
            Path(destination).write_text('other writer\n')
            return real_link(source, destination)

        with patch.object(presets.os, 'link', racing_link), self.assertRaisesRegex(ValueError, 'Refusing'):
            presets.write_credential(path, KEY)
        self.assertEqual(path.read_text(), 'other writer\n')
        self.assertEqual([p.name for p in self.output.iterdir()], ['model-credential'])

    def test_nothing_is_written_when_one_file_exists(self):
        self.output.mkdir()
        (self.output / 'model-upstream.json').write_text('{}')
        with self.assertRaisesRegex(ValueError, 'Refusing to overwrite'):
            presets.generate('anthropic', self.output, key=KEY)
        self.assertFalse((self.output / 'model-credential').exists())


class QuickstartSeamTests(unittest.TestCase):
    def test_write_preset_generates_then_reuses(self):
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory, 'model')
            first = presets.write_preset('anthropic', output, environ={'ANTHROPIC_API_KEY': KEY}, stdin=io.StringIO())
            self.assertEqual(first['modelUpstream'], output / 'model-upstream.json')
            self.assertEqual(first['modelCredentialFile'], output / 'model-credential')
            # A rerun (an interrupted quickstart) reuses the files without a key.
            again = presets.write_preset('anthropic', output, environ={}, stdin=io.StringIO())
            self.assertEqual((again['modelUpstream'], again['modelCredentialFile']),
                             (first['modelUpstream'], first['modelCredentialFile']))
            bridge = presets.write_preset('local-bridge', Path(directory, 'bridge'))
            self.assertTrue(bridge['bridgeConfig'].is_file())
            self.assertEqual(presets.write_preset('local-bridge', Path(directory, 'bridge'))['modelCredentialFile'],
                             bridge['modelCredentialFile'])
            with self.assertRaisesRegex(ValueError, 'needs a key'):
                presets.write_preset('anthropic', Path(directory, 'none'), environ={}, stdin=io.StringIO())
            with self.assertRaisesRegex(ValueError, 'endpoint and model'):
                presets.write_preset('openai-compatible', Path(directory, 'none'), environ={}, stdin=io.StringIO())

    def test_write_preset_refuses_another_selection_and_resumes_interrupted_sets(self):
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory, 'model')
            presets.write_preset('openai-compatible', output, url='https://models.example.com/v1/chat/completions',
                                 model='m', environ={}, stdin=io.StringIO())
            before = sorted((p.name, p.read_bytes()) for p in output.iterdir())
            with self.assertRaisesRegex(ValueError, 'another model selection'):
                presets.write_preset('anthropic', output, environ={'ANTHROPIC_API_KEY': KEY}, stdin=io.StringIO())
            with self.assertRaisesRegex(ValueError, 'another model selection'):
                presets.write_preset('openai-compatible', output, url='https://models.example.com/v1/chat/completions',
                                     model='other', environ={}, stdin=io.StringIO())
            self.assertEqual(sorted((p.name, p.read_bytes()) for p in output.iterdir()), before)
            # Interrupted after the credential: completed with the same key, no prompt.
            partial = Path(directory, 'partial')
            presets.write_credential(partial / 'model-credential', KEY)
            result = presets.write_preset('anthropic', partial, environ={}, stdin=io.StringIO())
            self.assertEqual(candidate_install.read_upstream_credential(result['modelCredentialFile']), KEY)
            self.assertTrue(result['modelUpstream'].is_file())
            # local-bridge interrupted before its service config: same token kept.
            bridge = Path(directory, 'bridge')
            first = presets.write_preset('local-bridge', bridge)
            token = first['modelCredentialFile'].read_text()
            first['bridgeConfig'].unlink()
            again = presets.write_preset('local-bridge', bridge)
            self.assertEqual(again['modelCredentialFile'].read_text(), token)
            self.assertTrue(again['bridgeConfig'].is_file())

    def test_an_existing_credential_link_is_refused_before_it_is_read(self):
        # #1119 item 5: lstat before reading an existing credential.
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory, 'model')
            output.mkdir()
            target = Path(directory, 'elsewhere')
            target.write_text(KEY + '\n')
            (output / 'model-credential').symlink_to(target)
            for force in (False, True):
                with self.subTest(force=force), \
                        patch.object(candidate_install, 'read_upstream_credential', side_effect=AssertionError('read')), \
                        self.assertRaisesRegex(ValueError, 'symbolic link'):
                    presets.write_preset('anthropic', output, force=force, environ={'ANTHROPIC_API_KEY': KEY},
                                         stdin=io.StringIO())
            self.assertTrue((output / 'model-credential').is_symlink())
            self.assertFalse((output / 'model-upstream.json').exists())

    def test_output_directory_is_created_private(self):
        # #1119 item 6.
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory, 'model')
            previous = os.umask(0o022)
            try:
                presets.write_preset('anthropic', output, environ={'ANTHROPIC_API_KEY': KEY}, stdin=io.StringIO())
            finally:
                os.umask(previous)
            self.assertEqual(stat.S_IMODE(output.stat().st_mode), 0o700)

    def test_quickstart_finds_the_seam(self):
        import install_quickstart
        self.assertIs(install_quickstart.seam('model'), presets.write_preset)


class CommandTests(unittest.TestCase):
    def run_main(self, argv, environ):
        stdout, stderr = io.StringIO(), io.StringIO()
        with patch.dict(os.environ, environ, clear=False), patch.object(presets.sys, 'stdin', io.StringIO()), \
                contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            code = presets.main(argv)
        return code, stdout.getvalue() + stderr.getvalue()

    def test_key_from_the_environment_is_never_printed(self):
        with tempfile.TemporaryDirectory() as directory:
            code, output = self.run_main(['anthropic', '--output-dir', directory], {'ANTHROPIC_API_KEY': KEY})
            self.assertEqual(code, 0)
            self.assertNotIn(KEY, output)
            self.assertEqual(Path(directory, 'model-credential').read_text(), KEY + '\n')

    def test_unattended_anthropic_without_a_key_fails(self):
        with tempfile.TemporaryDirectory() as directory, patch.dict(os.environ, {}, clear=True):
            with self.assertRaisesRegex(ValueError, 'needs a key'):
                self.run_main(['anthropic', '--output-dir', directory], {})
            self.assertEqual(list(Path(directory).iterdir()), [])

    def test_installer_dispatches_model_upstream(self):
        import install
        with patch.object(presets, 'main', return_value=0) as delegated:
            self.assertEqual(install.main(['model-upstream', 'local-bridge']), 0)
        delegated.assert_called_once_with(['local-bridge'])



class BridgeWarningTests(unittest.TestCase):
    def test_the_warning_uses_the_validated_url_also_for_ipv6(self):
        seen = []

        def down(url, provider, run):
            seen.append(url)
            return {'reason': 'model-bridge-network-down', 'detail': 'gone', 'remedy': ['keeper', 'restart']}
        url = 'http://[fc00:f853:ccd:e793::1]:18090/v1/chat/completions'
        warning = presets.bridge_warning(url, provider='podman', down=down)
        self.assertTrue(warning.startswith('WARNING: Model upstream unavailable (model-bridge-network-down)'))
        import install_model_bridge
        self.assertEqual(str(install_model_bridge.upstream_address(seen[0])), 'fc00:f853:ccd:e793::1')
        self.assertIsNone(presets.bridge_warning(url, provider='podman', down=lambda *a: None))


if __name__ == '__main__':
    unittest.main()
