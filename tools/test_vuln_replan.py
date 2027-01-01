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
            # Exact markers: an issue that also carries a finding the report no longer holds is never updated in
            # place, or the update would drop that finding's marker (it is split instead, see Split).
            'a marker the report does not hold': dict(as_issue(self.unarmed),
                                                      body=self.unarmed['body'] + f'<!-- ai-sdlc-finding: {other} -->\n'),
        }
        for name, issue in cases.items():
            with self.subTest(name):
                result, _ = run(ENABLED, [issue])
                self.assertEqual(result['updates'], [])
                self.assertEqual(len(result['splits']), name == 'a marker the report does not hold')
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


VERTX = 'io.vertx:vertx-core'


def grouped_issue():
    """Without a platform context (before platformUpgrade), the Dependabot intake grouped both medium Maven
    findings into one unarmed issue, as it filed os-santiago/otel-example-quarkus#9."""
    [issue] = issues.plan(dependabot_pair(), [], issues.load_policy(POLICY), CONTRACT)['issues']
    return issue


def dependabot_pair():
    doc = advisory_document('dependabot/dependabot')
    doc['findings'] = [by_name(doc, OTEL), by_name(doc, VERTX)]
    return doc


class SplitGitHub(FakeGitHub):
    """FakeGitHub that applies the PATCH, and records POSTs: issue creation (status create_status) and comments."""
    def __init__(self, current, history=None, create_status=201, comment_status=201, **kwargs):
        super().__init__(current, history, **kwargs)
        self.create_status, self.comment_status = create_status, comment_status

    def patch_json(self, path, body):
        self.calls.append(('PATCH', path, body))
        self.current = dict(self.current, **body)
        return 200, copy.deepcopy(self.current)

    def post_json(self, path, body):
        self.calls.append(('POST', path, body))
        if path.endswith('/comments'):
            return self.comment_status, {'id': 1}
        return self.create_status, ({'number': 77} if self.create_status == 201 else {'message': 'failed'})


class MultiGitHub:
    """Several issues by number, each with its own label history; patch: number -> a function of (issue, body)
    returning the PATCH response (default: the patched issue, as GitHub returns it). Records every call."""
    def __init__(self, issues_by_number, histories, patch=None, create_status=201):
        self.issues, self.histories, self.patch, self.calls = copy.deepcopy(issues_by_number), histories, patch or {}, []
        self.create_status, self.next_number = create_status, 77

    @staticmethod
    def number(path):
        return int(path.split('/issues/')[1].split('/')[0])

    def get_json(self, path):
        self.calls.append(('GET', path))
        return copy.deepcopy(self.issues[self.number(path)])

    def get_pages(self, path, max_pages=30):
        self.calls.append(('PAGES', path, max_pages))
        return copy.deepcopy(self.histories[self.number(path)])

    def patch_json(self, path, body):
        self.calls.append(('PATCH', path, body))
        number = self.number(path)
        applied = dict(self.issues[number], **body)
        response = self.patch.get(number, lambda issue, body: issue)(applied, body)
        self.issues[number] = applied
        return (200, copy.deepcopy(response)) if not isinstance(response, tuple) else response

    def post_json(self, path, body):
        self.calls.append(('POST', path, body))
        if path.endswith('/comments'):
            return 201, {'id': 1}
        if self.create_status != 201:
            return self.create_status, {'message': 'failed'}
        number, self.next_number = self.next_number, self.next_number + 1
        self.issues[number] = {'number': number, 'state': 'open', 'user': {'login': LOGIN}, 'title': body['title'],
                               'body': body['body'], 'labels': [{'name': n} for n in body['labels']]}
        return 201, {'number': number}


class Split(RecordedRepository, unittest.TestCase):
    """Issue #1547: an unarmed intake issue with two findings, of which a later single-advisory report holds
    and arms only one. Updating in place would drop the other; the intake splits the armed one out instead."""
    REPO = 'os-santiago/otel-example-quarkus'

    def setUp(self):
        super().setUp()
        self.grouped = grouped_issue()
        self.assertEqual((self.grouped['kind'], self.grouped['armed'], len(self.grouped['findings'])),
                         ('dependency-update', False, 2))
        self.listed = as_issue(self.grouped)
        self.policy = issues.load_policy(ENABLED)
        self.trigger = self.policy['triggerLabel']
        self.doc = otel_document()
        self.otel = by_name(self.doc, OTEL)['fingerprint']
        self.vertx = by_name(dependabot_pair(), VERTX)['fingerprint']
        self.plan = run(ENABLED, [self.listed])[0]
        self.filed = events(self.grouped['labels'] + ['team-payments'])

    def apply(self, client):
        return issues.split(client, self.REPO, self.plan, self.policy)

    def test_a_partly_held_issue_is_planned_as_a_split(self):
        result = self.plan
        self.assertEqual((result['issues'], result['updates'], result['warnings']), ([], [], []))
        [item] = result['splits']
        self.assertEqual((item['number'], item['findings'], item['markers']),
                         (NUMBER, [self.otel], sorted([self.otel, self.vertx])))
        self.assertEqual(item['snapshot'], issues.snapshot(self.listed))
        # The new issue is exactly the armed issue a fresh run files for the finding.
        [fresh] = run(ENABLED, [])[0]['issues']
        self.assertEqual(item['issue'], fresh)
        self.assertEqual((item['issue']['kind'], item['issue']['armed']), ('advised-override', True))
        # The old issue keeps the vertx finding: only the moved marker leaves it, with a note and its count.
        self.assertEqual(issues.issue_markers({'body': item['body']}), {self.vertx})
        self.assertIn(f'<!-- ai-sdlc-finding: {self.vertx} -->', item['body'])
        self.assertTrue(item['body'].startswith('> Split by the vulnerability intake'), item['body'])
        self.assertIn(item['issue']['title'], item['body'])
        self.assertEqual(item['title'], self.grouped['title'].replace('update 2 vulnerable', 'update 1 vulnerable'))
        self.assertTrue(item['body'].endswith(self.grouped['body'].replace(f'<!-- ai-sdlc-finding: {self.otel} -->\n', '')))
        [skipped] = result['skipped']
        self.assertIn(f'#{NUMBER} (open, unarmed) with findings this report does not hold; planned as a split',
                      skipped['reason'])

    def test_split_rewrites_the_issue_first_then_files_the_armed_issue(self):
        client = SplitGitHub(self.listed, self.filed)
        [done] = self.apply(client)
        self.assertEqual((done['split'], done['reason'], done['created']['number'], done['comment']),
                         (True, None, 77, True))
        self.assertEqual([c[0] for c in client.calls], ['GET', 'PAGES', 'GET', 'PAGES', 'GET', 'PATCH', 'POST', 'POST'])
        patch, create, comment = client.calls[5:]
        # Title and body only: the labels stay as they are, so the old issue stays unarmed.
        self.assertEqual(patch[1:], (f'/repos/{self.REPO}/issues/{NUMBER}',
                                     {'title': self.plan['splits'][0]['title'], 'body': self.plan['splits'][0]['body']}))
        self.assertEqual(create[1], f'/repos/{self.REPO}/issues')
        self.assertEqual(create[2]['labels'], ['security', 'vulnerability-intake', self.trigger])
        self.assertIn(f'<!-- ai-sdlc-finding: {self.otel} -->', create[2]['body'])
        self.assertEqual(comment[1], f'/repos/{self.REPO}/issues/{NUMBER}/comments')
        self.assertIn('#77, armed', comment[2]['body'])
        self.assertEqual(issues.split_warnings([done]), [])

    def test_the_old_issue_keeps_the_vertx_finding_unarmed_and_the_next_run_is_idempotent(self):
        client = SplitGitHub(self.listed, self.filed)
        [done] = self.apply(client)
        old = client.current
        self.assertEqual(issues.issue_markers(old), {self.vertx})
        self.assertEqual({label['name'] for label in old['labels']}, set(self.grouped['labels']) | {'team-payments'})
        self.assertNotIn(self.trigger, {label['name'] for label in old['labels']})
        self.assertTrue(issues.replannable(old, self.policy))
        new = as_issue(self.plan['splits'][0]['issue'], number=done['created']['number'], extra_labels=())
        again, _ = run(ENABLED, [old, new])
        self.assertEqual((again['issues'], again['updates'], again['splits'], again['warnings']), ([], [], [], []))
        self.assertIn('already filed as #77 (open)', again['skipped'][0]['reason'])
        # A later Dependabot report holds the vertx finding again: the old issue is a plain candidate again.
        both, _ = run(ENABLED, [old, new], doc=dependabot_pair())
        self.assertEqual(both['splits'], [])

    def test_a_failed_create_after_the_patch_is_refiled_by_the_next_run(self):
        for status, created, words in ((422, None, 'GitHub refused the armed issue, so it was not filed'),
                                       (502, 'unknown', 'the armed issue POST was sent but its outcome is unknown')):
            with self.subTest(status=status):
                client = SplitGitHub(self.listed, self.filed, create_status=status)
                with self.assertRaises(issues.SplitWriteError) as caught:
                    self.apply(client)
                self.assertIn(words, str(caught.exception))
                self.assertEqual(caught.exception.done[-1]['created'], created)
        client = SplitGitHub(self.listed, self.filed, create_status=502)
        with self.assertRaises(issues.SplitWriteError):
            self.apply(client)
        self.assertEqual([c[0] for c in client.calls][-2:], ['PATCH', 'POST'])
        old = client.current
        self.assertEqual(issues.issue_markers(old), {self.vertx})  # nothing lost: vertx stays filed
        # No issue carries the moved finding any more, so the next run files it through the normal path.
        again, _ = run(ENABLED, [old])
        self.assertEqual((again['updates'], again['splits']), ([], []))
        [refiled] = again['issues']
        self.assertEqual(refiled, self.plan['splits'][0]['issue'])

    def test_an_http_error_answer_to_the_creation_through_the_real_client(self):
        """The real GitHub client raises on an HTTP error answer (vuln_fetch.FetchError with its status): a 4xx is
        a refusal, so nothing was filed; a 5xx leaves the outcome unknown."""
        import urllib.error
        import vuln_fetch

        class Response(io.BytesIO):
            def __init__(self, value, status):
                super().__init__(json.dumps(value).encode())
                self.status, self.headers = status, {}

            def __enter__(self):
                return self

            def __exit__(self, *exc):
                self.close()

        test = self

        class Opener:
            def __init__(self, code):
                self.code, self.current, self.calls = code, copy.deepcopy(test.listed), []

            def open(self, request, timeout=None):
                path = request.full_url[len(vuln_fetch.API):]
                self.calls.append((request.get_method(), path))
                if request.get_method() == 'POST':
                    raise urllib.error.HTTPError(request.full_url, self.code, 'error', {}, io.BytesIO(b'{}'))
                if request.get_method() == 'PATCH':
                    self.current.update(json.loads(request.data))
                if path.endswith('/events?per_page=100'):
                    return Response(test.filed, 200)
                return Response(self.current, 200)

        for code, created, words in ((422, None, 'GitHub refused the armed issue, so it was not filed'),
                                     (502, 'unknown', 'the armed issue POST was sent but its outcome is unknown')):
            with self.subTest(code=code):
                opener = Opener(code)
                with self.assertRaises(issues.SplitWriteError) as caught:
                    self.apply(vuln_fetch.GitHub(None, opener=opener))
                message = str(caught.exception)
                self.assertIn(words, message)
                self.assertIn(f'FetchError: GitHub POST /repos/{self.REPO}/issues failed with HTTP {code}', message)
                [stopped] = caught.exception.done
                self.assertEqual((stopped['created'], stopped['patched'], stopped['split']), (created, True, False))
                self.assertIn(words, stopped['reason'])
                self.assertEqual([c[0] for c in opener.calls], ['GET', 'GET', 'GET', 'GET', 'GET', 'PATCH', 'POST'])

    def test_a_failed_link_comment_is_a_warning_not_a_failure(self):
        [done] = self.apply(SplitGitHub(self.listed, self.filed, comment_status=403))
        self.assertTrue(done['split'])
        self.assertEqual(issues.split_warnings([done]),
                         [f'#{NUMBER}: split into #77, but the comment linking it failed'])

    def test_untrusted_label_history_refuses_with_a_warning(self):
        history = self.filed + [{'event': 'labeled', 'actor': {'login': 'maintainer'}, 'label': {'name': 'wontfix'}}]
        client = SplitGitHub(dict(self.listed, labels=self.listed['labels'] + [{'name': 'wontfix'}]), history)
        [done] = self.apply(client)
        self.assertFalse(done['split'])
        self.assertEqual(done['reason'], 'a label was changed by another account')
        self.assertNotIn('PATCH', [c[0] for c in client.calls])
        self.assertNotIn('POST', [c[0] for c in client.calls])
        self.assertEqual(issues.split_warnings([done]), [f'#{NUMBER}: not split, a label was changed by another account'])

    def test_an_issue_changed_since_the_listing_is_left_alone(self):
        changed = {
            'maintainer notes': dict(self.listed, body=self.listed['body'] + '\nNote: blocked on the vendor.\n'),
            'vertx marker removed': dict(self.listed, body=self.listed['body'].replace(
                f'<!-- ai-sdlc-finding: {self.vertx} -->', '')),
            'armed': dict(self.listed, labels=self.listed['labels'] + [{'name': self.trigger}]),
        }
        for name, current in changed.items():
            with self.subTest(name):
                client = SplitGitHub(current, self.filed)
                [done] = self.apply(client)
                self.assertFalse(done['split'])
                self.assertTrue(done['reason'])
                self.assertEqual([c[0] for c in client.calls], ['GET'])

    def test_the_same_safety_rules_hold_at_plan_time(self):
        cases = {
            'closed': as_issue(self.grouped, state='closed'),
            'another author': as_issue(self.grouped, login='someone-else'),
            'armed': as_issue(dict(self.grouped, labels=self.grouped['labels'] + [self.trigger])),
        }
        for name, issue in cases.items():
            with self.subTest(name):
                self.assertEqual(run(ENABLED, [issue])[0]['splits'], [])
        # A marker another intake issue carries too (shared ownership) is never split.
        other = dict(as_issue(self.grouped, number=7, state='closed'), body=f'<!-- ai-sdlc-finding: {self.vertx} -->\n')
        self.assertEqual(run(ENABLED, [self.listed, other])[0]['splits'], [])
        # No arming path for the held finding: the issue stays filed, without a warning.
        result, _ = run(POLICY, [self.listed])
        self.assertEqual((result['splits'], result['warnings']), ([], []))

    def test_an_issue_whose_text_cannot_be_split_is_refused_with_a_warning(self):
        line = f'<!-- ai-sdlc-finding: {self.otel} -->'
        twice = dict(self.listed, body=self.listed['body'] + line + '\n')
        result, _ = run(ENABLED, [twice])
        self.assertEqual((result['issues'], result['splits']), ([], []))
        self.assertEqual(result['warnings'], [
            f'#{NUMBER}: not re-planned, it also covers findings this report does not hold (1 of 2), and its text '
            'cannot be split (each moved marker must be exactly one line of its body)'])

    def test_splits_count_towards_the_run_limit(self):
        result, _ = run(dict(ENABLED, maxIssuesPerRun=0), [self.listed])
        self.assertEqual(result['splits'], [])
        self.assertEqual(result['deferred'][0]['split'], NUMBER)

    def test_the_full_call_trace(self):
        client = SplitGitHub(self.listed, self.filed)
        self.apply(client)
        path = f'/repos/{self.REPO}/issues/{NUMBER}'
        pages = ('PAGES', f'{path}/events?per_page=100', issues.MAX_EVENT_PAGES)
        item = self.plan['splits'][0]
        self.assertEqual(client.calls, [
            ('GET', path), pages, ('GET', path), pages, ('GET', path),
            ('PATCH', path, {'title': item['title'], 'body': item['body']}),
            ('POST', f'/repos/{self.REPO}/issues', {'title': item['issue']['title'], 'body': item['issue']['body'],
                                                    'labels': item['issue']['labels']}),
            ('POST', f'{path}/comments', {'body': f'The vulnerability intake split 1 finding(s) of this issue into '
                                                  '#77, armed. The other findings stay here, unarmed.'})])

    def test_a_patch_response_that_is_not_the_planned_issue_stops_before_any_post(self):
        """The PATCH is the last write GitHub cannot make conditional: its response is checked before the armed
        issue is filed, so an issue armed or edited right before the PATCH, or a PATCH that did not apply,
        never yields a second issue for the same findings."""
        trigger = {'name': self.trigger}
        responses = {
            'armed right before the PATCH': (
                lambda issue, body: dict(issue, labels=issue['labels'] + [trigger]), 'armed: the trigger label'),
            'unchanged (the PATCH did not apply)': (
                lambda issue, body: self.listed, '2 finding marker(s) (1 of the moved ones), expected the 1 remaining'),
            'closed': (lambda issue, body: dict(issue, state='closed'), "state 'closed', expected open"),
            'another author': (lambda issue, body: dict(issue, user={'login': 'someone-else'}),
                               'author is not the intake account'),
            'a label removed': (lambda issue, body: dict(issue, labels=issue['labels'][:-1]), 'labels ['),
            'unreadable labels': (lambda issue, body: dict(issue, labels=issue['labels'] + [None]), 'labels unreadable'),
            'edited title': (lambda issue, body: dict(issue, title='Investigate first'), 'title sha256:'),
            'edited body': (lambda issue, body: dict(issue, body=issue['body'] + 'Note.\n'), 'body sha256:'),
            'a marker added back': (lambda issue, body: dict(issue, body=issue['body'] + f'<!-- ai-sdlc-finding: {self.otel} -->\n'),
                                    '1 of the moved ones'),
            'another issue': (lambda issue, body: dict(issue, number=NUMBER + 1), 'the response is not this issue'),
            'status 202': (lambda issue, body: (202, issue), 'status 202, expected 200'),
        }
        for name, (response, expected) in responses.items():
            with self.subTest(name):
                client = MultiGitHub({NUMBER: self.listed}, {NUMBER: self.filed}, patch={NUMBER: response})
                with self.assertRaises(issues.SplitWriteError) as caught:
                    self.apply(client)
                self.assertEqual([c[0] for c in client.calls], ['GET', 'PAGES', 'GET', 'PAGES', 'GET', 'PATCH'])
                message = str(caught.exception)
                self.assertTrue(message.startswith(f'#{NUMBER}: split stopped after the PATCH of its title and body'),
                                message)
                self.assertIn('before the armed issue was filed', message)
                self.assertIn(expected, message)
                self.assertNotIn('Split by the vulnerability intake', message)  # no issue text is echoed
                [stopped] = caught.exception.done
                self.assertEqual((stopped['number'], stopped['split'], stopped['patched'], stopped['created']),
                                 (NUMBER, False, True, None))

    def cli(self, client, existing, doc=None):
        """`issues --create` through client; returns (exit code, plan, stderr)."""
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            (tmp / 'findings.json').write_text(json.dumps(doc or self.doc))
            (tmp / 'policy.json').write_text(json.dumps(ENABLED))
            (tmp / 'project.json').write_text(json.dumps(CONTRACT))
            (tmp / 'existing.json').write_text(json.dumps(existing))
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
                                 '--output', str(tmp / 'plan.json')])
            plan = json.loads((tmp / 'plan.json').read_text()) if (tmp / 'plan.json').exists() else None
        return code or 0, plan, err.getvalue()

    def batch(self):
        """Two splits in one run: #41 (otel with vertx) and #42 (guava with a low finding the report lacks)."""
        full = advisory_document('dependabot/dependabot')
        pair = dict(full, findings=[by_name(full, 'com.google.guava:guava'), by_name(full, 'io.netty:netty-handler-proxy')])
        [second] = issues.plan(pair, [], issues.load_policy(dict(POLICY, minSeverity='low')), CONTRACT)['issues']
        doc = otel_document()
        doc['findings'].append(by_name(advisory_document('dependabot/dependabot'), 'com.google.guava:guava'))
        listed = [self.listed, as_issue(second, number=NUMBER + 1)]
        histories = {NUMBER: self.filed, NUMBER + 1: events(second['labels'] + ['team-payments'])}
        return doc, listed, histories

    def test_cli_batch_with_a_refusal_on_the_last_split(self):
        doc, listed, histories = self.batch()
        self.assertEqual([s['number'] for s in run(ENABLED, listed, doc=doc)[0]['splits']], [NUMBER, NUMBER + 1])
        histories[NUMBER + 1] = histories[NUMBER + 1] + [
            {'event': 'labeled', 'actor': {'login': 'maintainer'}, 'label': {'name': 'wontfix'}}]
        listed[1]['labels'].append({'name': 'wontfix'})
        client = MultiGitHub({i['number']: i for i in listed}, histories)
        code, plan, err = self.cli(client, listed, doc)
        self.assertEqual(code, 0, err)
        self.assertEqual([(d['number'], d['split']) for d in plan['split']], [(NUMBER, True), (NUMBER + 1, False)])
        self.assertEqual(plan['warnings'], [f'#{NUMBER + 1}: not split, a label was changed by another account'])
        posts = [c[1] for c in client.calls if c[0] == 'POST']
        self.assertEqual(posts, [f'/repos/{self.REPO}/issues', f'/repos/{self.REPO}/issues/{NUMBER}/comments'])
        self.assertEqual([c[1] for c in client.calls if c[0] == 'PATCH'], [f'/repos/{self.REPO}/issues/{NUMBER}'])

    def test_cli_stops_on_a_patch_mismatch_of_the_last_split_and_saves_the_partial_plan(self):
        doc, listed, histories = self.batch()
        armed = lambda issue, body: dict(issue, labels=issue['labels'] + [{'name': self.trigger}])
        client = MultiGitHub({i['number']: i for i in listed}, histories, patch={NUMBER + 1: armed})
        code, plan, err = self.cli(client, listed, doc)
        self.assertEqual(code, 1)
        self.assertIn(f'error: #{NUMBER + 1}: split stopped after the PATCH', err)
        self.assertNotIn('Traceback', err)
        self.assertEqual([(d['number'], d['split'], d.get('patched', False)) for d in plan['split']],
                         [(NUMBER, True, False), (NUMBER + 1, False, True)])
        self.assertEqual(plan['split'][0]['created']['number'], 77)
        self.assertIn('armed: the trigger label', plan['error'])
        # The first split filed its armed issue and comment; the stopped one filed nothing.
        self.assertEqual([c[1] for c in client.calls if c[0] == 'POST'],
                         [f'/repos/{self.REPO}/issues', f'/repos/{self.REPO}/issues/{NUMBER}/comments'])

    def trace(self, client, listed, posted=False):
        """The complete expected call trace of the batch: #41 split in full, then #42 verified and patched (and, with
        posted, its armed issue POST sent), with no further write."""
        calls = []
        for number in (NUMBER, NUMBER + 1):
            path = f'/repos/{self.REPO}/issues/{number}'
            pages = ('PAGES', f'{path}/events?per_page=100', issues.MAX_EVENT_PAGES)
            calls += [('GET', path), pages, ('GET', path), pages, ('GET', path), 'PATCH']
            if number == NUMBER:
                calls += [('POST', f'/repos/{self.REPO}/issues'), ('POST', f'{path}/comments')]
            elif posted:
                calls += [('POST', f'/repos/{self.REPO}/issues')]
        observed = [c[0] if c[0] == 'PATCH' else (c[:2] if c[0] == 'POST' else c) for c in client.calls]
        self.assertEqual(observed, calls)
        patches = [c[1] for c in client.calls if c[0] == 'PATCH']
        self.assertEqual(patches, [f'/repos/{self.REPO}/issues/{NUMBER}', f'/repos/{self.REPO}/issues/{NUMBER + 1}'])

    def assert_stopped_last(self, response, diagnostic):
        doc, listed, histories = self.batch()
        client = MultiGitHub({i['number']: i for i in listed}, histories, patch={NUMBER + 1: response})
        code, plan, err = self.cli(client, listed, doc)
        self.assertEqual(code, 1, err)
        self.assertNotIn('Traceback', err)
        self.assertIn(f'error: #{NUMBER + 1}: split stopped', err)
        self.assertIn(diagnostic, err)
        self.assertIn(diagnostic, plan['error'])
        self.assertEqual([(d['number'], d['split'], d.get('patched', False)) for d in plan['split']],
                         [(NUMBER, True, False), (NUMBER + 1, False, True)])
        self.assertEqual(plan['split'][0]['created']['number'], 77)
        self.trace(client, listed)

    def test_cli_last_split_patch_response_with_a_non_string_login(self):
        self.assert_stopped_last(lambda issue, body: dict(issue, user={'login': 123}), 'author is not the intake account')

    def test_cli_last_split_patch_response_with_a_lone_surrogate(self):
        self.assert_stopped_last(lambda issue, body: dict(issue, body=issue['body'] + '\ud800'),
                                 'body unreadable (not UTF-8 encodable)')

    def test_cli_last_split_patch_request_error(self):
        def fails(issue, body):
            raise RuntimeError('GitHub request failed')
        self.assert_stopped_last(fails, 'split stopped at the PATCH of its title and body (it may have applied)')

    def test_cli_last_split_unreadable_response_check(self):
        with mock.patch.object(issues, 'split_patch_mismatch', side_effect=[[], KeyError('state')]):
            self.assert_stopped_last(lambda issue, body: issue, 'the response could not be checked (KeyError)')

    def test_cli_last_split_read_error_before_any_write(self):
        doc, listed, histories = self.batch()
        client = MultiGitHub({i['number']: i for i in listed}, histories)
        reads = client.get_json

        def get_json(path):
            if path.endswith(f'/issues/{NUMBER + 1}'):
                client.calls.append(('GET', path))
                raise OSError('reset')
            return reads(path)
        client.get_json = get_json
        code, plan, err = self.cli(client, listed, doc)
        self.assertEqual(code, 1, err)
        self.assertIn(f'error: #{NUMBER + 1}: split stopped before any write', err)
        self.assertEqual([(d['number'], d['split'], d.get('patched', False)) for d in plan['split']],
                         [(NUMBER, True, False), (NUMBER + 1, False, False)])
        first = f'/repos/{self.REPO}/issues/{NUMBER}'
        pages = ('PAGES', f'{first}/events?per_page=100', issues.MAX_EVENT_PAGES)
        self.assertEqual([c[:2] if c[0] in ('PATCH', 'POST') else c for c in client.calls], [
            ('GET', first), pages, ('GET', first), pages, ('GET', first), ('PATCH', first),
            ('POST', f'/repos/{self.REPO}/issues'), ('POST', f'{first}/comments'),
            ('GET', f'/repos/{self.REPO}/issues/{NUMBER + 1}')])

    def lost_creation(self):
        """The batch, where the second split's armed issue is created (#78) but its response is lost."""
        doc, listed, histories = self.batch()
        client = MultiGitHub({i['number']: i for i in listed}, histories)
        posts = client.post_json

        def post_json(path, body):
            status, value = posts(path, body)
            if path.endswith('/issues') and value.get('number') == 78:
                raise TimeoutError('the read operation timed out')
            return status, value
        client.post_json = post_json
        return doc, listed, client

    def test_cli_last_split_with_a_lost_creation_response(self):
        doc, listed, client = self.lost_creation()
        code, plan, err = self.cli(client, listed, doc)
        self.assertEqual(code, 1, err)
        self.assertNotIn('Traceback', err)
        for text in (err, plan['error']):
            self.assertIn(f'#{NUMBER + 1}: split stopped after the PATCH of its title and body: the armed issue POST '
                          'was sent but its outcome is unknown. Check the repository for an issue carrying the moved '
                          'finding markers before filing one by hand', text)
            self.assertIn('TimeoutError: the read operation timed out', text)
            self.assertNotIn('before the armed issue was filed', text)
        self.assertEqual([(d['number'], d['split'], d.get('patched', False), d['created'] if d['created'] == 'unknown'
                           else d['created']['number']) for d in plan['split']],
                         [(NUMBER, True, False, 77), (NUMBER + 1, False, True, 'unknown')])
        self.trace(client, listed, posted=True)

    def test_the_next_run_finds_a_possibly_created_issue_by_its_marker(self):
        """After a lost creation response the next run lists the intake account's issues: the issue GitHub did
        create carries the moved markers, so nothing is filed twice; had it not been created, the findings would
        be filed again (test_a_failed_create_after_the_patch_is_refiled_by_the_next_run)."""
        doc, listed, client = self.lost_creation()
        self.cli(client, listed, doc)
        existing = list(client.issues.values())
        self.assertEqual(sorted(client.issues), [NUMBER, NUMBER + 1, 77, 78])
        again, _ = run(ENABLED, existing, doc=doc)
        self.assertEqual((again['issues'], again['updates'], again['splits'], again['deferred']), ([], [], [], []))
        self.assertEqual(sorted(s['reason'] for s in again['skipped']), ['already filed as #77 (open)',
                                                                         'already filed as #78 (open)'])

    def test_cli_refuses_a_single_split_with_untrusted_history(self):
        history = self.filed + [{'event': 'unlabeled', 'actor': {'login': 'maintainer'}, 'label': {'name': 'team-payments'}},
                                {'event': 'labeled', 'actor': {'login': 'maintainer'}, 'label': {'name': 'team-payments'}}]
        client = MultiGitHub({NUMBER: self.listed}, {NUMBER: history})
        code, plan, err = self.cli(client, [self.listed])
        self.assertEqual(code, 0, err)
        self.assertEqual([(d['number'], d['split']) for d in plan['split']], [(NUMBER, False)])
        self.assertEqual(plan['warnings'], [f'#{NUMBER}: not split, a label was changed by another account'])
        self.assertEqual([c[0] for c in client.calls], ['GET', 'PAGES'])

    def test_issues_create_cli_applies_the_split(self):
        client = SplitGitHub(self.listed, self.filed)
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            (tmp / 'findings.json').write_text(json.dumps(self.doc))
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
        self.assertEqual((plan['created'], plan['updated']), ([], []))
        self.assertEqual([(d['number'], d['split'], d['created']['number']) for d in plan['split']], [(NUMBER, True, 77)])
        self.assertEqual(plan['warnings'], [])
        self.assertEqual(summary['splits'], [f'#{NUMBER} -> {plan["splits"][0]["issue"]["title"]}'])


if __name__ == '__main__':
    unittest.main()
