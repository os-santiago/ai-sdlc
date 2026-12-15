"""Fail-closed guards of the model upstream switch."""
import unittest
from unittest.mock import Mock, patch

import model_upstream_runtime_upgrade as upgrade
import runtime_upgrade_pause

import copy
import json

GOOD = {'adapter': 'openai', 'url': 'http://10.89.0.1:18080/v1/chat/completions', 'model': 'gemma-4-26b-a4b',
        'cidr': '10.89.0.1/32', 'port': 18080, 'seconds': 300, 'directAnswers': True,
        'callSeconds': 330, 'reviewCallSeconds': 170, 'credentialSecret': ''}
DIGEST = lambda c: 'sha256:' + c * 64
IMAGES = {name: {'digest': DIGEST('b')} for name in upgrade.install_images.ARTIFACT_COMPONENTS
          | {'artifact-builder', 'build-controller', 'deployer', 'browser-verifier'}}
DOCS = [{'kind': 'Deployment', 'metadata': {'name': 'ai-sdlc-intake'}, 'spec': {'replicas': 1}}]
APPROVALS = {'provenance': {'p': 1}, 'release': {'tlsCA': 'CA', 'namespace': 'saferus'}}


class UpstreamDocument(unittest.TestCase):
    def test_reviewed_document_must_be_one_private_host_with_matching_egress(self):
        self.assertEqual(upgrade.validate_upstream(dict(GOOD)), GOOD)
        for change in ({'cidr': '10.89.0.0/24'}, {'cidr': '10.89.0.2/32'}, {'port': 18081},
                       {'url': 'http://10.89.0.1/v1/chat/completions'}, {'url': 'https://10.89.0.1:18080/v1/chat/completions'},
                       {'url': 'http://203.0.113.9:18080/v1/chat/completions', 'cidr': '203.0.113.9/32'},
                       {'url': 'http://host.example:18080/v1/chat/completions'}, {'seconds': 571}, {'seconds': 29}, {'model': ''}, {'callSeconds': 319}, {'callSeconds': 601},
                       {'reviewCallSeconds': 59}, {'reviewCallSeconds': 181},
                       {'extra': True}, {'adapter': 'anthropic'}, {'adapter': 'agent-cli'}, {'directAnswers': 'yes'}):
            with self.subTest(change=change), self.assertRaises(ValueError):
                upgrade.validate_upstream(dict(GOOD, **change))


    def test_the_upstream_request_limit_is_optional_and_bounded(self):
        """#1015: maxRequestBytes declares the upstream's largest request body.
        Absent, the gateway values carry no key (existing renders unchanged)."""
        self.assertNotIn('maxRequestBytes', upgrade.gateway_values(GOOD)['upstream'])
        for size in (32768, 131072, 16777216):
            with self.subTest(size=size):
                document = dict(GOOD, maxRequestBytes=size)
                self.assertEqual(upgrade.validate_upstream(document), document)
                self.assertEqual(upgrade.gateway_values(document)['upstream']['maxRequestBytes'], size)
        for bad in (32767, 16777217, 0, -1, '131072', 131072.0, True, None):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                upgrade.validate_upstream(dict(GOOD, maxRequestBytes=bad))


HTTPS = dict(GOOD, url='https://models.example.com/v1/chat/completions', cidr='', port=443, directAnswers=False)


class HttpsUpstreamDocument(unittest.TestCase):
    """#918: HTTPS to one fully qualified DNS name on port 443."""
    def test_a_dns_name_on_443_is_accepted_with_public_or_one_private_address(self):
        for change in ({}, {'url': 'https://models.example.com:443/v1/chat/completions'},
                       {'cidr': '10.89.0.1/32'}, {'cidr': '192.168.1.9/32'}, {'cidr': 'fd00::5/128'},
                       {'url': 'https://api.openai-compatible.example.co.uk/v1/chat/completions'},
                       {'credentialSecret': 'ai-sdlc-model-upstream-credential'}):
            with self.subTest(change=change):
                document = dict(HTTPS, **change)
                self.assertEqual(upgrade.validate_upstream(document), document)
        # The gateway values carry the document unchanged (no CIDR invented).
        self.assertEqual(upgrade.gateway_values(HTTPS)['upstream']['cidr'], '')

    def test_https_refuses_other_ports_hosts_and_url_parts(self):
        long_label = 'a' * 64
        for change in ({'port': 8443}, {'url': 'https://models.example.com:8443/v1/chat/completions', 'port': 8443},
                       {'url': 'https://models.example.com:8443/v1/chat/completions'},
                       {'url': 'https://models.example.com:444/v1/chat/completions'},
                       {'port': True}, {'port': 443.0},
                       {'url': 'https://10.89.0.1/v1/chat/completions'}, {'url': 'https://[fd00::5]/v1/chat/completions'},
                       {'url': 'https://localhost/v1/chat/completions'}, {'url': 'https://Models.Example.com/v1/chat/completions'},
                       {'url': 'https://models.example.com./v1/chat/completions'},
                       {'url': 'https://models.example.123/v1/chat/completions'},
                       {'url': 'https://models_x.example.com/v1/chat/completions'},
                       {'url': 'https://-models.example.com/v1/chat/completions'},
                       {'url': 'https://' + long_label + '.example.com/v1/chat/completions'},
                       {'url': 'https://' + 'a.' * 126 + 'com/v1/chat/completions'},
                       {'url': 'https://user:pass@models.example.com/v1/chat/completions'},
                       {'url': 'https://user@models.example.com/v1/chat/completions'},
                       {'url': 'https://@models.example.com/v1/chat/completions'},
                       {'url': 'https://models.example.com/v1/chat/completions?key=x'},
                       {'url': 'https://models.example.com/v1/chat/completions?'},
                       {'url': 'https://models.example.com/v1/chat/completions#x'},
                       {'url': 'https://models.example.com/v1'}, {'url': 'https://models.example.com/v1/chat/completions/'},
                       {'url': 'https:///v1/chat/completions'}, {'url': 'HTTPS://models.example.com/v1/chat/completions'},
                       {'url': None}, {'url': 'https://models.example.com/v1/chat/completions' + '/x' * 300},
                       {'cidr': '8.8.8.8/32'}, {'cidr': '10.89.0.0/24'}, {'cidr': '10.89.0.1/24'}, {'cidr': '100.64.0.1/32'},
                       {'cidr': '127.0.0.1/32'}, {'cidr': '169.254.0.0/16'}, {'cidr': '169.254.1.1/32'},
                       {'cidr': 'fe80::1/128'}, {'cidr': '2001:db8::1/128'}, {'cidr': 'models.example.com'}, {'cidr': None},
                       {'seconds': 571}, {'credentialSecret': 'Bad_Name'}):
            with self.subTest(change=change), self.assertRaises(ValueError):
                upgrade.validate_upstream(dict(HTTPS, **change))

    def test_spaces_and_control_characters_are_refused_in_both_forms(self):
        # urlsplit drops tab, CR and LF, so these would otherwise validate
        # while the raw string reached the chart and the gateway.
        for base in (HTTPS, GOOD):
            for char in ('\t', '\r', '\n', ' ', '\x00', '\x1f'):
                for at in (len('https://'), len(base['url']) - 3, len(base['url'])):
                    url = base['url'][:at] + char + base['url'][at:]
                    with self.subTest(url=url), self.assertRaisesRegex(ValueError, 'control characters'):
                        upgrade.validate_upstream(dict(base, url=url))
        self.assertEqual(upgrade.validate_upstream(dict(GOOD)), GOOD)

    def test_plain_http_to_a_dns_name_is_refused(self):
        for url, port in (('http://models.example.com:443/v1/chat/completions', 443),
                          ('http://models.example.com:8080/v1/chat/completions', 8080)):
            for cidr in ('', '10.89.0.1/32'):
                with self.subTest(url=url, cidr=cidr), self.assertRaisesRegex(ValueError, 'use https'):
                    upgrade.validate_upstream(dict(GOOD, url=url, cidr=cidr, port=port))
        with self.assertRaises(ValueError):
            upgrade.validate_upstream(dict(GOOD, url='http://models.example.com/v1/chat/completions', cidr='', port=80))


class ServiceCredential(unittest.TestCase):
    def test_optional_bearer_secret_is_validated_without_reading_its_value(self):
        maas = dict(GOOD, credentialSecret='ai-sdlc-local-maas', directAnswers=False)
        self.assertEqual(upgrade.gateway_values(maas)['upstream']['credentialSecret'], 'ai-sdlc-local-maas')
        for bad in ('Bad_Name', 1, None):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                upgrade.validate_upstream(dict(maas, credentialSecret=bad))
        with self.assertRaises(ValueError):
            upgrade.validate_upstream(dict(maas, adapter='claude-cli'))
        calls = []
        upgrade.credential_secret(lambda name, ns: calls.append((name, ns)) or ('Opaque', ['credential']), maas)
        self.assertEqual(calls, [('ai-sdlc-local-maas', 'ai-sdlc-runtime')])
        for observed in (None, ('Opaque', []), ('Opaque', ['credential', 'extra']), ('kubernetes.io/tls', ['credential'])):
            with self.subTest(observed=observed), self.assertRaises(ValueError):
                upgrade.credential_secret(lambda name, ns: observed, maas)
        config = Mock(kubectl=['kubectl'])
        config.base_run.return_value = Mock(stdout=b'Opaque credential')
        self.assertEqual(upgrade.secret_keys(config)('s', 'ns'), ('Opaque', ['credential']))
        argv = config.base_run.call_args[0][0]
        self.assertTrue(argv[-1].startswith('go-template=') and '-o' in argv and 'ns' in argv)
        upgrade.credential_secret(lambda *a: self.fail('read without a secret'), dict(GOOD))


class Targets(unittest.TestCase):
    def source(self):
        candidate = {'profile': {'maxRepairs': 1, 'maxSeconds': 600, 'maxSteps': 24, 'maxTokens': 4096},
                     'placement': {'WorkerImage': 'w0', 'MailboxImage': 'm0', 'Namespace': 'n'}}
        review = {'profile': {'maxSeconds': 180, 'maxSteps': 8, 'maxTokens': 4096}, 'workerImage': 'w0', 'mailboxImage': 'm0'}
        values = {'components': {k: {'digest': DIGEST('a')} for k in upgrade.repair_targets.COMPONENTS},
                  'migrator': {'digest': DIGEST('a')}, 'verifier': {'digest': DIGEST('a')},
                  'build': {'digest': DIGEST('a'), 'configJSON': '{"profile": {}}'},
                  'release': {'digest': DIGEST('a'), 'targetJSON': json.dumps({'tlsCA': 'CA'}), 'browserProfileJSON': '{}'},
                  'provenance': {'trustJSON': '{}'}, 'intake': {'paused': False},
                  'candidate': {'configJSON': json.dumps(candidate)}, 'review': {'configJSON': json.dumps(review)}}
        return {'values': values, 'documents': DOCS, 'externalRuntime': {},
                'images': {'components': {k: {'digest': DIGEST('a')} for k in upgrade.repair_targets.COMPONENTS},
                           'migrator': {'digest': DIGEST('a')}}}

    def run_targets(self, source=None, upstream=GOOD, approvals=APPROVALS, render_target=lambda v: copy.deepcopy(DOCS)):
        source = source or self.source()
        with patch.object(upgrade.repair_targets, 'validate_provenance'), \
                patch.object(upgrade.repair_targets, 'validate_release'), \
                patch.object(upgrade.repair_targets, 'rotated_profile', return_value='{"renewed": true}'), \
                patch.object(upgrade, 'pause_values', side_effect=lambda v, c: copy.deepcopy(v)), \
                patch.object(upgrade.initial_activation, 'phase_values', side_effect=lambda v, p, c: copy.deepcopy(v)), \
                patch.object(upgrade.prepared_resources, 'documents', return_value={'d': 1}):
            return upgrade.targets(source, {'images': IMAGES}, dict(upstream), approvals,
                                   lambda v: copy.deepcopy(DOCS), render_target, Mock(), 1.0, 'uid')

    def test_closed_delta_sets_gateway_windows_images_and_renewed_approvals(self):
        active = self.run_targets()['active']['values']
        candidate = json.loads(active['candidate']['configJSON'])
        review = json.loads(active['review']['configJSON'])
        worker = upgrade.install_images.REGISTRY + '@' + DIGEST('b')
        self.assertEqual(candidate['profile']['callSeconds'], 330)
        self.assertEqual(candidate['placement'], {'WorkerImage': worker, 'MailboxImage': worker, 'Namespace': 'n'})
        self.assertEqual((review['profile']['callSeconds'], review['workerImage'], review['mailboxImage']), (170, worker, worker))
        self.assertEqual(active['modelGateway']['adapter'], 'openai')
        self.assertEqual(json.loads(active['provenance']['trustJSON']), APPROVALS['provenance'])
        self.assertEqual(active['release']['browserProfileJSON'], '{"renewed": true}')
        self.assertEqual(active['verifier']['digest'], DIGEST('b'))
        self.assertEqual(active['intake'], {'paused': False})

    def test_the_review_tool_allowlist_is_inherited_as_recorded(self):
        # The switch changes only the gateway values and windows: the review
        # tool allowlist stays as recorded (absent on older installations).
        for recorded in (None, True):
            source = self.source()
            if recorded is not None:
                source['values']['review']['narrowModelTools'] = recorded
            active = self.run_targets(source)['active']['values']
            self.assertEqual(active['review'].get('narrowModelTools'), recorded)
            self.assertNotIn('tools', active['modelGateway'])

    def test_the_source_credential_is_inherited_as_recorded(self):
        # Installations recorded without the source read credential never
        # gain it; those recorded with it keep it.
        for recorded in (None, True):
            source = self.source()
            source['values']['verifier'].pop('sourceCredential', None)
            if recorded is not None:
                source['values']['verifier']['sourceCredential'] = recorded
            active = self.run_targets(source)['active']['values']
            self.assertEqual(active['verifier'].get('sourceCredential'), recorded)

    def test_the_readiness_probe_timeout_is_inherited_as_recorded(self):
        for recorded in (None, 5):
            source = self.source()
            if recorded is not None:
                source['values']['probes'] = {'readinessTimeoutSeconds': recorded}
            active = self.run_targets(source)['active']['values']
            self.assertEqual(active.get('probes'), source['values'].get('probes'))

    def test_a_recorded_generation_budget_is_inherited_unchanged(self):
        source = self.source()
        candidate = json.loads(source['values']['candidate']['configJSON'])
        candidate['profile'].update(maxSeconds=900, maxSteps=32)
        source['values']['candidate']['configJSON'] = json.dumps(candidate)
        profile = json.loads(self.run_targets(source)['active']['values']['candidate']['configJSON'])['profile']
        self.assertEqual((profile['maxSeconds'], profile['maxSteps'], profile['callSeconds']), (900, 32, 330))

    def test_a_recorded_tool_budget_must_keep_room_under_the_new_call_window(self):
        # The live shape: a 600 s window in 900 s leaves 300 s for one tool
        # call (tool + one window); the upgraded profile still parses in Go.
        upstream = dict(GOOD, seconds=300, callSeconds=600)
        for seconds, allowed in ((300, True), (301, False)):
            source = self.source()
            candidate = json.loads(source['values']['candidate']['configJSON'])
            candidate['profile'].update(maxSeconds=900, tools={'calls': 4, 'seconds': seconds})
            source['values']['candidate']['configJSON'] = json.dumps(candidate)
            with self.subTest(seconds=seconds):
                if allowed:
                    profile = json.loads(self.run_targets(source, upstream=upstream)['active']['values']['candidate']['configJSON'])['profile']
                    self.assertEqual((profile['tools'], profile['callSeconds'], profile['maxSeconds']),
                                     ({'calls': 4, 'seconds': 300}, 600, 900))
                else:
                    with self.assertRaisesRegex(ValueError, 'leaves no room for the model'):
                        self.run_targets(source, upstream=upstream)

    def test_a_recorded_answer_bound_is_inherited_and_sizes_the_benchmark(self):
        self.assertEqual(self.run_targets()['active']['values']['modelGateway']['benchmark']['completionTokens'], 4096)
        source = self.source()
        candidate = json.loads(source['values']['candidate']['configJSON'])
        candidate['profile']['maxTokens'] = 8192
        source['values']['candidate']['configJSON'] = json.dumps(candidate)
        active = self.run_targets(source)['active']['values']
        self.assertEqual(json.loads(active['candidate']['configJSON'])['profile']['maxTokens'], 8192)
        self.assertEqual(active['modelGateway']['benchmark'], {'promptTokens': 16384, 'completionTokens': 8192})
        for bad in (None, 2048, 8193, True, '4096'):
            candidate['profile']['maxTokens'] = bad
            source['values']['candidate']['configJSON'] = json.dumps(candidate)
            with self.subTest(maxTokens=bad), self.assertRaisesRegex(ValueError, 'answer-token bound'):
                self.run_targets(source)

    def test_target_chart_must_render_the_unchanged_installation_identically(self):
        with self.assertRaisesRegex(ValueError, 'identically'):
            self.run_targets(render_target=lambda v: ['changed'])

    def test_existing_upstream_windows_rotation_and_missing_approvals_are_refused(self):
        source = self.source()
        source['values']['modelGateway'] = {'adapter': 'openai'}
        with self.assertRaisesRegex(ValueError, 'already'):
            self.run_targets(source)
        source = self.source()
        candidate = json.loads(source['values']['candidate']['configJSON'])
        candidate['profile']['callSeconds'] = 60
        source['values']['candidate']['configJSON'] = json.dumps(candidate)
        with self.assertRaisesRegex(ValueError, 'call window'):
            self.run_targets(source)
        with self.assertRaisesRegex(ValueError, 'rotate'):
            self.run_targets(approvals={'provenance': {}, 'release': {'tlsCA': 'OTHER'}})
        with self.assertRaisesRegex(ValueError, 'approval'):
            self.run_targets(approvals={'provenance': {}})


class History(unittest.TestCase):
    def test_completed_history_is_admitted_and_only_in_flight_work_blocks(self):
        database = Mock()
        database.sql.return_value = 'f\n'
        upgrade.in_flight(database)
        query = database.sql.call_args[0][0]
        for table in ('execution_requests', 'model_calls', 'review_runs', 'review_model_calls', 'verification_effects',
                      'repair_model_budgets', 'response_handed_off_at'):
            self.assertIn(table, query)
        for history in ('review_feedback', 'execution_repairs', 'deployment_browser'):
            self.assertNotIn(history, query)
        database.sql.return_value = 't\n'
        with self.assertRaisesRegex(ValueError, 'In-flight'):
            upgrade.in_flight(database)
        database.sql.side_effect = RuntimeError('unavailable')
        with self.assertRaises(RuntimeError):
            upgrade.in_flight(database)

    def test_in_flight_work_is_refused_before_the_journal_exists(self):
        item = object.__new__(upgrade.ModelUpstreamUpgrade)
        item.record, item.selection, item.upstream = None, {'images': IMAGES}, dict(GOOD)
        item.approvals = APPROVALS
        item.observe, item.save = Mock(), Mock()
        item.source_browser = Mock()
        item.source_browser.describe.return_value = Targets().source()
        item.source_browser.record = {'resourceUIDs': {'d': 1}}
        item.config, item.helper, item.source_render = Mock(), 'h', Mock(return_value=['doc'])
        item.config.render.return_value = ['doc']
        database = Mock()
        database.sql.return_value = 't\n'
        item.database = Mock(return_value=database)
        item.config.read.side_effect = lambda kind, name, ns: (
            {'immutable': True, 'data': {'ca.crt': 'CA'}, 'metadata': {'uid': 'u'}} if name == 'approved-console-ca'
            else {'data': {'ca.crt': 'CA'}})
        with patch.object(upgrade, 'targets', return_value={}), \
                patch.object(upgrade.build_runtime_install, 'component_call', return_value={
                    'version': 'ai-sdlc.provenance-installation/v1', 'trust': APPROVALS['provenance'], 'trustSHA256': 'x',
                    'profileSHA256': 'y', 'verifierImage': upgrade.install_images.REGISTRY + '@' + DIGEST('b')}), \
                self.assertRaisesRegex(ValueError, 'In-flight'):
            item.begin()
        item.save.assert_not_called()

    def test_first_pause_adopts_the_fenced_snapshot_when_queued_work_progressed(self):
        item = object.__new__(upgrade.ModelUpstreamUpgrade)
        item.record = {'completed': 'source', 'pause': None, 'backup': None, 'transition': None, 'recoveryPause': None,
                       'sourceProof': {'review_runs': {'rows': 1}, 'work_items': {'rows': 1}}}
        item.observe, item.original_database_authority = Mock(), Mock()
        progressed = {'review_runs': {'rows': 2}, 'work_items': {'rows': 1}}
        item.snapshot = Mock(return_value=progressed)
        self.assertEqual(item.capture_first_pause(Mock()), progressed)
        item.snapshot.return_value = {'review_runs': {'rows': 2}}
        with self.assertRaisesRegex(ValueError, 'inventory'):
            item.capture_first_pause(Mock())
        item.record['fencedSourceProof'] = progressed
        with self.assertRaisesRegex(ValueError, 'untouched'):
            item.capture_first_pause(Mock())

    def test_approval_renewal_binds_the_repair_recorded_release_identities(self):
        recorded = {'tlsSecretUID': {'uid': 'u', 'sha256': 'rotated'}}
        item = Mock()
        item.source_browser.record = {'releaseIdentities': recorded}
        with patch.object(upgrade.RepairApprovalPreflight, '__init__', lambda self, u, capture_browser=False:
                          setattr(self, 'original', {'sources': {'release-original-identities': {'tlsSecretUID': {'uid': 'u', 'sha256': 'initial'}}}})):
            preflight = upgrade.UpstreamApprovalPreflight(item, capture_browser=True)
        self.assertEqual(preflight.original['sources']['release-original-identities'], recorded)

    def test_rollout_convergence_allows_the_gateway_benchmark(self):
        import diagnostic_runtime_upgrade
        import inspect
        self.assertEqual(inspect.signature(diagnostic_runtime_upgrade.advance).parameters['converge_seconds'].default, 120)
        self.assertEqual(upgrade.CONVERGE_SECONDS, 300)
        self.assertIn('converge_seconds=CONVERGE_SECONDS', inspect.getsource(upgrade.ModelUpstreamUpgrade.run))

    def test_rows_must_match_until_backup_then_only_authority(self):
        item = object.__new__(upgrade.ModelUpstreamUpgrade)
        proof = {'@schema': 's', '@roles': 'r', '@membership': 'm', '@role-settings': 'x', 'schema_migrations': 'c',
                 'execution_requests': {'rows': 1}}
        item.record = {'completed': 'paused', 'sourceRoleIdentities': {'a': 1}, 'fencedSourceProof': proof, 'sourceProof': {}}
        item.catalog = [{'filename': 'f'}]
        database = Mock()
        database.sql.return_value = '["f"]'
        progressed = dict(proof, execution_requests={'rows': 2})
        database.snapshot.return_value = progressed
        item.snapshot = Mock(return_value=progressed)
        with patch.object(upgrade.compatibility, 'Compatibility') as compat:
            compat.return_value.roles.return_value = {'a': 1}
            with self.assertRaisesRegex(ValueError, 'history'):
                item.retained(database)
            for phase in ('ready', 'staged', 'warming', 'armed'):
                item.record['completed'] = phase
                item.retained(database)
            database.snapshot.return_value = dict(progressed, **{'@roles': 'changed'})
            with self.assertRaisesRegex(ValueError, 'authority'):
                item.retained(database)
            database.snapshot.return_value = progressed
            compat.return_value.roles.return_value = {'a': 2}
            with self.assertRaisesRegex(ValueError, 'authority'):
                item.retained(database)

    def test_the_switch_uses_the_configuration_fence(self):
        item = object.__new__(upgrade.ModelUpstreamUpgrade)
        item.config, item.helper, item.catalog, item.record = Mock(provider='podman'), 'h', [], {'expiresAt': 1}
        with patch.object(upgrade, 'Fence') as fence:
            item.fence('c', 1)
        self.assertEqual(fence.call_args.kwargs, {'expires_at': 1, 'configuration': True})

    def test_gateway_values_select_the_openai_adapter_with_bounded_benchmark(self):
        values = upgrade.gateway_values(dict(GOOD))
        self.assertEqual(values['adapter'], 'openai')
        self.assertEqual(values['upstream']['credentialSecret'], '')
        self.assertTrue(values['upstream']['directAnswers'])
        self.assertEqual(values['benchmark'], {'promptTokens': 16384, 'completionTokens': 4096})
        self.assertEqual(values['reviewBenchmark'], {'promptTokens': 16384, 'completionTokens': 1024})
        self.assertEqual(upgrade.gateway_values(dict(GOOD), 8192)['benchmark'], {'promptTokens': 16384, 'completionTokens': 8192})
        for bad in (4095, 8193, True, '8192', None):
            with self.subTest(tokens=bad), self.assertRaises(ValueError):
                upgrade.gateway_values(dict(GOOD), bad)


class Guards(unittest.TestCase):
    def test_begin_requires_publication_and_document_before_any_effect(self):
        for selection, document, approvals in ((None, GOOD, APPROVALS), ({'images': {}}, None, APPROVALS), ({'images': {}}, GOOD, None)):
            item = object.__new__(upgrade.ModelUpstreamUpgrade)
            item.record, item.selection, item.upstream, item.approvals = None, selection, document, approvals
            item.observe, item.save = Mock(), Mock()
            with self.subTest(selection=selection), self.assertRaises(ValueError):
                item.begin()
            item.observe.assert_not_called()
            item.save.assert_not_called()

    def test_cli_accepts_only_the_upstream_document(self):
        for argv in (['model-upstream', '--cluster', 'c', '--model-upstream', 'u'],
                     ['model-upstream', '--cluster', 'c', '--model-upstream', 'u', '--provenance-trust', 'p'],
                     ['model-upstream', '--cluster', 'c', '--provenance-trust', 'p', '--release-target', 'r'],
                     ['model-upstream-status', '--cluster', 'c', '--model-upstream', 'u'],
                     ['model-upstream-status', '--cluster', 'c', '--provenance-trust', 'p'],
                     ['review-repair', '--cluster', 'c', '--provenance-trust', 'p', '--release-target', 'r', '--model-upstream', 'u']):
            with self.subTest(argv=argv), patch.object(runtime_upgrade_pause.platform, 'lock_state') as lock, \
                    self.assertRaises(ValueError):
                runtime_upgrade_pause.main(argv)
            lock.assert_not_called()


if __name__ == '__main__':
    unittest.main()


class BackupRetry(unittest.TestCase):
    def test_a_capture_that_never_exported_restarts_and_partial_files_refuse(self):
        import tempfile, pathlib
        root = pathlib.Path(tempfile.mkdtemp())
        item = object.__new__(upgrade.ModelUpstreamUpgrade)
        item.directory = root / 'backup'
        item.directory.mkdir()
        item.record = {'expiresAt': 9e12, 'backup': {'phase': 'capturing', 'archives': {}, 'retainedData': {}}}
        item.save = Mock()
        with patch.object(upgrade.ToolBudgetUpgrade, 'backup', return_value='restarted') as base:
            self.assertEqual(item.backup(), 'restarted')
        self.assertIsNone(item.record['backup'])
        self.assertFalse(item.directory.exists())
        item.directory.mkdir()
        (item.directory / 'partial').write_text('x')
        item.record = {'expiresAt': 9e12, 'backup': {'phase': 'capturing', 'archives': {}, 'retainedData': {}}}
        with patch.object(upgrade.ToolBudgetUpgrade, 'backup', side_effect=ValueError('incomplete')) as base:
            with self.assertRaisesRegex(ValueError, 'incomplete'):
                item.backup()
        self.assertEqual(item.record['backup']['phase'], 'capturing')
