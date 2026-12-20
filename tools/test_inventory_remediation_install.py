"""One-command install of the inventory-driven remediation demo stack (#1572).

The installer runs against a recording fake kubectl whose `kustomize` calls go to the real
pinned kubectl (AI_SDLC_TEST_KUBECTL), so every rendering checked here is the one `apply`
would send. Checks: read-only plan, idempotent apply (generated Secrets created once, on stdin
only, never with `kubectl apply`), ordering, restricted-v2 and digest pinning of every
rendering, preflight refusals, uninstall scope, loader network exceptions, seed validation, and
the committed Ortelius render (re-rendered from the pinned chart when Helm and the network are
available; INVENTORY_REMEDIATION_REQUIRE_RENDER=1 turns that skip into a failure).
"""
import contextlib
import io
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import unittest
from unittest import mock

import inventory_remediation_install as inst
import inventory_remediation_render as render
import openshift_admission as admission
import test_inventory_remediation_overlay as overlay

try:
    import yaml
except ImportError:  # pragma: no cover
    yaml = None

ROOT = Path(__file__).resolve().parents[1]
DOMAIN = 'apps.cluster.example.test'
ORIGIN = 'https://lightwell-sim-lightwell-sim.' + DOMAIN


class Done:
    def __init__(self, stdout='', returncode=0, stderr=''):
        self.stdout, self.returncode, self.stderr = stdout, returncode, stderr


class FakeForward:
    def __init__(self):
        self.terminated = False

    def terminate(self):
        self.terminated = True

    def wait(self, timeout=None):
        return 0


class FakeKubectl(inst.Kubectl):
    """Cluster state: existing objects as (kind, namespace, name); jsonpath answers by (kind, name, path)."""

    def __init__(self, objects=(), answers=None, network=None, routes=True):
        super().__init__(overlay.KUBECTL)
        self.objects = set(objects)
        self.answers = dict(answers or {})
        self.network = network
        self.routes = routes
        self.calls = []
        self.forwards = []
        self._run = self.fake_run
        self._popen = self.fake_popen

    def fake_popen(self, argv, **kwargs):
        self.calls.append((tuple(argv[1:]), None))
        forward = FakeForward()
        self.forwards.append(forward)
        return forward

    def fake_run(self, argv, input=None, **kwargs):
        args = argv[1:]
        self.calls.append((tuple(args), input))
        verb = args[0] if args[0] != '-n' else args[2]
        if verb == 'kustomize':
            return subprocess.run(argv, capture_output=True, text=True, check=False)
        if verb == 'api-resources':
            return Done('routes.route.openshift.io\n' if self.routes else '')
        if verb == 'get':
            kind, name = args[1], args[2]
            namespace = args[args.index('-n') + 1] if '-n' in args else None
            output = args[args.index('-o') + 1]
            if kind == 'network.config.openshift.io':
                return Done(json.dumps(self.network)) if self.network else Done('', 1, 'not found')
            if output == 'name':
                return Done('%s/%s\n' % (kind, name) if (kind, namespace, name) in self.objects else '')
            if output.startswith('jsonpath='):
                return Done(self.answers.get((kind, name, output[len('jsonpath='):]), ''))
        if verb in ('create', 'replace'):
            document = json.loads(input)
            self.objects.add((document['kind'].lower(), document['metadata']['namespace'], document['metadata']['name']))
        return Done()

    def mutations(self):
        def verb(args):
            return args[0] if args[0] != '-n' else args[2]
        return [(args, stdin) for args, stdin in self.calls if verb(args) in ('apply', 'create', 'replace', 'delete')]


def openshift_answers(**extra):
    answers = {('ingresses.config.openshift.io', 'cluster', '{.spec.domain}'): DOMAIN,
               ('route', 'lightwell-sim', '{.spec.host}'): ORIGIN[len('https://'):]}
    answers.update(extra)
    return answers


TRIGGER_SECRETS = {('secret', 'ai-sdlc-runtime', 'ai-sdlc-github-client'),
                   ('secret', 'ai-sdlc-runtime', 'ai-sdlc-publication-client')}


def run(argv, fake):
    out, err = io.StringIO(), io.StringIO()
    with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
        code = inst.main(argv + ['--kubectl', overlay.KUBECTL or 'kubectl'], kubectl_factory=lambda _: fake)
    return code, out.getvalue(), err.getvalue()


def documents(text):
    return [d for d in yaml.safe_load_all(text) if d]


def applied(fake):
    """Every document sent with kubectl apply, in order."""
    result = []
    for args, stdin in fake.calls:
        if 'apply' in args and stdin:
            result += documents(stdin)
    return result


class InstallerTests(unittest.TestCase):
    def setUp(self):
        overlay.require_tools(self)

    def test_plan_is_read_only_and_writes_the_renderings(self):
        fake = FakeKubectl(TRIGGER_SECRETS, openshift_answers())
        with tempfile.TemporaryDirectory() as out:
            code, stdout, err = run(['plan', '--platform', 'openshift', '--intake-login', 'intake-bot',
                                     '--output', out], fake)
            self.assertEqual(code, 0, err)
            self.assertEqual(fake.mutations(), [])
            self.assertIn('would: feed origin ' + ORIGIN, stdout)
            self.assertIn('would: generate one Lightwell token into lightwell-sim/lightwell-sim-token, '
                          'ai-sdlc-runtime/remediation-trigger-lightwell (never printed)', stdout)
            rendered = {p.name: documents(p.read_text()) for p in Path(out).iterdir()}
        self.assertEqual(sorted(rendered), ['lightwell-sim.yaml', 'ortelius-osv-cronjob.yaml',
                                            'ortelius-osv-initial-load.yaml', 'ortelius.yaml', 'trigger-configmaps.yaml',
                                            'trigger.yaml'])
        everything = [d for docs in rendered.values() for d in docs]
        # restricted-v2 on every OpenShift rendering, DNS to openshift-dns only.
        self.assertEqual(admission.violations(everything, allowlist={}), [])
        for ref, _, _, _, pod in admission.pod_templates(everything):
            for container in pod['containers']:
                self.assertRegex(container['image'], r'@sha256:[0-9a-f]{64}$', ref)
        # Every object is labelled for uninstall, and no generated Secret value is rendered.
        for document in everything:
            self.assertEqual(document['metadata'].get('labels', {}).get(inst.OWNER_LABEL), inst.OWNER,
                             (document['kind'], document['metadata']['name']))
        secrets = {d['metadata']['name'] for d in everything if d['kind'] == 'Secret'}
        self.assertEqual(secrets, {'github-creds', 'github-signin-creds', 'google-oidc-creds'})
        for document in everything:
            if document['kind'] == 'Secret':
                self.assertEqual(set((document.get('data') or {}).values()), {''})
        [sim] = [d for d in rendered['lightwell-sim.yaml'] if d['kind'] == 'Deployment']
        self.assertEqual(sim['spec']['template']['spec']['containers'][0]['env'][0],
                         {'name': 'LIGHTWELL_SIM_PUBLIC_URL', 'value': ORIGIN})
        params = [d for d in rendered['trigger.yaml'] if d['kind'] == 'ConfigMap'][0]['data']
        self.assertEqual(params['feed-url'], ORIGIN + '/csaf/v2/vex/feed.json')
        self.assertEqual(params['intake-login'], 'intake-bot')
        self.assertEqual(params['mode'], 'plan')
        configmaps = {d['metadata']['name']: d for d in rendered['trigger-configmaps.yaml']}
        self.assertEqual(sorted(configmaps['remediation-trigger-config']['data']),
                         ['lightwell-policy.json', 'mapping.json', 'otel-example-quarkus.project.json'])
        self.assertEqual(sorted(configmaps['remediation-trigger-code']['data']),
                         sorted(inst.trigger_code_files()))
        [cronjob] = [d for d in rendered['trigger.yaml'] if d['kind'] == 'CronJob']
        self.assertIs(cronjob['spec']['suspend'], True)

    def test_apply_creates_generated_secrets_once_on_stdin_and_is_idempotent(self):
        fake = FakeKubectl(TRIGGER_SECRETS, openshift_answers())
        code, stdout, err = run(['apply', '--platform', 'openshift', '--intake-login', 'intake-bot'], fake)
        self.assertEqual(code, 0, err)
        created = [(args, json.loads(stdin)) for args, stdin in fake.calls if args[0] in ('create', 'replace')]
        self.assertEqual([a for a, _ in created], [('create', '-f', '-')] * 6)
        names = [(d['metadata']['namespace'], d['metadata']['name']) for _, d in created]
        self.assertEqual(names, [('lightwell-sim', 'lightwell-sim-token'),
                                 ('ai-sdlc-runtime', 'remediation-trigger-lightwell'),
                                 ('ortelius', 'arangodb'), ('ortelius', 'token-encryption'),
                                 ('ortelius', 'ortelius-admin-bootstrap'), ('ortelius', 'ortelius-admin')])
        tokens = {d['stringData']['token'] for _, d in created[:2]}
        self.assertEqual(len(tokens), 1, 'the service and the trigger share one token')
        generated = [v for _, d in created for k, v in d['stringData'].items()
                     if k in ('token', 'DBPassword', 'TokenEncryptionKey', 'password')]
        self.assertEqual(len(generated), 6)
        self.assertEqual(len(set(generated)), 5, 'one shared token, four distinct Ortelius values')
        # No generated value reaches an argv, a kubectl apply, stdout or stderr.
        for value in generated:
            for args, stdin in fake.calls:
                self.assertFalse(any(value in a for a in args))
                if stdin and args[0] not in ('create', 'replace'):
                    self.assertNotIn(value, stdin)
            self.assertNotIn(value, stdout + err)
        # Order: namespace, then its Secrets, then the workloads that read them.
        sequence = [(args[0] if args[0] != '-n' else args[2], (documents(stdin)[0]['kind'] if args[0] == 'apply' else
                     json.loads(stdin)['metadata']['name']) if stdin else args[-2:]) for args, stdin in fake.calls
                    if (args[0] if args[0] != '-n' else args[2]) in ('apply', 'create', 'wait', 'rollout')]
        ns_apply = sequence.index(('apply', 'Namespace'), 1)
        secret = sequence.index(('create', 'arangodb'))
        workloads = [i for i, s in enumerate(sequence) if s[0] == 'apply' and i > ns_apply and s[1] != 'Namespace']
        self.assertLess(ns_apply, secret)
        self.assertLess(secret, workloads[0])
        kinds = [d['kind'] + '/' + d['metadata']['name'] for d in applied(fake)]
        self.assertIn('Job/osvdev-initial-load', kinds)
        self.assertNotIn('CronJob/osvdev-job', kinds, 'the incremental loader waits for the initial load')
        self.assertIn('initial OSV load still running', stdout)
        # Second run: the Secrets exist and the initial load is done: nothing is created, the loader is added.
        fake.calls.clear()
        fake.answers[('job', 'osvdev-initial-load', '{.status.succeeded}')] = '1'
        code, stdout, err = run(['apply', '--platform', 'openshift', '--intake-login', 'intake-bot'], fake)
        self.assertEqual(code, 0, err)
        self.assertEqual([a for a, _ in fake.calls if a[0] in ('create', 'replace')], [])
        self.assertIn('CronJob/osvdev-job', [d['kind'] + '/' + d['metadata']['name'] for d in applied(fake)])
        # Third run: the loader exists, so the initial load is never applied again.
        fake.calls.clear()
        fake.objects.add(('cronjob', 'ortelius', 'osvdev-job'))
        code, stdout, err = run(['apply', '--platform', 'openshift', '--intake-login', 'intake-bot'], fake)
        self.assertEqual(code, 0, err)
        self.assertNotIn('Job/osvdev-initial-load', [d['kind'] + '/' + d['metadata']['name'] for d in applied(fake)])
        for args, stdin in fake.calls:
            if 'apply' in args:
                self.assertIn('--server-side', args)
                self.assertFalse(any(d['kind'] == 'Secret' and d.get('stringData') for d in documents(stdin or '')))

    def test_rotate_token_replaces_both_secrets(self):
        objects = TRIGGER_SECRETS | {('secret', 'lightwell-sim', 'lightwell-sim-token'),
                                     ('secret', 'ai-sdlc-runtime', 'remediation-trigger-lightwell')}
        fake = FakeKubectl(objects, openshift_answers())
        code, _, err = run(['apply', '--platform', 'openshift', '--components', 'lightwell-sim,trigger',
                            '--intake-login', 'intake-bot', '--rotate-token'], fake)
        self.assertEqual(code, 0, err)
        replaced = [json.loads(stdin) for args, stdin in fake.calls if args[0] == 'replace']
        self.assertEqual(len(replaced), 2)
        self.assertEqual(len({d['stringData']['token'] for d in replaced}), 1)

    def test_trigger_alone_refuses_to_invent_a_token_the_service_does_not_have(self):
        fake = FakeKubectl(TRIGGER_SECRETS, openshift_answers())
        code, _, err = run(['apply', '--platform', 'openshift', '--components', 'trigger',
                            '--intake-login', 'intake-bot'], fake)
        self.assertEqual(code, 1)
        self.assertIn('install it together with lightwell-sim', err)

    def test_preflight_refuses_before_any_change(self):
        cases = [
            (['--intake-login', 'intake-bot'], set(), 'missing Secrets in ai-sdlc-runtime: ai-sdlc-github-client'),
            (['--intake-login', 'intake-bot', '--trigger-mode', 'create'], {('secret', 'ai-sdlc-runtime',
                                                                             'ai-sdlc-github-client')},
             'ai-sdlc-publication-client'),
            (['--intake-login', 'intake-bot', '--ortelius-login'], TRIGGER_SECRETS, 'remediation-trigger-ortelius'),
            ([], TRIGGER_SECRETS, '--intake-login must be'),
            (['--intake-login', 'bad login'], TRIGGER_SECRETS, '--intake-login must be'),
        ]
        for extra, objects, message in cases:
            with self.subTest(message=message):
                fake = FakeKubectl(objects, openshift_answers())
                code, _, err = run(['apply', '--platform', 'openshift'] + extra, fake)
                self.assertEqual(code, 1)
                self.assertIn(message, err)
                self.assertEqual(fake.mutations(), [])
        fake = FakeKubectl(TRIGGER_SECRETS, openshift_answers(), routes=False)
        code, _, err = run(['apply', '--platform', 'openshift', '--intake-login', 'x'], fake)
        self.assertIn('no route.openshift.io API', err)
        self.assertEqual(fake.mutations(), [])

    def test_openshift_route_host_must_match_the_feed_origin(self):
        answers = openshift_answers()
        answers[('route', 'lightwell-sim', '{.spec.host}')] = 'other.example.test'
        fake = FakeKubectl(TRIGGER_SECRETS, answers)
        code, _, err = run(['apply', '--platform', 'openshift', '--components', 'lightwell-sim'], fake)
        self.assertEqual(code, 1)
        self.assertIn('Route lightwell-sim has host other.example.test', err)

    def test_kubernetes_needs_a_feed_origin_and_renders_a_fixed_non_root_identity(self):
        fake = FakeKubectl(TRIGGER_SECRETS)
        code, _, err = run(['plan', '--platform', 'kubernetes', '--intake-login', 'intake-bot'], fake)
        self.assertEqual(code, 1)
        self.assertIn('--feed-origin is required on kubernetes', err)
        for bad in ('http://feed.example.test', 'https://feed.example.test/path', 'https://user@feed.example.test',
                    'https://10.0.0.1'):
            with self.subTest(origin=bad):
                code, _, err = run(['plan', '--platform', 'kubernetes', '--intake-login', 'intake-bot',
                                    '--feed-origin', bad], FakeKubectl(TRIGGER_SECRETS))
                self.assertEqual(code, 1)
                self.assertIn('--feed-origin must be', err)
        with tempfile.TemporaryDirectory() as out:
            code, _, err = run(['plan', '--platform', 'kubernetes', '--intake-login', 'intake-bot', '--feed-origin',
                                'https://feed.example.test', '--ingress-namespace', 'gateway-system',
                                '--output', out], FakeKubectl(TRIGGER_SECRETS))
            self.assertEqual(code, 0, err)
            rendered = {p.name: documents(p.read_text()) for p in Path(out).iterdir()}
        sim = rendered['lightwell-sim.yaml']
        self.assertNotIn('Route', [d['kind'] for d in sim])
        [policy] = [d for d in sim if d['kind'] == 'NetworkPolicy']
        self.assertEqual(policy['spec']['ingress'][0]['from'][0]['namespaceSelector']['matchLabels'],
                         {'kubernetes.io/metadata.name': 'gateway-system'})
        identity = {'runAsUser': 65532, 'runAsGroup': 65532, 'fsGroup': 65532}
        everything = [d for docs in rendered.values() for d in docs]
        for ref, kind, namespace, name, pod in admission.pod_templates(everything):
            if namespace == 'lightwell-sim':
                continue  # the distroless image declares its numeric nonroot user
            with self.subTest(pod=ref):
                self.assertEqual({k: pod['securityContext'].get(k) for k in identity}, identity)
                self.assertEqual([p for p in admission.pod_violations(ref, pod, identity)
                                  if 'fixed' not in p], [])
        dns = [d for d in rendered['ortelius.yaml'] if d['metadata']['name'] == 'allow-dns-egress'][0]
        self.assertEqual(dns['spec']['egress'][0]['to'][0]['namespaceSelector']['matchLabels'],
                         {'kubernetes.io/metadata.name': 'kube-system'})

    def test_loader_exceptions_add_cluster_networks_outside_the_private_ranges(self):
        network = {'status': {'serviceNetwork': ['198.51.100.0/24'],
                              'clusterNetwork': [{'cidr': '10.128.0.0/14'}, {'cidr': '198.18.0.0/15'}]}}
        fake = FakeKubectl(TRIGGER_SECRETS, openshift_answers(), network=network)
        with tempfile.TemporaryDirectory() as out:
            code, _, err = run(['plan', '--platform', 'openshift', '--components', 'ortelius', '--output', out,
                                '--exclude-cidr', '203.0.113.0/24'], fake)
            self.assertEqual(code, 0, err)
            docs = documents((Path(out) / 'ortelius.yaml').read_text())
        [policy] = [d for d in docs if d['metadata']['name'] == 'osv-loader-egress-https']
        excepted = policy['spec']['egress'][0]['to'][0]['ipBlock']['except']
        self.assertEqual(excepted[-3:], ['198.18.0.0/15', '198.51.100.0/24', '203.0.113.0/24'])
        self.assertNotIn('10.128.0.0/14', excepted)
        self.assertEqual(run(['plan', '--platform', 'openshift', '--components', 'ortelius', '--exclude-cidr',
                              '10.0.0.1/8'], FakeKubectl())[0], 1)

    def test_trigger_modes_and_schedule(self):
        fake = FakeKubectl(TRIGGER_SECRETS | {('secret', 'ai-sdlc-runtime', 'remediation-trigger-ortelius')},
                           openshift_answers())
        with tempfile.TemporaryDirectory() as out:
            code, _, err = run(['plan', '--platform', 'openshift', '--components', 'lightwell-sim,trigger',
                                '--intake-login', 'intake-bot', '--trigger-mode', 'create', '--enable-schedule',
                                '--ortelius-login', '--output', out], fake)
            self.assertEqual(code, 0, err)
            docs = documents((Path(out) / 'trigger.yaml').read_text())
        argv = overlay.expanded_argv(docs)
        parsed = overlay.trigger.parser().parse_args(argv)
        self.assertEqual((parsed.mode, parsed.ortelius_user), ('create', 'remediation-trigger'))
        self.assertIsNotNone(parsed.issues_token_file)
        [cronjob] = [d for d in docs if d['kind'] == 'CronJob']
        self.assertIs(cronjob['spec']['suspend'], False)

    def test_uninstall_removes_only_what_it_labelled(self):
        answers = {('namespace', 'ortelius', '{.metadata.labels.ai-sdlc\\.io/installed-by}'): inst.OWNER,
                   ('namespace', 'lightwell-sim', '{.metadata.labels.ai-sdlc\\.io/installed-by}'): ''}
        fake = FakeKubectl({('namespace', None, 'ortelius'), ('namespace', None, 'lightwell-sim')}, answers)
        code, stdout, err = run(['uninstall', '--platform', 'openshift'], fake)
        self.assertEqual(code, 0, err)
        deletes = [args for args, _ in fake.mutations()]
        self.assertEqual(deletes, [
            ('-n', 'ai-sdlc-runtime', 'delete', 'cronjob,networkpolicy,configmap,secret', '-l',
             'ai-sdlc.io/installed-by=inventory-remediation,ai-sdlc.io/inventory-remediation-component=trigger',
             '--ignore-not-found', '--wait=true'),
            ('delete', 'namespace', 'ortelius', '--ignore-not-found', '--wait=true', '--timeout=600s')])
        self.assertIn('keep namespace lightwell-sim: this installer did not create it', stdout)
        # Repeating it is safe.
        fake = FakeKubectl()
        code, stdout, _ = run(['uninstall', '--platform', 'openshift', '--components', 'ortelius'], fake)
        self.assertEqual(code, 0)
        self.assertIn('namespace ortelius is already gone', stdout)

    def test_seed_publishes_through_a_port_forward_and_stops_it(self):
        with tempfile.TemporaryDirectory() as tmp:
            sbom = Path(tmp, 'sbom.cdx.json')
            sbom.write_text('{}')
            seed = json.loads((inst.DEPLOY / 'seed.example.json').read_text())
            seed['releases'][0].update(commit='a' * 40, imageDigest='sha256:' + 'b' * 64)
            Path(tmp, 'seed.json').write_text(json.dumps(seed))
            published = []
            fake = FakeKubectl()
            with mock.patch.object(inst, 'wait_for_port'), \
                    mock.patch.object(inst, 'publish', side_effect=lambda r, url: published.append((r, url))):
                code, stdout, err = run(['apply', '--platform', 'openshift', '--components', 'seed', '--seed',
                                         str(Path(tmp, 'seed.json'))], fake)
            self.assertEqual(code, 0, err)
            [(release, url)] = published
            self.assertEqual(release['sbom'], sbom.resolve())
            self.assertRegex(url, r'^http://127\.0\.0\.1:[0-9]+$')
            self.assertTrue(fake.forwards[0].terminated)
            forward = [a for a, _ in fake.calls if 'port-forward' in a][0]
            self.assertEqual(forward[:4], ('-n', 'ortelius', 'port-forward', 'svc/ortelius'))
            # The publisher's argv carries no credential: Ortelius takes anonymous writes (network isolation
            # is the control), and the seed has no password field.
            calls = []
            inst.publish(dict(release), 'http://127.0.0.1:1',
                         run=lambda argv, **kw: calls.append(argv) or Done())
            self.assertNotIn('--ortelius-password-file', calls[0])
            self.assertEqual(calls[0][calls[0].index('--commit') + 1], 'a' * 40)

    def test_seed_file_validation(self):
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, 'sbom.cdx.json').write_text('{}')
            good = json.loads((inst.DEPLOY / 'seed.example.json').read_text())
            good['releases'][0].update(commit='a' * 40, imageDigest='sha256:' + 'b' * 64)
            path = Path(tmp, 'seed.json')
            for change, message in (
                    ({'commit': 'abc'}, 'commit must be'), ({'imageDigest': 'latest'}, 'imageDigest must be'),
                    ({'sbom': 'missing.json'}, 'does not exist'), ({'token': 'x'}, 'unknown fields'),
                    ({'endpoint': ''}, 'missing endpoint')):
                with self.subTest(message=message):
                    seed = json.loads(json.dumps(good))
                    seed['releases'][0].update(change)
                    path.write_text(json.dumps(seed))
                    with self.assertRaisesRegex(inst.InstallError, message):
                        inst.load_seed(path)
            path.write_text(json.dumps(good))
            self.assertEqual(len(inst.load_seed(path)), 1)
            path.write_text(json.dumps(dict(good, schema='other')))
            with self.assertRaisesRegex(inst.InstallError, 'is not ai-sdlc'):
                inst.load_seed(path)

    def test_trigger_config_files_refuse_paths(self):
        with tempfile.TemporaryDirectory() as tmp:
            mapping = json.loads((inst.TRIGGER_EXAMPLE / 'mapping.json').read_text())
            mapping['policy'] = '../secret.json'
            path = Path(tmp, 'mapping.json')
            path.write_text(json.dumps(mapping))
            with self.assertRaisesRegex(inst.InstallError, 'plain file name'):
                inst.trigger_config_files(path)
            mapping['policy'] = 'absent.json'
            path.write_text(json.dumps(mapping))
            with self.assertRaisesRegex(inst.InstallError, 'not found'):
                inst.trigger_config_files(path)

    def test_status_reports_without_secret_data(self):
        answers = {('configmap', 'remediation-trigger-params', '{.data}'): json.dumps({'mode': 'plan'}),
                   ('job', 'ortelius-db-init', '{.status.succeeded}'): '1'}
        fake = FakeKubectl(answers=answers)
        code, stdout, err = run(['status', '--platform', 'openshift'], fake)
        self.assertEqual(code, 0, err)
        report = json.loads(stdout)
        self.assertEqual(report['trigger']['params'], {'mode': 'plan'})
        self.assertTrue(report['ortelius']['jobsSucceeded']['ortelius-db-init'])
        self.assertTrue(fake.calls)
        for args, _ in fake.calls:
            self.assertNotIn('secret', args)
        self.assertEqual(fake.mutations(), [])


class OrteliusRenderTests(unittest.TestCase):
    def test_committed_render_matches_the_pinned_chart(self):
        helm = os.environ.get('AI_SDLC_TEST_HELM') or shutil.which('helm')
        required = os.environ.get('INVENTORY_REMEDIATION_REQUIRE_RENDER') == '1'
        if not helm or yaml is None:
            if required:
                self.fail('helm and PyYAML are required for the render check')
            self.skipTest('helm or PyYAML not installed')
        try:
            rendered = render.render(helm, os.path.join(tempfile.gettempdir(), 'ai-sdlc-test-charts'))
        except OSError as error:
            if required:
                raise
            self.skipTest('chart not reachable: %s' % error)
        for key, text in rendered.items():
            self.assertEqual(render.OUTPUTS[key].read_text(), text, 'stale: re-run tools/inventory_remediation_render.py')

    def test_chart_hash_is_verified_before_use(self):
        lock = render.load_lock()
        chart = dict(lock['charts']['ortelius'])
        with tempfile.TemporaryDirectory() as cache:
            def opener(url, timeout):
                return io.BytesIO(b'not the chart')
            with self.assertRaisesRegex(render.RenderError, 'does not match the lock'):
                render.fetch_chart(chart, cache, opener=opener)
            self.assertEqual(os.listdir(cache), [])
            with self.assertRaisesRegex(render.RenderError, 'https'):
                render.fetch_chart(dict(chart, url='http://example.test/x.tgz', sha256='0' * 64), cache)

    def test_lock_pins_every_image_the_manifests_use(self):
        lock = render.load_lock()
        pinned = set(lock['images'].values())
        text = '\n'.join(p.read_text() for p in (ROOT / 'deploy' / 'inventory-remediation').rglob('*.yaml'))
        text += (ROOT / 'examples/integrations/lightwell-sim/deploy/deployment.yaml').read_text()
        text += (ROOT / 'examples/integrations/remediation-trigger/cronjob.yaml').read_text()
        used = set(re.findall(r'image:\s*"?([^\s"]+)', text))
        self.assertEqual(used, pinned)
        for image in used:
            self.assertRegex(image, r'@sha256:[0-9a-f]{64}$')
        self.assertRegex(lock['charts']['ortelius']['sha256'], r'^[0-9a-f]{64}$')

    def test_render_drops_secret_carriers_and_patches_the_api(self):
        if yaml is None:
            self.skipTest('PyYAML not installed')
        docs = documents(render.OUTPUTS['base'].read_text())
        kinds = {(d['kind'], d['metadata']['name']) for d in docs}
        for dropped in render.DROP_NAMED | {('StorageClass', 'ortelius-sc'), ('Ingress', 'frontend-ingress')}:
            self.assertNotIn(dropped, kinds)
        [api] = [d for d in docs if d['kind'] == 'Deployment' and d['metadata']['name'] == 'ortelius']
        env = {e['name']: e for e in api['spec']['template']['spec']['containers'][0]['env']}
        self.assertEqual(env['LAZY_CVE_EDGES']['value'], 'true')
        self.assertEqual(env['ADMIN_PASSWORD']['valueFrom']['secretKeyRef']['name'], 'ortelius-admin-bootstrap')
        self.assertNotIn('RBAC_REPO', env)
        [arango] = [d for d in docs if d['kind'] == 'StatefulSet']
        self.assertEqual(arango['spec']['template']['spec']['containers'][0]['workingDir'], '/tmp')
        self.assertNotIn('storageClassName', arango['spec']['volumeClaimTemplates'][0]['spec'])
        for document in docs:
            if document['kind'] == 'Service':
                self.assertEqual(document['spec']['type'], 'ClusterIP')


if __name__ == '__main__':
    unittest.main()
