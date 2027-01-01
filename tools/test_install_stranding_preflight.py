"""The upgrade preflight's stranding inspection (issue #1674)."""
import json
import os
import re
import shutil
import subprocess
import unittest
from pathlib import Path
from types import SimpleNamespace

import install_stranding_preflight as sp

KUBECTL = ['kubectl', '--kubeconfig', 'k', '--context', 'c']


def report(pulls=(), superseding=(), **changes):
    value = {'version': sp.VERSION, 'candidates': len(pulls), 'candidatePullRequests': list(pulls),
             'superseding': len(superseding), 'supersedingPullRequests': list(superseding)}
    value.update(changes)
    return json.dumps(value)


def pod(name, annotated=True, phase='Running', ready='True', deleting=False):
    meta = {'name': name, 'annotations': {sp.MARKER: 'v1'} if annotated else {}}
    if deleting:
        meta['deletionTimestamp'] = '2026-12-22T00:00:00Z'
    return {'metadata': meta, 'status': {'phase': phase, 'conditions': [{'type': 'Ready', 'status': ready}]}}


class Runner:
    def __init__(self, pods, answer=None, error=None):
        self.pods, self.answer, self.error, self.calls = pods, answer, error, []

    def __call__(self, command, **options):
        self.calls.append((command, options))
        verb = command[len(KUBECTL)]
        if verb == 'get':
            return SimpleNamespace(returncode=0, stdout=json.dumps({'items': self.pods}), stderr='')
        assert verb == 'exec'
        if self.error:
            raise self.error
        return self.answer


class ParseTests(unittest.TestCase):
    def test_a_valid_report(self):
        self.assertEqual(sp.parse(report([7, 9], [18])), {'candidates': [7, 9], 'superseding': [18]})
        self.assertEqual(sp.parse(report()), {'candidates': [], 'superseding': []})

    def test_every_malformed_report_is_refused(self):
        for name, text in (
                ('not json', 'nope'),
                ('not an object', '[]'),
                ('another version', report(version='ai-sdlc.stranding-candidates/v2')),
                ('an extra field', json.dumps(dict(json.loads(report()), issues=[1]))),
                ('a missing field', json.dumps({k: v for k, v in json.loads(report()).items() if k != 'superseding'})),
                ('a wrong count', report([7], candidates=2)),
                ('a duplicate', report([7, 7])),
                ('both lists', report([7], [7])),
                ('not a number', report(['7'])),
                ('a boolean', report([True])),
                ('zero', report([0])),
                ('too large', report([2147483648])),
                ('too many', report(list(range(1, sp.MAX_PULL_REQUESTS + 2)))),
                ('oversized', ' ' * (sp.MAX_OUTPUT + 1) + report())):
            with self.subTest(name), self.assertRaises(sp.Unavailable):
                sp.parse(text)


class InspectTests(unittest.TestCase):
    def test_executes_only_a_ready_annotated_pod(self):
        runner = Runner([pod('old', annotated=False), pod('gone', deleting=True), pod('starting', ready='False'),
                         pod('rm-b'), pod('rm-a')],
                        SimpleNamespace(returncode=0, stdout=report([7]), stderr=''))
        self.assertEqual(sp.inspect(runner, KUBECTL, 'ai-sdlc-runtime', 'owner/repo'),
                         {'candidates': [7], 'superseding': []})
        command, options = runner.calls[-1]
        self.assertEqual(command, KUBECTL + ['exec', '-n', 'ai-sdlc-runtime', 'pod/rm-a', '-c', 'release-manager', '--',
                                             '/component', 'inspect-stranding-candidates', 'owner/repo'])
        self.assertEqual(options['timeout'], sp.EXEC_TIMEOUT)
        self.assertIn('-l', runner.calls[0][0])

    def test_an_unannotated_or_unready_release_manager_is_never_executed(self):
        for pods, reason in (([pod('old', annotated=False)], 'predates'), ([pod('x', ready='False')], 'no release'),
                             ([pod('x', phase='Pending')], 'no release'), ([], 'no release')):
            runner = Runner(pods)
            with self.subTest(reason), self.assertRaisesRegex(sp.Unavailable, reason):
                sp.inspect(runner, KUBECTL, 'ai-sdlc-runtime', 'owner/repo')
            self.assertEqual(len(runner.calls), 1)

    def test_a_failed_exec_never_returns_its_output(self):
        for answer, error, reason in (
                (SimpleNamespace(returncode=1, stdout='', stderr='postgres://u:secret-sentinel@h/d'), None, 'exit 1'),
                (None, subprocess.TimeoutExpired(['kubectl'], 45, stderr='secret-sentinel'), 'TimeoutExpired'),
                (None, FileNotFoundError('secret-sentinel'), 'FileNotFoundError')):
            with self.subTest(reason), self.assertRaises(sp.Unavailable) as refused:
                sp.inspect(Runner([pod('rm')], answer, error), KUBECTL, 'ai-sdlc-runtime', 'owner/repo')
            self.assertIn(reason, str(refused.exception))
            self.assertNotIn('secret-sentinel', str(refused.exception))

    def test_an_invalid_repository_reads_nothing(self):
        runner = Runner([pod('rm')])
        for repository in ('owner', 'owner/repo/x', '-n/x', 'owner/repo --x', None):
            with self.subTest(repository), self.assertRaises(sp.Unavailable):
                sp.inspect(runner, KUBECTL, 'ai-sdlc-runtime', repository)
        self.assertEqual(runner.calls, [])


class ClassifyTests(unittest.TestCase):
    def test_splits_by_the_release_manager_answer(self):
        pulls = [{'pullRequest': n, 'issue': n - 1} for n in (7, 18, 98)]
        self.assertEqual(sp.classify(pulls, {'candidates': [7, 40], 'superseding': [18]}),
                         {'candidates': [pulls[0]], 'superseding': [pulls[1]], 'orphaned': [pulls[2]]})


class ContractTests(unittest.TestCase):
    """The installer, the release manager subcommand and the chart agree."""

    def test_the_release_manager_constants_are_the_installer_s(self):
        source = (Path(__file__).resolve().parent.parent / 'runtime/k8s/components/release-manager/cmd'
                  / 'stranding_inspection.go').read_text()
        constants = dict(re.findall(r'const (Stranding\w+) = "([^"]+)"', source))
        self.assertEqual(constants, {'StrandingInspectionCommand': sp.COMMAND[1], 'StrandingInspectionVersion': sp.VERSION,
                                     'StrandingInspectionMarker': sp.MARKER})
        for field in sp.REPORT_FIELDS:
            self.assertIn('`json:"' + field + '"`', source)
        self.assertEqual(source.count('`json:"'), len(sp.REPORT_FIELDS))

    def test_the_chart_marks_the_release_manager_only_with_merge(self):
        if not os.environ.get('AI_SDLC_TEST_HELM') and shutil.which('helm') is None:
            self.skipTest('helm required')
        import yaml
        import test_publication_install
        renderer = test_publication_install.PublicationInstallTests()
        for merge, marked in ((True, True), (False, False)):
            with self.subTest(merge=merge):
                result = renderer.render(True, merge={'enabled': merge, 'configJSON': '{}'})
                self.assertEqual(result.returncode, 0, result.stderr)
                docs = [d for d in yaml.safe_load_all(result.stdout) if d]
                rm = next(d for d in docs if d['kind'] == 'Deployment' and d['metadata']['name'].endswith('-release-manager'))
                annotations = rm['spec']['template']['metadata'].get('annotations') or {}
                self.assertEqual(annotations.get(sp.MARKER), sp.MARKER_VALUE if marked else None)
                self.assertEqual(rm['spec']['template']['spec']['containers'][0]['name'], sp.CONTAINER)
                self.assertEqual(rm['spec']['template']['metadata']['labels']['app.kubernetes.io/component'],
                                 sp.DEPLOYMENT_COMPONENT)
                others = [d['metadata']['name'] for d in docs if d['kind'] in ('Deployment', 'StatefulSet')
                          and sp.MARKER in ((d['spec']['template']['metadata'].get('annotations')) or {})
                          and d is not rm]
                self.assertEqual(others, [])


if __name__ == '__main__':
    unittest.main()
