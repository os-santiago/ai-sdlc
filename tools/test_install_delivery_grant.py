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


def delivering(repository_, deployment, node_port):
    """The home example manifest re-pointed at repository_, with its one
    delivery module's Deployment and NodePort replaced."""
    manifest = json.loads(HOME_MANIFEST.read_text())
    manifest['repository'] = repository_
    module = manifest['delivery']['modules'][0]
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

    def granted(self, deployment='rest-fights', node_port=30085, **kwargs):
        """OTHER allowlisted with a delivery grant for its delivering manifest."""
        path = self.manifest_file('other-delivering.project.json', delivering(OTHER, deployment, node_port))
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
        self.assertIsNone(planned['deliveryGrant'])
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
        self.assertIsNone(planned['deliveryGrant'])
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
        path = self.granted(deployment='rest-villains')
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


class DeliveryGrantGateTests(unittest.TestCase):
    """install.py's gate: delivery for a non-home target only under the
    grant the plan kept."""

    def intent(self, target, granted):
        return {'plan': {'source': {'repository': HOME, 'projectSHA256': 'p' * 64}, 'target': target, 'home': HOME,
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
