"""The rotation variant of an installation's desired state (issue #1640).

The go and python evaluation variants of a delivery installation, derived by
the shared base (install_rotation) through both front doors
(install_config.rotation_variant for local, openshift_up.rotation_variant for
openshift up). The parity of the two doors' effective installer options is a
contract test (RotationVariantParityTests in test_install_modes_contract.py).
"""
import copy
import itertools
import json
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

import candidate_install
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
                    '--project-manifest': self.manifests[role].resolve(), '--tekton-ci-repository': [target(role)],
                    # The installed tool budget is kept (#1689), whatever the
                    # target manifest declares.
                    '--generation-tool-calls': 2})
                for flag in ('--delivery', '--delivery-registry', '--vulnerability-intake', '--external-review-actor',
                             '--dependency-cache-auto', '--dependency-overlay'):
                    self.assertIn(flag, variant.dropped)
                for flag in ('--generation-tool-calls', '--generation-tool-seconds'):
                    self.assertNotIn(flag, variant.dropped)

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
                   'vulnerabilityIntake', 'externalReviewRepair', 'dependencyCacheAuto', 'dependencyCacheWarm'}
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


# A model upstream document the installer accepts (validate_upstream), with a
# call window that leaves room for a 600 s tool call in 900 s.
UPSTREAM = {'adapter': 'openai', 'url': 'http://10.89.0.1:18090/v1/chat/completions', 'model': 'local-model',
            'cidr': '10.89.0.1/32', 'port': 18090, 'seconds': 220, 'directAnswers': True, 'callSeconds': 240,
            'reviewCallSeconds': 170, 'credentialSecret': ''}


# The refusals require_unchanged_tool_budget made at d746ecd3, before
# INSTALLED_BOUNDS existed, copied literally from that revision and reviewed
# (#1691 audit): the contract test's reference, independent of the table.
REVIEWED_INSTALLED_REFUSALS = {
    'maxSteps': 'Installed SCC tool budget differs; repeat the recorded --generation-steps. No runtime transition '
                'changes a selected budget: changing it requires a reinstallation (the reviewed 16-to-24-step '
                'transition applies only to its original source)',
    'maxSeconds': 'Installed generation time budget differs; repeat the recorded --generation-seconds. No runtime '
                  'transition changes it: changing an installed budget requires a reinstallation',
    'callSeconds': 'Installed model service differs; use a reviewed runtime transition before reconciliation',
    'maxTokens': 'Installed generation answer-token bound differs; repeat the recorded --generation-answer-tokens. '
                 'No runtime transition changes it: changing an installed bound requires a reinstallation',
    'tools': 'Installed generator tool budget differs; repeat the recorded --generation-tool-calls and '
             '--generation-tool-seconds (none when tools are off). No runtime transition changes it: '
             'changing an installed budget requires a reinstallation',
    'model.Limits': 'Installed model budget differs; use a reviewed runtime transition before reconciliation',
}


class ImmutableOptionContractTests(unittest.TestCase):
    """#1689: the installer options no installer run changes have one source
    of truth, candidate_install.INSTALLED_BOUNDS (with RUNTIME_CLASS_BOUND).
    These tests derive that set from the installer's own guards and check
    the two components that read it against them: the rotation variant
    never drops or changes one of these options, and repository rotate's
    plan-time comparison with the installation refuses exactly what the
    installer run would refuse."""

    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.upstream = Path(directory.name) / 'upstream.json'
        self.upstream.write_text(json.dumps(UPSTREAM))
        self.lock_path = install.LOCAL / 'images.lock.json'
        self.lock = install.image_lock(self.lock_path)

    def render(self, options, platform='kind'):
        """The execution values install.py renders for the options, in its
        order: desired_values, apply_model_upstream, then the tool budget
        (with the Kata default when --generation-tool-seconds is omitted)."""
        upstream = options.get('--model-upstream')
        runtime_class = options.get('--runtime-class') or candidate_install.DEFAULT_RUNTIME_CLASS
        values = candidate_install.desired_values(
            install.ROOT, self.lock_path, self.lock, verification=True,
            generation_seconds=options.get('--generation-seconds'), generation_steps=options.get('--generation-steps'),
            model_upstream=upstream is not None, runtime_class=runtime_class,
            generation_answer_tokens=options.get('--generation-answer-tokens'))
        if upstream is not None:
            candidate_install.apply_model_upstream(values, upstream)
        tools = candidate_install.tool_options(options.get('--generation-tool-calls'),
                                               options.get('--generation-tool-seconds'))
        if tools is not None:
            if options.get('--generation-tool-seconds') is None and candidate_install.vm_sandbox_runtime(platform, runtime_class):
                tools = (tools[0], candidate_install.sandbox_tool_seconds(
                    json.loads(values['candidate']['configJSON'])['profile']))
            candidate_install.apply_generation_tools(values, *tools)
        return values

    def guard(self, installed, desired):
        """require_unchanged_tool_budget's refusal of desired over the
        installed values, or None."""
        with patch.object(candidate_install, 'installed_execution_config',
                          lambda kubectl: json.loads(installed['candidate']['configJSON'])):
            try:
                candidate_install.require_unchanged_tool_budget(['kubectl'], desired)
            except ValueError as error:
                return str(error)
        return None

    def home(self):
        return {'--generation-seconds': 900, '--generation-steps': 32, '--generation-answer-tokens': 6000,
                '--model-upstream': str(self.upstream), '--generation-tool-calls': 4, '--generation-tool-seconds': 600,
                '--runtime-class': 'kata'}

    def test_the_table_is_what_the_installer_guard_refuses(self):
        """Every field of a rendered execution configuration, perturbed or
        removed in the desired values: the fields the guard refuses, and
        its refusal for each, are the table."""
        installed = self.render(self.home())
        config = json.loads(installed['candidate']['configJSON'])

        def perturbed(value):
            if isinstance(value, bool):
                return not value
            if isinstance(value, int):
                return value + 1
            if isinstance(value, str):
                return value + 'x'
            if isinstance(value, dict):
                return dict(value, perturbed=1)
            return [value]
        paths = [('profile', key) for key in config['profile']] + [('model', key) for key in config['model']] + \
                [(key,) for key in config if key not in ('profile', 'model')]
        refused = {}
        for path in paths:
            for change in ('perturb', 'remove'):
                desired = copy.deepcopy(config)
                parent = desired
                for key in path[:-1]:
                    parent = parent[key]
                if change == 'perturb':
                    parent[path[-1]] = perturbed(parent[path[-1]])
                else:
                    del parent[path[-1]]
                message = self.guard(installed, {'candidate': {'configJSON': json.dumps(desired)}})
                if message is not None:
                    name = '.'.join(path) if path[0] == 'model' else path[-1]
                    self.assertEqual(refused.setdefault(name, message), message, name)
        # An independent reference: the reviewed list of refusals the guard made
        # before the table existed (d746ecd3), field by field. A bound
        # missing from the table, or a changed refusal, fails here.
        self.assertEqual(refused, REVIEWED_INSTALLED_REFUSALS)
        self.assertEqual({bound.name: bound.refusal for bound in candidate_install.INSTALLED_BOUNDS},
                         REVIEWED_INSTALLED_REFUSALS)
        self.assertIsNone(self.guard(installed, installed))

    def test_each_immutable_option_selects_its_field(self):
        """The flags of a bound are the installer options that change its
        field: render the home, change one option, and the field differs."""
        base = self.home()
        other = {'--generation-seconds': 1200, '--generation-steps': 48, '--generation-answer-tokens': 8192,
                 '--model-upstream': None, '--generation-tool-calls': 2, '--generation-tool-seconds': 300,
                 '--runtime-class': 'gvisor'}
        self.assertEqual(sorted(other), list(candidate_install.immutable_flags()))
        installed = json.loads(self.render(base)['candidate']['configJSON'])
        for bound in candidate_install.INSTALLED_BOUNDS + (candidate_install.RUNTIME_CLASS_BOUND,):
            for flag in bound.flags:
                with self.subTest(bound=bound.name, flag=flag):
                    self.assertIn(flag, install_options.BY_FLAG)
                    changed = dict(base, **{flag: other[flag]})
                    if flag == '--model-upstream':
                        # Without a model upstream the larger step and token budgets are refused.
                        changed.update({'--generation-steps': None, '--generation-answer-tokens': None})
                    desired = json.loads(self.render(changed)['candidate']['configJSON'])
                    if bound is candidate_install.RUNTIME_CLASS_BOUND:
                        self.assertNotEqual(candidate_install.installed_runtime_class(desired),
                                            candidate_install.installed_runtime_class(installed))
                    else:
                        self.assertNotEqual(candidate_install.bound_value(desired, bound.name),
                                            candidate_install.bound_value(installed, bound.name))

    def test_the_plan_comparison_refuses_exactly_what_the_installer_run_refuses(self):
        """installed_bound_differences (repository rotate's plan check) over
        every combination of the options against one installation agrees
        with require_unchanged_tool_budget and require_runtime_class."""
        home = dict(self.home(), **{'--runtime-class': None})
        choices = {'--generation-seconds': (None, 900), '--generation-steps': (None, 32),
                   '--generation-answer-tokens': (None, 6000), '--model-upstream': (None, str(self.upstream)),
                   '--generation-tool-calls': (None, 2, 4), '--generation-tool-seconds': (None, 300, 600)}
        # Installations with and without a model upstream, larger budgets and tools.
        homes = (home, {'--generation-seconds': 900, '--model-upstream': str(self.upstream)},
                 {'--generation-seconds': 900, '--generation-tool-calls': 4, '--generation-tool-seconds': 600}, {})
        compared, refused = 0, set()
        for installed_options in homes:
            installed = self.render(installed_options)
            for combination in itertools.product(*choices.values()):
                options = {flag: value for flag, value in zip(choices, combination) if value is not None}
                try:
                    desired = self.render(options)
                except ValueError:
                    continue  # the installer refuses these options before comparing anything
                compared += 1
                with self.subTest(installed=installed_options, options=options):
                    differences = candidate_install.installed_bound_differences(
                        json.loads(installed['candidate']['configJSON']), options, 'kind')
                    refusal = self.guard(installed, desired)
                    self.assertEqual(differences[0].refusal if differences else None, refusal)
                    refused.add(refusal)
        self.assertGreater(compared, 80)
        # Each bound the comparison decides is the first refusal somewhere.
        self.assertEqual(refused - {None}, {bound.refusal for bound in candidate_install.INSTALLED_BOUNDS
                                            if bound.name != 'model.Limits'})
        # The sandbox class: omitting an installed class is refused, naming it is not.
        kata = self.render(dict(home, **{'--runtime-class': 'kata'}))
        config = json.loads(kata['candidate']['configJSON'])
        self.assertEqual(candidate_install.installed_bound_differences(config, home, 'kind'),
                         [candidate_install.RUNTIME_CLASS_BOUND])
        self.assertEqual(candidate_install.installed_bound_differences(config, dict(home, **{'--runtime-class': 'kata'}),
                                                                       'kind'), [])
        with patch.object(candidate_install, 'installed_execution_config', lambda kubectl: config), \
                self.assertRaisesRegex(ValueError, 'pass --runtime-class kata'):
            candidate_install.require_runtime_class(['kubectl'], None)
        # On a Kata sandbox an omitted tool window keeps the recorded one
        # (keep_recorded_tool_seconds): any recorded window matches.
        options = {flag: value for flag, value in home.items() if flag != '--generation-tool-seconds'}
        options['--runtime-class'] = 'kata'
        self.assertEqual(candidate_install.installed_bound_differences(config, options, 'openshift'), [])
        # A recorded window other than the computed Kata default (600 s here) is kept too.
        recorded = json.loads(self.render(dict(home, **{'--runtime-class': 'kata', '--generation-tool-seconds': 300}))
                              ['candidate']['configJSON'])
        self.assertEqual(candidate_install.sandbox_tool_seconds(recorded['profile']), 600)
        self.assertEqual(candidate_install.installed_bound_differences(recorded, options, 'openshift'), [])
        self.assertEqual([bound.name for bound in candidate_install.installed_bound_differences(config, options, 'kind')],
                         ['tools'])
        self.assertEqual(candidate_install.installed_bound_differences(None, options, 'kind'), [])

    def test_no_other_installer_option_moves_a_bound_field(self):
        """The reverse check: every other desired_values option, switched on,
        changes no INSTALLED_BOUNDS field and no RuntimeClass."""
        def fields(**kwargs):
            values = candidate_install.desired_values(install.ROOT, self.lock_path, self.lock, verification=True,
                                                      **kwargs)
            config = json.loads(values['candidate']['configJSON'])
            return ({bound.name: candidate_install.bound_value(config, bound.name)
                     for bound in candidate_install.INSTALLED_BOUNDS}, candidate_install.installed_runtime_class(config))
        base = fields()
        for kwargs in ({'review': True}, {'review': True, 'repair': True}, {'review': True, 'verdict_reask': True},
                       {'review': True, 'repair': True, 'verification_repair': True},
                       {'review': True, 'publication': True}, {'review': True, 'publication': True, 'merge': True}):
            with self.subTest(kwargs=kwargs):
                self.assertEqual(fields(**kwargs), base)

    def test_a_malformed_model_section_is_refused_explicitly(self):
        for model in ([], 'x', 1):
            with self.subTest(model=model), self.assertRaisesRegex(ValueError, 'malformed'):
                candidate_install.bound_value({'profile': {}, 'model': model}, 'model.Limits')
        installed = json.loads(self.render(self.home())['candidate']['configJSON'])
        installed['model'] = []
        with self.assertRaisesRegex(ValueError, 'malformed'):
            candidate_install.installed_bound_differences(installed, self.home(), 'kind')

    def upstream_document(self, **fields):
        path = Path(self.upstream).with_name('upstream-%d.json' % len(list(Path(self.upstream).parent.iterdir())))
        path.write_text(json.dumps(dict(UPSTREAM, **fields)))
        return str(path)

    def test_an_omitted_kata_window_is_checked_in_the_installer_order(self):
        """CodeRabbit on #1691: the installer first renders the computed Kata
        default and checks its room, then keeps the recorded window. With
        maxSeconds 600 and a 480 s call window the default (300 s) has no
        room, so the installer refuses even though the recorded 120 s fits:
        the plan check refuses too."""
        upstream = self.upstream_document(callSeconds=480, seconds=300)
        recorded = self.render({'--model-upstream': upstream, '--generation-tool-calls': 4,
                                '--generation-tool-seconds': 120, '--runtime-class': 'kata'}, 'openshift')
        config = json.loads(recorded['candidate']['configJSON'])
        self.assertEqual((config['profile']['maxSeconds'], config['profile']['callSeconds'], config['profile']['tools']),
                         (600, 480, {'calls': 4, 'seconds': 120}))
        options = {'--model-upstream': upstream, '--generation-tool-calls': 4, '--runtime-class': 'kata'}
        with self.assertRaisesRegex(ValueError, 'A generator tool call of 300 s leaves no room'):
            self.render(options, 'openshift')  # the installer run
        with self.assertRaisesRegex(ValueError, 'A generator tool call of 300 s leaves no room'):
            candidate_install.installed_bound_differences(config, options, 'openshift')
        # With room for the default, the recorded window is kept, as the installer keeps it.
        roomy = self.upstream_document(callSeconds=240, seconds=220)
        recorded = json.loads(self.render(dict(options, **{'--model-upstream': roomy, '--generation-tool-seconds': 120}),
                                          'openshift')['candidate']['configJSON'])
        self.assertEqual(candidate_install.installed_bound_differences(recorded, dict(options, **{'--model-upstream': roomy}),
                                                                       'openshift'), [])

    def test_the_live_i6_installation_passes(self):
        """The SNO intent's shape (#1645): 64 steps, a 330 s model call
        window, 4 tool calls with an explicit 600 s window, within 1800 s;
        with and without the kata RuntimeClass named."""
        upstream = self.upstream_document(callSeconds=330, seconds=300)
        for runtime_class in (None, 'kata'):
            options = {'--generation-seconds': 1800, '--generation-steps': 64, '--model-upstream': upstream,
                       '--generation-tool-calls': 4, '--generation-tool-seconds': 600}
            if runtime_class:
                options['--runtime-class'] = runtime_class
            with self.subTest(runtime_class=runtime_class):
                installed = self.render(options, 'openshift')
                config = json.loads(installed['candidate']['configJSON'])
                self.assertEqual((config['profile']['maxSteps'], config['profile']['callSeconds'],
                                  config['profile']['tools']), (64, 330, {'calls': 4, 'seconds': 600}))
                self.assertEqual(candidate_install.installed_bound_differences(config, options, 'openshift'), [])
                self.assertIsNone(self.guard(installed, self.render(options, 'openshift')))

    def test_the_rotation_keeps_every_immutable_option(self):
        options = {'--repository': HOME, '--project-manifest': str(HOME_MANIFEST), **{
            flag: value for flag, value in self.home().items()}}
        immutable = set(candidate_install.immutable_flags())
        for rule in install_rotation.RULES:
            if immutable & set(rule.flags):
                self.assertEqual(rule.action, install_rotation.KEEP, rule.flags)
        for flag in immutable:
            option = install_options.BY_FLAG[flag]
            self.assertTrue(option.scope == install_options.INSTALLATION or any(
                flag in rule.flags and rule.action == install_rotation.KEEP for rule in install_rotation.RULES), flag)
        with tempfile.TemporaryDirectory() as directory:
            for role in ROLES + ('java',):
                path = Path(directory) / (role + '.project.json')
                path.write_text(json.dumps(eval_repos.fill(eval_repos.load_template(role), target(role))))
                for home in (None, HOME):
                    with self.subTest(role=role, home=home):
                        variant = install_rotation.rotation_variant(options, target(role), path, home=home)
                        self.assertEqual(install_rotation.immutable_changes(options, variant.options), [])
                        self.assertFalse(immutable & set(variant.dropped))
            restored = install_rotation.rotation_variant(options, HOME, HOME_MANIFEST, home=HOME)
            self.assertEqual(install_rotation.immutable_changes(options, restored.options), [])

    def test_a_rule_that_drops_an_immutable_option_fails_the_module_check(self):
        rules = tuple(install_rotation.Rule(rule.flags, install_rotation.DROP, rule.reason)
                      if rule.action == install_rotation.KEEP else rule for rule in install_rotation.RULES)
        with patch.object(install_rotation, 'RULES', rules), \
                self.assertRaisesRegex(AssertionError, 'immutable installer option'):
            install_rotation._check()
        install_rotation._check()

    def test_immutable_changes_names_a_dropped_added_or_changed_option(self):
        changes = install_rotation.immutable_changes
        self.assertEqual(changes({'--generation-tool-calls': 4}, {}), ['--generation-tool-calls'])
        self.assertEqual(changes({}, {'--generation-tool-calls': 4}), ['--generation-tool-calls'])
        self.assertEqual(changes({'--generation-seconds': 900}, {'--generation-seconds': 600}), ['--generation-seconds'])
        self.assertEqual(changes({'--model-upstream': '/u.json'}, {'--model-upstream': Path('/u.json')}), [])
        self.assertEqual(changes({'--delivery': True}, {}), [], 'not an immutable option')


if __name__ == '__main__':
    unittest.main()
