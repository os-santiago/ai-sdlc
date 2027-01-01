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
import importlib.util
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


NETWORK = {'status': {'serviceNetwork': ['172.30.0.0/16'], 'clusterNetwork': [{'cidr': '10.128.0.0/14'}]}}
OWNED = {'ai-sdlc.io/installed-by': 'inventory-remediation'}
ALIASES = {'pvc': 'persistentvolumeclaim'}
MARKER = 'synthetic-stderr-marker-7f3a'
OSV_CONDITIONS = inst.OSV_CONDITIONS


def osv_snapshots(failed, complete):
    """The answers of the one-snapshot condition read, from per-condition answers (a value or a list of them,
    the last one repeating; a Done is returned as it is)."""
    failed = failed if isinstance(failed, list) else [failed]
    complete = complete if isinstance(complete, list) else [complete]
    result = []
    for i in range(max(len(failed), len(complete))):
        f, c = failed[min(i, len(failed) - 1)], complete[min(i, len(complete) - 1)]
        result.append(f if isinstance(f, Done) else f + '|' + c)
    return result


def request_timeouts(calls):
    """The --request-timeout of every OSV-load read, in seconds."""
    return [int(a[len('--request-timeout='):-2]) / 1000 for args, _ in calls
            if 'job' in args and 'osvdev-initial-load' in args for a in args if a.startswith('--request-timeout=')]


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


def matches(labels, selector):
    for term in selector.split(','):
        if '!=' in term:
            key, value = term.split('!=')
            if labels.get(key) == value:
                return False
        else:
            key, value = term.split('=')
            if labels.get(key) != value:
                return False
    return True


class FakeKubectl(inst.Kubectl):
    """Cluster state: objects {(kind, namespace, name): {'labels': {}, 'keys': set()}} (kind lower-case;
    tuples given as a set are unlabelled, i.e. not the installer's); other jsonpath answers by (kind, name,
    path). `apply` and `create` record what they write, `delete` honours names and label selectors."""

    def __init__(self, objects=(), answers=None, network=NETWORK, routes=True, after_apply=None,
                 fail_secret_writes=False):
        super().__init__(overlay.KUBECTL)
        self.objects = {}
        for item in objects:
            meta = objects[item] if isinstance(objects, dict) else {}
            self.objects[item] = self.entry(meta.get('labels', {}), meta.get('keys', ()), meta.get('uid'))
        self.answers = dict(answers or {})
        self.network = network
        self.routes = routes
        self.after_apply = after_apply
        self.fail_secret_writes = fail_secret_writes
        self.calls = []
        self.forwards = []
        self._run = self.fake_run
        self._popen = self.fake_popen

    def entry(self, labels=(), keys=(), uid=None, data=None):
        self.uids = getattr(self, 'uids', 0) + 1
        return {'labels': dict(labels), 'keys': set(keys), 'uid': uid or 'uid-%04d' % self.uids,
                'data': dict(data or {})}

    def fake_popen(self, argv, **kwargs):
        self.calls.append((tuple(argv[1:]), None))
        forward = FakeForward()
        self.forwards.append(forward)
        return forward

    def record(self, text):
        for document in documents(text):
            meta = document['metadata']
            key = (document['kind'].lower(), meta.get('namespace'), meta['name'])
            entry = self.objects.get(key) or self.objects.setdefault(key, self.entry())
            entry['labels'] = dict(meta.get('labels') or {})
            entry['keys'] = set(document.get('stringData') or document.get('data') or {})
            if document['kind'] == 'ConfigMap':
                entry['data'] = dict(document.get('data') or {})
            if key == ('statefulset', 'ortelius', 'arangodb'):
                # The StatefulSet controller creates the claim from the claim template, without labels.
                pvc = ('persistentvolumeclaim', 'ortelius', inst.ARANGO_PVC)
                self.objects.setdefault(pvc, self.entry())

    def fake_run(self, argv, input=None, **kwargs):
        args = list(argv[1:])
        self.calls.append((tuple(args), input))
        namespace = None
        if args[0] == '-n':
            namespace, args = args[1], args[2:]
        verb = args[0]
        if '-n' in args:
            namespace = args[args.index('-n') + 1]
        if verb == 'kustomize':
            return subprocess.run(argv, capture_output=True, text=True, check=False)
        if verb == 'api-resources':
            return Done('routes.route.openshift.io\n' if self.routes else '')
        if verb == 'get':
            kind, name = ALIASES.get(args[1], args[1]), args[2]
            output = args[args.index('-o') + 1]
            if kind == 'network.config.openshift.io':
                return Done(json.dumps(self.network)) if self.network else Done('', 1, 'forbidden')
            entry = self.objects.get((kind, namespace, name))
            if output == 'name':
                return Done('%s/%s\n' % (kind, name) if entry else '')
            if output.startswith('go-template='):
                return Done(''.join(k + ' ' for k in sorted(entry['keys'])) if entry else '')
            path = output[len('jsonpath='):]
            if path == '{.metadata.name}|{.metadata.labels.ai-sdlc\\.io/installed-by}':
                return Done(name + '|' + entry['labels'].get(inst.OWNER_LABEL, '') if entry else '')
            label = re.fullmatch(r'\{\.metadata\.labels\.(.+)\}', path)
            if label:
                return Done(entry['labels'].get(label.group(1).replace('\\.', '.'), '') if entry else '')
            if path == '{.metadata.uid}' and kind != 'job':
                return Done(entry['uid'] if entry else '')
            data = re.fullmatch(r'\{\.data\.([A-Za-z0-9._-]+)\}', path)
            if data:
                return Done(entry['data'].get(data.group(1), '') if entry else '')
            answer = self.answers.get((kind, name, path), '')
            if isinstance(answer, list):
                # A sequence of answers, one per query; the last one repeats.
                answer = answer.pop(0) if len(answer) > 1 else answer[0]
            return answer if isinstance(answer, Done) else Done(answer)
        if verb in ('create', 'replace'):
            if self.fail_secret_writes and '"kind": "Secret"' in input:
                return Done('', 1, 'error: rejected object %s' % MARKER)
            self.record(input)
        if verb == 'apply':
            self.record(input)
            if self.after_apply:
                self.answers.update(self.after_apply)
        if verb == 'delete':
            kinds = [ALIASES.get(k, k) for k in args[1].split(',')]
            name = args[2] if len(args) > 2 and not args[2].startswith('-') else None
            selector = args[args.index('-l') + 1] if '-l' in args else None
            fields = [a.split('=', 1)[1] for a in args if a.startswith('--field-selector=')]
            if name and (selector or fields):
                # kubectl (cli-runtime resource builder) rejects this before --ignore-not-found applies.
                return Done('', 1, 'error: name cannot be provided when a selector is specified')
            field_name = None
            for field in fields:
                key, _, value = field.partition('=')
                if key != 'metadata.name':
                    return Done('', 1, 'error: unsupported field selector in this fake: ' + field)
                field_name = value
            for key in list(self.objects):
                if key[0] in kinds and key[1] == namespace and (name is None or key[2] == name) and (
                        field_name is None or key[2] == field_name) and (
                        selector is None or matches(self.objects[key]['labels'], selector)):
                    del self.objects[key]
        return Done()

    def mutations(self):
        def verb(args):
            return args[0] if args[0] != '-n' else args[2]
        return [(args, stdin) for args, stdin in self.calls
                if verb(args) in ('apply', 'create', 'replace', 'delete', 'patch')]


def owned(component, **labels):
    return {'labels': dict(OWNED, **{inst.COMPONENT_LABEL: component}, **labels)}


def openshift_answers(extra=None):
    answers = {('ingresses.config.openshift.io', 'cluster', '{.spec.domain}'): DOMAIN,
               ('route', 'lightwell-sim', '{.spec.host}'): ORIGIN[len('https://'):]}
    answers.update(extra or {})
    return answers


TRIGGER_SECRETS = {('namespace', None, 'ai-sdlc-runtime'): {},
                   ('secret', 'ai-sdlc-runtime', 'ai-sdlc-github-client'): {},
                   ('secret', 'ai-sdlc-runtime', 'ai-sdlc-publication-client'): {}}
APPLY = ['apply', '--platform', 'openshift', '--intake-login', 'intake-bot']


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


def secret_writes(fake):
    return [(args, json.loads(stdin)) for args, stdin in fake.calls
            if args[0] in ('create', 'replace') and stdin.startswith('{') and '"kind": "Secret"' in stdin]


def with_tokens(objects, sim_generation='g1', trigger_generation='g1'):
    objects = dict(objects)
    gen = inst.TOKEN_GENERATION_LABEL
    if sim_generation is not None:
        objects[('secret', 'lightwell-sim', inst.SIM_SECRET.name)] = owned('lightwell-sim', **{gen: sim_generation})
    if trigger_generation is not None:
        objects[('secret', 'ai-sdlc-runtime', inst.TRIGGER_SECRET.name)] = owned('trigger', **{gen: trigger_generation})
    return objects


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
            self.assertIn('would: generate one Lightwell token into lightwell-sim/lightwell-sim-token and '
                          'ai-sdlc-runtime/remediation-trigger-lightwell (never printed)', stdout)
            self.assertIn('would: create namespace ortelius', stdout)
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
        # The database preparation reads its connection from a mounted file: no password in env or argv.
        [db_init] = [d for d in rendered['ortelius.yaml'] if d['metadata']['name'] == 'ortelius-db-init'
                     and d['kind'] == 'Job']
        pod = db_init['spec']['template']['spec']
        container = pod['containers'][0]
        self.assertNotIn('args', container)
        self.assertEqual(container['command'][:3], ['arangosh', '--configuration',
                                                    '/etc/ortelius-db-init/arangosh.conf'])
        # A custom --configuration drops the image default that names the JS startup directory;
        # arangosh then exits 1 silently (seen live on OpenShift 4.21 with arangodb 3.12.14).
        self.assertEqual(container['command'][3:5], ['--javascript.startup-directory',
                                                     '/usr/share/arangodb3/js'])
        self.assertNotIn('--quiet', container['command'])
        self.assertFalse([e for e in container.get('env', []) if 'valueFrom' in e])
        [volume] = [v for v in pod['volumes'] if v['name'] == 'connection']
        self.assertEqual(volume['secret'], {'secretName': 'arangodb', 'defaultMode': 0o440,
                                            'items': [{'key': 'arangosh.conf', 'path': 'arangosh.conf'}]})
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
        code, stdout, err = run(APPLY, fake)
        self.assertEqual(code, 0, err)
        created = secret_writes(fake)
        self.assertEqual([a for a, _ in created], [('create', '-f', '-')] * 6)
        names = [(d['metadata']['namespace'], d['metadata']['name']) for _, d in created]
        self.assertEqual(names, [('lightwell-sim', 'lightwell-sim-token'),
                                 ('ai-sdlc-runtime', 'remediation-trigger-lightwell'),
                                 ('ortelius', 'arangodb'), ('ortelius', 'token-encryption'),
                                 ('ortelius', 'ortelius-admin-bootstrap'), ('ortelius', 'ortelius-admin')])
        tokens = {d['stringData']['token'] for _, d in created[:2]}
        self.assertEqual(len(tokens), 1, 'the service and the trigger share one token')
        generations = {d['metadata']['labels'][inst.TOKEN_GENERATION_LABEL] for _, d in created[:2]}
        self.assertEqual(len(generations), 1)
        for _, document in created[2:]:
            self.assertEqual(document['metadata']['labels'][inst.RETAIN_LABEL], 'true')
        arangodb = created[2][1]['stringData']
        self.assertIn('\npassword = %s\n' % arangodb['DBPassword'], arangodb['arangosh.conf'])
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
        # Namespaces are created exclusively, before their Secrets; workloads are applied after them.
        writes = [(args[0], documents(stdin)[0]['kind'], documents(stdin)[0]['metadata']['name'])
                  for args, stdin in fake.calls if args[0] in ('create', 'replace', 'apply')]
        self.assertLess(writes.index(('create', 'Namespace', 'ortelius')), writes.index(('create', 'Secret', 'arangodb')))
        first_ortelius_apply = [i for i, w in enumerate(writes) if w[0] == 'apply' and w[2] != 'lightwell-sim'
                                and i > writes.index(('create', 'Secret', 'arangodb'))]
        self.assertTrue(first_ortelius_apply)
        self.assertNotIn('Namespace', [d['kind'] for d in applied(fake)], 'a new namespace is never applied')
        kinds = [d['kind'] + '/' + d['metadata']['name'] for d in applied(fake)]
        self.assertIn('Job/osvdev-initial-load', kinds)
        self.assertNotIn('CronJob/osvdev-job', kinds, 'the incremental loader waits for the initial load')
        self.assertIn('initial OSV load still running', stdout)
        # Second run: the Secrets exist and the initial load is done: nothing is created, the loader is added.
        fake.calls.clear()
        fake.answers[('job', 'osvdev-initial-load', OSV_CONDITIONS)] = '|True'
        code, stdout, err = run(APPLY, fake)
        self.assertEqual(code, 0, err)
        self.assertEqual([a for a, _ in fake.calls if a[0] in ('create', 'replace')], [])
        self.assertIn('keep the Lightwell token Secrets (same generation)', stdout)
        self.assertIn('CronJob/osvdev-job', [d['kind'] + '/' + d['metadata']['name'] for d in applied(fake)])
        # Third run: the loader exists, so the initial load is never applied again.
        fake.calls.clear()
        code, stdout, err = run(APPLY, fake)
        self.assertEqual(code, 0, err)
        self.assertNotIn('Job/osvdev-initial-load', [d['kind'] + '/' + d['metadata']['name'] for d in applied(fake)])
        for args, stdin in fake.calls:
            if 'apply' in args:
                self.assertIn('--server-side', args)
                self.assertFalse(any(d['kind'] == 'Secret' and d.get('stringData') for d in documents(stdin or '')))

    def test_existing_objects_it_did_not_create_are_refused_before_any_write(self):
        for foreign in (('namespace', None, 'ortelius'), ('namespace', None, 'lightwell-sim'),
                        ('configmap', 'ai-sdlc-runtime', 'remediation-trigger-config'),
                        ('cronjob', 'ai-sdlc-runtime', 'remediation-trigger'),
                        ('secret', 'ai-sdlc-runtime', inst.TRIGGER_SECRET.name),
                        ('secret', 'ortelius', 'arangodb'), ('statefulset', 'ortelius', 'arangodb')):
            for labels in ({}, {inst.OWNER_LABEL: 'another-tool'}):
                with self.subTest(foreign=foreign, labels=labels):
                    objects = {**TRIGGER_SECRETS, foreign: {'labels': labels}}
                    fake = FakeKubectl(objects, openshift_answers())
                    code, _, err = run(APPLY, fake)
                    self.assertEqual(code, 1)
                    self.assertIn('were not created by this installer', err)
                    self.assertIn(foreign[2], err)
                    self.assertEqual(fake.mutations(), [])

    def test_uninstall_keeps_unrelated_objects_namespaces_and_data(self):
        unrelated_before = {('configmap', 'ai-sdlc-runtime', 'before'): {},
                            ('secret', 'ai-sdlc-runtime', 'kept-secret'): {'labels': {inst.COMPONENT_LABEL: 'trigger'}},
                            ('cronjob', 'ai-sdlc-runtime', 'other-tool'): {'labels': {inst.OWNER_LABEL: 'other'}}}
        fake = FakeKubectl({**TRIGGER_SECRETS, **unrelated_before}, openshift_answers())
        self.assertEqual(run(APPLY, fake)[0], 0)
        unrelated_after = {('configmap', 'ortelius', 'after'): {},
                           ('deployment', 'lightwell-sim', 'after'): {},
                           ('secret', 'ortelius', 'after'): {'labels': {inst.OWNER_LABEL: 'other'}}}
        for key, meta in unrelated_after.items():
            fake.objects[key] = fake.entry(meta.get('labels', {}))
        installed = set(fake.objects)
        code, stdout, err = run(['uninstall', '--platform', 'openshift'], fake)
        self.assertEqual(code, 0, err)
        remaining = set(fake.objects)
        for key in list(unrelated_before) + list(unrelated_after) + list(TRIGGER_SECRETS):
            self.assertIn(key, remaining)
        for namespace in ('ortelius', 'lightwell-sim', 'ai-sdlc-runtime'):
            self.assertIn(('namespace', None, namespace), remaining)
            self.assertIn('retain namespace ' + namespace, stdout)
        retained = {k for k in remaining if k[0] == 'secret' and k[1] == 'ortelius' and k[2] != 'after'}
        self.assertEqual(retained, {('secret', 'ortelius', ref.name) for ref in inst.ORTELIUS_SECRETS})
        gone = installed - remaining
        self.assertIn(('statefulset', 'ortelius', 'arangodb'), gone)
        self.assertIn(('secret', 'lightwell-sim', inst.SIM_SECRET.name), gone)
        self.assertIn(('configmap', 'ai-sdlc-runtime', 'remediation-trigger-params'), gone)
        self.assertNotIn(('delete', 'namespace'), [a[:2] for a, _ in fake.calls])
        # A later apply finds an initialized stack with its credentials and data, and reuses them.
        fake.calls.clear()
        code, _, err = run(APPLY, fake)
        self.assertEqual(code, 0, err)
        self.assertEqual([d['metadata']['name'] for _, d in secret_writes(fake)
                          if d['metadata']['namespace'] == 'ortelius'], [])
        # Repeating it is safe; a missing namespace is reported, not created.
        code, stdout, _ = run(['uninstall', '--platform', 'openshift', '--components', 'ortelius'], FakeKubectl())
        self.assertEqual(code, 0)
        self.assertIn('namespace ortelius does not exist', stdout)

    def test_uninstall_never_deletes_a_claim_under_any_flags(self):
        pvc = ('persistentvolumeclaim', 'ortelius', inst.ARANGO_PVC)
        self.assertNotIn('pvc', inst.OWNED_KINDS.split(','))
        self.assertNotIn('persistentvolumeclaim', inst.OWNED_KINDS.split(','))
        extras = ([], ['--rotate-token'], ['--enable-schedule'], ['--trigger-mode', 'create'], ['--ortelius-login'],
                  ['--osv-wait-minutes', '5'], ['--trigger-namespace', 'ai-sdlc-runtime'])
        selections = (None, 'ortelius', 'ortelius,trigger', 'lightwell-sim,ortelius', ','.join(inst.COMPONENTS))
        for platform in inst.PLATFORMS:
            for components in selections:
                for extra in extras:
                    argv = ['uninstall', '--platform', platform] + extra
                    if components:
                        argv += ['--components', components]
                    with self.subTest(argv=argv):
                        fake = FakeKubectl(TRIGGER_SECRETS, openshift_answers())
                        self.assertEqual(run(APPLY, fake)[0], 0)
                        self.assertIn(pvc, fake.objects)
                        uid = fake.objects[pvc]['uid']
                        fake.calls.clear()
                        code, stdout, err = run(argv, fake)
                        self.assertEqual(code, 0, err)
                        self.assertEqual(fake.objects[pvc]['uid'], uid)
                        for args, _ in fake.calls:
                            self.assertFalse({'pvc', 'persistentvolumeclaim', 'persistentvolumeclaims'}
                                             & set(','.join(args).split(',')), args)
                            self.assertFalse(any(a.startswith(('pvc/', 'persistentvolumeclaim')) for a in args),
                                             args)
                        if 'ortelius' in (components or 'ortelius'):
                            self.assertIn('retain PVC ortelius/%s' % inst.ARANGO_PVC, stdout)
                            self.assertIn('kubectl -n ortelius delete pvc %s' % inst.ARANGO_PVC, stdout)
                            self.assertEqual(
                                {k for k in fake.objects if k[0] == 'secret' and k[1] == 'ortelius'},
                                {('secret', 'ortelius', ref.name) for ref in inst.ORTELIUS_SECRETS})

    def test_delete_data_flag_is_rejected_as_unknown(self):
        for command in ('uninstall', 'apply', 'plan'):
            with self.subTest(command=command):
                fake = FakeKubectl(TRIGGER_SECRETS, openshift_answers())
                err = io.StringIO()
                with contextlib.redirect_stderr(err), self.assertRaises(SystemExit) as raised:
                    inst.main([command, '--platform', 'openshift', '--delete-data'], kubectl_factory=lambda _: fake)
                self.assertEqual(raised.exception.code, 2)
                self.assertIn('unrecognized arguments: --delete-data', err.getvalue())
                self.assertEqual(fake.calls, [])

    def test_reapply_reuses_a_retained_claim_as_it_is(self):
        pvc = ('persistentvolumeclaim', 'ortelius', inst.ARANGO_PVC)
        fake = FakeKubectl(TRIGGER_SECRETS, openshift_answers())
        self.assertEqual(run(APPLY, fake)[0], 0)
        self.assertEqual(run(['uninstall', '--platform', 'openshift'], fake)[0], 0)
        self.assertIn(pvc, fake.objects)
        # Whatever claim of that name exists is the StatefulSet's volume: the installer neither records,
        # compares nor deletes it.
        fake.objects[pvc] = fake.entry()
        uid = fake.objects[pvc]['uid']
        fake.calls.clear()
        code, stdout, err = run(APPLY, fake)
        self.assertEqual(code, 0, err)
        self.assertEqual(fake.objects[pvc]['uid'], uid)
        self.assertIn('is reused as it is', stdout)
        self.assertFalse([k for k in fake.objects if k[0] == 'configmap' and k[2] == 'ortelius-data-claim'])
        self.assertFalse([a for a, _ in fake.mutations() if 'pvc' in a or 'persistentvolumeclaim' in a])

    def test_trigger_plan_removes_the_mode_marker_the_way_kubectl_accepts(self):
        # Fresh plan install: no marker exists; the delete must be a valid kubectl call.
        fake = FakeKubectl(with_tokens(TRIGGER_SECRETS), openshift_answers())
        code, _, err = run(['apply', '--platform', 'openshift', '--components', 'trigger', '--intake-login',
                            'intake-bot'], fake)
        self.assertEqual(code, 0, err)
        [delete] = [a for a, _ in fake.calls if 'delete' in a]
        self.assertEqual(delete, ('-n', 'ai-sdlc-runtime', 'delete', 'configmap', '-l',
                                  'ai-sdlc.io/installed-by=inventory-remediation',
                                  '--field-selector=metadata.name=' + inst.MODE_MARKER, '--ignore-not-found'))
        # The fake rejects a name with a selector, as kubectl does.
        self.assertEqual(fake('-n', 'x', 'delete', 'configmap', 'name', '-l', 'a=b', check=False).returncode, 1)
        # create, then plan: the owned marker goes; an unowned ConfigMap of that name would be refused earlier.
        self.assertEqual(run(['apply', '--platform', 'openshift', '--components', 'trigger', '--intake-login',
                              'intake-bot', '--trigger-mode', 'create'], fake)[0], 0)
        self.assertIn(('configmap', 'ai-sdlc-runtime', inst.MODE_MARKER), fake.objects)
        self.assertEqual(run(['apply', '--platform', 'openshift', '--components', 'trigger', '--intake-login',
                              'intake-bot'], fake)[0], 0)
        self.assertNotIn(('configmap', 'ai-sdlc-runtime', inst.MODE_MARKER), fake.objects)
        self.assertIn(('configmap', 'ai-sdlc-runtime', 'remediation-trigger-params'), fake.objects)

    def test_initialized_ortelius_refuses_missing_or_incomplete_credentials(self):
        fake = FakeKubectl(TRIGGER_SECRETS, openshift_answers())
        self.assertEqual(run(APPLY, fake)[0], 0)
        self.assertIn(('persistentvolumeclaim', 'ortelius', inst.ARANGO_PVC), fake.objects)
        for name in ('ortelius-admin', 'arangodb', 'token-encryption'):
            with self.subTest(missing=name):
                saved = fake.objects.pop(('secret', 'ortelius', name))
                fake.calls.clear()
                code, _, err = run(APPLY, fake)
                self.assertEqual(code, 1)
                self.assertIn('Ortelius is initialized', err)
                self.assertIn(name, err)
                self.assertIn('the commands uninstall prints', err)
                self.assertEqual(fake.mutations(), [])
                fake.objects[('secret', 'ortelius', name)] = saved
        fake.objects[('secret', 'ortelius', 'arangodb')]['keys'].discard('arangosh.conf')
        fake.calls.clear()
        code, _, err = run(APPLY, fake)
        self.assertEqual(code, 1)
        self.assertIn('has no arangosh.conf key', err)
        self.assertEqual(fake.mutations(), [])

    def test_secret_write_failures_do_not_relay_kubectl_output(self):
        fake = FakeKubectl(TRIGGER_SECRETS, openshift_answers(), fail_secret_writes=True)
        code, stdout, err = run(APPLY, fake)
        self.assertEqual(code, 1)
        self.assertNotIn(MARKER, stdout + err)
        self.assertIn('Secret lightwell-sim/lightwell-sim-token failed', err)
        self.assertIn('not shown', err)

    def test_bootstrap_log_is_discarded_once_after_the_rotation(self):
        uid = '0f1e2d3c-0000-4000-8000-000000000001'
        fake = FakeKubectl(TRIGGER_SECRETS, openshift_answers(
            {('job', 'ortelius-admin-rotate', '{.metadata.uid}'): uid}))
        self.assertEqual(run(APPLY, fake)[0], 0)
        patches = [a for a, _ in fake.calls if 'patch' in a]
        self.assertEqual(len(patches), 1)
        self.assertEqual(patches[0][:5], ('-n', 'ortelius', 'patch', 'deployment', 'ortelius'))
        self.assertEqual(json.loads(patches[0][-1]), {'spec': {'template': {'metadata': {'annotations': {
            inst.LOG_PURGE_ANNOTATION: uid}}}}})
        waits = [i for i, (a, _) in enumerate(fake.calls) if a[-2:] == ('job/ortelius-admin-rotate', '--timeout=900s')]
        self.assertLess(waits[0], fake.calls.index((patches[0], None)))
        fake.calls.clear()
        fake.answers[('deployment', 'ortelius',
                      '{.spec.template.metadata.annotations.ai-sdlc\\.io/bootstrap-log-purged}')] = uid
        self.assertEqual(run(APPLY, fake)[0], 0)
        self.assertEqual([a for a, _ in fake.calls if 'patch' in a], [])

    def test_rotate_token_replaces_both_secrets_with_one_generation(self):
        fake = FakeKubectl(with_tokens(TRIGGER_SECRETS), openshift_answers())
        code, _, err = run(['apply', '--platform', 'openshift', '--components', 'lightwell-sim,trigger',
                            '--intake-login', 'intake-bot', '--rotate-token'], fake)
        self.assertEqual(code, 0, err)
        replaced = [d for args, d in secret_writes(fake) if args[0] == 'replace']
        self.assertEqual(len(replaced), 2)
        self.assertEqual(len({d['stringData']['token'] for d in replaced}), 1)
        self.assertEqual(len({d['metadata']['labels'][inst.TOKEN_GENERATION_LABEL] for d in replaced}), 1)
        self.assertNotEqual(replaced[0]['metadata']['labels'][inst.TOKEN_GENERATION_LABEL], 'g1')
        for components in ('trigger', 'lightwell-sim'):
            with self.subTest(components=components):
                fake = FakeKubectl(with_tokens(TRIGGER_SECRETS), openshift_answers())
                code, _, err = run(['apply', '--platform', 'openshift', '--components', components,
                                    '--intake-login', 'intake-bot', '--rotate-token'], fake)
                self.assertEqual(code, 1)
                self.assertIn('select both components', err)
                self.assertEqual(fake.mutations(), [])

    def test_trigger_alone_refuses_a_missing_or_partly_written_token_pair(self):
        for sim_generation, trigger_generation in ((None, None), ('g1', None), (None, 'g1'), ('g1', 'g2'),
                                                   ('', '')):
            with self.subTest(sim=sim_generation, trigger=trigger_generation):
                fake = FakeKubectl(with_tokens(TRIGGER_SECRETS, sim_generation, trigger_generation),
                                   openshift_answers())
                code, _, err = run(['apply', '--platform', 'openshift', '--components', 'trigger',
                                    '--intake-login', 'intake-bot'], fake)
                self.assertEqual(code, 1)
                self.assertIn('do not hold the same token generation', err)
                self.assertEqual(fake.mutations(), [])
        # Installing both components repairs a partial write with a new shared generation.
        fake = FakeKubectl(with_tokens(TRIGGER_SECRETS, 'g1', 'g2'), openshift_answers())
        code, _, err = run(['apply', '--platform', 'openshift', '--components', 'lightwell-sim,trigger',
                            '--intake-login', 'intake-bot'], fake)
        self.assertEqual(code, 0, err)
        written = [d for _, d in secret_writes(fake)]
        self.assertEqual(len(written), 2)
        self.assertEqual(len({d['metadata']['labels'][inst.TOKEN_GENERATION_LABEL] for d in written}), 1)
        # A consistent pair is kept by a trigger-only run.
        fake = FakeKubectl(with_tokens(TRIGGER_SECRETS), openshift_answers())
        code, _, err = run(['apply', '--platform', 'openshift', '--components', 'trigger',
                            '--intake-login', 'intake-bot'], fake)
        self.assertEqual(code, 0, err)
        self.assertEqual(secret_writes(fake), [])

    def test_preflight_refuses_before_any_change(self):
        cases = [
            (['--intake-login', 'intake-bot'], {}, 'missing Secrets in ai-sdlc-runtime: ai-sdlc-github-client'),
            (['--intake-login', 'intake-bot', '--trigger-mode', 'create'], {('secret', 'ai-sdlc-runtime',
                                                                             'ai-sdlc-github-client'): {}},
             'ai-sdlc-publication-client'),
            (['--intake-login', 'intake-bot', '--ortelius-login'], TRIGGER_SECRETS, 'remediation-trigger-ortelius'),
            ([], TRIGGER_SECRETS, '--intake-login must be'),
            (['--intake-login', 'bad login'], TRIGGER_SECRETS, '--intake-login must be'),
            (['--intake-login', 'intake-bot', '--trigger-namespace', 'elsewhere'],
             {('secret', 'elsewhere', 'ai-sdlc-github-client'): {}},
             '--trigger-namespace elsewhere cannot reach the in-cluster Ortelius API'),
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

    def test_openshift_feed_origin_is_the_route_host(self):
        # A Route that serves another host than --feed-origin: refused before any write.
        fake = FakeKubectl(TRIGGER_SECRETS, openshift_answers())
        code, _, err = run(APPLY + ['--feed-origin', 'https://other.example.test'], fake)
        self.assertEqual(code, 1)
        self.assertIn('Route lightwell-sim serves %s, not --feed-origin https://other.example.test' % ORIGIN, err)
        self.assertEqual(fake.mutations(), [])
        # Trigger only: the Route must exist, and its host is the feed origin.
        answers = openshift_answers()
        del answers[('route', 'lightwell-sim', '{.spec.host}')]
        fake = FakeKubectl(with_tokens(TRIGGER_SECRETS), answers)
        code, _, err = run(['apply', '--platform', 'openshift', '--components', 'trigger',
                            '--intake-login', 'intake-bot', '--feed-origin', ORIGIN], fake)
        self.assertEqual(code, 1)
        self.assertIn('Route lightwell-sim/lightwell-sim does not exist', err)
        self.assertEqual(fake.mutations(), [])
        fake = FakeKubectl(with_tokens(TRIGGER_SECRETS),
                           openshift_answers({('route', 'lightwell-sim', '{.spec.host}'): 'feed.example.test'}))
        with tempfile.TemporaryDirectory() as out:
            code, stdout, err = run(['apply', '--platform', 'openshift', '--components', 'trigger',
                                     '--intake-login', 'intake-bot', '--output', out], fake)
            self.assertEqual(code, 0, err)
            params = [d for d in documents((Path(out) / 'trigger.yaml').read_text()) if d['kind'] == 'ConfigMap']
        self.assertEqual(params[0]['data']['feed-url'], 'https://feed.example.test/csaf/v2/vex/feed.json')
        # A new Route that the router admits with another host than expected: the run stops before the trigger.
        answers = openshift_answers()
        del answers[('route', 'lightwell-sim', '{.spec.host}')]
        fake = FakeKubectl(TRIGGER_SECRETS, answers,
                           after_apply={('route', 'lightwell-sim', '{.spec.host}'): 'other.example.test'})
        code, _, err = run(APPLY, fake)
        self.assertEqual(code, 1)
        self.assertIn('Route lightwell-sim has host other.example.test', err)
        self.assertFalse([d for d in applied(fake) if d['kind'] == 'CronJob'])

    def test_feed_origin_validation(self):
        for bad in ('http://feed.example.test', 'https://feed.example.test/path', 'https://user@feed.example.test',
                    'https://10.0.0.1', 'https://feed.example.test:invalid', 'https://feed.example.test:',
                    'https://feed.example.test:0', 'https://feed.example.test:70000', 'https://feed.example.test:08443',
                    'https://feed.example.test?x=1', 'https://[::1]'):
            with self.subTest(origin=bad):
                with self.assertRaisesRegex(inst.InstallError, '--feed-origin must be'):
                    inst.https_origin(bad)
        self.assertEqual(inst.https_origin('https://feed.example.test:8443/'), 'https://feed.example.test:8443')
        self.assertEqual(inst.https_origin('https://feed.example.test:443'), 'https://feed.example.test')

    def test_kubernetes_needs_origin_and_networks_and_renders_a_fixed_non_root_identity(self):
        fake = FakeKubectl(TRIGGER_SECRETS)
        code, _, err = run(['plan', '--platform', 'kubernetes', '--intake-login', 'intake-bot'], fake)
        self.assertEqual(code, 1)
        self.assertIn('--feed-origin is required on kubernetes', err)
        code, _, err = run(['plan', '--platform', 'kubernetes', '--intake-login', 'intake-bot', '--feed-origin',
                            'https://feed.example.test'], FakeKubectl(TRIGGER_SECRETS))
        self.assertEqual(code, 1)
        self.assertIn('--cluster-network', err)
        with tempfile.TemporaryDirectory() as out:
            code, _, err = run(['plan', '--platform', 'kubernetes', '--intake-login', 'intake-bot', '--feed-origin',
                                'https://feed.example.test', '--ingress-namespace', 'gateway-system',
                                '--cluster-network', '10.96.0.0/12', '--cluster-network', '10.244.0.0/16',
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

    def test_trigger_egress_admits_the_feed_port(self):
        def https_ports(origin):
            with tempfile.TemporaryDirectory() as out:
                code, _, err = run(['plan', '--platform', 'kubernetes', '--intake-login', 'intake-bot',
                                    '--components', 'trigger', '--feed-origin', origin, '--output', out],
                                   FakeKubectl(with_tokens(TRIGGER_SECRETS)))
                self.assertEqual(code, 0, err)
                [policy] = [d for d in documents((Path(out) / 'trigger.yaml').read_text())
                            if d['kind'] == 'NetworkPolicy']
            return policy['spec']['egress'][1]['ports'], len(policy['spec']['egress'])
        self.assertEqual(https_ports('https://feed.example.test'), ([{'protocol': 'TCP', 'port': 443}], 3))
        self.assertEqual(https_ports('https://feed.example.test:8443'),
                         ([{'protocol': 'TCP', 'port': 443}, {'protocol': 'TCP', 'port': 8443}], 3))

    def test_failed_initial_osv_load_is_reported_not_awaited(self):
        # Failed beats Complete in the same snapshot.
        failed = {('job', 'osvdev-initial-load', OSV_CONDITIONS): 'True|True'}
        fake = FakeKubectl(TRIGGER_SECRETS, openshift_answers(failed))
        code, stdout, err = run(APPLY, fake)
        self.assertEqual(code, 1)
        self.assertIn('Job ortelius/osvdev-initial-load failed', err)
        self.assertIn('delete the Job and run apply again', err)
        self.assertNotIn('still running', stdout)
        self.assertNotIn('CronJob/osvdev-job', [d['kind'] + '/' + d['metadata']['name'] for d in applied(fake)])

    def run_osv_wait(self, failed, complete, minutes='60', succeeded=''):
        """apply with --osv-wait-minutes on a fake clock (each sleep advances it); returns the run, the
        number of condition reads and the documents applied."""
        now = [0.0]

        def sleep(seconds):
            now[0] += seconds
        fake = FakeKubectl(TRIGGER_SECRETS, openshift_answers({
            ('job', 'osvdev-initial-load', OSV_CONDITIONS): osv_snapshots(failed, complete),
            ('job', 'osvdev-initial-load', '{.status.succeeded}'): succeeded}))
        with mock.patch.object(inst.Installer, 'clock', staticmethod(lambda: now[0])), \
                mock.patch.object(inst.Installer, 'sleep', staticmethod(sleep)):
            code, stdout, err = run(APPLY + ['--osv-wait-minutes', minutes], fake)
        queries = sum(1 for args, _ in fake.calls if 'jsonpath=' + OSV_CONDITIONS in args)
        self.request_timeouts = request_timeouts(fake.calls)
        kinds = [d['kind'] + '/' + d['metadata']['name'] for d in applied(fake)]
        self.assertFalse([a for a, _ in fake.calls if 'wait' in a and 'job/osvdev-initial-load' in a],
                         'the initial load is polled for both terminal states, not awaited for Complete only')
        return code, stdout, err, queries, kinds, now[0]

    def test_osv_wait_reports_an_already_failed_load_at_once(self):
        code, stdout, err, queries, kinds, elapsed = self.run_osv_wait('True', '')
        self.assertEqual(code, 1)
        self.assertIn('Job ortelius/osvdev-initial-load failed', err)
        self.assertIn('delete the Job and run apply again', err)
        self.assertEqual(queries, 1)
        self.assertEqual(elapsed, 0, 'a failed Job is not awaited')
        self.assertNotIn('CronJob/osvdev-job', kinds)

    def test_osv_wait_reports_a_load_that_fails_during_the_wait(self):
        code, stdout, err, queries, kinds, elapsed = self.run_osv_wait(['', '', '', 'True'], '')
        self.assertEqual(code, 1)
        self.assertIn('Job ortelius/osvdev-initial-load failed', err)
        self.assertIn('delete the Job and run apply again', err)
        self.assertEqual(queries, 4)
        self.assertLess(elapsed, 3600, 'the failure ends the wait before the deadline')
        self.assertNotIn('still running', stdout)
        self.assertNotIn('CronJob/osvdev-job', kinds)

    def test_osv_wait_timeout_leaves_a_running_load_for_a_later_apply(self):
        code, stdout, err, queries, kinds, elapsed = self.run_osv_wait('', '')
        self.assertEqual(code, 0, err)
        self.assertIn('initial OSV load still running', stdout)
        self.assertIn('run apply again after it completes', stdout)
        self.assertGreater(queries, 1)
        self.assertEqual(elapsed, 3600)
        self.assertNotIn('CronJob/osvdev-job', kinds)

    def test_osv_wait_error_is_reported_and_adds_no_cronjob(self):
        error = Done('', 1, 'error: the server was unable to return a response %s' % MARKER)
        code, stdout, err, queries, kinds, _ = self.run_osv_wait(['', error], '')
        self.assertEqual(code, 1)
        self.assertIn('waiting for Job ortelius/osvdev-initial-load', err)
        self.assertIn(MARKER, err, 'the kubectl error stays visible')
        self.assertIn('run apply again once it completes', err)
        self.assertEqual(queries, 2)
        self.assertNotIn('CronJob/osvdev-job', kinds)

    def test_osv_wait_applies_the_cronjob_once_the_load_completes(self):
        code, stdout, err, queries, kinds, elapsed = self.run_osv_wait('', ['', '', 'True'])
        self.assertEqual(code, 0, err)
        # One read per poll, each bounded by the per-read cap.
        self.assertEqual(self.request_timeouts, [60, 60, 60])
        self.assertIn('incremental CronJob applied', stdout)
        self.assertEqual(queries, 3)
        self.assertLess(elapsed, 3600)
        self.assertIn('CronJob/osvdev-job', kinds)

    def test_osv_wait_needs_the_complete_condition_not_the_success_count(self):
        # Since Kubernetes 1.31 succeeded=1 can precede the Complete condition while pods still terminate.
        code, stdout, err, queries, kinds, elapsed = self.run_osv_wait('', '', minutes='1', succeeded='1')
        self.assertEqual(code, 0, err)
        self.assertIn('initial OSV load still running', stdout)
        self.assertEqual(elapsed, 60)
        # Each read is bounded by the time left; none starts at the deadline.
        self.assertEqual(self.request_timeouts, [60, 40, 20])
        self.assertNotIn('CronJob/osvdev-job', kinds)
        fake = FakeKubectl(TRIGGER_SECRETS, openshift_answers({('job', 'osvdev-initial-load', '{.status.succeeded}'): '1'}))
        code, stdout, err = run(APPLY, fake)
        self.assertEqual(code, 0, err)
        self.assertIn('initial OSV load still running', stdout)
        self.assertNotIn('CronJob/osvdev-job', [d['kind'] + '/' + d['metadata']['name'] for d in applied(fake)])

    def test_osv_wait_query_that_outlives_the_deadline_is_reported(self):
        now = [0.0]

        class Slow(FakeKubectl):
            def fake_run(self, argv, input=None, **kwargs):
                if 'osvdev-initial-load' in argv and any(a.startswith('--request-timeout=') for a in argv):
                    now[0] += kwargs['timeout']  # the API hangs until the request timeout
                    self.calls.append((tuple(argv[1:]), input))
                    return Done('', 1, 'error: context deadline exceeded %s' % MARKER)
                return super().fake_run(argv, input, **kwargs)
        fake = Slow(TRIGGER_SECRETS, openshift_answers())
        with mock.patch.object(inst.Installer, 'clock', staticmethod(lambda: now[0])), \
                mock.patch.object(inst.Installer, 'sleep', staticmethod(lambda _: None)):
            code, stdout, err = run(APPLY + ['--osv-wait-minutes', '1'], fake)
        self.assertEqual(code, 1)
        self.assertIn('the --osv-wait-minutes deadline passed', err)
        self.assertIn(MARKER, err)
        self.assertIn('run apply again once it completes', err)
        self.assertEqual(request_timeouts(fake.calls), [60])
        self.assertNotIn('CronJob/osvdev-job', [d['kind'] + '/' + d['metadata']['name'] for d in applied(fake)])

    def test_kubectl_process_timeout_is_an_install_error(self):
        def hang(argv, **kwargs):
            raise subprocess.TimeoutExpired(argv, kwargs['timeout'])
        k = inst.Kubectl('kubectl', run=hang)
        with self.assertRaisesRegex(inst.InstallError, 'did not return within 10s'):
            k.jsonpath('job', 'x', '{.status}', 'ns', timeout=10)

    def test_osv_wait_slow_reads_never_succeed_or_query_after_the_deadline(self):
        """A one-minute budget on a fake clock where each read takes `durations` seconds: no read starts at or
        after the deadline, each read's request and process timeouts fit in the time left, and a Complete
        observed after the deadline is a timeout that writes no CronJob."""
        def wait(durations, snapshots):
            now = [0.0]
            reads = []

            class Slow(FakeKubectl):
                def fake_run(self, argv, input=None, **kwargs):
                    if 'jsonpath=' + OSV_CONDITIONS in argv:
                        reads.append((now[0], kwargs['timeout']))
                        now[0] += durations.pop(0)
                    return super().fake_run(argv, input, **kwargs)

            def sleep(seconds):
                now[0] += seconds
            fake = Slow(TRIGGER_SECRETS,
                        openshift_answers({('job', 'osvdev-initial-load', OSV_CONDITIONS): snapshots}))
            with mock.patch.object(inst.Installer, 'clock', staticmethod(lambda: now[0])), \
                    mock.patch.object(inst.Installer, 'sleep', staticmethod(sleep)):
                code, stdout, err = run(APPLY + ['--osv-wait-minutes', '1'], fake)
            self.assertEqual(code, 0, err)
            for start, timeout in reads:
                self.assertLess(start, 60, 'no read starts at or after the deadline')
                self.assertLessEqual(start + timeout, 60, 'the process timeout fits in the time left')
            for (start, _), limit in zip(reads, request_timeouts(fake.calls)):
                self.assertLessEqual(start + limit, 60, 'the request timeout fits in the time left')
            kinds = [d['kind'] + '/' + d['metadata']['name'] for d in applied(fake)]
            return reads, stdout, kinds

        # The read takes 55 s and returns Complete at t=110 in the reported case; here, at t=65: still a timeout.
        reads, stdout, kinds = wait([30, 15], ['|', '|True'])
        self.assertEqual([r[0] for r in reads], [0, 50])
        self.assertEqual(reads[1][1], 10)
        self.assertIn('initial OSV load still running', stdout)
        self.assertNotIn('CronJob/osvdev-job', kinds)
        # A read that ends after 55 s leaves 5 s: the next sleep reaches the deadline and no read follows.
        reads, stdout, kinds = wait([55], ['|'])
        self.assertEqual(len(reads), 1)
        self.assertIn('initial OSV load still running', stdout)
        self.assertNotIn('CronJob/osvdev-job', kinds)
        # A Complete observed before the deadline is a success (Failed beating Complete: the test above).
        reads, stdout, kinds = wait([30], ['|True'])
        self.assertEqual(len(reads), 1)
        self.assertIn('incremental CronJob applied', stdout)
        self.assertIn('CronJob/osvdev-job', kinds)
        # Reads of 19.9995 s and 0 s with two 20 s sleeps leave 0.0005 s: less than the smallest request timeout
        # (1 ms), so no third read starts (audit round 8).
        reads, stdout, kinds = wait([19.9995, 0], ['|', '|'])
        self.assertEqual([r[0] for r in reads], [0, 39.9995])
        self.assertIn('initial OSV load still running', stdout)
        self.assertNotIn('CronJob/osvdev-job', kinds)

    def test_every_in_cluster_ortelius_host_form_is_guarded(self):
        objects = {('secret', 'elsewhere', 'ai-sdlc-github-client'): {}}
        argv = ['plan', '--platform', 'openshift', '--components', 'lightwell-sim,trigger',
                '--intake-login', 'intake-bot', '--trigger-namespace', 'elsewhere', '--ortelius-url']
        for host in ('ortelius.ortelius', 'ortelius.ortelius.svc', 'ortelius.ortelius.svc.cluster.local',
                     'ortelius.ortelius.', 'ortelius.ortelius.svc.', 'ortelius.ortelius.svc.cluster.local.',
                     'Ortelius.ORTELIUS', 'ORTELIUS.ortelius.SVC.Cluster.Local'):
            for url in ('http://%s:8080' % host, 'http://%s' % host, 'https://user@%s:8443/api' % host):
                with self.subTest(url=url):
                    fake = FakeKubectl(objects, openshift_answers())
                    code, _, err = run(argv + [url], fake)
                    self.assertEqual(code, 1, err)
                    self.assertIn('--trigger-namespace elsewhere cannot reach the in-cluster Ortelius API', err)
                    self.assertEqual(fake.mutations(), [])
        # Another cluster domain: its full name is guarded once given, and cluster.local is then not assumed.
        fake = FakeKubectl(objects, openshift_answers())
        code, _, err = run(argv + ['http://ortelius.ortelius.svc.corp.internal.:8080', '--cluster-domain',
                                   'Corp.Internal'], fake)
        self.assertEqual(code, 1, err)
        self.assertIn('cannot reach the in-cluster Ortelius API', err)
        self.assertEqual(fake.mutations(), [])
        self.assertFalse(inst.in_cluster_ortelius('http://ortelius.ortelius.svc.cluster.local', 'corp.internal'))
        # External names, including ones under the in-cluster prefix, are not the guarded Service.
        for url in ('http://ortelius.example.test:8080', 'http://ortelius.other:8080', 'http://ortelius:8080',
                    'http://ortelius.ortelius.example.test', 'https://ortelius.ortelius.svc.example.com',
                    'https://ortelius.ortelius.svc.corp.internal'):
            with self.subTest(url=url):
                self.assertFalse(inst.in_cluster_ortelius(url))
        fake = FakeKubectl(objects, openshift_answers())
        code, _, err = run(argv + ['https://ortelius.ortelius.svc.example.com'], fake)
        self.assertNotIn('cannot reach the in-cluster Ortelius API', err)
        code, _, err = run(argv + ['http://ortelius.ortelius', '--cluster-domain', 'not a domain'], fake)
        self.assertEqual(code, 2)
        self.assertIn('invalid --cluster-domain', err)

    def test_a_job_left_by_an_earlier_revision_gets_recovery_steps(self):
        def rejecting(kind, name, stderr):
            """A fake whose apply of a manifest holding `kind` `name` fails with `stderr`."""
            class Rejecting(FakeKubectl):
                def fake_run(self, argv, input=None, **kwargs):
                    if 'apply' in argv and input and any(inst.identity(d)[0::2] == (kind, name)
                                                         for d in inst.split_documents(input)):
                        self.calls.append((tuple(argv[1:]), input))
                        return Done('', 1, stderr)
                    return super().fake_run(argv, input, **kwargs)
            objects = dict(TRIGGER_SECRETS)
            for job in ('ortelius-db-init', 'ortelius-admin-rotate'):
                objects[('job', 'ortelius', job)] = owned('ortelius')
            for ref in inst.ORTELIUS_SECRETS:  # the credentials of the initialized stack those Jobs imply
                objects[('secret', 'ortelius', ref.name)] = dict(owned('ortelius', **{inst.RETAIN_LABEL: 'true'}),
                                                               keys={'arangosh.conf'})
            return Rejecting(objects, openshift_answers())

        # Both Jobs exist and one conflicts: the hint names exactly that one.
        padding = 'x' * 3000  # kubectl prints the whole pod template; the excerpt keeps the name and the cause
        fake = rejecting('Job', 'ortelius-db-init', 'The Job "ortelius-db-init" is invalid: spec.template: '
                         'Invalid value: core.PodTemplateSpec{%s}: field is immutable' % padding)
        code, _, err = run(APPLY, fake)
        self.assertEqual(code, 1)
        self.assertIn('The Job "ortelius-db-init" is invalid', err, 'the resource identity stays visible')
        self.assertIn('field is immutable', err, 'the kubectl error stays visible')
        self.assertIn('Job ortelius/ortelius-db-init from an earlier revision', err)
        self.assertIn('kubectl -n ortelius delete job ortelius-db-init ', err)
        self.assertIn('Secrets and the ArangoDB claim are kept', err)
        self.assertNotIn('ortelius-admin-rotate', err)
        # Each Job is applied on its own, after the rest of the base.
        applies = [inst.split_documents(stdin) for args, stdin in fake.calls if 'apply' in args and stdin
                   and any(inst.identity(d)[1] == 'ortelius' for d in inst.split_documents(stdin))]
        self.assertGreater(len(applies[0]), 1)
        self.assertNotIn('Job', [inst.identity(d)[0] for d in applies[0]])
        self.assertEqual([[inst.identity(d)[0::2] for d in docs] for docs in applies[1:]],
                         [[('Job', 'ortelius-admin-rotate')], [('Job', 'ortelius-db-init')]])
        # An immutable field of another resource, while both Jobs exist, gets no Job deletion hint.
        fake = rejecting('Deployment', 'ortelius', 'The Deployment "ortelius" is invalid: spec.selector: Invalid '
                         'value: v1.LabelSelector{...}: field is immutable')
        code, _, err = run(APPLY, fake)
        self.assertEqual(code, 1)
        self.assertIn('The Deployment "ortelius" is invalid', err)
        self.assertNotIn('earlier revision', err)
        self.assertNotIn('delete job', err)
        # Any other error of a Job apply is reported as it is.
        code, _, err = run(APPLY, rejecting('Job', 'ortelius-db-init', 'admission webhook denied the request %s'
                                            % MARKER))
        self.assertEqual(code, 1)
        self.assertIn(MARKER, err)
        self.assertNotIn('earlier revision', err)

    def test_loader_exceptions_need_known_cluster_networks(self):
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
        # A forbidden or incomplete discovery stops the run before any write, unless the operator gives the networks.
        for broken in (None, {'status': {'serviceNetwork': ['172.30.0.0/16']}},
                       {'status': {'clusterNetwork': [{'cidr': '10.128.0.0/14'}]}},
                       {'status': {'serviceNetwork': ['172.30.0.0/16'], 'clusterNetwork': [{}]}}):
            with self.subTest(network=broken):
                fake = FakeKubectl(TRIGGER_SECRETS, openshift_answers(), network=broken)
                code, _, err = run(['apply', '--platform', 'openshift', '--components', 'ortelius'], fake)
                self.assertEqual(code, 1)
                self.assertIn('cannot read the cluster service and pod networks', err)
                self.assertEqual(fake.mutations(), [])
        fake = FakeKubectl(TRIGGER_SECRETS, openshift_answers(), network=None)
        with tempfile.TemporaryDirectory() as out:
            code, _, err = run(['plan', '--platform', 'openshift', '--components', 'ortelius', '--output', out,
                                '--cluster-network', '198.18.0.0/15'], fake)
            self.assertEqual(code, 0, err)
            docs = documents((Path(out) / 'ortelius.yaml').read_text())
        [policy] = [d for d in docs if d['metadata']['name'] == 'osv-loader-egress-https']
        self.assertEqual(policy['spec']['egress'][0]['to'][0]['ipBlock']['except'][-1], '198.18.0.0/15')

    def test_trigger_modes_and_schedule(self):
        objects = with_tokens({**TRIGGER_SECRETS, ('secret', 'ai-sdlc-runtime', 'remediation-trigger-ortelius'): {}})
        fake = FakeKubectl(objects, openshift_answers())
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
        # create, then back to plan: the owned mode marker of the earlier install is removed.
        fake = FakeKubectl(with_tokens(TRIGGER_SECRETS), openshift_answers())
        self.assertEqual(run(['apply', '--platform', 'openshift', '--components', 'trigger', '--intake-login',
                              'intake-bot', '--trigger-mode', 'create'], fake)[0], 0)
        self.assertIn(('configmap', 'ai-sdlc-runtime', inst.MODE_MARKER), fake.objects)
        self.assertEqual(run(['apply', '--platform', 'openshift', '--components', 'trigger', '--intake-login',
                              'intake-bot'], fake)[0], 0)
        self.assertNotIn(('configmap', 'ai-sdlc-runtime', inst.MODE_MARKER), fake.objects)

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
            mapping['policy'] = 'mapping.json'
            path.write_text(json.dumps(mapping))
            with self.assertRaisesRegex(inst.InstallError, 'reserved for the mapping'):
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


class AdminRotateTests(unittest.TestCase):
    """deploy/inventory-remediation/ortelius/base/admin_rotate.py against a fake Ortelius login API."""

    def load(self, passwords, accepted, change_status=200, rejected_status=401):
        spec = importlib.util.spec_from_file_location(
            'admin_rotate', ROOT / 'deploy/inventory-remediation/ortelius/base/admin_rotate.py')
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        state = {'accepted': set(accepted), 'changes': 0}
        module.read = lambda path: passwords[path]

        def login(password):
            return None, 200 if password in state['accepted'] else rejected_status

        def post(opener, path, body):
            self.assertEqual(path, '/auth/change-password')
            state['changes'] += 1
            if change_status == 200:
                state['accepted'] = {body['new_password']}
            return change_status
        module.login, module.post = login, post
        return module, state

    def run_main(self, module):
        with contextlib.redirect_stdout(io.StringIO()) as out, contextlib.redirect_stderr(io.StringIO()) as err:
            code = module.main()
        return code, out.getvalue() + err.getvalue()

    def test_rotation_succeeds_only_when_the_bootstrap_password_is_rejected(self):
        final, bootstrap = 'final-value', 'bootstrap-value'
        paths = {'/var/run/ortelius-admin/password': final, '/var/run/ortelius-bootstrap/password': bootstrap}
        module, state = self.load(paths, {bootstrap})
        code, output = self.run_main(module)
        self.assertEqual((code, state['changes']), (0, 1), output)
        module, state = self.load(paths, {final})
        self.assertEqual(self.run_main(module)[0], 0)
        self.assertEqual(state['changes'], 0)
        # Both accepted (for example a backend that ignored the change): not reported as revoked.
        module, state = self.load(paths, {final, bootstrap})
        code, output = self.run_main(module)
        self.assertEqual(code, 1)
        self.assertIn('still accepted', output)
        module, state = self.load(paths, {bootstrap}, change_status=500)
        self.assertEqual(self.run_main(module)[0], 1)
        # Only the explicit invalid-login response proves revocation, in both paths.
        for ambiguous in (429, 500, 503):
            for already_rotated in (True, False):
                with self.subTest(status=ambiguous, already_rotated=already_rotated):
                    module, state = self.load(paths, {final} if already_rotated else {bootstrap},
                                              rejected_status=ambiguous)
                    code, output = self.run_main(module)
                    self.assertEqual(code, 1)
                    self.assertIn('HTTP %d' % ambiguous, output)
                    if not already_rotated:
                        # An ambiguous answer to the final password is no reason to change anything.
                        self.assertEqual(state['changes'], 0)
        for value in (final, bootstrap):
            self.assertNotIn(value, output)

    def test_equal_or_empty_passwords_are_refused(self):
        for final, bootstrap in (('same', 'same'), ('', 'x'), ('x', '')):
            with self.subTest(final=final, bootstrap=bootstrap):
                module, state = self.load({'/var/run/ortelius-admin/password': final,
                                           '/var/run/ortelius-bootstrap/password': bootstrap}, {bootstrap})
                code, output = self.run_main(module)
                self.assertEqual(code, 1)
                self.assertIn('must be set and different', output)
                self.assertEqual(state['changes'], 0)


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
