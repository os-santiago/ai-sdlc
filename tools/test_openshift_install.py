import json
import subprocess
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace

import openshift_install


def args(**overrides):
    values = dict(platform='openshift', kubeconfig=None, context='admin', command='local', cluster='crc')
    values.update(overrides)
    return SimpleNamespace(**values)


class FakeRun:
    def __init__(self, outputs):
        self.outputs, self.calls = outputs, []

    def __call__(self, command, **kwargs):
        command = [str(c) for c in command]
        self.calls.append(command)
        for needle, (code, out) in self.outputs.items():
            if needle in ' '.join(command):
                if code and kwargs.get('check', True):
                    raise subprocess.CalledProcessError(code, command)
                return SimpleNamespace(returncode=code, stdout=out)
        raise AssertionError('unexpected command ' + ' '.join(command))


class OptionTests(unittest.TestCase):
    def test_existing_cluster_flags_belong_to_openshift(self):
        with self.assertRaises(ValueError):
            openshift_install.validate_options(args(platform='kind', kubeconfig=Path('k')))
        openshift_install.validate_options(args(platform='kind', context=None))
        with self.assertRaises(ValueError):
            openshift_install.validate_options(args(kubeconfig=None))
        with self.assertRaises(ValueError):
            openshift_install.validate_options(args(kubeconfig=Path('k'), command='sandbox'))

    def test_context_name_is_one_the_evaluation_playbooks_can_bind(self):
        for name in ('admin', 'default/api-crc-testing:6443/kubeadmin', 'user@cluster', 'a' * 253):
            openshift_install.validate_options(args(kubeconfig=Path('k'), context=name))
        for name in ('equipo a', 'team+admin', '-admin', '', 'a' * 254, 'admin\n'):
            for command in ('local', 'plan'):
                with self.subTest(name=name, command=command), self.assertRaisesRegex(ValueError, 'rename-context'):
                    openshift_install.validate_options(args(kubeconfig=Path('k'), context=name, command=command))
        # An existing installation stays readable whatever its context is named.
        openshift_install.validate_options(args(kubeconfig=Path('k'), context='equipo a', command='status'))

    def test_runtime_class_selects_an_existing_openshift_class_only(self):
        openshift_install.validate_options(args(kubeconfig=Path('k'), runtime_class='kata'))
        # kind and Konflux install and use their own ai-sdlc-offline class.
        openshift_install.validate_options(args(platform='kind', context=None, runtime_class='ai-sdlc-offline'))
        with self.assertRaises(ValueError):
            openshift_install.validate_options(args(platform='kind', context=None, runtime_class='kata'))
        openshift_install.validate_options(args(kubeconfig=Path('k')))


class ConnectTests(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.root = Path(self.directory.name)
        self.state = self.root / 'state'
        self.state.mkdir()
        self.source = self.root / 'admin.kubeconfig'
        self.source.write_text('apiVersion: v1\n')

    def tearDown(self):
        self.directory.cleanup()

    def connect(self, uid='uid-1', apis='v1\nsecurity.openshift.io/v1\n', **overrides):
        run = FakeRun({'get namespace kube-system': (0, uid), 'api-versions': (0, apis)})
        return openshift_install.connect(run, {'kubectl': 'kubectl'}, self.state, args(kubeconfig=self.source, **overrides))

    def test_first_local_use_records_the_cluster_and_copies_a_private_kubeconfig(self):
        kubeconfig, kubectl, uid, created = self.connect()
        self.assertTrue(created)
        self.assertEqual(uid, 'uid-1')
        self.assertEqual(kubectl[-2:], ['--context', 'admin'])
        self.assertEqual(oct(kubeconfig.stat().st_mode & 0o777), '0o600')
        self.assertEqual(json.loads((self.state / openshift_install.MARKER).read_text())['clusterUID'], 'uid-1')
        self.assertFalse(self.connect()[3])

    def test_a_different_cluster_or_context_is_refused(self):
        self.connect()
        with self.assertRaises(ValueError):
            self.connect(uid='uid-2')
        with self.assertRaises(ValueError):
            self.connect(context='other')

    def test_a_cluster_that_is_not_openshift_is_never_recorded(self):
        with self.assertRaises(ValueError):
            self.connect(apis='v1\napps/v1\n')
        self.assertFalse((self.state / openshift_install.MARKER).exists())

    def test_kind_or_konflux_state_is_refused_before_any_copy(self):
        for name in openshift_install.OTHER_MARKERS:
            with self.subTest(marker=name):
                (self.state / name).write_text('{}')
                with self.assertRaises(ValueError):
                    self.connect()
                self.assertFalse((self.state / 'kubeconfig').exists())
                (self.state / name).unlink()

    def test_kind_paths_refuse_openshift_state(self):
        openshift_install.refuse_other_platform(self.state)
        self.connect()
        with self.assertRaises(ValueError):
            openshift_install.refuse_other_platform(self.state)

    def test_status_never_records_a_cluster(self):
        with self.assertRaises(ValueError):
            self.connect(command='status')
        self.assertFalse((self.state / openshift_install.MARKER).exists())


class PreflightTests(unittest.TestCase):
    storage = json.dumps({'items': [{'metadata': {'annotations': {'storageclass.kubernetes.io/is-default-class': 'true'}}}]})

    def test_requires_openshift_default_storage_and_sandbox_runtime(self):
        ok = {'api-versions': (0, 'v1\nsecurity.openshift.io/v1\n'), 'get storageclass': (0, self.storage),
              'get runtimeclass ai-sdlc-offline': (0, json.dumps({'handler': 'kata'}))}
        self.assertEqual(openshift_install.preflight(FakeRun(ok), ['kubectl'], sandbox=True), 'kata')
        for key, value in (('api-versions', (0, 'v1\n')), ('get storageclass', (0, '{"items": []}')),
                           ('get runtimeclass ai-sdlc-offline', (1, ''))):
            with self.subTest(missing=key), self.assertRaises(ValueError):
                openshift_install.preflight(FakeRun(dict(ok, **{key: value})), ['kubectl'], sandbox=True)

    def test_checks_the_selected_runtime_class(self):
        ok = {'api-versions': (0, 'v1\nsecurity.openshift.io/v1\n'), 'get storageclass': (0, self.storage),
              'get runtimeclass kata ': (0, json.dumps({'handler': 'kata'}))}
        run = FakeRun(ok)
        self.assertEqual(openshift_install.preflight(run, ['kubectl'], sandbox=True, runtime_class='kata'), 'kata')
        self.assertFalse([c for c in run.calls if 'ai-sdlc-offline' in c])
        with self.assertRaisesRegex(ValueError, 'RuntimeClass kata'):
            openshift_install.preflight(FakeRun(dict(ok, **{'get runtimeclass kata ': (1, '')})), ['kubectl'], sandbox=True, runtime_class='kata')

    def test_exec_protocol_reports_the_websocket_translation_gate(self):
        def gates(*entries):
            return FakeRun({'get featuregate cluster': (0, json.dumps({'status': {'featureGates': list(entries)}}))})
        gate = {'name': openshift_install.WEBSOCKET_EXEC_GATE}
        other = {'name': 'Other'}
        self.assertEqual(openshift_install.exec_protocol(gates({'version': '4.21.45', 'enabled': [other], 'disabled': [gate]}), ['kubectl'])['protocol'], 'spdy-fallback')
        self.assertEqual(openshift_install.exec_protocol(gates({'version': '4.22.0', 'enabled': [gate, other]}), ['kubectl'])['protocol'], 'websocket')
        self.assertEqual(openshift_install.exec_protocol(gates({'version': '4.22.0', 'enabled': [other]}), ['kubectl'])['protocol'], 'unknown')
        self.assertEqual(openshift_install.exec_protocol(gates(), ['kubectl'])['protocol'], 'unknown')
        for answer in ((1, ''), (0, 'not json'), (0, '[]'), (0, '"text"'), (0, 'null'), (0, '{"status": []}'),
                       (0, '{"status": {"featureGates": {}}}'), (0, '{"status": {"featureGates": ["x"]}}'),
                       (0, '{"status": {"featureGates": [{"enabled": "x", "disabled": [1]}]}}')):
            run = FakeRun({'get featuregate cluster': answer})
            self.assertEqual(openshift_install.exec_protocol(run, ['kubectl'])['protocol'], 'unknown')
            self.assertEqual(run.calls, [['kubectl', 'get', 'featuregate', 'cluster', '-o', 'json', '--request-timeout=15s']])

    def test_exec_protocol_read_is_bounded_and_a_timeout_is_unknown(self):
        seen = {}

        def stalled(command, **kwargs):
            seen.update(kwargs)
            raise subprocess.TimeoutExpired(command, kwargs.get('timeout'))
        self.assertEqual(openshift_install.exec_protocol(stalled, ['kubectl'])['protocol'], 'unknown')
        self.assertEqual(seen.get('timeout'), openshift_install.EXEC_PROTOCOL_COMMAND_TIMEOUT)

        def missing(command, **kwargs):
            raise FileNotFoundError(command[0])
        self.assertEqual(openshift_install.exec_protocol(missing, ['kubectl'])['protocol'], 'unknown')

    def test_pod_overhead_becomes_rounded_up_quota_headroom(self):
        def overhead(fixed):
            body = {'handler': 'kata'} if fixed is None else {'handler': 'kata', 'overhead': {'podFixed': fixed}}
            return openshift_install.pod_overhead(FakeRun({'get runtimeclass kata ': (0, json.dumps(body))}), ['kubectl'], 'kata')
        self.assertEqual(overhead(None), {})
        self.assertEqual(overhead({'cpu': '250m', 'memory': '350Mi'}), {'cpu': '250m', 'memory': '350Mi'})
        self.assertEqual(overhead({'cpu': '0.25', 'memory': '367001601'}), {'cpu': '250m', 'memory': '351Mi'})
        self.assertEqual(overhead({'memory': '1Gi'}), {'memory': '1024Mi'})
        for bad in ({'ephemeral-storage': '1Mi'}, {'cpu': '-1'}, {'memory': '1Ei'}, {'cpu': '2000'}):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                overhead(bad)

    def test_named_storage_classes_must_exist_and_replace_the_default(self):
        named = json.dumps({'items': [{'metadata': {'name': 'gp3-csi'}}, {'metadata': {'name': 'cephfs'}}]})
        base = {'api-versions': (0, 'security.openshift.io/v1')}
        run = lambda classes: FakeRun(dict(base, **{'get storageclass': (0, classes)}))
        with self.assertRaisesRegex(ValueError, 'default StorageClass'):
            openshift_install.preflight(run(named), ['kubectl'], sandbox=False)
        self.assertEqual(openshift_install.preflight(run(named), ['kubectl'], sandbox=False, storage_class='gp3-csi',
                                                     shared_storage_class='cephfs'), '')
        for kwargs in ({'storage_class': 'io2'}, {'storage_class': 'gp3-csi', 'shared_storage_class': 'efs'},
                       {'shared_storage_class': 'cephfs'}):
            with self.subTest(kwargs=kwargs), self.assertRaises(ValueError):
                openshift_install.preflight(run(named), ['kubectl'], sandbox=False, **kwargs)

    def test_no_sandbox_check_without_execution(self):
        run = FakeRun({'api-versions': (0, 'security.openshift.io/v1'), 'get storageclass': (0, self.storage)})
        self.assertEqual(openshift_install.preflight(run, ['kubectl'], sandbox=False), '')
        self.assertFalse([c for c in run.calls if 'runtimeclass' in c])


class VerifierMCSTests(unittest.TestCase):
    """The verifier namespace reads caches the CI namespace fills (#1141)."""

    @staticmethod
    def namespace(level=None):
        annotations = {'openshift.io/sa.scc.uid-range': '1000840000/10000'}
        if level is not None:
            annotations[openshift_install.MCS_ANNOTATION] = level
        return (0, json.dumps({'metadata': {'annotations': annotations}}))

    def align(self, ci, verifiers, **kwargs):
        run = FakeRun({'get namespace ai-sdlc-ci ': ci, 'get namespace ai-sdlc-verifiers ': verifiers,
                       'patch namespace ai-sdlc-verifiers': (0, '')})
        sleeps = []
        return openshift_install.align_verifier_mcs(run, ['kubectl'], sleep=sleeps.append, **kwargs), run, sleeps

    def test_gives_the_verifier_namespace_the_ci_level_with_a_tested_patch(self):
        report, run, _ = self.align(self.namespace('s0:c29,c14'), self.namespace('s0:c30,c0'))
        self.assertEqual(report, {'changed': True, 'level': 's0:c29,c14', 'previous': 's0:c30,c0'})
        patches = [c for c in run.calls if 'patch' in c]
        self.assertEqual(len(patches), 1)
        self.assertEqual(patches[0][:6], ['kubectl', 'patch', 'namespace', 'ai-sdlc-verifiers', '--type', 'json'])
        path = '/metadata/annotations/openshift.io~1sa.scc.mcs'
        self.assertEqual(json.loads(patches[0][7]), [{'op': 'test', 'path': path, 'value': 's0:c30,c0'},
                                                     {'op': 'replace', 'path': path, 'value': 's0:c29,c14'}])
        # Only the two namespaces are read, and only the verifier one changes.
        self.assertFalse([c for c in run.calls if 'patch' in c and 'ai-sdlc-ci' in c])

    def test_a_matching_level_is_left_alone_in_either_category_order(self):
        for verifiers in ('s0:c29,c14', 's0:c14,c29'):
            report, run, _ = self.align(self.namespace('s0:c29,c14'), self.namespace(verifiers))
            self.assertEqual(report, {'changed': False, 'level': verifiers})
            self.assertFalse([c for c in run.calls if 'patch' in c])

    def test_without_either_namespace_nothing_changes(self):
        report, run, _ = self.align((0, ''), self.namespace('s0:c30,c0'))
        self.assertEqual(report, {'changed': False, 'reason': 'namespace-absent', 'namespace': 'ai-sdlc-ci'})
        report, run, _ = self.align(self.namespace('s0:c29,c14'), (0, ''))
        self.assertEqual(report['namespace'], 'ai-sdlc-verifiers')
        self.assertFalse([c for c in run.calls if 'patch' in c])

    def test_waits_for_the_allocator_then_uses_its_level(self):
        answers = iter([self.namespace(), self.namespace('s0:c30,c0')])
        fixed = FakeRun({'get namespace ai-sdlc-ci ': self.namespace('s0:c29,c14'), 'patch namespace ai-sdlc-verifiers': (0, '')})

        def run(command, **kwargs):
            if command[1:4] == ['get', 'namespace', 'ai-sdlc-verifiers']:
                return SimpleNamespace(returncode=0, stdout=next(answers)[1])
            return fixed(command, **kwargs)
        sleeps = []
        report = openshift_install.align_verifier_mcs(run, ['kubectl'], sleep=sleeps.append)
        self.assertEqual(report, {'changed': True, 'level': 's0:c29,c14', 'previous': 's0:c30,c0'})
        self.assertEqual(sleeps, [openshift_install.MCS_WAIT_SECONDS])

    def test_refuses_an_unannotated_or_malformed_level(self):
        with self.assertRaisesRegex(ValueError, 'security allocator'):
            self.align(self.namespace('s0:c29,c14'), self.namespace(), attempts=3)
        for bad in ('s0', 's0:c1', 's0:c1,c1', 's0-s0:c0.c1023', 's0:c1,c2,c3', 'SystemLow'):
            with self.subTest(level=bad), self.assertRaisesRegex(ValueError, 'unsupported'):
                self.align(self.namespace(bad), self.namespace('s0:c30,c0'))


if __name__ == '__main__':
    unittest.main()
