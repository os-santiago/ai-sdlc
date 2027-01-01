"""The repository allowlist command and its use by rotations (#1757). Split
from test_install_repository_rotate.py (#1757 S8b) so the installer unit
shards keep their headroom; it shares that module's stubbed cluster harness
(AllowlistHarness)."""
import base64
import contextlib
import io
import json
from pathlib import Path
import sys
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import install
import install_repository_allowlist as allowlist_command
import install_repository_drain as repository_drain
import install_repository_rotate as rotation
import project_install

sys.path.insert(0, str(Path(__file__).resolve().parent / 'evaluation'))
import eval_repos  # noqa: E402,F401
# Test classes by module only: a class imported by name would run twice.
import test_install_repository_rotate as rotate_tests  # noqa: E402
from test_install_repository_rotate import (  # noqa: E402
    AllowlistHarness,
    ENVIRONMENT,
    HOME,
    HOME_MANIFEST,
    OTHER,
    ROOT,
    TARGET,
    UID,
    allowlist_document,
    allowlist_entry,
    local_home,
    policy)


class AllowlistCommandTests(AllowlistHarness):
    """./install.sh repository allowlist: the plan is read-only, the change
    is one recorded revision, and every refusal changes nothing."""

    def test_add_plans_read_only_then_records_one_attributed_revision(self):
        before = self.cluster()
        planned = self.change(show_plan=True)
        self.assertEqual(planned['confirm'], rotation.digest(planned['plan']))
        self.assertEqual(self.change(show_plan=True), planned, 'the plan is deterministic')
        after = self.cluster()
        self.assertEqual({k: v for k, v in after.items() if k != 'log'}, {k: v for k, v in before.items() if k != 'log'})
        self.assertEqual({call[-1] for call in after['log'] if call[0] == 'podman'},
                         {'inspect-repository-allowlist', 'inspect-repository-home'})
        plan = planned['plan']
        self.assertEqual((plan['action'], plan['repository'], plan['actor'], plan['revision']), ('add', OTHER, 'gh:operator', 1))
        self.assertEqual(plan['head'], {'revision': 0, 'digest': rotation.ALLOWLIST_GENESIS})
        self.assertEqual(plan['entry'], allowlist_entry(OTHER, self.other_sha()))
        result = self.change(confirm=planned['confirm'])
        self.assertEqual(result, {'version': allowlist_command.REPORT_VERSION, 'action': 'add', 'repository': OTHER,
                                  'revision': 1, 'digest': plan['documentSHA256'],
                                  'previousDigest': rotation.ALLOWLIST_GENESIS})
        revision, = self.revisions()
        self.assertEqual(json.loads(revision['document']), allowlist_document(allowlist_entry(OTHER, self.other_sha())))
        self.assertEqual(revision['document'], rotation.canonical(plan['document']).decode())
        self.assertEqual((revision['actor'], revision['reason']), ('gh:operator', 'allow rest-fights'))
        self.assertEqual([call[-1] for call in self.cluster()['log'] if call[0] == 'podman'].count(
            'record-repository-allowlist'), 1)
        self.assert_no_sentinel()

    def test_a_second_add_and_a_remove_chain_on_the_head(self):
        self.confirmed_change()
        second = 'os-santiago/rest-villains'
        self.push[second] = True
        manifest = self.root / 'villains.project.json'
        manifest.write_text(json.dumps(eval_repos.fill(eval_repos.load_template('go'), second)))
        self.confirmed_change(target=second, manifest=manifest)
        removed = self.confirmed_change(action='remove', reason='done with rest-fights')
        first, middle, last = self.revisions()
        self.assertEqual((middle['previousDigest'], last['previousDigest']), (first['digest'], middle['digest']))
        self.assertEqual([e['repository'] for e in json.loads(middle['document'])['entries']], [OTHER, second])
        self.assertEqual([e['repository'] for e in json.loads(last['document'])['entries']], [second])
        self.assertEqual((removed['revision'], removed['previousDigest']), (3, middle['digest']))

    def test_a_new_manifest_replaces_the_pin(self):
        self.confirmed_change()
        manifest = json.loads(self.other_manifest.read_text())
        manifest['verification']['timeoutSeconds'] += 1
        changed = self.root / 'other2.project.json'
        changed.write_text(json.dumps(manifest))
        sha = rotation.manifest_digest(project_install.load(changed, OTHER))
        self.assertNotEqual(sha, self.other_sha())
        self.confirmed_change(manifest=changed)
        entries = json.loads(self.revisions()[-1]['document'])['entries']
        self.assertEqual(entries, [allowlist_entry(OTHER, sha)])
        self.assert_change_refused('already allowlisted', manifest=changed)

    def test_add_refusals_change_nothing(self):
        wrong = self.root / 'wrong.project.json'
        wrong.write_text(json.dumps(eval_repos.fill(eval_repos.load_template('go'), 'os-santiago/elsewhere')))
        for pattern, kwargs in (
                ('built-in reference', {'target': 'os-santiago/homedir'}),
                ('already allowed by the built-in default', {'target': TARGET, 'manifest': self.manifest}),
                ('already allowed by the built-in default', {'target': HOME, 'manifest': HOME_MANIFEST}),
                ('Invalid repository', {'target': 'Os-Santiago/Rest-Fights'}),
                ('Invalid repository', {'target': 'os-santiago/*'}),
                ('Invalid repository', {'target': 'os-santiago'}),
                ('--reason', {'reason': ''}),
                ('--reason', {'reason': 'line\nbreak'}),
                ('needs --project-manifest', {'manifest': None, 'action': 'add', 'target': OTHER}),
                ('delivery section', {'grant_delivery': True}),
                ('', {'manifest': wrong})):
            with self.subTest(pattern=pattern, kwargs=kwargs):
                if kwargs.get('manifest', 1) is None:
                    with self.assertRaisesRegex(rotation.Refused, pattern):
                        allowlist_command.plan(self.adapter(), 'add', OTHER, None, False, 'r')
                    continue
                self.assert_change_refused(pattern, **kwargs)
        self.assertEqual(self.revisions(), [])

    def test_the_account_must_write_the_target_and_be_the_ambient_gh_account(self):
        self.push[OTHER] = False
        self.assert_change_refused('write access')
        self.push[OTHER] = True
        self.update(lambda c: c['github'].update(user={'id': 8, 'login': 'other'}))
        self.assert_change_refused('gh CLI acts as another account')
        self.update(lambda c: c['github'].update(user={'id': 7, 'login': 'operator'}))

        def no_credentials(cluster):
            for name in rotation.CREDENTIALS:
                del cluster['secrets'][name]
        self.update(no_credentials)
        self.assert_change_refused('no GitHub credentials')
        self.assertEqual(self.revisions(), [])

    def test_a_delivery_grant_digests_the_delivery_options(self):
        self.config = local_home(delivery=True)
        manifest = json.loads(HOME_MANIFEST.read_text())
        manifest['repository'] = OTHER
        delivering = self.root / 'delivering.project.json'
        delivering.write_text(json.dumps(manifest))
        sha = rotation.manifest_digest(project_install.load(delivering, OTHER))
        self.assertTrue(project_install.has_delivery(project_install.load(delivering, OTHER)))
        self.confirmed_change(manifest=delivering, grant_delivery=True)
        entry, = json.loads(self.revisions()[-1]['document'])['entries']
        self.assertEqual(entry, allowlist_entry(OTHER, sha, {
            'environment': ENVIRONMENT, 'optionsSHA256': allowlist_command.delivery_options_digest(self.flags())}))
        # Without delivery configured there is nothing to grant.
        self.config = local_home()
        with self.assertRaisesRegex(rotation.Refused, 'delivery enabled'):
            allowlist_command.delivery_options_digest(self.flags())

    def test_delivery_options_digest_reads_path_contents(self):
        images = self.root / 'delivery-images.json'
        images.write_text('{"a":1}')
        first = allowlist_command.delivery_options_digest({'--delivery': True, '--delivery-images': images})
        images.write_text('{"a":2}')
        self.assertNotEqual(first, allowlist_command.delivery_options_digest({'--delivery': True, '--delivery-images': images}))
        with self.assertRaisesRegex(rotation.Refused, 'cannot be read'):
            allowlist_command.delivery_options_digest({'--delivery': True, '--delivery-images': self.root / 'missing'})

    def test_remove_refusals(self):
        self.assert_change_refused('not in the repository allowlist', action='remove')
        self.confirmed_change()
        self.assert_change_refused('takes no --project-manifest', action='remove', manifest=self.other_manifest)

    def test_the_served_repository_is_never_removed(self):
        self.confirmed_change()
        self.assert_rotated_to_other(self.confirmed(target=OTHER, manifest=self.other_manifest))
        self.assert_change_refused('serves ' + OTHER, action='remove')

    def assert_rotated_to_other(self, result):
        self.assertEqual(result['target'], OTHER)
        live = json.loads(self.cluster()['configmaps']['ai-sdlc-authority']['data']['policy.json'])
        self.assertEqual(live['repository'], OTHER)

    def test_the_command_holds_the_rotation_lock_and_refuses_an_interrupted_rotation(self):
        with rotation.rotation_lock(self.state):
            with self.assertRaisesRegex(rotation.Refused, 'is running'):
                self.change(show_plan=True)
        self.update(lambda c: c['database']['busy'].update({HOME: {'executions': 1}}))
        token = self.planned(timeout=1)['confirm']
        with self.assertRaises(repository_drain.DrainTimeout):
            self.run_rotation(confirm=token, timeout=1)
        self.assert_change_refused('rotation is interrupted')

    def test_plan_and_confirm_are_exclusive_and_the_token_binds_the_head(self):
        with self.assertRaisesRegex(rotation.Refused, 'read-only'):
            self.change(show_plan=True, confirm='f' * 64)
        with self.assertRaisesRegex(rotation.Refused, '--plan'):
            self.change()
        token = self.change(show_plan=True)['confirm']
        self.record(allowlist_document())  # another revision meanwhile
        with self.assertRaisesRegex(rotation.Refused, 'does not match the current plan'):
            self.change(confirm=token)
        self.assertEqual(len(self.revisions()), 1)

    def test_a_stale_chain_at_record_is_allowlist_changed(self):
        planned = self.change(show_plan=True)['plan']
        self.record(allowlist_document())
        with self.assertRaises(rotation.AllowlistRefused) as refused:
            allowlist_command.record(self.adapter(), planned)
        self.assertEqual(refused.exception.reason, rotation.ALLOWLIST_CHANGED)
        self.assertEqual(len(self.revisions()), 1)

    def test_a_busy_maintenance_lock_is_retried_after_reading_the_head(self):
        self.update(lambda c: c['database'].update(allowlistBusy=2))
        result = self.confirmed_change()
        self.assertEqual(result['revision'], 1)
        self.assertEqual(self.sleeps, [allowlist_command.RECORD_RETRY_SECONDS] * 2)
        self.assertEqual(len(self.revisions()), 1)

    def test_a_lock_that_stays_busy_is_refused_bounded(self):
        self.update(lambda c: c['database'].update(allowlistBusy=allowlist_command.RECORD_ATTEMPTS))
        with self.assertRaisesRegex(rotation.Refused, 'stayed busy'):
            self.confirmed_change()
        self.assertEqual(self.revisions(), [])
        self.assertEqual(len(self.sleeps), allowlist_command.RECORD_ATTEMPTS - 1)

    def busy_record_racing(self, concurrent):
        """record() with the maintenance lock busy once, while concurrent()
        lands another revision: the record calls it sends."""
        self.update(lambda c: c['database'].update(allowlistBusy=1))
        original, sent = rotation.migrator, []

        def racing(adapter, operation, payload):
            if operation != 'record-repository-allowlist':
                return original(adapter, operation, payload)
            sent.append(payload['previousDigest'])
            try:
                return original(adapter, operation, payload)
            finally:
                if len(sent) == 1:
                    concurrent()  # another revision lands while the lock is busy
        return racing, sent

    def test_a_busy_retry_that_finds_another_head_refuses_and_writes_nothing(self):
        # Security audit F1 on #1762: a concurrent --remove Z must never be
        # undone by a retry of a plan that still held Z.
        zombie = 'os-santiago/removed-elsewhere'
        self.record(allowlist_document(allowlist_entry(zombie, 'c' * 64)))
        planned = self.change(show_plan=True)['plan']
        self.assertEqual([entry['repository'] for entry in planned['document']['entries']], [zombie, OTHER])
        removal = allowlist_document()
        racing, sent = self.busy_record_racing(lambda: self.record(removal))
        with patch.object(rotation, 'migrator', racing), self.assertRaises(rotation.Refused) as refused:
            allowlist_command.record(self.adapter(), planned, {'sleep': self.sleeps.append})
        self.assertEqual(getattr(refused.exception, 'reason', None), rotation.ALLOWLIST_CHANGED, str(refused.exception))
        # One record only, on the planned head: the moved head is never retried
        # (neither on the plan's head nor rebased onto the new one).
        self.assertEqual(sent, [planned['head']['digest']])
        self.assertEqual(self.sleeps, [])
        revisions = self.revisions()
        self.assertEqual(len(revisions), 2)
        self.assertEqual(json.loads(revisions[-1]['document']), removal, 'the concurrent removal stands')

    def test_a_failed_record_whose_head_cannot_be_read_reports_an_unknown_outcome(self):
        planned = self.change(show_plan=True)['plan']
        racing, sent = self.busy_record_racing(
            lambda: self.update(lambda c: c['database'].update(allowlistFail='invalid-chain')))
        with patch.object(rotation, 'migrator', racing), \
                self.assertRaisesRegex(rotation.AllowlistRefused, r'outcome is unknown; check it with --show') as refused:
            allowlist_command.record(self.adapter(), planned, {'sleep': self.sleeps.append})
        self.assertEqual(refused.exception.reason, rotation.ALLOWLIST_UNREADABLE)
        self.assertNotIn('nothing was', str(refused.exception))
        self.assertEqual(len(sent), 1)

    def test_a_lost_answer_is_recovered_from_the_head(self):
        self.update(lambda c: c['database'].update(allowlistLostAnswer=True))
        result = self.confirmed_change()
        self.assertEqual((result['revision'], result['recovered']), (1, True))
        self.assertEqual(len(self.revisions()), 1)

    def test_an_invalid_or_unsupported_chain_refuses_the_command(self):
        for failure in ('invalid-chain', 'unknown', 'maintenance-identity'):
            with self.subTest(failure=failure):
                self.update(lambda c: c['database'].update(allowlistFail=failure))
                with self.assertRaises(rotation.AllowlistRefused) as refused:
                    self.change(show_plan=True)
                self.assertEqual(refused.exception.reason, rotation.ALLOWLIST_UNREADABLE)
        self.assertEqual(self.revisions(), [])

    def test_a_chain_of_another_cluster_is_refused(self):
        self.record(allowlist_document(uid='11111111-2222-4333-8444-555555555555'))
        with self.assertRaises(rotation.AllowlistRefused) as refused:
            self.change(show_plan=True)
        self.assertEqual(refused.exception.reason, rotation.ALLOWLIST_OTHER_CLUSTER)

    def test_a_tampered_head_report_is_refused(self):
        self.allow_other()

        def tamper(cluster):
            revision = cluster['database']['allowlist'][-1]
            document = json.loads(revision['document'])
            document['entries'][0]['manifestSHA256'] = 'f' * 64
            revision['document'] = json.dumps(document, sort_keys=True, separators=(',', ':'))
        self.update(tamper)
        with self.assertRaises(rotation.AllowlistRefused) as refused:
            self.change(show_plan=True)
        self.assertEqual(refused.exception.reason, rotation.ALLOWLIST_UNREADABLE)

    def test_show_is_read_only(self):
        self.allow_other()
        before = self.cluster()
        shown = allowlist_command.show(self.adapter())
        self.assertEqual((shown['revision'], shown['entries'], shown['served']),
                         (1, [allowlist_entry(OTHER, self.other_sha())], HOME))
        self.assertEqual(shown['builtIn'], {'home': HOME, 'evaluation': 'os-santiago/ai-sdlc-eval-*'})
        after = self.cluster()
        self.assertEqual({k: v for k, v in after.items() if k != 'log'}, {k: v for k, v in before.items() if k != 'log'})

    def test_a_missing_home_record_after_a_rotation_is_refused_not_guessed(self):
        # home_of, as repository rotate: never the served repository instead.
        self.confirmed()
        (self.state / rotation.HOME).unlink()
        for attempt in (lambda: allowlist_command.show(self.adapter()), lambda: self.change(show_plan=True)):
            with self.assertRaisesRegex(rotation.Refused, 'home repository record is missing'):
                attempt()


class AllowlistRotationTests(AllowlistHarness):
    """Phase 0 consumption (#1757): repository rotate admits an allowlisted
    target pinned to its manifest, with named refusals before any intent."""

    def test_an_allowlisted_target_rotates_and_the_plan_records_the_entry(self):
        self.allow_other()
        planned = self.planned(target=OTHER, manifest=self.other_manifest)['plan']
        head = self.revisions()[-1]
        self.assertEqual(planned['allowlist'], {'revision': 1, 'digest': head['digest'],
                                                'entry': allowlist_entry(OTHER, self.other_sha())})
        # install() asserts Rotation.allows_scope accepts the entry.
        result = self.confirmed(target=OTHER, manifest=self.other_manifest)
        self.assertEqual(result['target'], OTHER)
        self.assert_no_sentinel()

    def test_a_rotation_between_built_in_repositories_never_reads_the_allowlist(self):
        # Nothing the allowlist holds can widen it: neither read nor rechecked.
        self.update(lambda c: c['database'].update(allowlistFail='invalid-chain'))
        self.assertIsNone(self.planned()['plan']['allowlist'])
        self.assert_rotated(self.confirmed())
        self.assertFalse([entry for entry in self.cluster()['log'] if 'inspect-repository-allowlist' in entry])

    def test_leaving_an_allowlisted_source_reads_the_allowlist(self):
        self.allow_other()
        self.confirmed(target=OTHER, manifest=self.other_manifest)
        head = self.revisions()[-1]
        # Out to a built-in evaluation repository: the source needs its entry.
        self.assertEqual(self.planned()['plan']['allowlist'], {'revision': 1, 'digest': head['digest'], 'entry': None})
        self.record(allowlist_document())
        with self.assertRaisesRegex(rotation.Refused, 'outside the rotation allowlist'):
            self.planned()

    def test_named_refusals_before_any_intent(self):
        self.assert_refused(rotation.NOT_ALLOWLISTED, target=OTHER, manifest=self.other_manifest)
        self.allow_other(manifest_sha256='a' * 64)
        self.assert_refused(rotation.ALLOWLIST_MANIFEST_DIFFERS, target=OTHER, manifest=self.other_manifest)
        self.record(allowlist_document(allowlist_entry(OTHER, self.other_sha()), uid='11111111-2222-4333-8444-555555555555'))
        self.assert_refused(rotation.ALLOWLIST_OTHER_CLUSTER, target=OTHER, manifest=self.other_manifest)
        self.update(lambda c: c['database'].update(allowlistFail='invalid-chain'))
        self.assert_refused(rotation.ALLOWLIST_UNREADABLE, target=OTHER, manifest=self.other_manifest)

    def test_an_entry_matches_case_insensitively(self):
        # The store admits mixed case; the rotation compares as GitHub does.
        self.record(allowlist_document(allowlist_entry('Os-Santiago/Rest-Fights', self.other_sha())))
        self.assertEqual(self.planned(target=OTHER, manifest=self.other_manifest)['plan']['allowlist']['entry']['repository'],
                         'Os-Santiago/Rest-Fights')

    def test_a_migrator_that_predates_the_allowlist_admits_only_built_in_targets(self):
        self.update(lambda c: c['database'].update(allowlistFail='unknown'))
        self.assertIsNone(self.planned()['plan']['allowlist'])
        self.assert_rotated(self.confirmed())
        self.setUp()
        self.update(lambda c: c['database'].update(allowlistFail='unknown'))
        self.allow_other()
        self.assert_refused(rotation.ALLOWLIST_UNREADABLE, target=OTHER, manifest=self.other_manifest)

    def change_during(self, phase):
        original = rotation.PHASE_FUNCTIONS[phase]

        def changing(adapter, intent, context):
            if not getattr(self, 'changed', False):
                self.changed = True
                self.record(allowlist_document())
            return original(adapter, intent, context)
        return patch.dict(rotation.PHASE_FUNCTIONS, {phase: changing})

    def test_an_allowlist_change_refuses_phase_0_and_resumes_once_restored(self):
        self.allow_other()
        planned_document = json.loads(self.revisions()[-1]['document'])
        token = self.planned(target=OTHER, manifest=self.other_manifest)['confirm']
        with self.change_during('validate'), self.assertRaises(rotation.AllowlistRefused) as refused:
            self.run_rotation(confirm=token, target=OTHER, manifest=self.other_manifest)
        self.assertEqual(refused.exception.reason, rotation.ALLOWLIST_CHANGED)
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'validate')
        # Recording the planned document again restores the planned head digest.
        self.record(planned_document)
        result = self.run_rotation(resume=True, confirm=token, target=OTHER, manifest=self.other_manifest)
        self.assertEqual(result['target'], OTHER)

    def test_an_allowlist_change_refuses_phase_3_before_any_credential_moves(self):
        self.allow_other()
        planned_document = json.loads(self.revisions()[-1]['document'])
        other = {'target': OTHER, 'manifest': self.other_manifest}
        token = self.planned(**other)['confirm']
        with self.change_during('drain'), self.assertRaises(rotation.AllowlistRefused) as refused:
            self.run_rotation(confirm=token, **other)
        self.assertEqual(refused.exception.reason, rotation.ALLOWLIST_CHANGED)
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'credentials')
        cluster = self.cluster()
        for name in rotation.CREDENTIALS:
            stored = json.loads(base64.b64decode(cluster['secrets'][name]['data']['credential.json']))
            self.assertEqual(stored['repository'], HOME, 'no credential moved')
        with self.assertRaisesRegex(rotation.AllowlistRefused, rotation.ALLOWLIST_CHANGED):
            self.run_rotation(resume=True, confirm=token, **other)
        self.record(planned_document)
        self.assertEqual(self.run_rotation(resume=True, confirm=token, **other)['target'], OTHER)

    restore_plan = rotate_tests.RestoreHelpers.restore_plan
    restored = rotate_tests.RestoreHelpers.restored

    def test_a_restore_from_an_allowlisted_target_needs_no_readable_allowlist(self):
        self.allow_other()
        self.confirmed(target=OTHER, manifest=self.other_manifest)
        self.update(lambda c: c['database'].update(allowlistFail='invalid-chain'))
        self.assertIsNone(self.restore_plan()['plan']['allowlist'])
        result = self.restored()
        self.assertEqual((result['source'], result['target']), (OTHER, HOME))

    def test_a_plan_without_an_allowlist_record_is_not_rechecked(self):
        self.update(lambda c: c['database'].update(allowlistFail='invalid-chain'))
        self.assertIsNone(rotation.recheck_allowlist(self.adapter(), {'clusterUID': UID}, 'validate'))
        self.assertIsNone(rotation.recheck_allowlist(self.adapter(), {'clusterUID': UID, 'allowlist': None}, 'validate'))

    def test_the_rotation_scope_accepts_only_the_planned_entry(self):
        def gate(plan_allowlist, target=OTHER, manifest_sha='c' * 64):
            intent = {'plan': {'source': {'repository': HOME, 'projectSHA256': 'd' * 64}, 'target': target, 'home': HOME,
                               'manifest': {'sha256': manifest_sha}, 'allowlist': plan_allowlist},
                      'completed': {'validate': {'manifestSHA256': 'e' * 64}}}
            return rotation.Rotation(self.state, intent)
        live = policy(HOME)
        entry = allowlist_entry(OTHER, 'c' * 64)
        self.assertTrue(gate({'revision': 1, 'digest': 'b' * 64, 'entry': entry}).allows_scope(live, OTHER, ENVIRONMENT))
        self.assertFalse(gate({'revision': 1, 'digest': 'b' * 64, 'entry': None}).allows_scope(live, OTHER, ENVIRONMENT))
        self.assertFalse(gate(None).allows_scope(live, OTHER, ENVIRONMENT))
        self.assertFalse(gate({'revision': 1, 'digest': 'b' * 64, 'entry': entry}, manifest_sha='a' * 64).allows_scope(
            live, OTHER, ENVIRONMENT))
        self.assertTrue(gate(None, target=TARGET).allows_scope(live, TARGET, ENVIRONMENT))

    def test_the_allowed_function(self):
        allowlist = {'document': allowlist_document(allowlist_entry(OTHER, 'c' * 64))}
        self.assertTrue(rotation.allowed(OTHER, HOME, allowlist, 'c' * 64))
        self.assertFalse(rotation.allowed(OTHER, HOME, allowlist, 'a' * 64))
        self.assertFalse(rotation.allowed(OTHER, HOME, allowlist))
        self.assertFalse(rotation.allowed(OTHER, HOME))
        self.assertFalse(rotation.allowed('os-santiago/rest-fights-2', HOME, allowlist, 'c' * 64))
        self.assertTrue(rotation.allowed(TARGET, HOME, None))

    def test_the_document_check_mirrors_the_store(self):
        good = allowlist_document(allowlist_entry(OTHER, 'c' * 64), allowlist_entry('a/b', 'c' * 64))
        self.assertEqual(rotation.allowlist_document(good), good)
        bad = []
        bad.append(dict(good, version='v2'))
        bad.append(dict(good, clusterUID='cluster-uid-1'))
        bad.append(dict(good, extra=1))
        bad.append(dict(good, entries=list(reversed(good['entries']))))
        bad.append(dict(good, entries=[allowlist_entry('a/b', 'c' * 64), allowlist_entry('A/B', 'c' * 64)]))
        bad.append(dict(good, entries=[allowlist_entry('a/*', 'c' * 64)]))
        bad.append(dict(good, entries=[allowlist_entry('a/b', 'C' * 64)]))
        bad.append(dict(good, entries=[allowlist_entry('a/b', 'c' * 64, {'environment': 'Prod', 'optionsSHA256': 'c' * 64})]))
        bad.append(dict(good, entries=[allowlist_entry('a/b%03d' % i, 'c' * 64) for i in range(65)]))
        bad.append(dict(good, entries=[{'manifestSHA256': 'c' * 64, 'repository': 'a/b'}]))
        for document in bad:
            with self.subTest(document=document), self.assertRaises(ValueError):
                rotation.allowlist_document(document)


class AllowlistFrontDoorTests(unittest.TestCase):
    """Parity: the local and OpenShift front doors run the same base."""

    setUp = rotate_tests.LocalOverlayTests.setUp

    def test_the_local_front_door_routes_to_the_allowlist_base(self):
        seen = {}

        def fake(adapter, args, context=None):
            seen.update(adapter=adapter, args=args)
            return {'ok': True}
        with patch.object(allowlist_command, 'run_from_args', fake), contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(install.main(['repository', 'allowlist', '--config', str(self.config), '--add', OTHER,
                                           '--project-manifest', str(self.manifest), '--reason', 'r', '--plan']), 0)
        self.assertEqual((seen['adapter'].platform, seen['args'].add, seen['args'].plan), ('kind', OTHER, True))

    def test_the_local_arguments_are_exclusive(self):
        for argv in (['--add', OTHER, '--remove', OTHER], ['--show', '--add', OTHER], []):
            with self.subTest(argv=argv), self.assertRaises(SystemExit), contextlib.redirect_stderr(io.StringIO()):
                install.main(['repository', 'allowlist', '--config', str(self.config), *argv])
        with patch.object(allowlist_command, 'show', side_effect=AssertionError('shown')):
            with self.assertRaisesRegex(rotation.Refused, '--show takes no other option'):
                allowlist_command.run_from_args(None, SimpleNamespace(show=True, project_manifest=None, grant_delivery=False,
                                                                      reason='r', plan=False, confirm=None))


class AllowlistInstallerIdentityTests(AllowlistHarness):
    """#1757 on OpenShift: every cluster call of the allowlist command (plan,
    confirm, show) and of an allowlisted rotation is granted to the installer
    identity (InstallerIdentityContractTests' fail-closed mapping)."""

    requests = rotate_tests.InstallerIdentityContractTests.requests
    granted = rotate_tests.InstallerIdentityContractTests.granted
    KINDS = rotate_tests.InstallerIdentityContractTests.KINDS

    def test_every_allowlist_call_is_granted_to_the_installer(self):
        self.confirmed_change()
        allowlist_command.show(self.adapter())
        self.confirmed(target=OTHER, manifest=self.other_manifest)
        seen = set()
        for entry in self.cluster()['log']:
            if entry[0] in ('podman', 'gh'):
                continue
            for request in self.requests(entry):
                seen.add(request)
                self.assertTrue(self.granted(request), 'not granted to the installer identity: %r' % (request,))
        self.assertIn(('', 'pods/portforward', 'create', 'ai-sdlc-runtime', 'ai-sdlc-postgres-0'), seen)
        operations = {entry[-1] for entry in self.cluster()['log'] if entry[0] == 'podman'}
        self.assertTrue({'inspect-repository-allowlist', 'record-repository-allowlist'} <= operations)


class AllowlistMigratorContractTests(unittest.TestCase):
    """The rotate tool reads the allowlist commands' versions and fixed
    refusal suffixes from the Go source it calls."""

    def test_versions_and_suffixes_match_the_migrator(self):
        source = (ROOT / 'runtime/k8s/components/migrator/cmd/repository_allowlist.go').read_text()
        main = (ROOT / 'runtime/k8s/components/migrator/cmd/main.go').read_text()
        store = (ROOT / 'runtime/k8s/internal/store/repository_allowlist.go').read_text()
        self.assertIn('"' + rotation.ALLOWLIST_INSPECTION_VERSION + '"', source)
        self.assertIn('"' + rotation.ALLOWLIST_REVISION_VERSION + '"', source)
        self.assertIn('"' + rotation.ALLOWLIST_DOCUMENT_VERSION + '"', store)
        for suffix in ('repository allowlist denied: stale-chain', 'repository allowlist denied: invalid-chain',
                       'repository allowlist inspection denied: invalid-chain'):
            self.assertIn('"' + suffix + '"', source)
        for operation in ('record-repository-allowlist', 'inspect-repository-allowlist'):
            self.assertIn('case "' + operation + '":', main)
        self.assertIn('errors.New("unknown migrator operation")', main)
        self.assertIn('MaxRepositoryAllowlistEntries  = %d' % rotation.MAX_ALLOWLIST_ENTRIES, store)
        self.assertIn('MaxRepositoryAllowlistDocument = %d * 1024' % (rotation.MAX_ALLOWLIST_DOCUMENT // 1024), store)


if __name__ == '__main__':
    unittest.main()
