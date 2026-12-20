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


def events(labels, actor=LOGIN, extra=()):
    """The issue events of an issue filed with labels by actor (GitHub emits one labeled event each)."""
    return [{'event': 'labeled', 'actor': {'login': actor}, 'label': {'name': n}} for n in labels] + list(extra)


class Replan(RecordedRepository, unittest.TestCase):
    def setUp(self):
        super().setUp()
        # Before advisedOverride: the finding is filed unarmed on the per-package path.
        first, _ = run(POLICY, [])
        [self.unarmed] = first['issues']
        self.assertEqual((self.unarmed['kind'], self.unarmed['armed']), ('dependency-update', False))
        self.trigger = issues.load_policy(ENABLED)['triggerLabel']

    def test_an_unarmed_intake_issue_is_planned_as_an_armed_update(self):
        listed = as_issue(self.unarmed)
        result, doc = run(ENABLED, [listed])
        self.assertEqual(result['issues'], [])
        [update] = result['updates']
        self.assertEqual((update['number'], update['kind'], update['armed']), (NUMBER, 'advised-override', True))
        self.assertEqual(update['findings'], [by_name(doc, OTEL)['fingerprint']])
        self.assertIn('<!-- ai-sdlc-advised-override: pom.xml io.opentelemetry:opentelemetry-bom:1.67.0 -->', update['body'])
        # The rendered labels only: the writer merges them with the issue's labels as read just before the update.
        self.assertEqual(update['labels'], ['security', 'vulnerability-intake', self.trigger])
        self.assertEqual(update['snapshot'], issues.snapshot(listed))
        [skipped] = result['skipped']
        self.assertIn(f'#{NUMBER} (open, unarmed); planned as an armed update', skipped['reason'])

    def test_the_update_is_the_same_rendering_as_a_new_issue(self):
        fresh, _ = run(ENABLED, [])
        [update] = run(ENABLED, [as_issue(self.unarmed)])[0]['updates']
        for key in ('title', 'body', 'kind', 'severity', 'findings', 'labels'):
            self.assertEqual(update[key], fresh['issues'][0][key], key)

    def test_idempotent_once_updated(self):
        [update] = run(ENABLED, [as_issue(self.unarmed)])[0]['updates']
        result, _ = run(ENABLED, [as_issue(update)])
        self.assertEqual((result['issues'], result['updates']), ([], []))
        self.assertIn(f'already filed as #{NUMBER} (open)', result['skipped'][0]['reason'])

    def test_never_replanned(self):
        other = 'f' * 64
        cases = {
            'closed': as_issue(self.unarmed, state='closed'),
            'armed by a person': as_issue(dict(self.unarmed, labels=self.unarmed['labels'] + [self.trigger])),
            'without the unarmed label': as_issue(dict(self.unarmed, labels=['security', 'vulnerability-intake'])),
            'without a marker': dict(as_issue(self.unarmed), body='no markers'),
            # Exact markers: an issue that also carries a finding the report no longer holds is left alone, or
            # the update would drop that finding's marker.
            'a marker the report does not hold': dict(as_issue(self.unarmed),
                                                      body=self.unarmed['body'] + f'<!-- ai-sdlc-finding: {other} -->\n'),
        }
        for name, issue in cases.items():
            with self.subTest(name):
                result, _ = run(ENABLED, [issue])
                self.assertEqual(result['updates'], [])
                if name != 'without a marker':
                    self.assertEqual(result['issues'], [])
                    self.assertTrue(result['skipped'][0]['reason'].startswith(f'already filed as #{NUMBER}'))

    def test_a_listed_issue_with_unreadable_labels_is_never_replanned(self):
        for element in (None, {}, {'name': 123}, {'name': ''}, 'needs-triage'):
            with self.subTest(element=element):
                listed = as_issue(self.unarmed)
                listed['labels'].append(element)
                result, _ = run(ENABLED, [listed])
                self.assertEqual((result['issues'], result['updates']), ([], []))
        self.assertIsNone(issues.label_names({'labels': [{'name': 'a'}, None]}))
        self.assertIsNone(issues.label_names({}))
        self.assertEqual(issues.label_names({'labels': [{'name': 'a'}, {'name': 'b', 'color': 'fff'}]}), ['a', 'b'])

    def test_a_marker_another_intake_issue_carries_is_never_replanned(self):
        for state in ('open', 'closed'):
            with self.subTest(state=state):
                other = as_issue(self.unarmed, number=7, state=state, extra_labels=())
                result, _ = run(ENABLED, [as_issue(self.unarmed), other])
                self.assertEqual((result['issues'], result['updates']), ([], []))

    def test_another_authors_issue_is_never_touched(self):
        result, _ = run(ENABLED, [as_issue(self.unarmed, login='someone-else')])
        self.assertEqual(result['updates'], [])
        # Its marker is not trusted either, so the finding is filed as a new issue (as before #1542).
        self.assertEqual([i['armed'] for i in result['issues']], [True])

    def test_not_without_an_intake_login(self):
        result, _ = run(dict(ENABLED, intakeLogin=None), [as_issue(self.unarmed)])
        self.assertEqual(result['updates'], [])

    def test_not_when_no_path_arms_it_now(self):
        result, _ = run(POLICY, [as_issue(self.unarmed)])
        self.assertEqual((result['issues'], result['updates']), ([], []))
        self.assertEqual(result['skipped'][0]['reason'], f'already filed as #{NUMBER} (open)')

    def test_updates_count_towards_the_run_limit(self):
        result, _ = run(dict(ENABLED, maxIssuesPerRun=0), [as_issue(self.unarmed)])
        self.assertEqual(result['updates'], [])
        self.assertEqual(result['deferred'][0]['update'], NUMBER)

    def test_may_arm_is_conservative(self):
        finding = otel_document()['findings'][0]
        self.assertTrue(issues.may_arm(finding, issues.load_policy(ENABLED)))
        self.assertFalse(issues.may_arm(finding, issues.load_policy(POLICY)))
        self.assertFalse(issues.may_arm(finding, issues.load_policy({'schema': issues.POLICY_SCHEMA})))

    def test_wrongly_typed_policy_values_are_policy_errors(self):
        for change in ({'maxIssuesPerRun': {}}, {'maxIssuesPerRun': []}, {'triggerLabel': {}}, {'triggerLabel': 7},
                       {'intakeLogin': {}}, {'minSeverity': {}}, {'trigger': {'fixTypes': 7}},
                       {'labels': {'base': 7}}, {'labels': {'base': 'team'}}, {'trigger': {'fixTypes': {}}},
                       {'trigger': {'dispositions': {}}}, {'trigger': {'fixTypes': 'code-change'}},
                       {'dependencyTrigger': {'ecosystems': 'maven'}}):
            with self.subTest(change=change), self.assertRaises(issues.PolicyError):
                issues.load_policy(dict({'schema': issues.POLICY_SCHEMA}, **change))


class FakeGitHub:
    def __init__(self, current, history=None, during=None, later=None, during_later=None):
        """history: what every history read returns, or, with later, the first read only (later is what the
        reads after it return); during / during_later: an edit made while the first / a later history is
        paginated."""
        self.current, self.history, self.during, self.later, self.calls = current, history, during, later, []
        self.during_later = during_later

    def get_json(self, path):
        self.calls.append(('GET', path))
        return copy.deepcopy(self.current)

    def get_pages(self, path, max_pages=30):
        first = not any(c[0] == 'PAGES' for c in self.calls)
        self.calls.append(('PAGES', path, max_pages))
        history = self.history if first or self.later is None else self.later
        if isinstance(history, Exception):
            raise history
        edit = self.during if first else self.during_later
        if edit is not None:  # an edit made while the history is paginated
            self.current = edit(copy.deepcopy(self.current))
        return copy.deepcopy(history)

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
        self.trigger = self.policy['triggerLabel']
        self.listed = as_issue(self.unarmed)
        self.plan = run(ENABLED, [self.listed])[0]
        self.filed = events(self.unarmed['labels'] + ['team-payments'])

    def apply(self, current, history=None, during=None, later=None, during_later=None):
        client = FakeGitHub(current, self.filed if history is None else history, during, later, during_later)
        [done] = issues.update(client, 'os-santiago/otel-example-quarkus', self.plan, self.policy)
        return done, client

    def test_one_patch_sets_title_body_and_the_fresh_labels(self):
        # Since the listing the intake account removed team-payments and added added-later (the history
        # records both): the labels as last read count, never the listed ones.
        fresh = dict(self.listed, labels=[{'name': n} for n in self.unarmed['labels'] + ['added-later']])
        history = self.filed + [{'event': 'unlabeled', 'actor': {'login': LOGIN}, 'label': {'name': 'team-payments'}},
                                {'event': 'labeled', 'actor': {'login': LOGIN}, 'label': {'name': 'added-later'}}]
        done, client = self.apply(fresh, history)
        self.assertTrue(done['updated'], done)
        [get, pages, again, pages_again, last, patch] = client.calls
        self.assertEqual(get, ('GET', f'/repos/os-santiago/otel-example-quarkus/issues/{NUMBER}'))
        self.assertEqual(again, get)
        self.assertEqual(last, get)
        self.assertEqual(pages_again, pages)
        self.assertEqual(pages, ('PAGES', f'/repos/os-santiago/otel-example-quarkus/issues/{NUMBER}/events?per_page=100',
                                 issues.MAX_EVENT_PAGES))
        self.assertEqual(set(patch[2]), {'title', 'body', 'labels'})
        self.assertEqual(patch[2]['body'], self.plan['updates'][0]['body'])
        self.assertEqual(patch[2]['labels'], ['security', 'vulnerability-intake', self.trigger, 'added-later'])

    def test_an_issue_changed_since_the_listing_is_left_alone(self):
        other = 'f' * 64
        changed = {
            'closed': as_issue(self.unarmed, state='closed'),
            'armed': as_issue(dict(self.unarmed, labels=self.unarmed['labels'] + [self.trigger])),
            'another author': as_issue(self.unarmed, login='someone-else'),
            'maintainer notes': dict(self.listed, body=self.listed['body'] + '\nNote: blocked on the vendor.\n'),
            'retitled': dict(self.listed, title='Investigate first'),
            'marker removed': dict(self.listed, body='edited'),
            'marker added': dict(self.listed, body=self.listed['body'] + f'<!-- ai-sdlc-finding: {other} -->\n'),
        }
        for name, current in changed.items():
            with self.subTest(name):
                done, client = self.apply(current)
                self.assertFalse(done['updated'])
                self.assertNotIn('PATCH', [c[0] for c in client.calls])

    def test_untrusted_label_history_is_refused(self):
        dependency = self.policy['labels']['dependency']
        histories = {
            # An armed issue a person disarmed: the trigger label removed and the unarmed label added back.
            'human disarm with the unarmed label restored': events(
                ['security', 'vulnerability-intake', self.trigger],
                extra=[{'event': 'unlabeled', 'actor': {'login': 'maintainer'}, 'label': {'name': self.trigger}},
                       {'event': 'labeled', 'actor': {'login': 'maintainer'}, 'label': {'name': dependency}}]),
            'a label edited by another account': self.filed + [
                {'event': 'labeled', 'actor': {'login': 'maintainer'}, 'label': {'name': 'team-payments'}}],
            'the trigger label added in the past, even by the intake': self.filed + events(
                [self.trigger]) + [{'event': 'unlabeled', 'actor': {'login': LOGIN}, 'label': {'name': self.trigger}}],
            'an unreadable label event': self.filed + [{'event': 'labeled', 'actor': None, 'label': {'name': 'x'}}],
            'an unreadable event': self.filed + ['labeled'],
            'not a list': {'events': []},
        }
        for name, history in histories.items():
            with self.subTest(name):
                done, client = self.apply(self.listed, history)
                self.assertFalse(done['updated'])
                self.assertTrue(done['reason'])
                self.assertNotIn('PATCH', [c[0] for c in client.calls])

    def test_label_evidence_must_account_for_every_current_label(self):
        dependency = self.policy['labels']['dependency']
        unlabel = lambda name, actor=LOGIN: {'event': 'unlabeled', 'actor': {'login': actor}, 'label': {'name': name}}
        cases = {
            'no events': ([], 'does not account for the current labels'),
            'only other events': ([{'event': 'closed'}], 'does not account for the current labels'),
            'a current label without its labeled event': (
                events([n for n in self.unarmed['labels'] if n != dependency] + ['team-payments']),
                'does not account for the current labels'),
            'the unarmed label removed since': (self.filed + [unlabel(dependency)],
                                                'does not account for the current labels'),
            'an unlabeled event without a labeled one': ([unlabel('security')] + self.filed, 'removed without being added'),
            'a label added twice': (self.filed + events(['security']), 'added twice'),
            'an empty label name': (self.filed + events(['']), 'unreadable label event'),
        }
        for name, (history, reason) in cases.items():
            with self.subTest(name):
                done, client = self.apply(self.listed, history)
                self.assertFalse(done['updated'])
                self.assertIn(reason, done['reason'])
                self.assertNotIn('PATCH', [c[0] for c in client.calls])

    def test_an_edit_during_the_history_read_is_never_overwritten(self):
        edits = {
            'retitled': lambda issue: dict(issue, title='Investigate first'),
            'maintainer notes': lambda issue: dict(issue, body=issue['body'] + '\nNote: blocked on the vendor.\n'),
            'closed': lambda issue: dict(issue, state='closed'),
            'armed': lambda issue: dict(issue, labels=issue['labels'] + [{'name': self.trigger}]),
            'a label added by a person': lambda issue: dict(issue, labels=issue['labels'] + [{'name': 'wontfix'}]),
            'marker removed': lambda issue: dict(issue, body='edited'),
        }
        for name, edit in edits.items():
            with self.subTest(name):
                done, client = self.apply(self.listed, during=edit)
                self.assertFalse(done['updated'])
                self.assertTrue(done['reason'].startswith('changed while its history was read: '), done['reason'])
                # The last issue read refuses an edit; a label change is refused by the history read after it.
                self.assertIn([c[0] for c in client.calls], (['GET', 'PAGES', 'GET'], ['GET', 'PAGES', 'GET', 'PAGES']))

    def test_an_edit_during_the_second_history_read_is_never_overwritten(self):
        """The second pagination takes up to MAX_EVENT_PAGES requests: the issue is read once more right
        before the PATCH, so an edit or a closure made meanwhile refuses."""
        edits = {
            'maintainer notes': lambda issue: dict(issue, body=issue['body'] + '\nNote: blocked on the vendor.\n'),
            'retitled': lambda issue: dict(issue, title='Investigate first'),
            'closed': lambda issue: dict(issue, state='closed'),
            'a label added by a person': lambda issue: dict(issue, labels=issue['labels'] + [{'name': 'wontfix'}]),
        }
        for name, edit in edits.items():
            with self.subTest(name):
                done, client = self.apply(self.listed, during_later=edit)
                self.assertFalse(done['updated'])
                self.assertTrue(done['reason'].startswith('changed while its history was read: '), done['reason'])
                self.assertEqual([c[0] for c in client.calls], ['GET', 'PAGES', 'GET', 'PAGES', 'GET'])

    def test_a_label_added_and_removed_between_the_reads_is_refused(self):
        """The issue reads the same before and after the first history read, but the trigger label was added
        and removed in between: only the history read after the last issue read shows it."""
        toggled = self.filed + [{'event': 'labeled', 'actor': {'login': 'maintainer'}, 'label': {'name': self.trigger}},
                                {'event': 'unlabeled', 'actor': {'login': 'maintainer'}, 'label': {'name': self.trigger}}]
        done, client = self.apply(self.listed, later=toggled)
        self.assertFalse(done['updated'])
        self.assertTrue(done['reason'].startswith('changed while its history was read: '), done['reason'])
        self.assertEqual([c[0] for c in client.calls], ['GET', 'PAGES', 'GET', 'PAGES'])
        for error in (RuntimeError('GitHub listing exceeded the page bound'), OSError('reset'), ValueError('json')):
            with self.subTest(error=error):
                done, client = self.apply(self.listed, later=error)
                self.assertFalse(done['updated'])
                self.assertIn('label history is not readable', done['reason'])
                self.assertNotIn('PATCH', [c[0] for c in client.calls])

    def test_unreadable_labels_on_either_read_are_refused(self):
        """A label element without a non-empty string name is never dropped silently: the update replaces
        the labels, so a label whose identity was not verified must not be discarded."""
        bad = {'null': None, 'empty object': {}, 'non-string name': {'name': 123}, 'empty name': {'name': ''},
               'plain string': 'security'}
        for name, element in bad.items():
            mixed = lambda issue, element=element: dict(issue, labels=issue['labels'] + [element])
            with self.subTest(name, read='initial'):
                done, client = self.apply(mixed(self.listed))
                self.assertFalse(done['updated'])
                self.assertIn('labels are unreadable', done['reason'])
                self.assertEqual([c[0] for c in client.calls], ['GET'])
            with self.subTest(name, read='final'):
                done, client = self.apply(self.listed, during=mixed)
                self.assertFalse(done['updated'])
                self.assertIn('labels are unreadable', done['reason'])
                self.assertEqual([c[0] for c in client.calls], ['GET', 'PAGES', 'GET'])
        for labels in (None, 'security', {'name': 'security'}):
            with self.subTest(labels=labels):
                done, client = self.apply(dict(self.listed, labels=labels))
                self.assertFalse(done['updated'])
                self.assertNotIn('PATCH', [c[0] for c in client.calls])
        missing = {k: v for k, v in self.listed.items() if k != 'labels'}
        done, client = self.apply(missing)
        self.assertFalse(done['updated'])
        self.assertNotIn('PATCH', [c[0] for c in client.calls])

    def test_a_history_that_cannot_be_read_is_refused(self):
        for error in (RuntimeError('GitHub listing exceeded the page bound'), OSError('reset'), ValueError('json')):
            with self.subTest(error=error):
                done, client = self.apply(self.listed, error)
                self.assertFalse(done['updated'])
                self.assertIn('label history is not readable', done['reason'])
                self.assertNotIn('PATCH', [c[0] for c in client.calls])

    def test_other_events_do_not_count(self):
        history = self.filed + [{'event': 'commented', 'actor': {'login': 'maintainer'}},
                                {'event': 'mentioned', 'actor': {'login': 'someone'}}]
        done, _ = self.apply(self.listed, history)
        self.assertTrue(done['updated'], done)

    def test_a_failed_patch_fails_the_run(self):
        client = FakeGitHub(self.listed, self.filed)
        client.patch_json = lambda path, body: (403, {})
        with self.assertRaisesRegex(RuntimeError, 'Issue update failed'):
            issues.update(client, 'os-santiago/otel-example-quarkus', self.plan, self.policy)

    def test_issues_create_cli_applies_the_update(self):
        """`issues --create` re-plans and updates through the issues credential; nothing new is filed."""
        doc = otel_document()
        client = FakeGitHub(self.listed, self.filed)
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            (tmp / 'findings.json').write_text(json.dumps(doc))
            (tmp / 'policy.json').write_text(json.dumps(ENABLED))
            (tmp / 'project.json').write_text(json.dumps(CONTRACT))
            (tmp / 'existing.json').write_text(json.dumps([self.listed]))
            (tmp / 'maven.config').write_text('-B\n')
            (tmp / 'issues-token').write_text('fixture_issues_token_for_tests\n')  # a plain test value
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
        self.assertEqual([c[0] for c in client.calls], ['GET', 'PAGES', 'GET', 'PAGES', 'GET', 'PATCH'])


if __name__ == '__main__':
    unittest.main()
