"""./install.sh quickstart, console and uninstall with stubbed tools: no
cluster, container runtime, network or GitHub call is made."""
import contextlib
import io
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import install
import install_config
import install_console
import install_quickstart as quickstart
import github_merge_install
import install_uninstall
import project_install

ROOT = install.ROOT
UPSTREAM = {'adapter': 'openai', 'url': 'http://10.89.0.1:18090/v1/chat/completions', 'model': 'claude-sonnet',
            'cidr': '10.89.0.1/32', 'port': 18090, 'seconds': 300, 'directAnswers': False,
            'callSeconds': 330, 'reviewCallSeconds': 170, 'credentialSecret': ''}


def completed(returncode=0, stdout=''):
    return subprocess.CompletedProcess([], returncode, stdout, '')


def receipt_digest(manifest_path):
    return github_merge_install.body_sha256(project_install.ruleset_body(json.loads(Path(manifest_path).read_text())))


def ok_checks():
    return [quickstart.check('platform', 'ok', 'platform-supported', 'Linux x86_64')]


class Fixture(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        environment = patch.dict(os.environ, {'XDG_STATE_HOME': str(self.root / 'state'),
                                              'XDG_CONFIG_HOME': str(self.root / 'config'),
                                              'XDG_CACHE_HOME': str(self.root / 'cache')})
        environment.start()
        self.addCleanup(environment.stop)
        self.inputs = self.root / 'inputs'
        self.inputs.mkdir()
        manifest = json.loads((ROOT / 'examples/ai-sdlc-sample.project.json').read_text())
        manifest['repository'] = 'example/service'
        del manifest['merge']['rulesetID']
        self.manifest = self.write('manifest.json', manifest)
        self.upstream = self.write('upstream.json', UPSTREAM)
        lock = json.loads((install.LOCAL / 'images.lock.json').read_text())
        self.images = self.write('images.lock.json', lock)
        self.write('console-images.json', {'version': 'ai-sdlc.console-images/v1', 'revision': lock['image']['tag'],
                                           'digest': 'sha256:' + 'a' * 64})

    def write(self, name, document):
        path = self.inputs / name
        path.write_text(json.dumps(document))
        return path

    def delivery_args(self, *extra):
        return ['--yes', '--cluster', 'qs-eval', '--repository', 'example/service', '--profile', 'delivery',
                '--images', str(self.images), '--model-upstream', str(self.upstream),
                '--project-manifest', str(self.manifest), *extra]


class DispatchTests(unittest.TestCase):
    def test_new_subcommands_are_delegated_before_any_installer_step(self):
        for command, module in (('quickstart', quickstart), ('console', install_console), ('uninstall', install_uninstall)):
            with self.subTest(command=command), patch.object(module, 'main', return_value=0) as main, \
                    patch.object(install.install_config, 'resolve') as resolve, patch.object(install, 'tools') as tools, \
                    patch.object(install, 'run') as run:
                self.assertEqual(install.main([command, '--cluster', 'fixture']), 0)
                main.assert_called_once_with(['--cluster', 'fixture'])
                resolve.assert_not_called(); tools.assert_not_called(); run.assert_not_called()

    def test_the_ruleset_error_is_structured_and_keeps_its_message(self):
        manifest = {'merge': {'rulesetID': 1}}
        with self.assertRaises(project_install.RulesetIDRequired) as raised:
            project_install.require_ruleset(manifest, {'RulesetID': 4242})
        self.assertEqual(raised.exception.ruleset_id, 4242)
        self.assertIsInstance(raised.exception, ValueError)
        self.assertIn('Set merge.rulesetID to 4242', str(raised.exception))
        project_install.require_ruleset({'merge': {'rulesetID': 4242}}, {'RulesetID': 4242})


class AnswerTests(Fixture):
    def base(self, **values):
        return dict({'apiVersion': quickstart.API_VERSION, 'kind': quickstart.KIND, 'cluster': 'qs-eval',
                     'repository': 'example/service', 'profile': 'maintenance'}, **values)

    def test_invalid_or_credential_bearing_answers_are_refused(self):
        delivery = dict(profile='delivery', githubAuth='gh-cli', modelUpstream='u.json', projectManifest='m.json',
                        images='i.json')
        for answers in (self.base(token='secret'), self.base(cluster='../host'), self.base(profile='active'),
                        self.base(images='a', release='v1'), self.base(modelCredentialFile='c'),
                        self.base(workers=9), self.base(apiVersion='v2'), self.base(timeout='forever'),
                        self.base(**dict(delivery, modelUpstream=None)), self.base(**dict(delivery, githubAuth='none')),
                        self.base(**dict(delivery, repository='Example/Service')),
                        self.base(**{k: v for k, v in delivery.items() if k != 'projectManifest'}),
                        self.base(projectManifest='m.json'),
                        self.base(recorded={'mergeRulesetID': 0}),
                        self.base(recorded={'mergeRulesetID': 7, 'recordedAt': 5}),
                        self.base(recorded={'mergeRulesetID': 7, 'receipt': ['x']}),
                        self.base(bridgeConfig='b.json'), self.base(admissionFeedback=True),
                        self.base(**dict(delivery, admissionFeedback='yes')),
                        self.base(**dict(delivery, modelUpstream=None, bridgeConfig='b.json'))):
            answers = {k: v for k, v in answers.items() if v is not None}
            with self.subTest(answers=answers), self.assertRaises(ValueError):
                quickstart.validate(answers)
        quickstart.validate(self.base(**delivery))
        quickstart.validate(self.base(**dict(delivery, bridgeConfig='b.json')))
        quickstart.validate(self.base(**dict(delivery, admissionFeedback=False)))
        quickstart.validate(self.base(admissionFeedback=False))

    def test_flags_must_agree_with_the_reviewed_configuration(self):
        config = self.root / 'quickstart.json'
        config.write_text(json.dumps(self.base()))
        args = quickstart.parser().parse_args(['--config', str(config), '--cluster', 'other'])
        with self.assertRaisesRegex(ValueError, 'conflicts'):
            quickstart.collect(args, False)
        args = quickstart.parser().parse_args(['--config', str(config), '--cluster', 'qs-eval'])
        self.assertEqual(quickstart.collect(args, False)['cluster'], 'qs-eval')

    def test_prompts_offer_defaults_and_ask_only_for_missing_answers(self):
        replies = iter(['', 'delivery', 'example/service', str(self.upstream), '', str(self.manifest), str(self.images)])
        questions = []

        def prompt(question):
            questions.append(question)
            return next(replies)
        with patch.object(quickstart, 'seam', return_value=None):
            answers = quickstart.collect(quickstart.parser().parse_args([]), True, prompt)
        self.assertEqual(answers['cluster'], quickstart.DEFAULT_CLUSTER)
        self.assertEqual(answers['githubAuth'], 'gh-cli')
        self.assertTrue(answers['flowConsole'])
        self.assertEqual(answers['projectManifest'], str(self.manifest.resolve()))
        self.assertIn('default: ' + quickstart.DEFAULT_CLUSTER, questions[0])
        self.assertNotIn('modelCredentialFile', answers)

    def test_non_interactive_runs_name_the_missing_flag(self):
        args = quickstart.parser().parse_args(['--yes', '--cluster', 'qs-eval', '--repository', 'example/service',
                                               '--profile', 'delivery'])
        with patch.object(quickstart, 'seam', return_value=None):
            answers = quickstart.collect(args, False)
            missing = {c['id']: c for c in quickstart.missing_inputs(answers)}
            with self.assertRaisesRegex(ValueError, '--model-upstream'):
                quickstart.validate(answers)
        self.assertEqual(missing['model-upstream']['reason'], 'model-upstream-missing')
        self.assertIn('--model-upstream FILE', missing['model-upstream']['remedy'])
        self.assertEqual(missing['project-manifest']['reason'], 'project-manifest-missing')
        self.assertIn('--project-manifest FILE', missing['project-manifest']['remedy'])

    def test_check_reports_missing_inputs_as_failed_checks_not_an_installation_failure(self):
        # #1123 item 2.
        output = io.StringIO()
        observed = []

        def prerequisites(answers, manifest=None, workdir=None):
            observed.append(workdir)
            return quickstart.input_checks(answers, workdir)
        with patch.object(quickstart, 'prerequisites', side_effect=prerequisites), \
                patch.object(quickstart, 'checkout_image_check',
                             return_value=quickstart.check('image-lock', 'ok', 'image-lock-checkout', {})), \
                patch.object(install, 'main', side_effect=AssertionError('installer ran')), \
                contextlib.redirect_stderr(output):
            status = quickstart.main(['--check', '--yes', '--profile', 'delivery'], interactive=False)
        text = output.getvalue()
        self.assertEqual(status, 1)
        self.assertEqual(observed, [None])   # no cluster: no working directory either
        for reason in ('cluster-missing', 'repository-missing', 'model-upstream-missing', 'project-manifest-missing'):
            self.assertIn('(' + reason + ')', text)
        self.assertIn('[fail] model-upstream: the delivery profile needs a model upstream', text)
        self.assertIn('remedy: pass --repository OWNER/REPO that you administer', text)
        self.assertIn('Prerequisites failed', text)
        self.assertNotIn('Installation failed', text)
        self.assertFalse(quickstart.default_workdir(quickstart.DEFAULT_CLUSTER).exists())

    def test_maintenance_needs_no_repository_answer(self):
        # #1369: maintenance evaluates the host without GitHub access; the
        # LocalInstallation schema still requires an OWNER/REPO string, filled
        # with the explicit internal placeholder.
        args = quickstart.parser().parse_args(['--yes', '--cluster', 'qs-eval', '--profile', 'maintenance'])
        answers = quickstart.collect(args, False)
        self.assertEqual(answers['repository'], quickstart.NO_REPOSITORY)
        raw = self.base()
        del raw['repository']
        quickstart.validate(raw)
        self.assertEqual(quickstart.missing_inputs({'cluster': 'qs-eval', 'profile': 'maintenance'}), [])
        # Delivery and shadow still require a target before any GitHub access.
        for profile in ('delivery', 'shadow'):
            missing = {c['id']: c for c in quickstart.missing_inputs({'cluster': 'qs-eval', 'profile': profile})}
            self.assertEqual(missing['repository']['reason'], 'repository-missing')
        # An explicit repository for maintenance is still honoured.
        args = quickstart.parser().parse_args(['--yes', '--cluster', 'qs-eval', '--profile', 'maintenance',
                                               '--repository', 'example/service'])
        self.assertEqual(quickstart.collect(args, False)['repository'], 'example/service')

    def test_maintenance_refuses_a_github_auth_connection(self):
        # #1369: githubAuth gh-cli would hand the repository — the placeholder
        # when none was given — to the GitHub client; maintenance has none.
        for answers in (self.base(githubAuth='gh-cli'), self.base(githubAuth='gh-cli', repository=None)):
            answers = {key: value for key, value in answers.items() if value is not None}
            with self.subTest(answers=answers), self.assertRaisesRegex(ValueError, 'githubAuth must be none'):
                quickstart.validate(answers)
        args = quickstart.parser().parse_args(['--yes', '--cluster', 'qs-eval', '--profile', 'maintenance',
                                               '--github-auth', 'gh-cli'])
        with self.assertRaisesRegex(ValueError, 'githubAuth must be none'):
            quickstart.collect(args, False)
        # The refusal happens during collect, before any prerequisite check.
        with patch.object(quickstart, 'prerequisites', side_effect=AssertionError('prerequisites ran')), \
                self.assertRaisesRegex(ValueError, 'githubAuth must be none'):
            quickstart.main(['--check', '--yes', '--cluster', 'qs-eval', '--profile', 'maintenance',
                             '--github-auth', 'gh-cli'], interactive=False)
        # Omitted or explicit none stays valid; shadow keeps its gh-cli option.
        quickstart.validate(self.base())
        quickstart.validate(self.base(githubAuth='none'))
        quickstart.validate(self.base(profile='shadow', githubAuth='gh-cli'))
        quickstart.validate(self.base(profile='shadow'))

    def test_the_maintenance_placeholder_is_refused_for_other_profiles(self):
        # A persisted maintenance config edited to delivery or shadow must not
        # turn the internal placeholder into a live GitHub target.
        for profile in ('delivery', 'shadow'):
            answers = self.base(profile=profile, repository=quickstart.NO_REPOSITORY)
            with self.subTest(profile=profile), self.assertRaisesRegex(ValueError, 'maintenance placeholder'):
                quickstart.validate(answers, allow_missing=True)
        config = self.root / 'quickstart.json'
        config.write_text(json.dumps(self.base(profile='delivery', repository=quickstart.NO_REPOSITORY)))
        args = quickstart.parser().parse_args(['--config', str(config), '--yes'])
        with self.assertRaisesRegex(ValueError, 'maintenance placeholder'):
            quickstart.collect(args, False)
        # Maintenance keeps the placeholder; a missing profile is still a
        # missing input rather than a placeholder refusal.
        quickstart.validate(self.base(repository=quickstart.NO_REPOSITORY))
        missing = quickstart.missing_inputs({'cluster': 'qs-eval', 'repository': quickstart.NO_REPOSITORY})
        self.assertEqual([c['id'] for c in missing], ['profile'])

    def test_the_repository_question_is_skipped_for_maintenance(self):
        replies = iter(['qs-eval', 'maintenance'])
        questions = []

        def prompt(question):
            questions.append(question)
            return next(replies)
        answers = quickstart.collect(quickstart.parser().parse_args([]), True, prompt)
        self.assertEqual(answers['repository'], quickstart.NO_REPOSITORY)
        self.assertEqual(len(questions), 2)
        self.assertFalse(any(question.startswith('GitHub repository') for question in questions), questions)

    def test_check_reports_repository_missing_for_shadow_and_delivery_but_not_maintenance(self):
        # #1369: same --check preflight, per profile.
        for profile, expected in (('maintenance', 0), ('shadow', 1), ('delivery', 1)):
            output = io.StringIO()
            with patch.object(quickstart, 'prerequisites',
                              side_effect=lambda answers, manifest=None, workdir=None: quickstart.input_checks(answers, workdir)), \
                    patch.object(install, 'main', side_effect=AssertionError('installer ran')), \
                    contextlib.redirect_stderr(output):
                status = quickstart.main(['--check', '--yes', '--cluster', 'qs-eval', '--profile', profile],
                                         interactive=False)
            self.assertEqual(status, expected, (profile, output.getvalue()))
            self.assertEqual('(repository-missing)' in output.getvalue(), expected == 1, profile)


HEAD = 'a' * 40


def published(revision, directory, include_console):
    return {'revision': revision, 'imageRevision': revision, 'run': 42, 'match': 'exact'}


class PrerequisiteFixture(Fixture):
    def setUp(self):
        super().setUp()
        self.answers = {'cluster': 'qs-eval', 'repository': 'example/service', 'profile': 'delivery',
                        'githubAuth': 'gh-cli', 'flowConsole': True, 'provider': 'auto',
                        'modelUpstream': str(self.upstream), 'projectManifest': str(self.manifest)}

    def run_checks(self, which=None, run=None, version=(3, 12, 1), inotify=None, free=True, answers=None,
                   revision=HEAD, modified=(), probe=published, workdir=None):
        tools = {'git': '/usr/bin/git', 'podman': '/usr/bin/podman', 'gh': '/usr/bin/gh'}
        which = which or tools.get
        run = run or (lambda args, **kwargs: completed())
        observe = lambda paths: {'cpus': 16, 'disk': {}, 'memTotalMiB': 65536, 'memAvailableMiB': 60000}
        # The checkout's own images: stubbed revision, Git status and publication lookup (no network).
        with patch.object(quickstart, 'installer_revision', return_value=revision), \
                patch.object(quickstart, 'checkout_modified', return_value=None if modified is None else list(modified)), \
                patch.object(quickstart, 'probe_publication', side_effect=probe):
            checks = quickstart.prerequisites(answers or self.answers, run=run, which=which, version=version,
                                              system='Linux', machine='x86_64',
                                              inotify=inotify or (lambda: {'max_user_watches': 524288}),
                                              observe=observe, free=lambda port: free, workdir=workdir)
        return {c['id']: c for c in checks}


class PrerequisiteTests(PrerequisiteFixture):
    def test_a_null_repository_is_reported_missing_even_when_gh_fails(self):
        checks = self.run_checks(answers=dict(self.answers, repository=None),
                                 run=lambda args, **kw: completed(1 if args[0] == 'gh' else 0))
        self.assertEqual(checks['repository']['reason'], 'repository-missing')
        self.assertIn('administers the repository', checks['github-auth']['remedy'])

    def test_a_ready_host_passes_every_check(self):
        checks = self.run_checks(answers=dict(self.answers, images=str(self.images)))
        self.assertTrue(all(c['status'] == 'ok' for c in checks.values()), checks)
        self.assertEqual(checks['cluster-name']['reason'], 'cluster-new')

    def test_each_missing_prerequisite_has_a_named_reason_and_remedy(self):
        cases = [
            ('git', 'git-missing', dict(which=lambda name: None if name == 'git' else '/usr/bin/' + name)),
            ('python', 'python-too-old', dict(version=(3, 9, 18))),
            ('container-runtime', 'container-runtime-missing', dict(which=lambda name: None if name in ('docker', 'podman') else '/usr/bin/' + name)),
            ('container-runtime', 'container-runtime-unavailable', dict(run=lambda args, **kw: completed(1 if args[1] == 'info' else 0))),
            ('github-auth', 'gh-missing', dict(which=lambda name: None if name in ('gh', 'docker') else '/usr/bin/' + name)),
            ('github-auth', 'gh-not-authenticated', dict(run=lambda args, **kw: completed(1 if args[0] == 'gh' else 0))),
            ('host-limits', 'inotify-limits-low', dict(inotify=lambda: (_ for _ in ()).throw(ValueError('Host inotify limits are below the committed minimum. Run ...')))),
        ]
        for id, reason, options in cases:
            with self.subTest(reason=reason):
                result = self.run_checks(**options)[id]
                self.assertEqual((result['status'], result['reason']), ('fail', reason))
                self.assertTrue(result['remedy'])

    def test_gh_output_is_never_captured_or_printed(self):
        calls = []

        def run(args, **kwargs):
            calls.append((args, kwargs))
            return completed()
        self.run_checks(run=run)
        gh = [kwargs for args, kwargs in calls if args[0] == 'gh']
        self.assertEqual(gh[0]['stdout'], subprocess.DEVNULL)
        self.assertEqual(gh[0]['stderr'], subprocess.DEVNULL)

    def test_a_busy_console_port_only_warns_and_inputs_are_checked(self):
        answers = dict(self.answers, images=str(self.images), modelUpstream=str(self.root / 'absent.json'))
        checks = self.run_checks(free=False, answers=answers)
        self.assertEqual(checks['console-port']['status'], 'warn')
        self.assertEqual(checks['model-upstream']['reason'], 'model-upstream-missing')
        self.assertEqual(checks['image-lock']['reason'], 'image-lock-valid')
        (self.inputs / 'console-images.json').unlink()
        self.assertEqual(self.run_checks(answers=answers)['image-lock']['reason'], 'image-lock-invalid')

    def test_other_platform_state_refuses_the_cluster_name(self):
        state = install.state_dir('qs-eval')
        state.mkdir(parents=True)
        (state / 'openshift-ownership.json').write_text('{}')
        self.assertEqual(self.run_checks()['cluster-name']['reason'], 'cluster-name-other-platform')

    def test_a_down_kind_bridge_fails_before_anything_runs(self):
        # #1125: the kind bridge interface is absent (no container attached).
        network = json.dumps([{'name': 'kind', 'subnets': [{'subnet': '10.89.0.0/24', 'gateway': '10.89.0.1'}]}])
        run = lambda args, **kwargs: completed(stdout=network if 'network' in args else '')
        import install_model_bridge
        with patch.object(install_model_bridge, 'address_present', return_value=False):
            result = self.run_checks(run=run)['model-bridge']
            self.assertEqual((result['status'], result['reason']), ('fail', 'model-bridge-network-down'))
            self.assertIn('podman run -d --name ai-sdlc-bridge-keeper --network kind', result['remedy'])
            self.assertIn('restart the local model service', result['remedy'])
            # The local-bridge preset's default address is checked before it is generated.
            preset = {k: v for k, v in self.answers.items() if k != 'modelUpstream'}
            self.assertIn('model-bridge', self.run_checks(run=run, answers=dict(preset, modelPreset='local-bridge')))
            # Skipping the probe skips the host-side check too.
            self.assertNotIn('model-bridge', self.run_checks(run=run, answers=dict(self.answers, skipModelProbe=True)))
        with patch.object(install_model_bridge, 'address_present', return_value=True):
            self.assertNotIn('model-bridge', self.run_checks(run=run))

    def test_seam_requests_fail_until_their_generator_exists(self):
        answers = dict(self.answers, release='v0.1.0')
        with patch.object(quickstart, 'seam', return_value=None):
            self.assertEqual(self.run_checks(answers=answers)['image-lock']['reason'], 'image-resolver-unavailable')


class CheckoutImageTests(PrerequisiteFixture):
    """#1123 item 1: without --images or --release, the installer checkout's own commit."""

    def stub_resolver(self, requested=HEAD, calls=None):
        def resolver(revision, include_console, output_dir, include_delivery=False):
            if calls is not None:
                calls.append((revision, include_console, include_delivery, output_dir))
            output_dir.mkdir(parents=True)
            for name in ('images.lock.json', 'console-images.json'):
                (output_dir / name).write_text((self.inputs / name).read_text())
            (output_dir / 'resolution.json').write_text(json.dumps({'requestedRevision': requested,
                                                                    'imageRevision': requested}))
            return output_dir / 'images.lock.json'
        return resolver

    def test_the_default_checks_the_checkouts_signed_publication(self):
        probes = []

        def probe(revision, directory, include_console):
            probes.append((revision, directory, include_console))
            return published(revision, directory, include_console)
        workdir = self.root / 'work'
        result = self.run_checks(probe=probe, workdir=workdir)['image-lock']
        self.assertEqual((result['status'], result['reason']), ('ok', 'image-lock-checkout'))
        self.assertEqual(result['detail']['revision'], HEAD)
        self.assertEqual(probes, [(HEAD, workdir / ('images-' + HEAD[:12]), True)])
        self.assertTrue(quickstart.checkout_images(self.answers))
        # The committed lock still serves a profile without the console.
        shadow = dict(self.answers, profile='shadow', flowConsole=False)
        for key in ('modelUpstream', 'projectManifest'):
            del shadow[key]
        self.assertFalse(quickstart.checkout_images(shadow))
        self.assertNotIn('image-lock', self.run_checks(answers=shadow, probe=AssertionError))
        self.assertTrue(quickstart.checkout_images(dict(shadow, flowConsole=True)))
        self.assertFalse(quickstart.checkout_images(dict(self.answers, release='v0.1.0')))

    def test_a_checkout_without_a_signed_run_fails_with_a_reason_and_remedy(self):
        import install_images_auto as auto

        def refuse(error):
            def probe(*args):
                raise error
            return probe
        cases = [
            ('image-checkout-revision-unknown', dict(revision=None)),
            ('image-checkout-modified', dict(modified=['tools/install.py'])),
            ('image-checkout-modified', dict(modified=None)),
            ('image-checkout-not-on-main', dict(probe=refuse(auto.RevisionNotOnMain(HEAD + ' could not be confirmed on main')))),
            ('image-checkout-no-signed-run', dict(probe=refuse(auto.NoSignedRun('no successful containers run')))),
            ('image-checkout-run-pending', dict(probe=refuse(auto.RunPending('containers run 7 is in_progress')))),
            ('image-checkout-github-auth-required', dict(probe=refuse(auto.GitHubAuthenticationRequired('rate limit')))),
            ('image-lock-cached-invalid', dict(probe=refuse(auto.CachedLockInvalid('not a verified image set')))),
            ('image-checkout-unresolved', dict(probe=refuse(ValueError('GitHub publication read failed')))),
            ('image-revision-changed', dict(answers=dict(self.answers, resolvedRevision='b' * 40))),
        ]
        for reason, options in cases:
            with self.subTest(reason=reason):
                result = self.run_checks(**options)['image-lock']
                self.assertEqual((result['status'], result['reason']), ('fail', reason))
                self.assertTrue(result['remedy'])
                if reason not in ('image-lock-cached-invalid', 'image-revision-changed'):
                    self.assertIn('--release TAG', result['remedy'])
                    self.assertIn('--images', result['remedy'])
        self.assertIn('tools/install.py', self.run_checks(modified=['tools/install.py'])['image-lock']['detail'])
        # A working directory inside the container inputs would make its own output a modification.
        inside = self.run_checks(workdir=ROOT / 'tools' / 'qs-work', probe=AssertionError)['image-lock']
        self.assertEqual((inside['status'], inside['reason']), ('fail', 'workdir-inside-container-inputs'))
        self.assertIn('outside runtime/k8s', inside['remedy'])
        self.assertIsNone(quickstart.inside_container_inputs(ROOT / 'docs' / 'qs-work'))
        self.assertEqual(quickstart.inside_container_inputs(ROOT / 'runtime' / 'k8s' / 'x'), 'runtime/k8s')
        self.assertIsNone(quickstart.inside_container_inputs(ROOT / 'tools-other'))
        with patch.object(quickstart, 'seam', return_value=None):
            self.assertEqual(self.run_checks()['image-lock']['reason'], 'image-resolver-unavailable')

    def test_uncommitted_container_inputs_are_found_with_git_status(self):
        calls = []

        def runner(args, **kwargs):
            calls.append(args)
            return completed(0, ' M tools/install.py\0?? runtime/k8s/new.yaml\0')
        self.assertEqual(quickstart.checkout_modified(Path('/checkout'), runner),
                         ['tools/install.py', 'runtime/k8s/new.yaml'])
        self.assertEqual(calls[0][:8], ['git', '--no-optional-locks', '-C', '/checkout', 'status', '--porcelain', '-z',
                                        '--untracked-files=all'])
        self.assertEqual(calls[0][9:], ['runtime/k8s', 'tools', 'install.sh', '.github/workflows/containers.yml'])
        self.assertEqual(quickstart.checkout_modified(Path('/checkout'), lambda *a, **k: completed(0, '')), [])
        self.assertIsNone(quickstart.checkout_modified(Path('/checkout'), lambda *a, **k: completed(128, '')))

    def test_the_probe_reads_a_verified_set_offline_or_finds_the_publication(self):
        import install_images_auto as auto
        directory = self.root / 'images'
        with patch.object(auto, 'github_client', return_value='api'), \
                patch.object(auto, 'find_publication', return_value=(42, 'c' * 40, 'same-container-inputs')) as find:
            detail = quickstart.probe_publication(HEAD, directory, True)
        self.assertEqual(detail, {'revision': HEAD, 'imageRevision': 'c' * 40, 'run': 42, 'match': 'same-container-inputs'})
        self.assertEqual(find.call_args.args[:2], ('api', HEAD))
        self.assertTrue(callable(find.call_args.args[2]))   # the checkout's own container inputs, read locally
        directory.mkdir()
        (directory / 'resolution.json').write_text(json.dumps({'imageRevision': HEAD, 'run': 7, 'match': 'exact'}))
        with patch.object(auto, 'validate_set') as validate_set, \
                patch.object(auto, 'find_publication', side_effect=AssertionError('network')):
            detail = quickstart.probe_publication(HEAD, directory, True)
        validate_set.assert_called_once_with(directory, HEAD, True, False)
        self.assertEqual((detail['run'], detail['verified']), (7, str(directory)))

    def test_materialize_resolves_the_checkout_commit_once_and_records_it(self):
        calls = []
        workdir = self.root / 'work'
        answers = dict(self.answers)
        with patch.object(quickstart, 'seam', return_value=self.stub_resolver(calls=calls)), \
                patch.object(quickstart, 'installer_revision', return_value=HEAD):
            files = quickstart.materialize(answers, workdir)
        output = workdir / ('images-' + HEAD[:12])
        self.assertEqual(calls, [(None, True, False, output)])
        self.assertEqual(files['images'], output / 'images.lock.json')
        self.assertEqual(answers['resolvedRevision'], HEAD)
        quickstart.validate(dict(answers, apiVersion=quickstart.API_VERSION, kind=quickstart.KIND))
        # The #1120 guard still applies: a set for another commit is refused.
        with patch.object(quickstart, 'seam', return_value=self.stub_resolver(requested='b' * 40)), \
                patch.object(quickstart, 'installer_revision', return_value=HEAD), \
                self.assertRaisesRegex(ValueError, 'differ from the installer'):
            quickstart.materialize(dict(self.answers), self.root / 'other')

    def test_resolved_revision_is_a_full_sha_and_only_for_the_checkout_images(self):
        base = {'apiVersion': quickstart.API_VERSION, 'kind': quickstart.KIND, 'cluster': 'qs-eval',
                'repository': 'example/service', 'profile': 'maintenance', 'flowConsole': True}
        quickstart.validate(dict(base, resolvedRevision=HEAD))
        for answers in (dict(base, resolvedRevision='abc'), dict(base, resolvedRevision=HEAD, release='v0.1.0'),
                        dict(base, resolvedRevision=HEAD, images='i.json')):
            with self.subTest(answers=answers), self.assertRaises(ValueError):
                quickstart.validate(answers)

    def test_plan_only_without_an_image_flag_installs_the_checkout_images(self):
        def installer(argv):
            config, _ = install_config.load(argv[argv.index('--config') + 1])
            print(json.dumps({'cluster': config['cluster'], 'images': {'image': {'tag': HEAD}},
                              'configurationDigest': 'sha256:' + '0' * 64}))
            return 0
        argv = ['--yes', '--plan-only', '--cluster', 'qs-eval', '--repository', 'example/service', '--profile',
                'delivery', '--model-upstream', str(self.upstream), '--project-manifest', str(self.manifest)]
        output = io.StringIO()
        with patch.object(quickstart, 'prerequisites', return_value=ok_checks()), \
                patch.object(install, 'main', side_effect=installer), \
                patch.object(quickstart, 'seam', return_value=self.stub_resolver()), \
                patch.object(quickstart, 'installer_revision', return_value=HEAD), contextlib.redirect_stderr(output):
            status = quickstart.main(argv, interactive=False)
        self.assertEqual(status, 0, output.getvalue())
        workdir = quickstart.default_workdir('qs-eval')
        self.assertEqual(json.loads((workdir / 'quickstart.json').read_text())['resolvedRevision'], HEAD)
        self.assertEqual(json.loads((workdir / 'install.json').read_text())['images'],
                         str(workdir / ('images-' + HEAD[:12]) / 'images.lock.json'))
        # A resolver refusal at install time is a failed check, not a traceback.
        import install_images_auto as auto

        def refuse(*args, **kwargs):
            raise auto.NoSignedRun('no successful containers run on main published ' + HEAD)
        output = io.StringIO()
        with patch.object(quickstart, 'prerequisites', return_value=ok_checks()), \
                patch.object(install, 'main', side_effect=AssertionError('planned')), \
                patch.object(quickstart, 'seam', return_value=refuse), \
                patch.object(quickstart, 'installer_revision', return_value=HEAD), contextlib.redirect_stderr(output):
            status = quickstart.main(argv + ['--workdir', str(self.root / 'refused')], interactive=False)
        self.assertEqual(status, 1)
        self.assertIn('[fail] image-lock:', output.getvalue())
        self.assertIn('(image-checkout-no-signed-run)', output.getvalue())
        # An ordinary resolver error (no named refusal) is a failed check too.
        def unreachable(*args, **kwargs):
            raise ValueError('GitHub publication read failed')
        output = io.StringIO()
        with patch.object(quickstart, 'prerequisites', return_value=ok_checks()), \
                patch.object(install, 'main', side_effect=AssertionError('planned')), \
                patch.object(quickstart, 'seam', return_value=unreachable), \
                patch.object(quickstart, 'installer_revision', return_value=HEAD), contextlib.redirect_stderr(output):
            status = quickstart.main(argv + ['--workdir', str(self.root / 'unreachable')], interactive=False)
        self.assertEqual(status, 1)
        self.assertIn('GitHub publication read failed (image-checkout-unresolved)', output.getvalue())


class QuickstartFlowTests(Fixture):
    def setUp(self):
        super().setUp()
        self.calls = []
        self.ruleset_error = True
        self.receipt_sha = None
        self.label_present = False

    def installer(self, argv):
        self.calls.append(argv)
        if argv[0] == 'plan':
            config, _ = install_config.load(argv[argv.index('--config') + 1])
            print(json.dumps({'cluster': config['cluster'], 'platform': 'kind', 'mode': config['profile'],
                              'repository': config['repository'], 'environment': config['environment'],
                              'mergeEnabled': True, 'publicationEnabled': True, 'independentReviewEnabled': True,
                              'flowConsoleEnabled': '--flow-console' in argv, 'githubAuth': 'gh-cli',
                              **({'admissionFeedbackEnabled': True} if '--admission-feedback' in argv else {}),
                              'images': {'image': {'tag': 'f' * 40}}, 'configurationDigest': 'sha256:' + '0' * 64}))
            return 0
        manifest = json.loads((Path(argv[argv.index('--config') + 1]).parent / 'project-manifest.json').read_text())
        if self.ruleset_error and manifest['merge']['rulesetID'] != 4242:
            state = install.state_dir('qs-eval')
            state.mkdir(parents=True, exist_ok=True)
            copy = Path(argv[argv.index('--config') + 1]).parent / 'project-manifest.json'
            (state / 'merge-protection.json').write_text(json.dumps(
                {'repository': 'example/service', 'manifestSHA256': self.receipt_sha or receipt_digest(copy),
                 'state': 'ready', 'id': 4242}))
            raise project_install.RulesetIDRequired(4242)
        print(json.dumps({'cluster': 'qs-eval'}))
        return 0

    def healthy(self, cluster, state, cache):
        return {'healthy': True, 'checks': [{'id': i, 'status': 'ok'} for i in quickstart.READY_CHECKS]}

    def quickstart(self, argv, diagnose=None):
        output = io.StringIO()
        import install_doctor
        with patch.object(quickstart, 'prerequisites', return_value=ok_checks()), \
                patch.object(install, 'main', side_effect=self.installer), \
                patch.object(install_doctor, 'diagnose', side_effect=diagnose or self.healthy), \
                patch.object(quickstart, 'seam', return_value=None), \
                patch.object(quickstart, 'label_exists', return_value=self.label_present), \
                contextlib.redirect_stderr(output):
            status = quickstart.main(argv, interactive=False)
        return status, output.getvalue()

    def workdir(self):
        return quickstart.default_workdir('qs-eval')

    def test_first_run_records_the_merge_rule_and_continues_then_reruns_idempotently(self):
        source = self.manifest.read_text()
        status, output = self.quickstart(self.delivery_args())
        self.assertEqual(status, 0, output)
        self.assertEqual([argv[0] for argv in self.calls], ['plan', 'local', 'local'])
        workdir = self.workdir()
        copy = json.loads((workdir / 'project-manifest.json').read_text())
        self.assertEqual(copy['merge']['rulesetID'], 4242)
        self.assertEqual(self.manifest.read_text(), source)
        recorded = json.loads((workdir / 'quickstart.json').read_text())['recorded']
        self.assertEqual(recorded['mergeRulesetID'], 4242)
        self.assertIn('ruleset 4242', output)
        values, _ = install_config.load(workdir / 'install.json')
        self.assertEqual(values['profile'], 'verification')
        self.assertTrue(values['merge'] and values['publication'] and values['independent_review'])
        local = self.calls[1]
        self.assertEqual(local[local.index('--github-auth') + 1], 'gh-cli')
        self.assertIn('--flow-console', local)
        self.assertIn('./install.sh console --cluster qs-eval', output)
        self.assertIn('--add-label ai-sdlc:shadow', output)
        self.assertIn('gh label create ai-sdlc:shadow', output)

        before = {name: (workdir / name).read_text() for name in ('quickstart.json', 'install.json', 'project-manifest.json')}
        self.calls.clear()
        status, output = self.quickstart(['--config', str(workdir / 'quickstart.json'), '--yes'])
        self.assertEqual(status, 0, output)
        self.assertEqual([argv[0] for argv in self.calls], ['plan', 'local'])
        self.assertEqual({name: (workdir / name).read_text() for name in before}, before)

    def test_an_existing_trigger_label_drops_the_create_step(self):
        # #1126: sample-target already created the label.
        self.ruleset_error = False
        self.label_present = True
        status, output = self.quickstart(self.delivery_args('--bridge-config', str(self.upstream)))
        self.assertEqual(status, 0, output)
        self.assertNotIn('gh label create', output)
        self.assertIn('--add-label ai-sdlc:shadow', output)
        local = next(argv for argv in self.calls if argv[0] == 'local')
        self.assertEqual(local[local.index('--bridge-config') + 1], str(self.upstream))
        self.assertEqual(json.loads((self.workdir() / 'quickstart.json').read_text())['bridgeConfig'],
                         str(self.upstream))

    def test_delivery_enables_admission_feedback_by_default_with_an_opt_out(self):
        # A blocked issue gets a comment naming the fix (docs/operations/admission-feedback.md).
        self.ruleset_error = False
        status, output = self.quickstart(self.delivery_args())
        self.assertEqual(status, 0, output)
        for argv in self.calls:
            self.assertIn('--admission-feedback', argv, argv[0])
        self.assertTrue(json.loads((self.workdir() / 'quickstart.json').read_text())['admissionFeedback'])
        self.assertIn('admission feedback: on', output)

        self.calls.clear()
        workdir = Path(self.tmp.name) / 'opt-out'
        status, output = self.quickstart(self.delivery_args('--no-admission-feedback', '--workdir', str(workdir)))
        self.assertEqual(status, 0, output)
        for argv in self.calls:
            self.assertNotIn('--admission-feedback', argv, argv[0])
        recorded = json.loads((workdir / 'quickstart.json').read_text())
        self.assertIs(recorded['admissionFeedback'], False)
        self.assertIn('admission feedback: off', output)
        # The recorded opt-out holds on a rerun, and a contradicting flag is refused.
        self.calls.clear()
        status, output = self.quickstart(['--config', str(workdir / 'quickstart.json'), '--yes'])
        self.assertEqual(status, 0, output)
        self.assertNotIn('--admission-feedback', self.calls[-1])
        on = workdir / 'on.json'
        on.write_text(json.dumps(dict(recorded, admissionFeedback=True)))
        with self.assertRaisesRegex(ValueError, '--no-admission-feedback conflicts'):
            quickstart.collect(quickstart.parser().parse_args(['--config', str(on), '--no-admission-feedback']), False)

    def test_label_exists_reads_the_labels_with_gh(self):
        calls = []

        def run(argv, **kwargs):
            calls.append(argv)
            return completed(stdout=json.dumps([{'name': 'ai-sdlc:shadow-old'}, {'name': 'ai-sdlc:shadow'}]))
        self.assertTrue(quickstart.label_exists('example/service', run=run, which=lambda name: '/usr/bin/gh'))
        self.assertEqual(calls[0][:3], ['gh', 'label', 'list'])
        self.assertFalse(quickstart.label_exists('example/service', which=lambda name: None))
        for result in (completed(stdout='[{"name": "ai-sdlc:shadow-old"}]'), completed(1), completed(stdout='nope')):
            with self.subTest(result=result):
                self.assertFalse(quickstart.label_exists('example/service', run=lambda argv, **kw: result,
                                                         which=lambda name: '/usr/bin/gh'))

    def test_an_unconfirmed_ruleset_id_stops_with_a_precise_explanation(self):
        def installer(argv):
            self.calls.append(argv)
            if argv[0] == 'plan':
                return self.installer(argv)
            raise project_install.RulesetIDRequired(4242)
        output = io.StringIO()
        with patch.object(quickstart, 'prerequisites', return_value=ok_checks()), \
                patch.object(install, 'main', side_effect=installer), contextlib.redirect_stderr(output), \
                self.assertRaisesRegex(ValueError, 'receipt'):
            quickstart.main(self.delivery_args(), interactive=False)
        self.assertEqual(json.loads((self.workdir() / 'project-manifest.json').read_text())['merge']['rulesetID'], 1)

    def test_maintenance_plan_only_needs_no_repository(self):
        # #1369: a first-time maintenance run passes without --repository;
        # install.json carries the explicit placeholder the schema requires.
        status, output = self.quickstart(['--yes', '--plan-only', '--cluster', 'qs-eval',
                                          '--profile', 'maintenance', '--provider', 'podman'])
        self.assertEqual(status, 0, output)
        self.assertEqual([argv[0] for argv in self.calls], ['plan'])
        self.assertNotIn('--github-auth', self.calls[0])
        values, _ = install_config.load(self.workdir() / 'install.json')
        self.assertEqual((values['profile'], values['repository']), ('maintenance', quickstart.NO_REPOSITORY))
        recorded = json.loads((self.workdir() / 'quickstart.json').read_text())
        self.assertEqual(recorded['repository'], quickstart.NO_REPOSITORY)

    def test_an_interactive_maintenance_run_needs_no_repository(self):
        replies = iter(['qs-eval', 'maintenance'])
        output = io.StringIO()
        with patch.object(quickstart, 'prerequisites', return_value=ok_checks()), \
                patch.object(install, 'main', side_effect=self.installer), \
                patch.object(quickstart, 'seam', return_value=None), \
                contextlib.redirect_stderr(output):
            status = quickstart.main(['--plan-only'], prompt=lambda question: next(replies), interactive=True)
        self.assertEqual(status, 0, output.getvalue())
        values, _ = install_config.load(self.workdir() / 'install.json')
        self.assertEqual(values['repository'], quickstart.NO_REPOSITORY)

    def test_plan_only_writes_reviewed_files_and_installs_nothing(self):
        status, output = self.quickstart(self.delivery_args('--plan-only'))
        self.assertEqual(status, 0)
        self.assertEqual([argv[0] for argv in self.calls], ['plan'])
        self.assertNotIn('--model-credential-file', self.calls[0])
        self.assertIn('Will run: ./install.sh local --config', output)
        self.assertIn('merge rule: created on the first run', output)
        self.assertTrue((self.workdir() / 'install.json').is_file())

    def test_without_yes_a_non_interactive_run_refuses_before_writing_or_planning(self):
        args = [a for a in self.delivery_args() if a != '--yes']
        output = io.StringIO()
        with patch.object(quickstart, 'prerequisites', return_value=ok_checks()), \
                patch.object(install, 'main', side_effect=self.installer), contextlib.redirect_stderr(output), \
                self.assertRaisesRegex(ValueError, '--yes'):
            quickstart.main(args, interactive=False)
        self.assertEqual(self.calls, [])
        self.assertFalse(self.workdir().exists())

    def test_inputs_are_never_outputs_and_foreign_workdirs_are_refused(self):
        # The source manifest named like the output, in the chosen workdir.
        workdir = self.root / 'project'
        workdir.mkdir()
        source = workdir / 'project-manifest.json'
        source.write_text(self.manifest.read_text())
        original = source.read_text()
        args = [a if a != str(self.manifest) else str(source) for a in self.delivery_args('--plan-only', '--workdir', str(workdir))]
        with self.assertRaisesRegex(ValueError, 'never writes over its inputs'):
            self.quickstart(args)
        self.assertEqual(source.read_text(), original)
        self.assertEqual(sorted(p.name for p in workdir.iterdir()), ['project-manifest.json'])
        # A directory with someone else's install.json.
        other = self.root / 'other'
        other.mkdir()
        (other / 'install.json').write_text('{"mine": true}')
        with self.assertRaisesRegex(ValueError, 'did not write'):
            self.quickstart(self.delivery_args('--plan-only', '--workdir', str(other)))
        self.assertEqual((other / 'install.json').read_text(), '{"mine": true}')
        self.assertEqual(self.calls, [])
        # A hand-written quickstart.json beside other files cannot be reused in place.
        config = other / 'quickstart.json'
        config.write_text(json.dumps({'apiVersion': quickstart.API_VERSION, 'kind': quickstart.KIND,
                                      'cluster': 'qs-eval', 'repository': 'os-santiago/ai-sdlc', 'profile': 'maintenance'}))
        with self.assertRaisesRegex(ValueError, 'did not write'):
            self.quickstart(['--config', str(config), '--plan-only'])
        # An earlier quickstart directory (marker) is reused.
        self.assertEqual(self.quickstart(self.delivery_args('--plan-only'))[0], 0)
        self.assertTrue((self.workdir() / quickstart.MARKER).is_file())
        self.assertEqual(self.quickstart(self.delivery_args('--plan-only'))[0], 0)

    def test_a_changed_source_ruleset_conflicting_with_the_recorded_one_is_reported(self):
        self.assertEqual(self.quickstart(self.delivery_args())[0], 0)
        manifest = json.loads(self.manifest.read_text())
        manifest['merge']['rulesetID'] = 5151
        self.manifest.write_text(json.dumps(manifest))
        with self.assertRaisesRegex(ValueError, 'sets merge.rulesetID 5151 but quickstart.json recorded 4242'):
            self.quickstart(['--config', str(self.workdir() / 'quickstart.json'), '--yes'])
        manifest['merge']['rulesetID'] = 4242
        self.manifest.write_text(json.dumps(manifest))
        self.assertEqual(self.quickstart(['--config', str(self.workdir() / 'quickstart.json'), '--yes'])[0], 0)

    def test_a_receipt_for_another_ruleset_body_or_through_a_link_is_not_trusted(self):
        self.receipt_sha = '0' * 64
        with self.assertRaisesRegex(ValueError, 'does not confirm'):
            self.quickstart(self.delivery_args())
        state = install.state_dir('qs-eval')
        real = self.root / 'elsewhere.json'
        real.write_text(json.dumps({'repository': 'example/service', 'state': 'ready', 'id': 4242,
                                    'manifestSHA256': receipt_digest(self.workdir() / 'project-manifest.json')}))
        (state / 'merge-protection.json').unlink()
        (state / 'merge-protection.json').symlink_to(real)
        with self.assertRaisesRegex(ValueError, 'does not confirm'):
            quickstart.merge_receipt(state, 'example/service', 4242,
                                     json.loads((self.workdir() / 'project-manifest.json').read_text()))

    def test_failed_prerequisites_change_nothing(self):
        failed = [quickstart.check('git', 'fail', 'git-missing', 'git is not on PATH', 'install Git')]
        output = io.StringIO()
        with patch.object(quickstart, 'prerequisites', return_value=failed), \
                patch.object(install, 'main') as main, contextlib.redirect_stderr(output):
            self.assertEqual(quickstart.main(self.delivery_args(), interactive=False), 1)
        main.assert_not_called()
        self.assertFalse(self.workdir().exists())
        self.assertIn('remedy: install Git', output.getvalue())

    def test_an_unhealthy_doctor_report_is_shown_with_remedies(self):
        def unhealthy(cluster, state, cache):
            checks = [{'id': i, 'status': 'ok', 'reason': 'x', 'detail': '', 'remedy': None} for i in quickstart.READY_CHECKS]
            checks.append({'id': 'cluster-egress', 'status': 'fail', 'reason': 'cluster-egress-blocked',
                           'detail': 'no egress', 'remedy': 'allow the node network'})
            return {'healthy': False, 'checks': checks}
        self.ruleset_error = False
        manifest = json.loads(self.manifest.read_text())
        manifest['merge']['rulesetID'] = 4242
        self.manifest.write_text(json.dumps(manifest))
        status, output = self.quickstart(self.delivery_args(), diagnose=unhealthy)
        self.assertEqual(status, 1)
        self.assertIn('remedy: allow the node network', output)

    def test_wait_ready_polls_until_the_readiness_checks_pass(self):
        reports = iter([{'healthy': False, 'checks': [{'id': 'runtime-workloads', 'status': 'fail'}]},
                        {'healthy': True, 'checks': [{'id': i, 'status': 'ok'} for i in quickstart.READY_CHECKS]}])
        sleeps = []
        report = quickstart.wait_ready('qs-eval', 60, diagnose=lambda *a: next(reports), sleep=sleeps.append,
                                       clock=lambda: 0)
        self.assertTrue(report['healthy'])
        self.assertEqual(sleeps, [10])

    def test_a_release_uses_the_image_lock_resolver_once(self):
        calls = []

        def resolver(release, include_console, output_dir):
            calls.append((release, include_console, output_dir))
            output_dir.mkdir(parents=True)
            for name in ('images.lock.json', 'console-images.json'):
                (output_dir / name).write_text((self.inputs / name).read_text())
            return output_dir / 'images.lock.json'
        answers = {'cluster': 'qs-eval', 'repository': 'example/service', 'profile': 'delivery', 'release': 'v0.1.0',
                   'flowConsole': True}
        workdir = self.root / 'work'
        tag = json.loads(self.images.read_text())['image']['tag']
        with patch.object(quickstart, 'seam', return_value=resolver), \
                patch.object(quickstart, 'installer_revision', return_value=tag):
            first = quickstart.materialize(answers, workdir)
            second = quickstart.materialize(answers, workdir)
        self.assertEqual(first['images'], second['images'])
        self.assertEqual(calls, [('v0.1.0', True, workdir / 'images-v0.1.0')])

    def test_release_images_for_another_revision_than_the_installer_are_refused_unless_allowed(self):
        # #1120 item 2.
        head, requested, image = 'a' * 40, 'b' * 40, 'c' * 40
        lock_dir = self.root / 'lock'
        lock_dir.mkdir()
        lock = lock_dir / 'images.lock.json'
        lock.write_text(self.images.read_text())
        (lock_dir / 'resolution.json').write_text(json.dumps({'requestedRevision': requested, 'imageRevision': image}))
        answers = {'release': 'latest'}
        with patch.object(quickstart, 'installer_revision', return_value=head), \
                self.assertRaises(ValueError) as refused:
            quickstart.release_revision_check(lock, answers)
        message = str(refused.exception)
        for text in ('release latest', requested[:12], image[:12], head[:12], 'git checkout ' + requested,
                     '--allow-release-mismatch', 'omit --release'):
            self.assertIn(text, message)
        # The resolved tag is named, never the `latest` selector.
        (lock_dir / 'resolution.json').write_text(json.dumps({'requestedRevision': requested, 'imageRevision': image,
                                                              'requestedTag': 'v0.1.0-alpha.2'}))
        with patch.object(quickstart, 'installer_revision', return_value=head), \
                self.assertRaisesRegex(ValueError, r'git checkout v0\.1\.0-alpha\.2\)'):
            quickstart.release_revision_check(lock, answers)
        # Unknown installer revision (not a Git checkout): refused the same way.
        with patch.object(quickstart, 'installer_revision', return_value=None), \
                self.assertRaisesRegex(ValueError, 'unknown revision'):
            quickstart.release_revision_check(lock, answers)
        # The override warns and continues.
        stderr = io.StringIO()
        with patch.object(quickstart, 'installer_revision', return_value=head), contextlib.redirect_stderr(stderr):
            quickstart.release_revision_check(lock, dict(answers, allowReleaseMismatch=True))
        self.assertIn('WARNING: release latest', stderr.getvalue())
        # The requested commit is compared, not the (possibly earlier) image commit.
        with patch.object(quickstart, 'installer_revision', return_value=requested):
            quickstart.release_revision_check(lock, answers)
        # The flag is persisted only with a release, and reaches the answers.
        self.assertIn('allowReleaseMismatch', quickstart.OPTIONAL)
        base = {'apiVersion': quickstart.API_VERSION, 'kind': quickstart.KIND, 'cluster': 'qs-eval',
                'repository': 'example/service', 'profile': 'maintenance', 'allowReleaseMismatch': True}
        with self.assertRaisesRegex(ValueError, 'only to a release'):
            quickstart.validate(dict(base))
        quickstart.validate(dict(base, release='latest'))
        args = quickstart.parser().parse_args(['--release', 'latest', '--allow-release-mismatch'])
        self.assertIs(args.allow_release_mismatch, True)

    def test_matrix_preflight_before_quickstart_outputs(self):
        import install_init_manifest as init
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / 'pyproject.toml').write_text('[project]\n')
            workflows = root / '.github/workflows'
            workflows.mkdir(parents=True)
            jobs = ('strategy:\n      matrix:\n        include:\n          - v: 17',
                    '"name": Unit\n    strategy:\n      matrix: {v: [17]}',
                    'strategy: {fail-fast: "${{ contains(github.event.pull_request.title, \'\\"\') }}", '
                    'matrix: {v: [17, 21]}}',
                    'strategy: {"matr\\u0069x": {v: [17, 21]}}',
                    'strategy: {? matrix: {v: [17, 21]}}',
                    'strategy:\n      {"matrix": {v: [17, 21]}}',
                    'strategy:\n      matrix:\n        {v: [17, 21]}',
                    '? "name"\n    : Unit',
                    'strategy:\n      ? "matrix"\n      : {v: [17, 21]}')
            argv = ['--yes', '--plan-only', '--cluster', 'qs-eval', '--repository', 'example/service',
                    '--profile', 'delivery', '--generate-manifest']
            inputs = (['--release', 'latest', '--model-upstream', str(self.upstream)],
                      ['--images', str(self.images), '--model-preset', 'anthropic'],
                      ['--images', str(self.images), '--model-upstream', str(self.upstream)])

            def unexpected(*args, **kwargs):
                self.fail('generator invoked before matrix selection')

            original = quickstart.seam
            with patch.object(quickstart, 'prerequisites', return_value=ok_checks()), \
                    patch.object(init, 'checkout', return_value=contextlib.nullcontext(root)), \
                    patch.object(quickstart, 'seam', side_effect=lambda name: original(name) if name == 'manifest'
                                 else unexpected), contextlib.redirect_stderr(io.StringIO()):
                bodies = ['\n    ' + job for job in jobs]
                flow = '{name: Unit, runs-on: ubuntu-latest}'
                for job in bodies + [' ' + flow, '\n    ' + flow]:
                    (workflows / 'test.yml').write_text('on: [pull_request]\njobs:\n  build:' + job + '\n')
                    for options in inputs:
                        with self.subTest(options=options, job=job):
                            with self.assertRaisesRegex(ValueError, 'init-manifest --check <context>'):
                                quickstart.main(argv + options, interactive=False)
                            self.assertFalse(self.workdir().exists())

    def test_the_review_stop_is_not_a_failure_and_prints_the_rerun_command(self):
        # #1120 item 1.
        def proposal(repository, output, force=False, keep_existing_form=False):
            def write():
                output.write_text('{}')
                output.with_name(output.name + '.review.md').write_text('# REVIEW BEFORE USE')
                return output
            return write
        argv = ['--yes', '--plan-only', '--cluster', 'qs-eval', '--repository', 'example/service', '--profile',
                'delivery', '--images', str(self.images), '--model-upstream', str(self.upstream), '--generate-manifest']
        output = io.StringIO()
        with patch.object(quickstart, 'prerequisites', return_value=ok_checks()), \
                patch.object(install, 'main', side_effect=self.installer), \
                patch.object(quickstart, 'seam', return_value=proposal), contextlib.redirect_stderr(output):
            status = quickstart.main(argv, interactive=False)
        text = output.getvalue()
        self.assertEqual(status, quickstart.REVIEW_EXIT)
        self.assertEqual(quickstart.REVIEW_EXIT, 3)
        self.assertIn('Stopped for review: REVIEW BEFORE USE', text)
        self.assertNotIn('failed', text.lower())
        config = self.workdir() / 'quickstart.json'
        self.assertIn('rerun: ./install.sh quickstart --config ' + str(config) + ' --yes --plan-only', text)
        self.assertTrue(json.loads(config.read_text())['generateManifest'])
        self.assertEqual(self.calls, [])
        # The printed rerun reuses the reviewed proposal and reaches the plan.
        with patch.object(quickstart, 'prerequisites', return_value=ok_checks()), \
                patch.object(install, 'main', side_effect=self.installer), \
                patch.object(quickstart, 'seam', side_effect=AssertionError('regenerated')), \
                patch.object(quickstart, 'manifest_copy', return_value={'merge': {}}), \
                patch.object(quickstart, 'installation', side_effect=ValueError('reached install.json')), \
                contextlib.redirect_stderr(io.StringIO()), self.assertRaisesRegex(ValueError, 'reached install.json'):
            quickstart.main(['--config', str(config), '--yes', '--plan-only'], interactive=False)


    def test_the_model_preset_notes_are_printed(self):
        # #1189 audit: a rerun that copies a new service token says to restart
        # the service and refresh the cluster credential; quickstart shows it.
        note = 'Copied the token of /path/token into /work/model/remote-model-service.token: restart the service'

        def preset(name, output_dir, **settings):
            return {'modelUpstream': self.upstream, 'modelCredentialFile': None, 'notes': [note]}
        argv = ['--yes', '--plan-only', '--cluster', 'qs-eval', '--repository', 'example/service', '--profile',
                'delivery', '--images', str(self.images), '--model-preset', 'anthropic',
                '--project-manifest', str(self.upstream)]
        output = io.StringIO()
        with patch.object(quickstart, 'prerequisites', return_value=ok_checks()), \
                patch.object(install, 'main', side_effect=self.installer), \
                patch.object(quickstart, 'seam', return_value=preset), \
                patch.object(quickstart, 'manifest_copy', return_value={'merge': {}}), \
                patch.object(quickstart, 'installation', side_effect=ValueError('reached install.json')), \
                contextlib.redirect_stderr(output), self.assertRaisesRegex(ValueError, 'reached install.json'):
            quickstart.main(argv, interactive=False)
        self.assertIn('Model service: ' + note, output.getvalue())

class ConsoleTests(Fixture):
    def record(self, **values):
        state = install.state_dir('qs-eval')
        state.mkdir(parents=True, exist_ok=True)
        (state / 'kubeconfig').write_text('fixture')
        (state / 'installation.json').write_text(json.dumps(dict({'cluster': 'qs-eval', 'platform': 'kind'}, **values)))
        return state

    def test_console_refuses_without_an_installation_or_the_console(self):
        with self.assertRaisesRegex(ValueError, 'No installation'):
            install_console.main(['--cluster', 'qs-eval', '--print'])
        self.record()
        with self.assertRaisesRegex(ValueError, '--flow-console'):
            install_console.main(['--cluster', 'qs-eval', '--print'])

    def test_console_port_forwards_with_the_installation_kubeconfig_on_a_free_port(self):
        state = self.record(flowConsoleEnabled=True)
        calls = []
        with patch.object(install, 'tools', return_value={'kubectl': '/cache/kubectl'}), \
                patch.object(install_console, 'free_port', return_value=18080), contextlib.redirect_stderr(io.StringIO()) as err:
            self.assertEqual(install_console.main(['--cluster', 'qs-eval'], run=lambda line, **kw: calls.append(line) or completed()), 0)
        self.assertEqual(calls, [['/cache/kubectl', '--kubeconfig', str(state / 'kubeconfig'), '--context', 'kind-qs-eval',
                                  '-n', install.NAMESPACE, 'port-forward', '--address', '127.0.0.1',
                                  'svc/' + install.CONSOLE_SERVICE, '18080:8091']])
        self.assertIn('http://127.0.0.1:18080/', err.getvalue())

    def test_free_port_falls_back_when_the_preferred_port_is_busy(self):
        import socket
        with socket.socket() as busy:
            busy.bind(('127.0.0.1', 0))
            busy.listen()
            taken = busy.getsockname()[1]
            self.assertNotEqual(install_console.free_port(taken), taken)


class UninstallTests(Fixture):
    def owned(self, uid='uid-1'):
        state = install.state_dir('qs-eval')
        state.mkdir(parents=True)
        (state / 'kubeconfig').write_text('fixture')
        (state / 'ownership.json').write_text(json.dumps({'cluster': 'qs-eval', 'provider': 'podman', 'clusterUID': uid}))
        (state / 'merge-protection.json').write_text(json.dumps({'repository': 'example/service', 'id': 4242,
                                                                 'state': 'ready', 'manifestSHA256': 'x'}))
        return state

    def runner(self, clusters=('qs-eval', 'ai-sdlc-quarkus'), uid='uid-1'):
        calls = []

        def run(args, **kwargs):
            calls.append(args)
            if args[1:3] == ['get', 'clusters']:
                deleted = {a[a.index('--name') + 1] for a in calls if a[1:2] == ['delete']}
                return completed(stdout='\n'.join(c for c in clusters if c not in deleted))
            if 'namespace' in args:
                return completed(stdout=uid)
            return completed()
        return run, calls

    def uninstall(self, argv, run):
        output = io.StringIO()
        with patch.object(install_uninstall, 'cached_tools', return_value={'kind': 'kind', 'kubectl': 'kubectl'}), \
                contextlib.redirect_stderr(output):
            status = install_uninstall.main(argv, run=run)
        return status, output.getvalue()

    def test_dry_run_by_default_deletes_nothing_and_names_what_stays(self):
        state = self.owned()
        run, calls = self.runner()
        status, output = self.uninstall(['--cluster', 'qs-eval'], run)
        self.assertEqual(status, 0)
        self.assertTrue(state.is_dir())
        self.assertFalse(any('delete' in args for args in calls))
        self.assertIn('Would delete kind cluster qs-eval', output)
        self.assertIn('untouched kind clusters: ai-sdlc-quarkus', output)
        self.assertIn('GitHub merge ruleset 4242', output)

    def test_yes_deletes_only_the_verified_named_cluster_and_its_state(self):
        state = self.owned()
        run, calls = self.runner()
        status, output = self.uninstall(['--cluster', 'qs-eval', '--yes'], run)
        self.assertEqual(status, 0, output)
        deletes = [args for args in calls if 'delete' in args]
        self.assertEqual(deletes, [['kind', 'delete', 'cluster', '--name', 'qs-eval', '--kubeconfig', str(state / 'kubeconfig')]])
        self.assertFalse(state.exists())

    def test_refuses_a_cluster_it_cannot_verify_or_another_platform(self):
        self.owned()
        for run in (self.runner(uid='uid-other')[0], self.runner(uid='')[0]):
            with self.subTest(), self.assertRaises(ValueError):
                self.uninstall(['--cluster', 'qs-eval', '--yes'], run)
        self.assertTrue(install.state_dir('qs-eval').is_dir())
        other = install.state_dir('konflux-one')
        other.mkdir(parents=True)
        (other / 'konflux-ownership.json').write_text('{}')
        with self.assertRaisesRegex(ValueError, 'Konflux'):
            self.uninstall(['--cluster', 'konflux-one', '--yes'], self.runner()[0])

    def test_a_missing_kubeconfig_points_to_reexport_and_identity_is_rechecked_before_delete(self):
        state = self.owned()
        (state / 'kubeconfig').unlink()
        with self.assertRaisesRegex(ValueError, 'export it again with ./install.sh local'):
            self.uninstall(['--cluster', 'qs-eval'], self.runner()[0])
        (state / 'kubeconfig').write_text('fixture')
        uids = iter(['uid-1', 'uid-recreated'])
        calls = []

        def run(args, **kwargs):
            calls.append(args)
            if args[1:3] == ['get', 'clusters']:
                return completed(stdout='qs-eval')
            if 'namespace' in args:
                return completed(stdout=next(uids))
            return completed()
        with self.assertRaisesRegex(ValueError, 'differs from its ownership record'):
            self.uninstall(['--cluster', 'qs-eval', '--yes'], run)
        self.assertFalse(any('delete' in args for args in calls))
        self.assertTrue(state.is_dir())

    def test_state_without_ownership_never_deletes_a_cluster(self):
        state = install.state_dir('qs-eval')
        state.mkdir(parents=True)
        run, calls = self.runner()
        status, output = self.uninstall(['--cluster', 'qs-eval', '--yes'], run)
        self.assertEqual(status, 0)
        self.assertEqual(calls, [])
        self.assertFalse(state.exists())
        self.assertEqual(self.uninstall(['--cluster', 'qs-eval'], run)[1].strip(), 'Nothing to uninstall for cluster qs-eval.')


if __name__ == '__main__':
    unittest.main()
