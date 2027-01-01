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

    def test_a_declared_upstream_request_limit_is_recorded_only_when_given(self):
        url = 'https://models.example.com/v1/chat/completions'
        self.assertNotIn('maxRequestBytes', presets.build_upstream('openai-compatible', url=url, model='m'))
        limited = presets.build_upstream('openai-compatible', url=url, model='m', maxRequestBytes=65536)
        self.assertEqual(limited['maxRequestBytes'], 65536)
        for bad in (1024, 32 * 1024 * 1024, '65536'):
            with self.subTest(bad=bad), self.assertRaisesRegex(ValueError, 'maxRequestBytes'):
                presets.build_upstream('openai-compatible', url=url, model='m', maxRequestBytes=bad)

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

    def test_max_request_bytes_reaches_the_document_the_installer_reads(self):
        with tempfile.TemporaryDirectory() as directory:
            code, output = self.run_main(['openai-compatible', '--url', 'https://models.team.example/v1/chat/completions',
                                          '--model', 'team-model', '--max-request-bytes', '65536', '--output-dir',
                                          directory], {'OPENAI_API_KEY': KEY})
            self.assertEqual(code, 0)
            self.assertNotIn(KEY, output)
            gateway = installer_accepts(Path(directory, 'model-upstream.json'), credential=True)['modelGateway']
            self.assertEqual(gateway['upstream']['maxRequestBytes'], 65536)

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



REMOTE_URL = 'https://model.example.net/v1/chat/completions'
SERVICE_TOKEN = 'fixture-service-token-not-real-0123456789abcdef'


class RemoteBridgeTests(unittest.TestCase):
    """remote-bridge (#1142): the local model service published on a public
    DNS name through a TLS front end for a remote cluster (OpenShift beta)."""

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.root = Path(self.directory.name)
        self.output = self.root / 'model'

    def tearDown(self):
        self.directory.cleanup()

    def token_file(self, value=SERVICE_TOKEN, name='service.token'):
        path = self.root / name
        path.write_text(value + '\n')
        os.chmod(path, 0o600)
        return path

    def test_document_is_https_on_443_with_a_required_credential(self):
        document = presets.build_upstream('remote-bridge', url=REMOTE_URL, credential=True)
        self.assertEqual(document, {
            'adapter': 'openai', 'url': REMOTE_URL, 'model': 'claude-sonnet', 'cidr': '', 'port': 443,
            'seconds': 250, 'callSeconds': 300, 'reviewCallSeconds': 170, 'directAnswers': True,
            'credentialSecret': 'ai-sdlc-model-upstream-credential'})
        with self.assertRaisesRegex(ValueError, 'needs a bearer token'):
            presets.build_upstream('remote-bridge', url=REMOTE_URL)
        for url in (None, '', 'http://model.example.net/v1/chat/completions',
                    'http://192.168.1.20:18090/v1/chat/completions'):
            with self.subTest(url=url), self.assertRaisesRegex(ValueError, 'remote-bridge preset needs --url https'):
                presets.build_upstream('remote-bridge', url=url, credential=True)
        # The installer's own HTTPS rule decides the rest.
        for url in ('https://model.example.net:8443/v1/chat/completions', 'https://203.0.113.7/v1/chat/completions',
                    'https://localhost/v1/chat/completions', 'https://model.example.net/v1/other'):
            with self.subTest(url=url), self.assertRaises(ValueError):
                presets.build_upstream('remote-bridge', url=url, credential=True)

    def test_generate_with_the_operator_token(self):
        summary = presets.generate('remote-bridge', self.output, key=SERVICE_TOKEN, url=REMOTE_URL)
        credential, config_path = Path(summary['credential']), Path(summary['bridgeConfig'])
        self.assertEqual(credential, self.output / 'remote-model-service.token')
        for path in (credential, config_path):
            self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o600)
        self.assertEqual(candidate_install.read_upstream_credential(credential), SERVICE_TOKEN)
        values = installer_accepts(summary['upstream'], credential=True)
        self.assertEqual(values['modelGateway']['upstream']['url'], REMOTE_URL)
        self.assertEqual(values['modelGateway']['upstream']['credentialSecret'], presets.CREDENTIAL_SECRET)
        config = json.loads(config_path.read_text())
        # Loopback only, token only, rate limited, below the gateway budget.
        self.assertEqual(config['address'], '127.0.0.1')
        self.assertEqual(config['port'], 18091)   # beside a kind bridge service on 18090
        self.assertNotIn('allowedClients', config)
        self.assertEqual(config['tokenFile'], str(credential.resolve()))
        self.assertEqual(config['rateLimitPerMinute'], 60)
        self.assertLess(config['seconds'], summary['document']['seconds'])
        self.assertEqual(summary['installArgs'], ['--model-upstream', summary['upstream'],
                                                  '--model-credential-file', summary['credential']])
        self.assertNotIn(SERVICE_TOKEN, json.dumps(summary))
        self.assertNotIn(SERVICE_TOKEN, config_path.read_text() + Path(summary['upstream']).read_text())

    def test_side_by_side_with_local_bridge_in_one_directory(self):
        local = presets.generate('local-bridge', self.output, bridge_clients=['10.89.0.5'])
        remote = presets.generate('remote-bridge', self.output, key=SERVICE_TOKEN, url=REMOTE_URL, force=True)
        self.assertNotEqual(local['credential'], remote['credential'])
        self.assertNotEqual(local['bridgeConfig'], remote['bridgeConfig'])
        self.assertEqual(json.loads(Path(local['bridgeConfig']).read_text())['port'], 18090)
        self.assertEqual(json.loads(Path(remote['bridgeConfig']).read_text())['port'], 18091)

    def test_the_service_port_is_checked_before_any_file(self):
        for port in (0, 65536, -1, '18091', True):
            other = self.root / ('port-%s' % port)
            with self.subTest(port=port), self.assertRaisesRegex(ValueError, 'from 1 to 65535'):
                presets.generate('remote-bridge', other, key=SERVICE_TOKEN, url=REMOTE_URL, service_port=port)
            self.assertFalse(other.exists())

    def test_a_quickstart_rerun_keeps_the_edited_service_configuration(self):
        first = presets.write_preset('remote-bridge', self.output, url=REMOTE_URL, token_file=self.token_file())
        config = json.loads(first['serviceConfig'].read_text())
        config['environment'] = ['CLAUDE_CODE_USE_VERTEX']
        first['serviceConfig'].write_text(json.dumps(config))
        rotated = 'fixture-rotated-line-not-real-0123456789abcdef'
        again = presets.write_preset('remote-bridge', self.output, url=REMOTE_URL,
                                     token_file=self.token_file(rotated, 'rotated'))
        self.assertEqual(json.loads(again['serviceConfig'].read_text())['environment'], ['CLAUDE_CODE_USE_VERTEX'])
        self.assertEqual(again['modelCredentialFile'].read_text(), rotated + '\n')
        self.assertEqual(stat.S_IMODE(again['modelCredentialFile'].stat().st_mode), 0o600)
        # Without a token file the set is reused unchanged.
        before = sorted((p.name, p.read_bytes()) for p in self.output.iterdir())
        presets.write_preset('remote-bridge', self.output, url=REMOTE_URL)
        self.assertEqual(sorted((p.name, p.read_bytes()) for p in self.output.iterdir()), before)

    def test_a_rerun_names_the_ignored_service_settings(self):
        first = presets.write_preset('remote-bridge', self.output, url=REMOTE_URL, token_file=self.token_file())
        before = first['serviceConfig'].read_bytes()
        same = presets.write_preset('remote-bridge', self.output, url=REMOTE_URL, binary='claude', service_port=18091)
        self.assertFalse(any('were ignored' in note for note in same['notes']))
        again = presets.write_preset('remote-bridge', self.output, url=REMOTE_URL, binary='/usr/local/bin/claude',
                                     service_port=18191, environment=['CLAUDE_CODE_USE_VERTEX'],
                                     environment_values={'CLOUD_ML_REGION': 'fixture-region'})
        notes = [note for note in again['notes'] if 'were ignored' in note]
        self.assertEqual(len(notes), 1)
        for flag in ('--binary', '--bridge-port', '--pass-env', 'environmentValues', '--regenerate-service-config'):
            self.assertIn(flag, notes[0])
        self.assertNotIn('--cli-model', notes[0])
        self.assertNotIn('fixture-region', notes[0])   # names only, never values
        self.assertEqual(again['serviceConfig'].read_bytes(), before)

    def test_a_rerun_validates_the_kept_configuration_before_copying_the_token(self):
        presets.write_preset('remote-bridge', self.output, url=REMOTE_URL, token_file=self.token_file())
        config_path = self.output / 'remote-model-service.json'
        config = json.loads(config_path.read_text())
        config['address'] = '0.0.0.0'
        config.pop('tokenFile')
        config_path.write_text(json.dumps(config))
        rotated = 'fixture-rotated-line-not-real-0123456789abcdef'
        with self.assertRaises(ValueError) as refused:
            presets.write_preset('remote-bridge', self.output, url=REMOTE_URL,
                                 token_file=self.token_file(rotated, 'rotated'))
        self.assertNotIn(rotated, str(refused.exception))
        self.assertEqual((self.output / 'remote-model-service.token').read_text(), SERVICE_TOKEN + '\n')
        # A short operator token is refused before anything is read or copied.
        with self.assertRaisesRegex(ValueError, 'at least 32 characters'):
            presets.write_preset('remote-bridge', self.output, url=REMOTE_URL,
                                 token_file=self.token_file('short-token', 'short'))
        self.assertEqual((self.output / 'remote-model-service.token').read_text(), SERVICE_TOKEN + '\n')

    def run_main(self, argv):
        stdout, stderr = io.StringIO(), io.StringIO()
        with patch.object(presets.sys, 'stdin', io.StringIO()), contextlib.redirect_stdout(stdout), \
                contextlib.redirect_stderr(stderr):
            code = presets.main(argv + ['--output-dir', str(self.output)])
        self.assertNotIn(SERVICE_TOKEN, stdout.getvalue() + stderr.getvalue())
        return code, stdout.getvalue()

    def test_command_rerun_points_to_regeneration_and_regenerates_only_the_service_config(self):
        self.run_main(['remote-bridge', '--url', REMOTE_URL, '--token-file', str(self.token_file())])
        config_path = self.output / 'remote-model-service.json'
        config = json.loads(config_path.read_text())
        config['environment'] = ['EDITED']
        config_path.write_text(json.dumps(config))
        upstream = (self.output / 'model-upstream.json').read_bytes()
        with self.assertRaisesRegex(ValueError, '--regenerate-service-config'):
            self.run_main(['remote-bridge', '--url', REMOTE_URL, '--binary', '/usr/local/bin/claude'])
        self.assertEqual(json.loads(config_path.read_text())['environment'], ['EDITED'])
        code, stdout = self.run_main(['remote-bridge', '--url', REMOTE_URL, '--regenerate-service-config',
                                      '--binary', '/usr/local/bin/claude', '--bridge-port', '18191',
                                      '--pass-env', 'CLAUDE_CODE_USE_VERTEX'])
        self.assertEqual(code, 0)
        config = json.loads(config_path.read_text())
        self.assertEqual((config['binary'], config['port'], config['environment']),
                         ('/usr/local/bin/claude', 18191, ['CLAUDE_CODE_USE_VERTEX']))
        self.assertEqual(config['tokenFile'], str((self.output / 'remote-model-service.token').resolve()))
        self.assertEqual(stat.S_IMODE(config_path.stat().st_mode), 0o600)
        self.assertEqual((self.output / 'remote-model-service.token').read_text(), SERVICE_TOKEN + '\n')
        self.assertEqual((self.output / 'model-upstream.json').read_bytes(), upstream)
        self.assertTrue(any('Regenerated' in note for note in json.loads(stdout)['notes']))
        self.assertEqual(sorted(p.name for p in self.output.iterdir()),
                         ['model-upstream.json', 'remote-model-service.json', 'remote-model-service.token'])
        for argv in (['remote-bridge', '--url', REMOTE_URL, '--regenerate-service-config', '--force'],
                     ['local-bridge', '--regenerate-service-config']):
            with self.subTest(argv=argv), self.assertRaisesRegex(ValueError, 'applies only to the remote-bridge'):
                self.run_main(argv)
        with self.assertRaisesRegex(ValueError, 'needs a complete earlier set'):
            presets.main(['remote-bridge', '--url', REMOTE_URL, '--regenerate-service-config',
                          '--output-dir', str(self.root / 'empty')])
        self.assertFalse((self.root / 'empty').exists())

    def test_generate_a_random_token_and_refuse_a_short_one(self):
        summary = presets.generate('remote-bridge', self.output, url=REMOTE_URL, service_port=18191)
        token = candidate_install.read_upstream_credential(summary['credential'])
        self.assertGreaterEqual(len(token), 32)
        self.assertEqual(json.loads(Path(summary['bridgeConfig']).read_text())['port'], 18191)
        other = self.root / 'other'
        with self.assertRaisesRegex(ValueError, 'at least 32 characters') as refused:
            presets.generate('remote-bridge', other, key='short-token', url=REMOTE_URL)
        self.assertNotIn('short-token', str(refused.exception))
        self.assertFalse(other.exists())

    def test_command_writes_the_set_without_printing_the_token(self):
        stdout, stderr = io.StringIO(), io.StringIO()
        with patch.object(presets.sys, 'stdin', io.StringIO()), contextlib.redirect_stdout(stdout), \
                contextlib.redirect_stderr(stderr):
            code = presets.main(['remote-bridge', '--url', REMOTE_URL, '--token-file', str(self.token_file()),
                                 '--output-dir', str(self.output)])
        self.assertEqual(code, 0)
        report = json.loads(stdout.getvalue())
        self.assertEqual(report['credential'], str(self.output / 'remote-model-service.token'))
        self.assertEqual(report['bridgeConfig'], str(self.output / 'remote-model-service.json'))
        self.assertTrue(any('remote-model-bridge.md' in note for note in report['notes']))
        self.assertNotIn(SERVICE_TOKEN, stdout.getvalue() + stderr.getvalue())
        self.assertEqual((self.output / 'remote-model-service.token').read_text(), SERVICE_TOKEN + '\n')
        for argv in (['remote-bridge', '--url', REMOTE_URL, '--no-key'],
                     ['remote-bridge', '--url', REMOTE_URL, '--bridge-client', '10.0.0.5'],
                     ['remote-bridge', '--url', REMOTE_URL, '--cidr', '10.0.0.5/32'],
                     ['openai-compatible', '--url', REMOTE_URL, '--model', 'm', '--token-file', 'x']):
            with self.subTest(argv=argv), self.assertRaises(ValueError):
                presets.main(argv + ['--output-dir', str(self.root / 'refused')])

    def test_quickstart_seam_reuses_the_token_and_picks_up_a_rotation(self):
        first = presets.write_preset('remote-bridge', self.output, url=REMOTE_URL)
        self.assertIsNone(first['bridgeConfig'])   # never handed to the installer's allowlist update
        self.assertTrue(first['serviceConfig'].is_file())
        generated = first['modelCredentialFile'].read_text()
        again = presets.write_preset('remote-bridge', self.output, url=REMOTE_URL)
        self.assertEqual(again['modelCredentialFile'].read_text(), generated)
        # The operator's token file wins and is re-read on every run (rotation).
        rotated = presets.write_preset('remote-bridge', self.output, url=REMOTE_URL, token_file=self.token_file())
        self.assertEqual(rotated['modelCredentialFile'].read_text(), SERVICE_TOKEN + '\n')
        with self.assertRaisesRegex(ValueError, 'another model selection'):
            presets.write_preset('remote-bridge', self.output, url='https://other.example.net/v1/chat/completions')
        with self.assertRaisesRegex(ValueError, '--model-url'):
            presets.write_preset('remote-bridge', self.root / 'none')

    def test_quickstart_materializes_the_preset(self):
        import install_quickstart
        answers = {'cluster': 'qs-eval', 'repository': 'example/service', 'profile': 'delivery',
                   'modelPreset': 'remote-bridge', 'modelUrl': REMOTE_URL,
                   'modelCredentialFile': str(self.token_file()), 'projectManifest': str(self.token_file(name='m'))}
        install_quickstart.validate(dict(answers, apiVersion=install_quickstart.API_VERSION,
                                         kind=install_quickstart.KIND))
        self.assertEqual(install_quickstart.upstream_url(answers), REMOTE_URL)
        files = install_quickstart.materialize(dict(answers, images=str(self.token_file(name='i'))), self.root / 'work')
        self.assertEqual(files['modelUpstream'], self.root / 'work' / 'model' / 'model-upstream.json')
        self.assertEqual(files['modelCredentialFile'], self.root / 'work' / 'model' / 'remote-model-service.token')
        options = install_quickstart.cli_options(answers, files, 'local')
        self.assertEqual(options[options.index('--model-credential-file') + 1], str(files['modelCredentialFile']))
        self.assertNotIn('--bridge-config', options)
        missing = install_quickstart.missing_inputs(dict(answers, modelUrl=None))
        self.assertIn('model-url-missing', [item['reason'] for item in missing])
        with self.assertRaisesRegex(ValueError, 'modelUrl applies only'):
            install_quickstart.validate(dict(answers, modelPreset='anthropic', apiVersion=install_quickstart.API_VERSION,
                                             kind=install_quickstart.KIND))


    def test_quickstart_collects_the_token_copy_note(self):
        import install_quickstart
        answers = {'modelPreset': 'remote-bridge', 'modelUrl': REMOTE_URL,
                   'modelCredentialFile': str(self.token_file()), 'images': str(self.token_file(name='i'))}
        install_quickstart.materialize(dict(answers), self.root / 'work')
        rotated = 'fixture-rotated-line-not-real-0123456789abcdef'
        notes = []
        install_quickstart.materialize(dict(answers, modelCredentialFile=str(self.token_file(rotated, 'rotated'))),
                                       self.root / 'work', notes=notes)
        copied = [note for note in notes if note.startswith('Copied the token')]
        self.assertEqual(len(copied), 1)
        self.assertIn('restart the service', copied[0])
        self.assertIn('#token-rotation', copied[0])
        self.assertNotIn(rotated, ' '.join(notes))
        self.assertNotIn(SERVICE_TOKEN, ' '.join(notes))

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
