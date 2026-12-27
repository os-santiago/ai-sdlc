"""The audited repository rotation (issue #1643, epic #1639).

Every phase runs against stubbed kubectl, helm, podman and gh
(fixtures/rotation_fake_tools.py, linked under each name on PATH) serving one
JSON cluster document; github.com's API is a patched github_client.request.
The tests cover every refusal, the happy path, a crash and resume at each
phase, a canary sentinel that must never reach any output, argument, log or
state file, and the plan's determinism.
"""
import base64
import contextlib
import copy
import hashlib
import io
import shutil
import json
import os
from pathlib import Path
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import github_client
import github_merge_install
import install
import install_config
import install_repository_drain as repository_drain
import install_repository_rotate as rotation
import install_rotation

sys.path.insert(0, str(Path(__file__).resolve().parent / 'evaluation'))
import eval_repos  # noqa: E402

ROOT = install.ROOT
FAKE = Path(__file__).resolve().parent / 'fixtures' / 'rotation_fake_tools.py'
HOME = 'os-santiago/quarkus-super-heroes'
HOME_MANIFEST = ROOT / 'examples/quarkus-super-heroes-rest-villains.project.json'
TARGET = 'os-santiago/ai-sdlc-eval-go-20261222a'
ENVIRONMENT = 'ai-sdlc-production'
ACCOUNT = (7, 'operator')
UID = '0f1e2d3c-4b5a-4987-8a6b-5c4d3e2f1a0b'
# Canary sentinels: Secret values that must never leave their Secret.
TOKEN = 'CANARYSENTINELTOKEN0123456789abcdef'
DATABASE_PASSWORD = 'CANARYDBPASSWORDSENTINEL0123456789abcdefghij'
READER_TOKEN = 'CANARYREADERSENTINEL0123456789'
SENTINELS = (TOKEN, DATABASE_PASSWORD, READER_TOKEN)
KUBECTL = ['kubectl', '--kubeconfig', '/nonexistent/kubeconfig', '--context', 'kind-rot']
HELM = ['helm', '--kubeconfig', '/nonexistent/kubeconfig', '--kube-context', 'kind-rot']


def b64(value):
    return base64.b64encode(value.encode()).decode()


def secret(name, data, uid=UID, version='10'):
    return {'apiVersion': 'v1', 'kind': 'Secret', 'type': 'Opaque',
            'metadata': {'name': name, 'namespace': 'ai-sdlc-runtime', 'resourceVersion': version, 'uid': name + '-uid',
                         'annotations': {'ai-sdlc.io/cluster-uid': uid}},
            'data': {key: b64(value) for key, value in data.items()}}


def credential(repository, actor=7, login='operator'):
    return json.dumps({'version': 1, 'mode': 'gh-cli', 'host': 'github.com', 'repository': repository,
                       'actorID': actor, 'actorLogin': login, 'token': TOKEN}, sort_keys=True)


# A policy authority.Policy.Validate accepts (public keys and grants of
# authority.Bootstrap); runtime/k8s/components/migrator/cmd keeps it valid
# for the substitutions below (TestRotationPolicyFixtureIsValid).
POLICY_FIXTURE = json.loads((ROOT / 'tools/fixtures/rotation_policy.json').read_text())


def policy(repository, project='d' * 64, environment=ENVIRONMENT):
    return dict(copy.deepcopy(POLICY_FIXTURE), repository=repository, environment=environment, autonomy='auto-merge-low',
                freeze=False, projectSHA256=project)


def intake_config(repository):
    # What install.py renders for the repository and the credentials' account.
    return install.intake_config_json(repository, 7)


def manifest_json(manifest):
    # The compiled manifest the chart binds (migrator compile-project output).
    return json.dumps(manifest, sort_keys=True, separators=(',', ':'))


def text_sha(text):
    return hashlib.sha256(text.encode()).hexdigest()


# The home installation as the first install left it: its policy binds the
# compiled home manifest the release carries.
HOME_MANIFEST_JSON = manifest_json(json.loads(HOME_MANIFEST.read_text()))


def deployment(name):
    return {'metadata': {'name': 'ai-sdlc-' + name, 'generation': 1}, 'spec': {'replicas': 1},
            'status': {'observedGeneration': 1, 'updatedReplicas': 1, 'availableReplicas': 1}}


def home_ruleset():
    import project_install
    home = json.loads(HOME_MANIFEST.read_text())
    return dict(project_install.ruleset_body(home), id=home['merge']['rulesetID'], source=HOME, source_type='Repository')


def cluster_document(live=HOME):
    project = HOME_MANIFEST_JSON if live == HOME else '{"m":"other"}'
    return {
        'uid': UID,
        'configmaps': {
            'ai-sdlc-authority': {'metadata': {'name': 'ai-sdlc-authority', 'annotations': {'ai-sdlc.io/cluster-uid': UID}},
                                  'data': {'policy.json': json.dumps(policy(live, text_sha(project)), sort_keys=True)}},
            'ai-sdlc-intake': {'metadata': {'name': 'ai-sdlc-intake'}, 'data': {'config.json': intake_config(live)}},
            rotation.project_config_name(text_sha(project)): {
                'metadata': {'name': rotation.project_config_name(text_sha(project))},
                'data': {'manifest.json': project}}},
        'secrets': {
            'ai-sdlc-github-client': secret('ai-sdlc-github-client', {'credential.json': credential(live)}),
            'ai-sdlc-publication-client': secret('ai-sdlc-publication-client', {'credential.json': credential(live)}),
            'ai-sdlc-postgres-app': secret('ai-sdlc-postgres-app', {
                'password': DATABASE_PASSWORD,
                'uri': 'postgresql://ai_sdlc:' + DATABASE_PASSWORD + '@ai-sdlc-postgres:5432/ai_sdlc?sslmode=disable'})},
        'pods': {'ai-sdlc-postgres-0': {'metadata': {'name': 'ai-sdlc-postgres-0', 'uid': 'pod-uid-1'},
                                        'status': {'conditions': [{'type': 'Ready', 'status': 'True'}]}}},
        'deployments': {'ai-sdlc-' + name: deployment(name) for name in rotation.DEPLOYMENTS},
        'release': {'runtime': {'mode': 'verification'}, 'image': {'repository': 'quay.io/os-santiago/ai-sdlc'},
                    'migrator': {'digest': 'sha256:' + 'e' * 64}, 'project': {'manifestJSON': project}},
        # The home intake cursor (intake_cursors) for its configuration.
        'database': {'busy': {}, 'connections': [], 'cursors': {HOME: [rotation.text_digest(intake_config(HOME))]}},
        # The home repository's dedicated rule, as the first install created it.
        'github': {'user': {'id': 7, 'login': 'operator'}, 'rulesets': {HOME: [home_ruleset()]}, 'nextRuleset': 501},
        'fail': {},
        'log': [],
    }


def local_home(**extra):
    return {'apiVersion': 'ai-sdlc.io/local-install/v1', 'kind': 'LocalInstallation', 'cluster': 'rot',
            'provider': 'podman', 'repository': HOME, 'environment': ENVIRONMENT, 'profile': 'verification',
            'images': 'images.lock.json', 'projectManifest': str(HOME_MANIFEST), 'independentReview': True,
            'reviewRepair': True, 'publication': True, 'merge': True, **extra}


class Crash(BaseException):
    """A simulated crash (not an Exception, so nothing handles it)."""


class RotationHarness(unittest.TestCase):
    """A temporary state directory, the stubbed tools on PATH and the patched
    github.com API around one installation of HOME."""

    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.state = self.root / 'state'
        self.state.mkdir(mode=0o700)
        (self.state / 'ownership.json').write_text(json.dumps({'cluster': 'rot', 'provider': 'podman', 'clusterUID': UID}))
        bin_dir = self.root / 'bin'
        bin_dir.mkdir()
        script = bin_dir / 'rotation_fake_tools.py'
        # -I: the fake needs only the standard library; skipping site and user
        # site processing cuts each of the thousands of stubbed calls (#1783).
        script.write_text('#!' + sys.executable + ' -I\n' + FAKE.read_text())
        script.chmod(0o755)
        for tool in ('kubectl', 'helm', 'podman', 'gh'):
            (bin_dir / tool).symlink_to(script)
        self.fake = self.root / 'cluster.json'
        self.write_cluster(cluster_document())
        environment = patch.dict(os.environ, {'PATH': str(bin_dir) + os.pathsep + os.environ['PATH'],
                                              'ROTATION_FAKE_STATE': str(self.fake)})
        environment.start()
        self.addCleanup(environment.stop)
        self.accounts = {'/user': {'id': 7, 'login': 'operator'}}
        self.push = {TARGET: True, HOME: True}
        request = patch.object(github_client, 'request', side_effect=self.github)
        request.start()
        self.addCleanup(request.stop)
        # The home repository's native protection, as the first install left it.
        home = json.loads(HOME_MANIFEST.read_text())
        import project_install
        receipt = {'repository': HOME, 'manifestSHA256': github_merge_install.body_sha256(project_install.ruleset_body(home)),
                   'state': 'ready', 'id': home['merge']['rulesetID']}
        (self.state / 'merge-protection.json').write_text(json.dumps(receipt))
        self.manifest = self.root / 'go.project.json'
        self.manifest.write_text(json.dumps(eval_repos.fill(eval_repos.load_template('go'), TARGET)))
        self.config = local_home()
        self.installs = []
        self.install_failure = None

    # --- the stubs ------------------------------------------------------------

    def write_cluster(self, document):
        self.fake.write_text(json.dumps(document))

    def cluster(self):
        return json.loads(self.fake.read_text())

    def update(self, change):
        document = self.cluster()
        change(document)
        self.write_cluster(document)

    def github(self, token, path, headers=False):
        if token != TOKEN:
            raise ValueError('GitHub client validation failed; check authentication and repository access')
        if path == '/user':
            return self.accounts['/user']
        name = path[len('/repos/'):]
        return {'full_name': name, 'permissions': {'push': self.push.get(name, False)}, 'archived': False, 'private': False}

    def variant(self, target, manifest, home, delivery_grant=None):
        document = install_config.rotation_variant(self.config, target, manifest, home, delivery_grant)
        flags = {option.local: option.flag for option in __import__('install_options').OPTIONS if option.local}
        options = {flags[key]: value for key, value in self.config.items() if key in flags}
        return document, install_rotation.rotation_variant(options, target, manifest, home, delivery_grant)

    def install(self, document_path, token):
        """What install.py local does under --rotation-intent, on the stubs:
        the gate, configure_identities' scope check and phase 4 record, then
        the Helm upgrade with intake paused."""
        self.installs.append(token)
        if self.install_failure is not None:
            failure, self.install_failure = self.install_failure, None
            raise failure
        document = json.loads(Path(document_path).read_text())
        args = SimpleNamespace(command='local', rotation_intent=token, repository=document['repository'],
                               project_manifest=Path(document['projectManifest']), refresh_github_credential=False)
        gate = rotation.local_gate(self.state, args)
        # The installer's delivery gate (#1757 S3): its delivery station is
        # configured only when the variant keeps delivery.
        self.assertTrue(gate.allows_delivery(ENVIRONMENT if document.get('delivery') else None))
        # And the delivery gate's cluster half, as install.py runs it.
        rotation.delivery_gate(self.state, SimpleNamespace(**vars(args), delivery=bool(document.get('delivery'))),
                               gate, self.adapter(), UID)
        live = json.loads(self.cluster()['configmaps']['ai-sdlc-authority']['data']['policy.json'])
        manifest = json.loads(Path(document['projectManifest']).read_text())
        compiled = self.compile(manifest)
        if live['repository'] != document['repository']:
            self.assertTrue(gate.allows_scope(live, document['repository'], ENVIRONMENT))
            self.assertTrue(gate.allows_project(live, manifest))
            live = dict(live, repository=document['repository'], projectSHA256=text_sha(compiled))
        policy_json = self.policy_json(live)
        gate.identities(policy_json)
        values = {'runtime': {}, 'intake': {'configJSON': self.intake_json(document['repository'])},
                  'project': {'manifestJSON': compiled}}
        self.tamper_values(values)
        gate.release(values)
        self.assertIs(values['runtime']['intakePaused'], True)

        def helm_upgrade(cluster):
            cluster['configmaps']['ai-sdlc-authority']['data']['policy.json'] = policy_json
            cluster['configmaps']['ai-sdlc-intake']['data']['config.json'] = values['intake']['configJSON']
            cluster['configmaps'][rotation.project_config_name(text_sha(compiled))] = {
                'metadata': {'name': rotation.project_config_name(text_sha(compiled))},
                'data': {'manifest.json': compiled}}
            cluster['release']['runtime']['intakePaused'] = True
            cluster['release']['project'] = {'manifestJSON': compiled}
            cluster['deployments']['ai-sdlc-intake']['spec']['replicas'] = 0
            cluster['deployments']['ai-sdlc-intake']['status'].update(updatedReplicas=0, availableReplicas=0)
        self.update(helm_upgrade)

    def policy_json(self, policy_):
        # configure_identities' rendering (a test may perturb it).
        return json.dumps(policy_, sort_keys=True)

    def intake_json(self, repository_):
        return intake_config(repository_)

    def compile(self, manifest):
        return manifest_json(manifest)

    def tamper_values(self, values):
        # The release values after configure_identities (a test may perturb them).
        pass

    def adapter(self, **override):
        values = dict(platform='kind', cluster='rot', state=self.state, marker='ownership.json',
                      options={flag: value for flag, value in self.flags().items()},
                      configuration=rotation.digest(self.config), kubectl=KUBECTL, helm=HELM, provider='podman',
                      run=install.run, database=rotation.database(KUBECTL), variant=self.variant, install=self.install,
                      extra=())
        values.update(override)
        return rotation.Adapter(**values)

    def flags(self):
        flags = {option.local: option.flag for option in __import__('install_options').OPTIONS if option.local}
        return {flags[key]: value for key, value in self.config.items() if key in flags}

    # --- running the command ----------------------------------------------------

    def run_rotation(self, adapter=None, **kwargs):
        adapter = adapter or self.adapter()
        stdout, stderr = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            try:
                result = rotation.rotate(adapter, kwargs.pop('target', TARGET), kwargs.pop('manifest', self.manifest),
                                         **kwargs)
            finally:
                self.outputs = getattr(self, 'outputs', '') + stdout.getvalue() + stderr.getvalue()
        return result

    def planned(self, **kwargs):
        return self.run_rotation(show_plan=True, **kwargs)

    def confirmed(self, **kwargs):
        token = self.planned(**{k: v for k, v in kwargs.items() if k in ('target', 'manifest', 'park', 'timeout')})['confirm']
        return self.run_rotation(confirm=token, **kwargs)

    def assert_refused(self, pattern, **kwargs):
        before = self.cluster()
        with self.assertRaisesRegex(rotation.Refused, pattern):
            self.confirmed(**kwargs)
        after = self.cluster()
        for document in (before, after):
            document['log'] = []
        self.assertEqual(after, before, 'a refusal changed the cluster')
        self.assertIsNone(rotation.read_intent(self.state), 'a refusal left an intent')

    def assert_rotated(self, result):
        cluster = self.cluster()
        live = json.loads(cluster['configmaps']['ai-sdlc-authority']['data']['policy.json'])
        self.assertEqual(live['repository'], TARGET)
        self.assertEqual(live['environment'], ENVIRONMENT)
        self.assertEqual(live['keys'], policy(HOME)['keys'], 'keys are kept')
        annotations = cluster['configmaps']['ai-sdlc-authority']['metadata']['annotations']
        self.assertEqual(annotations[rotation.SERVED_ANNOTATION], TARGET)
        self.assertEqual(cluster['release']['runtime']['intakePaused'], False, 'intake resumed')
        for name in rotation.CREDENTIALS:
            stored = json.loads(base64.b64decode(cluster['secrets'][name]['data']['credential.json']))
            self.assertEqual((stored['repository'], stored['actorID'], stored['token']), (TARGET, 7, TOKEN))
        self.assertEqual(cluster['database']['connections'][-1]['repository'], TARGET)
        self.assertEqual(result['target'], TARGET)
        self.assertIsNone(rotation.read_intent(self.state))
        self.assertTrue((self.state / rotation.HISTORY / (result['planDigest'] + '.json')).is_file())

    def assert_no_sentinel(self):
        """No Secret value in any output, argument, log or state file."""
        found = [self.outputs, json.dumps(self.cluster()['log'])]
        for path in self.state.rglob('*'):
            if path.is_file():
                found.append(path.read_text(errors='replace'))
        for sentinel in SENTINELS:
            for text in found:
                self.assertNotIn(sentinel, text)


class HappyPathTests(RotationHarness):
    def test_a_confirmed_rotation_rebinds_the_installation(self):
        result = self.confirmed()
        self.assert_rotated(result)
        live = self.cluster()['configmaps']['ai-sdlc-authority']['data']['policy.json']
        self.assertEqual(result['revision'], hashlib.sha256(json.dumps(json.loads(live), sort_keys=True).encode()).hexdigest())
        self.assertTrue(result['intakeResumed'])
        cluster = self.cluster()
        # The target got its own ruleset and receipt; the home receipt stays.
        self.assertEqual([r['id'] for r in cluster['github']['rulesets'][TARGET]], [501])
        receipt = github_merge_install.read_receipt(self.state / 'merge-protection' / (TARGET.replace('/', '__') + '.json'))
        self.assertEqual((receipt['repository'], receipt['id'], receipt['state']), (TARGET, 501, 'ready'))
        self.assertEqual(github_merge_install.read_receipt(self.state / 'merge-protection.json')['repository'], HOME)
        # The manifest was filled with the target's rule before the upgrade.
        # Phase 0's copy is named by its digest (#1769 review), never reused.
        validated = rotation.archived(self.state)[-1]['completed']['validate']
        manifest_path = Path(validated['manifestPath'])
        self.assertEqual(manifest_path.parent, self.state / 'repository-bindings/manifests')
        self.assertEqual(manifest_path.name, TARGET.replace('/', '__') + '.' + validated['manifestSHA256'][:16] + '.project.json')
        filled = json.loads(manifest_path.read_text())
        self.assertEqual(filled['merge']['rulesetID'], 501)
        # The home binding was snapshot with references and digests only.
        binding = json.loads((self.state / 'repository-bindings' / (HOME.replace('/', '__') + '.json')).read_text())
        self.assertEqual(binding['repository'], HOME)
        self.assertEqual(binding['credentials']['ai-sdlc-github-client']['resourceVersion'], '10')
        self.assertNotIn('token', json.dumps(binding['credentials']))
        self.assertEqual(binding['mergeReceipt']['repository'], HOME)
        self.assertEqual(json.loads((self.state / rotation.HOME).read_text())['repository'], HOME)
        # The connection row names the rotation.
        self.assertEqual(cluster['database']['connections'][-1]['actor'], 'repository-rotate')
        self.assert_no_sentinel()

    def test_effects_happen_in_the_safe_order(self):
        # Intake is paused before the drain inspects the source, the source is
        # quiescent before any credential is re-scoped, and the connection is
        # recorded only after the credentials point at the target.
        self.confirmed()
        log = self.cluster()['log']

        def first(predicate):
            return next(index for index, call in enumerate(log) if predicate(call))
        paused = first(lambda c: c[0] == 'helm' and 'upgrade' in c)
        # The plan's read-only probe (#1686) inspects before anything changes.
        probed = first(lambda c: c[0] == 'podman' and c[-1] == 'inspect-repository-quiescence')
        self.assertLess(probed, paused)
        drained = next(index for index, call in enumerate(log)
                       if index > paused and call[0] == 'podman' and call[-1] == 'inspect-repository-quiescence')
        rescoped = first(lambda c: c[0] == 'kubectl' and 'replace' in c)
        recorded = first(lambda c: c[0] == 'podman' and c[-1] == 'record-repository-connection')
        self.assertLess(paused, drained)
        self.assertLess(drained, rescoped)
        self.assertLess(rescoped, recorded)

    def test_delivery_is_dropped_for_an_evaluation_repository_and_recorded(self):
        self.config = local_home(delivery=True)
        planned = self.planned()
        self.assertEqual(planned['plan']['delivery'], 'dropped')
        for flag in install_rotation.DELIVERY_FLAGS:
            self.assertNotIn(flag, planned['plan']['variant']['options'])
            self.assertIn(flag, planned['plan']['variant']['dropped'])
        self.assert_rotated(self.confirmed())
        variant = json.loads((self.state / 'repository-bindings/variants' / (TARGET.replace('/', '__') + '.json')).read_text())
        self.assertFalse([key for key in variant if key.startswith('delivery')])

    def test_a_dropped_intake_is_reported_as_still_running(self):
        self.config = local_home(vulnerabilityIntake=True, vulnerabilityIntakeLogin='intake-bot')
        self.assertTrue(any(note.startswith('vulnerability-intake') for note in self.planned()['plan']['residual']))

    def test_parking_awaiting_merge_publications_lets_the_drain_finish(self):
        self.update(lambda c: c['database']['busy'].update({HOME: {'awaitingMerge': 2}}))
        result = self.confirmed(park=True)
        self.assertEqual(result['drain'], {'quiescent': True, 'parkedAwaitingMerge': 2})

    def test_an_intake_paused_before_the_rotation_stays_paused(self):
        self.update(lambda c: c['release']['runtime'].update(intakePaused=True))
        result = self.confirmed()
        self.assertFalse(result['intakeResumed'])
        self.assertTrue(self.cluster()['release']['runtime']['intakePaused'])


class PlanTests(RotationHarness):
    def test_the_plan_is_deterministic_and_read_only(self):
        before = self.cluster()
        first, second = self.planned(), self.planned()
        self.assertEqual(json.dumps(first, sort_keys=True), json.dumps(second, sort_keys=True))
        self.assertEqual(first['confirm'], rotation.digest(first['plan']))
        after = self.cluster()
        self.assertEqual({k: v for k, v in after.items() if k != 'log'}, {k: v for k, v in before.items() if k != 'log'})
        # The quiescence probe (#1686) opens a read tunnel and runs only the
        # read-only inspection.
        writes = [call for call in after['log'] if call[0] in ('kubectl', 'helm') and call[1:2] != ['get']
                  and 'get' not in call and 'port-forward' not in call] + [
                      call for call in after['log'] if call[0] == 'gh' and 'POST' in call]
        self.assertEqual(writes, [])
        # Between built-in repositories the allowlist (#1757) is not read.
        # The home read (#1757 S8b) is the other read-only inspection.
        self.assertEqual({call[-1] for call in after['log'] if call[0] == 'podman'},
                         {'inspect-repository-quiescence', 'inspect-repository-home'})
        self.assertEqual(sorted(p.name for p in self.state.iterdir()), sorted([
            'merge-protection.json', 'ownership.json', rotation.LOCK, rotation.EVALUATION_LOCK]))
        self.assert_no_sentinel()

    def test_the_plan_names_every_decision(self):
        plan = self.planned()['plan']
        self.assertEqual((plan['home'], plan['target'], plan['source']['repository']), (HOME, TARGET, HOME))
        self.assertEqual(plan['ruleset'], {'action': 'create'})
        self.assertEqual(plan['account'], {'credentials': list(rotation.CREDENTIALS), 'actorID': 7, 'actorLogin': 'operator'})
        # Leaving home disconnects nothing: the home repository stays connected history.
        self.assertEqual(plan['phases'], list(rotation.FROM_HOME_PHASES))
        self.assertNotIn('disconnect', plan['phases'])
        self.assertIsNone(plan['restore'])

    def test_the_plan_changes_with_its_inputs(self):
        first = self.planned()['confirm']
        self.assertNotEqual(first, self.planned(park=True)['confirm'])
        self.assertNotEqual(first, self.planned(timeout=60)['confirm'])
        self.update(lambda c: c['github']['rulesets'].update({TARGET: [{'id': 77, 'name': github_merge_install.NAME}]}))
        self.assertNotEqual(first, self.planned()['confirm'])


class RefusalTests(RotationHarness):
    def test_a_profile_other_than_verification_is_refused_in_the_plan(self):
        config = local_home(profile='candidate')
        del config['projectManifest']
        self.config = config
        self.assert_refused('needs the verification profile')
        self.assertIsNone(rotation.read_state(self.state / rotation.INTENT))

    def test_the_front_door_refuses_an_incompatible_profile_with_no_effect(self):
        # Through the external entry (./install.sh repository rotate --config):
        # the whole stub trace holds only reads, nothing in the cluster or the
        # state changes, and no intent is written, for --plan and --confirm.
        config = local_home(profile='candidate', images='images.lock.json')
        for key in ('projectManifest', 'independentReview', 'reviewRepair', 'publication', 'merge'):
            del config[key]
        path = self.root / 'local.json'
        path.write_text(json.dumps(config))
        (self.root / 'images.lock.json').write_text((install.LOCAL / 'images.lock.json').read_text())
        xdg = self.root / 'xdg'
        state = xdg / 'ai-sdlc' / 'rot'
        state.parent.mkdir(parents=True, mode=0o700)
        shutil.copytree(self.state, state)
        state.chmod(0o700)
        before = self.cluster()
        files = sorted(p.name for p in state.iterdir())
        argv = ['rotate', '--config', str(path), '--to', TARGET, '--project-manifest', str(self.manifest)]
        with patch.dict(os.environ, {'XDG_STATE_HOME': str(xdg)}), \
             patch.object(install, 'tools', return_value={'kubectl': 'kubectl', 'helm': 'helm'}), \
             contextlib.redirect_stdout(io.StringIO()) as out:
            for mode in (['--plan'], ['--confirm', 'f' * 64]):
                with self.assertRaisesRegex(rotation.Refused, 'needs the verification profile'):
                    rotation.main(argv + mode + ['--', '--github-auth', 'gh-cli'])
        self.assertEqual(out.getvalue(), '')
        self.outputs = out.getvalue()
        after = self.cluster()
        reads = {('kubectl', 'get'), ('helm', 'get'), ('gh', 'api')}
        trace = [call for call in after['log'] if call not in before['log']]
        self.assertTrue(trace, 'the refusal came from the front door, after reading the installation')
        for call in trace:
            words = [w for w in call[1:] if not w.startswith('-') and w not in ('kind-rot',)
                     and not w.endswith('kubeconfig')]
            self.assertIn((call[0], words[0]), reads, 'an effect before the refusal: ' + ' '.join(call[:3]))
            self.assertNotIn('POST', call)
        for document in (before, after):
            document['log'] = []
        self.assertEqual(after, before)
        self.assertEqual(sorted(p.name for p in state.iterdir()), sorted(set(files) | {rotation.LOCK, rotation.EVALUATION_LOCK}))
        self.assertIsNone(rotation.read_state(state / rotation.INTENT))
        self.assert_no_sentinel()

    def test_a_built_in_reference_home_is_refused_in_the_plan(self):
        reference = 'os-santiago/homedir'
        config = local_home(repository=reference)
        del config['projectManifest']
        self.config = config
        self.update(lambda c: c['configmaps']['ai-sdlc-authority']['data'].update(
            {'policy.json': json.dumps(policy(reference), sort_keys=True)}))
        self.assert_refused('built-in reference installation')

    def test_the_konflux_platform(self):
        with self.assertRaisesRegex(rotation.Refused, 'refused on konflux'):
            self.run_rotation(adapter=self.adapter(platform='konflux'), show_plan=True)

    def test_a_build_bundle(self):
        with self.assertRaisesRegex(rotation.Refused, 'build bundle'):
            self.run_rotation(adapter=self.adapter(options=dict(self.flags(), **{'--build-bundle': '/x'})), show_plan=True)

    def test_a_target_outside_the_allowlist(self):
        for target in ('os-santiago/homedir', 'other-owner/ai-sdlc-eval-go', 'os-santiago/ai-sdlc-eval-',
                       'os-santiago/ai-sdlc-evaluation', 'os-santiago/eval-ai-sdlc-eval-x'):
            with self.subTest(target=target):
                self.assert_refused('outside the rotation allowlist', target=target)

    def test_the_allowlist_is_not_widened_by_the_configuration(self):
        # A configuration naming another repository is no home record.
        self.config = local_home(repository='os-santiago/other')
        self.assert_refused('not the configuration\'s repository')

    def test_a_recorded_home_cannot_be_replaced(self):
        rotation.write_state(self.state / rotation.HOME, {'version': rotation.HOME_VERSION, 'repository': 'os-santiago/elsewhere'})
        self.assert_refused('outside the rotation allowlist')

    def test_invalid_repository_names(self):
        for target in ('OS-SANTIAGO/ai-sdlc-eval-go', 'os-santiago/-rf', '-o/ai-sdlc-eval-x', 'os-santiago/..',
                       'os-santiago/ai-sdlc-eval-go/x', 'os-santiago/ai-sdlc-eval-go;rm', 'os-santiago/ai sdlc',
                       'os-santiago/.hidden', 'os-santiago/ai-sdlc-eval-go.git', 'os--santiago/ai-sdlc-eval-go', ''):
            with self.subTest(target=target):
                self.assert_refused('Invalid repository', target=target)

    def test_the_served_repository(self):
        self.assert_refused('already serves', target=HOME)

    def test_a_manifest_of_another_repository(self):
        other = self.root / 'other.project.json'
        other.write_text(json.dumps(eval_repos.fill(eval_repos.load_template('go'), 'os-santiago/ai-sdlc-eval-go-other')))
        self.assert_refused('installation repository', manifest=other)

    def test_a_source_reader_secret_for_another_repository(self):
        document = json.dumps({'version': 1, 'host': 'github.com', 'repository': HOME, 'access': 'read', 'token': READER_TOKEN})
        self.update(lambda c: c['secrets'].update({rotation.SOURCE_READER: secret(rotation.SOURCE_READER, {'credential.json': document})}))
        self.assert_refused('source read credential Secret ai-sdlc-source-reader belongs to another repository')
        self.assert_no_sentinel()

    def test_a_source_reader_secret_for_the_target_is_kept(self):
        document = json.dumps({'version': 1, 'host': 'github.com', 'repository': TARGET, 'access': 'read', 'token': READER_TOKEN})
        self.update(lambda c: c['secrets'].update({rotation.SOURCE_READER: secret(rotation.SOURCE_READER, {'credential.json': document})}))
        self.assert_rotated(self.confirmed())
        self.assert_no_sentinel()

    def test_returning_home_without_restore_is_refused(self):
        # Back home is only the byte-for-byte restore of the recorded binding.
        self.update(lambda c: c['configmaps']['ai-sdlc-authority']['data'].update({'policy.json': json.dumps(policy(TARGET))}))
        rotation.write_state(self.state / rotation.HOME, {'version': rotation.HOME_VERSION, 'repository': HOME})
        self.assert_refused(r'Returning to the home repository is \./install\.sh repository rotate --restore', target=HOME,
                            manifest=HOME_MANIFEST)

    def test_a_plan_digest_that_does_not_match(self):
        before = self.cluster()
        for token in (None, '0' * 64, self.planned(park=True)['confirm']):
            with self.subTest(token=token):
                with self.assertRaisesRegex(rotation.Refused, 'plan-digest token does not match'):
                    self.run_rotation(confirm=token)
        self.assertEqual(self.cluster()['secrets'], before['secrets'])
        self.assertIsNone(rotation.read_intent(self.state))

    def test_the_plan_digest_binds_the_live_binding(self):
        token = self.planned()['confirm']
        self.update(lambda c: c['configmaps']['ai-sdlc-authority']['data'].update(
            {'policy.json': json.dumps(policy(HOME, project='f' * 64), sort_keys=True)}))
        with self.assertRaisesRegex(rotation.Refused, 'plan-digest token does not match'):
            self.run_rotation(confirm=token)

    def test_an_interrupted_rotation(self):
        # Denied before the plan: refused with its reason, no intent (#1686).
        self.update(lambda c: c['database'].update(denied=True))
        self.assert_refused(r'unavailable \(identity-refused: ', timeout=5)
        self.update(lambda c: c['database'].update(denied=False))
        token = self.planned(timeout=5)['confirm']

        def denied_then_drain(*args, **kwargs):
            self.update(lambda c: c['database'].update(denied=True))
            return repository_drain.drain(*args, **kwargs)
        with self.assertRaises(repository_drain.InspectionDenied):
            self.run_rotation(confirm=token, timeout=5, context={'drain': denied_then_drain})
        intent = rotation.read_intent(self.state)
        self.assertEqual(intent['phase'], 'drain')
        with self.assertRaisesRegex(rotation.Refused, 'must be resumed first'):
            self.confirmed()
        with self.assertRaisesRegex(rotation.Refused, 'must be resumed first'):
            self.planned()
        # A plain local run is refused too.
        with self.assertRaisesRegex(rotation.Refused, 'repository rotation is interrupted'), contextlib.ExitStack() as stack:
            rotation.local_gate(self.state, SimpleNamespace(command='local', rotation_intent=None), stack)
        # Resuming needs the intent's own token and inputs.
        with self.assertRaisesRegex(rotation.Refused, 'plan-digest token does not match'):
            self.run_rotation(resume=True, confirm='0' * 64, timeout=5)
        with self.assertRaisesRegex(rotation.Refused, 'same inputs'):
            self.run_rotation(resume=True, confirm=intent['planDigest'], park=True, timeout=5)

    def test_nothing_to_resume(self):
        with self.assertRaisesRegex(rotation.Refused, 'No interrupted repository rotation'):
            self.run_rotation(resume=True, confirm='0' * 64)

    def test_another_gh_account(self):
        self.update(lambda c: c['github'].update(user={'id': 8, 'login': 'someone'}))
        self.assert_refused('gh CLI acts as another account')

    def test_an_account_without_write_access_to_the_target(self):
        self.push[TARGET] = False
        with self.assertRaisesRegex(ValueError, 'write access to the configured repository'):
            self.confirmed()

    def test_a_credential_whose_account_changed(self):
        self.accounts['/user'] = {'id': 9, 'login': 'renamed'}
        self.assert_refused('account of the installed credentials changed')

    def test_credentials_of_two_accounts(self):
        self.update(lambda c: c['secrets'].update({'ai-sdlc-publication-client': secret(
            'ai-sdlc-publication-client', {'credential.json': credential(HOME, actor=8, login='other')})}))
        self.assert_refused('one account')

    def test_another_cluster(self):
        self.update(lambda c: c.update(uid='cluster-uid-2'))
        self.assert_refused('Cluster identity differs')

    def test_an_environment_change_is_refused_by_the_identities(self):
        gate = SimpleNamespace(source=HOME, target=TARGET, home=HOME)
        self.assertFalse(rotation.Rotation.allows_scope(gate, policy(HOME), TARGET, 'ai-sdlc-elsewhere'))
        self.assertFalse(rotation.Rotation.allows_scope(gate, policy('os-santiago/other'), TARGET, ENVIRONMENT))
        self.assertFalse(rotation.Rotation.allows_scope(gate, policy(HOME), 'os-santiago/ai-sdlc-eval-other', ENVIRONMENT))
        self.assertTrue(rotation.Rotation.allows_scope(gate, policy(HOME), TARGET, ENVIRONMENT))

    def test_the_rotation_intent_flag_needs_the_live_intent(self):
        args = SimpleNamespace(command='local', rotation_intent='0' * 64, repository=TARGET, project_manifest=self.manifest,
                               refresh_github_credential=False)
        with self.assertRaisesRegex(rotation.Refused, 'only for the installer run'):
            rotation.local_gate(self.state, args)

    def test_a_drain_that_times_out_restores_intake(self):
        self.update(lambda c: c['database']['busy'].update({HOME: {'executions': 1}}))
        with self.assertRaisesRegex(repository_drain.DrainTimeout, 'executions=1'):
            self.confirmed(timeout=1)
        self.assertEqual(self.cluster()['release']['runtime']['intakePaused'], False)
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'drain')

    def test_awaiting_merge_blocks_without_parking(self):
        self.update(lambda c: c['database']['busy'].update({HOME: {'awaitingMerge': 1}}))
        with self.assertRaisesRegex(repository_drain.DrainTimeout, 'awaitingMerge=1'):
            self.confirmed(timeout=1)


class DefenceInDepthTests(RotationHarness):
    def test_a_variant_that_keeps_delivery_for_an_evaluation_repository_is_refused(self):
        def leaky(target, manifest, home):
            document, variant = self.variant(target, manifest, home)
            return document, variant._replace(options=dict(variant.options, **{'--delivery-registry-push-secret': 'home-push'}))
        with self.assertRaisesRegex(rotation.Refused, 'never cross repositories'):
            self.run_rotation(adapter=self.adapter(variant=leaky), show_plan=True)

    def test_the_migrator_reaches_only_the_forwarded_database_and_four_operations(self):
        adapter = self.adapter()
        with self.assertRaisesRegex(rotation.Refused, 'only the forwarded database'):
            rotation.migrator(adapter, 'inspect-repository-quiescence',
                              {'databaseURL': 'postgresql://ai_sdlc:x@ai-sdlc-postgres:5432/ai_sdlc', 'repository': HOME})
        with self.assertRaisesRegex(rotation.Refused, 'Unsupported migrator operation'):
            rotation.migrator(adapter, 'migrate', {'databaseURL': 'postgresql://ai_sdlc:x@127.0.0.1:1/x'})
        self.update(lambda c: c['release'].update(migrator={'digest': 'latest'}))
        with self.assertRaisesRegex(rotation.Refused, 'pinned reviewed migrator image'):
            rotation.migrator(adapter, 'inspect-repository-quiescence',
                              {'databaseURL': 'postgresql://ai_sdlc:x@127.0.0.1:1/x', 'repository': HOME})

    def test_the_stubbed_migrator_refuses_what_the_real_one_refuses(self):
        # Keeps the double honest (TestRotationPolicyFixtureIsValid keeps the
        # fixture valid for the real command): no grants, no connection.
        adapter = self.adapter()
        request = {'databaseURL': 'postgresql://ai_sdlc:x@127.0.0.1:15432/ai_sdlc', 'actor': rotation.ACTOR,
                   'reason': 'r', 'intakeConfigJSON': intake_config(TARGET)}
        self.assertEqual(rotation.migrator(adapter, 'record-repository-connection',
                                           dict(request, policyJSON=json.dumps(policy(TARGET))))['repository'], TARGET)
        with self.assertRaisesRegex(ValueError, 'migrator refused'):
            rotation.migrator(adapter, 'record-repository-connection',
                              dict(request, policyJSON=json.dumps(dict(policy(TARGET), grants=[]))))

        token = self.planned()['confirm']
        original = rotation.PHASE_FUNCTIONS['verify']

        def tampered(adapter, intent, context):
            self.update(lambda c: c['configmaps']['ai-sdlc-authority']['data'].update(
                {'policy.json': json.dumps(policy(TARGET, project='0' * 64), sort_keys=True)}))
            return original(adapter, intent, context)
        with patch.dict(rotation.PHASE_FUNCTIONS, {'verify': tampered}):
            with self.assertRaisesRegex(rotation.Refused, 'does not report the rotated revision'):
                self.run_rotation(confirm=token)
        self.assertTrue(self.cluster()['release']['runtime']['intakePaused'], 'intake stays paused')

    def test_the_verify_phase_waits_for_the_rollout(self):
        token = self.planned()['confirm']
        original = rotation.PHASE_FUNCTIONS['verify']

        def stale(adapter, intent, context):
            self.update(lambda c: c['deployments']['ai-sdlc-worker']['status'].update(observedGeneration=0))
            return original(adapter, intent, context)
        with patch.dict(rotation.PHASE_FUNCTIONS, {'verify': stale}):
            with self.assertRaisesRegex(rotation.Refused, 'has not rolled out'):
                self.run_rotation(confirm=token)

    def test_the_gate_binds_the_installer_run_to_the_intent(self):
        token = self.planned()['confirm']
        seen = []

        def mismatched(document_path, digest):
            document = json.loads(Path(document_path).read_text())
            for change in ({'repository': 'os-santiago/ai-sdlc-eval-other'}, {'project_manifest': self.manifest},
                           {'refresh_github_credential': True}, {'command': 'plan'}):
                args = dict(command='local', rotation_intent=digest, repository=document['repository'],
                            project_manifest=Path(document['projectManifest']), refresh_github_credential=False)
                args.update(change)
                with self.assertRaises(rotation.Refused):
                    rotation.local_gate(self.state, SimpleNamespace(**args))
                seen.append(change)
            raise Crash('checked')
        with self.assertRaises(Crash):
            self.run_rotation(adapter=self.adapter(install=mismatched), confirm=token)
        self.assertEqual(len(seen), 4)


class ResumeTests(RotationHarness):
    """A crash at each phase, before and after its work, then --resume."""

    def crash_at(self, phase, after):
        original = rotation.PHASE_FUNCTIONS[phase]
        state = {'crashed': False}

        def crashing(adapter, intent, context):
            if not after and not state['crashed']:
                state['crashed'] = True
                raise Crash(phase)
            result = original(adapter, intent, context)
            if after and not state['crashed']:
                state['crashed'] = True
                raise Crash(phase)
            return result
        return patch.dict(rotation.PHASE_FUNCTIONS, {phase: crashing})

    def test_resume_after_a_crash_at_each_phase(self):
        for phase in rotation.FROM_HOME_PHASES:
            if phase == 'upgrade':
                continue  # phases 4 and 5 are one installer run (identities_crash below)
            for after in (False, True):
                with self.subTest(phase=phase, after=after):
                    self.setUp()
                    token = self.planned()['confirm']
                    with self.crash_at(phase, after):
                        with self.assertRaises(Crash):
                            self.run_rotation(confirm=token)
                        # The installer run records phase 4 itself (Rotation.identities).
                        expected = 'upgrade' if phase == 'identities' and after else phase
                        self.assertEqual(rotation.read_intent(self.state)['phase'], expected)
                        with self.assertRaisesRegex(rotation.Refused, 'must be resumed first'):
                            self.run_rotation(confirm=token)
                        self.assert_rotated(self.run_rotation(resume=True, confirm=token))
                    self.assert_no_sentinel()

    def swap_credentials(self, repository, actor=7, login='operator'):
        def swap(cluster):
            for name in rotation.CREDENTIALS:
                version = str(int(cluster['secrets'][name]['metadata']['resourceVersion']) + 1)
                cluster['secrets'][name] = secret(name, {'credential.json': credential(repository, actor, login)},
                                                  version=version)
        self.update(swap)

    def test_credentials_swapped_to_another_account_during_the_drain_are_refused(self):
        # The audit's reproduction: planned as account 7, both Secrets swapped
        # to account 8 (whose token github.com reports as 8) during the drain.
        token = self.planned()['confirm']
        original = rotation.PHASE_FUNCTIONS['drain']

        def drain_then_swap(adapter, intent, context):
            result = original(adapter, intent, context)
            self.swap_credentials(HOME, actor=8, login='other')
            self.accounts['/user'] = {'id': 8, 'login': 'other'}
            return result
        with patch.dict(rotation.PHASE_FUNCTIONS, {'drain': drain_then_swap}):
            with self.assertRaisesRegex(ValueError, 'not the account the rotation planned with'):
                self.run_rotation(confirm=token)
        cluster = self.cluster()
        for name in rotation.CREDENTIALS:
            stored = json.loads(base64.b64decode(cluster['secrets'][name]['data']['credential.json']))
            self.assertEqual(stored['repository'], HOME, 'a swapped credential was re-scoped')
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'credentials')

    def test_a_credential_replaced_by_the_same_account_during_the_drain_is_refused(self):
        token = self.planned()['confirm']
        original = rotation.PHASE_FUNCTIONS['drain']

        def drain_then_replace(adapter, intent, context):
            result = original(adapter, intent, context)
            self.swap_credentials(HOME)
            return result
        with patch.dict(rotation.PHASE_FUNCTIONS, {'drain': drain_then_replace}):
            with self.assertRaisesRegex(ValueError, 'replaced since the rotation'):
                self.run_rotation(confirm=token)

    def test_a_swap_between_the_plan_and_the_snapshot_is_refused(self):
        token = self.planned()['confirm']
        original = rotation.PHASE_FUNCTIONS['snapshot']

        def swap_then_snapshot(adapter, intent, context):
            self.swap_credentials(HOME, actor=8, login='other')
            return original(adapter, intent, context)
        with patch.dict(rotation.PHASE_FUNCTIONS, {'snapshot': swap_then_snapshot}):
            with self.assertRaisesRegex(rotation.Refused, 'credentials changed since the plan'):
                self.run_rotation(confirm=token)

    def test_resume_re_verifies_the_re_scoped_credentials(self):
        for repository in (HOME, TARGET):
            with self.subTest(repository=repository):
                self.setUp()
                token = self.planned()['confirm']
                with self.crash_at('identities', after=False):
                    with self.assertRaises(Crash):
                        self.run_rotation(confirm=token)
                self.assertIn('credentials', rotation.read_intent(self.state)['completed'])
                # Re-scoped back to the source (what credentials would do), or
                # replaced at the target: either way phase 3's "done" no longer holds.
                self.swap_credentials(repository)
                with self.assertRaisesRegex(rotation.Refused, 'changed since the rotation re-scoped them'):
                    self.run_rotation(resume=True, confirm=token)
                self.assertEqual(rotation.read_intent(self.state)['phase'], 'identities')
                self.assertEqual(self.installs, [], 'the installer ran on unverified credentials')

    def test_a_home_record_changed_before_validate_is_refused_on_resume(self):
        token = self.planned()['confirm']
        with self.crash_at('validate', after=False):
            with self.assertRaises(Crash):
                self.run_rotation(confirm=token)
        rotation.write_state(self.state / rotation.HOME, {'version': rotation.HOME_VERSION,
                                                          'repository': 'os-santiago/other'})
        with self.assertRaisesRegex(rotation.Refused, 'recorded home repository changed'):
            self.run_rotation(resume=True, confirm=token)

    def test_resume_after_the_installer_failed_between_phases_4_and_5(self):
        token = self.planned()['confirm']
        original = self.install

        def configured_then_crashed(document_path, digest):
            original(document_path, digest)
            raise Crash('after the identities, before the connection record')
        self.install = configured_then_crashed
        with self.assertRaises(Crash):
            self.run_rotation(adapter=self.adapter(install=configured_then_crashed), confirm=token)
        intent = rotation.read_intent(self.state)
        self.assertEqual(intent['phase'], 'upgrade', 'phase 4 was recorded by the installer run')
        self.install = original
        self.assert_rotated(self.run_rotation(resume=True, confirm=token))
        self.assertEqual(len(self.installs), 2)

    def test_resume_after_the_installer_failed_before_the_identities(self):
        token = self.planned()['confirm']
        self.install_failure = rotation.Refused('./install.sh local failed under the rotation (exit 1)')
        with self.assertRaisesRegex(rotation.Refused, 'failed under the rotation'):
            self.run_rotation(confirm=token)
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'identities')
        self.assert_rotated(self.run_rotation(resume=True, confirm=token))

    def test_a_crash_in_the_drain_after_pausing_resumes_intake_at_the_end(self):
        token = self.planned()['confirm']

        def drain_then_crash(*args, **kwargs):
            repository_drain.drain(*args, **kwargs)
            raise Crash('after pausing')
        with self.assertRaises(Crash):
            self.run_rotation(confirm=token, context={'drain': drain_then_crash})
        self.assertTrue(self.cluster()['release']['runtime']['intakePaused'])
        result = self.run_rotation(resume=True, confirm=token)
        self.assert_rotated(result)
        self.assertTrue(result['intakeResumed'])


SECOND = 'os-santiago/ai-sdlc-eval-go-20261222b'


class RestoreTests(RotationHarness):
    """rotate --restore (issue #1644): A -> B -> A returns to the recorded home
    binding byte for byte, and disconnects the departing repository."""

    def home_binding(self):
        cluster = self.cluster()
        policy_json = cluster['configmaps']['ai-sdlc-authority']['data']['policy.json']
        intake = cluster['configmaps']['ai-sdlc-intake']['data']['config.json']
        project = cluster['release']['project']['manifestJSON']
        return {'policy': text_sha(policy_json), 'intake': text_sha(intake),
                'configMap': rotation.project_config_name(text_sha(project))}

    def restore_plan(self, **kwargs):
        return self.run_rotation(target=None, manifest=None, restore=True, show_plan=True, **kwargs)

    def restored(self, **kwargs):
        token = self.restore_plan()['confirm']
        return self.run_rotation(target=None, manifest=None, restore=True, confirm=token, **kwargs)

    def assert_restore_refused(self, pattern):
        before = self.cluster()
        with self.assertRaisesRegex(rotation.Refused, pattern):
            self.restored()
        after = self.cluster()
        for document in (before, after):
            document['log'] = []
        self.assertEqual(after, before, 'a refused restore changed the cluster')
        self.assertIsNone(rotation.read_intent(self.state), 'a refused restore left an intent')

    def assert_home_restored(self, home, result):
        self.assertEqual(self.home_binding(), home, 'policy sha, intake digest and project ConfigMap name are back')
        cluster = self.cluster()
        live = json.loads(cluster['configmaps']['ai-sdlc-authority']['data']['policy.json'])
        self.assertEqual(live['repository'], HOME)
        self.assertEqual(cluster['configmaps']['ai-sdlc-authority']['metadata']['annotations'][rotation.SERVED_ANNOTATION],
                         HOME)
        self.assertIs(cluster['release']['runtime']['intakePaused'], False, 'intake resumed')
        for name in rotation.CREDENTIALS:
            stored = json.loads(base64.b64decode(cluster['secrets'][name]['data']['credential.json']))
            self.assertEqual((stored['repository'], stored['actorID']), (HOME, 7))
        self.assertEqual(result['target'], HOME)
        self.assertEqual(result['restored'], {'policySHA256': home['policy'], 'intakeSHA256': home['intake'],
                                              'projectConfigMap': home['configMap']})
        self.assertEqual(result['home'], {'intakeCursor': 'resumed', 'strandingsCleared': True})
        self.assertEqual(rotation.served_repository(self.state), HOME)
        self.assertIsNone(rotation.read_intent(self.state))

    def test_a_to_b_to_a_restores_the_home_binding_and_ends_b(self):
        home = self.home_binding()
        self.assert_rotated(self.confirmed())
        self.assertEqual(rotation.served_repository(self.state), TARGET)
        self.assertNotEqual(self.home_binding(), home)
        self.update(lambda c: c['database'].setdefault('work', {}).update(
            {TARGET: {'workItems': 2, 'executions': 1, 'strandings': 1, 'staleIntents': 0}}))
        plan = self.restore_plan()['plan']
        self.assertEqual(plan['phases'], list(rotation.PHASES))
        self.assertEqual((plan['source']['repository'], plan['target'], plan['restore']['projectConfigMap']),
                         (TARGET, HOME, home['configMap']))
        result = self.restored()
        self.assert_home_restored(home, result)
        # B's work is terminal and its disconnect recorded after A's connection.
        self.assertEqual(result['disconnected'], {'repository': TARGET, 'workItems': 2, 'executions': 1, 'strandings': 1,
                                                  'staleIntents': 0})
        database = self.cluster()['database']
        self.assertEqual(database['terminal'], [TARGET])
        self.assertEqual([(row['repository'], row['state']) for row in database['connections']],
                         [(TARGET, 'connected'), (HOME, 'connected'), (TARGET, 'disconnected')])
        self.assert_no_sentinel()

    def test_the_home_binding_survives_a_second_round_trip(self):
        home = self.home_binding()
        self.confirmed()
        self.restored()
        self.confirmed()
        self.assert_home_restored(home, self.restored())

    def test_rotating_between_evaluation_repositories_disconnects_the_departing_one(self):
        self.confirmed()
        self.push[SECOND] = True
        second = self.root / 'go-b.project.json'
        second.write_text(json.dumps(eval_repos.fill(eval_repos.load_template('go'), SECOND)))
        result = self.confirmed(target=SECOND, manifest=second)
        self.assertEqual(result['disconnected']['repository'], TARGET)
        home = self.home_binding()
        self.assertNotEqual(home['policy'], text_sha(json.dumps(policy(HOME), sort_keys=True)))
        result = self.restored()
        self.assertEqual(result['disconnected']['repository'], SECOND)
        self.assertEqual(self.cluster()['database']['terminal'], [TARGET, SECOND])

    def test_the_restore_plan_is_deterministic_and_read_only(self):
        self.confirmed()
        before = self.cluster()
        first, second = self.restore_plan(), self.restore_plan()
        self.assertEqual(json.dumps(first, sort_keys=True), json.dumps(second, sort_keys=True))
        after = self.cluster()
        self.assertEqual({k: v for k, v in after.items() if k != 'log'}, {k: v for k, v in before.items() if k != 'log'})
        self.assertFalse(rotation.restore_manifest_path(self.state, HOME).exists(), 'the plan writes no manifest')

    # --- refusals in the plan ----------------------------------------------------

    def test_restore_while_serving_home(self):
        self.assert_restore_refused('already serves ' + HOME)

    def test_restore_without_a_recorded_binding(self):
        self.update(lambda c: c['configmaps']['ai-sdlc-authority']['data'].update(
            {'policy.json': json.dumps(policy(TARGET), sort_keys=True)}))
        rotation.write_state(self.state / rotation.HOME, {'version': rotation.HOME_VERSION, 'repository': HOME})
        self.assert_restore_refused('No recorded binding of the home repository')

    def test_a_tampered_binding(self):
        self.confirmed()
        path = rotation.binding_path(self.state, HOME)
        binding = rotation.read_state(path)
        binding['intake']['configJSON'] = intake_config(HOME).replace('main', 'trunk')
        rotation.write_state(path, binding)
        self.assert_restore_refused('does not match the rotation that recorded it')

    def test_an_incomplete_binding(self):
        self.confirmed()
        path = rotation.binding_path(self.state, HOME)
        binding = rotation.read_state(path)
        binding['project'] = {'manifestSHA256': '', 'manifestJSON': ''}
        rotation.write_state(path, binding)
        # Re-point the archived intent at the edited binding: only the
        # completeness check is left to refuse it.
        for record in (self.state / rotation.HISTORY).glob('*.json'):
            intent = rotation.read_state(record)
            intent['completed']['snapshot']['sha256'] = rotation.digest(binding)
            rotation.write_state(record, intent)
        self.assert_restore_refused('incomplete; it cannot be restored byte for byte')

    def test_another_configuration(self):
        self.confirmed()
        self.config = local_home(autonomy='review-only')
        self.assert_restore_refused('configuration and installer arguments the installation left home with')

    def test_other_installer_arguments(self):
        self.confirmed()
        with self.assertRaisesRegex(rotation.Refused, 'configuration and installer arguments'):
            self.run_rotation(adapter=self.adapter(extra=('--timeout', '5m')), target=None, manifest=None, restore=True,
                              show_plan=True)

    def test_other_keys(self):
        self.confirmed()

        def rekey(cluster):
            live = json.loads(cluster['configmaps']['ai-sdlc-authority']['data']['policy.json'])
            live['keys'] = list(reversed(live['keys'])) if isinstance(live['keys'], list) else dict(live['keys'], extra='x')
            cluster['configmaps']['ai-sdlc-authority']['data']['policy.json'] = json.dumps(live, sort_keys=True)
        self.update(rekey)
        self.assert_restore_refused(r'installed keys differ from the recorded home binding')

    def test_another_intake_prediction(self):
        self.confirmed()
        original = install.intake_config_json
        with patch.object(install, 'intake_config_json', lambda repository_, actor: original(repository_, actor)[:-1] + ' }'):
            self.assert_restore_refused('would not reproduce the home intake configuration')

    def test_restore_takes_no_target_or_manifest(self):
        self.confirmed()
        for kwargs in ({'target': HOME, 'manifest': None}, {'target': None, 'manifest': HOME_MANIFEST},
                       {'target': HOME, 'manifest': HOME_MANIFEST}):
            with self.subTest(**{k: str(v) for k, v in kwargs.items()}):
                with self.assertRaisesRegex(rotation.Refused, '--restore takes no --to and no --project-manifest'):
                    self.run_rotation(restore=True, show_plan=True, **kwargs)

    def test_the_front_door_combinations(self):
        parser = __import__('argparse').ArgumentParser()
        rotation.add_arguments(parser)
        with contextlib.redirect_stderr(io.StringIO()):
            for argv in ([], ['--to', TARGET, '--restore']):
                with self.subTest(argv=argv), self.assertRaises(SystemExit):
                    parser.parse_args(argv)
        with self.assertRaisesRegex(rotation.Refused, '--restore takes no --project-manifest'):
            rotation.run_from_args(self.adapter(), parser.parse_args(['--restore', '--project-manifest', 'x.json']))
        with self.assertRaisesRegex(rotation.Refused, '--to needs --project-manifest'):
            rotation.run_from_args(self.adapter(), parser.parse_args(['--to', TARGET]))

    def test_a_resume_must_keep_the_restore(self):
        self.confirmed()
        token = self.restore_plan()['confirm']
        with ResumeTests.crash_at(self, 'drain', False):
            with self.assertRaises(Crash):
                self.run_rotation(target=None, manifest=None, restore=True, confirm=token)
        for kwargs in ({}, {'target': HOME, 'manifest': rotation.restore_manifest_path(self.state, HOME)}):
            # A plain --to home naming the restore's own manifest is not the restore.
            with self.subTest(**{k: str(v) for k, v in kwargs.items()}), \
                    self.assertRaisesRegex(rotation.Refused, 'same inputs as its plan'):
                self.run_rotation(resume=True, confirm=token, **kwargs)
        self.assertEqual(self.run_rotation(target=None, manifest=None, restore=True, resume=True, confirm=token)['target'],
                         HOME)

    def test_a_binding_changed_during_the_restore_is_refused(self):
        self.confirmed()
        token = self.restore_plan()['confirm']
        with ResumeTests.crash_at(self, 'drain', False), self.assertRaises(Crash):
            self.run_rotation(target=None, manifest=None, restore=True, confirm=token)
        path = rotation.binding_path(self.state, HOME)
        binding = rotation.read_state(path)
        binding['release']['intakePaused'] = True
        rotation.write_state(path, binding)
        with self.assertRaisesRegex(rotation.Refused, 'recorded home binding changed since the plan'):
            self.run_rotation(target=None, manifest=None, restore=True, resume=True, confirm=token)
        self.assertEqual(json.loads(self.cluster()['configmaps']['ai-sdlc-authority']['data']['policy.json'])['repository'],
                         TARGET, 'nothing was upgraded')

    # --- refusals before Helm (phase 4) ------------------------------------------

    def assert_refused_before_helm(self, pattern):
        self.confirmed()
        away = self.cluster()['configmaps']
        with self.assertRaisesRegex(rotation.Refused, pattern):
            self.restored()
        self.assertEqual(self.cluster()['configmaps'], away, 'nothing was upgraded')
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'identities' if 'policy' in pattern else 'upgrade')

    def test_a_policy_that_is_not_byte_identical_is_refused_before_helm(self):
        self.policy_json = lambda policy_: json.dumps(policy_, sort_keys=True, indent=1)
        self.assert_refused_before_helm('restored authority policy is not byte-identical')

    def test_an_intake_configuration_that_is_not_byte_identical_is_refused_before_helm(self):
        self.intake_json = lambda repository_: intake_config(repository_) + '\n'
        self.assert_refused_before_helm('restored intake configuration is not byte-identical')

    def test_a_project_manifest_that_is_not_byte_identical_is_refused_before_helm(self):
        # Another compiled manifest changes the policy's projectSHA256 first.
        self.compile = lambda manifest: json.dumps(manifest, sort_keys=True)
        self.assert_refused_before_helm('restored authority policy is not byte-identical')

    def test_release_values_that_differ_from_the_policy_are_refused_before_helm(self):
        # Defence in depth: the policy is the recorded one, the values not.
        def tamper(values):
            values['project']['manifestJSON'] = values['project']['manifestJSON'] + ' '
        self.tamper_values = tamper
        self.assert_refused_before_helm('restored project manifest is not byte-identical')

    def test_the_release_check_rejects_missing_values(self):
        self.confirmed()
        token = self.restore_plan()['confirm']
        seen = {}

        def capture(document_path, digest):
            seen['gate'] = rotation.Rotation(self.state, rotation.read_intent(self.state))
            raise Crash('installer')
        with self.assertRaises(Crash):
            self.run_rotation(adapter=self.adapter(install=capture), target=None, manifest=None, restore=True,
                              confirm=token)
        for values in ({}, {'intake': {'configJSON': None}, 'project': {'manifestJSON': HOME_MANIFEST_JSON}},
                       {'intake': {'configJSON': intake_config(HOME)}}):
            with self.subTest(values=values), self.assertRaisesRegex(rotation.Refused, 'not byte-identical'):
                seen['gate'].release(values)
        values = {'intake': {'configJSON': intake_config(HOME)}, 'project': {'manifestJSON': HOME_MANIFEST_JSON}}
        seen['gate'].release(values)
        self.assertIs(values['runtime']['intakePaused'], True)

    # --- the verify phase ----------------------------------------------------------

    def test_a_runtime_that_does_not_serve_the_binding_is_refused(self):
        self.confirmed()
        original = rotation.PHASE_FUNCTIONS['verify']

        def drifted(adapter, intent, context):
            self.update(lambda c: c['configmaps']['ai-sdlc-intake']['data'].update({'config.json': intake_config(SECOND)}))
            return original(adapter, intent, context)
        with patch.dict(rotation.PHASE_FUNCTIONS, {'verify': drifted}), \
                self.assertRaisesRegex(rotation.Refused, 'does not serve the recorded home binding byte for byte'):
            self.restored()

    def test_a_missing_project_config_map_is_refused(self):
        self.confirmed()
        original = rotation.PHASE_FUNCTIONS['verify']
        name = self.home_binding()['configMap']

        def gone(adapter, intent, context):
            self.update(lambda c: c['configmaps'].pop(intent['plan']['restore']['projectConfigMap']))
            return original(adapter, intent, context)
        with patch.dict(rotation.PHASE_FUNCTIONS, {'verify': gone}), \
                self.assertRaisesRegex(rotation.Refused, 'does not serve the recorded home binding'):
            self.restored()
        self.assertTrue(name)

    def test_a_missing_home_cursor_is_refused_in_the_plan(self):
        self.confirmed()
        self.update(lambda c: c['database'].update(cursors={}))
        self.assert_restore_refused('intake cursor for the restored configuration is missing')

    def test_a_cursor_lost_during_the_restore_keeps_intake_paused(self):
        # Checked again before intake resumes: a rescan from the start could
        # admit old issues again.
        self.confirmed()
        original = rotation.PHASE_FUNCTIONS['verify']

        def lost(adapter, intent, context):
            self.update(lambda c: c['database'].update(cursors={}))
            return original(adapter, intent, context)
        with patch.dict(rotation.PHASE_FUNCTIONS, {'verify': lost}), \
                self.assertRaisesRegex(rotation.Refused, 'intake cursor for the restored configuration is missing'):
            self.restored()
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'verify')
        self.assertIs(self.cluster()['release']['runtime']['intakePaused'], True, 'intake stays paused')
        self.assertEqual(json.loads(self.cluster()['configmaps']['ai-sdlc-authority']['data']['policy.json'])['repository'],
                         HOME)

    def test_configuration_strandings_must_clear(self):
        self.confirmed()
        # The cursor checks of the two plans (--plan, --confirm) and before
        # intake resumes read the first three observations; verify then
        # polls the rest.
        self.update(lambda c: c['database'].update(stranded={HOME: [{}, {}, {}, {'authority': 2, 'retried': 1}, {'intake': 1},
                                                                   {'retried': 4}]}))
        sleeps, now = [], [0]
        context = {'sleep': lambda seconds: (sleeps.append(seconds), now.__setitem__(0, now[0] + seconds)),
                   'clock': lambda: now[0]}
        result = self.restored(context=context)
        self.assertEqual(result['home'], {'intakeCursor': 'resumed', 'strandingsCleared': True})
        self.assertEqual(sleeps, [rotation.STRANDING_POLL_SECONDS] * 2, 'a retried stranding is not a configuration one')

    def test_strandings_that_do_not_clear_stop_the_restore_resumably(self):
        self.confirmed()
        self.update(lambda c: c['database'].update(stranded={HOME: [{'authority': 2}]}))
        now = [0]
        context = {'sleep': lambda seconds: now.__setitem__(0, now[0] + seconds), 'clock': lambda: now[0],
                   'strandingSeconds': 30}
        with self.assertRaisesRegex(rotation.Refused, r'still has stranded publications after the restore \(authority 2\)'):
            self.restored(context=context)
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'verify')
        self.update(lambda c: c['database'].update(stranded={HOME: [{}]}))
        token = rotation.read_intent(self.state)['planDigest']
        result = self.run_rotation(target=None, manifest=None, restore=True, resume=True, confirm=token)
        self.assertEqual(result['home'], {'intakeCursor': 'resumed', 'strandingsCleared': True})

    # --- the disconnect phase --------------------------------------------------------

    def test_a_departing_repository_still_served_is_not_disconnected(self):
        self.confirmed()
        self.update(lambda c: c['database'].update(dropConnections=True))
        with self.assertRaisesRegex(rotation.Refused, 'still the one the installation serves'):
            self.restored()
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'disconnect')
        self.assertNotIn('terminal', self.cluster()['database'])

    def test_work_in_flight_again_stops_the_disconnect_resumably(self):
        self.confirmed()
        original = rotation.PHASE_FUNCTIONS['disconnect']
        busy = {'done': False}

        def busy_again(adapter, intent, context):
            if not busy['done']:
                busy['done'] = True
                self.update(lambda c: c['database']['busy'].update({TARGET: {'executions': 1}}))
            return original(adapter, intent, context)
        token = self.restore_plan()['confirm']
        with patch.dict(rotation.PHASE_FUNCTIONS, {'disconnect': busy_again}):
            with self.assertRaisesRegex(rotation.Refused, 'work in flight again'):
                self.run_rotation(target=None, manifest=None, restore=True, confirm=token)
            self.update(lambda c: c['database']['busy'].pop(TARGET))
            result = self.run_rotation(target=None, manifest=None, restore=True, resume=True, confirm=token)
        self.assertEqual(result['disconnected']['repository'], TARGET)

    def test_a_disconnect_report_of_another_repository_is_refused(self):
        self.confirmed()
        original = rotation.migrator

        def lying(adapter, operation, payload):
            report = original(adapter, operation, payload)
            return dict(report, repository=SECOND) if operation == 'disconnect-repository' else report
        with patch.object(rotation, 'migrator', lying), \
                self.assertRaisesRegex(rotation.Refused, 'disconnect was not recorded'):
            self.restored()

    def test_a_departing_binding_changed_since_the_snapshot_is_refused(self):
        self.confirmed()
        original = rotation.PHASE_FUNCTIONS['disconnect']

        def tampered(adapter, intent, context):
            path = Path(intent['completed']['snapshot']['path'])
            binding = rotation.read_state(path)
            binding['intake']['configJSON'] = intake_config(SECOND)
            rotation.write_state(path, binding)
            return original(adapter, intent, context)
        with patch.dict(rotation.PHASE_FUNCTIONS, {'disconnect': tampered}), \
                self.assertRaisesRegex(rotation.Refused, 'recorded binding changed since phase 1'):
            self.restored()

    def test_the_home_repository_is_never_disconnected(self):
        intent = {'plan': {'source': {'repository': HOME}, 'home': HOME}}
        with self.assertRaisesRegex(rotation.Refused, 'home repository is never disconnected'):
            rotation.phase_disconnect(self.adapter(), intent, {})

    def test_resume_after_a_crash_at_each_restore_phase(self):
        for phase in rotation.PHASES:
            if phase == 'upgrade':
                continue
            for after in (False, True):
                with self.subTest(phase=phase, after=after):
                    self.setUp()
                    home = self.home_binding()
                    self.confirmed()
                    token = self.restore_plan()['confirm']
                    with ResumeTests.crash_at(self, phase, after):
                        with self.assertRaises(Crash):
                            self.run_rotation(target=None, manifest=None, restore=True, confirm=token)
                        result = self.run_rotation(target=None, manifest=None, restore=True, resume=True, confirm=token)
                    self.assert_home_restored(home, result)
                    # A disconnect re-run on resume ends nothing more (idempotent).
                    self.assertEqual(set(self.cluster()['database']['terminal']), {TARGET})
                    self.assert_no_sentinel()

    # --- status and the early refusal ------------------------------------------------

    def test_status_shows_the_bound_repository_and_its_history(self):
        status = rotation.repository_status(self.adapter())
        self.assertEqual((status['served'], status['home'], status['rotations'], status['interrupted']),
                         (HOME, None, [], None))
        self.assertEqual(status['intakeCursor'], {'present': True, 'hasWatermark': True})
        self.confirmed()
        self.restored()
        status = rotation.repository_status(self.adapter())
        self.assertEqual(status['version'], rotation.STATUS_VERSION)
        self.assertEqual((status['served'], status['home'], status['servedAnnotation']), (HOME, HOME, HOME))
        self.assertEqual([(r['source'], r['target'], r['restore'], r['disconnected']) for r in status['rotations']],
                         [(HOME, TARGET, False, None), (TARGET, HOME, True, TARGET)])
        self.assertTrue(all(r['startedAt'] and r['finishedAt'] for r in status['rotations']))
        self.assertEqual([(c['repository'], c['state']) for c in status['connections']],
                         [(TARGET, 'disconnected'), (HOME, 'connected'), (TARGET, 'connected')])
        self.assertEqual(status['policySHA256'], self.home_binding()['policy'])
        self.assertEqual(rotation.binding_summary(self.state, HOME)['rotations'], status['rotations'])
        self.assert_no_sentinel()

    def test_status_reports_an_interrupted_rotation(self):
        token = self.planned()['confirm']
        with ResumeTests.crash_at(self, 'drain', False), self.assertRaises(Crash):
            self.run_rotation(confirm=token)
        summary = rotation.binding_summary(self.state)
        self.assertEqual(summary['interrupted'], {'planDigest': token, 'phase': 'drain', 'source': HOME, 'target': TARGET,
                                                  'restore': False})

    def test_an_installer_run_for_another_repository_is_refused_early(self):
        self.confirmed()
        with self.assertRaisesRegex(rotation.Refused, r'serves ' + TARGET + r' .*not ' + HOME
                                    + r'; return home with \./install\.sh repository rotate --restore'):
            rotation.refuse_other_repository(self.state, HOME)
        with self.assertRaisesRegex(rotation.Refused, r'rotate it with \./install\.sh repository rotate'):
            rotation.refuse_other_repository(self.state, SECOND)
        rotation.refuse_other_repository(self.state, TARGET)
        rotation.refuse_other_repository(self.state, None)
        with contextlib.ExitStack() as stack, self.assertRaisesRegex(rotation.Refused, 'return home'):
            rotation.local_gate(self.state, SimpleNamespace(command='local', repository=HOME), stack)
        self.restored()
        rotation.refuse_other_repository(self.state, HOME)

    def test_a_recreated_cluster_ignores_the_served_record(self):
        # The eval kit's recreate deletes the cluster and its ownership
        # record; the served record of the old cluster must not lock the
        # home repository out of the new one.
        self.confirmed()
        self.assertEqual(rotation.served_repository(self.state), TARGET)
        (self.state / 'ownership.json').unlink()
        stderr = io.StringIO()
        with contextlib.redirect_stderr(stderr):
            rotation.refuse_other_repository(self.state, HOME)
            with contextlib.ExitStack() as stack:
                rotation.local_gate(self.state, SimpleNamespace(command='local', repository=HOME), stack)
        self.assertIn('ignoring the served repository record of a previous cluster (UID ' + UID, stderr.getvalue())
        self.assertIsNone(rotation.served_repository(self.state))
        # The recreated cluster's own ownership record (another UID).
        (self.state / 'ownership.json').write_text(json.dumps({'cluster': 'rot', 'provider': 'podman',
                                                               'clusterUID': 'cluster-uid-2'}))
        with contextlib.redirect_stderr(io.StringIO()):
            rotation.refuse_other_repository(self.state, HOME)
        self.assertIsNone(rotation.served_repository(self.state))
        # The same cluster again: the record applies.
        (self.state / 'ownership.json').write_text(json.dumps({'cluster': 'rot', 'provider': 'podman', 'clusterUID': UID}))
        with self.assertRaisesRegex(rotation.Refused, 'return home'):
            rotation.refuse_other_repository(self.state, HOME)
        record = rotation.read_state(self.state / rotation.SERVED)
        self.assertEqual(record['clusterUID'], UID)

    def test_an_openshift_ownership_record_binds_the_served_record(self):
        import openshift_install
        self.assertEqual(rotation.OWNERSHIP_MARKERS, ('ownership.json', openshift_install.MARKER))
        self.confirmed()
        (self.state / 'ownership.json').unlink()
        (self.state / openshift_install.MARKER).write_text(json.dumps({'clusterUID': UID}))
        self.assertEqual(rotation.served_repository(self.state), TARGET)

    def resume_pre_1644_intent(self, shape):
        # An intent written by #1643 interrupted before verify of an
        # eval -> eval rotation still disconnects.
        self.confirmed()
        self.push[SECOND] = True
        second = self.root / 'go-b.project.json'
        second.write_text(json.dumps(eval_repos.fill(eval_repos.load_template('go'), SECOND)))
        token = self.planned(target=SECOND, manifest=second)['confirm']
        with ResumeTests.crash_at(self, 'disconnect', False), self.assertRaises(Crash):
            self.run_rotation(target=SECOND, manifest=second, confirm=token)
        intent = rotation.read_intent(self.state)
        shape(intent['plan'])
        intent['phase'] = 'verify'
        old, intent['planDigest'] = intent['planDigest'], rotation.digest(intent['plan'])
        rotation.write_state(self.state / rotation.INTENT, intent)
        # (Re-digesting the edited plan: the annotation phase 5 wrote names it.)
        annotations = self.cluster()['configmaps']['ai-sdlc-authority']['metadata']['annotations']
        self.assertEqual(annotations[rotation.ROTATION_ANNOTATION], old)
        self.update(lambda c: c['configmaps']['ai-sdlc-authority']['metadata']['annotations'].update(
            {rotation.ROTATION_ANNOTATION: intent['planDigest']}))
        result = self.run_rotation(target=SECOND, manifest=second, resume=True, confirm=intent['planDigest'])
        self.assertEqual(result['disconnected']['repository'], TARGET)
        self.assertEqual(result['target'], SECOND)

    def test_a_pre_1644_intent_without_phases_resumes_with_the_disconnect(self):
        self.resume_pre_1644_intent(lambda plan: (plan.pop('phases'), plan.pop('restore')))

    def test_a_1678_intent_naming_its_seven_phases_resumes_with_the_disconnect(self):
        # The exact shape #1678's plan() wrote: 'phases': list(PHASES) with
        # the seven pre-#1644 phases (equal to FROM_HOME_PHASES), no restore.
        def shape(plan):
            plan.pop('restore')
            plan['phases'] = ['validate', 'snapshot', 'drain', 'credentials', 'identities', 'upgrade', 'verify']
        self.resume_pre_1644_intent(shape)

    def test_pre_1644_plans_are_recognized_only_where_they_lack_the_disconnect(self):
        seven = list(rotation.PRE_1644_PHASES)
        self.assertEqual(tuple(seven), rotation.FROM_HOME_PHASES)
        away = {'home': HOME, 'source': {'repository': TARGET}}
        at_home = {'home': HOME, 'source': {'repository': HOME}}
        self.assertTrue(rotation.pre_1644_plan(dict(away, phases=seven)))
        self.assertTrue(rotation.pre_1644_plan(dict(away)))
        self.assertTrue(rotation.pre_1644_plan(dict(at_home)))
        self.assertEqual(rotation.intent_phases({'plan': dict(away, phases=seven)}), rotation.PHASES)
        self.assertEqual(rotation.intent_phases({'plan': dict(at_home, phases=seven)}), rotation.FROM_HOME_PHASES)
        # A current plan from home, a current eval plan and a restore keep their phases.
        self.assertFalse(rotation.pre_1644_plan(dict(at_home, phases=seven, restore=None)))
        self.assertFalse(rotation.pre_1644_plan(dict(away, phases=list(rotation.PHASES), restore=None)))
        self.assertFalse(rotation.pre_1644_plan(dict(away, phases=seven, restore={'home': HOME})))
        self.assertEqual(rotation.intent_phases({'plan': dict(away, phases=seven, restore={'home': HOME})}),
                         rotation.FROM_HOME_PHASES)
        with self.assertRaisesRegex(rotation.Refused, 'Unsupported rotation intent'):
            rotation.intent_phases({'plan': dict(away, restore={'home': HOME})})

    def test_a_rotation_and_an_evaluation_run_exclude_each_other(self):
        import kit
        plan = {'stateRoot': str(self.state.parent), 'config': {'cluster': {'name': self.state.name}}}
        with kit.ClusterLock(plan):
            self.assert_refused(r'An evaluation run \(\./install\.sh eval\) of this cluster is running')
        with rotation.evaluation_exclusion(self.state), self.assertRaisesRegex(kit.KitError, 'another evaluation holds'):
            with kit.ClusterLock(plan):
                pass
        self.assertEqual(rotation.EVALUATION_LOCK, Path(kit.ClusterLock(plan).path).name)
        # The installer run the kit starts (WRITES) does not take it.
        with kit.ClusterLock(plan), contextlib.ExitStack() as stack:
            rotation.local_gate(self.state, SimpleNamespace(command='local', repository=HOME), stack)

    def test_a_cursor_lost_after_intake_resumed_pauses_it_again(self):
        self.confirmed()
        original = rotation.inspect_binding
        calls = {'verify': False, 'n': 0}

        def lossy(adapter, repository_, intake_json):
            if calls['verify']:
                calls['n'] += 1
                if calls['n'] == 2:  # after the pre-resume check, once intake runs
                    self.update(lambda c: c['database'].update(cursors={}))
            return original(adapter, repository_, intake_json)
        verify = rotation.PHASE_FUNCTIONS['verify']

        def flagged(adapter, intent, context):
            calls['verify'] = True
            return verify(adapter, intent, context)
        with patch.object(rotation, 'inspect_binding', lossy), patch.dict(rotation.PHASE_FUNCTIONS, {'verify': flagged}), \
                self.assertRaisesRegex(rotation.Refused, 'intake stays paused'):
            self.restored()
        self.assertIs(self.cluster()['release']['runtime']['intakePaused'], True, 'paused again')
        token = rotation.read_intent(self.state)['planDigest']
        # A crash between resuming intake and pausing it again: the resumed
        # verify's first check pauses it.
        self.update(lambda c: c['release']['runtime'].update(intakePaused=False))
        with self.assertRaisesRegex(rotation.Refused, 'intake stays paused'):
            self.run_rotation(target=None, manifest=None, restore=True, resume=True, confirm=token)
        self.assertIs(self.cluster()['release']['runtime']['intakePaused'], True)
        self.update(lambda c: c['database'].update(cursors={HOME: [rotation.text_digest(intake_config(HOME))]}))
        result = self.run_rotation(target=None, manifest=None, restore=True, resume=True, confirm=token)
        self.assertIs(self.cluster()['release']['runtime']['intakePaused'], False)
        self.assertEqual(result['home'], {'intakeCursor': 'resumed', 'strandingsCleared': True})

    def test_a_manifest_too_large_for_the_state_copy_is_refused_in_the_plan(self):
        compact = len(self.manifest.read_bytes())
        rendered = len(json.dumps(json.loads(self.manifest.read_text()), sort_keys=True, indent=2).encode()) + 1
        self.assertLess(compact + 10, rendered + 64)
        import project_install
        with patch.object(project_install, 'MAX_BYTES', compact + 10):
            self.assert_refused('too large for the installer state copy')

    def test_an_invalid_served_record_is_refused(self):
        for record in ({'version': 'x', 'repository': HOME},
                       # Unbound to a cluster (no clusterUID): refused, never trusted.
                       {'version': rotation.SERVED_VERSION, 'repository': TARGET, 'planDigest': 'a' * 64},
                       {'version': rotation.SERVED_VERSION, 'repository': TARGET, 'planDigest': 'a' * 64,
                        'clusterUID': 7}):
            with self.subTest(record=record):
                rotation.write_state(self.state / rotation.SERVED, record)
                with self.assertRaisesRegex(rotation.Refused, 'Invalid served repository record'):
                    rotation.refuse_other_repository(self.state, HOME)


class CredentialRescopeTests(RotationHarness):
    def intent(self, phase='credentials'):
        return {'phase': phase, 'plan': {'source': {'repository': HOME}, 'target': TARGET}}

    def test_rescope_refuses_outside_the_credentials_phase(self):
        api = rotation.secrets_api(self.adapter())
        for intent in (self.intent('drain'), {'phase': 'credentials', 'plan': {'source': {'repository': HOME}, 'target': HOME}},
                       {'phase': 'credentials', 'plan': {'source': {'repository': 'os-santiago/other'}, 'target': TARGET}}, None):
            with self.subTest(intent=intent):
                with self.assertRaisesRegex(ValueError, 'only by the rotation'):
                    github_client.rescope(api, KUBECTL, UID, 'ai-sdlc-github-client', HOME, TARGET, intent, ACCOUNT, '10')

    def test_rescope_keeps_the_token_and_checks_the_account(self):
        api = rotation.secrets_api(self.adapter())
        result = github_client.rescope(api, KUBECTL, UID, 'ai-sdlc-github-client', HOME, TARGET, self.intent(), ACCOUNT, '10')
        self.assertEqual(result, {'name': 'ai-sdlc-github-client', 'repository': TARGET, 'actorID': 7, 'rescoped': True})
        again = github_client.rescope(api, KUBECTL, UID, 'ai-sdlc-github-client', HOME, TARGET, self.intent(), ACCOUNT, '10')
        self.assertFalse(again['rescoped'])
        self.accounts['/user'] = {'id': 9, 'login': 'other'}
        with self.assertRaisesRegex(ValueError, 'account of the installed credential changed'):
            github_client.rescope(api, KUBECTL, UID, 'ai-sdlc-publication-client', HOME, TARGET, self.intent(), ACCOUNT, '10')

    def test_rescope_refuses_a_credential_of_a_third_repository(self):
        self.update(lambda c: c['secrets'].update({'ai-sdlc-github-client': secret(
            'ai-sdlc-github-client', {'credential.json': credential('os-santiago/other')})}))
        with self.assertRaisesRegex(ValueError, 'neither repository'):
            github_client.rescope(rotation.secrets_api(self.adapter()), KUBECTL, UID, 'ai-sdlc-github-client', HOME, TARGET,
                                  self.intent(), ACCOUNT, '10')

    def test_rescope_refuses_an_account_other_than_the_planned_one(self):
        api = rotation.secrets_api(self.adapter())
        with self.assertRaisesRegex(ValueError, 'not the account the rotation planned with'):
            github_client.rescope(api, KUBECTL, UID, 'ai-sdlc-github-client', HOME, TARGET, self.intent(), (8, 'other'), '10')

    def test_rescope_refuses_a_secret_replaced_since_the_snapshot(self):
        api = rotation.secrets_api(self.adapter())
        with self.assertRaisesRegex(ValueError, 'replaced since the rotation'):
            github_client.rescope(api, KUBECTL, UID, 'ai-sdlc-github-client', HOME, TARGET, self.intent(), ACCOUNT, '9')

    def test_only_the_rotation_calls_rescope(self):
        import ast
        callers = []
        for path in Path(__file__).resolve().parent.glob('*.py'):
            if path.name.startswith('test_'):
                continue
            for node in ast.walk(ast.parse(path.read_text())):
                if isinstance(node, ast.Call) and getattr(node.func, 'attr', getattr(node.func, 'id', None)) == 'rescope':
                    callers.append(path.name)
        # The audited repository commands only: rotate, and connect (#1757
        # S7c: to the target, and back to the parked repository on recovery).
        self.assertEqual(sorted(set(callers)), ['install_repository_connect.py', 'install_repository_rotate.py'])

    def test_the_normal_path_still_refuses_another_repository(self):
        api = rotation.secrets_api(self.adapter())
        with self.assertRaisesRegex(ValueError, 'scope or mode differs'):
            github_client.configure(api, KUBECTL, UID, TARGET)


class MergeReceiptTests(unittest.TestCase):
    def test_a_scoped_receipt_is_created_only_by_the_rotation(self):
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory)
            legacy = state / 'merge-protection.json'
            self.assertEqual(github_merge_install.receipt_path(state, HOME), legacy)
            legacy.write_text(json.dumps({'repository': HOME}))
            self.assertEqual(github_merge_install.receipt_path(state, HOME), legacy)
            # Without a rotation, another repository meets the original receipt (refused later).
            self.assertEqual(github_merge_install.receipt_path(state, TARGET), legacy)
            scoped = state / 'merge-protection' / (TARGET.replace('/', '__') + '.json')
            self.assertEqual(github_merge_install.receipt_path(state, TARGET, create=True), scoped)
            scoped.parent.mkdir()
            scoped.write_text('{}')
            self.assertEqual(github_merge_install.receipt_path(state, TARGET), scoped)


class DrainDenialTests(RotationHarness):
    def test_maintenance_identity_denial_fails_fast(self):
        # A short drain bound: without the mapping the drain would poll
        # until it and end in DrainTimeout instead.
        token = self.planned(timeout=5)['confirm']
        polls = []

        def denied_then_drain(*args, **kwargs):
            # Denied once the plan probe passed (#1686 refuses it there).
            self.update(lambda c: c['database'].update(denied=True))
            return repository_drain.drain(*args, **kwargs)
        with patch.object(rotation, 'migrator', wraps=rotation.migrator) as migrator:
            with self.assertRaises(repository_drain.InspectionDenied):
                self.run_rotation(confirm=token, timeout=5, context={'drain': denied_then_drain})
            polls = [call for call in migrator.call_args_list if call.args[1] == 'inspect-repository-quiescence']
        self.assertEqual(len(polls), 2, 'the plan probe, then no polling after a permanent identity refusal')
        self.assertEqual(self.cluster()['release']['runtime']['intakePaused'], False, 'intake restored')
        self.assert_no_sentinel()


class LocalArgumentsTests(unittest.TestCase):
    def test_only_installation_arguments_pass_through(self):
        self.assertEqual(rotation.extra_arguments(['--tekton-ci', '--github-auth', 'gh-cli']),
                         ('--tekton-ci', '--github-auth', 'gh-cli'))
        for refused in (['--repository', 'x/y'], ['--delivery'], ['--project-manifest', 'f'], ['--rotation-intent', 'x'],
                        ['--refresh-github-credential'], ['--github-auth'], ['--github-auth', '--tekton-ci'],
                        ['--github-auth', 'token'], ['--tekton-ci-repository', 'a/b'], ['--external-review-repair']):
            with self.subTest(refused=refused):
                with self.assertRaises(rotation.Refused):
                    rotation.extra_arguments(refused)


class StateFileTests(unittest.TestCase):
    def test_state_files_are_private_and_never_followed_through_a_link(self):
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory) / 'state'
            rotation.write_state(state / 'a.json', {'k': 1})
            self.assertEqual(oct((state / 'a.json').stat().st_mode & 0o777), '0o600')
            (state / 'b.json').symlink_to(state / 'a.json')
            with self.assertRaisesRegex(rotation.Refused, 'owned regular file'):
                rotation.read_state(state / 'b.json')

    def test_a_tampered_intent_is_refused(self):
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory)
            plan = {'target': TARGET}
            intent = {'version': rotation.VERSION, 'planDigest': rotation.digest(plan), 'plan': plan, 'phase': 'drain',
                      'completed': {}}
            rotation.write_state(state / rotation.INTENT, intent)
            self.assertEqual(rotation.read_intent(state)['phase'], 'drain')
            intent['plan'] = {'target': 'os-santiago/ai-sdlc-eval-other'}
            rotation.write_state(state / rotation.INTENT, intent)
            with self.assertRaisesRegex(rotation.Refused, 'Invalid repository rotation intent'):
                rotation.read_intent(state)


class AllowlistTests(unittest.TestCase):
    def test_the_allowlist(self):
        self.assertTrue(rotation.allowed(HOME, HOME))
        self.assertTrue(rotation.allowed(TARGET, HOME))
        self.assertTrue(rotation.allowed('os-santiago/ai-sdlc-eval-python-1', HOME))
        for target in ('os-santiago/ai-sdlc-eval-', 'os-santiago/ai-sdlc-eval--x', 'other/ai-sdlc-eval-go',
                       'os-santiago/ai-sdlc', 'os-santiago/xai-sdlc-eval-go'):
            with self.subTest(target=target):
                self.assertFalse(rotation.allowed(target, HOME))


if __name__ == '__main__':
    unittest.main()


class IdentityRotationTests(unittest.TestCase):
    """Phase 4: configure_identities accepts only the change the intent names."""

    SOURCE, ROTATED = 'example/project', 'example/ai-sdlc-eval-x'

    def setUp(self):
        import test_install_identities
        self.material, self.secrets, self.resource = test_install_identities.fixture()
        bound = json.loads(self.resource['data']['policy.json'])
        bound['projectSHA256'] = 'p' * 64
        self.resource['data']['policy.json'] = json.dumps(bound)
        self.manifest = {'version': 'ai-sdlc.project/v1', 'repository': self.ROTATED, 'merge': {'rulesetID': 5}}
        self.intent = {'plan': {'source': {'repository': self.SOURCE, 'projectSHA256': 'p' * 64}, 'target': self.ROTATED,
                                'home': self.SOURCE},
                       'completed': {'validate': {'manifestSHA256': rotation.manifest_digest(self.manifest)}}}

    def configure(self, rotation_=None, environment='production-test', manifest=None, delivery_namespace=None):
        lock = {'image': {'repository': 'quay.io/os-santiago/ai-sdlc'}, 'migrator': {'digest': 'sha256:' + 'a' * 64}}
        compiled = hashlib.sha256(b'{"m":2}').hexdigest()

        def run(args, **kwargs):
            if args[-1] == 'compile-project-installation':
                return SimpleNamespace(stdout=json.dumps({'version': 'ai-sdlc.project-installation/v1',
                                                          'manifestJSON': '{"m":2}', 'manifestSHA256': compiled}))
            return SimpleNamespace(stdout='')
        with patch.object(install, 'identity_material', return_value=self.material), \
             patch.object(install, 'owned_secret', side_effect=lambda k, name, uid: self.secrets.get(name)), \
             patch.object(install, 'read_resource', return_value=self.resource), \
             patch.object(install, 'run', side_effect=run), \
             patch.object(install, 'create_owned_secret') as create:
            try:
                result = install.configure_identities(['kubectl'], 'podman', lock, 'owned-uid', self.ROTATED, environment,
                                                      project_manifest=manifest or self.manifest, rotation=rotation_,
                                                      delivery_namespace=delivery_namespace)
            finally:
                # Also when it refused: a refusal comes before any write.
                create.assert_not_called()
        return json.loads(result['authority']['policyJSON']), compiled

    def test_the_intended_rebind_keeps_keys_and_environment(self):
        before = json.loads(self.resource['data']['policy.json'])
        rotated, compiled = self.configure(rotation.Rotation(Path('/nonexistent'), self.intent))
        self.assertEqual(rotated['repository'], self.ROTATED)
        self.assertEqual(rotated['projectSHA256'], compiled)
        self.assertEqual((rotated['keys'], rotated['environment']), (before['keys'], before['environment']))

    def test_every_other_change_is_refused(self):
        cases = {'no intent': (None, {}),
                 'environment': (rotation.Rotation(Path('/nonexistent'), self.intent), {'environment': 'elsewhere'}),
                 'manifest': (rotation.Rotation(Path('/nonexistent'), self.intent),
                              {'manifest': dict(self.manifest, merge={'rulesetID': 6})})}
        other = copy.deepcopy(self.intent)
        other['plan']['source']['repository'] = 'example/other'
        cases['source'] = (rotation.Rotation(Path('/nonexistent'), other), {})
        stale = copy.deepcopy(self.intent)
        stale['plan']['source']['projectSHA256'] = 'q' * 64
        cases['source project'] = (rotation.Rotation(Path('/nonexistent'), stale), {})
        for name, (rotation_, options) in cases.items():
            with self.subTest(name=name):
                with self.assertRaisesRegex(ValueError, 'authority scope differs|not the one its intent names'):
                    self.configure(rotation_, **options)


class LocalGateWiringTests(unittest.TestCase):
    """install.py local consults the rotation gate before any effect."""

    @staticmethod
    def render_only(args, **kwargs):
        # The offline chart render (helm template) precedes the gate; nothing else may.
        if 'template' not in [str(a) for a in args]:
            raise AssertionError('an effect before the gate: ' + str(args[:2]))
        return SimpleNamespace(stdout='', returncode=0)

    def test_a_plain_local_run_is_refused_while_a_rotation_is_interrupted(self):
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory) / 'ai-sdlc' / 'rot'
            plan = {'target': TARGET}
            rotation.write_state(state / rotation.INTENT, {'version': rotation.VERSION, 'planDigest': rotation.digest(plan),
                                                          'plan': plan, 'phase': 'drain', 'completed': {}})
            with patch.dict(os.environ, {'XDG_STATE_HOME': directory}), \
                 patch.object(install, 'tools', return_value={'kind': 'kind', 'helm': 'helm', 'kubectl': 'kubectl'}), \
                 patch.object(install, 'run', side_effect=self.render_only):
                with self.assertRaisesRegex(rotation.Refused, 'repository rotation is interrupted'):
                    install.main(['local', '--cluster', 'rot', '--repository', HOME, '--profile', 'maintenance'])
                with self.assertRaisesRegex(rotation.Refused, 'only for the installer run'):
                    install.main(['local', '--cluster', 'rot', '--repository', HOME, '--profile', 'maintenance',
                                  '--rotation-intent', rotation.digest(plan)])

    def test_a_plain_local_run_and_a_rotation_exclude_each_other(self):
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory)
            plain = SimpleNamespace(command='local', rotation_intent=None)
            with contextlib.ExitStack() as stack:
                self.assertIsNone(rotation.local_gate(state, plain, stack))
                with self.assertRaisesRegex(rotation.Refused, 'installer run of this installation is running'):
                    with rotation.rotation_lock(state):
                        pass
            with rotation.rotation_lock(state), contextlib.ExitStack() as stack:
                with self.assertRaisesRegex(rotation.Refused, 'is running'):
                    rotation.local_gate(state, plain, stack)

    def test_install_local_holds_the_rotation_lock(self):
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory) / 'ai-sdlc' / 'rot'
            with patch.dict(os.environ, {'XDG_STATE_HOME': directory}), \
                 patch.object(install, 'tools', return_value={'kind': 'kind', 'helm': 'helm', 'kubectl': 'kubectl'}), \
                 patch.object(install, 'run', side_effect=self.render_only), \
                 rotation.rotation_lock(state):
                with self.assertRaisesRegex(rotation.Refused, 'is running'):
                    install.main(['local', '--cluster', 'rot', '--repository', HOME, '--profile', 'maintenance'])

    # The argv that reaches the gate for each WRITES command (install.py
    # COMMAND_EFFECTS); a new WRITES command needs an entry here, and the
    # gate then applies to it (test_every_writing_command_is_gated).
    GATED_ARGV = {
        'local': ['--repository', HOME, '--profile', 'maintenance'],
        'credentials': ['--repository', HOME, '--profile', 'maintenance', '--github-auth', 'gh-cli'],
        'sandbox': ['--repository', HOME, '--profile', 'maintenance'],
    }

    def gated(self, command, directory, holding):
        argv = [command, '--cluster', 'rot'] + self.GATED_ARGV.get(command, [])
        with patch.dict(os.environ, {'XDG_STATE_HOME': directory}), \
             patch.object(install, 'tools', return_value={'kind': 'kind', 'helm': 'helm', 'kubectl': 'kubectl'}), \
             patch.object(install, 'run', side_effect=self.render_only), \
             contextlib.ExitStack() as stack:
            if holding:
                stack.enter_context(rotation.rotation_lock(Path(directory) / 'ai-sdlc' / 'rot'))
            install.main(argv)

    def test_every_writing_command_is_gated(self):
        writers = sorted(name for name, effect in install.COMMAND_EFFECTS.items() if effect == install.WRITES)
        self.assertTrue({'local', 'credentials', 'sandbox', 'uninstall', 'runtime-upgrade'} <= set(writers))
        for command in writers:
            with self.subTest(command=command), tempfile.TemporaryDirectory() as directory:
                state = Path(directory) / 'ai-sdlc' / 'rot'
                plan = {'target': TARGET}
                rotation.write_state(state / rotation.INTENT, {'version': rotation.VERSION, 'planDigest': rotation.digest(plan),
                                                              'plan': plan, 'phase': 'identities', 'completed': {}})
                with self.assertRaisesRegex(rotation.Refused, 'repository rotation is interrupted'):
                    self.gated(command, directory, holding=False)
                with self.assertRaisesRegex(rotation.Refused, 'is running'):
                    self.gated(command, directory, holding=True)

    def test_the_command_table_classifies_every_command(self):
        # Every command _main dispatches, and every argparse command, has an
        # effect: a new command cannot bypass the gate by being left out.
        import ast
        import inspect
        tree = ast.parse(inspect.getsource(install._main))
        dispatched = set()
        for node in ast.walk(tree):
            if (isinstance(node, ast.Compare) and isinstance(node.left, ast.Subscript)
                    and getattr(node.left.value, 'id', None) == 'selected'):
                for comparator in node.comparators:
                    for constant in ast.walk(comparator):
                        if isinstance(constant, ast.Constant) and isinstance(constant.value, str):
                            dispatched.add(constant.value)
        self.assertTrue({'uninstall', 'runtime-upgrade', 'openshift', 'repository'} <= dispatched)
        self.assertEqual(set(install.COMMAND_EFFECTS), dispatched | set(install.ARGPARSE_COMMANDS))
        self.assertEqual(set(install.PARSED_COMMANDS), set(install.ARGPARSE_COMMANDS) - dispatched)
        self.assertTrue(set(install.COMMAND_EFFECTS.values()) <= {install.WRITES, install.DELEGATES, install.READS})
        # The unbound gate (#1757 S5) exempts only named commands: a table
        # command or a subcommand of a dispatched one, never a new name.
        for name in install.UNBOUND_SAFE:
            with self.subTest(unbound_safe=name):
                self.assertTrue(name in install.COMMAND_EFFECTS or name.split(' ')[0] in dispatched)
        self.assertEqual({name for name in install.UNBOUND_SAFE if name in install.COMMAND_EFFECTS}, {'uninstall'})

    def test_rotation_intent_is_only_accepted_inside_the_running_rotation(self):
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory)
            plan = {'target': TARGET}
            token = rotation.digest(plan)
            rotation.write_state(state / rotation.INTENT, {'version': rotation.VERSION, 'planDigest': token, 'plan': plan,
                                                          'phase': 'identities', 'completed': {'validate': {}}})
            args = SimpleNamespace(command='local', rotation_intent=token, repository=TARGET, project_manifest=None)
            with self.assertRaisesRegex(rotation.Refused, 'inside a running repository rotation'):
                rotation.local_gate(state, args, contextlib.ExitStack())

    def test_openshift_actions_refuse_an_interrupted_rotation(self):
        import openshift_up
        import test_install_rotation
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            config = test_install_rotation.openshift_home()
            config['kubeconfig'] = str(root / 'kubeconfig')
            upstream = root / 'upstream.json'
            upstream.write_text('{}')
            config['install']['modelUpstream'] = str(upstream)
            path = root / 'openshift.json'
            path.write_text(json.dumps(config))
            with patch.dict(os.environ, {'XDG_STATE_HOME': str(root / 'state')}):
                state = install.state_dir(config['cluster'])
                plan = {'target': TARGET}
                rotation.write_state(state / rotation.INTENT, {'version': rotation.VERSION, 'planDigest': rotation.digest(plan),
                                                              'plan': plan, 'phase': 'identities', 'completed': {}})
                for argv in (['up'], ['down', '--yes'], ['down', '--yes', '--forget-state'], ['bridge-sync']):
                    with self.subTest(argv=argv), self.assertRaisesRegex(rotation.Refused, 'interrupted'):
                        openshift_up.main(argv + ['--config', str(path)], binaries={'kubectl': 'kubectl', 'helm': 'helm'},
                                          runner=lambda *a, **k: (_ for _ in ()).throw(AssertionError('an effect')))

    def test_openshift_actions_check_again_inside_the_session_lock(self):
        # A rotation that starts (and is interrupted) while an action waits
        # for the session lock is seen once the lock is held.
        import openshift_up
        import test_install_rotation
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            config = test_install_rotation.openshift_home()
            config['kubeconfig'] = str(root / 'kubeconfig')
            Path(config['kubeconfig']).write_text('{}')
            upstream = root / 'upstream.json'
            upstream.write_text('{}')
            config['install']['modelUpstream'] = str(upstream)
            path = root / 'openshift.json'
            path.write_text(json.dumps(config))
            with patch.dict(os.environ, {'XDG_STATE_HOME': str(root / 'state')}):
                state = install.state_dir(config['cluster'])
                plan = {'target': TARGET}

                @contextlib.contextmanager
                def rotation_meanwhile(config_, wait=True):
                    rotation.write_state(state / rotation.INTENT, {
                        'version': rotation.VERSION, 'planDigest': rotation.digest(plan), 'plan': plan,
                        'phase': 'identities', 'completed': {}})
                    yield True
                for argv in (['up'], ['down', '--yes'], ['down', '--yes', '--forget-state'], ['bridge-sync']):
                    with self.subTest(argv=argv):
                        if (state / rotation.INTENT).exists():
                            (state / rotation.INTENT).unlink()
                        with patch.object(openshift_up, 'session_lock', rotation_meanwhile), \
                                patch.object(openshift_up, 'activate_operator_credential', lambda c, *a, **k: c), \
                                patch.object(openshift_up, 'up', side_effect=AssertionError('an effect')), \
                                patch.object(openshift_up, 'plan_down', side_effect=AssertionError('an effect')), \
                                patch.object(openshift_up, 'bridge_sync', side_effect=AssertionError('an effect')), \
                                patch.object(openshift_up, 'forget_state', side_effect=AssertionError('an effect')), \
                                patch.object(openshift_up, 'forget_plan', lambda c: {'cluster': c['cluster']}), \
                                self.assertRaisesRegex(rotation.Refused, 'interrupted'):
                            openshift_up.main(argv + ['--config', str(path)], binaries={'kubectl': 'kubectl', 'helm': 'helm'},
                                              runner=lambda *a, **k: (_ for _ in ()).throw(AssertionError('an effect')))

    def test_openshift_up_refuses_another_repository_than_the_served_one_first(self):
        # Before prerequisites or the production role run (the child
        # installer would refuse it only then).
        import openshift_install
        import openshift_up
        import test_install_rotation
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            config = test_install_rotation.openshift_home()
            config['kubeconfig'] = str(root / 'kubeconfig')
            Path(config['kubeconfig']).write_text('{}')
            upstream = root / 'upstream.json'
            upstream.write_text('{}')
            config['install']['modelUpstream'] = str(upstream)
            path = root / 'openshift.json'
            path.write_text(json.dumps(config))
            with patch.dict(os.environ, {'XDG_STATE_HOME': str(root / 'state')}):
                state = install.state_dir(config['cluster'])
                rotation.write_state(state / openshift_install.MARKER, {'clusterUID': UID})
                rotation.write_state(state / rotation.SERVED, {'version': rotation.SERVED_VERSION_V1, 'repository': TARGET,
                                                               'planDigest': 'a' * 64, 'clusterUID': UID})

                @contextlib.contextmanager
                def lock(config_, wait=True):
                    yield True
                with patch.object(openshift_up, 'session_lock', lock), \
                        patch.object(openshift_up, 'activate_operator_credential',
                                     side_effect=AssertionError('the credential bootstrap is an effect')), \
                        patch.object(openshift_up, 'up', side_effect=AssertionError('an effect')), \
                        self.assertRaisesRegex(rotation.Refused, 'serves ' + TARGET + r' \(repository rotate\), not '
                                               + config['install']['repository']):
                    openshift_up.main(['up', '--config', str(path)], binaries={'kubectl': 'kubectl', 'helm': 'helm'},
                                      runner=lambda *a, **k: (_ for _ in ()).throw(AssertionError('an effect')))

    def test_the_repository_command_is_dispatched(self):
        with self.assertRaisesRegex(ValueError, 'Usage: ./install.sh repository rotate'):
            install.main(['repository', 'list'])


class OpenShiftOverlayTests(unittest.TestCase):
    """openshift repository rotate is a thin overlay of the same base: its
    adapter derives the variant through openshift_up.rotation_variant and
    runs installer_args under --rotation-intent, never up's production phase."""

    def test_the_overlay_drives_the_shared_base(self):
        import openshift_install
        import openshift_up
        import test_install_rotation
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
            manifest = root / 'go.project.json'
            manifest.write_text(json.dumps(eval_repos.fill(eval_repos.load_template('go'), TARGET)))
            seen, argvs = {}, []

            def fake_rotate(adapter, target, manifest_path, confirm, show_plan, resume, park, timeout, context=None,
                            restore=False):
                document, variant = adapter.variant(target, Path(manifest_path).resolve(), HOME)
                document_path = root / 'variant.json'
                document_path.write_text(json.dumps(document))
                adapter.install(document_path, 'f' * 64)
                seen.update(adapter=adapter, variant=variant, document=document, show_plan=show_plan)
                return {'planned': True}

            def installer(argv, capture=False):
                argvs.append(argv)
                return SimpleNamespace(returncode=0)
            activations = []

            def activate(config, args, binaries, runner):
                activations.append(args)
                return config
            with patch.dict(os.environ, {'XDG_STATE_HOME': str(root / 'state')}), \
                 patch.object(rotation, 'rotate', fake_rotate), \
                 patch.object(openshift_up, 'activate_operator_credential', activate), \
                 contextlib.redirect_stdout(io.StringIO()):
                code = openshift_up.main(['repository', 'rotate', '--config', str(path), '--to', TARGET,
                                          '--project-manifest', str(manifest), '--plan'],
                                         binaries={'kubectl': 'kubectl', 'helm': 'helm'}, installer=installer)
        self.assertEqual(code, 0)
        adapter = seen['adapter']
        self.assertEqual((adapter.platform, adapter.marker), ('openshift', openshift_install.MARKER))
        self.assertEqual(adapter.kubectl[1:5], ['--kubeconfig', str(kubeconfig), '--context', config['context']])
        self.assertTrue(seen['show_plan'])
        # --plan activates the operator credential read-only (no renewal).
        self.assertEqual([(a.action, a.plan) for a in activations], [('rotate', True)])
        # production.* travels untouched in the document, and only the
        # installer runs (once): never up's production role.
        self.assertEqual({k: v for k, v in seen['document']['production'].items() if k != 'bootstrap'},
                         {k: v for k, v in config['production'].items() if k != 'bootstrap'})
        argv, = argvs
        self.assertEqual(argv[-2:], ['--rotation-intent', 'f' * 64])
        self.assertEqual(argv[argv.index('--repository') + 1], TARGET)
        self.assertFalse([a for a in argv if a.startswith('--delivery') or a.startswith('--vulnerability-intake')])
        self.assertFalse(set(install_rotation.DELIVERY_FLAGS) & set(seen['variant'].options))


    def test_a_resumed_installer_run_binds_this_session_kubeconfig(self):
        import openshift_up
        import test_install_rotation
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
            manifest = root / 'go.project.json'
            manifest.write_text(json.dumps(eval_repos.fill(eval_repos.load_template('go'), TARGET)))
            argvs = []

            def fake_rotate(adapter, target, manifest_path, confirm, show_plan, resume, park, timeout, context=None,
                            restore=False):
                document, _ = adapter.variant(target, Path(manifest_path).resolve(), HOME)
                # Written by an earlier session whose temporary kubeconfig is gone.
                document['kubeconfig'] = str(root / 'gone' / 'kubeconfig')
                document_path = root / 'variant.json'
                document_path.write_text(json.dumps(document))
                adapter.install(document_path, 'f' * 64)
                return {}

            def installer(argv, capture=False):
                argvs.append(argv)
                return SimpleNamespace(returncode=0)
            with patch.dict(os.environ, {'XDG_STATE_HOME': str(root / 'state')}), \
                 patch.object(rotation, 'rotate', fake_rotate), \
                 contextlib.redirect_stdout(io.StringIO()):
                openshift_up.main(['repository', 'rotate', '--config', str(path), '--to', TARGET,
                                   '--project-manifest', str(manifest), '--plan'],
                                  binaries={'kubectl': 'kubectl', 'helm': 'helm'}, installer=installer)
        argv, = argvs
        self.assertEqual(argv[argv.index('--kubeconfig') + 1], str(kubeconfig))


class OpenShiftStatusAndContractTests(unittest.TestCase):
    """The OpenShift overlay's status command, its single configuration read
    and its plan-time variant contract (#1644)."""

    def setUp(self):
        import test_install_rotation
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.config = test_install_rotation.openshift_home()
        self.config['kubeconfig'] = str(self.root / 'kubeconfig')
        Path(self.config['kubeconfig']).write_text('{}')
        upstream = self.root / 'upstream.json'
        upstream.write_text('{}')
        self.config['install']['modelUpstream'] = str(upstream)
        self.path = self.root / 'openshift.json'
        self.path.write_text(json.dumps(self.config))
        self.manifest = self.root / 'go.project.json'
        self.manifest.write_text(json.dumps(eval_repos.fill(eval_repos.load_template('go'), TARGET)))
        environment = patch.dict(os.environ, {'XDG_STATE_HOME': str(self.root / 'state')})
        environment.start()
        self.addCleanup(environment.stop)
        self.activations = []

    def main(self, argv, **patches):
        import openshift_up

        def activate(config, args, binaries, runner):
            self.activations.append(args)
            return config
        with contextlib.ExitStack() as stack:
            stack.enter_context(patch.object(openshift_up, 'activate_operator_credential', activate))
            for name, value in patches.items():
                target = rotation if name in ('rotate', 'repository_status', 'abandon') else openshift_up
                stack.enter_context(patch.object(target, name, value))
            stack.enter_context(contextlib.redirect_stdout(io.StringIO()))
            return openshift_up.main(argv, binaries={'kubectl': 'kubectl', 'helm': 'helm'},
                                     installer=lambda argv, capture=False: SimpleNamespace(returncode=0))

    def session_patches(self, sessions):
        """The installer identity's session, as up binds it (no cluster)."""
        @contextlib.contextmanager
        def session(cluster, config):
            sessions.append(config)
            yield SimpleNamespace(kubeconfig=self.root / 'installer-session' / 'kubeconfig')

        @contextlib.contextmanager
        def lock(config, wait=True):
            yield
        return dict(service_account_mode=lambda config: True, installer_session=session, session_lock=lock,
                    restore_state_kubeconfig=lambda config: None)

    def test_a_confirmed_rotation_forwards_the_database_as_the_installer_identity(self):
        # #1686: the confirmed rotation's forward runs in the installer
        # session, so that identity must hold pods/portforward on the
        # database Pod (InstallerIdentityContractTests checks the grant).
        import openshift_installer_identity
        runtime_rules = openshift_installer_identity.LOCAL_RULES[openshift_installer_identity.RUNTIME_NAMESPACE]
        self.assertEqual([rule[:4] for rule in runtime_rules if 'pods/portforward' in rule[1]],
                         [(('',), ('pods/portforward',), ('create', 'get'), ('ai-sdlc-postgres-0',))])
        seen, forwarded, sessions = {}, [], []

        def database(kubectl):
            forwarded.append(kubectl)
            return lambda: None

        def fake_rotate(adapter, *args, **kwargs):
            seen['adapter'] = adapter
            return {}
        with patch.object(rotation, 'database', database):
            self.main(['repository', 'rotate', '--config', str(self.path), '--to', TARGET, '--project-manifest',
                       str(self.manifest), '--confirm', 'f' * 64], rotate=fake_rotate, **self.session_patches(sessions))
        self.assertEqual(len(sessions), 1)
        session = str(self.root / 'installer-session' / 'kubeconfig')
        self.assertEqual(seen['adapter'].kubectl[1:3], ['--kubeconfig', session])
        kubectl, = forwarded
        self.assertEqual(kubectl[1:3], ['--kubeconfig', session])

    def test_abandon_runs_without_the_installer_session(self):
        seen, sessions = {}, []

        def fake_abandon(adapter, confirm):
            seen.update(adapter=adapter, confirm=confirm)
            return {'abandoned': True}
        self.assertEqual(self.main(['repository', 'rotate', '--config', str(self.path), '--abandon', '--confirm', 'f' * 64],
                                   abandon=fake_abandon, **self.session_patches(sessions)), 0)
        self.assertEqual((sessions, seen['confirm']), ([], 'f' * 64))
        self.assertEqual(seen['adapter'].kubectl[1:3], ['--kubeconfig', self.config['kubeconfig']])
        # Read-only for the operator credential: no renewal.
        self.assertEqual([(a.action, a.plan) for a in self.activations], [('rotate', True)])

    def test_status_is_read_only_and_takes_no_session_lock(self):
        seen = {}

        def status(adapter):
            seen['adapter'] = adapter
            return {'served': HOME}

        def no_lock(*args, **kwargs):
            raise AssertionError('status took the session lock')
        self.assertEqual(self.main(['repository', 'status', '--config', str(self.path)], repository_status=status,
                                   session_lock=no_lock), 0)
        self.assertEqual(seen['adapter'].platform, 'openshift')
        self.assertEqual([(a.action, a.plan) for a in self.activations], [('rotate', True)])

    def test_status_needs_only_what_a_read_needs(self):
        # A read configuration without the model a write needs.
        del self.config['install']['modelUpstream']
        self.path.write_text(json.dumps(self.config))
        self.assertEqual(self.main(['repository', 'status', '--config', str(self.path)],
                                   repository_status=lambda adapter: {'served': HOME}), 0)
        with self.assertRaisesRegex(ValueError, 'model'):
            self.main(['repository', 'rotate', '--config', str(self.path), '--to', TARGET, '--project-manifest',
                       str(self.manifest), '--plan'], rotate=lambda *a, **k: {})
        # --abandon only reads too (#1686): the model a write needs is not required.
        self.assertEqual(self.main(['repository', 'rotate', '--config', str(self.path), '--abandon', '--confirm', 'f' * 64],
                                   abandon=lambda adapter, confirm: {'abandoned': True}), 0)

    def test_the_contract_check_skips_the_image_registry_prerequisite(self):
        # up's prerequisite, checked against a delivery registry the variant
        # drops for an evaluation repository.
        self.config['configureImageRegistry'] = True
        self.path.write_text(json.dumps(self.config))
        seen = {}

        def fake_rotate(adapter, target, manifest_path, confirm, show_plan, resume, park, timeout, context=None,
                        restore=False):
            seen['variant'] = adapter.variant(target, Path(manifest_path).resolve(), HOME)
            return {}
        self.main(['repository', 'rotate', '--config', str(self.path), '--to', TARGET, '--project-manifest',
                   str(self.manifest), '--plan'], rotate=fake_rotate)
        self.assertNotIn('deliveryRegistry', seen['variant'][0]['install'])

    def test_the_configuration_is_read_once(self):
        import openshift_up
        reads = []
        original = openshift_up.read_configuration

        def counted(path):
            reads.append(path)
            return original(path)

        def fake_rotate(adapter, target, manifest_path, confirm, show_plan, resume, park, timeout, context=None,
                        restore=False):
            return {'planned': True}
        with patch.object(Path, 'read_bytes', side_effect=AssertionError('a second read')):
            self.main(['repository', 'rotate', '--config', str(self.path), '--to', TARGET, '--project-manifest',
                       str(self.manifest), '--plan'], read_configuration=counted, rotate=fake_rotate)
        self.assertEqual(len(reads), 1)

    def test_a_restore_reaches_the_shared_base(self):
        seen = {}

        def fake_rotate(adapter, target, manifest_path, confirm, show_plan, resume, park, timeout, context=None,
                        restore=False):
            seen.update(target=target, manifest=manifest_path, restore=restore)
            return {}
        self.main(['repository', 'rotate', '--config', str(self.path), '--restore', '--plan'], rotate=fake_rotate)
        self.assertEqual(seen, {'target': None, 'manifest': None, 'restore': True})

    def test_the_variant_is_checked_against_the_configuration_contract_at_plan_time(self):
        import openshift_up
        original = openshift_up.rotation_variant
        cases = {'unknown key': lambda document: document.update(unexpected=True),
                 'no model': lambda document: document['install'].pop('modelUpstream', None)}
        for name, breaks in cases.items():
            with self.subTest(case=name):
                def broken(config, target, manifest, home=None, delivery_grant=None):
                    document = original(config, target, manifest, home, delivery_grant)
                    breaks(document)
                    return document
                seen = {}

                def fake_rotate(adapter, target, manifest_path, confirm, show_plan, resume, park, timeout, context=None,
                                restore=False):
                    try:
                        adapter.variant(target, Path(manifest_path).resolve(), HOME)
                    except rotation.Refused as error:
                        seen['refused'] = str(error)
                    return {}
                self.main(['repository', 'rotate', '--config', str(self.path), '--to', TARGET, '--project-manifest',
                           str(self.manifest), '--plan'], rotation_variant=broken, rotate=fake_rotate)
                self.assertIn('The rotation variant is not a valid installation', seen.get('refused', ''))
        # The unbroken variant passes the same check.
        seen = {}

        def fake_rotate(adapter, target, manifest_path, confirm, show_plan, resume, park, timeout, context=None,
                        restore=False):
            seen['variant'] = adapter.variant(target, Path(manifest_path).resolve(), HOME)
            return {}
        self.main(['repository', 'rotate', '--config', str(self.path), '--to', TARGET, '--project-manifest',
                   str(self.manifest), '--plan'], rotate=fake_rotate)
        self.assertIn('variant', seen)


class EvaluationRotationGuardTests(unittest.TestCase):
    """eval (DELEGATES) refuses an interrupted rotation before every phase,
    and its cluster role before it deletes a cluster (#1644)."""

    def test_the_kit_refuses_every_phase_while_a_rotation_is_interrupted(self):
        import kit
        with tempfile.TemporaryDirectory() as directory:
            plan = {'stateRoot': directory, 'config': {'cluster': {'name': 'rot'}}, 'output': directory}
            kit.refuse_interrupted_rotation(plan)
            (Path(directory) / 'rot').mkdir()
            (Path(directory) / 'rot' / rotation.INTENT).write_text('{}')
            with self.assertRaisesRegex(kit.KitError, 'repository rotation of cluster rot is interrupted'):
                kit.refuse_interrupted_rotation(plan)
            with self.assertRaisesRegex(kit.KitError, 'interrupted'):
                kit.run_phase(plan, {'key': 'x', 'name': 'cluster', 'varsFile': str(Path(directory) / 'v.json')}, 0, {},
                              [], None, None, {}, None)
            self.assertFalse((Path(directory) / 'v.json').exists(), 'nothing ran')
        self.assertEqual(kit.ROTATION_INTENT, rotation.INTENT)

    def test_the_cluster_role_refuses_to_recreate_during_a_rotation(self):
        import yaml
        tasks = yaml.safe_load((ROOT / 'deploy/ansible/local-evaluation/roles/cluster/tasks/recreate.yml').read_text())
        stat, guard = tasks[0], tasks[1]
        self.assertEqual(stat['ansible.builtin.stat']['path'],
                         '{{ ai_sdlc_state_root }}/{{ ai_sdlc_cluster }}/' + rotation.INTENT)
        self.assertIs(stat['ansible.builtin.stat']['follow'], False)
        self.assertEqual(guard['ansible.builtin.assert']['that'], 'not ' + stat['register'] + '.stat.exists')
        deleting = [index for index, task in enumerate(tasks) if 'delete' in json.dumps(task).lower()]
        self.assertTrue(deleting and min(deleting) > 1, 'the guard runs before anything is deleted')


class LocalOverlayTests(unittest.TestCase):
    """repository rotate --config LOCAL.json: the kind overlay of the base."""

    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.config = self.root / 'local.json'
        (self.root / 'images.lock.json').write_text((install.LOCAL / 'images.lock.json').read_text())
        self.config.write_text(json.dumps(local_home(images='images.lock.json', delivery=True)))
        self.manifest = self.root / 'go.project.json'
        self.manifest.write_text(json.dumps(eval_repos.fill(eval_repos.load_template('go'), TARGET)))
        for patcher in (patch.dict(os.environ, {'XDG_STATE_HOME': str(self.root / 'state')}),
                        patch.object(install, 'tools', return_value={'kubectl': '/bin/kubectl', 'helm': '/bin/helm'})):
            patcher.start()
            self.addCleanup(patcher.stop)

    def test_the_local_variant_is_checked_against_the_installer_contract(self):
        import install_config
        adapter = rotation.local_adapter(self.config, ('--github-auth', 'gh-cli'))
        original = install_config.rotation_variant

        def candidate(*args, **kwargs):
            return dict(original(*args, **kwargs), profile='candidate')
        with patch.object(install_config, 'rotation_variant', candidate), \
             self.assertRaisesRegex(rotation.Refused, 'not a valid installation'):
            adapter.variant(TARGET, self.manifest.resolve(), HOME)
        document, _ = adapter.variant(TARGET, self.manifest.resolve(), HOME)
        self.assertEqual(document['repository'], TARGET)

        adapter = rotation.local_adapter(self.config, ('--github-auth', 'gh-cli'))
        state = self.root / 'state' / 'ai-sdlc' / 'rot'
        self.assertEqual((adapter.platform, adapter.cluster, adapter.state, adapter.marker), ('kind', 'rot', state, 'ownership.json'))
        self.assertEqual(adapter.kubectl, ['/bin/kubectl', '--kubeconfig', str(state / 'kubeconfig'), '--context', 'kind-rot'])
        self.assertEqual(adapter.helm[1:], ['--kubeconfig', str(state / 'kubeconfig'), '--kube-context', 'kind-rot'])
        self.assertEqual(adapter.configuration, rotation.digest(self.config.read_bytes()))
        document, variant = adapter.variant(TARGET, self.manifest.resolve(), HOME)
        self.assertEqual((document['repository'], document['projectManifest']), (TARGET, str(self.manifest.resolve())))
        self.assertNotIn('delivery', document)
        self.assertIn('--delivery', variant.dropped)
        # The document is written to the state directory: its paths are absolute.
        self.assertEqual(document['images'], str(self.root / 'images.lock.json'))
        with patch.object(install, 'main', return_value=0) as main:
            adapter.install(self.root / 'variant.json', 'f' * 64)
        main.assert_called_once_with(['local', '--config', str(self.root / 'variant.json'), '--rotation-intent', 'f' * 64,
                                      '--github-auth', 'gh-cli'])
        with patch.object(install, 'main', return_value=1):
            with self.assertRaisesRegex(rotation.Refused, 'resume once the cause is fixed'):
                adapter.install(self.root / 'variant.json', 'f' * 64)

    def test_publication_without_the_gh_cli_credential_path_is_refused_first(self):
        with patch.object(rotation, 'rotate', side_effect=AssertionError('planned')):
            with self.assertRaisesRegex(rotation.Refused, '--github-auth gh-cli'):
                install.main(['repository', 'rotate', '--config', str(self.config), '--to', TARGET,
                              '--project-manifest', str(self.manifest), '--plan'])


class QuiescenceReasonTests(RotationHarness):
    """Issue #1686: an inspection that produces no report names its reason
    class; the plan probes it before any effect; a drain stops with it."""

    def during_drain(self, change):
        """A drain context that applies change to the stubbed cluster first."""
        def drain(*args, **kwargs):
            self.update(change)
            return repository_drain.drain(*args, **kwargs)
        return {'drain': drain}

    def test_the_plan_probe_refuses_a_busy_maintenance_lock_before_any_effect(self):
        self.update(lambda c: c['database'].update(refused='maintenance-lock-busy', stderrNoise=DATABASE_PASSWORD + '\n'))
        before = self.cluster()
        with self.assertRaisesRegex(rotation.Refused, r'unavailable \(maintenance-lock-busy: the maintenance advisory lock '
                                                      r'is held exclusively.*nothing was paused or changed'):
            self.planned()
        after = self.cluster()
        self.assertEqual(after['release'], before['release'])
        self.assertFalse([entry for entry in after['log'] if entry[0] == 'helm' and 'upgrade' in entry])
        # Confirming re-plans, so it is refused before the intent exists.
        self.assert_refused('maintenance-lock-busy')
        self.assert_no_sentinel()

    def test_the_plan_probe_names_a_failed_port_forward(self):
        self.update(lambda c: c['fail'].update({'port-forward': True}))
        # The kubectl error class is kept (an identity without
        # pods/portforward), never kubectl's text.
        with self.assertRaisesRegex(rotation.Refused, r'\(port-forward-failed\(forbidden\): forwarding the maintenance '
                                                      r'database'):
            self.planned()
        self.assert_refused(r'port-forward-failed\(forbidden\)')
        self.assertNotIn('ai-sdlc-postgres-0" is forbidden', self.outputs)

    def test_the_plan_probe_names_each_migrator_reason_and_never_its_stderr(self):
        for refused, reason in (('statement-timeout', 'statement-timeout'), ('connection-failed', 'connection-failed'),
                                ('query-failed', 'query-failed'), ('', 'unknown'), ('private-sentinel', 'unknown'),
                                ('maintenance-identity', 'identity-refused'), ('invalid-request', 'invalid-request')):
            with self.subTest(refused=refused):
                self.update(lambda c: c['database'].update(refused=refused, stderrNoise=DATABASE_PASSWORD + '\n'))
                with self.assertRaises(rotation.Refused) as raised:
                    self.planned()
                self.assertIn('(' + reason + ': ' + repository_drain.REASONS[reason], str(raised.exception))
                self.assertNotIn('private-sentinel', str(raised.exception))
        self.assert_no_sentinel()

    def test_the_plan_probe_accepts_work_in_flight(self):
        # The drain waits for work in flight; the probe checks only that the
        # inspection works.
        self.update(lambda c: c['database'].update(busy={HOME: {'executions': 2}}, quiescenceCalls=0))
        self.assertIn('confirm', self.planned())
        self.assertEqual(self.cluster()['database']['quiescenceCalls'], 1)

    def test_a_drain_times_out_naming_the_reason(self):
        token = self.planned(timeout=1)['confirm']
        with self.assertRaises(repository_drain.DrainTimeout) as raised:
            self.run_rotation(confirm=token, timeout=1, context=self.during_drain(
                lambda c: c['database'].update(refused='maintenance-lock-busy')))
        self.assertRegex(str(raised.exception), r'^Repository drain timed out: the quiescence inspection was unavailable '
                                                r'\(maintenance-lock-busy x[0-9]+\): the maintenance advisory lock')
        self.assertEqual(set(raised.exception.reasons), {'maintenance-lock-busy'})
        self.assertIs(self.cluster()['release']['runtime']['intakePaused'], False, 'the drain restored intake')
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'drain')
        self.assert_no_sentinel()

    def test_a_port_forward_failure_during_the_drain_is_named(self):
        token = self.planned(timeout=1)['confirm']
        with self.assertRaisesRegex(repository_drain.DrainTimeout, r'unavailable \(port-forward-failed\(forbidden\) x[0-9]+\)'):
            self.run_rotation(confirm=token, timeout=1, context=self.during_drain(
                lambda c: c['fail'].update({'port-forward': True})))

    def test_a_permanent_reason_stops_the_drain_at_once(self):
        token = self.planned(timeout=60)['confirm']
        calls, original = [], rotation.migrator

        def counted(adapter, operation, payload):
            calls.append(operation)
            return original(adapter, operation, payload)
        with patch.object(rotation, 'migrator', counted), \
                self.assertRaisesRegex(repository_drain.InspectionDenied, r'denied: invalid-request'):
            self.run_rotation(confirm=token, timeout=60, context=self.during_drain(
                lambda c: c['database'].update(refused='invalid-request')))
        # One by the confirm's plan probe, one by the drain: no polling.
        # The home reads (#1757 S8b, inspect-repository-home) are not polls.
        self.assertEqual([call for call in calls if call != 'inspect-repository-home'],
                         ['inspect-repository-quiescence'] * 2, 'no polling until the deadline')
        self.assertIs(self.cluster()['release']['runtime']['intakePaused'], False)

    def test_the_migrator_maps_its_own_failures_to_reasons(self):
        adapter = self.adapter()
        original = rotation.subprocess.run

        def podman(result):
            def run(argv, *args, **kwargs):
                if argv[0] != 'podman':
                    return original(argv, *args, **kwargs)
                if isinstance(result, BaseException):
                    raise result
                return result
            return run
        with patch.object(rotation.subprocess, 'run', podman(OSError('private-sentinel'))):
            with self.assertRaises(repository_drain.InspectionUnavailable) as raised:
                rotation.inspect_quiescence(adapter, HOME)
        self.assertEqual(raised.exception.reason, 'migrator-unavailable')
        for stdout in ('not json', 'x' * 65537):
            with patch.object(rotation.subprocess, 'run', podman(SimpleNamespace(returncode=0, stdout=stdout, stderr=''))):
                with self.assertRaises(repository_drain.InspectionUnavailable) as raised:
                    rotation.inspect_quiescence(adapter, HOME)
            self.assertEqual(raised.exception.reason, 'invalid-output')
        # The other operations keep their plain errors.
        with patch.object(rotation.subprocess, 'run', podman(OSError('private-sentinel'))):
            with self.assertRaises(ValueError) as raised:
                rotation.inspect_binding(adapter, HOME, intake_config(HOME))
        self.assertNotIsInstance(raised.exception, repository_drain.InspectionUnavailable)

    def test_a_forward_that_fails_while_closing_keeps_the_migrator_reason(self):
        @contextlib.contextmanager
        def closing_fails():
            yield 'postgresql://ai_sdlc:x@127.0.0.1:15432/ai_sdlc?sslmode=disable'
            raise ValueError('Original database Pod changed during read-only observation')
        self.update(lambda c: c['database'].update(refused='statement-timeout'))
        with self.assertRaises(repository_drain.InspectionUnavailable) as raised:
            rotation.inspect_quiescence(self.adapter(database=closing_fails), HOME)
        self.assertEqual(raised.exception.reason, 'statement-timeout')
        self.update(lambda c: c['database'].update(refused=None))
        with self.assertRaises(repository_drain.InspectionUnavailable) as raised:
            rotation.inspect_quiescence(self.adapter(database=closing_fails), HOME)
        self.assertEqual(raised.exception.reason, 'port-forward-failed')


class AbandonTests(RotationHarness):
    """Issue #1686: rotate --abandon archives an interrupted rotation that
    changed nothing durable, and only that."""

    def timed_out(self):
        """A rotation whose drain timed out (and restored intake): the state
        the I6 run left."""
        self.update(lambda c: c['database']['busy'].update({HOME: {'executions': 1}}))
        token = self.planned(timeout=1)['confirm']
        with self.assertRaises(repository_drain.DrainTimeout):
            self.run_rotation(confirm=token, timeout=1)
        self.update(lambda c: c['database']['busy'].pop(HOME))
        self.before = self.cluster()
        return token

    def abandoned(self, token, adapter=None):
        stdout, stderr = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            try:
                return rotation.abandon(adapter or self.adapter(), token)
            finally:
                self.outputs = getattr(self, 'outputs', '') + stdout.getvalue() + stderr.getvalue()

    def assert_kept(self, token, pattern, kept=None, glob=True, **kwargs):
        with self.assertRaisesRegex(rotation.Refused, pattern):
            self.abandoned(token, **kwargs)
        intent = rotation.read_intent(self.state)
        self.assertIsNotNone(intent, 'a refused abandon removed the intent')
        self.assertEqual(intent['planDigest'], kept or token)
        if glob:
            self.assertFalse(list((self.state / rotation.ABANDONED).glob((kept or token) + '*')))

    def test_abandon_after_a_drain_timeout_releases_the_write_block(self):
        token = self.timed_out()
        with self.assertRaisesRegex(rotation.Refused, '--abandon --confirm ' + token), contextlib.ExitStack() as stack:
            rotation.local_gate(self.state, SimpleNamespace(command='local', rotation_intent=None), stack)
        calls = len(self.cluster()['log'])
        result = self.abandoned(token)
        self.assertEqual((result['abandoned'], result['planDigest'], result['phase'], result['completed']),
                         (True, token, 'drain', ['snapshot', 'validate']))
        self.assertTrue(result['checked']['snapshot'])
        self.assertIs(result['checked']['intakePaused'], False)
        # Host side only: it read the cluster and ran no migrator, Helm upgrade or gh.
        tools = {entry[0] for entry in self.cluster()['log'][calls:]}
        self.assertTrue(tools <= {'kubectl', 'helm'}, tools)
        self.assertFalse([entry for entry in self.cluster()['log'][calls:] if 'upgrade' in entry or 'port-forward' in entry])
        after = self.cluster()
        self.assertEqual(after['release'], self.before['release'])
        self.assertEqual(after['configmaps'], self.before['configmaps'])
        self.assertEqual(after['secrets'], self.before['secrets'])
        self.assertIsNone(rotation.read_intent(self.state))
        # The audit record: the intent, archived as abandoned with what was checked.
        record = json.loads(Path(result['record']).read_text())
        self.assertEqual(Path(result['record']).parent, self.state / rotation.ABANDONED)
        self.assertTrue(Path(result['record']).name.startswith(token + '-'))
        self.assertEqual(record['planDigest'], token)
        self.assertEqual(record['abandoned']['version'], rotation.ABANDON_VERSION)
        self.assertEqual((record['abandoned']['actor'], record['abandoned']['phase'], record['abandoned']['completed']),
                         (rotation.ACTOR, 'drain', ['snapshot', 'validate']))
        self.assertEqual(record['abandoned']['checked'], result['checked'])
        self.assertIn('abandoned plan ' + token, self.outputs)
        # It is not a finished rotation: neither history nor a restore source.
        self.assertEqual(rotation.archived(self.state), [])
        self.assertIsNone(rotation.binding_summary(self.state, HOME)['interrupted'])
        # Writes are allowed again, and a new rotation runs.
        with contextlib.ExitStack() as stack:
            rotation.local_gate(self.state, SimpleNamespace(command='local', rotation_intent=None), stack)
        self.assert_rotated(self.confirmed())
        self.assert_no_sentinel()

    def test_abandon_after_a_crash_before_the_snapshot(self):
        for phase, after in (('validate', False), ('validate', True), ('snapshot', False)):
            with self.subTest(phase=phase, after=after):
                self.setUp()
                token = self.planned()['confirm']
                with ResumeTests.crash_at(self, phase, after), self.assertRaises(Crash):
                    self.run_rotation(confirm=token)
                result = self.abandoned(token)
                self.assertFalse(result['checked']['snapshot'])
                self.assertIsNone(rotation.read_intent(self.state))

    def test_abandon_after_a_crash_after_the_snapshot_checks_it(self):
        # A crash at the start of the drain: the snapshot is recorded.
        token = self.planned()['confirm']
        with ResumeTests.crash_at(self, 'drain', False), self.assertRaises(Crash):
            self.run_rotation(confirm=token)
        self.assertTrue(self.abandoned(token)['checked']['snapshot'])

    def test_abandon_refuses_once_a_durable_phase_may_have_run(self):
        for phase, after in (('credentials', False), ('credentials', True), ('identities', False)):
            with self.subTest(phase=phase, after=after):
                self.setUp()
                token = self.planned()['confirm']
                with ResumeTests.crash_at(self, phase, after), self.assertRaises(Crash):
                    self.run_rotation(confirm=token)
                self.assert_kept(token, 'a durable phase may have run, so it cannot be abandoned; resume it')
                # And the write refusal does not point to --abandon.
                with self.assertRaises(rotation.Refused) as raised, contextlib.ExitStack() as stack:
                    rotation.local_gate(self.state, SimpleNamespace(command='local', rotation_intent=None), stack)
                self.assertNotIn('--abandon', str(raised.exception))
        # A drain that finished (intake paused) but was not recorded: the
        # live state differs from the snapshot.
        self.setUp()
        token = self.planned()['confirm']
        with ResumeTests.crash_at(self, 'drain', True), self.assertRaises(Crash):
            self.run_rotation(confirm=token)
        self.assert_kept(token, 'Intake is paused, but it was running')

    def test_abandon_refuses_a_completed_set_beyond_the_effect_free_phases(self):
        token = self.timed_out()
        intent = rotation.read_intent(self.state)
        intent['completed']['drain'] = {'quiescent': True}
        rotation.save(self.adapter(), intent)
        self.assert_kept(token, 'completed: drain, snapshot, validate')

    def test_abandon_refuses_an_interrupted_drain_that_left_intake_paused(self):
        token = self.planned()['confirm']

        def paused_then_killed(values, apply, *args, **kwargs):
            apply(repository_drain.drain_values(values))
            raise Crash('killed while draining')
        with self.assertRaises(Crash):
            self.run_rotation(confirm=token, context={'drain': paused_then_killed})
        self.assert_kept(token, 'Intake is paused, but it was running when the rotation took its snapshot')

    def test_abandon_refuses_any_difference_from_the_snapshot(self):
        def changed_values(c):
            c['release']['extra'] = {'changed': True}

        def changed_policy(c):
            c['configmaps']['ai-sdlc-authority']['data']['policy.json'] = json.dumps(policy(HOME, project='f' * 64),
                                                                                     sort_keys=True)

        def changed_intake(c):
            c['configmaps']['ai-sdlc-intake']['data']['config.json'] = intake_config(TARGET)

        def changed_credential(c):
            c['secrets']['ai-sdlc-github-client']['metadata']['resourceVersion'] = '11'

        def rescoped_credential(c):
            c['secrets']['ai-sdlc-publication-client'] = secret('ai-sdlc-publication-client',
                                                                {'credential.json': credential(TARGET)})

        def intake_scaled_down(c):
            c['deployments']['ai-sdlc-intake']['spec']['replicas'] = 0

        def intake_missing(c):
            del c['deployments']['ai-sdlc-intake']

        def snapshot_tampered(c):
            path = Path(rotation.read_intent(self.state)['completed']['snapshot']['path'])
            binding = json.loads(path.read_text())
            binding['intake']['configSHA256'] = '0' * 64
            path.write_text(json.dumps(binding))

        def snapshot_removed(c):
            os.unlink(rotation.read_intent(self.state)['completed']['snapshot']['path'])
        for change, pattern in ((changed_values, 'release values differ from the snapshot'),
                                (changed_policy, 'no longer the one the rotation planned from'),
                                (changed_intake, 'intake configuration differs from the snapshot'),
                                (changed_credential, 'GitHub credentials changed since the snapshot'),
                                (rescoped_credential, 'GitHub credentials changed since the snapshot'),
                                (intake_scaled_down, 'intake deployment is scaled to zero'),
                                (intake_missing, 'intake deployment is missing'),
                                (snapshot_tampered, 'snapshot the rotation recorded is missing or changed'),
                                (snapshot_removed, 'snapshot the rotation recorded is missing or changed')):
            with self.subTest(change=change.__name__):
                self.setUp()
                token = self.timed_out()
                self.update(change)
                self.assert_kept(token, pattern)

    def test_abandon_refuses_a_phase_beyond_the_drain_or_unknown_phases(self):
        token = self.timed_out()
        intent = rotation.read_intent(self.state)
        # Interrupted at the credentials phase with only effect-free phases
        # recorded (a lost record): a credential may be half re-scoped.
        rotation.save(self.adapter(), dict(intent, phase='credentials'))
        self.assert_kept(token, 'reached phase credentials')
        # A plan whose phases do not start validate, snapshot, drain.
        plan_ = dict(intent['plan'], phases=['snapshot', 'validate', 'drain'] + intent['plan']['phases'][3:])
        changed = dict(intent, plan=plan_, planDigest=rotation.digest(plan_), phase='drain')
        rotation.save(self.adapter(), changed)
        self.assert_kept(changed['planDigest'], 'cannot be abandoned')

    def test_abandon_refuses_another_cluster_than_the_planned_one(self):
        token = self.timed_out()
        # The cluster was recreated and re-owned: its identity is consistent,
        # but not the one the rotation planned on.
        self.update(lambda c: c.update(uid='cluster-uid-2'))
        (self.state / 'ownership.json').write_text(json.dumps({'cluster': 'rot', 'provider': 'podman',
                                                               'clusterUID': 'cluster-uid-2'}))
        self.assert_kept(token, 'Cluster identity changed since the plan')

    def test_each_attempt_keeps_its_own_record(self):
        # The same inputs can give the same plan digest again: records are
        # named by digest and the attempt's start.
        with patch.object(rotation, 'utc_now', return_value='2026-12-23T16:00:00Z'):
            token = self.timed_out()
        first = self.abandoned(token)
        self.assertTrue(first['record'].endswith(token + '-2026-12-23T160000Z.json'))
        with patch.object(rotation, 'utc_now', return_value='2026-12-23T16:05:00Z'):
            second_token = self.timed_out()
        second = self.abandoned(second_token)
        self.assertNotEqual(first['record'], second['record'])
        self.assertEqual(len(list((self.state / rotation.ABANDONED).iterdir())), 2)

    def test_an_abandon_interrupted_after_its_record_finishes_on_retry(self):
        token = self.timed_out()
        with patch.object(rotation.os, 'unlink', side_effect=Crash('after the record')), self.assertRaises(Crash):
            self.abandoned(token)
        record, = (self.state / rotation.ABANDONED).iterdir()
        kept = record.read_text()
        self.assertIsNotNone(rotation.read_intent(self.state))
        result = self.abandoned(token)
        self.assertEqual((result['record'], record.read_text()), (str(record), kept), 'the record is kept as written')
        self.assertIsNone(rotation.read_intent(self.state))

    def test_another_record_under_the_same_name_is_never_overwritten(self):
        token = self.timed_out()
        started = rotation.read_intent(self.state)['startedAt']
        directory = rotation.private_dir(self.state / rotation.ABANDONED)
        taken = directory / (token + '-' + started.replace(':', '') + '.json')
        for other in ({'planDigest': token, 'startedAt': 'another attempt', 'abandoned': {}},
                      {'planDigest': '0' * 64, 'startedAt': started, 'abandoned': {}},
                      {'planDigest': token, 'startedAt': started}, ['not a record']):
            with self.subTest(other=other):
                taken.write_text(json.dumps(other))
                self.assert_kept(token, 'Another abandoned rotation record has this name', glob=False)
                self.assertEqual(json.loads(taken.read_text()), other)

    def test_abandon_needs_the_interrupted_rotation_and_its_token(self):
        with self.assertRaisesRegex(rotation.Refused, 'No interrupted repository rotation to abandon'):
            self.abandoned('0' * 64)
        token = self.timed_out()
        self.assert_kept('0' * 64, 'plan-digest token does not match', kept=token)
        self.update(lambda c: c.update(uid='another-cluster'))
        self.assert_kept(token, 'Cluster identity differs')

    def test_abandon_holds_the_rotation_lock(self):
        token = self.timed_out()
        with rotation.rotation_lock(self.state):
            self.assert_kept(token, 'is running')

    def test_the_front_door_takes_only_the_confirm_token(self):
        token = self.timed_out()
        base = dict(to=None, restore=False, abandon=True, project_manifest=None, plan=False, confirm=token, resume=False,
                    park_awaiting_merge=False, drain_timeout=repository_drain.DEFAULT_TIMEOUT_SECONDS)
        for override in ({'project_manifest': self.manifest}, {'plan': True}, {'resume': True},
                         {'park_awaiting_merge': True}, {'drain_timeout': 5}, {'confirm': None}):
            with self.subTest(override=override):
                with self.assertRaisesRegex(rotation.Refused, '--abandon'):
                    rotation.run_from_args(self.adapter(), SimpleNamespace(**dict(base, **override)))
        self.assertIsNotNone(rotation.read_intent(self.state))
        with contextlib.redirect_stderr(io.StringIO()):
            self.assertTrue(rotation.run_from_args(self.adapter(), SimpleNamespace(**base))['abandoned'])
        # --to, --restore and --abandon exclude each other.
        import argparse
        parser = argparse.ArgumentParser()
        rotation.add_arguments(parser)
        with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            parser.parse_args(['--abandon', '--restore', '--confirm', token])
        self.assertTrue(parser.parse_args(['--abandon', '--confirm', token]).abandon)

    def test_a_resume_refusal_points_to_abandon_only_when_it_applies(self):
        token = self.timed_out()
        with self.assertRaisesRegex(rotation.Refused, 'must be resumed first.*--abandon --confirm ' + token):
            self.planned()


class InstallerIdentityContractTests(RotationHarness):
    """#1686: on OpenShift a confirmed rotation, a restore and an abandon run
    their kubectl and Helm calls as the installer identity (the session
    openshift_up binds; --abandon and --plan as the operator credential,
    cluster-admin by default). Every call those paths issue, on the stubbed
    cluster, is mapped (fail closed: an unmapped form fails) to its API
    verb, resource, subresource and name, and must be granted by the
    installer's rules in its scope."""

    restore_plan = RestoreTests.restore_plan
    restored = RestoreTests.restored

    # kubectl get KIND -> (API group, resource)
    KINDS = {'namespace': ('', 'namespaces'), 'configmap': ('', 'configmaps'), 'secret': ('', 'secrets'),
             'deployment': ('apps', 'deployments'), 'pod': ('', 'pods')}

    def requests(self, entry):
        """[(group, resource, verb, namespace or None, name or None)] of one logged call."""
        tool, args = entry[0], rotation_fake_strip(entry[1:])
        if tool == 'helm':
            if args[:3] == ['get', 'values', 'ai-sdlc']:
                # Helm reads its release from Secrets in the namespace.
                return [('', 'secrets', verb, 'ai-sdlc-runtime', None) for verb in ('get', 'list')]
            if args[:2] == ['upgrade', 'ai-sdlc']:
                # The chart's own objects are the install tier's grants (up
                # runs the same upgrade as this identity); its storage:
                return [('', 'secrets', verb, 'ai-sdlc-runtime', None) for verb in ('get', 'list', 'create', 'update')]
            self.fail('unmapped helm call: %r' % (args,))
        if tool == 'kubectl':
            namespace = args[args.index('-n') + 1] if '-n' in args else None
            words = [a for i, a in enumerate(args) if a != '-n' and (i == 0 or args[i - 1] != '-n')
                     and not a.startswith('--')]
            if words[0] == 'get' and words[1] in self.KINDS:
                group, resource = self.KINDS[words[1]]
                return [(group, resource, 'get', None if resource == 'namespaces' else namespace, words[2])]
            if words[:2] == ['replace', '-f']:
                # The credential Secret re-scope (github_client.rescope): the
                # Secret on stdin is one of the runtime's credentials.
                self.assertIn(namespace, (None, 'ai-sdlc-runtime'))
                return [('', 'secrets', 'update', 'ai-sdlc-runtime', None)]
            if words[0] == 'annotate' and words[1] == 'configmap':
                return [('', 'configmaps', 'patch', namespace, words[2])]
            if words[0] == 'port-forward':
                kind, name = words[1].split('/', 1)
                self.assertEqual(kind, 'pod')
                return [('', 'pods/portforward', verb, namespace, name) for verb in ('create', 'get')]
        self.fail('unmapped %s call: %r' % (tool, args))

    def granted(self, request):
        import openshift_installer_identity as identity
        group, resource, verb, namespace, name = request
        if namespace is None:
            rules = identity.RULES
        else:
            self.assertEqual(namespace, identity.RUNTIME_NAMESPACE)
            rules = identity.NAMESPACED_RULES + identity.LOCAL_RULES[identity.RUNTIME_NAMESPACE]
        for groups, resources, verbs, names, _ in rules:
            if (group in groups and resource in resources and verb in verbs
                    and (not names or (isinstance(names, tuple) and name in names))):
                return True
        return False

    def test_every_call_of_a_rotation_a_restore_and_an_abandon_is_granted_to_the_installer(self):
        self.confirmed()
        self.restored()
        # An abandoned rotation after a drain timeout.
        self.update(lambda c: c['database']['busy'].update({HOME: {'executions': 1}}))
        token = self.planned(timeout=1)['confirm']
        with self.assertRaises(repository_drain.DrainTimeout):
            self.run_rotation(confirm=token, timeout=1)
        with contextlib.redirect_stderr(io.StringIO()):
            rotation.abandon(self.adapter(), token)
        seen = set()
        for entry in self.cluster()['log']:
            if entry[0] in ('podman', 'gh'):
                continue  # not the cluster API
            for request in self.requests(entry):
                seen.add(request)
                self.assertTrue(self.granted(request), 'not granted to the installer identity: %r' % (request,))
        # The calls #1686 was about are among them.
        self.assertIn(('', 'pods/portforward', 'create', 'ai-sdlc-runtime', 'ai-sdlc-postgres-0'), seen)
        self.assertIn(('', 'secrets', 'get', 'ai-sdlc-runtime', 'ai-sdlc-postgres-app'), seen)
        self.assertIn(('', 'pods', 'get', 'ai-sdlc-runtime', 'ai-sdlc-postgres-0'), seen)

    def test_the_forward_grant_is_scoped_to_the_database_pod(self):
        self.assertTrue(self.granted(('', 'pods/portforward', 'create', 'ai-sdlc-runtime', 'ai-sdlc-postgres-0')))
        self.assertFalse(self.granted(('', 'pods/portforward', 'create', 'ai-sdlc-runtime', 'ai-sdlc-intake-0')))
        self.assertFalse(self.granted(('', 'pods/portforward', 'delete', 'ai-sdlc-runtime', 'ai-sdlc-postgres-0')))


def rotation_fake_strip(args):
    """The fake tools' own flag stripping (the kubeconfig and context)."""
    result, skip = [], False
    for arg in args:
        if skip:
            skip = False
        elif arg in ('--kubeconfig', '--context', '--kube-context', '--request-timeout'):
            skip = True
        else:
            result.append(arg)
    return result


class LocalAbandonFrontDoorTests(unittest.TestCase):
    """#1686: the local front door's --abandon needs no gh CLI path (it
    reaches no forge) and only its --confirm token."""

    setUp = LocalOverlayTests.setUp

    def test_abandon_skips_the_publication_credential_path_check(self):
        seen = {}

        def fake_abandon(adapter, confirm):
            seen.update(confirm=confirm, cluster=adapter.cluster)
            return {'abandoned': True}
        with patch.object(rotation, 'abandon', fake_abandon), contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(install.main(['repository', 'rotate', '--config', str(self.config), '--abandon',
                                           '--confirm', 'f' * 64]), 0)
        self.assertEqual(seen, {'confirm': 'f' * 64, 'cluster': 'rot'})


# --- #1689: the installed generator tool budget ----------------------------------

def execution_config(calls=None, seconds=None, generation_seconds=900):
    """An installed execution configuration (the ai-sdlc-execution ConfigMap's
    config.json) as candidate_install renders the budget fields."""
    import candidate_install
    config = {'version': 'ai-sdlc.candidate-runtime/v1',
              'profile': {'version': 'ai-sdlc.executor-profile/v1', 'model': 'codex-cli', 'maxSteps': 24,
                          'maxSeconds': generation_seconds, 'maxTokens': 4096},
              'model': {'Limits': {'Calls': 16, 'InputBytes': 2097152, 'OutputBytes': 4194304}, 'ResponseLimit': 262144}}
    values = {'candidate': {'configJSON': json.dumps(config, sort_keys=True)}}
    if calls is not None:
        candidate_install.apply_generation_tools(values, *candidate_install.tool_options(calls, seconds))
    return values


def openshift_tools_home(**extra):
    """The I6 home on OpenShift: generator tools on (4 calls, 600 s) over the
    home manifest's tekton.tools, no delivery."""
    import openshift_up
    spec = {'repository': HOME, 'profile': 'verification', 'projectManifest': str(HOME_MANIFEST),
            'environment': ENVIRONMENT, 'independentReview': True, 'publication': True, 'merge': True,
            'reviewRepair': True, 'tektonCI': True, 'githubAuth': 'gh-cli', 'generationSeconds': 900,
            'generationToolCalls': 4, 'generationToolSeconds': 600, **extra}
    config = {'apiVersion': openshift_up.API_VERSION, 'kind': openshift_up.KIND, 'cluster': 'rot',
              'kubeconfig': '/nonexistent/kubeconfig', 'context': 'admin', 'install': spec}
    openshift_up.validate(config)
    return config


class ToolBudgetRotationTests(RotationHarness):
    """#1689: a home installed with generator tools rotates to a target whose
    manifest declares no tekton.tools (the go evaluation template) and back.
    The variant is the OpenShift overlay's; the stubbed installer run applies
    the installer's own budget guard (candidate_install.
    require_unchanged_tool_budget) to the variant against the installed
    execution configuration, as phase 4 does on the cluster."""

    restore_plan = RestoreTests.restore_plan
    restored = RestoreTests.restored

    def setUp(self):
        super().setUp()
        self.openshift = openshift_tools_home()
        self.installed(execution_config(4, 600))
        self.budget_runs = []

    def installed(self, values):
        def change(cluster):
            cluster['configmaps']['ai-sdlc-execution'] = {
                'metadata': {'name': 'ai-sdlc-execution'}, 'data': {'config.json': values['candidate']['configJSON']}}
        self.update(change)

    def flags(self):
        import openshift_up
        return openshift_up.install_section_options(self.openshift)

    def adapter(self, **override):
        values = dict(platform='openshift', configuration=rotation.digest(self.openshift))
        values.update(override)
        return super().adapter(**values)

    def variant(self, target, manifest, home, delivery_grant=None):
        import openshift_up
        document = openshift_up.rotation_variant(self.openshift, target, manifest, home, delivery_grant)
        return document, install_rotation.rotation_variant(self.flags(), target, manifest, home, delivery_grant)

    def install(self, document_path, token):
        """The installer's budget guard on the variant, then the harness's
        installer run on its repository and manifest."""
        import candidate_install
        spec = json.loads(Path(document_path).read_text())['install']
        desired = execution_config(spec.get('generationToolCalls'), spec.get('generationToolSeconds'),
                                   spec.get('generationSeconds', 600))
        raw = json.dumps(self.cluster()['configmaps'].get('ai-sdlc-execution') or {})
        with patch.object(candidate_install, 'installed_execution_config',
                          lambda kubectl: candidate_install.execution_config_document(raw)):
            try:
                candidate_install.require_unchanged_tool_budget(KUBECTL, desired)
            except ValueError as error:
                self.budget_runs.append(str(error))
                raise rotation.Refused('./install.sh local failed under the rotation (exit 1); resume once the cause '
                                       'is fixed') from None
        self.budget_runs.append('kept')
        flat = Path(document_path).with_name('flat-' + Path(document_path).name)
        flat.write_text(json.dumps({'repository': spec['repository'], 'projectManifest': spec['projectManifest']}))
        return super().install(flat, token)

    def variant_document(self, repository_):
        return json.loads((self.state / rotation.BINDINGS / 'variants' / (rotation.binding_name(repository_) + '.json'))
                          .read_text())

    def test_the_target_manifest_declares_no_tools(self):
        import candidate_install
        self.assertEqual(candidate_install.manifest_tools(json.loads(self.manifest.read_text())), [])
        self.assertEqual(candidate_install.manifest_tools(json.loads(HOME_MANIFEST.read_text())), ['build_test'])

    def test_the_budget_is_kept_rotating_out_and_restoring(self):
        planned = self.planned()['plan']
        self.assertEqual({flag: planned['variant']['options'][flag] for flag in ('--generation-tool-calls',
                                                                               '--generation-tool-seconds')},
                         {'--generation-tool-calls': 4, '--generation-tool-seconds': 600})
        self.assertFalse({'--generation-tool-calls', '--generation-tool-seconds'} & set(planned['variant']['dropped']))
        self.assert_rotated(self.confirmed())
        spec = self.variant_document(TARGET)['install']
        self.assertEqual((spec['generationToolCalls'], spec['generationToolSeconds']), (4, 600))
        self.assertEqual(self.budget_runs, ['kept'])
        result = self.restored()
        self.assertEqual(result['target'], HOME)
        spec = self.variant_document(HOME)['install']
        self.assertEqual((spec['generationToolCalls'], spec['generationToolSeconds']), (4, 600))
        self.assertEqual(self.budget_runs, ['kept', 'kept'])
        self.assert_no_sentinel()

    def old_rules(self):
        """install_rotation.RULES as the release before #1689 had them: the
        tool budget kept only for a target manifest with tekton.tools."""
        import candidate_install
        return patch.object(install_rotation, 'RULES', tuple(
            install_rotation.Rule(rule.flags, lambda manifest: bool(candidate_install.manifest_tools(manifest)),
                                  rule.reason) if rule.action == install_rotation.KEEP else rule
            for rule in install_rotation.RULES))

    def test_a_variant_that_drops_the_budget_is_refused_at_plan(self):
        with self.old_rules():
            with self.assertRaisesRegex(rotation.Refused, r'\(immutable-option-dropped: --generation-tool-calls, '
                                                          r'--generation-tool-seconds\)'):
                self.planned()
            self.assert_refused('immutable-option-dropped')
        self.assertEqual(self.budget_runs, [])
        # Only the read-only home read (#1757 S8b: helm get values for the
        # migrator image, then inspect-repository-home) reached helm or podman.
        self.assertFalse([entry for entry in self.cluster()['log'] if entry[0] in ('helm', 'podman')
                          and entry[-1] != 'inspect-repository-home' and 'get' not in entry])

    def test_an_installation_that_differs_from_the_configuration_is_refused_at_plan(self):
        # The configuration repeats 4 x 600 s; the installation holds other budgets.
        for installed, names in ((execution_config(2, 600), 'tools'), (execution_config(4, 300), 'tools'),
                                 (execution_config(), 'tools'), (execution_config(4, 300, 600), 'maxSeconds, tools')):
            with self.subTest(names=names, installed=installed['candidate']['configJSON']):
                self.setUp()
                self.installed(installed)
                self.assert_refused(r'\(installed-bound-differs: ' + names + r'\): Installed ')
                self.assertEqual(self.budget_runs, [])
        # A configuration that omits the budget an installation holds.
        self.setUp()
        self.openshift = openshift_tools_home()
        for key in ('generationToolCalls', 'generationToolSeconds'):
            self.openshift['install'].pop(key)
        self.assert_refused(r'\(installed-bound-differs: tools\): Installed generator tool budget differs')
        # A malformed installed configuration is refused, never interpreted.
        self.setUp()
        self.update(lambda c: c['configmaps']['ai-sdlc-execution']['data'].update({'config.json': '{"profile": 1}'}))
        self.assert_refused(r'\(installed-bound-differs\): Installed execution configuration is malformed')

    def test_phase_0_checks_the_installation_again_before_the_credentials(self):
        token = self.planned()['confirm']
        original = rotation.PHASE_FUNCTIONS['validate']

        def changed_then_validate(adapter, intent, context):
            self.installed(execution_config(2, 600))
            return original(adapter, intent, context)
        with patch.dict(rotation.PHASE_FUNCTIONS, {'validate': changed_then_validate}), \
                self.assertRaisesRegex(rotation.Refused, r'installed-bound-differs: tools'):
            self.run_rotation(confirm=token)
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'validate')
        for name in rotation.CREDENTIALS:
            stored = json.loads(base64.b64decode(self.cluster()['secrets'][name]['data']['credential.json']))
            self.assertEqual(stored['repository'], HOME, 'the credentials were not re-scoped')

    def test_every_resume_rechecks_the_installation_until_the_installer_ran(self):
        """CodeRabbit on #1691: an intent that dropped nothing is checked on
        resume too, before any further phase, while its installer run is
        still to come; after it, an applied rotation is never stranded."""
        token = self.planned()['confirm']
        with ResumeTests.crash_at(self, 'drain', True), self.assertRaises(Crash):
            self.run_rotation(confirm=token)
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'drain')
        self.assertNotIn('variantCorrection', rotation.read_intent(self.state))
        self.installed(execution_config(2, 600))
        with self.assertRaisesRegex(rotation.Refused, r'installed-bound-differs: tools'):
            self.run_rotation(resume=True, confirm=token)
        intent = rotation.read_intent(self.state)
        self.assertEqual(intent['phase'], 'drain')
        self.assertNotIn('variantCorrection', intent, 'the recheck writes nothing')
        for name in rotation.CREDENTIALS:
            stored = json.loads(base64.b64decode(self.cluster()['secrets'][name]['data']['credential.json']))
            self.assertEqual(stored['repository'], HOME, 'the credentials were not re-scoped')
        self.assertEqual(self.budget_runs, [])
        # Restored: the rotation resumes and completes.
        self.installed(execution_config(4, 600))
        self.assert_rotated(self.run_rotation(resume=True, confirm=token))

    def test_the_resume_recheck_needs_the_validated_manifest_and_the_planned_variant(self):
        token = self.planned()['confirm']
        with ResumeTests.crash_at(self, 'drain', False), self.assertRaises(Crash):
            self.run_rotation(confirm=token)
        derive = self.variant

        def widened(target, manifest, home):
            document, variant = derive(target, manifest, home)
            return document, variant._replace(options=dict(variant.options, **{'--independent-review': False}))
        self.variant = widened
        with self.assertRaisesRegex(rotation.Refused, 'rotation variant changed since the plan'):
            self.run_rotation(resume=True, confirm=token)
        self.variant = derive
        validated = rotation.read_intent(self.state)['completed']['validate']
        manifest = json.loads(Path(validated['manifestPath']).read_text())
        manifest['merge']['requiredApprovals'] = 3
        rotation.write_state(Path(validated['manifestPath']), manifest)
        with self.assertRaisesRegex(rotation.Refused, 'validated target manifest changed since phase 0'):
            self.run_rotation(resume=True, confirm=token)
        self.assertEqual(self.budget_runs, [])

    def test_a_resume_after_the_installer_ran_is_not_rechecked(self):
        token = self.planned()['confirm']
        with ResumeTests.crash_at(self, 'verify', False), self.assertRaises(Crash):
            self.run_rotation(confirm=token)
        self.assertIn('upgrade', rotation.read_intent(self.state)['completed'])
        self.installed(execution_config(2, 600))
        self.assert_rotated(self.run_rotation(resume=True, confirm=token))

    def test_an_omitted_kata_window_without_room_is_refused_at_plan(self):
        import test_install_rotation
        upstream = self.root / 'upstream-480.json'
        upstream.write_text(json.dumps(dict(test_install_rotation.UPSTREAM, callSeconds=480, seconds=300)))
        self.openshift = openshift_tools_home(runtimeClass='kata', modelUpstream=str(upstream))
        for key in ('generationToolSeconds', 'generationSeconds'):
            del self.openshift['install'][key]
        installed = execution_config(4, 120, 600)
        config = json.loads(installed['candidate']['configJSON'])
        config['profile']['callSeconds'] = 480
        config['model']['Limits'] = {'Calls': 24, 'InputBytes': 4194304, 'OutputBytes': 24 * 262144}
        config['placement'] = {'RuntimeClass': 'kata'}
        self.installed({'candidate': {'configJSON': json.dumps(config)}})
        self.assert_refused(r'cannot be compared .*installed-bound-differs\): A generator tool call of 300 s leaves '
                            r'no room')
        self.assertEqual(self.budget_runs, [])

    def old_release_intent(self):
        """Reproduce the live I6 state with the pre-#1689 release: its plan
        drops the budget, phases 0-3 pass, and the installer refuses phase 4
        after the credentials were re-scoped. Returns the confirm token."""
        with self.old_rules(), patch.object(rotation, 'require_immutable_kept', lambda adapter, options: None):
            token = self.planned()['confirm']
            with self.assertRaisesRegex(rotation.Refused, 'install.sh local failed under the rotation'):
                self.run_rotation(confirm=token)
        intent = rotation.read_intent(self.state)
        self.assertEqual(intent['phase'], 'identities')
        self.assertEqual(sorted(intent['completed']), ['credentials', 'drain', 'snapshot', 'validate'])
        self.assertIn('--generation-tool-calls', intent['plan']['variant']['dropped'])
        self.assertNotIn('--generation-tool-calls', intent['plan']['variant']['options'])
        self.assertNotIn('variantCorrection', intent)
        self.assertNotIn('generationToolCalls', self.variant_document(TARGET)['install'])
        self.assertEqual(self.budget_runs, ['Installed generator tool budget differs; repeat the recorded '
                                            '--generation-tool-calls and --generation-tool-seconds (none when tools '
                                            'are off). No runtime transition changes it: changing an installed budget '
                                            'requires a reinstallation'])
        for name in rotation.CREDENTIALS:
            stored = json.loads(base64.b64decode(self.cluster()['secrets'][name]['data']['credential.json']))
            self.assertEqual(stored['repository'], TARGET, 'the old release re-scoped the credentials first')
        self.assertTrue(self.cluster()['release']['runtime']['intakePaused'], 'intake stays paused')
        return token

    def test_an_intent_the_old_release_left_at_identities_resumes_with_its_own_token(self):
        token = self.old_release_intent()
        before = rotation.read_intent(self.state)
        # The fixed derivation plans a different digest for the same inputs,
        # so the stuck intent is resumed with its own token, never re-planned.
        with self.assertRaisesRegex(rotation.Refused, 'must be resumed first: --resume --confirm ' + token):
            self.planned()
        result = self.run_rotation(resume=True, confirm=token)
        self.assert_rotated(result)
        self.assertEqual(result['planDigest'], token)
        self.assertEqual(self.budget_runs[1:], ['kept'])
        spec = self.variant_document(TARGET)['install']
        self.assertEqual((spec['generationToolCalls'], spec['generationToolSeconds']), (4, 600))
        finished = json.loads((self.state / rotation.HISTORY / (token + '.json')).read_text())
        self.assertEqual(finished['plan'], before['plan'], 'the confirmed plan is never rewritten')
        self.assertEqual(finished['variantCorrection'], {
            'issue': 1689, 'undropped': ['--generation-tool-calls', '--generation-tool-seconds'],
            'restored': {'--generation-tool-calls': 4, '--generation-tool-seconds': 600},
            'previousVariantSHA256': before['completed']['validate']['variantSHA256']})
        self.assertNotEqual(finished['completed']['validate']['variantSHA256'],
                            before['completed']['validate']['variantSHA256'])
        # Then home again, under the fixed plan.
        self.assertEqual(self.restored()['target'], HOME)
        self.assertEqual(self.budget_runs[1:], ['kept', 'kept'])
        self.assert_no_sentinel()

    def test_a_corrected_resume_interrupted_again_resumes(self):
        token = self.old_release_intent()
        self.install_failure = Crash('installer')
        with self.assertRaises(Crash):
            self.run_rotation(resume=True, confirm=token)
        first = rotation.read_intent(self.state)['variantCorrection']
        self.assert_rotated(self.run_rotation(resume=True, confirm=token))
        finished = json.loads((self.state / rotation.HISTORY / (token + '.json')).read_text())
        self.assertEqual(finished['variantCorrection'], first, 'the first correction, and its previous digest, stay')

    def test_a_recorded_correction_that_differs_is_refused(self):
        # Defence in depth: the same-inputs check makes the correction
        # deterministic, so a recorded one that differs was edited.
        token = self.old_release_intent()
        self.install_failure = Crash('installer')
        with self.assertRaises(Crash):
            self.run_rotation(resume=True, confirm=token)
        intent = rotation.read_intent(self.state)
        intent['variantCorrection']['restored']['--generation-tool-calls'] = 2
        rotation.write_state(self.state / rotation.INTENT, intent)
        with self.assertRaisesRegex(rotation.Refused, 'records another variant correction'):
            self.run_rotation(resume=True, confirm=token)

    def test_the_correction_needs_the_planned_configuration_and_manifest(self):
        token = self.old_release_intent()
        # Another configuration is another plan: refused by the input check.
        self.openshift = openshift_tools_home(generationToolCalls=2)
        with self.assertRaisesRegex(rotation.Refused, 'same inputs as its plan'):
            self.run_rotation(resume=True, confirm=token)
        self.openshift = openshift_tools_home()
        # The validated manifest copy changed since phase 0.
        validated = rotation.read_intent(self.state)['completed']['validate']
        manifest = json.loads(Path(validated['manifestPath']).read_text())
        manifest['merge']['requiredApprovals'] = 3
        rotation.write_state(Path(validated['manifestPath']), manifest)
        with self.assertRaisesRegex(rotation.Refused, 'validated target manifest changed since phase 0'):
            self.run_rotation(resume=True, confirm=token)
        self.assertEqual(self.budget_runs[1:], [], 'no installer run')

    def test_the_correction_restores_only_the_dropped_immutable_options(self):
        token = self.old_release_intent()
        derive = self.variant

        def widened(target, manifest, home):
            # A derivation that would also change another option (a later
            # code change): never applied to the confirmed plan.
            document, variant = derive(target, manifest, home)
            return document, variant._replace(options=dict(variant.options, **{'--independent-review': False}))
        self.variant = widened
        with self.assertRaisesRegex(rotation.Refused, 'differs from the plan beyond the immutable options it restores'):
            self.run_rotation(resume=True, confirm=token)
        self.assertEqual(self.budget_runs[1:], [], 'no installer run')

    def test_the_correction_is_refused_when_the_installation_differs(self):
        token = self.old_release_intent()
        self.installed(execution_config(2, 600))
        with self.assertRaisesRegex(rotation.Refused, r'installed-bound-differs: tools'):
            self.run_rotation(resume=True, confirm=token)
        self.assertEqual(self.budget_runs[1:], [], 'no installer run')
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'identities')

    def test_an_old_intent_whose_configuration_omits_the_tool_window_resumes(self):
        # The window defaults (300 s here; 600 s on Kata): restored names only
        # the configured option, so the corrected variant is the plan's.
        self.openshift = openshift_tools_home()
        del self.openshift['install']['generationToolSeconds']
        self.installed(execution_config(4, 300))
        with self.old_rules(), patch.object(rotation, 'require_immutable_kept', lambda adapter, options: None):
            token = self.planned()['confirm']
            with self.assertRaisesRegex(rotation.Refused, 'install.sh local failed under the rotation'):
                self.run_rotation(confirm=token)
        intent = rotation.read_intent(self.state)
        self.assertEqual(intent['phase'], 'identities')
        self.assertIn('--generation-tool-seconds', intent['plan']['variant']['dropped'])
        self.assert_rotated(self.run_rotation(resume=True, confirm=token))
        finished = json.loads((self.state / rotation.HISTORY / (token + '.json')).read_text())
        self.assertEqual(finished['variantCorrection']['restored'], {'--generation-tool-calls': 4})
        self.assertEqual(finished['variantCorrection']['undropped'], ['--generation-tool-calls',
                                                                      '--generation-tool-seconds'])
        self.assertNotIn('generationToolSeconds', self.variant_document(TARGET)['install'])
        self.assertEqual(self.budget_runs[1:], ['kept'])

    def test_an_old_intent_interrupted_before_validate_resumes_with_the_correction(self):
        with self.old_rules(), patch.object(rotation, 'require_immutable_kept', lambda adapter, options: None):
            token = self.planned()['confirm']
            with ResumeTests.crash_at(self, 'validate', False), self.assertRaises(Crash):
                self.run_rotation(confirm=token)
        self.assertNotIn('validate', rotation.read_intent(self.state)['completed'])
        self.assert_rotated(self.run_rotation(resume=True, confirm=token))
        self.assertEqual(self.budget_runs, ['kept'])


class LocalModelUpstreamRotationTests(RotationHarness):
    """#1691 audit: on the local front door --model-upstream is a pass-through
    installer argument (LOCAL_EXTRA), not a LocalInstallation field. The plan
    check compares the installation with the installer run's effective
    arguments, pass-through included, so a local installation with a model
    upstream still rotates, and an upstream document that no longer selects
    the installed call window or model budget is refused at --plan."""

    def setUp(self):
        super().setUp()
        import candidate_install
        import test_install_rotation
        self.config = local_home(generationSeconds=900, generationSteps=32)
        self.upstream = self.root / 'upstream.json'
        self.upstream.write_text(json.dumps(test_install_rotation.UPSTREAM))
        self.installed_config = candidate_install.budget_config(900, 32, True)
        candidate_install.upstream_budget(self.installed_config, candidate_install.read_model_upstream(self.upstream))
        self.installed_config.update(version='ai-sdlc.candidate-runtime/v1')
        self.installed_config['profile']['version'] = 'ai-sdlc.executor-profile/v1'
        self.install_config(self.installed_config)

    def install_config(self, config):
        def change(cluster):
            cluster['configmaps']['ai-sdlc-execution'] = {
                'metadata': {'name': 'ai-sdlc-execution'}, 'data': {'config.json': json.dumps(config, sort_keys=True)}}
        self.update(change)

    def adapter(self, **override):
        values = dict(extra=('--model-upstream', str(self.upstream)))
        values.update(override)
        return super().adapter(**values)

    def test_a_local_installation_with_a_model_upstream_rotates(self):
        self.assertEqual(self.planned()['plan']['variant']['extra'], ['--model-upstream', str(self.upstream)])
        self.assert_rotated(self.confirmed())

    def test_without_the_pass_through_upstream_the_plan_cannot_match(self):
        with self.assertRaisesRegex(rotation.Refused, r'cannot be compared .*installed-bound-differs.*requires '
                                                      r'--model-upstream'):
            self.planned(adapter=self.adapter(extra=()))
        self.config = local_home(generationSeconds=900)
        with self.assertRaisesRegex(rotation.Refused, r'installed-bound-differs: maxSteps, callSeconds, model\.Limits'):
            self.planned(adapter=self.adapter(extra=()))

    def test_an_upstream_document_that_changed_since_the_install_is_refused_at_plan(self):
        import test_install_rotation
        self.upstream.write_text(json.dumps(dict(test_install_rotation.UPSTREAM, callSeconds=300, seconds=280)))
        self.assert_refused(r'installed-bound-differs: callSeconds\): Installed model service differs')
        self.upstream.write_text(json.dumps(test_install_rotation.UPSTREAM))
        limits = copy.deepcopy(self.installed_config)
        limits['model']['Limits']['Calls'] = 16
        self.install_config(limits)
        self.assert_refused(r'installed-bound-differs: model\.Limits\): Installed model budget differs')

    def test_effective_options_take_only_immutable_pass_through_flags(self):
        effective = rotation.effective_options
        self.assertEqual(effective({'--generation-seconds': 900}, ('--model-upstream', '/u.json', '--timeout', '20m',
                                                                   '--skip-model-probe')),
                         {'--generation-seconds': 900, '--model-upstream': '/u.json'})
        self.assertEqual(effective({'--model-upstream': '/a.json'}, ('--model-upstream', '/b.json')),
                         {'--model-upstream': '/b.json'})
        self.assertEqual(effective({}, ('--generation-steps', '32', '--codex-auth-file', '/c')), {'--generation-steps': 32})
        self.assertEqual(effective({}, ()), {})
        self.assertEqual(effective({}, ('--model-upstream',)), {}, 'a flag without its value is not taken')
        import candidate_install
        import install_options
        self.assertFalse([flag for flag in candidate_install.immutable_flags()
                          if install_options.BY_FLAG[flag].kind == install_options.FLAG], 'every immutable option takes a value')


# --- #1757 S2: the operator allowlist ------------------------------------------

import install_repository_allowlist as allowlist_command  # noqa: E402
import project_install  # noqa: E402

# A repository outside the built-in default (not the home, not an evaluation
# repository of the home's owner).
OTHER = 'os-santiago/rest-fights'


def allowlist_document(*entries, uid=UID):
    return {'clusterUID': uid, 'entries': sorted(entries, key=lambda e: e['repository'].encode()),
            'version': rotation.ALLOWLIST_DOCUMENT_VERSION}


def allowlist_entry(repository_, manifest_sha256, delivery=None):
    return {'delivery': delivery, 'manifestSHA256': manifest_sha256, 'repository': repository_}


class AllowlistHarness(RotationHarness):
    """The harness with a manifest for OTHER, write access to it, and helpers
    that record allowlist revisions in the stubbed database."""

    def setUp(self):
        super().setUp()
        self.other_manifest = self.root / 'other.project.json'
        self.other_manifest.write_text(json.dumps(eval_repos.fill(eval_repos.load_template('go'), OTHER)))
        self.push[OTHER] = True
        self.sleeps = []

    def other_sha(self):
        return rotation.manifest_digest(project_install.load(self.other_manifest, OTHER))

    def record(self, document):
        """Append a revision to the stubbed chain, as the migrator would."""
        text = rotation.canonical(document).decode()

        def change(cluster):
            revisions = cluster['database'].setdefault('allowlist', [])
            head = revisions[-1]['digest'] if revisions else rotation.ALLOWLIST_GENESIS
            revisions.append({'revision': len(revisions) + 1, 'document': text, 'digest': text_sha(text),
                              'previousDigest': head, 'actor': 'gh:operator', 'reason': 'fixture'})
        self.update(change)

    def allow_other(self, manifest_sha256=None, **kwargs):
        self.record(allowlist_document(allowlist_entry(OTHER, manifest_sha256 or self.other_sha()), **kwargs))

    def revisions(self):
        return self.cluster()['database'].get('allowlist', [])

    def change(self, action='add', target=OTHER, manifest=None, grant_delivery=False, reason='allow rest-fights', **kwargs):
        adapter = kwargs.pop('adapter', None) or self.adapter()
        if action == 'add' and manifest is None:
            manifest = self.other_manifest
        stdout, stderr = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            try:
                return allowlist_command.change(adapter, action, target, manifest, grant_delivery, reason,
                                                context={'sleep': self.sleeps.append}, **kwargs)
            finally:
                self.outputs = getattr(self, 'outputs', '') + stdout.getvalue() + stderr.getvalue()

    def confirmed_change(self, **kwargs):
        token = self.change(show_plan=True, **kwargs)['confirm']
        return self.change(confirm=token, **kwargs)

    def assert_change_refused(self, pattern, **kwargs):
        before = self.cluster()
        with self.assertRaisesRegex(rotation.Refused, pattern):
            self.confirmed_change(**kwargs)
        after = self.cluster()
        for document in (before, after):
            document['log'] = []
        self.assertEqual(after, before, 'a refused allowlist change changed the cluster or database')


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

    restore_plan = RestoreTests.restore_plan
    restored = RestoreTests.restored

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

    setUp = LocalOverlayTests.setUp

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


class OpenShiftAllowlistTests(OpenShiftStatusAndContractTests):
    """openshift repository allowlist: --plan and --show read as the operator
    credential; --confirm runs in the installer identity's session (its
    forward and migrator call are InstallerIdentityContractTests')."""

    def run_allowlist(self, argv, sessions):
        seen = {}

        def fake(adapter, args, context=None):
            seen.update(adapter=adapter, args=args)
            return {'ok': True}
        with patch.object(allowlist_command, 'run_from_args', fake):
            code = self.main(['repository', 'allowlist', '--config', str(self.path), *argv], **self.session_patches(sessions))
        self.assertEqual(code, 0)
        return seen

    def test_confirm_runs_in_the_installer_session(self):
        sessions = []
        seen = self.run_allowlist(['--add', OTHER, '--project-manifest', str(self.manifest), '--reason', 'r',
                                   '--confirm', 'f' * 64], sessions)
        self.assertEqual(len(sessions), 1)
        self.assertEqual(seen['adapter'].platform, 'openshift')
        self.assertEqual(seen['adapter'].kubectl[1:3], ['--kubeconfig', str(self.root / 'installer-session' / 'kubeconfig')])
        self.assertEqual([(a.action, a.plan) for a in self.activations], [('rotate', False)])

    def test_plan_and_show_only_read(self):
        for argv in (['--add', OTHER, '--project-manifest', str(self.manifest), '--reason', 'r', '--plan'], ['--show']):
            with self.subTest(argv=argv):
                sessions, self.activations = [], []
                seen = self.run_allowlist(argv, sessions)
                self.assertEqual(sessions, [])
                self.assertEqual(seen['adapter'].kubectl[1:3], ['--kubeconfig', self.config['kubeconfig']])
                self.assertEqual([(a.action, a.plan) for a in self.activations], [('rotate', True)])


class AllowlistInstallerIdentityTests(AllowlistHarness):
    """#1757 on OpenShift: every cluster call of the allowlist command (plan,
    confirm, show) and of an allowlisted rotation is granted to the installer
    identity (InstallerIdentityContractTests' fail-closed mapping)."""

    requests = InstallerIdentityContractTests.requests
    granted = InstallerIdentityContractTests.granted
    KINDS = InstallerIdentityContractTests.KINDS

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
