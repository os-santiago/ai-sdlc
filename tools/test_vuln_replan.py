"""Re-planning an unarmed intake issue when an enabled policy path would arm its findings now (issue #1542).

The live run filed the OpenTelemetry advisory unarmed (dependency-update) before advisedOverride was enabled.
Its marker then blocked every later run: fingerprints are provider-independent and every filed issue counts.
The intake now updates that issue in place with the armed rendering instead, under the existing authorship
checks. Fixtures: the recorded platform and override fixtures (see test_vuln_override); no network.
"""
import copy
import io
import json
from pathlib import Path
import tempfile
import unittest
from contextlib import redirect_stderr, redirect_stdout
from unittest import mock

import vuln_issues as issues
import vulnerability_intake as cli
from test_vuln_override import ENABLED, OTEL, POLICY, RecordedRepository, advisory_document, by_name, context
from test_vuln_platform import CONTRACT, FIXTURES

LOGIN = 'intake-bot'
NUMBER = 41


def otel_document():
    """The simulated Lightwell finding alone (lightwell/csaf-vex, medium)."""
    doc = advisory_document('lightwell/csaf-vex')
    doc['findings'] = [by_name(doc, OTEL)]
    return doc


def run(policy, existing, doc=None, project=CONTRACT):
    doc = doc or otel_document()
    policy = issues.load_policy(policy)
    return issues.plan(copy.deepcopy(doc), existing, policy, project, context(doc, policy)), doc


def as_issue(rendered, number=NUMBER, state='open', login=LOGIN, extra_labels=('team-payments',)):
    """A GitHub issue object as the listing returns it, filed from a rendered plan issue."""
    return {'number': number, 'state': state, 'user': {'login': login}, 'body': rendered['body'],
            'title': rendered['title'], 'labels': [{'name': n} for n in list(rendered['labels']) + list(extra_labels)]}


class Replan(RecordedRepository, unittest.TestCase):
    def setUp(self):
        super().setUp()
        # Before advisedOverride: the finding is filed unarmed on the per-package path.
        first, _ = run(POLICY, [])
        [self.unarmed] = first['issues']
        self.assertEqual((self.unarmed['kind'], self.unarmed['armed']), ('dependency-update', False))
        self.trigger = issues.load_policy(ENABLED)['triggerLabel']

    def test_an_unarmed_intake_issue_is_updated_with_the_armed_plan(self):
        result, doc = run(ENABLED, [as_issue(self.unarmed)])
        self.assertEqual(result['issues'], [])
        [update] = result['updates']
        self.assertEqual((update['number'], update['kind'], update['armed']), (NUMBER, 'advised-override', True))
        self.assertEqual(update['findings'], [by_name(doc, OTEL)['fingerprint']])
        self.assertIn('<!-- ai-sdlc-advised-override: pom.xml io.opentelemetry:opentelemetry-bom:1.67.0 -->', update['body'])
        # The armed labels, plus the label a person added; the unarmed dependency label is replaced.
        self.assertEqual(update['labels'], ['security', 'vulnerability-intake', self.trigger, 'team-payments'])
        [skipped] = result['skipped']
        self.assertIn(f'#{NUMBER} (open, unarmed); re-planned as an armed update', skipped['reason'])

    def test_the_update_is_the_same_rendering_as_a_new_issue(self):
        fresh, _ = run(ENABLED, [])
        [update] = run(ENABLED, [as_issue(self.unarmed)])[0]['updates']
        for key in ('title', 'body', 'kind', 'severity', 'findings'):
            self.assertEqual(update[key], fresh['issues'][0][key], key)

    def test_idempotent_once_updated(self):
        [update] = run(ENABLED, [as_issue(self.unarmed)])[0]['updates']
        updated = dict(as_issue(update), labels=[{'name': n} for n in update['labels']])
        result, _ = run(ENABLED, [updated])
        self.assertEqual((result['issues'], result['updates']), ([], []))
        self.assertIn(f'already filed as #{NUMBER} (open)', result['skipped'][0]['reason'])

    def test_never_replanned(self):
        cases = {
            'closed': as_issue(self.unarmed, state='closed'),
            'armed by a person': as_issue(dict(self.unarmed, labels=self.unarmed['labels'] + [self.trigger])),
            # A maintainer keeps an issue out of re-planning by removing its unarmed label; an issue someone
            # disarmed by removing the trigger label carries no unarmed label either.
            'without the unarmed label': as_issue(dict(self.unarmed, labels=['security', 'vulnerability-intake'])),
            'without a marker': dict(as_issue(self.unarmed), body='no markers'),
        }
        for name, issue in cases.items():
            with self.subTest(name):
                result, _ = run(ENABLED, [issue])
                self.assertEqual(result['updates'], [])
                if name != 'without a marker':
                    self.assertEqual(result['issues'], [])
                    self.assertTrue(result['skipped'][0]['reason'].startswith(f'already filed as #{NUMBER}'))

    def test_another_authors_issue_is_never_touched(self):
        result, _ = run(ENABLED, [as_issue(self.unarmed, login='someone-else')])
        self.assertEqual(result['updates'], [])
        # Its marker is not trusted either, so the finding is filed as a new issue (as before #1542).
        self.assertEqual([i['armed'] for i in result['issues']], [True])

    def test_not_without_an_intake_login(self):
        policy = dict(ENABLED, intakeLogin=None)
        result, _ = run(policy, [as_issue(self.unarmed)])
        self.assertEqual(result['updates'], [])

    def test_not_when_no_path_arms_it_now(self):
        result, _ = run(POLICY, [as_issue(self.unarmed)])
        self.assertEqual((result['issues'], result['updates']), ([], []))
        self.assertEqual(result['skipped'][0]['reason'], f'already filed as #{NUMBER} (open)')

    def test_not_when_another_intake_issue_carries_the_finding(self):
        other = as_issue(self.unarmed, number=7, state='closed')
        result, _ = run(ENABLED, [as_issue(self.unarmed), other])
        self.assertEqual((result['issues'], result['updates']), ([], []))

    def test_updates_count_towards_the_run_limit(self):
        result, _ = run(dict(ENABLED, maxIssuesPerRun=0), [as_issue(self.unarmed)])
        self.assertEqual(result['updates'], [])
        self.assertEqual(result['deferred'][0]['update'], NUMBER)

    def test_may_arm_is_conservative(self):
        finding = otel_document()['findings'][0]
        self.assertTrue(issues.may_arm(finding, issues.load_policy(ENABLED)))
        self.assertFalse(issues.may_arm(finding, issues.load_policy(POLICY)))
        self.assertFalse(issues.may_arm(finding, issues.load_policy({'schema': issues.POLICY_SCHEMA})))


class FakeGitHub:
    def __init__(self, current):
        self.current, self.calls = current, []

    def get_json(self, path):
        self.calls.append(('GET', path))
        return copy.deepcopy(self.current)

    def patch_json(self, path, body):
        self.calls.append(('PATCH', path, body))
        return 200, dict(self.current, **body, number=self.current['number'])

    def post_json(self, path, body):
        raise AssertionError('no issue is created')


class Update(RecordedRepository, unittest.TestCase):
    def setUp(self):
        super().setUp()
        [self.unarmed] = run(POLICY, [])[0]['issues']
        self.policy = issues.load_policy(ENABLED)
        self.plan = run(ENABLED, [as_issue(self.unarmed)])[0]

    def test_one_patch_sets_title_body_and_labels(self):
        client = FakeGitHub(as_issue(self.unarmed, extra_labels=('team-payments', 'added-later')))
        [done] = issues.update(client, 'os-santiago/otel-example-quarkus', self.plan, self.policy)
        self.assertTrue(done['updated'])
        [get, patch] = client.calls
        self.assertEqual(get, ('GET', f'/repos/os-santiago/otel-example-quarkus/issues/{NUMBER}'))
        self.assertEqual(patch[1], f'/repos/os-santiago/otel-example-quarkus/issues/{NUMBER}')
        self.assertEqual(set(patch[2]), {'title', 'body', 'labels'})
        self.assertEqual(patch[2]['body'], self.plan['updates'][0]['body'])
        # Labels are recomputed from the issue as read now: a label added since the listing is kept.
        self.assertEqual(patch[2]['labels'], ['security', 'vulnerability-intake', self.policy['triggerLabel'],
                                              'team-payments', 'added-later'])

    def test_an_issue_changed_since_the_listing_is_left_alone(self):
        changed = {
            'closed': as_issue(self.unarmed, state='closed'),
            'armed': as_issue(dict(self.unarmed, labels=self.unarmed['labels'] + [self.policy['triggerLabel']])),
            'another author': as_issue(self.unarmed, login='someone-else'),
            'marker removed': dict(as_issue(self.unarmed), body='edited'),
        }
        for name, current in changed.items():
            with self.subTest(name):
                client = FakeGitHub(current)
                [done] = issues.update(client, 'os-santiago/otel-example-quarkus', self.plan, self.policy)
                self.assertFalse(done['updated'])
                self.assertEqual([c[0] for c in client.calls], ['GET'])

    def test_a_failed_patch_fails_the_run(self):
        client = FakeGitHub(as_issue(self.unarmed))
        client.patch_json = lambda path, body: (403, {})
        with self.assertRaisesRegex(RuntimeError, 'Issue update failed'):
            issues.update(client, 'os-santiago/otel-example-quarkus', self.plan, self.policy)

    def test_issues_create_cli_applies_the_update(self):
        """`issues --create` re-plans and updates through the issues credential; nothing new is filed."""
        doc = otel_document()
        client = FakeGitHub(as_issue(self.unarmed))
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            (tmp / 'findings.json').write_text(json.dumps(doc))
            (tmp / 'policy.json').write_text(json.dumps(ENABLED))
            (tmp / 'project.json').write_text(json.dumps(CONTRACT))
            (tmp / 'existing.json').write_text(json.dumps([as_issue(self.unarmed)]))
            (tmp / 'maven.config').write_text('-B\n')
            (tmp / 'issues-token').write_text('ghp_' + 'FIXTUREissues' + '0123456789abcdefABCD\n')  # a fixture, not a credential
            err = io.StringIO()
            with mock.patch.object(cli.fetch, 'GitHub', lambda token: client), redirect_stderr(err), \
                    redirect_stdout(io.StringIO()):
                code = cli.main(['issues', '--findings', str(tmp / 'findings.json'), '--policy', str(tmp / 'policy.json'),
                                 '--existing', str(tmp / 'existing.json'), '--project-manifest', str(tmp / 'project.json'),
                                 '--manifest-file', f'pom.xml={FIXTURES / "otel-pom.xml"}',
                                 '--manifest-file', f'.mvn/maven.config={tmp / "maven.config"}',
                                 '--maven-repository-dir', self._tmp.name, '--offline',
                                 '--create', '--issues-token-file', str(tmp / 'issues-token'),
                                 '--output', str(tmp / 'plan.json'), '--summary', str(tmp / 'summary.json')])
            self.assertEqual(code or 0, 0, err.getvalue())
            plan = json.loads((tmp / 'plan.json').read_text())
            summary = json.loads((tmp / 'summary.json').read_text())
        self.assertEqual(plan['created'], [])
        self.assertEqual([(u['number'], u['updated']) for u in plan['updated']], [(NUMBER, True)])
        self.assertEqual(summary['updates'], [f'#{NUMBER} {plan["updates"][0]["title"]}'])
        self.assertEqual([c[0] for c in client.calls], ['GET', 'PATCH'])


if __name__ == '__main__':
    unittest.main()
