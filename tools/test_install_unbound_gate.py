"""The unbound gate (#1757 S5): while an installation is unbound (parked on
a repository, serving none), every command that would serve a repository
again is refused before any effect, by the local served record and by the
authority ConfigMap's annotation; the commands that never serve one run.
Nothing here creates the unbound state: repository disconnect (S6) will."""
import contextlib
import json
import os
from pathlib import Path
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parent))

import install  # noqa: E402
import install_repository_rotate as rotation  # noqa: E402

HOME = 'os-santiago/quarkus-super-heroes'
PARKED = 'os-santiago/ai-sdlc-eval-go-20261222a'
UID = 'cluster-uid-1'
DIGEST = 'a' * 64


def own(state, uid=UID):
    state.mkdir(parents=True, exist_ok=True)
    state.chmod(0o700)
    (state / 'ownership.json').write_text(json.dumps({'cluster': 'rot', 'provider': 'podman', 'clusterUID': uid}))


def unbound(state, uid=UID):
    rotation.write_served(state, PARKED, DIGEST, uid, 'unbound')


def authority(state=None, uid=UID):
    annotations = {'ai-sdlc.io/cluster-uid': uid}
    if state is not None:
        annotations[rotation.BINDING_STATE_ANNOTATION] = state
    return {'metadata': {'name': 'ai-sdlc-authority', 'annotations': annotations},
            'data': {'policy.json': json.dumps({'repository': PARKED, 'environment': 'ai-sdlc-production'})}}


def marked(resource, plan_digest, target):
    """resource with a repository connect's marker (#1757 S7c)."""
    resource['metadata']['annotations'].update({rotation.CONNECT_PLAN_ANNOTATION: plan_digest,
                                                rotation.CONNECT_TARGET_ANNOTATION: target})
    return resource


# The way out every refusal names.
WAY_OUT = r'repository connect --to OWNER/NAME .*repository connect --restore'


class ServedRecordTests(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.state = Path(self.directory.name)
        own(self.state)

    def test_a_v1_record_still_reads_as_bound(self):
        rotation.write_state(self.state / rotation.SERVED, {'version': rotation.SERVED_VERSION_V1, 'repository': PARKED,
                                                           'planDigest': DIGEST, 'clusterUID': UID})
        self.assertEqual(rotation.served_record(self.state)['state'], 'bound')
        self.assertEqual(rotation.served_repository(self.state), PARKED)
        self.assertIsNone(rotation.unbound_record(self.state))
        rotation.refuse_unbound(self.state, 'local')

    def test_the_v2_record_names_its_binding_state(self):
        self.assertEqual(rotation.SERVED_VERSION, 'ai-sdlc.repository-served/v2')
        rotation.write_served(self.state, PARKED, DIGEST, UID)
        self.assertEqual(rotation.read_state(self.state / rotation.SERVED),
                         {'version': rotation.SERVED_VERSION, 'state': 'bound', 'repository': PARKED, 'planDigest': DIGEST,
                          'clusterUID': UID})
        self.assertEqual(rotation.served_repository(self.state), PARKED)
        unbound(self.state)
        self.assertIsNone(rotation.served_repository(self.state))
        self.assertEqual(rotation.unbound_record(self.state)['repository'], PARKED)
        # Unbound, no other-repository refusal applies: the unbound gate does.
        rotation.refuse_other_repository(self.state, HOME)

    def test_an_invalid_v2_record_is_refused(self):
        for record in ({'version': rotation.SERVED_VERSION, 'repository': PARKED, 'planDigest': DIGEST, 'clusterUID': UID},
                       {'version': rotation.SERVED_VERSION, 'state': 'parked', 'repository': PARKED, 'planDigest': DIGEST,
                        'clusterUID': UID},
                       {'version': rotation.SERVED_VERSION_V1, 'state': 'unbound', 'repository': PARKED,
                        'planDigest': DIGEST, 'clusterUID': UID},
                       {'version': rotation.SERVED_VERSION, 'state': 'unbound', 'repository': PARKED, 'planDigest': DIGEST,
                        'clusterUID': 7}):
            with self.subTest(record=record):
                rotation.write_state(self.state / rotation.SERVED, record)
                with self.assertRaisesRegex(rotation.Refused, 'Invalid served repository record'):
                    rotation.refuse_unbound(self.state, 'local')
        with self.assertRaisesRegex(rotation.Refused, 'Invalid binding state'):
            rotation.write_served(self.state, PARKED, DIGEST, UID, 'parked')

    def test_a_record_of_a_recreated_cluster_is_ignored(self):
        unbound(self.state, uid='cluster-uid-old')
        self.assertIsNone(rotation.unbound_record(self.state))
        rotation.refuse_unbound(self.state, 'local')


class LocalLayerTests(unittest.TestCase):
    """refuse_unbound over every command of install.py's table."""

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.state = Path(self.directory.name)
        own(self.state)
        unbound(self.state)

    def test_every_command_is_refused_or_safe_while_unbound(self):
        writers = {name for name, effect in install.COMMAND_EFFECTS.items() if effect == install.WRITES}
        self.assertTrue({'local', 'credentials', 'sandbox', 'runtime-upgrade'} <= writers - install.UNBOUND_SAFE)
        self.assertIn('uninstall', install.UNBOUND_SAFE)
        # Every safe name is a WRITES command or a named read-only or
        # teardown subcommand; nothing else is exempted.
        self.assertEqual(install.UNBOUND_SAFE - writers, {'openshift down', 'openshift bridge-sync', 'runtime-upgrade status'})
        for command, effect in install.COMMAND_EFFECTS.items():
            with self.subTest(command=command):
                if effect == install.READS or command in install.UNBOUND_SAFE:
                    rotation.refuse_unbound(self.state, command)
                elif effect == install.WRITES:
                    with self.assertRaisesRegex(rotation.Refused, 'unbound \\(parked on ' + PARKED + '.*' + WAY_OUT):
                        rotation.refuse_unbound(self.state, command)
        for command in ('openshift up', 'repository rotate'):
            with self.subTest(command=command), self.assertRaisesRegex(rotation.Refused, WAY_OUT):
                rotation.refuse_unbound(self.state, command)
        for command in ('openshift down', 'openshift bridge-sync', 'runtime-upgrade status'):
            rotation.refuse_unbound(self.state, command)

    def test_a_bound_installation_is_not_refused(self):
        rotation.write_served(self.state, PARKED, DIGEST, UID)
        for command in install.COMMAND_EFFECTS:
            rotation.refuse_unbound(self.state, command)
        (self.state / rotation.SERVED).unlink()
        rotation.refuse_unbound(self.state, 'local')

    def test_the_local_gate_refuses_a_plain_run_and_a_rotation_that_is_not_a_connect(self):
        with contextlib.ExitStack() as stack, self.assertRaisesRegex(rotation.Refused, 'unbound.*' + WAY_OUT):
            rotation.local_gate(self.state, SimpleNamespace(command='local', rotation_intent=None, repository=PARKED), stack)
        for command in ('credentials', 'sandbox'):
            with contextlib.ExitStack() as stack, self.assertRaisesRegex(rotation.Refused, 'unbound'):
                rotation.local_gate(self.state, SimpleNamespace(command=command, rotation_intent=None, repository=PARKED),
                                    stack)
        # status reads only.
        self.assertIsNone(rotation.local_gate(self.state, SimpleNamespace(command='status', rotation_intent=None)))
        # 'bare': connect: true without the connect operation (#1757 S7c).
        for connect in (None, False, 'bare', True):
            with self.subTest(connect=connect):
                plan = {'target': HOME}
                if connect == 'bare':
                    plan['connect'] = True
                elif connect is True:
                    plan.update(operation='connect', connect=True)
                elif connect is not None:
                    plan['connect'] = connect
                token = rotation.digest(plan)
                rotation.write_state(self.state / rotation.INTENT, {'version': rotation.VERSION, 'planDigest': token,
                                                                    'plan': plan, 'phase': 'identities',
                                                                    'completed': {'validate': {'manifestPath': '/nowhere'}}})
                args = SimpleNamespace(command='local', rotation_intent=token, repository=HOME, project_manifest='/x')
                with patch.object(rotation, 'lock_held', return_value=True):
                    if connect is True:
                        # Past the unbound gate, the intent's own binding check runs.
                        with self.assertRaisesRegex(rotation.Refused, 'does not match the repository rotation intent'):
                            rotation.local_gate(self.state, args)
                    else:
                        with self.assertRaisesRegex(rotation.Refused, 'only a repository connect'):
                            rotation.local_gate(self.state, args)
                (self.state / rotation.INTENT).unlink()

    def test_the_front_gate_refuses_writes_and_passes_the_safe_ones(self):
        with tempfile.TemporaryDirectory() as directory, patch.dict(os.environ, {'XDG_STATE_HOME': directory}):
            state = install.state_dir('rot')
            own(state)
            unbound(state)
            for command, argv in (('runtime-upgrade', ['pause', '--cluster', 'rot']), ('runtime-upgrade', ['--cluster', 'rot', 'pause']),
                                  # A status-named option value is not the subcommand.
                                  ('runtime-upgrade', ['--cluster', 'rot', '--provider', 'status', 'pause']), ('runtime-upgrade', ['--cluster', 'rot']),
                                  ('initial-runtime', ['--cluster', 'rot']),
                                  ('supply-chain', ['--cluster', 'rot'])):
                with self.subTest(command=command), contextlib.ExitStack() as stack, \
                        self.assertRaisesRegex(rotation.Refused, 'unbound.*' + WAY_OUT):
                    rotation.front_gate(argv, stack, command)
            for command, argv in (('uninstall', ['--cluster', 'rot']), ('runtime-upgrade', ['status', '--cluster', 'rot']),
                                  ('runtime-upgrade', ['backup-status', '--cluster', 'rot']),
                                  ('runtime-upgrade', ['--cluster', 'rot', 'status']),
                                  ('runtime-upgrade', ['--cluster=rot', '--provider', 'podman', 'diagnostic-status'])):
                with self.subTest(command=command, argv=argv), contextlib.ExitStack() as stack:
                    rotation.front_gate(argv, stack, command)

    def test_install_main_refuses_every_gated_writing_command(self):
        import test_install_repository_rotate as harness
        gate = harness.LocalGateWiringTests()
        writers = sorted(name for name, effect in install.COMMAND_EFFECTS.items()
                         if effect == install.WRITES and name not in install.UNBOUND_SAFE)
        for command in writers:
            with self.subTest(command=command), tempfile.TemporaryDirectory() as directory:
                state = Path(directory) / 'ai-sdlc' / 'rot'
                own(state)
                unbound(state)
                argv = list(harness.LocalGateWiringTests.GATED_ARGV.get(command, []))
                if command == 'runtime-upgrade':
                    argv = ['pause']
                with self.assertRaisesRegex(rotation.Refused, 'unbound'):
                    with patch.dict(os.environ, {'XDG_STATE_HOME': directory}), \
                         patch.object(install, 'tools', return_value={'kind': 'kind', 'helm': 'helm', 'kubectl': 'kubectl'}), \
                         patch.object(install, 'run', side_effect=gate.render_only), \
                         contextlib.ExitStack() as stack:
                        install.main([command, '--cluster', 'rot'] + argv if command != 'runtime-upgrade'
                                     else [command] + argv + ['--cluster', 'rot'])

    def test_runtime_upgrade_refuses_itself_when_called_directly(self):
        import runtime_upgrade_pause
        with tempfile.TemporaryDirectory() as directory, patch.dict(os.environ, {'XDG_STATE_HOME': directory}):
            state = Path(directory) / 'ai-sdlc' / 'rot'
            own(state)
            unbound(state)
            with self.assertRaisesRegex(rotation.Refused, 'unbound'):
                runtime_upgrade_pause.main(['pause', '--cluster', 'rot'])

    def test_repository_rotate_is_refused_while_unbound(self):
        adapter = SimpleNamespace(state=self.state)
        args = SimpleNamespace(abandon=False, restore=False, project_manifest='/x', to=HOME, confirm=None, plan=True,
                               resume=False, park_awaiting_merge=False, drain_timeout=600)
        with patch.object(rotation, 'rotate', side_effect=AssertionError('a rotation ran')), \
                self.assertRaisesRegex(rotation.Refused, 'repository rotate is refused.*' + WAY_OUT):
            rotation.run_from_args(adapter, args)


class ClusterLayerTests(unittest.TestCase):
    """The authority ConfigMap's binding-state annotation, which holds when
    the local state is lost."""

    def test_the_annotation_refuses_every_run_but_a_connect(self):
        rotation.refuse_unbound_cluster(None)
        rotation.refuse_unbound_cluster(authority())
        rotation.refuse_unbound_cluster(authority('bound'))
        with self.assertRaisesRegex(rotation.Refused, 'binding-state=unbound.*' + WAY_OUT):
            rotation.refuse_unbound_cluster(authority('unbound'))
        # Only a connect's rotation passes; any other rotation is refused
        # (the local record may be lost, so this layer cannot rely on it).
        for intent in (object(), {'plan': {'target': HOME}}, {'plan': {'connect': False}}, {'plan': {'connect': 'true'}},
                       {'plan': None}, SimpleNamespace(intent={'plan': {'target': HOME}})):
            with self.subTest(intent=intent), self.assertRaisesRegex(rotation.Refused, 'binding-state=unbound'):
                rotation.refuse_unbound_cluster(authority('unbound'), rotation=intent)
        # connect: true without the connect operation is not a connect's (#1757 S7c).
        with self.assertRaisesRegex(rotation.Refused, 'binding-state=unbound'):
            rotation.refuse_unbound_cluster(authority('unbound'), rotation={'plan': {'connect': True}})
        # A connect's rotation also needs its own cluster marker (#1757 S7c).
        connect = {'planDigest': 'd' * 64, 'plan': {'operation': 'connect', 'connect': True, 'target': HOME}}
        with self.assertRaisesRegex(rotation.Refused, 'needs its cluster marker'):
            rotation.refuse_unbound_cluster(authority('unbound'), rotation=connect)
        for plan_digest, target in (('e' * 64, HOME), ('d' * 64, PARKED)):
            with self.subTest(marker=(plan_digest, target)), self.assertRaisesRegex(rotation.Refused, 'marker-changed'):
                rotation.refuse_unbound_cluster(marked(authority('unbound'), plan_digest, target), rotation=connect)
        rotation.refuse_unbound_cluster(marked(authority('unbound'), 'd' * 64, HOME), rotation=connect)
        rotation.refuse_unbound_cluster(marked(authority('unbound'), 'd' * 64, HOME), rotation=SimpleNamespace(intent=connect))
        # A marker refuses every run but its connect's, also while bound.
        with self.assertRaisesRegex(rotation.Refused, 'holds the authority ConfigMap'):
            rotation.refuse_unbound_cluster(marked(authority('bound'), 'd' * 64, HOME))
        with self.assertRaisesRegex(rotation.Refused, 'Invalid ai-sdlc.io/binding-state annotation'):
            rotation.refuse_unbound_cluster(authority('Unbound'))

    def test_the_live_read_fails_closed(self):
        import subprocess
        calls = []

        def answer(stdout=None, error=None):
            def run(args, **kwargs):
                calls.append(args)
                if error is not None:
                    raise error
                return SimpleNamespace(stdout=stdout, returncode=0)
            return run
        rotation.refuse_unbound_live(answer(''), ['kubectl'])
        rotation.refuse_unbound_live(answer(json.dumps(authority('bound'))), ['kubectl'])
        self.assertEqual(calls[-1], ['kubectl', 'get', 'configmap', 'ai-sdlc-authority', '-n', install.NAMESPACE,
                                     '--ignore-not-found', '-o', 'json'])
        with self.assertRaisesRegex(rotation.Refused, 'binding-state=unbound'):
            rotation.refuse_unbound_live(answer(json.dumps(authority('unbound'))), ['kubectl'])
        connect = {'planDigest': 'd' * 64, 'plan': {'operation': 'connect', 'connect': True, 'target': HOME}}
        with self.assertRaisesRegex(rotation.Refused, 'needs its cluster marker'):
            rotation.refuse_unbound_live(answer(json.dumps(authority('unbound'))), ['kubectl'], connect)
        rotation.refuse_unbound_live(answer(json.dumps(marked(authority('unbound'), 'd' * 64, HOME))), ['kubectl'], connect)
        # RBAC or API failure, or an unreadable answer: refused, not passed.
        with self.assertRaises(subprocess.CalledProcessError):
            rotation.refuse_unbound_live(answer(error=subprocess.CalledProcessError(1, ['kubectl'], stderr='Forbidden')),
                                         ['kubectl'])
        with self.assertRaises(ValueError):
            rotation.refuse_unbound_live(answer('{not json'), ['kubectl'])

    def test_install_local_fails_closed_when_the_annotation_cannot_be_read(self):
        import subprocess
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory) / 'ai-sdlc' / 'rot'
            own(state)
            calls = []
            runner = self.cluster_runner(state, None, calls)

            def forbidden(args, **kwargs):
                words = [str(a) for a in args]
                if words[0] == 'kubectl' and 'ai-sdlc-authority' in words:
                    calls.append(words)
                    raise subprocess.CalledProcessError(1, words, stderr='Forbidden')
                return runner(args, **kwargs)
            argv = ['sandbox', '--cluster', 'rot', '--provider', 'podman', '--repository', PARKED, '--profile', 'maintenance']
            with patch.dict(os.environ, {'XDG_STATE_HOME': directory}), \
                 patch.object(install, 'tools', return_value={'kind': 'kind', 'helm': 'helm', 'kubectl': 'kubectl'}), \
                 patch.object(install.shutil, 'which', return_value='/usr/bin/podman'), \
                 patch.object(install, 'run', side_effect=forbidden):
                with self.assertRaises(subprocess.CalledProcessError):
                    install.main(argv)
            # The early read itself refused: nothing ran after it.
            self.assertIn('ai-sdlc-authority', calls[-1])
            self.assertEqual(sum('ai-sdlc-authority' in c for c in calls), 1, calls)

    @staticmethod
    def cluster_runner(state, configmap, calls):
        def run(args, **kwargs):
            words = [str(a) for a in args]
            calls.append(words)
            if 'template' in words or words[1:2] == ['info']:
                return SimpleNamespace(stdout='', returncode=0)
            if words[:3] == ['kind', 'get', 'clusters']:
                return SimpleNamespace(stdout='rot\n', returncode=0)
            if words[:2] == ['kind', 'export']:
                Path(words[words.index('--kubeconfig') + 1]).write_text('{}')
                return SimpleNamespace(stdout='', returncode=0)
            if words[0] == 'kubectl' and 'namespace' in words and 'kube-system' in words:
                return SimpleNamespace(stdout=UID, returncode=0)
            if words[0] == 'kubectl' and words[words.index('get') + 1:words.index('get') + 3] == ['configmap', 'ai-sdlc-authority']:
                return SimpleNamespace(stdout=json.dumps(configmap) if configmap else '', returncode=0)
            raise AssertionError('an effect past the unbound gate: ' + ' '.join(words[:4]))
        return run

    def test_install_local_refuses_an_annotated_cluster_without_local_state(self):
        # The served record is gone (another workstation, a lost state
        # directory): the annotation alone refuses, before any apply.
        for command in ('sandbox', 'credentials'):
            with self.subTest(command=command), tempfile.TemporaryDirectory() as directory:
                state = Path(directory) / 'ai-sdlc' / 'rot'
                own(state)
                calls = []
                argv = [command, '--cluster', 'rot', '--provider', 'podman', '--repository', PARKED, '--profile', 'maintenance']
                if command == 'credentials':
                    argv += ['--github-auth', 'gh-cli']
                with patch.dict(os.environ, {'XDG_STATE_HOME': directory}), \
                     patch.object(install, 'tools', return_value={'kind': 'kind', 'helm': 'helm', 'kubectl': 'kubectl'}), \
                     patch.object(install.shutil, 'which', return_value='/usr/bin/podman'), \
                     patch.object(install, 'run', side_effect=self.cluster_runner(state, authority('unbound'), calls)):
                    with self.assertRaisesRegex(rotation.Refused, 'binding-state=unbound'):
                        install.main(argv)
                self.assertTrue(any('ai-sdlc-authority' in c for c in calls))

    def test_configure_identities_checks_the_annotation_again(self):
        api = SimpleNamespace(owned_secret=lambda *a: None, run=None, create_owned_secret=None,
                              read_resource=lambda kubectl, kind, name: authority('unbound') if name == 'ai-sdlc-authority'
                              else None)
        lock = {'image': {'repository': 'quay.io/os-santiago/ai-sdlc'}, 'migrator': {'digest': 'sha256:' + 'b' * 64}}
        material = {'identities': {role: {'keyId': role + '-1', 'role': role, 'privateKey': 'x'} for role in install.ROLES},
                    'policy': {'grants': [], 'keys': {role + '-1': {'role': role, 'value': 'k'} for role in install.ROLES}}}
        with patch.object(install, 'identity_material', return_value=material), \
                self.assertRaisesRegex(rotation.Refused, 'binding-state=unbound'):
            install.configure_identities([], 'podman', lock, UID, PARKED, 'ai-sdlc-production', installer=api)

    def test_the_installer_identity_may_read_the_authority_configmap(self):
        import openshift_installer_identity as identity
        self.assertTrue(identity.covers('', 'configmaps', 'get', name='ai-sdlc-authority',
                                        namespace=identity.RUNTIME_NAMESPACE))


class OtherWritersTests(unittest.TestCase):
    """The writers that render the chart outside install.py local check the
    live annotation themselves, before any effect, with no local record."""

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.state = Path(self.directory.name) / 'ai-sdlc' / 'rot'
        own(self.state)
        self.calls = []
        environment = patch.dict(os.environ, {'XDG_STATE_HOME': self.directory.name,
                                              'XDG_CACHE_HOME': self.directory.name})
        environment.start()
        self.addCleanup(environment.stop)

    def run_unbound(self, args, **kwargs):
        words = [str(a) for a in args]
        self.calls.append(words)
        if words[:1] == ['kubectl'] and words[words.index('get') + 1:words.index('get') + 3] == ['configmap', 'ai-sdlc-authority']:
            return SimpleNamespace(stdout=json.dumps(authority('unbound')), returncode=0)
        raise AssertionError('an effect past the unbound gate: ' + ' '.join(words[:4]))

    def patches(self, module):
        stack = contextlib.ExitStack()
        stack.enter_context(patch.object(install, 'tools', return_value={'kind': 'kind', 'helm': 'helm', 'kubectl': 'kubectl'}))
        stack.enter_context(patch.object(install, 'run', side_effect=self.run_unbound))
        if hasattr(module, 'platform'):
            stack.enter_context(patch.object(module.platform, 'select_provider', return_value='podman'))
        return stack

    def assert_refused_before_any_effect(self):
        self.assertTrue(self.calls)
        self.assertTrue(all('ai-sdlc-authority' in c for c in self.calls), self.calls)

    def test_runtime_upgrade_pause(self):
        import runtime_upgrade_pause
        with self.patches(runtime_upgrade_pause), self.assertRaisesRegex(rotation.Refused, 'binding-state=unbound'):
            runtime_upgrade_pause.main(['pause', '--cluster', 'rot'])
        self.assert_refused_before_any_effect()

    def test_initial_activation(self):
        import initial_activation
        with self.patches(initial_activation), self.assertRaisesRegex(rotation.Refused, 'binding-state=unbound'):
            initial_activation.main(['activate', '--cluster', 'rot'])
        self.assert_refused_before_any_effect()

    def test_bootstrap_prepare(self):
        import bootstrap_prepare
        with self.patches(bootstrap_prepare), patch.object(install, 'image_lock', return_value={}), \
                patch.object(bootstrap_prepare, 'Preparation', side_effect=AssertionError('an effect')), \
                self.assertRaisesRegex(rotation.Refused, 'binding-state=unbound'):
            bootstrap_prepare.main(['--cluster', 'rot', '--images', str(self.state / 'images.json')])
        self.assert_refused_before_any_effect()

    def test_local_configure_prepared(self):
        import prepared_configuration
        args = SimpleNamespace(cluster='rot', images=self.state / 'images.json')
        with self.patches(prepared_configuration), \
                patch.object(install, 'image_lock', side_effect=AssertionError('read past the gate')), \
                self.assertRaisesRegex(rotation.Refused, 'binding-state=unbound'):
            prepared_configuration.install_prepared(args, self.state, {'kubectl': 'kubectl', 'helm': 'helm'}, 'podman', {})
        self.assert_refused_before_any_effect()


class LostLocalStateRotationTests(unittest.TestCase):
    """openshift down --forget-state drops the served record and leaves the
    cluster parked; a later rotation must not re-serve a repository."""

    def test_the_plan_refuses_an_annotated_unbound_cluster(self):
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory)
            own(state)
            adapter = SimpleNamespace(state=state, platform='podman', options={}, cluster='rot')
            live = {'policy': {'repository': PARKED}, 'policyJSON': '{}',
                    'annotations': {rotation.BINDING_STATE_ANNOTATION: 'unbound'}}
            with patch.object(rotation, 'cluster_uid', return_value=UID), \
                    patch.object(rotation, 'live_binding', return_value=live), \
                    patch.object(rotation, 'home_of', side_effect=AssertionError('planned past the gate')):
                with self.assertRaisesRegex(rotation.Refused, 'binding-state=unbound'):
                    rotation.plan(adapter, HOME, '/x')
                args = SimpleNamespace(abandon=False, restore=False, project_manifest='/x', to=HOME, confirm=None, plan=True,
                                       resume=False, park_awaiting_merge=False, drain_timeout=600)
                # No served record, so the local layer passes; the live one
                # refuses through the command itself.
                self.assertIsNone(rotation.unbound_record(state))
                with patch.object(rotation, 'check_account', side_effect=AssertionError('a GitHub call')), \
                        self.assertRaisesRegex(rotation.Refused, 'binding-state=unbound'):
                    rotation.run_from_args(adapter, args)

    def test_validate_refuses_before_any_github_write_also_on_resume(self):
        adapter = SimpleNamespace(state=Path('/nowhere'), platform='podman', options={})
        for plan in ({'target': HOME, 'home': HOME, 'clusterUID': UID},
                     {'target': HOME, 'home': HOME, 'clusterUID': UID, 'connect': False}):
            intent = {'plan': plan}
            with self.subTest(plan=plan), patch.object(rotation, 'cluster_uid', return_value=UID), \
                    patch.object(rotation, 'read_resource', return_value=authority('unbound')), \
                    patch.object(rotation, 'check_account', side_effect=AssertionError('a GitHub call')), \
                    patch.object(rotation.project_install, 'load', side_effect=AssertionError('validated past the gate')):
                with self.assertRaisesRegex(rotation.Refused, 'binding-state=unbound'):
                    rotation.phase_validate(adapter, intent, None)
        # A connect's intent with its marker passes this gate (and goes on validating).
        with patch.object(rotation, 'cluster_uid', return_value=UID), \
                patch.object(rotation, 'read_resource', return_value=marked(authority('unbound'), 'd' * 64, HOME)), \
                patch.object(rotation.project_install, 'load', side_effect=AssertionError('validated past the gate')):
            with self.assertRaisesRegex(AssertionError, 'validated past the gate'):
                rotation.phase_validate(adapter, {'planDigest': 'd' * 64,
                                                  'plan': {'target': HOME, 'home': HOME, 'clusterUID': UID,
                                                           'operation': 'connect', 'connect': True,
                                                           'manifest': {'path': '/x'}}}, None)


class StatusTests(unittest.TestCase):
    def test_the_binding_summary_reports_unbound_and_the_parked_repository(self):
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory)
            own(state)
            self.assertEqual({k: v for k, v in rotation.binding_summary(state, PARKED).items() if k in ('served', 'bound', 'parkedOn')},
                             {'served': PARKED, 'bound': True, 'parkedOn': None})
            unbound(state)
            summary = rotation.binding_summary(state, PARKED)
            self.assertEqual((summary['served'], summary['bound'], summary['parkedOn']), (None, False, PARKED))
            # The annotation alone (local state lost) reads unbound, parked on
            # the policy's repository.
            (state / rotation.SERVED).unlink()
            summary = rotation.binding_summary(state, PARKED, authority('unbound'))
            self.assertEqual((summary['served'], summary['bound'], summary['parkedOn']), (None, False, PARKED))
            summary = rotation.binding_summary(state, PARKED, authority('bound'))
            self.assertEqual((summary['bound'], summary['parkedOn']), (True, None))

    def test_repository_status_passes_the_live_annotation(self):
        with tempfile.TemporaryDirectory() as directory:
            adapter = SimpleNamespace(state=Path(directory), cluster='rot')
            live = {'policy': {'repository': PARKED}, 'policyJSON': '{}',
                    'annotations': {rotation.BINDING_STATE_ANNOTATION: 'unbound'}}
            with patch.object(rotation, 'cluster_uid', return_value=UID), \
                    patch.object(rotation, 'live_binding', return_value=live), \
                    patch.object(rotation, 'read_resource', return_value=None):
                status = rotation.repository_status(adapter)
            self.assertEqual((status['bound'], status['parkedOn'], status['served']), (False, PARKED, None))


class OpenShiftTests(unittest.TestCase):
    def config_path(self, root):
        import test_install_rotation
        config = test_install_rotation.openshift_home()
        config['kubeconfig'] = str(root / 'kubeconfig')
        Path(config['kubeconfig']).write_text('{}')
        upstream = root / 'upstream.json'
        upstream.write_text('{}')
        config['install']['modelUpstream'] = str(upstream)
        path = root / 'openshift.json'
        path.write_text(json.dumps(config))
        return config, path

    def test_up_is_refused_before_and_inside_the_session_lock_down_and_bridge_sync_run(self):
        import openshift_up
        import openshift_install
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            config, path = self.config_path(root)
            with patch.dict(os.environ, {'XDG_STATE_HOME': str(root / 'state')}):
                state = install.state_dir(config['cluster'])
                state.mkdir(parents=True, mode=0o700)
                (state / openshift_install.MARKER).write_text(json.dumps({'clusterUID': UID}))
                unbound(state)
                no_effect = lambda *a, **k: (_ for _ in ()).throw(AssertionError('an effect'))  # noqa: E731
                # Refused before the session lock (and the operator credential
                # bootstrap) is taken.
                with patch.object(openshift_up, 'session_lock', side_effect=AssertionError('the session lock')), \
                        self.assertRaisesRegex(rotation.Refused, 'openshift up is refused.*' + WAY_OUT):
                    openshift_up.main(['up', '--config', str(path)], binaries={'kubectl': 'kubectl', 'helm': 'helm'},
                                      runner=no_effect)
                # Unbound only once the session lock is held: checked again.
                (state / rotation.SERVED).unlink()

                @contextlib.contextmanager
                def unbound_meanwhile(config_, wait=True):
                    unbound(state)
                    yield True
                with patch.object(openshift_up, 'session_lock', unbound_meanwhile), \
                        patch.object(openshift_up, 'activate_operator_credential', lambda c, *a, **k: c), \
                        patch.object(openshift_up, 'Cluster', lambda *a, **k: SimpleNamespace()), \
                        patch.object(openshift_up.operator_credential, 'enabled', return_value=False), \
                        patch.object(openshift_up, 'up', side_effect=AssertionError('an effect')):
                    with self.assertRaisesRegex(rotation.Refused, 'openshift up is refused'):
                        openshift_up.main(['up', '--config', str(path)], binaries={'kubectl': 'kubectl', 'helm': 'helm'},
                                          runner=no_effect)
                # down and bridge-sync pass the gate (and then do their work).
                for action in ('down', 'bridge-sync'):
                    with self.subTest(action=action):
                        openshift_up.refuse_unbound(config, action)


class EvaluationKitTests(unittest.TestCase):
    def test_the_install_phase_is_refused_while_unbound(self):
        sys.path.insert(0, str(Path(__file__).resolve().parent / 'evaluation'))
        import kit
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory) / 'rot'
            plan = {'stateRoot': directory, 'config': {'cluster': {'name': 'rot'}}}
            kit.refuse_unbound_installation(plan, {'name': 'cluster'})
            own(state)
            unbound(state)
            with self.assertRaisesRegex(kit.KitError, 'unbound \\(parked on ' + PARKED + '\\).*repository connect'):
                kit.refuse_unbound_installation(plan, {'name': 'cluster'})
            for phase in ('corpus', 'caches', 'run', 'report'):
                kit.refuse_unbound_installation(plan, {'name': phase})
            # A recreated cluster (another ownership UID) ignores the record.
            own(state, uid='cluster-uid-2')
            kit.refuse_unbound_installation(plan, {'name': 'cluster'})
            # Bound: no refusal.
            own(state)
            rotation.write_served(state, PARKED, DIGEST, UID)
            kit.refuse_unbound_installation(plan, {'name': 'cluster'})
            self.assertEqual(kit.SERVED_RECORD, rotation.SERVED)
            # run_phase applies it before any playbook or vars file.
            unbound(state)
            with patch.object(kit, 'write_json', side_effect=AssertionError('an effect')), \
                    self.assertRaisesRegex(kit.KitError, 'unbound'):
                kit.run_phase(dict(plan, output=directory), {'name': 'cluster', 'key': 'cluster'}, 0, {}, None, None,
                              None, {}, None)


if __name__ == '__main__':
    unittest.main()
