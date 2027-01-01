"""The installer's warm fill of the automated dependency cache (#1184,
docs/operations/dependency-cache.md#warm-at-install), against a fake git and
a fake cluster."""
from argparse import Namespace
import io
import json
from pathlib import Path
import subprocess
import tarfile
from types import SimpleNamespace
import unittest
import unittest.mock

import dependency_cache_install as cache
import dependency_cache_warm_install as warm
import tekton_ci_install

GOLDEN = Path(__file__).resolve().parent.parent / 'runtime/k8s/internal/podtransport/testdata/dependency-cache-run.json'
IMAGE = 'quay.io/example/maven@sha256:' + 'a' * 64
REVISION = 'c' * 40
MANIFEST = {'version': 'ai-sdlc.project/v1', 'repository': 'example/service', 'baseBranch': 'main',
            'verification': {'image': IMAGE, 'command': ['mvn', '-o', 'test'],
                             'dependencies': {'cachePath': '/deps', 'keyGlobs': ['**/pom.xml']}},
            'tekton': {'modules': {'rest-villains': {'services': ['postgres'], 'mavenArgs': ['-Dtest=!*IT']},
                                   'rest-heroes': {'services': ['none']}}}}
SETTINGS = {'storageSize': '8Gi', 'storageClass': '', 'accessMode': 'ReadWriteOnce'}
KUBECTL = ['kubectl', '--kubeconfig', 'k', '--context', 'c']
CI_CLAIM = tekton_ci_install.cache_claim('example/service')
CLAIM_CREATED = '2026-12-12T00:00:00Z'


def completed(stdout='', returncode=0, stderr=''):
    return SimpleNamespace(stdout=stdout, returncode=returncode, stderr=stderr)


def archive(files):
    buffer = io.BytesIO()
    with tarfile.open(fileobj=buffer, mode='w') as tar:
        for name, data in files.items():
            info = tarfile.TarInfo(name)
            info.size = len(data)
            tar.addfile(info, io.BytesIO(data))
    return buffer.getvalue()


FILES = {'pom.xml': b'<project/>', 'rest-villains/pom.xml': b'<project>v</project>', 'README.md': b'x'}
KEY = cache.dependency_key(MANIFEST['verification'], MANIFEST['verification']['dependencies'],
                           {k: v for k, v in FILES.items() if k.endswith('pom.xml')})


class FakeGit:
    """git init, an anonymous shallow fetch, rev-parse and archive."""

    def __init__(self, fail=None):
        self.calls, self.fail = [], fail

    def __call__(self, argv, **kwargs):
        self.calls.append(argv)
        verb = next(a for a in argv[1:] if a in ('init', 'fetch', 'rev-parse', 'archive'))
        if verb == self.fail:
            raise subprocess.CalledProcessError(128, argv)
        if verb == 'fetch':
            assert argv[-2:] == ['https://github.com/example/service.git', 'refs/heads/main'], argv
            assert '--depth' in argv
            self.fetch = (argv, kwargs)
        if verb == 'rev-parse':
            return completed((REVISION + '\n').encode())
        if verb == 'archive':
            assert argv[-1] == REVISION
            return completed(archive(FILES))
        return completed(b'')


class FakeCluster:
    """kubectl get/create against PipelineRuns and the sealed claim. Each
    run's states are scripted: a list of (state, reason, seals) consumed one
    per read; the last one repeats."""

    def __init__(self, sealed=False, scripts=None, refuse=None, ci_claim=False):
        self.sealed, self.scripts, self.refuse, self.ci_claim = sealed, list(scripts or []), refuse, ci_claim
        self.calls, self.created, self.runs, self.items = [], [], {}, {}
        self.now = 0.0

    def sleep(self, seconds):
        self.now += seconds

    def clock(self):
        return self.now

    def claim(self):
        return {'metadata': {'name': 'deps-' + KEY, 'namespace': cache.VERIFIER_NAMESPACE,
                             'annotations': {cache.KEY_ANNOTATION: KEY}, 'labels': {cache.STATE_LABEL: 'sealed'}},
                'spec': {'volumeName': 'pvc-1', 'accessModes': ['ReadWriteOnce']}, 'status': {'phase': 'Bound'}}

    def __call__(self, argv, **kwargs):
        assert argv[:len(KUBECTL)] == KUBECTL, argv
        assert argv[len(KUBECTL):len(KUBECTL) + 2] == ['--request-timeout', '30s'], argv
        assert kwargs['timeout'] == warm.KUBECTL_SECONDS
        args = argv[len(KUBECTL) + 2:]
        self.calls.append(args)
        if getattr(self, 'hang', False):
            raise subprocess.TimeoutExpired(argv, kwargs['timeout'])
        assert 'secret' not in ' '.join(args), 'never reads a Secret'
        if args[0] == 'create':
            item = json.loads(kwargs['input'])
            if self.refuse:
                return completed('', 1, 'Error from server (Forbidden): ' + self.refuse)
            self.created.append(item)
            self.items[item['metadata']['name']] = item
            self.runs[item['metadata']['name']] = self.scripts.pop(0) if self.scripts else [('pending', '', False)]
            return completed()
        assert args[0] == 'get', args
        resource, name = args[1], args[2]
        if resource == 'pvc' and args[4] == cache.CI_NAMESPACE:
            assert name == CI_CLAIM, name
            return completed(json.dumps({'metadata': {'name': name, 'creationTimestamp': CLAIM_CREATED}})
                             if self.ci_claim else '')
        if resource == 'pvc':
            assert args[4] == cache.VERIFIER_NAMESPACE and name == 'deps-' + KEY
            return completed(json.dumps(self.claim()) if self.sealed else '')
        if resource == 'pipelinerun.tekton.dev' and name == '-n':
            items = [json.loads(self(KUBECTL + ['--request-timeout', '30s', 'get', resource, run, '-n', cache.CI_NAMESPACE],
                                     timeout=warm.KUBECTL_SECONDS).stdout) for run in self.runs]
            items += getattr(self, 'others', [])
            if '-l' in args:
                wanted = dict(pair.split('=') for pair in args[args.index('-l') + 1].split(','))
                items = [i for i in items if all((i['metadata'].get('labels') or {}).get(k) == v
                                                 for k, v in wanted.items())]
            return completed(json.dumps({'items': items}))
        assert resource == 'pipelinerun.tekton.dev' and args[4] == cache.CI_NAMESPACE
        script = self.runs.get(name)
        if script is None:
            return completed('')
        state, reason, seals = script.pop(0) if len(script) > 1 else script[0]
        if seals:
            self.sealed = True
        status = {'pending': None, 'succeeded': 'True', 'failed': 'False'}[state]
        created = self.items.get(name, {})
        meta = created.get('metadata', {})
        item = {'metadata': {'name': name, 'labels': meta.get('labels', {}), 'annotations': meta.get('annotations', {}),
                             'creationTimestamp': meta.get('creationTimestamp', '2026-12-12T01:00:00Z')},
                'spec': created.get('spec', {}),
                'status': {'conditions': [] if status is None else [
            {'type': 'Succeeded', 'status': status, 'reason': reason}]}}
        if status is not None and name in getattr(self, 'times', {}):
            item['status']['startTime'], item['status']['completionTime'] = self.times[name]
        return completed(json.dumps(item))

    def mutations(self):
        return [c for c in self.calls if c[0] != 'get']


def run_warm(fake, git=None, seconds=600, required=False, **kwargs):
    return warm.warm(fake, KUBECTL, MANIFEST, SETTINGS, {'seconds': seconds, 'required': required},
                     git=git or FakeGit(), sleep=fake.sleep, clock=fake.clock, **kwargs)


class OptionTests(unittest.TestCase):
    def args(self, **changes):
        return Namespace(**dict(dict(dependency_cache_warm_seconds=None, dependency_cache_warm_required=None), **changes))

    def test_off_by_default_and_validated(self):
        self.assertIsNone(warm.parse(self.args(), {'storageSize': '8Gi'}))
        self.assertIsNone(warm.parse(self.args(), None))
        self.assertEqual(warm.parse(self.args(dependency_cache_warm_seconds=900), {'storageSize': '8Gi'}),
                         {'seconds': 900, 'required': False, 'ciSeconds': warm.DEFAULT_CI_SECONDS})
        self.assertEqual(warm.parse(self.args(dependency_cache_warm_seconds=60, dependency_cache_warm_required=True), {'x': 1}),
                         {'seconds': 60, 'required': True, 'ciSeconds': warm.DEFAULT_CI_SECONDS})
        for label, (changes, auto) in {
                'without auto': ({'dependency_cache_warm_seconds': 900}, None),
                'required alone': ({'dependency_cache_warm_required': True}, {'x': 1}),
                'short': ({'dependency_cache_warm_seconds': 59}, {'x': 1}),
                'long': ({'dependency_cache_warm_seconds': 3601}, {'x': 1}),
                'bool': ({'dependency_cache_warm_seconds': True}, {'x': 1})}.items():
            with self.subTest(label), self.assertRaises(ValueError):
                warm.parse(self.args(**changes), auto)

    def test_plan_names_the_run_and_the_timeout_behaviour(self):
        report = warm.plan({'seconds': 1800, 'required': False}, MANIFEST)
        self.assertEqual(report['seconds'], 1800)
        self.assertIn('example/service main', report['revision'])
        self.assertIn('warming continues in background', report['onTimeout'])
        self.assertIn('fail', warm.plan({'seconds': 60, 'required': True}, MANIFEST)['onTimeout'])


class RunShapeTests(unittest.TestCase):
    def test_the_run_is_the_verifiers_run(self):
        # The Go side writes this file from podtransport.DependencyCacheRun.
        golden = json.loads(GOLDEN.read_text())
        request = golden['request']
        for platform in ('kind', 'openshift'):
            with self.subTest(platform):
                rendered = warm.fill_run(request['key'], request['repository'], request['revision'], request['modules'],
                                         request['settings'], golden['name'], platform)
                self.assertEqual(rendered, golden['runs'][platform])

    def test_modules_follow_the_manifest_in_name_order(self):
        self.assertEqual([m['name'] for m in warm.modules(MANIFEST)], ['rest-heroes', 'rest-villains'])
        self.assertEqual(warm.modules(MANIFEST)[1], {'name': 'rest-villains', 'services': ['postgres'],
                                                     'mavenArgs': ['-Dtest=!*IT'], 'browser': False})
        with self.assertRaises(ValueError):
            warm.modules({'tekton': {'modules': {}}})

    def test_the_workspace_class_and_invalid_requests(self):
        name = 'deps-cache-' + KEY[:32] + '-0a1b2c'
        rendered = warm.fill_run(KEY, 'example/service', REVISION, warm.modules(MANIFEST), SETTINGS, name,
                                 workspace_class='gp3-csi')
        self.assertEqual(rendered['spec']['workspaces'][0]['volumeClaimTemplate']['spec']['storageClassName'], 'gp3-csi')
        for key, revision, run_name in ((KEY, 'main', name), ('x', REVISION, name),
                                        (KEY, REVISION, 'deps-cache-' + 'f' * 32 + '-0a1b2c')):
            with self.assertRaises(ValueError):
                warm.fill_run(key, 'example/service', revision, warm.modules(MANIFEST), SETTINGS, run_name)


class WarmTests(unittest.TestCase):
    def test_an_already_sealed_cache_requests_nothing(self):
        fake = FakeCluster(sealed=True)
        report = run_warm(fake)
        self.assertEqual((report['state'], report['revision'], report['claim']),
                         ('sealed', REVISION, cache.VERIFIER_NAMESPACE + '/deps-' + KEY))
        self.assertEqual(fake.mutations(), [])

    def test_the_fill_is_requested_and_awaited_until_sealed(self):
        git = FakeGit()
        fake = FakeCluster(scripts=[[('pending', '', False)] * 5 + [('succeeded', 'Succeeded', True)]])
        report = run_warm(fake, git, platform='openshift', workspace_class='gp3-csi')
        self.assertEqual(report['state'], 'sealed')
        self.assertEqual(len(fake.created), 1)
        created = fake.created[0]
        self.assertEqual(report['runs'], [created['metadata']['name']])
        self.assertTrue(warm.RUN_NAME.fullmatch(created['metadata']['name']))
        self.assertEqual({p['name']: p['value'] for p in created['spec']['params']}['revision'], REVISION)
        self.assertNotIn('runAsUser', created['spec']['taskRunTemplate']['podTemplate']['securityContext'])
        self.assertEqual([v for k, v in ((p['name'], p['value']) for p in created['spec']['params']) if k.startswith('module-')],
                         ['rest-heroes', 'rest-villains'])
        # The anonymous shallow fetch, then the archive of that commit.
        self.assertEqual([next(a for a in c if a in ('init', 'fetch', 'rev-parse', 'archive')) for c in git.calls],
                         ['init', 'fetch', 'rev-parse', 'archive'])

    def test_a_slow_fill_keeps_running_and_the_report_names_it(self):
        fake = FakeCluster()
        report = run_warm(fake, seconds=120)
        self.assertEqual(report['state'], 'warming')
        self.assertIn('warming continues in background', report['note'])
        self.assertIn(report['runs'][0], report['note'])
        # Never cancelled or deleted: it seals for the first verification.
        self.assertEqual([c[0] for c in fake.mutations()], ['create'])
        self.assertLessEqual(fake.now, 120 + warm.POLL_SECONDS)

    def older(self, finished=False):
        return {'metadata': {'name': 'deps-cache-' + KEY[:32] + '-000000'}, 'status': {'conditions': [
            {'type': 'Succeeded', 'status': 'False' if finished else 'Unknown'}]}}

    def test_a_run_that_yielded_to_an_older_run_keeps_the_wait(self):
        fake = FakeCluster(scripts=[[('succeeded', 'Succeeded', False)] * 3 + [('succeeded', 'Succeeded', True)]])
        fake.others = [self.older()]
        self.assertEqual(run_warm(fake)['state'], 'sealed')
        self.assertEqual(len(fake.created), 1)

    def test_a_yielded_run_never_claims_a_seal(self):
        # The older run it deferred to ended without sealing: nothing will.
        fake = FakeCluster(scripts=[[('succeeded', 'Succeeded', False)]])
        fake.others = [self.older(finished=True)]
        report = run_warm(fake)
        self.assertEqual(report['state'], 'failed')
        self.assertIn('yielded', report['reason'])
        self.assertIn('first verification requests a new fill', report['note'])
        # Still running at the deadline: unknown, not warming.
        fake = FakeCluster(scripts=[[('succeeded', 'Succeeded', False)]])
        fake.others = [self.older()]
        report = run_warm(fake, seconds=60)
        self.assertEqual(report['state'], 'unknown')
        self.assertIn('first verification requests a new fill', report['note'])
        self.assertNotIn('warming continues', report['note'])

    def test_a_hung_kubectl_is_reported_not_raised(self):
        fake = FakeCluster()
        fake.hang = True
        report = run_warm(fake)
        self.assertEqual((report['state'], report['reason']), ('failed', 'kubectl failed (TimeoutExpired)'))

    def test_the_fetch_is_anonymous_whatever_the_git_configuration(self):
        git = FakeGit()
        environment = {'PATH': '/usr/bin', 'GIT_ASKPASS': '/home/u/askpass', 'SSH_ASKPASS': '/home/u/ssh-askpass',
                       'GIT_CONFIG_COUNT': '1', 'GIT_CONFIG_KEY_0': 'http.extraHeader',
                       'GIT_CONFIG_VALUE_0': 'Authorization: x', 'GIT_CONFIG_PARAMETERS': "'url.x.insteadOf'='https://'"}
        with unittest.mock.patch.dict(warm.os.environ, environment, clear=True):
            run_warm(FakeCluster(sealed=True), git, seconds=300)
        argv, kwargs = git.fetch
        env = kwargs['env']
        self.assertEqual({k: env.get(k) for k in warm.GIT_ENVIRONMENT}, warm.GIT_ENVIRONMENT)
        self.assertEqual(env['GIT_ASKPASS'], '/bin/false')
        for name in ('SSH_ASKPASS', 'GIT_CONFIG_COUNT', 'GIT_CONFIG_KEY_0', 'GIT_CONFIG_VALUE_0', 'GIT_CONFIG_PARAMETERS'):
            self.assertNotIn(name, env)
        self.assertEqual(env['PATH'], '/usr/bin')
        for flag in ('credential.helper=', 'core.askPass=', 'protocol.allow=never', 'protocol.https.allow=always'):
            self.assertEqual(argv[argv.index(flag) - 1], '-c', flag)
        self.assertLess(argv.index('protocol.https.allow=always'), argv.index('fetch'))
        # The fetch counts within the wait.
        self.assertEqual(kwargs['timeout'], 300)

    def test_the_repository_follows_the_verifiers_grammar(self):
        for repository in ('-x/service', 'example/.service', 'a/b/c', 'example/' + 'x' * 101):
            with self.subTest(repository):
                report = warm.warm(FakeCluster(), KUBECTL, dict(MANIFEST, repository=repository), SETTINGS,
                                   {'seconds': 60, 'required': False}, git=FakeGit())
                self.assertEqual(report['state'], 'skipped')
                self.assertIn('no valid repository', report['reason'])

    def test_a_failed_task_is_retried_like_the_verifier(self):
        fake = FakeCluster(scripts=[[('failed', 'Failed', False)], [('failed', 'Failed', False)],
                                    [('pending', '', False), ('succeeded', 'Succeeded', True)]])
        report = run_warm(fake)
        self.assertEqual((report['state'], len(report['runs'])), ('sealed', 3))
        fake = FakeCluster(scripts=[[('failed', 'Failed', False)]] * 3)
        report = run_warm(fake)
        self.assertEqual((report['state'], len(report['runs']), report['reason']), ('failed', 3, 'Failed'))
        self.assertIn('first verification', report['note'])

    def test_a_timeout_or_refusal_is_not_retried(self):
        for reason in ('PipelineRunTimeout', 'CouldntGetPipeline'):
            with self.subTest(reason):
                fake = FakeCluster(scripts=[[('failed', reason, False)]])
                report = run_warm(fake)
                self.assertEqual((report['state'], report['reason'], len(fake.created)), ('failed', reason, 1))
        # No retry when the backoff would outlast the wait.
        fake = FakeCluster(scripts=[[('pending', '', False)] * 4 + [('failed', 'Failed', False)]])
        report = run_warm(fake, seconds=60)
        self.assertEqual((report['state'], len(report['runs'])), ('failed', 1))

    def test_a_refused_request_is_reported_not_raised(self):
        fake = FakeCluster(refuse='only cluster administrators and the verifier may run the dependency cache pipeline')
        report = run_warm(fake)
        self.assertEqual(report['state'], 'failed')
        self.assertIn('only cluster administrators', report['reason'])

    def test_an_unreadable_base_revision_skips_the_warm(self):
        for step in ('fetch', 'archive'):
            with self.subTest(step):
                fake = FakeCluster()
                report = run_warm(fake, FakeGit(fail=step))
                self.assertEqual(report['state'], 'skipped')
                self.assertIn('git failed', report['reason'])
                self.assertEqual(fake.calls, [])
        manifest = dict(MANIFEST, verification=dict(MANIFEST['verification'], command=['mvn', '-pl', 'a', 'test']))
        report = warm.warm(FakeCluster(), KUBECTL, manifest, SETTINGS, {'seconds': 60, 'required': False}, git=FakeGit())
        self.assertEqual(report['state'], 'skipped')
        self.assertIn('reactor', report['reason'])


class InstallStepTests(unittest.TestCase):
    def test_after_install_uses_the_installations_claim_settings(self):
        fake = FakeCluster(scripts=[[('succeeded', 'Succeeded', True)]])
        out = io.StringIO()
        report = warm.after_install(fake, KUBECTL, MANIFEST, {'enabled': True, 'storageSize': '16Gi', 'storageClass': '',
                                                             'accessMode': 'ReadWriteOnce', 'waitSeconds': 1200},
                                    {'seconds': 600, 'required': False}, platform='openshift', storage_class='gp3-csi',
                                    out=out, git=FakeGit(), sleep=fake.sleep, clock=fake.clock)
        self.assertEqual(report['state'], 'sealed')
        params = {p['name']: p['value'] for p in fake.created[0]['spec']['params']}
        # The chart's storageClass helper: dependencyCacheAuto's class, else storage.storageClass.
        self.assertEqual((params['claim-size'], params['storage-class'], params['access-mode']),
                         ('16Gi', 'gp3-csi', 'ReadWriteOnce'))
        spec = fake.created[0]['spec']
        self.assertEqual(spec['workspaces'][0]['volumeClaimTemplate']['spec']['storageClassName'], 'gp3-csi')
        self.assertNotIn('fsGroup', spec['taskRunTemplate']['podTemplate']['securityContext'])
        self.assertEqual(out.getvalue(), 'Dependency cache warm: sealed\n'
                                         'Tekton CI cache fill: skipped (the installation has no Tekton CI cache claim)\n')
        self.assertEqual(report['ciCache'], {'claim': cache.CI_NAMESPACE + '/' + CI_CLAIM, 'state': 'skipped',
                                             'reason': 'the installation has no Tekton CI cache claim'})

    def test_a_slow_fill_fails_the_install_only_when_required(self):
        report = {'state': 'warming', 'note': 'warming continues in background: PipelineRun ai-sdlc-ci/deps-cache-x'}
        warm.require({'seconds': 600, 'required': False}, report)
        warm.require({'seconds': 600, 'required': True}, {'state': 'sealed'})
        with self.assertRaisesRegex(ValueError, r'within 600 s \(warming: .*deps-cache-x\).*required'):
            warm.require({'seconds': 600, 'required': True}, report)


BROWSER_MANIFEST = dict(MANIFEST, tekton={'modules': dict(MANIFEST['tekton']['modules'], **{
    'ui-super-heroes': {'services': ['none'], 'browser': True}})})


def succeeded(n):
    return [[('succeeded', 'Succeeded', False)] for _ in range(n)]


class CiFillTests(unittest.TestCase):
    """#1192: the repository's Tekton CI cache, which generator build_test
    runs read offline, is filled at the warmed revision."""

    def test_each_module_is_filled_after_the_seal_in_order(self):
        fake = FakeCluster(ci_claim=True, scripts=[[('succeeded', 'Succeeded', True)]] + succeeded(4))
        report = warm.warm(fake, KUBECTL, BROWSER_MANIFEST, SETTINGS, {'seconds': 600, 'required': False},
                           platform='openshift', workspace_class='rbd', git=FakeGit(), sleep=fake.sleep,
                           clock=fake.clock)
        self.assertEqual(report['state'], 'sealed')
        ci = report['ciCache']
        self.assertEqual((ci['state'], ci['claim']), ('filled', cache.CI_NAMESPACE + '/' + CI_CLAIM))
        runs = fake.created[1:]
        self.assertEqual(ci['runs'], [r['metadata']['name'] for r in runs])
        self.assertEqual([(r['spec']['pipelineRef']['name'], r['metadata']['annotations']['ai-sdlc.io/target'])
                          for r in runs],
                         [('ai-sdlc-maven-dependencies', 'rest-heroes'), ('ai-sdlc-maven-dependencies', 'rest-villains'),
                          ('ai-sdlc-maven-dependencies', 'ui-super-heroes'),
                          ('ai-sdlc-maven-dependencies-browser', 'ui-super-heroes')])
        for run in runs:
            self.assertTrue(warm.CI_RUN_NAME.fullmatch(run['metadata']['name']))
            self.assertNotIn('generateName', run['metadata'])
            params = {p['name']: p['value'] for p in run['spec']['params']}
            self.assertEqual((params['revision'], params['resolution'], params['cache-layout'], params['maven-mirror-url']),
                             (REVISION, 'no-tests', 'nested', ''))
            workspaces = {w['name']: w for w in run['spec']['workspaces']}
            self.assertEqual(workspaces['maven-cache']['persistentVolumeClaim'], {'claimName': CI_CLAIM})
            self.assertEqual(workspaces['source']['volumeClaimTemplate']['spec']['storageClassName'], 'rbd')
            self.assertNotIn('runAsUser', run['spec']['taskRunTemplate']['podTemplate']['securityContext'])
            self.assertEqual(run['spec']['taskRunTemplate']['serviceAccountName'], 'ai-sdlc-ci-runner')
        villains = {p['name']: p['value'] for p in runs[1]['spec']['params']}
        self.assertEqual((villains['services'], villains['maven-args']), ('postgres', ['-Dtest=!*IT']))

    def test_every_run_of_one_fill_carries_one_chain_identity(self):
        """#1511: the readiness worker counts only the runs of one fill."""
        fake = FakeCluster(sealed=True, ci_claim=True, scripts=succeeded(4))
        warm.warm(fake, KUBECTL, BROWSER_MANIFEST, SETTINGS, {'seconds': 600, 'required': False}, git=FakeGit(),
                  sleep=fake.sleep, clock=fake.clock)
        chains = {r['metadata']['annotations'][warm.CHAIN_ANNOTATION] for r in fake.created}
        self.assertEqual(len(fake.created), 4)
        self.assertEqual(len(chains), 1)
        self.assertTrue(warm.CHAIN.fullmatch(chains.pop()))
        # Another fill gets another identity.
        other = FakeCluster(sealed=True, ci_claim=True, scripts=succeeded(2))
        run_warm(other)
        self.assertNotEqual(other.created[0]['metadata']['annotations'][warm.CHAIN_ANNOTATION],
                            fake.created[0]['metadata']['annotations'][warm.CHAIN_ANNOTATION])
        with self.assertRaises(ValueError):
            warm.ci_runs(MANIFEST, REVISION, chain='not-a-chain')

    def test_a_rerun_continues_the_chain_of_the_runs_it_reuses_only_when_there_is_one(self):
        first = FakeCluster(sealed=True, ci_claim=True, scripts=succeeded(2))
        run_warm(first)
        done = first.created[0]
        chain = done['metadata']['annotations'][warm.CHAIN_ANNOTATION]
        fake = FakeCluster(sealed=True, ci_claim=True, scripts=succeeded(1))
        fake.items = {done['metadata']['name']: done}
        fake.runs = {done['metadata']['name']: [('succeeded', 'Succeeded', False)]}
        self.assertEqual(run_warm(fake)['ciCache']['reused'], [done['metadata']['name']])
        self.assertEqual([r['metadata']['annotations'][warm.CHAIN_ANNOTATION] for r in fake.created], [chain])
        # A reused run of no chain (an older installer) never lends its fill
        # to the new runs: they get a new identity.
        unchained = json.loads(json.dumps(done))
        del unchained['metadata']['annotations'][warm.CHAIN_ANNOTATION]
        fake = FakeCluster(sealed=True, ci_claim=True, scripts=succeeded(1))
        fake.items = {unchained['metadata']['name']: unchained}
        fake.runs = {unchained['metadata']['name']: [('succeeded', 'Succeeded', False)]}
        run_warm(fake)
        new = fake.created[0]['metadata']['annotations'][warm.CHAIN_ANNOTATION]
        self.assertTrue(warm.CHAIN.fullmatch(new))
        self.assertNotEqual(new, chain)
        self.assertEqual(warm.chain_for([('a', 'succeeded', 'a' * 16), ('b', 'pending', 'b' * 16)]) in ('a' * 16, 'b' * 16), False)

    def test_an_already_sealed_cache_still_fills_the_ci_cache(self):
        fake = FakeCluster(sealed=True, ci_claim=True, scripts=succeeded(2))
        report = run_warm(fake)
        self.assertEqual((report['state'], report['ciCache']['state']), ('sealed', 'filled'))
        self.assertEqual(len(fake.created), 2)

    def test_a_rerun_reuses_succeeded_and_pending_runs_of_the_revision(self):
        first = FakeCluster(sealed=True, ci_claim=True, scripts=succeeded(2))
        run_warm(first)
        done, pending = first.created
        fake = FakeCluster(sealed=True, ci_claim=True)
        fake.items = {r['metadata']['name']: r for r in (done, pending)}
        fake.runs = {done['metadata']['name']: [('succeeded', 'Succeeded', False)],
                     pending['metadata']['name']: [('pending', '', False)] * 2 + [('succeeded', 'Succeeded', False)]}
        report = run_warm(fake)
        self.assertEqual(fake.mutations(), [])
        self.assertEqual(report['ciCache'], {'claim': cache.CI_NAMESPACE + '/' + CI_CLAIM, 'state': 'filled',
                                             'runs': [pending['metadata']['name']],
                                             'reused': [done['metadata']['name']]})

    def test_measured_ci_fill_runs_are_reported_as_a_tuning_hint(self):
        # #1194: the no-tests build each fill run measured is reported, never applied.
        fake = FakeCluster(sealed=True, ci_claim=True, scripts=succeeded(2))
        fake.times = {}
        original = fake.__call__
        names = []

        def record(argv, **kwargs):
            result = original(argv, **kwargs)
            args = argv[len(KUBECTL) + 2:]
            if args[0] == 'create':
                name = json.loads(kwargs['input'])['metadata']['name']
                names.append(name)
                fake.times[name] = ('2026-12-12T01:00:00Z', '2026-12-12T01:0%d:05Z' % (2 + len(names)))
            return result
        ci = warm.warm(record, KUBECTL, MANIFEST, SETTINGS, {'seconds': 600, 'required': False},
                       git=FakeGit(), sleep=fake.sleep, clock=fake.clock)['ciCache']
        self.assertEqual(ci['state'], 'filled')
        self.assertEqual(ci['runSeconds'], {names[0]: 185, names[1]: 245})
        self.assertIn('--generation-tool-seconds', ci['runSecondsHint'])
        self.assertIsNone(warm.run_seconds({'startTime': '2026-12-12T01:00:00Z'}))
        self.assertIsNone(warm.run_seconds({'startTime': '2026-12-12T01:00:00Z', 'completionTime': 'later'}))

    def test_a_failed_module_does_not_stop_the_others(self):
        fake = FakeCluster(sealed=True, ci_claim=True, scripts=[[('failed', 'Failed', False)]] + succeeded(1))
        ci = run_warm(fake)['ciCache']
        self.assertEqual(ci['state'], 'failed')
        self.assertEqual(len(ci['runs']), 2)
        self.assertEqual(ci['failed'], [ci['runs'][0] + ' (Failed)'])
        self.assertIn('tekton_ci_run.py maven-dependencies', ci['note'])

    def test_the_ci_fill_has_its_own_wait_and_then_requests_the_rest(self):
        fake = FakeCluster(sealed=True, ci_claim=True)
        report = warm.warm(fake, KUBECTL, BROWSER_MANIFEST, SETTINGS, {'seconds': 60, 'required': False, 'ciSeconds': 120},
                           git=FakeGit(), sleep=fake.sleep, clock=fake.clock)
        ci = report['ciCache']
        self.assertEqual(ci['state'], 'pending')
        # The first run was awaited until the wait ended, then every other run
        # was requested at once (the fetch quota runs them one at a time).
        self.assertEqual(len(fake.created), 4)
        self.assertEqual(ci['pending'], ci['runs'])
        self.assertEqual(ci['pending'], [r['metadata']['name'] for r in fake.created])
        self.assertIn('rerun the install', ci['note'])
        self.assertEqual([c[0] for c in fake.mutations()], ['create'] * 4)
        self.assertGreaterEqual(fake.now, 120)
        self.assertLessEqual(fake.now, 120 + warm.POLL_SECONDS)

    def test_a_slow_seal_does_not_consume_the_ci_wait(self):
        fake = FakeCluster(ci_claim=True, scripts=[[('pending', '', False)], [('succeeded', 'Succeeded', False)],
                                                   [('succeeded', 'Succeeded', False)]])
        report = run_warm(fake, seconds=120)
        self.assertEqual((report['state'], report['ciCache']['state']), ('warming', 'filled'))
        self.assertEqual(len(fake.created), 3)

    def test_zero_ci_seconds_requests_every_run_without_waiting(self):
        fake = FakeCluster(sealed=True, ci_claim=True)
        ci = warm.warm(fake, KUBECTL, MANIFEST, SETTINGS, {'seconds': 600, 'required': False, 'ciSeconds': 0},
                       git=FakeGit(), sleep=fake.sleep, clock=fake.clock)['ciCache']
        self.assertEqual((ci['state'], len(ci['pending'])), ('pending', 2))

    def foreign(self, name, claim=CI_CLAIM, state=None, **meta):
        """A run already in the namespace, shaped like a CI fill of the warmed
        revision and module rest-heroes unless changed."""
        item = warm.ci_runs(MANIFEST, REVISION)[0]
        item['metadata'].update(name=name, **meta)
        item['spec']['workspaces'][1]['persistentVolumeClaim']['claimName'] = claim
        status = {'succeeded': [{'type': 'Succeeded', 'status': 'True', 'reason': 'Succeeded'}],
                  'pending': [{'type': 'Succeeded', 'status': 'Unknown'}]}[state]
        item['status'] = {'conditions': status}
        return item

    def test_reuse_requires_the_ci_claim_and_the_repository(self):
        verifier = self.foreign('into-deps', claim='deps-' + 'a' * 64, state='succeeded')
        other_repository = self.foreign('other-repo', state='succeeded')
        other_repository['metadata']['annotations'] = dict(other_repository['metadata']['annotations'],
                                                           **{'ai-sdlc.io/repository': 'Example/Service'})
        fake = FakeCluster(sealed=True, ci_claim=True, scripts=succeeded(2))
        fake.others = [verifier, other_repository]
        ci = run_warm(fake)['ciCache']
        self.assertNotIn('reused', ci)
        self.assertEqual(len(fake.created), 2)

    def test_a_success_older_than_the_claim_is_not_reused(self):
        fake = FakeCluster(sealed=True, ci_claim=True, scripts=succeeded(2))
        fake.others = [self.foreign('before-claim', state='succeeded', creationTimestamp='2026-12-11T23:00:00Z')]
        self.assertNotIn('reused', run_warm(fake)['ciCache'])
        fake = FakeCluster(sealed=True, ci_claim=True, scripts=succeeded(1))
        fake.others = [self.foreign('after-claim', state='succeeded', creationTimestamp='2026-12-12T00:30:00Z')]
        self.assertEqual(run_warm(fake)['ciCache']['reused'], ['after-claim'])

    def test_another_writer_of_the_claim_is_awaited_first(self):
        writer = self.foreign('operator-fill', state='pending')
        writer['metadata']['labels'] = dict(writer['metadata']['labels'], **{'ai-sdlc.io/revision': 'd' * 40})
        fake = FakeCluster(sealed=True, ci_claim=True, scripts=succeeded(2))
        fake.others = [writer]
        tick = fake.sleep

        def sleep(seconds):
            tick(seconds)
            if fake.now >= 30:
                writer['status'] = {'conditions': [{'type': 'Succeeded', 'status': 'True'}]}
        ci = warm.warm(fake, KUBECTL, MANIFEST, SETTINGS, {'seconds': 600, 'required': False, 'ciSeconds': 600},
                       git=FakeGit(), sleep=sleep, clock=fake.clock)['ciCache']
        self.assertEqual(ci['state'], 'filled')
        self.assertEqual(fake.now, 30)
        # A writer into another claim never blocks.
        fake = FakeCluster(sealed=True, ci_claim=True, scripts=succeeded(2))
        fake.others = [self.foreign('into-deps', claim='deps-' + 'a' * 64, state='pending')]
        self.assertEqual(run_warm(fake)['ciCache']['state'], 'filled')
        self.assertEqual(fake.now, 0)

    def test_a_writer_that_outlasts_the_wait_still_gets_the_runs_requested(self):
        writer = self.foreign('stuck', state='pending')
        writer['metadata']['labels'] = dict(writer['metadata']['labels'], **{'ai-sdlc.io/revision': 'd' * 40})
        fake = FakeCluster(sealed=True, ci_claim=True)
        fake.others = [writer]
        ci = warm.warm(fake, KUBECTL, MANIFEST, SETTINGS, {'seconds': 600, 'required': False, 'ciSeconds': 60},
                       git=FakeGit(), sleep=fake.sleep, clock=fake.clock)['ciCache']
        self.assertEqual((ci['state'], len(ci['pending'])), ('pending', 2))

    def test_a_refused_fill_is_reported_not_raised(self):
        fake = FakeCluster(sealed=True, ci_claim=True, refuse='only cluster administrators')
        ci = run_warm(fake)['ciCache']
        self.assertEqual(ci['state'], 'failed')
        self.assertIn('only cluster administrators', ci['reason'])

    def test_no_revision_no_fill(self):
        fake = FakeCluster(ci_claim=True)
        report = run_warm(fake, FakeGit(fail='fetch'))
        self.assertEqual(report['state'], 'skipped')
        self.assertNotIn('ciCache', report)
        self.assertEqual(fake.calls, [])

    def test_plan_names_the_ci_fill(self):
        text = warm.plan({'seconds': 600, 'required': False, 'ciSeconds': 900}, MANIFEST)['ciCache']
        self.assertIn('Tekton CI cache', text)
        self.assertIn('900 s', text)
        self.assertIn('rerun the install', text)

    def test_ci_seconds_option(self):
        parse = lambda **c: warm.parse(Namespace(**dict(dict(dependency_cache_warm_seconds=600,
                                                             dependency_cache_warm_required=None), **c)), True)
        self.assertEqual(parse()['ciSeconds'], warm.DEFAULT_CI_SECONDS)
        self.assertEqual(parse(dependency_cache_warm_ci_seconds=0)['ciSeconds'], 0)
        for bad in (-1, 3601, '60'):
            with self.assertRaises(ValueError):
                parse(dependency_cache_warm_ci_seconds=bad)
        with self.assertRaisesRegex(ValueError, 'requires --dependency-cache-warm-seconds'):
            parse(dependency_cache_warm_seconds=None, dependency_cache_warm_ci_seconds=60)


if __name__ == '__main__':
    unittest.main()
