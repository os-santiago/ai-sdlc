"""The rotation variant of an installation's desired state (issue #1640).

The go and python evaluation variants of a delivery installation, derived by
the shared base (install_rotation) through both front doors
(install_config.rotation_variant for local, openshift_up.rotation_variant for
openshift up). The parity of the two doors' effective installer options is a
contract test (RotationVariantParityTests in test_install_modes_contract.py).
"""
import copy
import json
from pathlib import Path
import sys
import tempfile
import unittest

import install
import install_config
import install_options
import install_rotation
import openshift_up

sys.path.insert(0, str(Path(__file__).resolve().parent / 'evaluation'))
import eval_repos  # noqa: E402

ROOT = install.ROOT
HOME = 'os-santiago/quarkus-super-heroes'
HOME_MANIFEST = ROOT / 'examples/quarkus-super-heroes-rest-villains.project.json'
ENVIRONMENT = 'ai-sdlc-production'
ROLES = ('go', 'python')


def target(role):
    return 'os-santiago/' + eval_repos.PREFIX + role + '-20261222a'


def local_home(**extra):
    """A delivery LocalInstallation of the home repository: every
    repository-scoped field the document has, external review included."""
    return {'apiVersion': 'ai-sdlc.io/local-install/v1', 'kind': 'LocalInstallation', 'cluster': 'ai-sdlc',
            'provider': 'docker', 'repository': HOME, 'environment': ENVIRONMENT, 'profile': 'verification',
            'images': 'images.lock.json', 'projectManifest': str(HOME_MANIFEST), 'independentReview': True,
            'reviewRepair': True, 'publication': True, 'merge': True, 'delivery': True,
            'externalReviewRepair': True, 'externalReviewActors': ['coderabbitai[bot]'],
            'externalReviewResolveNotApplicable': True, 'generationSeconds': 900, 'runtimeClass': 'ai-sdlc-offline',
            **extra}


PRODUCTION = {'exposure': 'route', 'appsDomain': 'apps.example.test', 'linkModule': 'rest-villains', 'bootstrap': {}}


def openshift_home(production=True, **extra):
    """A delivery openshift-beta configuration of the home repository with
    every repository-scoped install field, and a production section."""
    spec = {'repository': HOME, 'profile': 'verification', 'projectManifest': str(HOME_MANIFEST),
            'environment': ENVIRONMENT, 'independentReview': True, 'publication': True, 'merge': True,
            'reviewRepair': True, 'tektonCI': True, 'delivery': True, 'deliveryApproval': True,
            'deliveryApprovalTimeoutHours': 12, 'deliveryRegistry': {'mode': 'internal'}, 'flowConsole': True,
            'githubAuth': 'gh-cli', 'tektonCIRepositories': [HOME, 'os-santiago/other'],
            'vulnerabilityIntake': {'login': 'intake-bot'}, 'externalReviewRepair': {'actors': ['coderabbitai[bot]']},
            'repositoryManager': {'mode': 'nexus', 'acceptTerms': True}, 'dependencyCacheAuto': True,
            'dependencyCacheWarm': {'enabled': False}, 'generationToolCalls': 2, 'generationToolSeconds': 600,
            'generationSeconds': 900, **extra}
    config = {'apiVersion': openshift_up.API_VERSION, 'kind': openshift_up.KIND, 'cluster': 'ai-sdlc-beta',
              'kubeconfig': '/nonexistent/kubeconfig', 'context': 'admin', 'install': spec,
              'storage': {'storageClass': 'standard-csi'}}
    if production:
        config['production'] = copy.deepcopy(PRODUCTION)
    openshift_up.validate(config)
    return config


class _Targets(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.directory = Path(directory.name)
        self.manifests = {}
        for role in ROLES:
            path = self.directory / (role + '.project.json')
            path.write_text(json.dumps(eval_repos.fill(eval_repos.load_template(role), target(role))))
            self.manifests[role] = path


class SharedBaseTests(_Targets):
    """install_rotation.rotation_variant on registry flags."""

    def test_the_rules_cover_each_repository_option_once(self):
        covered = [flag for rule in install_rotation.RULES for flag in rule.flags]
        self.assertCountEqual(covered, install_options.repository_scoped())

    def test_installation_options_are_kept_and_repository_options_rebound_or_dropped(self):
        options = {'--environment': 'ai-sdlc-eval', '--profile': 'verification', '--tekton-ci': True,
                   '--repository': HOME, '--project-manifest': str(HOME_MANIFEST), '--delivery': True,
                   '--delivery-approval': True, '--tekton-ci-repository': [HOME], '--vulnerability-intake': True,
                   '--vulnerability-intake-login': 'intake-bot', '--generation-tool-calls': 2,
                   '--generation-seconds': 900}
        for role in ROLES:
            with self.subTest(role=role):
                variant = install_rotation.rotation_variant(options, target(role), self.manifests[role])
                self.assertEqual(variant.options, {
                    '--environment': 'ai-sdlc-eval', '--profile': 'verification', '--tekton-ci': True,
                    '--generation-seconds': 900, '--repository': target(role),
                    '--project-manifest': self.manifests[role].resolve(), '--tekton-ci-repository': [target(role)]})
                for flag in ('--delivery', '--delivery-registry', '--vulnerability-intake', '--generation-tool-calls',
                             '--generation-tool-seconds', '--external-review-actor', '--dependency-cache-auto',
                             '--dependency-overlay'):
                    self.assertIn(flag, variant.dropped)

    def test_options_the_target_manifest_supports_are_kept(self):
        options = {'--repository': 'os-santiago/ai-sdlc', '--delivery': True, '--delivery-approval': True,
                   '--dependency-cache-auto': True, '--dependency-cache-warm-seconds': 900,
                   '--generation-tool-calls': 2}
        variant = install_rotation.rotation_variant(options, HOME, HOME_MANIFEST, home=HOME)
        self.assertEqual({flag: variant.options[flag] for flag in options if flag != '--repository'},
                         {flag: value for flag, value in options.items() if flag != '--repository'})
        self.assertNotIn('--delivery', variant.dropped)
        self.assertNotIn('--tekton-ci-repository', variant.options, 'absent, it already defaults to the repository')

    def test_back_home_keeps_the_home_only_options(self):
        # repository rotate --restore: the vulnerability intake and external
        # review settings are the home's own, so the restored policy is the
        # recorded one (#1680 review); every other target drops them.
        options = {'--repository': 'os-santiago/ai-sdlc', '--vulnerability-intake': True,
                   '--vulnerability-intake-login': 'intake-bot', '--external-review-actor': ['coderabbitai[bot]'],
                   '--external-review-repair': True}
        kept = install_rotation.rotation_variant(options, HOME, HOME_MANIFEST, home=HOME)
        self.assertEqual({flag: kept.options.get(flag) for flag in options if flag != '--repository'},
                         {flag: value for flag, value in options.items() if flag != '--repository'})
        for home in (None, 'os-santiago/elsewhere'):
            with self.subTest(home=home):
                variant = install_rotation.rotation_variant(options, HOME, HOME_MANIFEST, home=home)
                self.assertFalse({'--vulnerability-intake', '--external-review-actor'} & set(variant.options))

    def test_delivery_never_crosses_to_another_repository(self):
        """#1643 (from the #1640 audit): the home's delivery settings, the
        push credential included, are dropped for any target other than the
        recorded home, even one whose manifest declares delivery; only a
        rotation back home keeps them."""
        options = {'--repository': 'os-santiago/ai-sdlc', '--delivery': True, '--delivery-approval': True,
                   '--delivery-registry': 'external', '--delivery-registry-host': 'registry.example.test',
                   '--delivery-registry-push-secret': 'home-push', '--delivery-images': '/x/delivery.lock.json'}
        for home in (None, 'os-santiago/elsewhere'):
            with self.subTest(home=home):
                variant = install_rotation.rotation_variant(options, HOME, HOME_MANIFEST, home=home)
                self.assertFalse(set(install_rotation.DELIVERY_FLAGS) & set(variant.options))
                self.assertTrue(set(install_rotation.DELIVERY_FLAGS) <= set(variant.dropped))
        kept = install_rotation.rotation_variant(options, HOME, HOME_MANIFEST, home=HOME)
        self.assertEqual(kept.options['--delivery-registry-push-secret'], 'home-push')

    def test_a_build_bundle_is_refused(self):
        with self.assertRaisesRegex(ValueError, 'refused with --build-bundle'):
            install_rotation.rotation_variant({'--build-bundle': '/b.json', '--repository': HOME}, target('go'),
                                              self.manifests['go'])

    def test_a_manifest_of_another_repository_is_refused(self):
        with self.assertRaisesRegex(ValueError, 'for the installation repository'):
            install_rotation.rotation_variant({'--repository': HOME}, target('python'), self.manifests['go'])

    def test_an_unknown_option_is_refused(self):
        with self.assertRaisesRegex(ValueError, 'Not an installer option: --nope'):
            install_rotation.rotation_variant({'--nope': True}, target('go'), self.manifests['go'])


class LocalFrontDoorTests(_Targets):
    """install_config.rotation_variant: the LocalInstallation overlay."""

    def variant(self, role, **extra):
        return install_config.rotation_variant(local_home(**extra), target(role), self.manifests[role])

    def test_the_eval_variants_drop_delivery_and_keep_the_installation(self):
        home = local_home()
        for role in ROLES:
            with self.subTest(role=role):
                variant = self.variant(role)
                self.assertNotIn('delivery', variant)
                for key in ('externalReviewRepair', 'externalReviewActors', 'externalReviewResolveNotApplicable'):
                    self.assertNotIn(key, variant)
                self.assertEqual(variant['repository'], target(role))
                self.assertEqual(variant['projectManifest'], str(self.manifests[role].resolve()))
                kept = {key: value for key, value in home.items()
                        if key not in ('repository', 'projectManifest', 'delivery') and not key.startswith('external')}
                self.assertEqual({key: variant[key] for key in kept}, kept)

    def test_the_environment_is_kept(self):
        for environment in (ENVIRONMENT, 'ai-sdlc-eval'):
            with self.subTest(environment=environment):
                self.assertEqual(self.variant('go', environment=environment)['environment'], environment)

    def test_the_variant_is_a_valid_installation_document(self):
        for role in ROLES:
            with self.subTest(role=role):
                path = self.directory / (role + '.local-install.json')
                path.write_text(json.dumps(self.variant(role)))
                values, _ = install_config.load(path)
                self.assertEqual(values['repository'], target(role))
                self.assertEqual(values['environment'], ENVIRONMENT)
                self.assertNotIn('delivery', values)

    def test_a_build_bundle_is_refused(self):
        with self.assertRaisesRegex(ValueError, 'refused with --build-bundle'):
            self.variant('go', buildBundle='bundle.json', platform='konflux')

    def test_the_home_document_is_not_changed(self):
        home = local_home()
        install_config.rotation_variant(home, target('go'), self.manifests['go'])
        self.assertEqual(home, local_home())


class OpenShiftFrontDoorTests(_Targets):
    """openshift_up.rotation_variant: the openshift-beta overlay."""

    def test_the_eval_variants_drop_the_repository_fields_and_keep_the_rest(self):
        home = openshift_home()
        dropped = {'delivery', 'deliveryApproval', 'deliveryApprovalTimeoutHours', 'deliveryRegistry',
                   'vulnerabilityIntake', 'externalReviewRepair', 'dependencyCacheAuto', 'dependencyCacheWarm',
                   'generationToolCalls', 'generationToolSeconds'}
        for role in ROLES:
            with self.subTest(role=role):
                variant = openshift_up.rotation_variant(home, target(role), self.manifests[role])
                spec = variant['install']
                self.assertEqual(set(home['install']) - set(spec), dropped)
                self.assertEqual(spec['repository'], target(role))
                self.assertEqual(spec['projectManifest'], str(self.manifests[role].resolve()))
                self.assertEqual(spec['tektonCIRepositories'], [target(role)])
                rebound = {'repository', 'projectManifest', 'tektonCIRepositories'}
                for key in set(spec) - rebound:
                    self.assertEqual(spec[key], home['install'][key], key)
                self.assertEqual({k: v for k, v in variant.items() if k != 'install'},
                                 {k: v for k, v in home.items() if k != 'install'})

    def test_the_push_secret_is_dropped_unless_the_target_is_home(self):
        config = openshift_home(production=False, deliveryRegistry={'mode': 'external', 'host': 'registry.example.test',
                                                  'pushSecret': 'home-push', 'egressCIDRs': ['192.0.2.0/24']})
        for role in ROLES:
            with self.subTest(role=role):
                variant = openshift_up.rotation_variant(config, target(role), self.manifests[role], home=HOME)
                self.assertNotIn('deliveryRegistry', variant['install'])
                self.assertNotIn('--delivery-registry-push-secret', openshift_up.installer_args(variant, 'local'))
        home = openshift_up.rotation_variant(config, HOME, HOME_MANIFEST, home=HOME)
        self.assertEqual(home['install']['deliveryRegistry']['pushSecret'], 'home-push')

    def test_production_is_untouched(self):
        for role in ROLES:
            with self.subTest(role=role):
                variant = openshift_up.rotation_variant(openshift_home(), target(role), self.manifests[role])
                self.assertEqual(variant['production'], PRODUCTION)
                # A rotation never runs the production role: installer_args
                # is what the variant feeds.
                argv = openshift_up.installer_args(variant)
                self.assertNotIn('--delivery', argv)
                self.assertEqual(argv[argv.index('--repository') + 1], target(role))

    def test_the_environment_is_kept(self):
        for environment in (ENVIRONMENT, 'ai-sdlc-eval'):
            with self.subTest(environment=environment):
                home = openshift_home(production=False, environment=environment)
                variant = openshift_up.rotation_variant(home, target('python'), self.manifests['python'])
                self.assertEqual(variant['install']['environment'], environment)
                argv = openshift_up.installer_args(variant)
                self.assertEqual(argv[argv.index('--environment') + 1], environment)

    def test_without_production_the_variant_is_a_valid_configuration(self):
        for role in ROLES:
            with self.subTest(role=role):
                openshift_up.validate(openshift_up.rotation_variant(openshift_home(production=False), target(role),
                                                                    self.manifests[role]))

    def test_the_home_configuration_is_not_changed(self):
        home = openshift_home()
        openshift_up.rotation_variant(home, target('go'), self.manifests['go'])
        self.assertEqual(home, openshift_home())


if __name__ == '__main__':
    unittest.main()
