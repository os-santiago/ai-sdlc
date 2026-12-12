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

    def __init__(self, sealed=False, scripts=None, refuse=None):
        self.sealed, self.scripts, self.refuse = sealed, list(scripts or []), refuse
        self.calls, self.created, self.runs = [], [], {}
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
            self.runs[item['metadata']['name']] = self.scripts.pop(0) if self.scripts else [('pending', '', False)]
            return completed()
        assert args[0] == 'get', args
        resource, name = args[1], args[2]
        if resource == 'pvc':
            assert args[4] == cache.VERIFIER_NAMESPACE and name == 'deps-' + KEY
            return completed(json.dumps(self.claim()) if self.sealed else '')
        if resource == 'pipelinerun.tekton.dev' and name == '-n':
            items = [json.loads(self(KUBECTL + ['--request-timeout', '30s', 'get', resource, run, '-n', cache.CI_NAMESPACE],
                                     timeout=warm.KUBECTL_SECONDS).stdout) for run in self.runs]
            return completed(json.dumps({'items': items + getattr(self, 'others', [])}))
        assert resource == 'pipelinerun.tekton.dev' and args[4] == cache.CI_NAMESPACE
        script = self.runs.get(name)
        if script is None:
            return completed('')
        state, reason, seals = script.pop(0) if len(script) > 1 else script[0]
        if seals:
            self.sealed = True
        status = {'pending': None, 'succeeded': 'True', 'failed': 'False'}[state]
        item = {'metadata': {'name': name}, 'status': {'conditions': [] if status is None else [
            {'type': 'Succeeded', 'status': status, 'reason': reason}]}}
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
                         {'seconds': 900, 'required': False})
        self.assertEqual(warm.parse(self.args(dependency_cache_warm_seconds=60, dependency_cache_warm_required=True), {'x': 1}),
                         {'seconds': 60, 'required': True})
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
        self.assertEqual(out.getvalue(), 'Dependency cache warm: sealed\n')

    def test_a_slow_fill_fails_the_install_only_when_required(self):
        report = {'state': 'warming', 'note': 'warming continues in background: PipelineRun ai-sdlc-ci/deps-cache-x'}
        warm.require({'seconds': 600, 'required': False}, report)
        warm.require({'seconds': 600, 'required': True}, {'state': 'sealed'})
        with self.assertRaisesRegex(ValueError, r'within 600 s \(warming: .*deps-cache-x\).*required'):
            warm.require({'seconds': 600, 'required': True}, report)


if __name__ == '__main__':
    unittest.main()
