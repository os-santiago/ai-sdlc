"""Remediation trigger overlays and components (#1573).

Renders deploy/inventory-remediation/trigger/{kubernetes,openshift} and its
components with the pinned kubectl (AI_SDLC_TEST_KUBECTL, from
`./install.sh tools`), then checks:

- the arguments, after Kubernetes' $(VAR) expansion from the params
  ConfigMap, parse with the trigger's own parser into the expected values;
- OpenShift: no fixed identity, restricted-v2 and the DNS rule
  (tools/openshift_admission.py);
- plan and dry-run never mount the issues credential; create mounts only the
  installer-managed publication Secret, by reference;
- the guarded patches fail the build when the example's arguments change.

Without kubectl the tests skip, unless INVENTORY_REMEDIATION_REQUIRE_KUBECTL=1
(set in CI) turns the skip into a failure.
"""
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import unittest

import openshift_admission as admission
import remediation_trigger as trigger

try:
    import yaml
except ImportError:  # pragma: no cover - CI installs PyYAML
    yaml = None

ROOT = Path(__file__).resolve().parents[1]
TRIGGER = ROOT / 'deploy' / 'inventory-remediation' / 'trigger'
EXAMPLE = ROOT / 'examples' / 'integrations' / 'remediation-trigger'
KUBECTL = os.environ.get('AI_SDLC_TEST_KUBECTL') or shutil.which('kubectl')
VAR = re.compile(r'\$\(([A-Za-z_][A-Za-z0-9_]*)\)')


def require_tools(case):
    missing = [name for name, ok in (('kubectl', KUBECTL), ('PyYAML', yaml)) if not ok]
    if missing:
        if os.environ.get('INVENTORY_REMEDIATION_REQUIRE_KUBECTL') == '1':
            case.fail('required for the render tests: ' + ', '.join(missing))
        case.skipTest('not installed: ' + ', '.join(missing))


def kustomize(directory):
    done = subprocess.run([KUBECTL, 'kustomize', str(directory)], capture_output=True, text=True, check=False)
    return done


def render(platform, components=(), literals=None, namespace='ai-sdlc-runtime'):
    """Render the platform overlay through a generated overlay, as the installer does."""
    with tempfile.TemporaryDirectory() as tmp:
        rel = os.path.relpath(TRIGGER, tmp)
        lines = ['apiVersion: kustomize.config.k8s.io/v1beta1', 'kind: Kustomization',
                 'namespace: ' + namespace, 'resources:', '  - %s/%s' % (rel, platform)]
        if components:
            lines.append('components:')
            lines += ['  - %s/components/%s' % (rel, c) for c in components]
        if literals:
            lines += ['configMapGenerator:', '  - name: remediation-trigger-params', '    behavior: merge',
                      '    literals:']
            lines += ['      - %s=%s' % item for item in sorted(literals.items())]
        Path(tmp, 'kustomization.yaml').write_text('\n'.join(lines) + '\n')
        done = kustomize(tmp)
    if done.returncode != 0:
        raise AssertionError(done.stderr)
    return [d for d in yaml.safe_load_all(done.stdout) if d]


def one(documents, kind, name=None):
    found = [d for d in documents if d['kind'] == kind and (name is None or d['metadata']['name'] == name)]
    assert len(found) == 1, (kind, name, len(found))
    return found[0]


def pod_of(documents):
    return one(documents, 'CronJob')['spec']['jobTemplate']['spec']['template']['spec']


def expanded_argv(documents):
    """command[5:] + args with $(VAR) expanded from env values and the params ConfigMap, as the kubelet does."""
    params = one(documents, 'ConfigMap', 'remediation-trigger-params')['data']
    [container] = pod_of(documents)['containers']
    env = {}
    for item in container.get('env') or []:
        if 'value' in item:
            env[item['name']] = item['value']
        else:
            ref = item['valueFrom']['configMapKeyRef']
            assert ref['name'] == 'remediation-trigger-params', ref
            env[item['name']] = params[ref['key']]
    args = []
    for arg in container['args']:
        names = VAR.findall(arg)
        for name in names:
            assert name in env, 'unexpanded variable ' + name
        args.append(VAR.sub(lambda m: env[m.group(1)], arg))
    return container['command'][5:] + args


class TriggerOverlayTests(unittest.TestCase):
    def setUp(self):
        require_tools(self)

    def test_kubernetes_keeps_the_example_identity_and_expands_parameters(self):
        docs = render('kubernetes', literals={'feed-url': 'https://feed.example.test/csaf/v2/vex/feed.json',
                                              'intake-login': 'intake-bot'})
        pod = pod_of(docs)
        self.assertEqual({k: pod['securityContext'].get(k) for k in ('runAsUser', 'runAsGroup', 'fsGroup')},
                         {'runAsUser': 65532, 'runAsGroup': 65532, 'fsGroup': 65532})
        parsed = trigger.parser().parse_args(expanded_argv(docs))
        self.assertEqual(parsed.feed_url, 'https://feed.example.test/csaf/v2/vex/feed.json')
        self.assertEqual(parsed.intake_login, 'intake-bot')
        self.assertEqual(parsed.ortelius_url, 'http://ortelius.ortelius.svc:8080')
        self.assertEqual(parsed.mode, 'plan')
        self.assertIsNone(parsed.ortelius_user)
        self.assertIsNone(parsed.issues_token_file)
        self.assertEqual(one(docs, 'CronJob')['spec']['suspend'], True)
        self.assertEqual({d['metadata'].get('namespace') for d in docs}, {'ai-sdlc-runtime'})

    def test_openshift_passes_restricted_v2_without_a_fixed_identity(self):
        for components in ((), ('ortelius-login',), ('create-mode',), ('dry-run-mode', 'ortelius-login')):
            with self.subTest(components=components):
                docs = render('openshift', components)
                pod = pod_of(docs)
                for field in admission.FIXED_IDENTITY:
                    self.assertNotIn(field, pod['securityContext'])
                self.assertEqual(admission.violations(docs, allowlist={}), [])
                policy = one(docs, 'NetworkPolicy')
                dns = policy['spec']['egress'][0]
                self.assertEqual({p['port'] for p in dns['ports']}, {5353})
                self.assertEqual(dns['to'][0]['namespaceSelector']['matchLabels'],
                                 {'kubernetes.io/metadata.name': 'openshift-dns'})

    def test_every_image_is_pinned_by_digest(self):
        for platform in ('kubernetes', 'openshift'):
            for container in pod_of(render(platform))['containers']:
                self.assertRegex(container['image'], r'@sha256:[0-9a-f]{64}$')

    def test_modes_mount_the_issues_credential_only_for_create(self):
        for components, mode in (((), 'plan'), (('dry-run-mode',), 'dry-run'), (('create-mode',), 'create')):
            with self.subTest(mode=mode):
                docs = render('openshift', components, literals={'intake-login': 'intake-bot'})
                parsed = trigger.parser().parse_args(expanded_argv(docs))
                self.assertEqual(parsed.mode, mode)
                pod = pod_of(docs)
                volumes = {v['name']: v for v in pod['volumes']}
                secrets = {v['secret']['secretName'] for v in pod['volumes'] if 'secret' in v}
                if mode == 'create':
                    self.assertEqual(parsed.issues_token_file,
                                     '/var/run/remediation-trigger/github-issues/credential.json')
                    self.assertEqual(volumes['github-issues']['secret'],
                                     {'secretName': 'ai-sdlc-publication-client', 'defaultMode': 0o440,
                                      'items': [{'key': 'credential.json', 'path': 'credential.json'}]})
                    self.assertEqual(secrets, {'remediation-trigger-lightwell', 'ai-sdlc-github-client',
                                               'ai-sdlc-publication-client'})
                else:
                    self.assertIsNone(parsed.issues_token_file)
                    self.assertNotIn('github-issues', volumes)
                    self.assertEqual(secrets, {'remediation-trigger-lightwell', 'ai-sdlc-github-client'})
                    [container] = pod['containers']
                    self.assertNotIn('--issues-token-file', container['args'])
                    self.assertNotIn('github-issues', {m['name'] for m in container['volumeMounts']})
                    self.assertNotIn('ai-sdlc-publication-client', json.dumps(docs))
                markers = [d for d in docs if d['kind'] == 'ConfigMap' and d['metadata']['name'] == 'remediation-trigger-mode']
                self.assertEqual([m['data']['mode'] for m in markers], [] if mode == 'plan' else [mode])

    def test_conflicting_modes_fail_the_build_in_either_order(self):
        for components in (('create-mode', 'dry-run-mode'), ('dry-run-mode', 'create-mode')):
            for platform in ('kubernetes', 'openshift'):
                with self.subTest(components=components, platform=platform):
                    with self.assertRaises(AssertionError) as raised:
                        render(platform, components)
                    self.assertIn('remediation-trigger-mode', str(raised.exception))

    def test_ortelius_login_is_opt_in(self):
        anonymous = render('openshift')
        self.assertNotIn('ortelius', {v['name'] for v in pod_of(anonymous)['volumes']})
        docs = render('openshift', ('ortelius-login',), literals={'ortelius-user': 'publisher'})
        parsed = trigger.parser().parse_args(expanded_argv(docs))
        self.assertEqual(parsed.ortelius_user, 'publisher')
        self.assertEqual(parsed.ortelius_password_file, '/var/run/remediation-trigger/ortelius/password')
        volumes = {v['name']: v for v in pod_of(docs)['volumes']}
        self.assertEqual(volumes['ortelius']['secret'],
                         {'secretName': 'remediation-trigger-ortelius', 'defaultMode': 0o440})
        [container] = pod_of(docs)['containers']
        self.assertIn({'name': 'ortelius', 'mountPath': '/var/run/remediation-trigger/ortelius', 'readOnly': True},
                      container['volumeMounts'])

    def test_guarded_patches_refuse_a_changed_example(self):
        """A change of the example's argument list or volume order breaks the build, not the trigger."""
        original = (EXAMPLE / 'cronjob.yaml').read_text()
        mutations = {
            'argument order': original.replace('                - --mapping\n                - /etc/remediation-trigger'
                                               '/mapping.json\n', '', 1).replace(
                '                - --mode\n', '                - --mapping\n                - '
                '/etc/remediation-trigger/mapping.json\n                - --mode\n', 1),
            'fixed identity': original.replace('runAsUser: 65532', 'runAsUser: 1000', 1),
            'volume order': original.replace('            - name: ortelius\n              secret:\n',
                                             '            - name: inventory\n              secret:\n', 1),
            'dns rule': original.replace('          port: 53\n', '          port: 1053\n', 1),
            # A narrower rule in front of the broad one: the overlay must not replace it and keep the broad rule.
            'dns rule prepended': original.replace('  egress:\n    - ports:\n', '  egress:\n    - ports:\n        '
                                                   '- protocol: TCP\n          port: 53\n    - ports:\n', 1),
        }
        for what, text in mutations.items():
            with self.subTest(what=what):
                self.assertNotEqual(text, original, what)
                with tempfile.TemporaryDirectory() as tmp:
                    root = Path(tmp)
                    shutil.copytree(TRIGGER, root / 'deploy' / 'inventory-remediation' / 'trigger')
                    shutil.copytree(EXAMPLE, root / 'examples' / 'integrations' / 'remediation-trigger')
                    (root / 'examples' / 'integrations' / 'remediation-trigger' / 'cronjob.yaml').write_text(text)
                    platform = 'openshift' if what in ('fixed identity', 'dns rule', 'dns rule prepended') else 'kubernetes'
                    done = kustomize(root / 'deploy' / 'inventory-remediation' / 'trigger' / platform)
                    self.assertNotEqual(done.returncode, 0, what)
                    self.assertIn('test', done.stderr.lower())
        # The unchanged copy still builds, so the failures above come from the mutation.
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            shutil.copytree(TRIGGER, root / 'deploy' / 'inventory-remediation' / 'trigger')
            shutil.copytree(EXAMPLE, root / 'examples' / 'integrations' / 'remediation-trigger')
            for platform in ('kubernetes', 'openshift'):
                done = kustomize(root / 'deploy' / 'inventory-remediation' / 'trigger' / platform)
                self.assertEqual(done.returncode, 0, done.stderr)


if __name__ == '__main__':
    unittest.main()
