"""Per-target delivery under an allowlist grant (issue #1757, stage S3).

A rotation to a target other than the home repository keeps the
configuration's delivery options only when all three hold: the target's
allowlist entry carries a delivery grant for the live environment, the
target manifest has a delivery section, and the configuration's delivery
options digest is the grant's. Without a grant the plan is exactly the
pre-S3 one. A kept grant is refused on a Deployment or NodePort collision in
the shared environment namespace, and rechecked before each phase that acts
on it. Every refusal has a positive twin; every barrier an order assertion.
"""
import copy
import json
from types import SimpleNamespace
from pathlib import Path
import unittest
from unittest.mock import patch

import install_repository_allowlist as allowlist_command
import install_repository_rotate as rotation
import install_rotation
import project_install
import test_install_repository_rotate as harness
from test_install_repository_rotate import (ENVIRONMENT, HOME, HOME_MANIFEST, OTHER, UID, AllowlistHarness,
                                            allowlist_document, allowlist_entry, local_home)

THIRD = 'os-santiago/rest-heroes'


def delivering(repository_, deployment, node_port, name=None):
    """The home example manifest re-pointed at repository_, with its one
    delivery module's name (its image repository; the module directory is
    kept through path), Deployment and NodePort replaced. The name defaults
    to the Deployment."""
    manifest = json.loads(HOME_MANIFEST.read_text())
    manifest['repository'] = repository_
    module = manifest['delivery']['modules'][0]
    module.setdefault('path', module['name'])
    module['name'] = name or deployment
    module['deployment'] = deployment
    module['nodePort'] = node_port
    return manifest


class DeliveryGrantHarness(AllowlistHarness):

    def setUp(self):
        super().setUp()
        self.config = local_home(delivery=True)
        self.push[THIRD] = True

    def manifest_file(self, name, document):
        path = self.root / name
        path.write_text(json.dumps(document))
        return path

    def sha(self, path, repository_=OTHER):
        return rotation.manifest_digest(project_install.load(path, repository_))

    def grant_entry(self, path, repository_=OTHER, environment=ENVIRONMENT, options_sha256=None):
        return allowlist_entry(repository_, self.sha(path, repository_), {
            'environment': environment,
            'optionsSHA256': options_sha256 or install_rotation.delivery_options_digest(self.flags())})

    def granted(self, deployment='rest-fights', node_port=30085, name=None, **kwargs):
        """OTHER allowlisted with a delivery grant for its delivering manifest."""
        path = self.manifest_file('other-delivering.project.json', delivering(OTHER, deployment, node_port, name))
        self.record(allowlist_document(self.grant_entry(path, **kwargs)))
        return path

    def assert_delivery_kept(self, plan_):
        self.assertEqual(plan_['delivery'], 'kept')
        self.assertEqual(plan_['deliveryGrant']['state'], 'kept')
        self.assertIsNone(plan_['deliveryGrant']['reason'])
        self.assertIs(plan_['variant']['options']['--delivery'], True)
        self.assertFalse(set(install_rotation.DELIVERY_FLAGS) & set(plan_['variant']['dropped']))

    def assert_delivery_dropped(self, plan_, reason):
        self.assertEqual(plan_['delivery'], 'dropped')
        self.assertEqual(plan_['deliveryGrant']['state'], 'not-applied')
        self.assertEqual(plan_['deliveryGrant']['reason'], reason)
        self.assertNotIn('--delivery', plan_['variant']['options'])
        self.assertTrue(set(install_rotation.DELIVERY_FLAGS) <= set(plan_['variant']['dropped']))

    def assert_refused_before_intent(self, reason, **kwargs):
        before = self.cluster()
        with self.assertRaises(rotation.AllowlistRefused) as refused:
            self.confirmed(**kwargs)
        self.assertEqual(refused.exception.reason, reason, str(refused.exception))
        after = self.cluster()
        for document in (before, after):
            document['log'] = []
        self.assertEqual(after, before, 'a refusal changed the cluster')
        self.assertIsNone(rotation.read_intent(self.state), 'a refusal left an intent')
        return refused.exception

    def variant_document(self, repository_=OTHER):
        return json.loads((self.state / 'repository-bindings/variants' / (repository_.replace('/', '__') + '.json'))
                          .read_text())


class DeliveryGrantPlanTests(DeliveryGrantHarness):

    def test_a_granted_target_keeps_delivery_and_rotates(self):
        path = self.granted()
        planned = self.planned(target=OTHER, manifest=path)['plan']
        self.assert_delivery_kept(planned)
        self.assertEqual((planned['deliveryGrant']['environment'], planned['deliveryGrant']['optionsSHA256']),
                         (ENVIRONMENT, install_rotation.delivery_options_digest(self.flags())))
        result = self.confirmed(target=OTHER, manifest=path)
        self.assertEqual(result['target'], OTHER)
        # The installer ran the variant with delivery, under the gate that
        # admits it (the harness asserts Rotation.allows_delivery).
        self.assertIs(self.variant_document()['delivery'], True)

    def test_without_a_grant_the_plan_is_the_pre_s3_plan(self):
        path = self.manifest_file('other-delivering.project.json', delivering(OTHER, 'rest-fights', 30085))
        self.record(allowlist_document(allowlist_entry(OTHER, self.sha(path))))
        planned = self.planned(target=OTHER, manifest=path)['plan']
        self.assertNotIn('deliveryGrant', planned, 'a plan without a grant carries no deliveryGrant key')
        self.assertEqual(planned['delivery'], 'dropped')
        # The variant a pre-S3 derivation (no grant argument at all) gives.
        _, before = self.variant(OTHER, path.resolve(), HOME)
        self.assertEqual(planned['variant']['options'],
                         {flag: rotation.plain(value) for flag, value in sorted(before.options.items())
                          if flag != '--project-manifest'} | {'--project-manifest': str(path.resolve())})
        self.assertEqual(planned['variant']['dropped'], sorted(before.dropped))

    def test_a_built_in_target_ignores_grants(self):
        # An evaluation repository has no entry: delivery is dropped as before.
        planned = self.planned()['plan']
        self.assertNotIn('deliveryGrant', planned, 'a plan without a grant carries no deliveryGrant key')
        self.assertEqual(planned['delivery'], 'dropped')

    def test_a_grant_for_changed_options_is_not_applied(self):
        path = self.granted(options_sha256='f' * 64)
        self.assert_delivery_dropped(self.planned(target=OTHER, manifest=path)['plan'], rotation.GRANT_OPTIONS_DIFFER)
        # Twin: the configuration's own digest keeps it.
        self.granted()
        self.assert_delivery_kept(self.planned(target=OTHER, manifest=path)['plan'])

    def test_a_grant_for_another_environment_is_not_applied(self):
        path = self.granted(environment='ai-sdlc-elsewhere')
        self.assert_delivery_dropped(self.planned(target=OTHER, manifest=path)['plan'],
                                     rotation.GRANT_ENVIRONMENT_DIFFERS)
        self.granted(environment=ENVIRONMENT)
        self.assert_delivery_kept(self.planned(target=OTHER, manifest=path)['plan'])

    def test_a_grant_for_a_manifest_without_delivery_is_not_applied(self):
        # The store holds what the command would refuse (a grant for a
        # manifest with no delivery section): the rotation still drops it.
        path = self.manifest_file('other-plain.project.json', {
            key: value for key, value in delivering(OTHER, 'rest-fights', 30085).items() if key != 'delivery'})
        self.record(allowlist_document(self.grant_entry(path)))
        self.assert_delivery_dropped(self.planned(target=OTHER, manifest=path)['plan'],
                                     rotation.GRANT_NO_DELIVERY_SECTION)
        self.assert_delivery_kept(self.planned(target=OTHER, manifest=self.granted())['plan'])

    def test_a_grant_with_delivery_off_is_not_applied(self):
        path = self.granted()
        self.config = local_home()
        self.assertEqual(self.planned(target=OTHER, manifest=path)['plan']['deliveryGrant']['state'], 'not-applied')

    def test_a_deployment_collision_with_the_home_production_is_refused(self):
        path = self.granted(deployment='rest-villains', name='rest-fights')
        error = self.assert_refused_before_intent(rotation.DELIVERY_COLLISION, target=OTHER, manifest=path)
        self.assertIn('Deployment rest-villains', str(error))
        self.assertIn(HOME, str(error))
        self.assert_delivery_kept(self.planned(target=OTHER, manifest=self.granted(deployment='rest-fights'))['plan'])

    def test_a_node_port_collision_with_the_home_production_is_refused(self):
        path = self.granted(node_port=30084)
        error = self.assert_refused_before_intent(rotation.DELIVERY_COLLISION, target=OTHER, manifest=path)
        self.assertIn('NodePort 30084', str(error))
        self.assert_delivery_kept(self.planned(target=OTHER, manifest=self.granted(node_port=30085))['plan'])

    def test_a_target_without_a_node_port_collides_on_none(self):
        path = self.granted(node_port=0)
        self.assert_delivery_kept(self.planned(target=OTHER, manifest=path)['plan'])

    def test_from_a_granted_target_both_the_source_and_the_home_production_are_checked(self):
        first = self.granted(deployment='rest-fights', node_port=30085)
        self.confirmed(target=OTHER, manifest=first)
        # THIRD next, with a grant; it must avoid OTHER's modules (installed)
        # and HOME's (the recorded home binding).
        other_entry = self.grant_entry(first)
        for name, deployment, port in (('source', 'rest-fights', 30086), ('home', 'rest-villains', 30086),
                                       ('source port', 'rest-heroes', 30085), ('home port', 'rest-heroes', 30084)):
            with self.subTest(collision=name):
                path = self.manifest_file('third.project.json', delivering(THIRD, deployment, port))
                self.record(allowlist_document(other_entry, self.grant_entry(path, THIRD)))
                self.assert_refused_before_intent(rotation.DELIVERY_COLLISION, target=THIRD, manifest=path)
        path = self.manifest_file('third.project.json', delivering(THIRD, 'rest-heroes', 30086))
        self.record(allowlist_document(other_entry, self.grant_entry(path, THIRD)))
        self.assert_delivery_kept(self.planned(target=THIRD, manifest=path)['plan'])

    def test_a_variant_that_keeps_delivery_without_a_kept_grant_is_refused(self):
        # Defence in depth: the plan, not the adapter, decides.
        path = self.manifest_file('other-delivering.project.json', delivering(OTHER, 'rest-fights', 30085))
        self.record(allowlist_document(allowlist_entry(OTHER, self.sha(path))))

        def leaky(target, manifest, home, **kwargs):
            document, variant = self.variant(target, manifest, home, **kwargs)
            return document, variant._replace(options=dict(variant.options, **{'--delivery': True}))
        with self.assertRaisesRegex(rotation.Refused, 'without a matching allowlist delivery grant'):
            self.run_rotation(adapter=self.adapter(variant=leaky), show_plan=True, target=OTHER, manifest=path)


class DeliveryGrantBarrierTests(DeliveryGrantHarness):
    """A kept grant is rechecked before validate's effects, before the
    credentials are re-scoped and before the installer runs."""

    def changing_options_during(self, phase, after=False):
        """Change the delivery options (as an edited options file would)
        once, before (or just after) the phase runs."""
        original = rotation.PHASE_FUNCTIONS[phase]

        def changing(adapter, intent, context):
            if after:
                result = original(adapter, intent, context)
            if not getattr(self, 'changed', False):
                self.changed = True
                self.changed_options = {'--delivery-approval': True}
                adapter.options.update(self.changed_options)
            return result if after else original(adapter, intent, context)
        return patch.dict(rotation.PHASE_FUNCTIONS, {phase: changing})

    def adapter(self, **override):
        adapter = super().adapter(**override)
        for flag, value in getattr(self, 'changed_options', {}).items():
            if getattr(self, 'restored', False):
                adapter.options.pop(flag, None)
            else:
                adapter.options[flag] = value
        return adapter

    def credentials_repository(self):
        import base64
        cluster = self.cluster()
        return {json.loads(base64.b64decode(cluster['secrets'][name]['data']['credential.json']))['repository']
                for name in rotation.CREDENTIALS}

    def test_validate_refuses_changed_options_before_any_effect(self):
        path = self.granted()
        token = self.planned(target=OTHER, manifest=path)['confirm']
        with self.changing_options_during('validate'), self.assertRaises(rotation.AllowlistRefused) as refused:
            self.run_rotation(confirm=token, target=OTHER, manifest=path)
        self.assertEqual(refused.exception.reason, rotation.DELIVERY_GRANT_DIFFERS)
        self.assertIn('phase validate', str(refused.exception))
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'validate')
        self.assertFalse((self.state / 'repository-bindings/variants').exists(), 'validate wrote its variant')

    def test_the_credentials_barrier_precedes_the_rescope(self):
        path = self.granted()
        token = self.planned(target=OTHER, manifest=path)['confirm']
        with self.changing_options_during('drain'), self.assertRaises(rotation.AllowlistRefused) as refused:
            self.run_rotation(confirm=token, target=OTHER, manifest=path)
        self.assertEqual(refused.exception.reason, rotation.DELIVERY_GRANT_DIFFERS)
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'credentials')
        self.assertEqual(self.credentials_repository(), {HOME}, 'a credential moved before the barrier')
        self.assertFalse([call for call in self.cluster()['log'] if call[0] == 'kubectl' and 'replace' in call])
        self.assertEqual(self.installs, [])
        # Restored, the rotation resumes and completes.
        self.restored = True
        self.assertEqual(self.run_rotation(resume=True, confirm=token, target=OTHER, manifest=path)['target'], OTHER)

    def test_the_installer_barrier_precedes_the_installer_run(self):
        path = self.granted()
        token = self.planned(target=OTHER, manifest=path)['confirm']
        with self.changing_options_during('credentials', after=True), \
                self.assertRaises(rotation.AllowlistRefused) as refused:
            self.run_rotation(confirm=token, target=OTHER, manifest=path)
        self.assertEqual(refused.exception.reason, rotation.DELIVERY_GRANT_DIFFERS)
        self.assertIn('phase upgrade', str(refused.exception))
        self.assertEqual(self.credentials_repository(), {OTHER}, 'the credentials phase completed first')
        self.assertEqual(self.installs, [], 'the installer ran past the barrier')
        self.restored = True
        self.assertEqual(self.run_rotation(resume=True, confirm=token, target=OTHER, manifest=path)['target'], OTHER)

    def test_a_resume_refuses_changed_options_before_the_next_phase(self):
        path = self.granted()
        token = self.planned(target=OTHER, manifest=path)['confirm']
        with patch.dict(rotation.PHASE_FUNCTIONS, {'drain': lambda *a: (_ for _ in ()).throw(harness.Crash())}):
            with self.assertRaises(harness.Crash):
                self.run_rotation(confirm=token, target=OTHER, manifest=path)
        self.changed_options = {'--delivery-approval': True}
        with self.assertRaises(rotation.AllowlistRefused) as refused:
            self.run_rotation(resume=True, confirm=token, target=OTHER, manifest=path)
        self.assertEqual(refused.exception.reason, rotation.DELIVERY_GRANT_DIFFERS)
        self.assertIn('phase resume', str(refused.exception))
        self.assertEqual(self.credentials_repository(), {HOME})
        self.restored = True
        self.assertEqual(self.run_rotation(resume=True, confirm=token, target=OTHER, manifest=path)['target'], OTHER)


class ForgedIntentTests(DeliveryGrantHarness):
    """The intent is local state: whoever writes the state directory can
    recompute its planDigest. A grant written into it is never trusted
    (security audit of #1769, item 1)."""

    credentials_repository = DeliveryGrantBarrierTests.credentials_repository

    def interrupted_without_grant(self):
        path = self.manifest_file('other-delivering.project.json', delivering(OTHER, 'rest-fights', 30085))
        entry = allowlist_entry(OTHER, self.sha(path))
        self.record(allowlist_document(entry))
        token = self.planned(target=OTHER, manifest=path)['confirm']
        with patch.dict(rotation.PHASE_FUNCTIONS, {'drain': lambda *a: (_ for _ in ()).throw(harness.Crash())}):
            with self.assertRaises(harness.Crash):
                self.run_rotation(confirm=token, target=OTHER, manifest=path)
        return path

    def forge(self, path, entry_too):
        """What the auditor did: deliveryGrant kept, the granted variant
        swapped in (the variant document too), planDigest recomputed."""
        intent = rotation.read_intent(self.state)
        plan_ = intent['plan']
        grant = {'environment': ENVIRONMENT, 'optionsSHA256': install_rotation.delivery_options_digest(self.flags())}
        plan_['deliveryGrant'] = dict(grant, state='kept', reason=None)
        if entry_too:
            plan_['allowlist']['entry'] = dict(plan_['allowlist']['entry'], delivery=grant)
        validated = intent['completed']['validate']
        document, variant = self.variant(OTHER, Path(validated['manifestPath']), HOME, delivery_grant=grant)
        plan_['variant']['options'] = {flag: (str(Path(validated['manifestPath']).resolve()) if flag == '--project-manifest'
                                              else rotation.plain(value)) for flag, value in sorted(variant.options.items())}
        plan_['variant']['dropped'] = sorted(variant.dropped)
        plan_['delivery'] = 'kept'
        rotation.write_state(Path(validated['variantPath']), document)
        validated['variantSHA256'] = rotation.digest(document)
        intent['planDigest'] = rotation.digest(plan_)
        rotation.save(self.adapter(), intent)
        return intent['planDigest']

    def assert_forgery_refused(self, path, token, reason):
        with self.assertRaises(rotation.AllowlistRefused) as refused:
            self.run_rotation(resume=True, confirm=token, target=OTHER, manifest=path)
        self.assertEqual(refused.exception.reason, reason, str(refused.exception))
        self.assertEqual(self.credentials_repository(), {HOME}, 'a credential moved')
        self.assertEqual(self.installs, [], 'the installer ran')

    def test_a_forged_delivery_grant_is_refused_on_resume(self):
        path = self.interrupted_without_grant()
        self.assert_forgery_refused(path, self.forge(path, entry_too=False), rotation.DELIVERY_GRANT_DIFFERS)

    def test_a_forged_entry_grant_is_refused_against_the_chain(self):
        path = self.interrupted_without_grant()
        self.assert_forgery_refused(path, self.forge(path, entry_too=True), rotation.ALLOWLIST_CHANGED)

    def test_a_forged_entry_alone_is_refused_by_the_allowlist_recheck(self):
        # deliveryGrant left as the plan wrote it: only the chain shows the
        # entry is not the recorded one.
        path = self.interrupted_without_grant()
        intent = rotation.read_intent(self.state)
        grant = {'environment': ENVIRONMENT, 'optionsSHA256': install_rotation.delivery_options_digest(self.flags())}
        intent['plan']['allowlist']['entry'] = dict(intent['plan']['allowlist']['entry'], delivery=grant)
        intent['planDigest'] = rotation.digest(intent['plan'])
        rotation.save(self.adapter(), intent)
        self.assert_forgery_refused(path, intent['planDigest'], rotation.ALLOWLIST_CHANGED)

    def test_a_collision_appearing_after_the_plan_is_refused_at_the_barrier(self):
        # A granted production recorded after the plan (another rotation's
        # record restored into the state): the resume barrier checks again.
        path = self.granted()
        token = self.planned(target=OTHER, manifest=path)['confirm']
        with patch.dict(rotation.PHASE_FUNCTIONS, {'drain': lambda *a: (_ for _ in ()).throw(harness.Crash())}):
            with self.assertRaises(harness.Crash):
                self.run_rotation(confirm=token, target=OTHER, manifest=path)
        third = delivering(THIRD, 'rest-fights', 30086, 'rest-heroes')
        third_path = self.manifest_file('third-recorded.project.json', third)
        history = self.state / rotation.HISTORY
        history.mkdir(mode=0o700, exist_ok=True)
        manifest = rotation.project_install.load(third_path, THIRD)
        rotation.write_state(history / 'restored.json', {
            'plan': {'target': THIRD, 'deliveryGrant': {'state': 'kept', 'reason': None}},
            'phase': rotation.DONE, 'finishedAt': '2026-01-01T00:00:00Z',
            'completed': {'validate': {'manifestPath': str(third_path), 'manifestSHA256': rotation.manifest_digest(manifest)}}})
        self.assert_forgery_refused(path, token, rotation.DELIVERY_COLLISION)

    def test_the_installer_gate_refuses_a_forged_grant(self):
        # Even reaching install.py's gate, the plan's grant must be its entry's
        # and the entry the chain's.
        path = self.interrupted_without_grant()
        self.forge(path, entry_too=True)
        intent = rotation.read_intent(self.state)
        args = SimpleNamespace(command='local', repository=OTHER, delivery=True,
                               project_manifest=Path(intent['completed']['validate']['manifestPath']))
        gate = rotation.Rotation(self.state, intent)
        rotation.delivery_gate(self.state, args, gate)  # offline half: consistent forgery
        with self.assertRaises(rotation.AllowlistRefused) as refused:
            rotation.delivery_gate(self.state, args, gate, self.adapter(), UID)
        self.assertEqual(refused.exception.reason, rotation.ALLOWLIST_CHANGED)
        intent['plan']['allowlist']['entry']['delivery'] = None
        with self.assertRaises(rotation.AllowlistRefused) as refused:
            rotation.delivery_gate(self.state, args, rotation.Rotation(self.state, intent))
        self.assertEqual(refused.exception.reason, rotation.DELIVERY_GRANT_DIFFERS)


class PlainInstallerRunTests(DeliveryGrantHarness):
    """A plain install.py local run while serving a non-home repository
    (audit item 2): delivery only under the newest finished rotation's kept
    grant, still recorded and still matching."""

    def args(self, path, delivery=True, repository_=OTHER):
        return SimpleNamespace(command='local', repository=repository_, delivery=delivery, project_manifest=path)

    def served_path(self):
        record = rotation.archived(self.state)[-1]
        return Path(record['completed']['validate']['manifestPath'])

    def test_after_a_rotation_without_a_grant_delivery_is_refused(self):
        path = self.manifest_file('other-delivering.project.json', delivering(OTHER, 'rest-fights', 30085))
        self.record(allowlist_document(allowlist_entry(OTHER, self.sha(path))))
        self.confirmed(target=OTHER, manifest=path)
        for reader in (None, self.adapter()):
            with self.assertRaises(rotation.AllowlistRefused) as refused:
                rotation.delivery_gate(self.state, self.args(self.served_path()), None, reader, UID)
            self.assertEqual(refused.exception.reason, rotation.DELIVERY_NOT_GRANTED)
        # Twins: without delivery, or for the home repository, nothing to admit.
        rotation.delivery_gate(self.state, self.args(self.served_path(), delivery=False), None, self.adapter(), UID)
        rotation.delivery_gate(self.state, self.args(HOME_MANIFEST, repository_=HOME), None, self.adapter(), UID)

    def test_after_a_granted_rotation_delivery_is_admitted_while_the_grant_holds(self):
        self.confirmed(target=OTHER, manifest=self.granted())
        args = self.args(self.served_path())
        rotation.delivery_gate(self.state, args, None)
        rotation.delivery_gate(self.state, args, None, self.adapter(), UID)
        # Options changed since: refused offline already.
        with self.assertRaises(rotation.AllowlistRefused) as refused:
            rotation.delivery_gate(self.state, SimpleNamespace(**vars(args), delivery_approval=True), None)
        self.assertEqual(refused.exception.reason, rotation.DELIVERY_GRANT_DIFFERS)
        # The grant removed from the chain: refused with the cluster.
        self.record(allowlist_document())
        with self.assertRaises(rotation.AllowlistRefused) as refused:
            rotation.delivery_gate(self.state, args, None, self.adapter(), UID)
        self.assertEqual(refused.exception.reason, rotation.ALLOWLIST_CHANGED)

    def test_a_plain_run_manifest_the_kept_options_cannot_install_is_refused(self):
        # The plain run names its own --project-manifest: its delivery scope
        # is checked with the cluster, before any apply.
        self.confirmed(target=OTHER, manifest=self.granted())
        manifest = delivering(OTHER, 'rest-fights', 30085)
        manifest['delivery']['registry'] = 'registry.example.test/delivery'
        path = self.manifest_file('other-registry.project.json', manifest)
        with self.assertRaises(rotation.AllowlistRefused) as refused:
            rotation.delivery_gate(self.state, self.args(path), None, self.adapter(), UID)
        self.assertEqual(refused.exception.reason, rotation.DELIVERY_SCOPE_INVALID)
        rotation.delivery_gate(self.state, self.args(self.served_path()), None, self.adapter(), UID)

    def test_a_forged_history_record_is_refused(self):
        path = self.manifest_file('other-delivering.project.json', delivering(OTHER, 'rest-fights', 30085))
        self.record(allowlist_document(allowlist_entry(OTHER, self.sha(path))))
        self.confirmed(target=OTHER, manifest=path)
        history = sorted((self.state / rotation.HISTORY).glob('*.json'))[-1]
        record = json.loads(history.read_text())
        grant = {'environment': ENVIRONMENT, 'optionsSHA256': install_rotation.delivery_options_digest(self.flags())}
        record['plan']['deliveryGrant'] = dict(grant, state='kept', reason=None)
        history.write_text(json.dumps(record))
        with self.assertRaises(rotation.AllowlistRefused) as refused:
            rotation.delivery_gate(self.state, self.args(self.served_path()), None)
        self.assertEqual(refused.exception.reason, rotation.DELIVERY_GRANT_DIFFERS)
        record['plan']['allowlist']['entry']['delivery'] = grant
        history.write_text(json.dumps(record))
        rotation.delivery_gate(self.state, self.args(self.served_path()), None)  # consistent forgery, offline
        with self.assertRaises(rotation.AllowlistRefused) as refused:
            rotation.delivery_gate(self.state, self.args(self.served_path()), None, self.adapter(), UID)
        self.assertEqual(refused.exception.reason, rotation.ALLOWLIST_CHANGED)


class LocalGateOrderTests(DeliveryGrantHarness):
    """The delivery gate's offline half runs in local_gate, before any
    effect of install.py local (audit item 3)."""

    def test_a_plain_run_with_ungranted_delivery_is_refused_before_any_effect(self):
        import install
        import shutil
        import tempfile
        path = self.manifest_file('other-delivering.project.json', delivering(OTHER, 'rest-fights', 30085))
        self.record(allowlist_document(allowlist_entry(OTHER, self.sha(path))))
        self.confirmed(target=OTHER, manifest=path)
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory) / 'ai-sdlc' / 'rot'
            shutil.copytree(self.state, state)
            effects = []

            def render_only(argv, **kwargs):
                if 'template' not in [str(a) for a in argv]:
                    effects.append(argv[:3])
                    raise AssertionError('an effect before the gate: ' + str(argv[:3]))
                return SimpleNamespace(stdout='', returncode=0)
            argv = ['local', '--cluster', 'rot', '--repository', OTHER, '--profile', 'verification',
                    '--project-manifest', str(path), '--delivery', '--merge', '--publication', '--github-auth', 'gh-cli', '--independent-review', '--tekton-ci']
            with patch.dict('os.environ', {'XDG_STATE_HOME': directory}), \
                    patch.object(install, 'tools', return_value={'kind': 'kind', 'helm': 'helm', 'kubectl': 'kubectl'}), \
                    patch.object(install, 'run', side_effect=render_only), \
                    patch.object(install, 'delivery_images', return_value='sha256:' + '0' * 64):
                with self.assertRaises(rotation.AllowlistRefused) as refused:
                    install.main(argv)
            self.assertEqual(refused.exception.reason, rotation.DELIVERY_NOT_GRANTED)
            self.assertEqual(effects, [])


    def test_install_main_runs_the_cluster_half_before_any_apply(self):
        # The gate's cluster half is wired in install.py after the cluster is
        # known and before any apply: the runner below refuses every effect
        # past the identity and authority reads.
        import install
        import shutil
        import tempfile
        import test_install_unbound_gate as unbound
        path = self.granted()
        self.confirmed(target=OTHER, manifest=path)
        seen = []
        images = self.root / 'delivery-images.json'
        images.write_text('{"pin": 1}')
        read_pins = []

        def pin(path_, lock, data=None):
            read_pins.append(data)
            return 'sha256:' + '0' * 64

        class Reached(Exception):
            pass

        def gate(state, args, rotation_=None, reader=None, uid=None, contents=None, authority=None):
            seen.append((reader is not None, uid, contents))
            if reader is not None:
                self.assertTrue(callable(reader.run) and reader.kubectl and reader.helm)
                raise Reached()
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory) / 'ai-sdlc' / 'rot'
            shutil.copytree(self.state, state)
            unbound.own(state, UID)
            calls = []
            argv = ['local', '--cluster', 'rot', '--provider', 'podman', '--repository', OTHER, '--profile',
                    'verification', '--project-manifest', str(path), '--delivery', '--merge', '--publication',
                    '--github-auth', 'gh-cli', '--independent-review', '--tekton-ci', '--delivery-images', str(images)]
            with patch.dict('os.environ', {'XDG_STATE_HOME': directory}), \
                    patch.object(install, 'tools', return_value={'kind': 'kind', 'helm': 'helm', 'kubectl': 'kubectl'}), \
                    patch.object(install.shutil, 'which', return_value='/usr/bin/podman'), \
                    patch.object(install, 'delivery_images', side_effect=pin), \
                    patch.object(install, 'resource_preflight', return_value=None), \
                    patch.object(install, 'identity_material', return_value={'policy': {}}), \
                    patch.object(install.project_install, 'compile_installation', return_value=None), \
                    patch.object(install, 'host_prerequisites', return_value=None), \
                    patch.object(install, 'run', side_effect=unbound.ClusterLayerTests.cluster_runner(
                        state, unbound.authority('bound', UID), calls)), \
                    patch.object(unbound, 'UID', UID), \
                    patch.object(rotation, 'delivery_gate', side_effect=gate):
                with self.assertRaises(Reached):
                    install.main(argv)
        # Both halves hash the pin bytes install.py read once (and Helm uses).
        pinned = {'--delivery-images': images.read_bytes()}
        self.assertEqual(seen, [(False, None, pinned), (True, UID, pinned)])
        self.assertEqual(read_pins, [pinned['--delivery-images']])


class CollisionCoverageTests(DeliveryGrantHarness):
    """Audit item 4: every granted target's production, module names, every
    module."""

    restore_plan = harness.RestoreHelpers.restore_plan
    restored = harness.RestoreHelpers.restored

    def test_an_earlier_granted_target_still_running_collides(self):
        self.confirmed(target=OTHER, manifest=self.granted(deployment='rest-fights', node_port=30085))
        self.restored()
        for deployment, port, name in (('rest-fights', 30086, 'rest-heroes'), ('rest-heroes', 30085, 'rest-heroes'),
                                       ('rest-heroes', 30086, 'rest-fights')):
            with self.subTest(deployment=deployment, port=port, name=name):
                path = self.manifest_file('third.project.json', delivering(THIRD, deployment, port, name))
                self.record(allowlist_document(self.grant_entry(path, THIRD)))
                error = self.assert_refused_before_intent(rotation.DELIVERY_COLLISION, target=THIRD, manifest=path)
                self.assertIn(OTHER, str(error))
        path = self.manifest_file('third.project.json', delivering(THIRD, 'rest-heroes', 30086))
        self.record(allowlist_document(self.grant_entry(path, THIRD)))
        self.assert_delivery_kept(self.planned(target=THIRD, manifest=path)['plan'])

    def test_a_module_name_of_the_home_collides(self):
        path = self.granted(deployment='rest-fights', node_port=30085, name='rest-villains')
        error = self.assert_refused_before_intent(rotation.DELIVERY_COLLISION, target=OTHER, manifest=path)
        self.assertIn('module rest-villains', str(error))
        self.assert_delivery_kept(self.planned(target=OTHER, manifest=self.granted(name='rest-fights'))['plan'])

    def test_every_module_is_checked(self):
        manifest = delivering(OTHER, 'rest-fights', 30085)
        second = dict(manifest['delivery']['modules'][0], name='rest-fights-two', deployment='rest-fights-two',
                      nodePort=30084)
        manifest['delivery']['modules'].append(second)
        path = self.manifest_file('two-modules.project.json', manifest)
        self.record(allowlist_document(self.grant_entry(path)))
        error = self.assert_refused_before_intent(rotation.DELIVERY_COLLISION, target=OTHER, manifest=path)
        self.assertIn('NodePort 30084', str(error))
        manifest['delivery']['modules'][1]['nodePort'] = 30087
        path = self.manifest_file('two-modules.project.json', manifest)
        self.record(allowlist_document(self.grant_entry(path)))
        self.assert_delivery_kept(self.planned(target=OTHER, manifest=path)['plan'])

    def test_an_edited_earlier_granted_manifest_refuses(self):
        # Still a loadable manifest, but not the one the record's digest
        # names (its NodePort edited away): refused, never trusted.
        self.confirmed(target=OTHER, manifest=self.granted(deployment='rest-fights', node_port=30085))
        self.restored()
        record = next(r for r in rotation.archived(self.state) if r['plan']['target'] == OTHER)
        recorded = Path(record['completed']['validate']['manifestPath'])
        original = recorded.read_text()
        edited = json.loads(original)
        edited['delivery']['modules'][0]['nodePort'] = 30089
        recorded.write_text(json.dumps(edited))
        path = self.manifest_file('third.project.json', delivering(THIRD, 'rest-heroes', 30085))
        self.record(allowlist_document(self.grant_entry(path, THIRD)))
        error = self.assert_refused_before_intent(rotation.DELIVERY_COLLISION, target=THIRD, manifest=path)
        self.assertIn('cannot be verified', str(error))
        # Twin: the recorded manifest restored, its NodePort collides as such.
        recorded.write_text(original)
        error = self.assert_refused_before_intent(rotation.DELIVERY_COLLISION, target=THIRD, manifest=path)
        self.assertIn('NodePort 30085', str(error))

    def test_an_abandoned_granted_rotation_delivered_nothing(self):
        # Positive twin of the history check: abandon is admitted only with
        # effect-free phases (and archived apart), so it is not a collision.
        granted = self.granted(deployment='rest-fights', node_port=30085)
        token = self.planned(target=OTHER, manifest=granted)['confirm']
        with harness.ResumeTests.crash_at(self, 'drain', False), self.assertRaises(harness.Crash):
            self.run_rotation(confirm=token, target=OTHER, manifest=granted)
        rotation.abandon(self.adapter(), token)
        path = self.manifest_file('third.project.json', delivering(THIRD, 'rest-fights', 30085, 'rest-fights'))
        self.record(allowlist_document(self.grant_entry(path, THIRD)))
        self.assert_delivery_kept(self.planned(target=THIRD, manifest=path)['plan'])

    def test_an_unverifiable_earlier_grant_refuses(self):
        self.confirmed(target=OTHER, manifest=self.granted(deployment='rest-fights', node_port=30085))
        self.restored()
        record = next(r for r in rotation.archived(self.state) if r['plan']['target'] == OTHER)
        Path(record['completed']['validate']['manifestPath']).write_text('{}')
        path = self.manifest_file('third.project.json', delivering(THIRD, 'rest-heroes', 30086))
        self.record(allowlist_document(self.grant_entry(path, THIRD)))
        error = self.assert_refused_before_intent(rotation.DELIVERY_COLLISION, target=THIRD, manifest=path)
        self.assertIn('cannot be verified', str(error))


class ReviewFollowUpTests(DeliveryGrantHarness):
    """Review of #1769 at 4be07558: the registry scope before any effect,
    resuming after the installer applied, strict and immutable collision
    history, and a missing or edited home record."""

    def test_a_delivery_section_the_kept_options_cannot_install_is_refused_before_any_intent(self):
        manifest = delivering(OTHER, 'rest-fights', 30085)
        manifest['delivery']['registry'] = 'registry.example.test/delivery'
        path = self.manifest_file('other-registry.project.json', manifest)
        self.record(allowlist_document(self.grant_entry(path)))
        error = self.assert_refused_before_intent(rotation.DELIVERY_SCOPE_INVALID, target=OTHER, manifest=path)
        self.assertIn('delivery.registry', str(error))
        # Twin: the pinned registry the kept options select.
        self.assert_delivery_kept(self.planned(target=OTHER, manifest=self.granted())['plan'])

    def test_a_granted_rotation_resumes_after_the_installer_applied(self):
        # The installer applied the target (the installed manifest is no
        # longer the home's) and crashed: the resume's collision check finds
        # the home's manifest through the running rotation's binding.
        path = self.granted()
        token = self.planned(target=OTHER, manifest=path)['confirm']
        original = self.install

        def applied_then_crashed(document_path, digest):
            original(document_path, digest)
            raise harness.Crash('after the installer applied the target')
        with self.assertRaises(harness.Crash):
            self.run_rotation(adapter=self.adapter(install=applied_then_crashed), confirm=token, target=OTHER,
                              manifest=path)
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'upgrade')
        # Only the running rotation backs the home binding now; restore's
        # lookup (archived rotations only) still refuses it.
        with self.assertRaisesRegex(rotation.Refused, 'does not match the rotation that recorded it'):
            rotation.home_binding(self.adapter(), HOME, UID)
        rotation.home_binding(self.adapter(), HOME, UID, running=True)
        self.run_rotation(resume=True, confirm=token, target=OTHER, manifest=path)
        self.assertIsNone(rotation.read_intent(self.state))
        self.assertEqual(len(self.installs), 2)

    def test_an_unreadable_history_record_refuses(self):
        self.confirmed(target=OTHER, manifest=self.granted(deployment='rest-fights', node_port=30085))
        self.restored()
        for content in ('{}', '[]', '{"plan": []}', 'not json'):
            with self.subTest(content=content):
                (self.state / rotation.HISTORY / 'zz-broken.json').write_text(content)
                path = self.manifest_file('third.project.json', delivering(THIRD, 'rest-heroes', 30086))
                self.record(allowlist_document(self.grant_entry(path, THIRD)))
                error = self.assert_refused_before_intent(rotation.DELIVERY_COLLISION, target=THIRD, manifest=path)
                self.assertIn('zz-broken.json', str(error))
                # Issue #1765 (#1769 audit): the refusal says how to recover.
                self.assertIn('move it out of ' + str(self.state / rotation.HISTORY) + ' and retry', str(error))
        (self.state / rotation.HISTORY / 'zz-broken.json').unlink()
        self.assert_delivery_kept(self.planned(target=THIRD, manifest=path)['plan'])

    restore_plan = harness.RestoreHelpers.restore_plan
    restored = harness.RestoreHelpers.restored

    def test_a_second_rotation_to_a_target_keeps_the_first_manifest_verifiable(self):
        self.confirmed(target=OTHER, manifest=self.granted(deployment='rest-fights', node_port=30085))
        self.restored()
        self.confirmed(target=OTHER, manifest=self.granted(deployment='rest-fights', node_port=30087))
        self.restored()
        records = [r for r in rotation.archived(self.state) if r['plan']['target'] == OTHER]
        paths = {r['completed']['validate']['manifestPath'] for r in records}
        self.assertEqual(len(paths), 2, 'the second rotation overwrote the first validated manifest')
        path = self.manifest_file('third.project.json', delivering(THIRD, 'rest-heroes', 30086))
        self.record(allowlist_document(self.grant_entry(path, THIRD)))
        self.assert_delivery_kept(self.planned(target=THIRD, manifest=path)['plan'])
        # And the first manifest still collides: its NodePort may still run.
        path = self.manifest_file('third.project.json', delivering(THIRD, 'rest-heroes', 30085))
        self.record(allowlist_document(self.grant_entry(path, THIRD)))
        self.assert_refused_before_intent(rotation.DELIVERY_COLLISION, target=THIRD, manifest=path)

    def test_a_missing_or_edited_home_record_refuses_delivery(self):
        self.confirmed(target=OTHER, manifest=self.granted())
        record = rotation.archived(self.state)[-1]
        args = SimpleNamespace(command='local', repository=OTHER, delivery=True,
                               project_manifest=Path(record['completed']['validate']['manifestPath']))
        rotation.delivery_gate(self.state, args)  # twin: the granted run is admitted
        home_record = self.state / rotation.HOME
        saved = home_record.read_text()
        home_record.unlink()
        with self.assertRaises(rotation.AllowlistRefused) as refused:
            rotation.delivery_gate(self.state, args)
        self.assertEqual(refused.exception.reason, rotation.DELIVERY_NOT_GRANTED)
        self.assertIn('missing', str(refused.exception))
        # Edited to name the target as home: the history names another.
        home_record.write_text(saved.replace(HOME, OTHER))
        with self.assertRaises(rotation.AllowlistRefused) as refused:
            rotation.delivery_gate(self.state, args)
        self.assertEqual(refused.exception.reason, rotation.DELIVERY_NOT_GRANTED)
        home_record.write_text(saved)
        rotation.delivery_gate(self.state, args)

    def test_before_any_rotation_there_is_no_home_to_guard(self):
        args = SimpleNamespace(command='local', repository=OTHER, delivery=True, project_manifest=None)
        self.assertIsNone(rotation.recorded_home(self.state))
        rotation.delivery_gate(self.state, args)


class OptionFileTests(unittest.TestCase):
    """Audit item 5: path options by content (X8), an unreadable file (X5)."""

    def test_an_edited_option_file_stops_the_grant(self):
        import tempfile
        with tempfile.TemporaryDirectory() as directory:
            images = Path(directory) / 'delivery-images.json'
            images.write_text('{"a":1}')
            options = {'--delivery': True, '--delivery-images': images}
            document = delivering(OTHER, 'rest-fights', 30085)
            grant = {'environment': ENVIRONMENT, 'optionsSHA256': install_rotation.delivery_options_digest(options)}
            self.assertTrue(install_rotation.delivery_granted(options, document, grant))
            rotation.delivery_options_of(options, grant, 'upgrade', OTHER)
            images.write_text('{"a":2}')
            self.assertFalse(install_rotation.delivery_granted(options, document, grant))
            with self.assertRaises(rotation.AllowlistRefused) as refused:
                rotation.delivery_options_of(options, grant, 'upgrade', OTHER)
            self.assertIn('changed since the plan', str(refused.exception))

    def test_the_gate_hashes_the_bytes_the_installer_read(self):
        # TOCTOU: install.py reads an explicit pin once; the gate hashes
        # those bytes, not the file again.
        import tempfile
        with tempfile.TemporaryDirectory() as directory:
            images = Path(directory) / 'delivery-images.json'
            images.write_text('{"a":1}')
            read = images.read_bytes()
            options = {'--delivery': True, '--delivery-images': images}
            grant = {'environment': ENVIRONMENT, 'optionsSHA256': install_rotation.delivery_options_digest(options)}
            images.write_text('{"a":2}')
            rotation.delivery_options_of(options, grant, 'installer', OTHER, {'--delivery-images': read})
            with self.assertRaises(rotation.AllowlistRefused):
                rotation.delivery_options_of(options, grant, 'installer', OTHER, {'--delivery-images': images.read_bytes()})
            with self.assertRaises(rotation.AllowlistRefused):
                rotation.delivery_options_of(options, grant, 'installer', OTHER)

    def test_an_unreadable_option_file_is_refused(self):
        import tempfile
        with tempfile.TemporaryDirectory() as directory:
            images = Path(directory) / 'delivery-images.json'
            images.write_text('{"a":1}')
            options = {'--delivery': True, '--delivery-images': images}
            grant = {'environment': ENVIRONMENT, 'optionsSHA256': install_rotation.delivery_options_digest(options)}
            images.unlink()
            with self.assertRaises(rotation.AllowlistRefused) as refused:
                rotation.delivery_options_of(options, grant, 'upgrade', OTHER)
            self.assertEqual(refused.exception.reason, rotation.DELIVERY_GRANT_DIFFERS)
            self.assertIn('cannot be read', str(refused.exception))
            self.assertFalse(install_rotation.delivery_granted(options, delivering(OTHER, 'rest-fights', 30085), grant))


class DeliveryImagesTests(unittest.TestCase):
    """Issue #1765 (#1769 audit, M6): delivery_images() reads the pin from
    the bytes install.py already read (and the delivery gate hashed), never
    from the file again, so a pin rewritten after that read is not what Helm
    installs."""

    LOCK = {'image': {'tag': 'r' * 40}}

    @staticmethod
    def pin(digit):
        return json.dumps({'version': 'ai-sdlc.delivery-images/v1', 'revision': 'r' * 40,
                           'digest': 'sha256:' + digit * 64}).encode()

    def test_the_bytes_read_once_decide_the_pin(self):
        import install
        import tempfile
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'delivery-images.json'
            path.write_bytes(self.pin('b'))
            self.assertEqual(install.delivery_images(path, self.LOCK, self.pin('a')), 'sha256:' + 'a' * 64)
            path.unlink()
            self.assertEqual(install.delivery_images(path, self.LOCK, self.pin('a')), 'sha256:' + 'a' * 64)
            # Twin: without the bytes, the file is read.
            path.write_bytes(self.pin('b'))
            self.assertEqual(install.delivery_images(path, self.LOCK), 'sha256:' + 'b' * 64)
            path.unlink()
            with self.assertRaisesRegex(ValueError, 'Delivery needs delivery-images.json'):
                install.delivery_images(path, self.LOCK)


class DeliveryGrantGateTests(unittest.TestCase):
    """install.py's gate: delivery for a non-home target only under the
    grant the plan kept."""

    def intent(self, target, granted):
        entry = allowlist_entry(target, 'm' * 64, {'environment': ENVIRONMENT, 'optionsSHA256': 'a' * 64})
        return {'plan': {'source': {'repository': HOME, 'projectSHA256': 'p' * 64}, 'target': target, 'home': HOME,
                         'allowlist': {'revision': 1, 'digest': 'd' * 64, 'entry': entry},
                         'deliveryGrant': ({'state': 'kept', 'reason': None, 'environment': ENVIRONMENT,
                                            'optionsSHA256': 'a' * 64} if granted else
                                           {'state': 'not-applied', 'reason': rotation.GRANT_OPTIONS_DIFFER,
                                            'environment': ENVIRONMENT, 'optionsSHA256': 'a' * 64})},
                'completed': {'validate': {'manifestSHA256': 'm' * 64}}}

    def gate(self, target, granted):
        return rotation.Rotation(Path('/nonexistent'), self.intent(target, granted))

    def test_the_gate(self):
        self.assertFalse(self.gate(OTHER, False).allows_delivery(ENVIRONMENT))
        self.assertTrue(self.gate(OTHER, True).allows_delivery(ENVIRONMENT))
        self.assertTrue(self.gate(OTHER, False).allows_delivery(None), 'no delivery station, nothing to admit')
        self.assertTrue(self.gate(HOME, False).allows_delivery(ENVIRONMENT), 'home keeps its own delivery')
        pre_s3 = self.intent(OTHER, False)
        del pre_s3['plan']['deliveryGrant']
        self.assertFalse(rotation.Rotation(Path('/nonexistent'), pre_s3).allows_delivery(ENVIRONMENT))

    def test_the_plan_grant_must_be_the_entry_grant(self):
        intent = self.intent(OTHER, True)
        self.assertEqual(rotation.kept_delivery_grant(intent['plan']),
                         {'environment': ENVIRONMENT, 'optionsSHA256': 'a' * 64})
        self.assertIsNone(rotation.kept_delivery_grant(self.intent(OTHER, False)['plan']))
        for name, change in (
                ('options', lambda plan_: plan_['deliveryGrant'].update(optionsSHA256='b' * 64)),
                ('environment', lambda plan_: plan_['deliveryGrant'].update(environment='elsewhere')),
                ('entry without a grant', lambda plan_: plan_['allowlist']['entry'].update(delivery=None)),
                ('entry of another repository', lambda plan_: plan_['allowlist']['entry'].update(repository=THIRD)),
                ('home target', lambda plan_: plan_.update(target=HOME)),
                ('no entry', lambda plan_: plan_.update(allowlist=None))):
            with self.subTest(name):
                forged = copy.deepcopy(intent)
                change(forged['plan'])
                with self.assertRaises(rotation.AllowlistRefused) as refused:
                    rotation.kept_delivery_grant(forged['plan'])
                self.assertEqual(refused.exception.reason, rotation.DELIVERY_GRANT_DIFFERS)

    def test_local_gate_runs_the_delivery_gate_for_the_installer_run(self):
        import tempfile
        digest = install_rotation.delivery_options_digest({'--delivery': True})
        with tempfile.TemporaryDirectory() as directory:
            manifest = Path(directory) / 'other.project.json'
            manifest.write_text('{}')

            def run(granted, options_sha256):
                intent = self.intent(OTHER, granted)
                intent['plan']['allowlist']['entry']['delivery']['optionsSHA256'] = options_sha256
                intent['plan']['deliveryGrant']['optionsSHA256'] = options_sha256
                intent.update(planDigest='t' * 64, phase='upgrade')
                intent['completed']['validate']['manifestPath'] = str(manifest.resolve())
                args = SimpleNamespace(command='local', rotation_intent='t' * 64, repository=OTHER,
                                       project_manifest=manifest, refresh_github_credential=False, delivery=True)
                with patch.object(rotation, 'read_intent', return_value=intent), \
                        patch.object(rotation, 'lock_held', return_value=True), \
                        patch.object(rotation, 'unbound_record', return_value=None), \
                        patch.object(rotation, 'recorded_home', return_value=HOME):
                    return rotation.local_gate(Path(directory), args)
            with self.assertRaises(rotation.AllowlistRefused) as refused:
                run(False, digest)
            self.assertEqual(refused.exception.reason, rotation.DELIVERY_NOT_GRANTED)
            with self.assertRaises(rotation.AllowlistRefused) as refused:
                run(True, 'a' * 64)
            self.assertEqual(refused.exception.reason, rotation.DELIVERY_GRANT_DIFFERS)
            self.assertTrue(run(True, digest).allows_delivery(ENVIRONMENT))

    def test_local_gate_refuses_a_disconnect_intent_before_the_delivery_gate(self):
        # A disconnect (#1757 S6) runs no installer: its intent is refused
        # before any delivery logic, even with a kept grant.
        intent = self.intent(OTHER, True)
        intent['plan']['operation'] = 'disconnect'
        intent.update(planDigest='t' * 64, phase='upgrade')
        args = SimpleNamespace(command='local', rotation_intent='t' * 64, repository=OTHER,
                               project_manifest=Path('/nonexistent'), refresh_github_credential=False, delivery=True)
        with patch.object(rotation, 'read_intent', return_value=intent), \
                patch.object(rotation, 'lock_held', return_value=True), \
                patch.object(rotation, 'delivery_gate', side_effect=AssertionError('the delivery gate ran')):
            with self.assertRaisesRegex(rotation.Refused, 'never applies to a repository disconnect'):
                rotation.local_gate(Path('/nonexistent'), args)

    def test_configure_identities_refuses_ungranted_delivery_before_any_write(self):
        identity = harness.IdentityRotationTests('test_the_intended_rebind_keeps_keys_and_environment')
        identity.setUp()
        ungranted = copy.deepcopy(identity.intent)
        ungranted['plan']['deliveryGrant'] = None
        with self.assertRaisesRegex(ValueError, 'keeps no delivery grant'):
            identity.configure(rotation.Rotation(Path('/nonexistent'), ungranted), environment='production-test',
                               delivery_namespace='production-test')


class DeliveryOptionsDigestTests(unittest.TestCase):

    def test_the_allowlist_and_the_rotation_share_one_digest(self):
        options = {'--delivery': True, '--delivery-approval': True, '--delivery-registry-egress-cidr': ['10.0.0.0/8']}
        self.assertEqual(allowlist_command.delivery_options_digest(options), install_rotation.delivery_options_digest(options))
        self.assertIsNone(install_rotation.delivery_options_digest({'--delivery-approval': True}))
        self.assertNotEqual(install_rotation.delivery_options_digest(options),
                            install_rotation.delivery_options_digest(dict(options, **{'--delivery-approval': False})))

    def test_a_grant_never_applies_to_the_home_variant_or_without_delivery(self):
        document = delivering(OTHER, 'rest-fights', 30085)
        options = {'--delivery': True}
        grant = {'environment': ENVIRONMENT, 'optionsSHA256': install_rotation.delivery_options_digest(options)}
        self.assertTrue(install_rotation.delivery_granted(options, document, grant))
        self.assertFalse(install_rotation.delivery_granted(options, document, None))
        self.assertFalse(install_rotation.delivery_granted({}, document, grant))
        self.assertFalse(install_rotation.delivery_granted(options, {k: v for k, v in document.items() if k != 'delivery'},
                                                           grant))
        self.assertFalse(install_rotation.delivery_granted(options, document, dict(grant, optionsSHA256='0' * 64)))


if __name__ == '__main__':
    unittest.main()
