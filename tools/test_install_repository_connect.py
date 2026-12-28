"""repository connect (#1757 S7c) on the stubbed cluster of the rotation
tests (fixtures/rotation_fake_tools.py): an installation is disconnected
(unbound, parked on TARGET) by the real disconnect, then connected again:
--to an allowlisted repository and --restore of the parked one, every plan
refusal, the database token re-read before every effect (V1), a crash and
resume at each phase, --abandon, --rollback, --recover and --clear-marker
(the runtime verified parked by content, V2), the render pin, the marker's
heartbeat on a fake clock, --rollback-candidates, the phase-aware layer
check, the home binding's record kinds, and both front doors."""
import base64
import contextlib
import copy
import io
import json
import os
import re
from pathlib import Path
import subprocess
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parent))

import install  # noqa: E402
import install_repository_connect as connection  # noqa: E402
import install_repository_disconnect as disconnection  # noqa: E402
import install_repository_rotate as rotation  # noqa: E402
import project_install  # noqa: E402
import test_install_repository_disconnect as dbase  # noqa: E402
import test_install_repository_rotate as base  # noqa: E402
from test_install_repository_rotate import (ENVIRONMENT, HELM, HOME, KUBECTL, OTHER, TARGET, UID, Crash,  # noqa: E402
                                            allowlist_document, allowlist_entry, text_sha)

sys.path.insert(0, str(Path(__file__).resolve().parent / 'evaluation'))
import eval_repos  # noqa: E402

AUTHORITY = rotation.AUTHORITY
# The parked installation, built once per process (ConnectHarness.park).
PARKED = {}
EVAL_NEW = 'os-santiago/ai-sdlc-eval-go-20261226z'


def fake_git(tree='tree-1', status='', commit=True):
    """git in the checkout, stubbed: the lock commit's tree equals HEAD's."""
    def run(*args):
        if args[0] == 'cat-file':
            return '' if commit else None
        if args[0] == 'status':
            return status
        if args[0] == 'rev-parse':
            return (tree if args[1].startswith('HEAD:') else 'tree-1') + '\n'
        return None
    return run


class ConnectHarness(dbase.DisconnectHarness):
    """The disconnect harness's installation serving TARGET with a real
    compiled manifest, disconnected by the real command (parked on TARGET),
    an allowlist entry for OTHER, the image lock the release runs, and the
    checkout's git stubbed."""

    def setUp(self):
        super().setUp()
        if PARKED:
            self.restore_parked()
        else:
            self.park()
            PARKED.update(self.parked_snapshot())
        self.outputs = ''
        self.other_manifest = self.root / 'other.project.json'
        self.other_manifest.write_text(json.dumps(eval_repos.fill(eval_repos.load_template('go'), OTHER)))
        self.push[OTHER] = True
        self.push[EVAL_NEW] = True
        self.lock = {'image': {'repository': 'quay.io/os-santiago/ai-sdlc', 'tag': 'c0ffee'}, 'components': {},
                     'migrator': {'digest': 'sha256:' + 'e' * 64}}
        for name, value in (('checkout_lock', lambda adapter: copy.deepcopy(self.lock)), ('git', fake_git())):
            patcher = patch.object(connection, name, value)
            patcher.start()
            self.addCleanup(patcher.stop)
        self.context = dict(self.context, heartbeat=False)
        self.hooks = {}

    def park(self):
        """Serve TARGET with a real compiled manifest, then disconnect it
        with the real command (parked on TARGET)."""
        # As the rotation that served TARGET left it: its manifest filled with
        # the rule it reconciled, which TARGET still has.
        filled = rotation.filled_manifest(project_install.load(self.manifest, TARGET), 501)
        compiled = self.compile(filled)
        self.update(lambda c: c['github'].update(nextRuleset=502, rulesets=dict(c['github']['rulesets'], **{TARGET: [dict(
            project_install.ruleset_body(filled), id=501, source=TARGET, source_type='Repository')]})))

        def bind_project(cluster):
            authority = cluster['configmaps'][AUTHORITY]
            policy = json.loads(authority['data']['policy.json'])
            policy['projectSHA256'] = text_sha(compiled)
            authority['data']['policy.json'] = json.dumps(policy, sort_keys=True)
            cluster['configmaps'] = {name: resource for name, resource in cluster['configmaps'].items()
                                     if not name.startswith(rotation.RELEASE + '-project-')}
            name = rotation.project_config_name(text_sha(compiled))
            cluster['configmaps'][name] = {'metadata': {'name': name}, 'data': {'manifest.json': compiled}}
            cluster['release']['project'] = {'manifestJSON': compiled}
            cluster['release']['authority'] = {'policyJSON': authority['data']['policy.json']}
            cluster['release']['intake'] = {'configJSON': cluster['configmaps']['ai-sdlc-intake']['data']['config.json']}
            cluster['release']['image'] = {'repository': 'quay.io/os-santiago/ai-sdlc', 'tag': 'c0ffee'}
            cluster['release']['components'] = {}
            # TARGET's intake ran: its cursor for its configuration exists.
            cluster['database']['cursors'][TARGET] = [rotation.text_digest(base.intake_config(TARGET))]
        self.update(bind_project)
        self.disconnected = self.confirmed()

    def parked_snapshot(self):
        files = {}
        for path in sorted(self.state.rglob('*')):
            files[str(path.relative_to(self.state))] = (path.is_dir(), path.stat().st_mode & 0o777,
                                                       None if path.is_dir() else path.read_bytes())
        return {'root': str(self.root), 'files': files, 'cluster': self.fake.read_text(),
                'disconnected': json.dumps(self.disconnected)}

    def restore_parked(self):
        """The parked installation the first test of this module built (the
        real disconnect runs once): its state files and cluster document,
        with that test's temporary root replaced by this one's."""
        old, new = PARKED['root'].encode(), str(self.root).encode()
        for name, (directory, mode, content) in PARKED['files'].items():
            path = self.state / name
            if directory:
                path.mkdir(exist_ok=True)
            else:
                path.write_bytes(content.replace(old, new))
            os.chmod(path, mode)
        self.fake.write_text(PARKED['cluster'].replace(PARKED['root'], str(self.root)))
        self.disconnected = json.loads(PARKED['disconnected'].replace(PARKED['root'], str(self.root)))

    # --- the allowlist ------------------------------------------------------------

    def other_sha(self):
        return rotation.manifest_digest(project_install.load(self.other_manifest, OTHER))

    def record(self, document):
        text = rotation.canonical(document).decode()

        def change(cluster):
            revisions = cluster['database'].setdefault('allowlist', [])
            head = revisions[-1]['digest'] if revisions else rotation.ALLOWLIST_GENESIS
            revisions.append({'revision': len(revisions) + 1, 'document': text, 'digest': text_sha(text),
                              'previousDigest': head, 'actor': 'gh:operator', 'reason': 'fixture'})
        self.update(change)

    def allow_other(self, manifest_sha256=None):
        self.record(allowlist_document(allowlist_entry(OTHER, manifest_sha256 or self.other_sha())))

    # --- the installer run under the connect --------------------------------------

    def reader(self):
        return SimpleNamespace(state=self.state, run=install.run, kubectl=KUBECTL, helm=HELM, provider='podman',
                               database=rotation.database(KUBECTL))

    def install(self, document_path, token):
        """What install.py local does under --rotation-intent for a connect,
        on the stubs: the gate and its barrier before any apply, the
        identities with the policy frozen (policy_freeze), the release values
        (bound, intake paused; the barrier again), then the Helm upgrade."""
        self.installs.append(token)
        if self.install_failure is not None:
            failure, self.install_failure = self.install_failure, None
            raise failure
        document = json.loads(Path(document_path).read_text())
        args = SimpleNamespace(command='local', rotation_intent=token, repository=document['repository'],
                               project_manifest=Path(document['projectManifest']), refresh_github_credential=False)
        gate = rotation.local_gate(self.state, args)
        gate.barrier(self.reader(), 'identities')
        self.hooks.get('identities', lambda: None)()
        live = json.loads(self.cluster()['configmaps'][AUTHORITY]['data']['policy.json'])
        manifest = json.loads(Path(document['projectManifest']).read_text())
        compiled = self.compile(manifest)
        if live['repository'] != document['repository']:
            self.assertTrue(gate.allows_scope(live, document['repository'], ENVIRONMENT))
            self.assertTrue(gate.allows_project(live, manifest))
            live = dict(live, repository=document['repository'], projectSHA256=text_sha(compiled))
        live = dict(live, freeze=gate.policy_freeze(False))
        policy_json = self.policy_json(live)
        gate.identities(policy_json)
        values = copy.deepcopy(self.cluster()['release'])
        values['authority'] = {'policyJSON': policy_json}
        values['intake'] = {'configJSON': self.intake_json(document['repository'])}
        values['project'] = {'manifestJSON': compiled}
        values['runtime'] = dict(values['runtime'], unbound=False)
        self.tamper_values(values)
        self.hooks.get('release', lambda: None)()
        gate.release(values)
        self.assertIs(values['runtime']['intakePaused'], True)

        def configure(cluster):
            cluster['configmaps']['ai-sdlc-intake']['data']['config.json'] = values['intake']['configJSON']
            name = rotation.project_config_name(text_sha(compiled))
            cluster['configmaps'][name] = {'metadata': {'name': name}, 'data': {'manifest.json': compiled}}
        self.update(configure)
        with tempfile.NamedTemporaryFile('w', suffix='.json', dir=self.root, delete=False) as handle:
            json.dump(values, handle)
        subprocess.run(HELM + ['upgrade', 'ai-sdlc', 'chart', '-f', handle.name], check=True, capture_output=True)
        self.hooks.get('upgraded', lambda: None)()

    # --- running the command ----------------------------------------------------

    def run_connect(self, adapter=None, **kwargs):
        kwargs.setdefault('context', self.context)
        stdout, stderr = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            try:
                return connection.connect(adapter or self.adapter(), **kwargs)
            finally:
                self.outputs = getattr(self, 'outputs', '') + stdout.getvalue() + stderr.getvalue()

    def inputs(self, restore=False, target=OTHER, manifest=None):
        if restore:
            return {'restore': True}
        return {'target': target, 'manifest_path': manifest or self.other_manifest}

    def planned_connect(self, **kwargs):
        return self.run_connect(show_plan=True, **self.inputs(**kwargs))

    def connected(self, **kwargs):
        token = self.planned_connect(**kwargs)['confirm']
        return self.run_connect(confirm=token, **self.inputs(**kwargs))

    def closing(self, command, token, **kwargs):
        stdout, stderr = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            return getattr(connection, command)(self.adapter(), token, dict(self.context, **kwargs))

    def assert_refused(self, pattern, **kwargs):
        before = self.cluster()
        with self.assertRaisesRegex(rotation.Refused, pattern):
            self.connected(**kwargs)
        after = self.cluster()
        for document in (before, after):
            document['log'] = []
            document.pop('offlineCalls', None)
        self.assertEqual(after, before, 'a refusal changed the cluster')
        self.assertIsNone(rotation.read_intent(self.state), 'a refusal left an intent')

    def crash(self, phase, after):
        original = connection.PHASE_FUNCTIONS[phase]

        def crashing(adapter, intent, context, *rest):
            if not after:
                raise Crash(phase)
            intent['completed'][phase if phase not in ('identities', 'upgrade') else 'upgrade'] = original(
                adapter, intent, context, *rest)
            raise Crash(phase)
        return patch.dict(connection.PHASE_FUNCTIONS, {phase: crashing})

    def interrupted(self, phase, after=False, **kwargs):
        token = self.planned_connect(**kwargs)['confirm']
        with self.crash(phase, after), self.assertRaises(Crash):
            self.run_connect(confirm=token, **self.inputs(**kwargs))
        return token

    def lose_intent(self):
        os.unlink(self.state / rotation.INTENT)

    def plans(self):
        return self.cluster()['database'].get('connectPlans', [])

    def annotations(self):
        return self.cluster()['configmaps'][AUTHORITY]['metadata'].get('annotations', {})

    def credentials(self):
        cluster = self.cluster()
        return {name: json.loads(base64.b64decode(cluster['secrets'][name]['data']['credential.json']))['repository']
                for name in rotation.CREDENTIALS}

    def assert_connected(self, result, target=OTHER, restore=False):
        cluster = self.cluster()
        live = json.loads(cluster['configmaps'][AUTHORITY]['data']['policy.json'])
        self.assertEqual((live['repository'], live['freeze']), (target, False))
        annotations = self.annotations()
        self.assertNotIn(rotation.BINDING_STATE_ANNOTATION, annotations)
        for key in rotation.CONNECT_ANNOTATIONS:
            self.assertNotIn(key, annotations)
        self.assertEqual(annotations[rotation.SERVED_ANNOTATION], target)
        self.assertEqual(annotations[rotation.ROTATION_ANNOTATION], result['planDigest'])
        runtime = cluster['release']['runtime']
        self.assertEqual((runtime['unbound'], runtime['intakePaused']), (False, False))
        newest = [row for row in cluster['database']['connections'] if row['state'] in ('connected', 'unbound')][-1]
        self.assertEqual((newest['state'], newest['repository'], newest['actor']), ('connected', target, connection.ACTOR))
        self.assertEqual(newest['reason'], connection.reason_of(target, result['planDigest']))
        plan_, = [p for p in self.plans() if p['planDigest'] == result['planDigest']]
        self.assertEqual((plan_['state'], plan_['connectionID']), ('connected', newest['id']))
        self.assertEqual(self.credentials(), {name: target for name in rotation.CREDENTIALS})
        served = rotation.served_record(self.state)
        self.assertEqual((served['repository'], served.get('state', 'bound')), (target, 'bound'))
        self.assertIsNone(rotation.unbound_record(self.state))
        self.assertIsNone(rotation.read_intent(self.state))
        self.assertTrue((self.state / rotation.HISTORY / (result['planDigest'] + '.json')).is_file())
        self.assertEqual((result['connected'], result['target'], result['restore']), (True, target, restore))
        for name, resource in cluster['deployments'].items():
            self.assertEqual(resource['spec']['replicas'], 1, name)

    def assert_parked(self):
        """The installation is unbound on TARGET again, as the disconnect
        left it (the parked binding by content)."""
        cluster = self.cluster()
        self.assertEqual(self.annotations()[rotation.BINDING_STATE_ANNOTATION], 'unbound')
        live = json.loads(cluster['configmaps'][AUTHORITY]['data']['policy.json'])
        self.assertEqual((live['repository'], live['freeze']), (TARGET, True))
        self.assertTrue(cluster['release']['runtime']['unbound'])
        for name, resource in cluster['deployments'].items():
            self.assertEqual(resource['spec']['replicas'], 1 if name == dbase.KEPT else 0, name)
        self.assertEqual(self.credentials(), {name: TARGET for name in rotation.CREDENTIALS})
        for key in rotation.CONNECT_ANNOTATIONS:
            self.assertNotIn(key, self.annotations())
        self.assertEqual(rotation.unbound_record(self.state)['repository'], TARGET)

    def log_index(self, predicate, start=0):
        log = self.cluster()['log']
        return next(i for i in range(start, len(log)) if predicate(log[i]))


def is_podman(operation):
    return lambda entry: entry[0] == 'podman' and entry[-1] == operation


def annotates(key):
    return lambda entry: entry[0] == 'kubectl' and 'annotate' in entry and any(a.startswith(key) for a in entry)


def upgrades(predicate=lambda values: True):
    return lambda entry: entry[0] == 'helm' and 'upgrade' in entry


class HappyPathTests(ConnectHarness):
    def test_connect_to_an_allowlisted_repository(self):
        self.allow_other()
        result = self.connected()
        self.assert_connected(result)
        self.assert_no_sentinel()

    def test_effects_happen_in_the_safe_order(self):
        self.allow_other()
        start = len(self.cluster()['log'])
        result = self.connected()
        register = self.log_index(is_podman('register-connect-plan'), start)
        marker = self.log_index(annotates(rotation.CONNECT_PLAN_ANNOTATION + '='), start)
        replace = self.log_index(lambda e: e[0] == 'kubectl' and 'replace' in e, start)
        bound = self.log_index(lambda e: e[0] == 'helm' and 'upgrade' in e, start)
        record = self.log_index(is_podman('connect-repository'), start)
        removal = self.log_index(annotates(rotation.BINDING_STATE_ANNOTATION + '-'), start)
        self.assertLess(register, marker, 'the token is registered before the marker')
        self.assertLess(marker, replace, 'the marker is set before the credentials move')
        self.assertLess(replace, bound, 'the credentials move before the runtime binds')
        self.assertLess(bound, record, 'the connection is recorded after the bound frozen upgrade')
        upgrades_after = [i for i, e in enumerate(self.cluster()['log']) if i > record and e[0] == 'helm' and 'upgrade' in e]
        self.assertEqual(len(upgrades_after), 2, 'verify unfreezes, then resumes intake')
        self.assertLess(upgrades_after[-1], removal, 'the binding-state and marker go last')
        # Every effectful phase read the token first (V1).
        inspections = [i for i, e in enumerate(self.cluster()['log']) if i > start and is_podman('inspect-connect-plan')(e)]
        for effect in (marker, replace, bound, record):
            self.assertTrue(any(i < effect for i in inspections))
        self.assertTrue(result['connected'])

    def test_the_bound_upgrade_keeps_the_policy_frozen_until_recorded(self):
        self.allow_other()
        seen = []
        original = connection.phase_record

        def record(adapter, intent, context):
            seen.append(json.loads(self.cluster()['configmaps'][AUTHORITY]['data']['policy.json'])['freeze'])
            return original(adapter, intent, context)
        with patch.dict(connection.PHASE_FUNCTIONS, {'record': record}):
            self.connected()
        self.assertEqual(seen, [True])

    def test_restore_serves_the_parked_binding_again(self):
        parked = self.cluster()['configmaps'][AUTHORITY]['data']['policy.json']
        start = len(self.cluster()['log'])
        result = self.connected(restore=True)
        self.assert_connected(result, target=TARGET, restore=True)
        live = json.loads(self.cluster()['configmaps'][AUTHORITY]['data']['policy.json'])
        self.assertEqual(live, dict(json.loads(parked), freeze=False))
        record = rotation.read_state(self.state / rotation.HISTORY / (result['planDigest'] + '.json'))
        unbound, = self.unbound_rows()
        self.assertEqual(record['completed']['record']['frozenRevision'], unbound['authorityRevision'])
        self.assertFalse([e for e in self.cluster()['log'][start:] if e[0] == 'kubectl' and 'replace' in e],
                         'a restore re-scopes no credential')

    def test_restore_of_an_allowlisted_repository_presents_the_reviewed_manifest(self):
        # The entry pins the manifest as reviewed (merge rule placeholder 1);
        # the parked manifest carries the rule phase 0 filled (501).
        reviewed = project_install.load(self.manifest, TARGET)
        self.assertEqual(reviewed['merge']['rulesetID'], 1)
        self.record(allowlist_document(allowlist_entry(TARGET, rotation.manifest_digest(reviewed))))
        planned = self.planned_connect(restore=True)['plan']
        self.assertEqual(planned['manifest']['pin'], rotation.manifest_digest(reviewed))
        self.assertNotEqual(planned['manifest']['pin'], planned['manifest']['sha256'])
        self.assert_connected(self.connected(restore=True), target=TARGET, restore=True)

    def test_an_evaluation_repository_served_before_connects_without_an_entry(self):
        self.update(lambda c: c['database']['connections'].insert(0, dict(dbase.connected_row(EVAL_NEW), id='row-old')))
        manifest = self.root / 'eval.project.json'
        manifest.write_text(json.dumps(eval_repos.fill(eval_repos.load_template('go'), EVAL_NEW)))
        result = self.connected(target=EVAL_NEW, manifest=manifest)
        self.assert_connected(result, target=EVAL_NEW)


class PlanTests(ConnectHarness):
    def test_the_plan_is_read_only_and_deterministic(self):
        self.allow_other()
        # The fake database names each connection row (row-<n>) and creates
        # its empty connect plan list the first time an operation reads them,
        # as the store's rows and table always exist; do that first, so only a
        # write by the plan would show below. The plan reads the token
        # (inspect-connect-plan) to choose its attempt.
        def materialize(cluster):
            cluster['database'].setdefault('connectPlans', [])
            for index, row in enumerate(cluster['database']['connections']):
                row.setdefault('id', 'row-%d' % index)
        self.update(materialize)
        before = self.cluster()
        first, second = self.planned_connect(), self.planned_connect()
        self.assertEqual(first, second)
        after = self.cluster()
        for document in (before, after):
            document['log'] = []
            document.pop('offlineCalls', None)
        self.assertEqual(after, before)
        planned = first['plan']
        self.assertEqual((planned['operation'], planned['connect'], planned['restore']), ('connect', True, False))
        self.assertEqual(planned['source']['repository'], TARGET)
        self.assertEqual(planned['manifest']['pin'], self.other_sha())
        unbound, = self.unbound_rows()
        self.assertEqual(planned['unboundRow']['authorityRevision'], unbound['authorityRevision'])
        self.assertEqual(planned['runtime']['images']['migrator'], self.lock['migrator'])
        self.assertEqual(tuple(planned['phases']), connection.PHASES)

    def test_a_stale_token_is_refused(self):
        self.allow_other()
        with self.assertRaisesRegex(rotation.Refused, 'does not match the current plan'):
            self.run_connect(confirm='f' * 64, **self.inputs())


class RefusalTests(ConnectHarness):
    def test_a_bound_installation(self):
        self.update(lambda c: c['configmaps'][AUTHORITY]['metadata']['annotations'].pop(rotation.BINDING_STATE_ANNOTATION))
        self.allow_other()
        self.assert_refused('not-unbound')

    def test_the_parked_repository_needs_restore(self):
        self.assert_refused('parked-repository', target=TARGET, manifest=self.manifest)

    def test_a_target_outside_the_allowlist(self):
        self.assert_refused('outside the allowlist')

    def test_an_evaluation_repository_never_served_is_unverified(self):
        manifest = self.root / 'eval.project.json'
        manifest.write_text(json.dumps(eval_repos.fill(eval_repos.load_template('go'), EVAL_NEW)))
        self.assert_refused('unverified', target=EVAL_NEW, manifest=manifest)

    def test_an_entry_with_another_manifest(self):
        self.allow_other('0' * 64)
        self.assert_refused('not the one its allowlist entry pins')

    def test_a_database_not_unbound_disagrees(self):
        self.allow_other()
        self.update(lambda c: c['database']['connections'].append(dict(dbase.connected_row(TARGET), id='row-x')))
        self.assert_refused('layers-disagree')

    def test_a_parked_binding_that_differs_from_the_row(self):
        self.allow_other()

        def change(cluster):
            cluster['database']['connections'][-1]['intakeDigest'] = '9' * 64
        self.update(change)
        self.assert_refused('parked-binding-differs.*intake digest')

    def test_a_marker_already_present(self):
        self.allow_other()
        self.update(lambda c: c['configmaps'][AUTHORITY]['metadata']['annotations'].update({
            rotation.CONNECT_PLAN_ANNOTATION: 'a' * 64, rotation.CONNECT_TARGET_ANNOTATION: OTHER}))
        self.assert_refused('connect-in-progress')

    def test_another_active_token_refuses_at_mark_before_the_marker(self):
        self.allow_other()
        self.update(lambda c: c['database'].update(connectFail={'register-connect-plan': 'other-active'}))
        token = self.planned_connect()['confirm']
        with self.assertRaisesRegex(rotation.Refused, 'other-active'):
            self.run_connect(confirm=token, **self.inputs())
        self.assertNotIn(rotation.CONNECT_PLAN_ANNOTATION, self.annotations())

    def test_the_konflux_platform_and_a_build_bundle(self):
        with self.assertRaisesRegex(rotation.Refused, 'refused on konflux'):
            connection.plan(self.adapter(platform='konflux'), OTHER, self.other_manifest)
        with self.assertRaisesRegex(rotation.Refused, 'build bundle'):
            connection.plan(self.adapter(options=dict(self.adapter().options, **{'--build-bundle': 'b'})), OTHER,
                            self.other_manifest)

    def test_restore_takes_no_target(self):
        with self.assertRaisesRegex(rotation.Refused, '--restore takes no --to'):
            connection.plan(self.adapter(), OTHER, None, restore=True)


class BarrierTests(ConnectHarness):
    """V1: the token is re-read before every effectful phase; an abort by a
    recovery (or a stale unbound row) refuses before the phase's effect."""

    def abort_token(self, token):
        def change(cluster):
            for plan_ in cluster['database']['connectPlans']:
                if plan_['planDigest'] == token:
                    plan_['state'] = 'aborted'
        self.update(change)

    def test_an_aborted_token_stops_every_effectful_phase(self):
        for phase in ('credentials', 'identities', 'record'):
            with self.subTest(phase=phase):
                self.setUp()
                self.allow_other()
                token = self.interrupted(phase)
                self.abort_token(token)
                before = self.cluster()
                with self.assertRaisesRegex(rotation.Refused, 'plan-aborted'):
                    self.run_connect(confirm=token, resume=True, **self.inputs())
                after = self.cluster()
                for document in (before, after):
                    document['log'] = []
                    document.pop('offlineCalls', None)
                self.assertEqual(after, before, 'an aborted token let ' + phase + ' change something')

    def test_the_mark_reads_the_token_between_register_and_marker(self):
        self.allow_other()
        token = self.planned_connect()['confirm']
        original = connection.migrate

        def migrate(adapter, operation, payload):
            result = original(adapter, operation, payload)
            if operation == 'register-connect-plan':
                self.abort_token(token)
            return result
        with patch.object(connection, 'migrate', migrate), self.assertRaisesRegex(rotation.Refused, 'plan-aborted'):
            self.run_connect(confirm=token, **self.inputs())
        self.assertNotIn(rotation.CONNECT_PLAN_ANNOTATION, self.annotations())

    def test_the_installer_run_checks_before_the_helm_upgrade(self):
        self.allow_other()
        token = self.planned_connect()['confirm']
        self.hooks['release'] = lambda: self.abort_token(token)
        start = len(self.cluster()['log'])
        with self.assertRaisesRegex(rotation.Refused, 'plan-aborted'):
            self.run_connect(confirm=token, **self.inputs())
        self.assertFalse([e for e in self.cluster()['log'][start:] if e[0] == 'helm' and 'upgrade' in e],
                         'nothing was upgraded')

    def test_the_installer_run_checks_before_any_apply(self):
        self.allow_other()
        token = self.planned_connect()['confirm']
        original = rotation.Rotation.barrier

        def barrier(gate, reader, phase):
            if phase == 'identities':
                self.abort_token(token)
            return original(gate, reader, phase)
        with patch.object(rotation.Rotation, 'barrier', barrier), self.assertRaisesRegex(rotation.Refused, 'plan-aborted'):
            self.run_connect(confirm=token, **self.inputs())

    def test_a_lost_marker_stops_the_next_phase(self):
        self.allow_other()
        token = self.interrupted('credentials')
        self.update(lambda c: c['configmaps'][AUTHORITY]['metadata']['annotations'].pop(rotation.CONNECT_PLAN_ANNOTATION))
        with self.assertRaisesRegex(rotation.Refused, 'connect marker'):
            self.run_connect(confirm=token, resume=True, **self.inputs())

    def test_a_stale_unbound_row_refuses(self):
        self.allow_other()
        token = self.interrupted('credentials')
        self.update(lambda c: c['database']['connections'].append(dict(c['database']['connections'][-1], id='row-new')))
        with self.assertRaisesRegex(rotation.Refused, 'unbound-changed'):
            self.run_connect(confirm=token, resume=True, **self.inputs())

    def in_the_barrier_window(self, change):
        """change() once, after the pass's expect_layers and before the
        barrier's own token read (inside its marker check), so only the
        barrier's V1 read can see it."""
        armed = []
        original_layers, original_marker = connection.expect_layers, connection.require_marker

        def expect_layers(adapter, intent, phase):
            result = original_layers(adapter, intent, phase)
            armed.append(phase)
            return result

        def require_marker(adapter, intent):
            result = original_marker(adapter, intent)
            if armed and armed[-1] != 'fired':
                armed.append('fired')
                change()
            return result
        stack = contextlib.ExitStack()
        stack.enter_context(patch.object(connection, 'expect_layers', expect_layers))
        stack.enter_context(patch.object(connection, 'require_marker', require_marker))
        return stack

    def test_the_barrier_reads_the_token_after_the_layers(self):
        for phase in ('credentials', 'identities'):
            for kind in ('aborted', 'stale'):
                with self.subTest(phase=phase, kind=kind):
                    self.setUp()
                    self.allow_other()
                    token = self.interrupted(phase)
                    before = self.cluster()
                    change = ((lambda: self.abort_token(token)) if kind == 'aborted' else (lambda: self.update(
                        lambda c: c['database']['connections'].append(
                            dict(c['database']['connections'][-1], id='row-new')))))
                    with self.in_the_barrier_window(change), \
                            self.assertRaisesRegex(rotation.Refused, 'plan-aborted' if kind == 'aborted'
                                                   else 'unbound-changed'):
                        self.run_connect(confirm=token, resume=True, **self.inputs())
                    after = self.cluster()
                    for document in (before, after):
                        document['log'] = []
                        document.pop('offlineCalls', None)
                        document['database'].pop('connectPlans', None)
                        document['database']['connections'] = [row for row in document['database']['connections']
                                                               if row.get('id') != 'row-new']
                    self.assertEqual(after, before, 'the barrier let ' + phase + ' change something')
        # Twin: the same window with no change lets the phase run.
        self.setUp()
        self.allow_other()
        token = self.interrupted('credentials')
        with self.in_the_barrier_window(lambda: None):
            self.run_connect(confirm=token, resume=True, **self.inputs())
        self.assertNotIn(rotation.CONNECT_PLAN_ANNOTATION, self.annotations())

    def test_the_render_pin_is_rechecked_before_an_effect(self):
        self.allow_other()
        token = self.interrupted('identities')
        self.update(lambda c: c.update(checkoutChart='chart-2'))
        with self.assertRaisesRegex(rotation.Refused, 'runtime-differs'):
            self.run_connect(confirm=token, resume=True, **self.inputs())


class ResumeTests(ConnectHarness):
    # A crash before each phase, and after the phases whose effect is
    # outside the intent (the token, the marker, the connection record).
    CRASHES = [(phase, False) for phase in connection.PHASES if phase != 'upgrade'] + [
        ('mark', True), ('record', True), ('verify', True)]

    def test_a_crash_at_each_phase_resumes_to_the_same_end(self):
        for phase, after in self.CRASHES:
            with self.subTest(phase=phase, after=after):
                self.setUp()
                self.allow_other()
                token = self.interrupted(phase, after)
                intent = rotation.read_intent(self.state)
                self.assertEqual(intent['phase'], phase)
                with self.assertRaisesRegex(rotation.Refused, 'repository connect --resume --confirm ' + token):
                    rotation.refuse_interrupted(self.state)
                with self.assertRaisesRegex(rotation.Refused, 'must be resumed first'):
                    self.run_connect(confirm=token, **self.inputs())
                with self.assertRaisesRegex(rotation.Refused, 'same inputs'):
                    self.run_connect(confirm=token, resume=True, restore=True)
                self.assert_connected(self.run_connect(confirm=token, resume=True, **self.inputs()))

    def test_the_installer_run_interrupted_before_and_after_its_helm_upgrade_resumes(self):
        # Phase upgrade is reached inside the installer run (Rotation.identities
        # records it): a crash before the Helm upgrade, and one after it.
        for hook in ('release', 'upgraded'):
            with self.subTest(hook=hook):
                self.setUp()
                self.allow_other()
                token = self.planned_connect()['confirm']

                def crash():
                    raise Crash(hook)
                self.hooks[hook] = crash
                with self.assertRaises(Crash):
                    self.run_connect(confirm=token, **self.inputs())
                self.hooks.clear()
                self.assertEqual(rotation.read_intent(self.state)['phase'], 'upgrade')
                self.assert_connected(self.run_connect(confirm=token, resume=True, **self.inputs()))

    def test_a_restore_resumes_too(self):
        token = self.planned_connect(restore=True)['confirm']

        def crash():
            raise Crash('upgraded')
        self.hooks['upgraded'] = crash
        with self.assertRaises(Crash):
            self.run_connect(confirm=token, restore=True)
        self.hooks.clear()
        self.assert_connected(self.run_connect(confirm=token, resume=True, restore=True), target=TARGET, restore=True)

    def test_a_connect_recorded_before_its_intent_was_saved_is_recovered(self):
        self.allow_other()
        token = self.interrupted('record', True)
        result = self.run_connect(confirm=token, resume=True, **self.inputs())
        self.assert_connected(result)
        record = rotation.read_state(self.state / rotation.HISTORY / (token + '.json'))
        self.assertIs(record['completed']['record']['recovered'], True)
        self.assertEqual(len([r for r in self.cluster()['database']['connections'] if r['state'] == 'connected'
                              and r['actor'] == connection.ACTOR]), 1)

    def test_verify_resumes_from_its_recorded_step(self):
        self.allow_other()
        token = self.planned_connect()['confirm']
        original = connection.remove_marker
        calls = []

        def failing(*args, **kwargs):
            calls.append(1)
            raise Crash('marker')
        with patch.object(connection, 'remove_marker', failing), self.assertRaises(Crash):
            self.run_connect(confirm=token, **self.inputs())
        self.assertEqual(rotation.read_intent(self.state)['verifyStep'], 2)
        with patch.object(connection, 'remove_marker', original):
            self.assert_connected(self.run_connect(confirm=token, resume=True, **self.inputs()))


    def removed_before_save(self):
        """A crash after verify removed the unbound annotation and the marker,
        before it saved step 3 (CodeRabbit on #1782): the intent says step 2,
        the cluster says bound."""
        self.allow_other()
        token = self.planned_connect()['confirm']
        original = connection.remove_marker

        def removed_then_crash(*args, **kwargs):
            original(*args, **kwargs)
            raise Crash('after removal')
        with patch.object(connection, 'remove_marker', removed_then_crash), self.assertRaises(Crash):
            self.run_connect(confirm=token, **self.inputs())
        self.assertEqual(rotation.read_intent(self.state)['verifyStep'], 2)
        self.assertNotIn(rotation.BINDING_STATE_ANNOTATION, self.annotations())
        self.assertNotIn(rotation.CONNECT_PLAN_ANNOTATION, self.annotations())
        return token

    def test_a_crash_between_the_marker_removal_and_its_save_resumes(self):
        token = self.removed_before_save()
        self.assert_connected(self.run_connect(confirm=token, resume=True, **self.inputs()))
        self.assertIsNone(rotation.read_intent(self.state))

    def test_the_removed_annotations_are_admitted_only_for_this_connect(self):
        # Twin: the same partial removal, but the database's newest served row
        # is not the connection this intent recorded: refused, nothing changed.
        token = self.removed_before_save()
        self.update(lambda c: c['database']['connections'].append(dict(c['database']['connections'][-1], id='row-new')))
        # The layer check refuses, before any verify step.
        with self.assertRaisesRegex(rotation.Refused, 'layers-disagree: The authority ConfigMap records the installation bound'):
            self.run_connect(confirm=token, resume=True, **self.inputs())
        self.assertEqual(rotation.read_intent(self.state)['verifyStep'], 2)
        # Twin: before step 2 the removal never ran, so a bound cluster refuses.
        self.setUp()
        token = self.removed_before_save()
        intent = rotation.read_intent(self.state)
        intent['verifyStep'] = 1
        rotation.save(self.adapter(), intent)
        with self.assertRaisesRegex(rotation.Refused, 'layers-disagree: The authority ConfigMap records the installation bound'):
            self.run_connect(confirm=token, resume=True, **self.inputs())

    def test_a_concurrent_unbound_is_not_admitted_at_step_2(self):
        # #1801 (S7c delta audit): after the removal, a concurrent disconnect
        # writes binding-state=unbound while the marker stays absent. At step
        # 2 that is not the crash signature (both absent): --resume refuses
        # and leaves the disconnect's unbound in place, nothing changed.
        token = self.removed_before_save()
        self.update(lambda c: c['configmaps'][AUTHORITY]['metadata'].setdefault('annotations', {}).update(
            {rotation.BINDING_STATE_ANNOTATION: 'unbound'}))
        before = self.cluster()
        with self.assertRaisesRegex(rotation.Refused, 'layers-disagree: The connect marker is absent'):
            self.run_connect(confirm=token, resume=True, **self.inputs())
        after = self.cluster()
        for document in (before, after):
            document['log'] = []
        self.assertEqual(after, before, 'a refused resume changed the cluster')
        self.assertEqual(self.annotations()[rotation.BINDING_STATE_ANNOTATION], 'unbound')
        self.assertEqual(rotation.read_intent(self.state)['verifyStep'], 2)
        # An explicit binding-state=bound (written out of band; no writer
        # writes it) is not the signature either: the key must be absent.
        self.update(lambda c: c['configmaps'][AUTHORITY]['metadata']['annotations'].update(
            {rotation.BINDING_STATE_ANNOTATION: 'bound'}))
        before = self.cluster()
        with self.assertRaisesRegex(rotation.Refused, 'layers-disagree: The authority ConfigMap records the installation bound'):
            self.run_connect(confirm=token, resume=True, **self.inputs())
        after = self.cluster()
        for document in (before, after):
            document['log'] = []
        self.assertEqual(after, before, 'a refused resume changed the cluster')
        self.assertEqual(rotation.read_intent(self.state)['verifyStep'], 2)
        # #1804 audit low (N3 twin): binding-state absent but this plan's own
        # marker present is not the signature either (half of one annotate).
        plan_ = rotation.read_intent(self.state)['plan']
        self.update(lambda c: c['configmaps'][AUTHORITY]['metadata']['annotations'].pop(rotation.BINDING_STATE_ANNOTATION))
        self.update(lambda c: c['configmaps'][AUTHORITY]['metadata']['annotations'].update(
            {rotation.CONNECT_PLAN_ANNOTATION: token, rotation.CONNECT_TARGET_ANNOTATION: plan_['target']}))
        before = self.cluster()
        with self.assertRaisesRegex(rotation.Refused, 'layers-disagree: The authority ConfigMap records the installation bound'):
            self.run_connect(confirm=token, resume=True, **self.inputs())
        after = self.cluster()
        for document in (before, after):
            document['log'] = []
        self.assertEqual(after, before, 'a refused resume changed the cluster')
        self.assertEqual(rotation.read_intent(self.state)['verifyStep'], 2)
        # Twin: the exact crash signature (both absent) is admitted.
        self.setUp()
        token = self.removed_before_save()
        self.assert_connected(self.run_connect(confirm=token, resume=True, **self.inputs()))


class AbandonTests(ConnectHarness):
    def test_a_connect_stopped_at_mark_is_abandoned(self):
        self.allow_other()
        token = self.interrupted('credentials')
        # Back to mark's state: the marker set, the token active, no effect.
        intent = rotation.read_intent(self.state)
        intent['phase'] = 'mark'
        intent['completed'].pop('mark')
        rotation.save(self.adapter(), intent)
        result = self.closing('abandon', token)
        self.assertEqual((result['abandoned'], result['token']), (True, 'active'))
        plan_, = self.plans()
        self.assertEqual(plan_['state'], 'aborted')
        self.assert_parked()
        self.assertTrue(Path(result['record']).is_file())
        self.assertIsNone(rotation.read_intent(self.state))

    def abandoned_at_mark(self):
        """A connect interrupted at mark (its token registered and the marker
        set, no other effect), then abandoned: the token aborted."""
        token = self.interrupted('credentials')
        intent = rotation.read_intent(self.state)
        intent['phase'] = 'mark'
        intent['completed'].pop('mark')
        rotation.save(self.adapter(), intent)
        self.closing('abandon', token)
        return token, intent['plan']

    def test_the_same_inputs_plan_a_new_attempt_after_an_abandon(self):
        # CodeRabbit on #1782: an abandon at mark aborts the token and changes
        # nothing the plan reads once the target's merge rule exists (the
        # first validate created it, so the first re-plan adopts it), so the
        # same inputs plan the same binding again; the attempt moves the
        # digest past the aborted token.
        self.allow_other()
        self.abandoned_at_mark()
        second, plan_ = self.abandoned_at_mark()
        self.assertEqual((plan_['attempt'], plan_['ruleset']['action']), (0, 'adopt'))
        planned = self.planned_connect()
        self.assertNotEqual(planned['confirm'], second)
        self.assertEqual(planned['plan']['attempt'], 1)
        self.assertEqual(dict(planned['plan'], attempt=0), plan_)
        # Stable between --plan and --confirm: a second --plan is the same.
        self.assertEqual(self.planned_connect()['confirm'], planned['confirm'])
        # The aborted token is never replayed.
        with self.assertRaisesRegex(rotation.Refused, 'does not match the current plan'):
            self.run_connect(confirm=second, **self.inputs())
        self.assert_connected(self.run_connect(confirm=planned['confirm'], **self.inputs()))
        self.assertEqual([plan_['state'] for plan_ in self.plans()], ['aborted', 'aborted', 'connected'])

    def test_an_unclosed_attempt_keeps_its_digest(self):
        # Twin: with no closed token the attempt stays 0, plan after plan.
        self.allow_other()
        planned = self.planned_connect()
        self.assertEqual(planned['plan']['attempt'], 0)
        self.assertEqual(self.planned_connect()['confirm'], planned['confirm'])

    def test_the_same_inputs_plan_a_new_attempt_after_a_connect_and_disconnect(self):
        # #1801 B1: a restore connected, then the real disconnect parks the
        # same binding again, so --restore re-plans the same inputs. The
        # connected token counts as closed: the attempt moves to 1.
        first = self.planned_connect(restore=True)
        self.assertEqual(first['plan']['attempt'], 0)
        self.assert_connected(self.run_connect(confirm=first['confirm'], **self.inputs(restore=True)),
                              target=TARGET, restore=True)
        self.confirmed()
        self.assert_parked()
        # The Helm revision is a plan input and every upgrade advances it,
        # so the inputs repeat only once the release history restarts (a
        # reinstall): the fixture restarts it at the first plan's revision,
        # the newest entry the current release.
        revision = first['plan']['runtime']['helmRevision']

        def restart(cluster):
            cluster['revisions'] = cluster['revisions'][:revision - 1] + [{
                'values': cluster['release'], 'chart': cluster['revisions'][-1]['chart']}]
        self.update(restart)
        again = self.planned_connect(restore=True)
        self.assertEqual(again['plan']['attempt'], 1)
        self.assertNotEqual(again['confirm'], first['confirm'])
        # The same inputs: only the attempt differs.
        self.assertEqual(dict(again['plan'], attempt=0), first['plan'])
        # Stable between --plan and --confirm (the second connect itself is
        # the path test_the_same_inputs_plan_a_new_attempt_after_an_abandon runs).
        self.assertEqual(self.planned_connect(restore=True)['confirm'], again['confirm'])
        # #1804 audit low: the attempt-1 restore itself connects, and its
        # token is a new row beside the first connected one.
        self.assert_connected(self.run_connect(confirm=again['confirm'], **self.inputs(restore=True)),
                              target=TARGET, restore=True)
        self.assertEqual([plan_['state'] for plan_ in self.plans()], ['connected', 'connected'])

    def test_past_mark_an_active_token_needs_rollback(self):
        self.allow_other()
        token = self.interrupted('identities')
        with self.assertRaisesRegex(rotation.Refused, '--rollback --confirm ' + token):
            self.closing('abandon', token)

    def test_an_aborted_token_is_abandoned_once_the_runtime_is_parked(self):
        self.allow_other()
        token = self.interrupted('credentials')
        BarrierTests.abort_token(self, token)
        result = self.closing('abandon', token)
        self.assertEqual((result['abandoned'], result['token']), (True, 'aborted'))
        self.assert_parked()

    def test_an_aborted_token_with_a_runtime_not_parked_refuses(self):
        self.allow_other()
        token = self.interrupted('record')
        BarrierTests.abort_token(self, token)
        with self.assertRaisesRegex(rotation.Refused, 'runtime-not-parked'):
            self.closing('abandon', token)
        self.assertIsNotNone(rotation.read_intent(self.state))


    def closed_records(self):
        directory = self.state / connection.CLOSED
        return sorted(path.name for path in directory.iterdir()) if directory.is_dir() else []

    def test_an_aborted_token_with_credentials_still_moved_refuses(self):
        # #1801 L1 (mutant Y2): aborted after its credentials phase, the
        # runtime is still parked but the credentials name the target: V2
        # alone would pass, the credentials check refuses.
        self.allow_other()
        token = self.interrupted('identities')
        self.assertEqual(self.credentials(), {name: OTHER for name in rotation.CREDENTIALS})
        parked = rotation.read_intent(self.state)['plan']['source']['repository']
        self.assertNotEqual(parked, OTHER)
        BarrierTests.abort_token(self, token)
        with self.assertRaisesRegex(rotation.Refused, 'runtime-not-parked.*credentials not scoped to ' + re.escape(parked)):
            self.closing('abandon', token)
        self.assertIsNotNone(rotation.read_intent(self.state))
        self.assertEqual(self.closed_records(), [])
        self.assertEqual(self.annotations()[rotation.CONNECT_PLAN_ANNOTATION], token)
        # Twin: once rolled back (credentials scoped to the parked
        # repository again), the same aborted connect closes.
        self.closing('rollback', token)
        self.assert_parked()

    def test_a_marker_removal_never_confirmed_archives_nothing(self):
        # #1801 L2 (mutant Y15): three conflicting annotates, then the final
        # re-read still finds the marker: refused, nothing archived (I3).
        self.allow_other()
        token = self.interrupted('credentials')
        intent = rotation.read_intent(self.state)
        intent['phase'] = 'mark'
        intent['completed'].pop('mark')
        rotation.save(self.adapter(), intent)
        calls = []

        def conflict(adapter, resource, *pairs, overwrite=False):
            calls.append(pairs)
            return False
        with patch.object(connection, 'annotate', conflict), \
                self.assertRaisesRegex(rotation.Refused, 'marker removal was not confirmed; nothing was archived'):
            self.closing('abandon', token)
        self.assertEqual(len(calls), 3)
        self.assertEqual(self.closed_records(), [])
        self.assertIsNotNone(rotation.read_intent(self.state))
        self.assertEqual(self.annotations()[rotation.CONNECT_PLAN_ANNOTATION], token)
        # Twin: without the conflict the same command removes and archives.
        result = self.closing('abandon', token)
        self.assertTrue(result['abandoned'])
        self.assertEqual(len(self.closed_records()), 1)
        self.assertNotIn(rotation.CONNECT_PLAN_ANNOTATION, self.annotations())


class RollbackTests(ConnectHarness):
    def test_a_connect_past_the_upgrade_rolls_back_to_the_parked_runtime(self):
        self.allow_other()
        token = self.interrupted('record')
        self.assertEqual(self.credentials()[rotation.CREDENTIALS[0]], OTHER)
        result = self.closing('rollback', token)
        self.assertTrue(result['rolledBack'])
        self.assert_parked()
        plan_, = self.plans()
        self.assertEqual(plan_['state'], 'aborted')
        self.assertIsNone(rotation.read_intent(self.state))
        # The installation connects again afterwards.
        self.assert_connected(self.connected())

    def test_an_aborted_token_rolls_back_too(self):
        self.allow_other()
        token = self.interrupted('record')
        BarrierTests.abort_token(self, token)
        self.closing('rollback', token)
        self.assert_parked()

    def test_a_recorded_connect_is_not_rolled_back(self):
        self.allow_other()
        token = self.interrupted('record', True)
        with self.assertRaisesRegex(rotation.Refused, 'plan-connected'):
            self.closing('rollback', token)

    def test_before_mark_it_is_abandoned_instead(self):
        self.allow_other()
        token = self.interrupted('mark')
        with self.assertRaisesRegex(rotation.Refused, 'abandon it instead'):
            self.closing('rollback', token)


class RecoverTests(ConnectHarness):
    def test_a_recorded_connect_whose_intent_is_lost_finishes_forward(self):
        self.allow_other()
        token = self.interrupted('record', True)
        self.lose_intent()
        result = self.closing('recover', token)
        self.assertEqual((result['recovered'], result['target']), (True, OTHER))
        cluster = self.cluster()
        live = json.loads(cluster['configmaps'][AUTHORITY]['data']['policy.json'])
        self.assertEqual((live['repository'], live['freeze']), (OTHER, False))
        self.assertNotIn(rotation.BINDING_STATE_ANNOTATION, self.annotations())
        self.assertNotIn(rotation.CONNECT_PLAN_ANNOTATION, self.annotations())
        self.assertEqual(rotation.served_record(self.state)['repository'], OTHER)
        self.assertIsNone(rotation.unbound_record(self.state))
        self.assertTrue(Path(result['record']).is_file())

    def recovered_with_grant(self, delivering=True, environment=None):
        """A connect to OTHER under an allowlist entry granting delivery,
        recorded, its intent lost, then recovered with the release
        delivering (or not)."""
        live = json.loads(self.cluster()['configmaps'][AUTHORITY]['data']['policy.json'])
        grant = {'environment': environment or live['environment'], 'optionsSHA256': 'a' * 64}
        self.record(allowlist_document(allowlist_entry(OTHER, self.other_sha(), delivery=grant)))
        token = self.interrupted('record', True)
        self.lose_intent()
        self.update(lambda c: c['release'].update(delivery={'enabled': delivering}))
        self.closing('recover', token)
        return token, grant

    def test_a_recovered_connect_is_archived_as_a_finished_one(self):
        # CodeRabbit on #1782: delivery after a recovery reads the finished
        # connect's history record, its phase done, its kept grant and entry.
        token, grant = self.recovered_with_grant()
        record = rotation.archived(self.state)[-1]
        self.assertEqual((record['planDigest'], record['phase'], rotation.record_kind(record)), (token, rotation.DONE, 'connect'))
        plan_ = rotation.granting_plan(self.state, SimpleNamespace(repository=OTHER), None)
        self.assertEqual(plan_, record['plan'])
        self.assertEqual(rotation.kept_delivery_grant(plan_), grant)
        # The delivery collision history verifies its manifest.
        validated = record['completed']['validate']
        self.assertEqual(rotation.manifest_digest(project_install.load(validated['manifestPath'], OTHER)),
                         validated['manifestSHA256'])
        self.assertIn(record, rotation.strict_history(self.state))

    def test_a_recovered_connect_keeps_no_grant_the_release_does_not_use(self):
        # Twins: the release does not deliver, or the grant is for another
        # environment: archived finished, but no kept grant.
        for delivering, environment in ((False, None), (True, 'ai-sdlc-other-environment')):
            with self.subTest(delivering=delivering, environment=environment):
                self.setUp()
                token, _ = self.recovered_with_grant(delivering, environment) if delivering is False else self.recovered_unused(environment)
                record = rotation.archived(self.state)[-1]
                self.assertEqual((record['planDigest'], record['phase']), (token, rotation.DONE))
                self.assertIsNone(rotation.kept_delivery_grant(record['plan']))
                self.assertNotIn('validate', record['completed'])

    def recovered_unused(self, environment):
        live = json.loads(self.cluster()['configmaps'][AUTHORITY]['data']['policy.json'])
        self.record(allowlist_document(allowlist_entry(OTHER, self.other_sha(), delivery={
            'environment': environment, 'optionsSHA256': 'a' * 64})))
        token = self.interrupted('record', True)
        self.lose_intent()
        # Delivering under a grant of another environment: the recovery still
        # finishes (the entry grants delivery), but keeps no grant for it.
        self.update(lambda c: c['release'].update(delivery={'enabled': True}))
        self.closing('recover', token)
        self.assertNotEqual(live['environment'], environment)
        return token, None

    def test_a_recovered_home_target_keeps_no_grant(self):
        # #1801 C1: the plan keeps a delivery grant only for a non-home
        # target; a recovery does the same. The recorded home is the target
        # here (its entry grants delivery, the release delivers): archived
        # finished, no kept grant, no manifest copy.
        live = json.loads(self.cluster()['configmaps'][AUTHORITY]['data']['policy.json'])
        self.record(allowlist_document(allowlist_entry(OTHER, self.other_sha(), delivery={
            'environment': live['environment'], 'optionsSHA256': 'a' * 64})))
        token = self.interrupted('record', True)
        self.lose_intent()
        rotation.write_state(self.state / rotation.HOME, {'version': rotation.HOME_VERSION, 'repository': OTHER})
        self.update(lambda c: c['release'].update(delivery={'enabled': True}))
        self.closing('recover', token)
        record = rotation.archived(self.state)[-1]
        self.assertEqual((record['planDigest'], record['phase'], record['plan']['home']), (token, rotation.DONE, OTHER))
        self.assertNotIn('deliveryGrant', record['plan'])
        self.assertIsNone(rotation.kept_delivery_grant(record['plan']))
        self.assertNotIn('validate', record['completed'])
        # Twin: the same recovery for a non-home target keeps the grant
        # (test_a_recovered_connect_is_archived_as_a_finished_one).

    def test_an_unrecordable_manifest_with_a_kept_grant_refuses_before_any_effect(self):
        # #1801 C5 (and C2, the read-back): the grant is kept, but the
        # installed manifest is not JSON, or is JSON the collision history
        # cannot load back. --recover refuses before verify's steps: no
        # annotation, value or deployment changed, nothing archived.
        live = json.loads(self.cluster()['configmaps'][AUTHORITY]['data']['policy.json'])
        for installed in ('{not json', '{}'):
            with self.subTest(installed=installed):
                self.setUp()
                self.record(allowlist_document(allowlist_entry(OTHER, self.other_sha(), delivery={
                    'environment': live['environment'], 'optionsSHA256': 'a' * 64})))
                token = self.interrupted('record', True)
                self.lose_intent()

                def edit(cluster):
                    cluster['release'].update(delivery={'enabled': True})
                    cluster['release'].setdefault('project', {}).update(manifestJSON=installed)
                    # The fake's newest revision mirrors the release.
                    if cluster.get('revisions'):
                        cluster['revisions'][-1]['values'] = cluster['release']
                self.update(edit)
                before = self.cluster()
                history = sorted((self.state / rotation.HISTORY).glob('*')) if (self.state / rotation.HISTORY).exists() else []
                with self.assertRaisesRegex(rotation.Refused, 'installed project manifest cannot be recorded'):
                    self.closing('recover', token)
                after = self.cluster()
                for document in (before, after):
                    document['log'] = []
                    document.pop('offlineCalls', None)
                self.assertEqual(after, before, 'a refused recovery changed the cluster')
                self.assertEqual(self.annotations()[rotation.BINDING_STATE_ANNOTATION], 'unbound')
                self.assertEqual(self.annotations()[rotation.CONNECT_PLAN_ANNOTATION], token)
                self.assertEqual(sorted((self.state / rotation.HISTORY).glob('*'))
                                 if (self.state / rotation.HISTORY).exists() else [], history)
                self.assertEqual(rotation.unbound_record(self.state)['repository'], TARGET)

    def test_a_recorded_restore_is_recovered_after_its_bound_upgrade(self):
        token = self.interrupted('record', True, restore=True)
        self.lose_intent()
        result = self.closing('recover', token)
        self.assertEqual((result['recovered'], result['target']), (True, TARGET))
        self.assertNotIn(rotation.BINDING_STATE_ANNOTATION, self.annotations())

    def test_an_active_token_is_not_recovered(self):
        self.allow_other()
        token = self.interrupted('identities')
        self.lose_intent()
        with self.assertRaisesRegex(rotation.Refused, 'plan-active.*S7b residual'):
            self.closing('recover', token)

    def test_a_policy_not_the_recorded_one_refuses(self):
        self.allow_other()
        token = self.interrupted('record', True)
        self.lose_intent()

        def change(cluster):
            authority = cluster['configmaps'][AUTHORITY]
            policy = json.loads(authority['data']['policy.json'])
            policy['autonomy'] = 'suggest'
            authority['data']['policy.json'] = json.dumps(policy, sort_keys=True)
        self.update(change)
        with self.assertRaisesRegex(rotation.Refused, 'layers-disagree.*Go revision'):
            self.closing('recover', token)

    def test_a_newest_row_not_this_connect_s_refuses(self):
        self.allow_other()
        token = self.interrupted('record', True)
        self.lose_intent()
        self.update(lambda c: c['database']['connections'][-1].update(reason='repository rotate elsewhere'))
        with self.assertRaisesRegex(rotation.Refused, 'layers-disagree.*not this connect'):
            self.closing('recover', token)

    def test_credentials_scoped_elsewhere_refuse(self):
        self.allow_other()
        token = self.interrupted('record', True)
        self.lose_intent()
        self.update(lambda c: c['secrets']['ai-sdlc-github-client'].update(
            data={'credential.json': base64.b64encode(base.credential(TARGET).encode()).decode()}))
        with self.assertRaisesRegex(rotation.Refused, 'not scoped to ' + OTHER):
            self.closing('recover', token)

    def test_with_the_intent_present_it_is_resumed_instead(self):
        self.allow_other()
        token = self.interrupted('record', True)
        with self.assertRaisesRegex(rotation.Refused, 'still here'):
            self.closing('recover', token)


class ClearMarkerTests(ConnectHarness):
    """--clear-marker: the marker unchanged for HEARTBEAT_TTL on the fake
    clock, then V2 (the runtime parked by content and pinned) before the
    credentials go back, the token is aborted and the marker removed."""

    def stale(self, phase='credentials', after=False):
        self.allow_other()
        token = self.interrupted(phase, after)
        self.lose_intent()
        return token

    def test_a_stale_marker_is_cleared_after_the_ttl(self):
        token = self.stale()
        start = self.now[0]
        result = self.closing('clear_marker', token)
        self.assertGreaterEqual(self.now[0] - start, connection.HEARTBEAT_TTL)
        self.assertTrue(result['markerCleared'])
        plan_, = self.plans()
        self.assertEqual(plan_['state'], 'aborted')
        self.assert_parked()
        self.assertTrue(Path(result['record']).is_file())

    def test_credentials_moved_to_the_target_are_scoped_back(self):
        token = self.stale('identities')
        self.assertEqual(self.credentials()[rotation.CREDENTIALS[0]], OTHER)
        self.closing('clear_marker', token)
        self.assert_parked()

    def test_a_heartbeat_during_the_watch_refuses_connect_live(self):
        token = self.stale()

        def sleep(seconds):
            self.now[0] += seconds
            if self.now[0] >= 300:
                self.update(lambda c: c['configmaps'][AUTHORITY]['metadata']['annotations'].update(
                    {rotation.CONNECT_HEARTBEAT_ANNOTATION: '12345'}))
        with self.assertRaisesRegex(rotation.Refused, 'connect-live'):
            self.closing('clear_marker', token, sleep=sleep)
        self.assertIn(rotation.CONNECT_PLAN_ANNOTATION, self.annotations())
        self.assertEqual(self.plans()[0]['state'], 'active')

    def test_v2_refuses_each_difference_and_keeps_the_marker(self):
        def policy_change(cluster):
            authority = cluster['configmaps'][AUTHORITY]
            policy = json.loads(authority['data']['policy.json'])
            policy['autonomy'] = 'suggest'
            authority['data']['policy.json'] = json.dumps(policy, sort_keys=True)

        def intake_change(cluster):
            config = json.loads(cluster['configmaps']['ai-sdlc-intake']['data']['config.json'])
            config['pollSeconds'] = config.get('pollSeconds', 60) + 1
            cluster['configmaps']['ai-sdlc-intake']['data']['config.json'] = json.dumps(config)

        def project_change(cluster):
            cluster['database']['connections'][-1]['projectSHA256'] = '8' * 64

        def scaled_up(cluster):
            cluster['deployments']['ai-sdlc-intake']['spec']['replicas'] = 1

        def images(cluster):
            cluster['release']['migrator'] = {'digest': 'sha256:' + 'f' * 64}

        def migrations(cluster):
            cluster['database']['migrations'] = ['0001_m.sql', '0002_m.sql']
        for name, change, expected in (('policy', policy_change, 'policy revision'),
                                       ('intake', intake_change, 'intake digest'),
                                       ('project', project_change, 'project digest'),
                                       ('scaled', scaled_up, 'not scaled down'), ('images', images, 'images'),
                                       ('migrations', migrations, 'migrations')):
            with self.subTest(name=name):
                self.setUp()
                token = self.stale()
                self.update(change)
                with self.assertRaisesRegex(rotation.Refused, 'runtime-not-parked.*' + expected):
                    self.closing('clear_marker', token)
                self.assertIn(rotation.CONNECT_PLAN_ANNOTATION, self.annotations())
                self.assertEqual(self.plans()[0]['state'], 'active')

    def test_a_bound_runtime_is_not_parked(self):
        token = self.stale('record')
        with self.assertRaisesRegex(rotation.Refused, 'runtime-not-parked'):
            self.closing('clear_marker', token)
        self.assertIn(rotation.CONNECT_PLAN_ANNOTATION, self.annotations())

    def test_a_connected_token_is_recovered_instead(self):
        token = self.stale('record', True)
        with self.assertRaisesRegex(rotation.Refused, 'plan-connected.*--recover'):
            self.closing('clear_marker', token)

    def test_another_plan_s_marker_is_not_cleared(self):
        token = self.stale()
        self.update(lambda c: c['configmaps'][AUTHORITY]['metadata']['annotations'].update(
            {rotation.CONNECT_PLAN_ANNOTATION: 'b' * 64}))
        with self.assertRaisesRegex(rotation.Refused, 'marker-changed'):
            self.closing('clear_marker', token)


class RenderPinTests(ConnectHarness):
    def pre_disconnect(self):
        revisions = self.cluster()['revisions']
        return max(number for number, item in enumerate(revisions, 1)
                   if (item['values'].get('runtime') or {}).get('unbound') is not True)

    def assert_pin_refused(self, pattern, restore=False):
        if not restore:
            self.allow_other()
        with self.assertRaisesRegex(rotation.Refused, pattern):
            self.planned_connect(restore=restore)

    def test_the_pin_holds_for_the_live_release(self):
        self.allow_other()
        self.assertEqual(self.planned_connect()['plan']['runtime']['helmRevision'], len(self.cluster()['revisions']))
        self.assertTrue(self.planned_connect(restore=True)['plan']['restore'])

    def test_images_not_the_lock_s(self):
        self.lock['migrator'] = {'digest': 'sha256:' + '1' * 64}
        self.assert_pin_refused('runtime-differs.*images')

    def test_a_release_installed_from_another_chart_tree(self):
        self.update(lambda c: c['release'].update(installer={'chartTreeSHA': '2' * 64}))
        self.assert_pin_refused('runtime-differs.*chartTreeSHA')

    def test_a_recorded_chart_tree_equal_to_the_checkout_s_holds(self):
        tree = install.chart_tree_sha('kind', 'verification')
        self.update(lambda c: c['release'].update(installer={'chartTreeSHA': tree}))
        self.allow_other()
        self.assertEqual(self.planned_connect()['plan']['runtime']['chartTreeSHA'], tree)

    def test_a_checkout_that_renders_differently(self):
        self.update(lambda c: c.update(checkoutChart='chart-2'))
        self.assert_pin_refused('runtime-differs.*renders the live values differently.*ConfigMap/ai-sdlc-rendered')

    def test_the_restore_compares_the_pre_disconnect_revision(self):
        def installed_elsewhere(cluster):
            cluster['revisions'][self.pre_disconnect() - 1]['chart'] = 'chart-0'
        self.update(installed_elsewhere)
        self.assert_pin_refused('runtime-differs.*pre-disconnect', restore=True)

    def test_a_pruned_pre_disconnect_revision_is_unverifiable(self):
        self.update(lambda c: c.update(prunedRevisions=list(range(1, self.pre_disconnect() + 1))))
        self.assert_pin_refused('runtime-unverifiable.*pruned', restore=True)

    def test_to_needs_the_lock_commit_in_the_checkout(self):
        with patch.object(connection, 'git', fake_git(commit=False)):
            self.assert_pin_refused('runtime-unverifiable.*not in the checkout')

    def test_to_needs_a_clean_chart(self):
        with patch.object(connection, 'git', fake_git(status=' M runtime/k8s/deploy/helm/x\n')):
            self.assert_pin_refused('runtime-differs.*uncommitted')

    def test_to_needs_the_lock_commit_s_tree(self):
        with patch.object(connection, 'git', fake_git(tree='tree-2')):
            self.assert_pin_refused('runtime-differs.*differs from the image lock')

    def test_documents_normalize_only_the_revision_named_job(self):
        a = ('---\n# Source: x\napiVersion: batch/v1\nkind: Job\nmetadata:\n  name: ai-sdlc-migrate-3\n'
             '  labels:\n    app.kubernetes.io/component: migrator\n')
        b = a.replace('migrate-3', 'migrate-1').replace('# Source: x', '# Source: y')
        self.assertEqual(connection.compare_renders(a, b, 3), [])
        c = b.replace('batch/v1', 'batch/v2')
        self.assertTrue(connection.compare_renders(a, c, 3))
        other = a.replace('component: migrator', 'component: other')
        self.assertTrue(connection.compare_renders(other, other.replace('migrate-3', 'migrate-1'), 3),
                        'only the migrator Job is renamed')


class HeartbeatTests(ConnectHarness):
    def marked(self):
        self.allow_other()
        token = self.interrupted('credentials')
        return token, rotation.read_intent(self.state)

    def test_a_tick_refreshes_at_the_read_version(self):
        token, intent = self.marked()
        wall = [5000]
        beat = connection.Heartbeat(self.adapter(), intent, {'wallclock': lambda: wall[0]})
        version = self.cluster()['configmaps'][AUTHORITY]['metadata']['resourceVersion']
        self.assertTrue(beat.tick())
        self.assertEqual(self.annotations()[rotation.CONNECT_HEARTBEAT_ANNOTATION], '5000')
        self.assertEqual(int(self.cluster()['configmaps'][AUTHORITY]['metadata']['resourceVersion']), int(version) + 1)
        self.assertFalse(beat.lost)

    def test_a_marker_taken_over_is_lost(self):
        token, intent = self.marked()
        self.update(lambda c: c['configmaps'][AUTHORITY]['metadata']['annotations'].update(
            {rotation.CONNECT_PLAN_ANNOTATION: 'c' * 64}))
        beat = connection.Heartbeat(self.adapter(), intent, {})
        self.assertFalse(beat.tick())
        self.assertTrue(beat.lost)
        with self.assertRaisesRegex(rotation.Refused, 'marker-changed'):
            connection.barrier(self.adapter(), intent, 'identities', beat)

    def test_the_thread_beats_until_stopped(self):
        token, intent = self.marked()
        waits = []

        def wait(seconds):
            waits.append(seconds)
            if len(waits) >= 3:
                beat.stopped.set()
                return True
            return False
        beat = connection.Heartbeat(self.adapter(), intent, {'heartbeatWait': wait, 'wallclock': lambda: 7})
        beat.start()
        beat.thread.join(timeout=60)
        beat.stop()
        self.assertEqual(waits, [connection.HEARTBEAT_INTERVAL] * 3)
        self.assertEqual(beat.ticks, 2)

    def test_the_marker_is_created_only_once(self):
        token, intent = self.marked()
        resource = connection.authority(self.adapter())
        self.assertFalse(connection.annotate(self.adapter(), resource, rotation.CONNECT_PLAN_ANNOTATION + '=' + 'd' * 64),
                         'an existing marker is never overwritten')
        stale = dict(resource, metadata=dict(resource['metadata'], resourceVersion='1'))
        self.assertFalse(connection.annotate(self.adapter(), stale, 'x=1'), 'a stale version is refused')


class RollbackCandidatesTests(ConnectHarness):
    def test_the_unbound_revision_binds_and_the_bound_one_does_not(self):
        start = len(self.cluster()['log'])
        with contextlib.redirect_stderr(io.StringIO()):
            report = connection.rollback_candidates(self.adapter())
        verdicts = {item['revision']: item for item in report['candidates']}
        newest = len(self.cluster()['revisions'])
        self.assertTrue(verdicts[newest]['binds'])
        self.assertFalse(verdicts[1]['binds'])
        self.assertIn('not unbound', verdicts[1]['differs'])
        self.assertEqual(report['parkedOn'], TARGET)
        self.assertFalse([e for e in self.cluster()['log'][start:] if e[0] == 'helm' and 'upgrade' in e], 'read-only')
        self.assertEqual(len(self.cluster()['revisions']), newest, 'read-only')


class ExpectationTests(ConnectHarness):
    def test_every_phase_and_done_has_an_expectation(self):
        self.assertEqual(set(connection.EXPECTATIONS), set(connection.PHASES) | {rotation.DONE})
        for phase, expected in connection.EXPECTATIONS.items():
            self.assertEqual(set(expected), {'cluster', 'marker', 'token'}, phase)

    def test_another_plan_s_marker_refuses_on_resume(self):
        self.allow_other()
        token = self.interrupted('identities')
        self.update(lambda c: c['configmaps'][AUTHORITY]['metadata']['annotations'].update(
            {rotation.CONNECT_PLAN_ANNOTATION: 'e' * 64}))
        with self.assertRaisesRegex(rotation.Refused, 'marker-changed'):
            self.run_connect(confirm=token, resume=True, **self.inputs())

    def test_a_bound_annotation_before_verify_disagrees(self):
        self.allow_other()
        token = self.interrupted('record')
        self.update(lambda c: c['configmaps'][AUTHORITY]['metadata']['annotations'].pop(rotation.BINDING_STATE_ANNOTATION))
        with self.assertRaisesRegex(rotation.Refused, 'layers-disagree'):
            self.run_connect(confirm=token, resume=True, **self.inputs())


class AllowlistInterplayTests(ConnectHarness):
    def test_removing_the_target_of_an_interrupted_connect_is_refused(self):
        import install_repository_allowlist as allowlist_command
        self.allow_other()
        self.interrupted('credentials')
        with self.assertRaisesRegex(rotation.Refused, 'repository connect to ' + OTHER):
            allowlist_command.plan(self.adapter(), 'remove', OTHER, reason='remove it')


class HomeBindingKindTests(base.RotationHarness):
    """The home binding is read from rotation records only (#1757 S7c): a
    disconnect's or connect's record is never its newest match, an unknown
    operation refuses, and a home disconnect never overwrites it."""

    def test_only_a_rotation_record_selects_the_home_binding(self):
        self.confirmed()
        path, binding, record = rotation.home_binding(self.adapter(), HOME, UID)
        self.assertEqual(rotation.record_kind(record), 'rotation')
        history = self.state / rotation.HISTORY
        for operation, extra in (('disconnect', {}), ('connect', {'connect': True})):
            later = copy.deepcopy(record)
            later['plan'] = dict(later['plan'], operation=operation, **extra)
            later['planDigest'] = rotation.digest(later['plan'])
            later['finishedAt'] = '2099-01-01T00:00:00Z'
            rotation.write_state(history / (later['planDigest'] + '.json'), later)
            self.assertEqual(rotation.home_binding(self.adapter(), HOME, UID)[2]['planDigest'], record['planDigest'], operation)
        # Twin: a later rotation record with the same binding is selected.
        twin = copy.deepcopy(record)
        twin['planDigest'] = 'f' * 64
        twin['finishedAt'] = '2099-02-01T00:00:00Z'
        rotation.write_state(history / (twin['planDigest'] + '.json'), twin)
        self.assertEqual(rotation.home_binding(self.adapter(), HOME, UID)[2]['planDigest'], 'f' * 64)
        unknown = dict(copy.deepcopy(record), planDigest='9' * 64)
        unknown['plan'] = dict(unknown['plan'], operation='teleport')
        rotation.write_state(history / (unknown['planDigest'] + '.json'), unknown)
        with self.assertRaisesRegex(rotation.Refused, 'Unsupported repository operation'):
            rotation.home_binding(self.adapter(), HOME, UID)


class HomeDisconnectSnapshotTests(dbase.DisconnectHarness):
    served = HOME

    def test_a_home_disconnect_never_overwrites_the_recorded_home_binding(self):
        path = rotation.binding_path(self.state, HOME)
        rotation.write_state(path, {'recorded': 'by a rotation'})
        before = path.read_bytes()
        result = self.confirmed()
        self.assertEqual(path.read_bytes(), before)
        record = rotation.read_state(self.state / rotation.HISTORY / (result['planDigest'] + '.json'))
        snapshot = record['completed']['snapshot']['path']
        self.assertEqual(snapshot, str(rotation.disconnect_binding_path(self.state, HOME, result['planDigest'])))
        self.assertTrue(Path(snapshot).is_file())


def authority_resource(state=None, marker=None):
    annotations = {}
    if state:
        annotations[rotation.BINDING_STATE_ANNOTATION] = state
    if marker:
        annotations.update({rotation.CONNECT_PLAN_ANNOTATION: marker[0], rotation.CONNECT_TARGET_ANNOTATION: marker[1],
                            rotation.CONNECT_HEARTBEAT_ANNOTATION: '1'})
    return {'metadata': {'name': AUTHORITY, 'annotations': annotations}}


def connect_intent(digest='a' * 64, target=OTHER):
    return {'planDigest': digest, 'plan': {'operation': 'connect', 'connect': True, 'target': target}}


class GateTests(unittest.TestCase):
    """The in-cluster gate (E2, E3, E6): a connect's installer run is
    admitted on an unbound cluster only with its own marker; the marker
    refuses every other run, bound or unbound."""

    def test_the_connect_run_needs_its_own_marker(self):
        intent = connect_intent()
        rotation.refuse_unbound_cluster(authority_resource('unbound', ('a' * 64, OTHER)), intent)
        for marker, pattern in ((None, 'needs its cluster marker'), (('b' * 64, OTHER), 'marker-changed'),
                                (('a' * 64, TARGET), 'marker-changed')):
            with self.subTest(marker=marker), self.assertRaisesRegex(rotation.Refused, pattern):
                rotation.refuse_unbound_cluster(authority_resource('unbound', marker), intent)

    def test_a_plain_run_is_refused_while_unbound_or_marked(self):
        with self.assertRaisesRegex(rotation.Refused, 'binding-state=unbound'):
            rotation.refuse_unbound_cluster(authority_resource('unbound', ('a' * 64, OTHER)))
        with self.assertRaisesRegex(rotation.Refused, 'holds the authority ConfigMap'):
            rotation.refuse_unbound_cluster(authority_resource(None, ('a' * 64, OTHER)))
        # Twin: a bound cluster without a marker admits the run.
        rotation.refuse_unbound_cluster(authority_resource(None))

    def test_a_forged_connect_intent_without_a_marker_is_refused(self):
        forged = connect_intent()
        with self.assertRaisesRegex(rotation.Refused, 'needs its cluster marker'):
            rotation.refuse_unbound_cluster(authority_resource('unbound'), forged)
        not_connect = dict(forged, plan=dict(forged['plan'], connect=False))
        with self.assertRaisesRegex(rotation.Refused, 'binding-state=unbound'):
            rotation.refuse_unbound_cluster(authority_resource('unbound', ('a' * 64, OTHER)), not_connect)

    def test_the_live_writers_read_the_same_gate(self):
        resource = authority_resource('unbound', ('a' * 64, OTHER))
        run = lambda args, **kwargs: SimpleNamespace(stdout=json.dumps(resource))  # noqa: E731
        with self.assertRaisesRegex(rotation.Refused, 'binding-state=unbound'):
            rotation.refuse_unbound_live(run, ['kubectl'])

    def test_a_partial_marker_is_never_taken_for_none(self):
        resource = authority_resource('unbound')
        resource['metadata']['annotations'][rotation.CONNECT_PLAN_ANNOTATION] = 'a' * 64
        with self.assertRaises(rotation.Refused):
            rotation.refuse_unbound_cluster(resource, connect_intent())


class ReplayTests(ConnectHarness):
    """E12/E13: an archived intent put back, or another cluster's, admits
    nothing."""

    def test_a_replayed_abandoned_intent_is_refused_by_its_token(self):
        self.allow_other()
        token = self.interrupted('credentials')
        BarrierTests.abort_token(self, token)
        archived = Path(self.closing('abandon', token)['record'])
        intent = rotation.read_state(archived)
        intent.pop('closed')
        intent.pop('checked', None)
        rotation.save(self.adapter(), intent)
        # The layers refuse first (its marker is gone), the token after.
        with self.assertRaisesRegex(rotation.Refused, 'layers-disagree.*marker is absent|plan-aborted'):
            self.run_connect(confirm=token, resume=True, **self.inputs())
        self.assert_parked()

    def test_another_cluster_s_intent_is_refused(self):
        self.allow_other()
        token = self.interrupted('credentials')
        self.update(lambda c: c.update(uid='11111111-2222-4333-8444-555555555555'))
        with self.assertRaisesRegex(rotation.Refused, 'Cluster identity (changed|differs)'):
            self.run_connect(confirm=token, resume=True, **self.inputs())


class SplitBrainTests(ConnectHarness):
    """A live connect and --clear-marker: the token decides, in both orders."""

    def test_a_cleared_marker_stops_the_stalled_connect(self):
        self.allow_other()
        token = self.interrupted('credentials')
        intent = rotation.read_intent(self.state)
        # The recovering machine does not see the intent (another host).
        self.lose_intent()
        self.closing('clear_marker', token)
        rotation.save(self.adapter(), intent)
        with self.assertRaisesRegex(rotation.Refused, 'plan-aborted|marker'):
            self.run_connect(confirm=token, resume=True, **self.inputs())
        self.assert_parked()

    def test_a_recorded_connect_is_never_cleared(self):
        self.allow_other()
        token = self.interrupted('record', True)
        intent = rotation.read_intent(self.state)
        self.lose_intent()
        with self.assertRaisesRegex(rotation.Refused, 'plan-connected'):
            self.closing('clear_marker', token)
        rotation.save(self.adapter(), intent)
        self.assert_connected(self.run_connect(confirm=token, resume=True, **self.inputs()))


class FrontDoorTests(unittest.TestCase):
    FLAGS = ['--to', OTHER, '--project-manifest', 'm.json', '--plan']

    def test_local_and_openshift_parse_and_drive_alike(self):
        import openshift_up
        import test_install_rotation
        seen = []

        def fake(adapter, args, context=None):
            seen.append({'adapter': adapter, 'values': (args.to, str(args.project_manifest), args.plan, args.restore,
                                                        args.confirm, args.rollback_candidates)})
            return {'planned': True}
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            kubeconfig = root / 'kubeconfig'
            kubeconfig.write_text('{}')
            config = test_install_rotation.openshift_home()
            config['kubeconfig'] = str(kubeconfig)
            upstream = root / 'upstream.json'
            upstream.write_text('{}')
            config['install']['modelUpstream'] = str(upstream)
            path = root / 'openshift.json'
            path.write_text(json.dumps(config))
            with patch.dict(os.environ, {'XDG_STATE_HOME': str(root / 'state')}), \
                    patch.object(connection, 'run_from_args', fake), \
                    patch.object(openshift_up, 'activate_operator_credential', lambda c, *a: c), \
                    patch.object(rotation, 'local_adapter', lambda path_, extra=(): SimpleNamespace(
                        platform='kind', options={})), contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(openshift_up.main(['repository', 'connect', '--config', str(path)] + self.FLAGS,
                                                   binaries={'kubectl': 'kubectl', 'helm': 'helm'}), 0)
                self.assertEqual(rotation.main(['connect', '--config', str(root / 'local.json')] + self.FLAGS), 0)
        openshift, local = seen
        self.assertEqual(openshift['values'], local['values'])
        self.assertEqual(openshift['values'], (OTHER, 'm.json', True, False, None, False))
        self.assertEqual(openshift['adapter'].platform, 'openshift')

    def test_the_options(self):
        import argparse
        parser = argparse.ArgumentParser()
        connection.add_arguments(parser)
        options = sorted(o for action in parser._actions for o in action.option_strings)
        self.assertEqual(options, sorted(['-h', '--help', '--to', '--restore', '--abandon', '--rollback', '--recover',
                                          '--clear-marker', '--rollback-candidates', '--project-manifest', '--plan',
                                          '--confirm', '--resume']))

    def test_closing_commands_take_only_confirm(self):
        parser = __import__('argparse').ArgumentParser()
        connection.add_arguments(parser)
        for argv, pattern in ((['--recover'], 'needs --confirm'), (['--abandon', '--plan', '--confirm', 'x'], 'only --confirm'),
                              (['--rollback-candidates', '--confirm', 'x'], 'read-only'),
                              (['--to', OTHER], 'needs --project-manifest'),
                              (['--restore', '--project-manifest', 'm'], 'no --project-manifest')):
            with self.subTest(argv=argv), self.assertRaisesRegex(rotation.Refused, pattern):
                connection.run_from_args(SimpleNamespace(), parser.parse_args(argv))

    def test_the_local_front_door_needs_gh_cli_for_publication(self):
        with patch.object(rotation, 'local_adapter', lambda path_, extra=(): SimpleNamespace(
                platform='kind', options={'--publication': True})), \
                self.assertRaisesRegex(rotation.Refused, 'github-auth gh-cli'):
            connection.main(['--config', 'local.json', '--to', OTHER, '--project-manifest', 'm.json', '--confirm', 'x'])


class ForgetStateTests(unittest.TestCase):
    def test_forgetting_an_interrupted_connect_warns(self):
        import openshift_install
        import openshift_up
        with tempfile.TemporaryDirectory() as directory, patch.dict(os.environ, {'XDG_STATE_HOME': directory}):
            config = {'cluster': 'ai-sdlc-beta'}
            state = Path(directory) / 'ai-sdlc' / 'ai-sdlc-beta'
            state.mkdir(parents=True, mode=0o700)
            (state / openshift_install.MARKER).write_text(json.dumps({'clusterUID': UID}))
            plan_ = {'operation': 'connect', 'connect': True, 'phases': list(connection.PHASES)}
            rotation.save(SimpleNamespace(state=state), {'version': rotation.VERSION, 'planDigest': rotation.digest(plan_),
                                                         'plan': plan_, 'phase': 'upgrade', 'completed': {}})
            with patch.object(openshift_up.bridge_egress, 'settings', return_value=None):
                plan_ = openshift_up.forget_plan(config)
        warning, = plan_['warnings']
        self.assertIn('repository connect is interrupted', warning)
        self.assertIn('phase upgrade', warning)


if __name__ == '__main__':
    unittest.main()
