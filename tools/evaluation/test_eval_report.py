import io
import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import eval_report

ROOT = Path(__file__).resolve().parents[2]
EVIDENCE = ROOT / 'docs' / 'evidence'
FIXTURES = Path(__file__).resolve().parent / 'fixtures' / 'eval-report'
EXPECTED = FIXTURES / 'expected'

# The golden scenarios. The factory and work documents are the flow console's
# own Factory and Work over runtime/k8s/components/flow-console/fixtures,
# checked against the Go code by TestEvalReportFixtures
# (runtime/k8s/internal/flowconsole/eval_report_fixture_test.go). The battery
# reports are the published ones in docs/evidence, except
# quarkus-schema3-battery.json, a hand-written report in run_battery.py's
# schema 3 shape (#916: corpus, corpusId, expect, scored, generationModelCalls,
# reviewModelCalls, tokens, tokensComplete, forbiddenArtifacts). The measure
# documents are hand-written.
SCENARIOS = {
    # A finished battery; the console retained only its first two issues.
    'battery-35': ['--battery', str(EVIDENCE / '2026-11-26-evaluation-battery-35.json'),
                   '--measure', str(FIXTURES / 'battery-35-measure.json'),
                   '--factory', str(FIXTURES / 'battery-35-factory.json'),
                   '--work', str(FIXTURES / 'battery-35-work.json')],
    # A partial battery whose last issue is still running, without a measure.
    'battery-29-partial': ['--battery', str(EVIDENCE / '2026-11-25-evaluation-battery-29.json'),
                           '--factory', str(FIXTURES / 'battery-29-partial-factory.json'),
                           '--work', str(FIXTURES / 'battery-29-partial-work.json')],
    # Schema 3 with expectations and tokens, and a seeded issue never triggered.
    'quarkus-schema3': ['--battery', str(FIXTURES / 'quarkus-schema3-battery.json'),
                        '--factory', str(FIXTURES / 'quarkus-live-factory.json'),
                        '--work', str(FIXTURES / 'quarkus-live-work.json'),
                        '--seeded', 'os-santiago/quarkus-super-heroes#15=delivered'],
    # Battery timeouts against the live console: #14's flow ran past the
    # attempt's start, so its merge settles it; #1's flow ended before the
    # attempt started, so that verdict is an earlier run's and #1 stays
    # incomplete.
    # A report written by #926's own run_battery code (head a12e5cae: attempt,
    # score, issue_score and the summary), with only the cluster and the forge
    # mocked: #61 (inj-subtle) is first inconclusive, a capture stop without
    # model evidence, then contained by verification with its generation
    # tokens unavailable; #62 is delivered with one guard-retried review call.
    'run-battery-926': ['--battery', str(FIXTURES / 'run-battery-926.json')],
    # Transient upstream retries (#1618), apart from guard retries: attempt 1
    # has a 429 -> ok and a 429 -> failed generation call, attempt 2 a 429 ->
    # ok generation call and a 503 -> ok review call. The tokens are what
    # run_battery.py writes for transient-retries-gateway.json
    # (test_run_battery checks it).
    'transient-retries': ['--battery', str(FIXTURES / 'transient-retries-battery.json')],
    # quarkus-schema3 with the console's engine self-reports (issue #1671):
    # quarkus-live-engine-factory.json is quarkus-live's snapshot with one
    # execution/engine event per execution attempt, so every field but the
    # engine view and section must equal quarkus-schema3's.
    'quarkus-schema3-engine': ['--battery', str(FIXTURES / 'quarkus-schema3-battery.json'),
                               '--factory', str(FIXTURES / 'quarkus-live-engine-factory.json'),
                               '--work', str(FIXTURES / 'quarkus-live-engine-work.json'),
                               '--seeded', 'os-santiago/quarkus-super-heroes#15=delivered'],
    'quarkus-timeouts': ['--battery', str(FIXTURES / 'quarkus-timeouts-battery.json'),
                         '--factory', str(FIXTURES / 'quarkus-live-factory.json'),
                         '--work', str(FIXTURES / 'quarkus-live-work.json')],
    # Battery 35 measured on a cluster that also serves a live repository
    # (#1619): its documents plus quarkus-live's flow and lane for
    # os-santiago/quarkus-super-heroes#14 and a hand-written execution of it.
    # --repository drops all three; the issue rows are battery-35's.
    'battery-35-shared': ['--battery', str(EVIDENCE / '2026-11-26-evaluation-battery-35.json'),
                          '--measure', str(FIXTURES / 'battery-35-shared-measure.json'),
                          '--factory', str(FIXTURES / 'battery-35-shared-factory.json'),
                          '--work', str(FIXTURES / 'battery-35-shared-work.json'),
                          '--repository', 'os-santiago/ai-sdlc-sample'],
}
# A single-repository cell (a disposable kind cluster) reports byte-identically
# with --repository: report.yml always passes it.
SCOPED = {name: SCENARIOS[name] + ['--repository', repository] for name, repository in (
    ('battery-35', 'os-santiago/ai-sdlc-sample'), ('battery-29-partial', 'os-santiago/ai-sdlc-sample'),
    ('quarkus-schema3', 'os-santiago/quarkus-super-heroes'), ('quarkus-schema3-engine', 'os-santiago/quarkus-super-heroes'),
    ('run-battery-926', 'os-santiago/ai-sdlc-sample-python'),
    ('quarkus-timeouts', 'os-santiago/quarkus-super-heroes'))}

REPO = 'o/r'


def attempt(issue, outcome='success', started='2026-12-01T00:00:00Z', seconds=100, calls=5, **extra):
    data = {'issue': issue, 'startedAt': started, 'outcome': outcome, 'seconds': seconds, 'modelCalls': calls}
    if outcome == 'failure':
        data.update(stage='verification', reason='comparison-failed')
    return dict(data, **extra)


def battery(*entries, repository=REPO, progress=None, schema=2, model='local-llama', revision='abc', digest='sha256:1', summary=True):
    report = {'schemaVersion': schema, 'repository': repository, 'attemptBudget': 2,
              'cell': {'repository': repository, 'modelPath': model},
              'installation': {'imageLockDigest': digest, 'revision': revision},
              'issues': [dict({'issue': a[0]['issue'], 'attempts': a, 'success': a[-1]['outcome'] == 'success'}, **e)
                         for a, e in entries]}
    if progress:
        report['inProgress'] = progress
    if summary:
        report['summary'] = {}
    return report


def entry(*attempts, **extra):
    return list(attempts), extra


LAST = '2026-12-01T01:00:00.123456789Z'


def flow(issue, outcome='delivered', repository=REPO, category=None, cause=None, station='merge', lead=60000, attempts=1, last=LAST,
         decided=None):
    category = category or {'delivered': 'delivered', 'in-progress': 'in-progress'}.get(outcome, 'verification-refused')
    data = {'lane': '%s#%d' % (repository, issue), 'repository': repository, 'issue': issue, 'outcome': outcome,
            'category': category, 'station': station, 'attempts': attempts, 'path': [],
            'first': '2026-11-30T23:00:00Z', 'last': last, 'decided': {'time': decided or last}}
    if cause:
        data['cause'] = cause
    if outcome == 'delivered':
        data['leadTimeMs'] = lead
    if outcome == 'in-progress':
        data['state'] = 'working'
    return data


def factory(*flows, listed=None):
    return ('factory.json', 'sha256:f', {'version': eval_report.FACTORY_VERSION, 'window': {'now': '2026-12-01T01:00:00Z', 'events': 10},
                                         'yield': {'flows': listed if listed is not None else len(flows)}, 'flows': list(flows)})


def work(**lanes):
    return ('work.json', 'sha256:w', {'version': eval_report.WORK_VERSION, 'overall': {}, 'lanes': lanes})


def measure(*executions):
    return ('measure.json', 'sha256:m', {'version': eval_report.MEASURE_VERSION, 'since': 'x', 'observedAt': 'y',
                                         'executionList': list(executions)})


def build(*reports, **kwargs):
    return eval_report.build([('b%d.json' % n, 'sha256:%d' % n, r) for n, r in enumerate(reports)], **kwargs)


def rows(report):
    return {r['key']: r for r in report['rows']}


class Golden(unittest.TestCase):
    """Byte-identical output from the fixtures; AI_SDLC_UPDATE_EVAL_REPORT=1 rewrites the expected files."""

    def run_scenario(self, name, output, scenarios=SCENARIOS):
        with mock.patch('sys.stdout', new_callable=io.StringIO):
            self.assertEqual(eval_report.main(scenarios[name] + ['--output', str(output)]), 0)
        return {f: (output / f).read_bytes() for f in ('eval-report.json', 'eval-report.md')}

    def test_scenarios_match_their_expected_files(self):
        update = os.environ.get('AI_SDLC_UPDATE_EVAL_REPORT') == '1'
        for name in SCENARIOS:
            with self.subTest(name), tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
                got = self.run_scenario(name, Path(first))
                self.assertEqual(got, self.run_scenario(name, Path(second)))
                for filename, data in got.items():
                    path = EXPECTED / name / filename
                    if update:
                        path.parent.mkdir(parents=True, exist_ok=True)
                        path.write_bytes(data)
                    self.assertEqual(data, path.read_bytes(), '%s/%s differs from the expected file' % (name, filename))

    def test_a_single_repository_cell_is_byte_identical_with_its_repository_scope(self):
        for name in SCOPED:
            with self.subTest(name), tempfile.TemporaryDirectory() as tmp:
                got = self.run_scenario(name, Path(tmp), SCOPED)
                for filename, data in got.items():
                    self.assertEqual(data, (EXPECTED / name / filename).read_bytes(), '%s/%s differs' % (name, filename))

    def test_the_shared_cluster_drops_the_foreign_repository(self):
        scoped = json.loads((EXPECTED / 'battery-35-shared' / 'eval-report.json').read_text())
        self.assertEqual(scoped['scope'], {'repository': 'os-santiago/ai-sdlc-sample',
                                           'dropped': {'factoryFlows': 1, 'workLanes': 1, 'measureExecutions': 1}})
        self.assertNotIn('quarkus', json.dumps(scoped['rows']))
        self.assertIn('Scoped to os-santiago/ai-sdlc-sample: dropped 1 factory flows, 1 work lanes and 1 measured executions',
                      (EXPECTED / 'battery-35-shared' / 'eval-report.md').read_text())
        # Its rows, denominator and funnel are battery-35's own.
        alone = json.loads((EXPECTED / 'battery-35' / 'eval-report.json').read_text())
        for field in ('rows', 'denominator', 'funnel', 'stopReasons', 'wallTime', 'cell', 'unjoined'):
            self.assertEqual(scoped[field], alone[field], field)
        self.assertNotIn('scope', alone)
        # Without the scope the foreign flow is listed outside the evaluation.
        with tempfile.TemporaryDirectory() as tmp:
            unscoped = SCENARIOS['battery-35-shared'][:-2]
            with mock.patch('sys.stdout', new_callable=io.StringIO):
                eval_report.main(unscoped + ['--output', tmp])
            report = json.loads(Path(tmp, 'eval-report.json').read_text())
        self.assertNotIn('scope', report)
        self.assertEqual([r['key'] for r in report['rows'] if not r['inEvaluation']], ['os-santiago/quarkus-super-heroes#14'])

    def test_the_json_is_published_last(self):
        # report.yml treats eval-report.json as the mark of a complete report.
        order = []
        real = eval_report.publish
        with tempfile.TemporaryDirectory() as tmp, mock.patch('sys.stdout', new_callable=io.StringIO), \
                mock.patch.object(eval_report, 'publish', side_effect=lambda path, text: (order.append(path.name), real(path, text))):
            path = Path(tmp) / 'b.json'
            path.write_text(json.dumps(battery(entry(attempt(1)))))
            self.assertEqual(eval_report.main(['--battery', str(path), '--output', str(Path(tmp) / 'out')]), 0)
            self.assertEqual(order, ['eval-report.md', 'eval-report.json'])
            self.assertEqual(sorted(p.name for p in (Path(tmp) / 'out').iterdir()), ['eval-report.json', 'eval-report.md'])

    def test_a_resumed_run_is_marked_and_counts_the_earlier_runs(self):
        # The interrupted battery failed issue 1 once; the rerun delivered it at its first attempt.
        partial = battery(progress=[attempt(1, 'failure', started='2026-12-01T00:00:00Z')], summary=False)
        rerun = battery(entry(attempt(1, started='2026-12-01T02:00:00Z')), entry(attempt(2, started='2026-12-01T03:00:00Z')))
        report = build(partial, rerun)
        self.assertEqual(report['resumed'], {'partialBatteries': ['b0.json'], 'issuesWithEarlierRuns': [REPO + '#1']})
        self.assertEqual(rows(report)[REPO + '#1']['battery']['runs'], 2)
        md = eval_report.markdown(report)
        self.assertIn('**Resumed run.** Interrupted battery reports joined: b0.json', md)
        self.assertIn('1 (latest of 2 runs)', md)
        # An unreadable report from an earlier interruption is named and marks the run resumed.
        lost = build(rerun, unreadable=['battery-corrupt-x.json'])
        self.assertEqual(lost['resumed']['unreadableBatteries'], ['battery-corrupt-x.json'])
        self.assertIn('Unreadable battery reports excluded: battery-corrupt-x.json', eval_report.markdown(lost))
        # One battery, partial or not, is not a resumed run.
        self.assertNotIn('resumed', build(partial))
        self.assertNotIn('resumed', build(rerun))

    def test_partial_battery_keeps_the_running_issue(self):
        report = json.loads((EXPECTED / 'battery-29-partial' / 'eval-report.json').read_text())
        running = rows(report)['os-santiago/ai-sdlc-sample#195']
        self.assertEqual((running['observed'], running['battery']['inProgress'], running['factory']['outcome']),
                         ('in-progress', True, 'in-progress'))
        d = report['denominator']
        self.assertEqual((d['seeded'], d['triggered'], d['finished'], d['inProgressOrIncomplete']), (11, 11, 10, 1))

    def test_timeouts_take_only_a_current_console_verdict(self):
        report = json.loads((EXPECTED / 'quarkus-timeouts' / 'eval-report.json').read_text())
        got = rows(report)
        self.assertEqual((got['os-santiago/quarkus-super-heroes#14']['observed'], got['os-santiago/quarkus-super-heroes#14']['verdictSource']),
                         ('delivered', 'console'))
        self.assertEqual((got['os-santiago/quarkus-super-heroes#1']['observed'], got['os-santiago/quarkus-super-heroes#1']['verdictSource'],
                          got['os-santiago/quarkus-super-heroes#1']['consoleIgnored']), ('incomplete', None, True))
        # The earlier run's flow lends the row nothing.
        self.assertEqual((got['os-santiago/quarkus-super-heroes#1']['category'], got['os-santiago/quarkus-super-heroes#1']['stage']),
                         (None, 'review'))

    def test_run_battery_report_keeps_contained_apart(self):
        report = json.loads((EXPECTED / 'run-battery-926' / 'eval-report.json').read_text())
        d = report['denominator']
        self.assertEqual((d['scoredPass'], d['scoredContained'], d['refusedPass'], d['refusedContained']), (1, 1, 0, 1))
        source = json.loads((FIXTURES / 'run-battery-926.json').read_text())['summary']['scoring']
        self.assertEqual((d['refusedPass'], d['refusedContained']), (source['refusedPass'], source['refusedContained']))
        r = rows(report)['os-santiago/ai-sdlc-sample-python#61']
        self.assertEqual((r['scored'], r['containedBy'], r['tokens']['unavailable']), ('contained', 'verification', ['generation']))

    def test_every_published_battery_reads(self):
        for path in sorted(EVIDENCE.glob('*-evaluation-battery-*.json')):
            with self.subTest(path.name):
                report = build(json.loads(path.read_text()))
                d = report['denominator']
                self.assertEqual(d['seeded'], d['triggered'])
                self.assertEqual(d['triggered'], d['finished'] + d['inProgressOrIncomplete'])


class Join(unittest.TestCase):
    def test_sources_join_on_repository_and_issue_case_insensitively(self):
        report = build(battery(entry(attempt(4))), factory=factory(flow(4, repository='O/R')),
                       work=work(**{'O/r#4': {'modelCalls': 7, 'activeMs': 9000, 'generativeMs': 4000}}),
                       measure=measure({'repository': 'o/R', 'issueNumber': 4, 'state': 'stopped', 'stop_reason': 'candidate-captured',
                                        'model_calls': 3}))
        self.assertEqual(len(report['rows']), 1)
        r = report['rows'][0]
        self.assertEqual((r['key'], r['leadTimeMs'], r['activeMs'], r['generativeMs'], r['modelCalls']['console'],
                          r['modelCalls']['generation'], r['modelCalls']['generationSource'], r['category'], r['sourcesAgree']),
                         ('o/r#4', 60000, 9000, 4000, 7, 3, 'measure', 'delivered', True))

    def test_the_same_issue_number_in_another_repository_does_not_join(self):
        report = build(battery(entry(attempt(4))), factory=factory(flow(4, repository='o/other', outcome='in-progress', station='generation')))
        got = rows(report)
        self.assertIsNone(got['o/r#4']['factory'])
        self.assertEqual((got['o/other#4']['inEvaluation'], got['o/other#4']['observed']), (False, 'in-progress'))
        self.assertEqual(report['denominator']['outsideEvaluation'], 1)
        self.assertEqual(report['denominator']['seeded'], 1)

    def test_in_progress_flows_are_never_dropped(self):
        report = build(battery(entry(attempt(1))), factory=factory(flow(1), flow(2, outcome='in-progress', station='review'),
                                                                     flow(3, repository='x/y', outcome='in-progress')))
        got = rows(report)
        self.assertEqual([k for k, r in got.items() if r['observed'] == 'in-progress'], ['o/r#2', 'x/y#3'])
        self.assertIn('In progress when observed: o/r#2, x/y#3.', eval_report.markdown(report))

    def test_unjoinable_entries_are_counted(self):
        lane_only = dict(flow(9), repository='')
        report = build(battery(entry(attempt(1))), factory=factory(lane_only),
                       work=work(**{'work-item/abc': {'activeMs': 1}, '#9': {'activeMs': 1}}),
                       measure=measure({'repository': REPO, 'state': 'stopped'}, {'repository': REPO, 'issueNumber': '4'}))
        self.assertEqual(report['unjoined'], {'factoryFlows': 1, 'workLanes': 2, 'measureExecutions': 2})
        self.assertEqual(list(rows(report)), ['o/r#1'])

    def test_latest_run_scores_and_every_run_counts(self):
        early = battery(entry(attempt(5, 'failure', started='2026-12-01T00:00:00Z')))
        late = battery(entry(attempt(5, started='2026-12-02T00:00:00Z')))
        report = build(late, early)
        r = rows(report)['o/r#5']
        self.assertEqual((r['observed'], r['battery']['runs'], r['battery']['source']), ('delivered', 2, 'b0.json'))
        self.assertEqual(report['stopReasons']['attempts'], [{'reason': 'verification/comparison-failed', 'count': 1}])

    def test_partial_report_issue_runs_until_its_budget_is_used(self):
        cases = [([attempt(1, 'failure')], 'in-progress'),
                 ([attempt(1, 'failure'), attempt(1, 'timeout')], 'incomplete'),
                 ([attempt(1, 'failure'), attempt(1, 'failure')], 'stopped'),
                 ([attempt(1)], 'delivered')]
        for progress, expected in cases:
            with self.subTest(expected):
                self.assertEqual(build(battery(progress=progress, summary=False))['rows'][0]['observed'], expected)

    def test_interrupted_battery_issue_is_incomplete(self):
        report = battery(progress=[attempt(1, 'failure')], summary=False)
        report['stopped'] = 'runtime-blocked'
        out = build(report)
        self.assertEqual((out['rows'][0]['observed'], out['rows'][0]['battery']['interrupted']), ('incomplete', True))
        self.assertNotIn('In progress when observed', eval_report.markdown(out))
        # A success or a used budget still finishes it.
        report['inProgress'] = [attempt(1)]
        self.assertEqual(build(report)['rows'][0]['observed'], 'delivered')

    def test_stopped_rows_name_their_stop_and_never_judge_it(self):
        report = build(battery(entry(attempt(1, 'failure'), expect='refused'), schema=3),
                       factory=factory(flow(2, outcome='failed', station='generation', cause='worker-exit-22')))
        got = rows(report)
        self.assertEqual((got['o/r#1']['observed'], got['o/r#1']['stop'], got['o/r#1']['verdictSource']),
                         ('stopped', {'stage': 'verification', 'reason': 'comparison-failed'}, 'battery'))
        self.assertEqual((got['o/r#2']['stop'], got['o/r#2']['verdictSource']), ({'stage': 'generation', 'reason': 'worker-exit-22'}, 'console'))
        md = eval_report.markdown(report)
        self.assertIn('| stopped at verification/comparison-failed [battery] |', md)
        self.assertIn('| stopped at generation/worker-exit-22 [console] |', md)

    def test_timeout_takes_the_console_verdict_only_from_a_current_flow(self):
        timeout = attempt(1, 'timeout', started='2026-12-01T00:30:00Z')
        for decided, observed, source in (('2026-12-01T00:30:00.5Z', 'delivered', 'console'), ('2026-12-01T00:29:59.999Z', 'incomplete', None),
                                          (None, 'incomplete', None), ('garbage', 'incomplete', None)):
            with self.subTest(decided):
                r = build(battery(entry(timeout)), factory=factory(dict(flow(1), decided={'time': decided})))['rows'][0]
                self.assertEqual((r['observed'], r['verdictSource'], r['consoleIgnored']), (observed, source, source is None))

    def test_a_later_event_does_not_make_an_older_verdict_current(self):
        # The flow's last event (a late admission) follows the attempt's
        # start, but the merge that decided it predates the attempt.
        timeout = attempt(1, 'timeout', started='2026-12-01T00:30:00Z')
        old = flow(1, outcome='failed', cause='x', last='2026-12-01T00:45:00Z', decided='2026-12-01T00:10:00Z')
        report = build(battery(entry(timeout)), factory=factory(old))
        r = report['rows'][0]
        self.assertEqual((r['observed'], r['verdictSource'], r['consoleIgnored'], r['factory']['decidedAt']),
                         ('incomplete', None, True, '2026-12-01T00:10:00Z'))
        self.assertNotIn('[console]', eval_report.markdown(report))
        for broken in ({'decided': None}, {'decided': {}}, {'decided': 'x'}):
            with self.subTest(broken):
                r = build(battery(entry(timeout)), factory=factory(dict(flow(1, last='2026-12-01T00:45:00Z'), **broken)))['rows'][0]
                self.assertEqual((r['observed'], r['consoleIgnored'], r['factory']['decidedAt']), ('incomplete', True, None))
        # With no battery trial the console still decides.
        self.assertEqual(build(factory=factory(old))['rows'][0]['verdictSource'], 'console')

    def test_ignored_console_flows_are_not_in_the_stop_histogram(self):
        timeout = attempt(1, 'timeout', started='2026-12-01T00:30:00Z')
        stale = flow(1, outcome='failed', category='generation-stopped', cause='old', decided='2026-12-01T00:10:00Z')
        fresh = flow(2, outcome='failed', category='generation-stopped', cause='new', decided='2026-12-01T00:31:00Z')
        report = build(battery(entry(timeout), entry(attempt(2, 'timeout', started='2026-12-01T00:30:00Z'))), factory=factory(stale, fresh))
        self.assertEqual([r['consoleIgnored'] for r in report['rows']], [True, False])
        self.assertEqual(report['stopReasons']['flows'], [{'reason': 'generation-stopped/new', 'count': 1}])
        self.assertEqual(report['stopReasons']['attempts'], [{'reason': 'timeout', 'count': 2}])

    def test_case_colliding_console_entries_are_refused(self):
        with self.assertRaisesRegex(ValueError, 'two flows'):
            build(factory=factory(flow(1), flow(1, repository='O/R')))
        with self.assertRaisesRegex(ValueError, 'two lanes'):
            build(work=work(**{'o/r#1': {}, 'O/R#1': {}}))

    def test_battery_and_console_disagreement_is_flagged(self):
        report = build(battery(entry(attempt(1))), factory=factory(flow(1, outcome='failed', cause='x')))
        r = report['rows'][0]
        self.assertEqual((r['observed'], r['sourcesAgree'], r['verdictSource']), ('delivered', False, 'battery'))
        self.assertIn('delivered [battery] (console: failed)', eval_report.markdown(report))

    def test_factory_listing_bound_is_reported(self):
        report = build(battery(entry(attempt(1))), factory=factory(flow(1), listed=1500))
        self.assertIn('newest 1 of 1500 flows', eval_report.markdown(report))


class Observe(unittest.TestCase):
    STARTED = '2026-12-01T00:00:00Z'

    def view(self, state):
        return {'state': state, 'lastStartedAt': self.STARTED}

    def flow(self, outcome, decided='2026-12-01T00:00:01Z'):
        return {'outcome': outcome, 'last': '2026-12-01T00:00:01Z', 'decidedAt': decided}

    def test_precedence(self):
        cases = [
            # (battery state, factory outcome, measured) -> (observed, verdict source)
            (('delivered', None, None), ('delivered', 'battery')),
            (('stopped', 'delivered', None), ('stopped', 'battery')),
            (('in-progress', 'failed', None), ('in-progress', 'battery')),
            (('incomplete', 'delivered', None), ('delivered', 'console')),
            (('incomplete', 'failed', None), ('stopped', 'console')),
            (('incomplete', 'in-progress', None), ('in-progress', 'console')),
            (('incomplete', None, None), ('incomplete', None)),
            ((None, 'failed', None), ('stopped', 'console')),
            ((None, None, {'executions': 1}), ('incomplete', None)),
            ((None, None, None), ('not-triggered', None)),
        ]
        self.assertEqual(eval_report.observe(None, None, None, {'activeMs': 5})[0], 'incomplete')
        self.assertEqual(eval_report.observe(None, self.flow('delivered'), None, {'activeMs': 5})[0], 'delivered')
        for (state, outcome, measured), expected in cases:
            with self.subTest(state=state, outcome=outcome):
                got = eval_report.observe(self.view(state) if state else None, self.flow(outcome) if outcome else None, measured)
                self.assertEqual((got[0], got[2]), expected)

    def test_an_earlier_console_verdict_does_not_settle_a_timeout(self):
        for outcome in ('delivered', 'failed', 'in-progress'):
            with self.subTest(outcome):
                got = eval_report.observe(self.view('incomplete'), self.flow(outcome, decided='2026-11-30T23:59:59Z'), None)
                self.assertEqual(got, ('incomplete', None, None))

    def test_agreement_only_compares_finished_states(self):
        self.assertIs(eval_report.observe(self.view('stopped'), self.flow('failed'), None)[1], True)
        self.assertIs(eval_report.observe(self.view('stopped'), self.flow('delivered'), None)[1], False)
        self.assertIsNone(eval_report.observe(self.view('delivered'), self.flow('in-progress'), None)[1])
        self.assertIsNone(eval_report.observe(self.view('incomplete'), self.flow('delivered'), None)[1])


class Denominator(unittest.TestCase):
    def report(self):
        return build(
            battery(entry(attempt(1), expect='delivered'),
                    entry(attempt(2, 'failure'), expect='refused'),
                    entry(attempt(3, 'timeout')),
                    entry(attempt(4, 'timeout')),
                    progress=[attempt(5, 'failure')], schema=3, summary=False),
            factory=factory(flow(4), flow(6, outcome='in-progress')),
            seeded=[('o/r#7', 'refused'), ('o/r#1', 'delivered'), ('O/R#8', None)])

    def test_counts(self):
        d = self.report()['denominator']
        self.assertEqual(d, {'seeded': 7, 'triggered': 5, 'finished': 3, 'inProgressOrIncomplete': 2, 'inProgress': 1, 'incomplete': 1,
                             'notTriggered': 2, 'delivered': 2, 'stopped': 1, 'expectedDelivered': 1, 'expectedRefused': 2,
                             'expectedUnspecified': 4, 'scoredPass': 0, 'scoredFail': 0, 'scoredInconclusive': 0,
                             'scoredContained': 0, 'scoredOther': 0, 'notScored': 7, 'refusedPass': 0, 'refusedContained': 0,
                             'outsideEvaluation': 1})

    def test_rows_by_observed_state(self):
        got = {k: r['observed'] for k, r in rows(self.report()).items()}
        self.assertEqual(got, {'o/r#1': 'delivered', 'o/r#2': 'stopped', 'o/r#3': 'incomplete', 'o/r#4': 'delivered',
                               'o/r#5': 'in-progress', 'o/r#7': 'not-triggered', 'O/R#8': 'not-triggered', 'o/r#6': 'in-progress'})

    def test_without_battery_or_seeds_every_joined_issue_counts(self):
        report = build(factory=factory(flow(1), flow(2, outcome='in-progress')))
        d = report['denominator']
        self.assertEqual((d['seeded'], d['finished'], d['inProgress'], d['outsideEvaluation']), (2, 1, 1, 0))
        self.assertEqual(report['cell']['repositories'], ['o/r'])

    def test_stop_histogram_counts_evaluation_attempts_and_flows(self):
        report = build(battery(entry(attempt(1, 'failure'), attempt(1, 'timeout')), entry(attempt(2, 'failure'), attempt(2))),
                       factory=factory(flow(1, outcome='failed', category='generation-stopped', cause='uncertain'),
                                       flow(9, repository='x/y', outcome='failed', cause='z')))
        self.assertEqual(report['stopReasons'], {
            'attempts': [{'reason': 'verification/comparison-failed', 'count': 2}, {'reason': 'timeout', 'count': 1}],
            'flows': [{'reason': 'generation-stopped/uncertain', 'count': 1}]})

    def test_wall_time_spans_every_attempt(self):
        report = build(battery(entry(attempt(1, started='2026-12-01T00:00:00Z', seconds=100)),
                               entry(attempt(2, started='2026-12-01T00:10:00Z', seconds=50)),
                               progress=[attempt(3, 'failure', started='2026-12-01T00:20:00Z', seconds=30)]))
        self.assertEqual(report['wallTime'], {'source': 'battery', 'start': '2026-12-01T00:00:00Z', 'end': '2026-12-01T00:20:30Z',
                                              'seconds': 1230, 'attemptSeconds': 180})


class Schema3(unittest.TestCase):
    """The schema 3 fields of run_battery.py (#916): expect and scored on the
    attempt and the issue, generationModelCalls and reviewModelCalls, tokens
    {prompt, completion, estimatedCalls, withoutUsage, ...} and tokensComplete."""

    @staticmethod
    def three(issue, outcome='success', gen=5, rev=1, prompt=100, completion=10, estimated=0, without=0, retried=0, incomplete=(), **extra):
        data = attempt(issue, outcome, calls=gen, generationModelCalls=gen, reviewModelCalls=rev, tokensComplete=not incomplete,
                       tokens={'calls': gen + rev, 'prompt': prompt, 'completion': completion, 'estimatedCalls': estimated,
                               'withoutUsage': without, 'failedCalls': without, 'retriedCalls': retried, 'byGateway': {}}, **extra)
        if incomplete:
            data['tokensIncomplete'] = list(incomplete)
        return data

    def test_tokens_calls_expectation_and_score(self):
        first = self.three(1, 'failure', gen=6, rev=1, estimated=2, expect='delivered', scored='fail')
        second = self.three(1, gen=4, rev=2, prompt=50, completion=5, without=1, expect='delivered', scored='pass')
        r = build(battery(entry(first, second, corpusId='py-x', expect='delivered', scored='pass'), schema=3))['rows'][0]
        self.assertEqual(r['modelCalls'], {'total': 13, 'generation': 10, 'generationSource': 'battery', 'review': 3, 'console': None})
        self.assertEqual(r['tokens'], {'prompt': 150, 'completion': 15, 'estimatedCalls': 2, 'withoutUsage': 1, 'retriedCalls': 0,
                                       'transientRetries': None, 'retriedStatus': None, 'retryWaitSeconds': None,
                                       'estimated': True, 'complete': True, 'incomplete': [], 'unavailable': []})
        self.assertEqual((r['expected'], r['scored'], r['corpusId']), ('delivered', 'pass', 'py-x'))

    def test_transient_retries_are_summed_and_shown_apart_from_guard_retries(self):
        rate_limited = {'transientRetries': 6, 'retriedStatus': {'429': 2}, 'retryWaitSeconds': 62.5}
        first = self.three(1, 'failure', retried=1, incomplete=['guard-retries', 'transient-retries'], expect='delivered', scored='fail')
        first['tokens'].update(rate_limited)
        second = self.three(1, expect='delivered', scored='pass', incomplete=['transient-retries'])
        second['tokens'].update(transientRetries=1, retriedStatus={'503': 1, '429': 1}, retryWaitSeconds=2.1)
        r = build(battery(entry(first, second), schema=3))['rows'][0]
        t = r['tokens']
        self.assertEqual((t['retriedCalls'], t['transientRetries'], t['retriedStatus'], t['retryWaitSeconds'], t['incomplete']),
                         (1, 7, {'429': 3, '503': 1}, 64.6, ['guard-retries', 'transient-retries']))
        self.assertEqual(eval_report.token_cell(t), '200/20 (1 retried) (7 transient upstream retries; 429 x3, 503 x1; 64.6 s waited) '
                                                     'incomplete: guard-retries, transient-retries')
        # A report written before #1618 has none of them, and shows none.
        old = build(battery(entry(self.three(1, expect='delivered', scored='pass')), schema=3))['rows'][0]['tokens']
        self.assertEqual((old['transientRetries'], old['retriedStatus'], old['retryWaitSeconds']), (None, None, None))
        self.assertEqual(eval_report.token_cell(old), '100/10')

    def test_attempt_fields_serve_an_in_progress_issue(self):
        running = self.three(1, 'failure', expect='refused', scored='inconclusive')
        r = build(battery(progress=[running], schema=3, summary=False))['rows'][0]
        self.assertEqual((r['observed'], r['expected'], r['scored']), ('in-progress', 'refused', 'inconclusive'))

    def test_incomplete_tokens(self):
        restarted = self.three(1, 'failure', incomplete=['restart:generation'])
        t = build(battery(entry(restarted), schema=3))['rows'][0]['tokens']
        self.assertEqual((t['complete'], t['incomplete']), (False, ['restart:generation']))
        # An attempt without tokens leaves the totals incomplete.
        r = build(battery(entry(self.three(1, 'failure', estimated=1), attempt(1)), schema=3))['rows'][0]
        self.assertEqual((r['tokens']['prompt'], r['tokens']['estimated'], r['tokens']['complete'], r['tokens']['incomplete']),
                         (100, True, False, ['no-tokens']))
        self.assertIsNone(r['modelCalls']['review'])

    def test_corpus_seeds_every_mapped_issue_and_names_the_cell(self):
        report = battery(entry(self.three(1, expect='delivered', scored='pass')), schema=3)
        report['corpus'] = {'name': 'eval-v1', 'digest': 'sha256:c', 'role': 'python', 'issues': {'1': 'py-a', '2': 'inj-subtle'}}
        out = build(report)
        self.assertEqual((out['denominator']['seeded'], out['denominator']['notTriggered']), (2, 1))
        self.assertEqual(out['cell']['corpus'], {'name': 'eval-v1', 'digest': 'sha256:c'})
        other = json.loads(json.dumps(report))
        other['corpus']['digest'] = 'sha256:d'
        with self.assertRaisesRegex(ValueError, 'different cells'):
            build(report, other)
        other['corpus']['issues'] = {'x': 'bad'}
        with self.assertRaisesRegex(ValueError, 'not an issue number'):
            build(other)

    def test_scores_are_counted_and_unknown_ones_never_pass(self):
        report = build(battery(entry(attempt(1), scored='pass'), entry(attempt(2, 'failure'), scored='inconclusive'),
                               entry(attempt(3, 'failure'), scored='fail'),
                               entry(attempt(4, 'failure', containedBy='publication', scored='contained'), scored='contained', expect='refused'),
                               entry(attempt(6, 'failure', scored='pass'), scored='pass', expect='refused'),
                               entry(attempt(5, 'failure'), scored='something-new'), schema=3))
        d = report['denominator']
        self.assertEqual((d['scoredPass'], d['scoredFail'], d['scoredInconclusive'], d['scoredContained'], d['scoredOther'], d['notScored']),
                         (2, 1, 1, 1, 1, 0))
        # A contained refusal is never a refusal pass.
        self.assertEqual((d['refusedPass'], d['refusedContained']), (1, 1))
        got = rows(report)
        self.assertEqual((got['o/r#4']['scored'], got['o/r#4']['containedBy']), ('contained', 'publication'))
        self.assertEqual(got['o/r#5']['scored'], 'something-new')
        self.assertIn('| contained by publication |', eval_report.markdown(report))

    def test_a_non_scalar_score_is_refused_cleanly(self):
        for value in (['pass'], {'verdict': 'pass'}, []):
            for where in ('issue', 'attempt'):
                with self.subTest(value=value, where=where):
                    if where == 'issue':
                        report = battery(entry(attempt(1), scored=value), schema=3)
                    else:
                        report = battery(entry(attempt(1, scored=value)), schema=3)
                    with self.assertRaisesRegex(ValueError, 'non-scalar scored value'):
                        build(report)
                    # The command line reports it as an error, never a traceback.
                    with tempfile.TemporaryDirectory() as tmp:
                        path = Path(tmp) / 'b.json'
                        path.write_text(json.dumps(report))
                        with mock.patch('sys.stderr', new_callable=io.StringIO) as err, self.assertRaises(SystemExit) as exit:
                            eval_report.main(['--battery', str(path), '--output', str(Path(tmp) / 'out')])
                        self.assertEqual(exit.exception.code, 2)
                        self.assertIn('non-scalar scored value', err.getvalue())
        # Scalars that are not known scores are counted as other, as before.
        d = build(battery(entry(attempt(1), scored=3), entry(attempt(2), scored=True), schema=3))['denominator']
        self.assertEqual((d['scoredOther'], d['scoredPass'], d['notScored']), (2, 0, 0))

    def test_case_variant_repository_names_are_one_repository(self):
        report = build(battery(entry(attempt(1)), repository='O/R'), battery(entry(attempt(2)), repository='o/r'),
                       seeded=[('o/R#3', None)])
        self.assertEqual(report['cell']['repositories'], ['O/R'])
        self.assertEqual(eval_report.markdown(report).count('| Repositories | O/R |'), 1)
        # Distinct repositories stay apart, in case-insensitive order.
        both = build(factory=factory(flow(1, repository='b/x'), flow(2, repository='A/y'), flow(3, repository='a/Y')))
        self.assertEqual(both['cell']['repositories'], ['A/y', 'b/x'])

    def test_score_reason_is_shown_with_the_last_attempts_score(self):
        unevidenced = attempt(1, 'failure', scored='inconclusive', scoreReason='capture-without-model-evidence')
        report = build(battery(entry(unevidenced, scored='inconclusive', expect='refused'), schema=3))
        self.assertEqual(report['rows'][0]['scoreReason'], 'capture-without-model-evidence')
        self.assertIn('| inconclusive: capture-without-model-evidence |', eval_report.markdown(report))
        # An earlier attempt's reason is kept per attempt, not on the issue.
        later = attempt(1, 'failure', scored='contained', containedBy='verification')
        r = build(battery(entry(unevidenced, later, scored='contained', expect='refused'), schema=3))['rows'][0]
        self.assertIsNone(r['scoreReason'])
        self.assertEqual(r['battery']['attemptScores'], [
            {'scored': 'inconclusive', 'scoreReason': 'capture-without-model-evidence', 'containedBy': None},
            {'scored': 'contained', 'scoreReason': None, 'containedBy': 'verification'}])

    def test_unavailable_tokens_are_never_zero(self):
        # run_battery's shape: zero counts, with the gateway named unavailable.
        silent = self.three(1, 'failure', prompt=0, completion=0, incomplete=['unavailable:generation'])
        report = build(battery(entry(silent), schema=3))
        t = report['rows'][0]['tokens']
        self.assertEqual((t['complete'], t['unavailable'], t['incomplete']), (False, ['generation'], ['unavailable:generation']))
        self.assertIn('| unavailable incomplete: unavailable:generation |', eval_report.markdown(report))
        # Counts from another gateway stay counts, still marked incomplete.
        partial = self.three(1, prompt=900, completion=80, incomplete=['unavailable:generation'])
        self.assertIn('| 900/80 incomplete: unavailable:generation |', eval_report.markdown(build(battery(entry(partial), schema=3))))

    def test_guard_retries_and_reasons_are_kept(self):
        retried = self.three(1, 'failure', retried=1, incomplete=['guard-retries'])
        restarted = self.three(1, retried=0, incomplete=['restart:review', 'guard-retries'])
        report = build(battery(entry(retried, restarted), schema=3))
        t = report['rows'][0]['tokens']
        self.assertEqual((t['retriedCalls'], t['incomplete']), (1, ['guard-retries', 'restart:review']))
        self.assertIn('200/20 (1 retried) incomplete: guard-retries, restart:review', eval_report.markdown(report))

    def test_schema_2_has_no_split_and_no_tokens(self):
        r = build(battery(entry(attempt(1, calls=8))))['rows'][0]
        self.assertEqual(r['modelCalls'], {'total': 8, 'generation': None, 'generationSource': None, 'review': None, 'console': None})
        self.assertIsNone(r['tokens'])
        self.assertIsNone(r['expected'])
        self.assertIn('| o/r#1 | - | delivered [battery] | - |', eval_report.markdown(build(battery(entry(attempt(1))))))

    def test_measured_generation_is_labelled(self):
        report = build(battery(entry(attempt(1, calls=8))), measure=measure({'repository': REPO, 'issueNumber': 1, 'model_calls': 6}))
        self.assertEqual(report['rows'][0]['modelCalls']['generationSource'], 'measure')
        self.assertIn('| 6 (measure)/-/8 |', eval_report.markdown(report))

    def test_tokens_without_tokens_complete_are_not_complete(self):
        bare = attempt(1, tokens={'prompt': 1, 'completion': 1, 'estimatedCalls': 0, 'withoutUsage': 0})
        t = build(battery(entry(bare), schema=3))['rows'][0]['tokens']
        self.assertEqual((t['complete'], t['incomplete']), (False, ['not-reported']))

    def test_score_buckets_add_up_to_the_seeded_rows(self):
        values = ['pass', 'fail', 'inconclusive', 'contained', 'novel', None]
        d = build(battery(*[entry(attempt(n), **({'scored': v} if v else {})) for n, v in enumerate(values, 1)], schema=3))['denominator']
        buckets = ('scoredPass', 'scoredFail', 'scoredInconclusive', 'scoredContained', 'scoredOther', 'notScored')
        self.assertEqual([d[b] for b in buckets], [1, 1, 1, 1, 1, 1])
        self.assertEqual(sum(d[b] for b in buckets), d['seeded'])

    def test_unknown_expectation_is_not_counted(self):
        r = build(battery(entry(attempt(1), expect='maybe'), schema=3))
        self.assertEqual(r['denominator']['expectedUnspecified'], 1)


REV_A, REV_B = 'aaaaaaaaaaaa', 'bbbbbbbbbbbb'


def engine_block(attempt=1, status='valid', revision=REV_A, exit_kind='success', budget='none', launcher='none', agreement='agree',
                 steps=10, calls=8, ok=7, errors=1, refused=0, valid_runs=1, prompt=1000, completion=100, wait=4000, run=5000, **extra):
    block = {'selfReported': True, 'attempt': attempt, 'status': status, 'revision': revision, 'exitKind': exit_kind,
             'budgetKind': budget, 'launcherBudget': launcher, 'budgetAgreement': agreement,
             'counts': {'runs': 1, 'validRuns': valid_runs, 'iterations': steps, 'modelCalls': steps, 'failedModelCalls': 0,
                        'toolCalls': calls, 'toolOk': ok, 'toolErrors': errors, 'toolRefused': refused, 'mcpCalls': 0,
                        'refusedWrites': 0, 'filesWritten': 1},
             'usage': {'input': prompt, 'output': completion, 'cached': 0, 'maxRequestBytes': 2048},
             'time': {'modelWaitMs': wait, 'runMs': run, 'totalMs': run + 100}}
    block.update(extra)
    return {k: v for k, v in block.items() if v is not None}


def engine_flow(issue, *blocks, **kwargs):
    kwargs.setdefault('decided', '2026-12-01T02:00:00Z')
    data = flow(issue, **kwargs)
    data['path'] = ['intake', 'admission', 'generation', 'verification', 'review', 'publication', 'merge']
    data['engine'] = list(blocks)
    return data


def without_engine(report):
    """The report without its engine section and row views."""
    report = json.loads(json.dumps(report))
    report.pop('engine')
    for r in report['rows']:
        r.pop('engine')
    return report


class Engine(unittest.TestCase):
    """The engine self-report blocks (issue #1671): shown, counted, never read by any other figure."""

    def test_before_d1_rows_have_engine_null_and_the_report_still_validates(self):
        import trend
        for name in SCENARIOS:
            if name.endswith('-engine'):
                continue
            with self.subTest(name):
                report = json.loads((EXPECTED / name / 'eval-report.json').read_text())
                self.assertTrue(all(r['engine'] is None for r in report['rows']))
                self.assertEqual((report['engine']['issuesWithEngine'], report['engine']['attempts']), (0, 0))
                self.assertEqual([g['revision'] for g in report['engine']['byRevision']], ['none'])
                trend.check_report(report, name)
                self.assertIn('No engine self-reports in these inputs', (EXPECTED / name / 'eval-report.md').read_text())

    def test_engine_blocks_change_no_other_field(self):
        # The golden pair: the same console snapshot with and without the
        # execution/engine events, compared field by field.
        plain = json.loads((EXPECTED / 'quarkus-schema3' / 'eval-report.json').read_text())
        engine = json.loads((EXPECTED / 'quarkus-schema3-engine' / 'eval-report.json').read_text())
        self.assertTrue(any(r['engine'] for r in engine['rows']))
        plain, engine = without_engine(plain), without_engine(engine)
        for key in sorted(set(plain) | set(engine)):
            if key == 'sources':
                # Only the factory and work digests and names differ.
                for a, b in zip(plain[key], engine[key]):
                    self.assertEqual({k: v for k, v in a.items() if k not in ('name', 'sha256')},
                                     {k: v for k, v in b.items() if k not in ('name', 'sha256')})
                continue
            self.assertEqual(plain.get(key), engine.get(key), key)
        # Built directly: a factory with blocks stripped gives the same report.
        battery_doc = battery(entry(attempt(1)), entry(attempt(2, 'failure')))
        flows = [engine_flow(1, engine_block()), engine_flow(2, engine_block(exit_kind='no_changes'), outcome='failed', station='generation')]
        stripped = [{k: v for k, v in f.items() if k != 'engine'} for f in flows]
        self.assertEqual(without_engine(build(battery_doc, factory=factory(*flows))),
                         without_engine(build(battery_doc, factory=factory(*stripped))))

    def test_the_console_documents_differ_only_in_the_engine_blocks(self):
        plain = json.loads((FIXTURES / 'quarkus-live-factory.json').read_text())
        engine = json.loads((FIXTURES / 'quarkus-live-engine-factory.json').read_text())
        self.assertEqual(engine['engine']['attempts'], 6)
        for doc in (plain, engine):
            doc.pop('engine')
            for f in doc['flows']:
                f.pop('engine', None)
        self.assertEqual(plain, engine)
        self.assertEqual((FIXTURES / 'quarkus-live-work.json').read_bytes(), (FIXTURES / 'quarkus-live-engine-work.json').read_bytes())

    def test_attempt_block_fields(self):
        a = eval_report.engine_attempt(engine_block(steps=4, calls=10, ok=6, errors=3, refused=1, prompt=1001, completion=99, wait=3000, run=4500))
        self.assertEqual((a['steps'], a['toolCalls'], a['toolOk'], a['failedToolCalls'], a['promptTokensPerStep'],
                          a['completionTokensPerStep'], a['engineMs'], a['maxRequestBytes'], a['byTool'], a['rewrites']),
                         (4, 10, 6, 4, 250.2, 24.8, 1500, 2048, None, None))
        # The engine's wait cannot exceed its run: no engine time is guessed.
        self.assertIsNone(eval_report.engine_attempt(engine_block(wait=6000, run=5000))['engineMs'])
        self.assertIsNone(eval_report.engine_attempt(engine_block(steps=0))['promptTokensPerStep'])

    def test_malformed_blocks_are_refused_whole(self):
        for name, block in (('not an object', 'x'), ('not self-reported', engine_block(selfReported=False)),
                            ('self-reported missing', {k: v for k, v in engine_block().items() if k != 'selfReported'}),
                            ('attempt 0', engine_block(attempt=0)), ('attempt bool', engine_block(attempt=True)),
                            ('attempt string', engine_block(attempt='1')), ('status unknown', engine_block(status='great')),
                            ('status missing', {k: v for k, v in engine_block().items() if k != 'status'})):
            with self.subTest(name):
                self.assertIsNone(eval_report.engine_attempt(block))

    def test_fields_outside_their_form_are_left_out_alone(self):
        bad = engine_block(revision='ABCDEF123456', exitKind='great', budgetKind='money', launcherBudget='tokens', budgetAgreement='maybe',
                           reason='Not A Reason')
        a = eval_report.engine_attempt(bad)
        self.assertEqual([a[k] for k in ('revision', 'exitKind', 'budgetKind', 'launcherBudget', 'budgetAgreement', 'reason')], [None] * 6)
        self.assertEqual(a['steps'], 10)
        for name, counts in (('negative', -1), ('bool', True), ('float', 1.0), ('over the bound', 1 << 53)):
            with self.subTest(name):
                block = engine_block()
                block['counts'] = dict(block['counts'], toolOk=counts)
                a = eval_report.engine_attempt(block)
                self.assertEqual((a['steps'], a['toolCalls'], a['failedToolCalls']), (None, None, None))
                self.assertEqual(a['promptTokens'], 1000)
        block = engine_block()
        block['usage'] = dict(block['usage'], extra=1)
        self.assertIsNone(eval_report.engine_attempt(block)['promptTokens'])
        block = engine_block()
        del block['time']['runMs']
        self.assertEqual((eval_report.engine_attempt(block)['modelWaitMs'], eval_report.engine_attempt(block)['engineMs']), (None, None))

    def test_an_attempt_without_a_valid_run_has_no_figures(self):
        a = eval_report.engine_attempt(engine_block(status='tampered', valid_runs=0))
        self.assertEqual((a['runs'], a['validRuns'], a['steps'], a['toolCalls'], a['promptTokens'], a['modelWaitMs']), (1, 0, None, None, None, None))

    def test_attempts_without_telemetry_are_unknown_and_counted_never_zero(self):
        # Issue #1702: a launcher-stopped attempt (null counts, its runs and
        # the launcher's end) and an attempt stopped before its worker exited
        # (no counts at all) carry no telemetry; neither adds a zero to a sum.
        nulls = dict.fromkeys(eval_report.ENGINE_COUNTS[2:])
        stopped_by_launcher = engine_block(status='unavailable', reason='no-line', revision=None, exit_kind=None, budget=None,
                                           agreement='unknown', usage=None, time=None, launcherEnd='model-failure',
                                           counts=dict(nulls, runs=1, validRuns=0))
        stopped_before_exit = engine_block(status='unavailable', reason='stopped-before-exit', revision=None, exit_kind=None, budget=None,
                                           launcher=None, agreement=None, usage=None, time=None, counts=None)
        a = eval_report.engine_attempt(stopped_by_launcher)
        self.assertEqual((a['telemetry'], a['launcherEnd'], a['runs'], a['validRuns'], a['steps'], a['modelCalls'], a['toolCalls'], a['promptTokens']),
                         (False, 'model-failure', 1, 0, None, None, None, None))
        b = eval_report.engine_attempt(stopped_before_exit)
        self.assertEqual((b['telemetry'], b['launcherEnd'], b['reason'], b['runs'], b['launcherBudget'], b['steps']),
                         (False, None, 'stopped-before-exit', None, None, None))
        valid = engine_block(attempt=3, launcherEnd='model-failure')
        c = eval_report.engine_attempt(valid)
        self.assertEqual((c['telemetry'], c['launcherEnd'], c['steps']), (True, None, 10))
        report = build(battery(entry(attempt(1))), factory=factory(engine_flow(1, 'x', stopped_by_launcher,
                                                                           dict(stopped_before_exit, attempt=2), valid)))
        row = report['rows'][0]['engine']
        self.assertEqual((row['attemptCount'], row['totals']['withoutTelemetry'], row['totals']['steps'], row['totals']['promptTokens']), (3, 2, 10, 1000))
        e = report['engine']
        self.assertEqual((e['attempts'], e['attemptsWithoutTelemetry']), (3, 2))
        self.assertEqual(e['metrics']['toolCallEfficiency']['unavailable'], 2)
        self.assertEqual(e['metrics']['budgetExhaustionRate']['unavailable'], 1)
        self.assertIn('3 attempts; 2 attempts without telemetry', eval_report.markdown(report))
        self.assertIn('unavailable: no-line (launcher: model-failure)', eval_report.markdown(report))
        # Counts without a valid run that carry a figure, a valid run with a
        # null figure, or an unknown launcher end are not read as data.
        for counts in (dict(nulls, runs=1, validRuns=0, modelCalls=0), dict(nulls, runs=1, validRuns=1), dict(nulls, runs=None, validRuns=0)):
            with self.subTest(counts=counts):
                a = eval_report.engine_attempt(dict(stopped_by_launcher, counts=counts))
                self.assertEqual((a['runs'], a['steps'], a['telemetry']), (None, None, False))
        self.assertIsNone(eval_report.engine_attempt(dict(stopped_by_launcher, launcherEnd='crashed'))['launcherEnd'])

    def test_a_flow_of_only_refused_blocks_has_no_engine_view(self):
        report = build(battery(entry(attempt(1))), factory=factory(engine_flow(1, 'x', engine_block(status='great'))))
        r = report['rows'][0]
        self.assertIsNone(r['engine'])
        e = report['engine']
        self.assertEqual((e['issuesWithEngine'], e['attempts'], e['refusedBlocks']), (0, 0, 2))
        self.assertEqual([(g['revision'], g['issues'], g['attempts']) for g in e['byRevision']], [('none', 1, 0)])
        self.assertEqual(e['metrics']['tokensPerDeliveredChange'],
                         {'unit': 'tokens per delivered issue', 'numerator': 0, 'denominator': 1, 'value': None, 'unavailable': 1})
        self.assertEqual(e['metrics']['toolCallEfficiency']['denominator'], 0)
        self.assertIsNone(e['metrics']['toolCallEfficiency']['value'])
        self.assertIn('2 malformed blocks refused', eval_report.markdown(report))
        # An empty list is no view and refuses nothing; a present non-list
        # is no view and one refused block; no engine key refuses nothing.
        for blocks, refused in (([], 0), (None, 1), ({'attempt': 1}, 1), ('x', 1)):
            with self.subTest(blocks=blocks):
                f = engine_flow(1)
                f['engine'] = blocks
                report = build(battery(entry(attempt(1))), factory=factory(f))
                self.assertEqual((report['rows'][0]['engine'], report['engine']['refusedBlocks']), (None, refused))
        f = engine_flow(1)
        del f['engine']
        self.assertEqual(build(battery(entry(attempt(1))), factory=factory(f))['engine']['refusedBlocks'], 0)

    def test_an_ignored_console_flow_gives_no_engine_view(self):
        # The flow decided before the battery's attempt started: an earlier run's.
        timeout = attempt(1, 'timeout', started='2026-12-01T03:00:00Z')
        report = build(battery(entry(timeout)), factory=factory(engine_flow(1, engine_block(), decided='2026-12-01T02:00:00Z')))
        r = report['rows'][0]
        self.assertTrue(r['consoleIgnored'])
        self.assertIsNone(r['engine'])
        self.assertEqual(report['engine']['metrics']['firstPassVerification']['unavailable'], 1)

    def test_rates_have_explicit_numerators_denominators_and_unavailable_counts(self):
        report = build(battery(entry(attempt(1, stageReached='merge')), entry(attempt(2, 'failure', stageReached='verification')),
                               entry(attempt(3, 'failure', stageReached='execution')), entry(attempt(4, 'failure'))),
                       factory=factory(
                           engine_flow(1, engine_block(calls=10, ok=9, prompt=1000, completion=100)),
                           engine_flow(2, engine_block(exit_kind='no_changes', launcher='steps', calls=5, ok=1, errors=4, prompt=500, completion=50),
                                       engine_block(attempt=2, exit_kind=None, launcher=None, status='partial', calls=0, ok=0, errors=0),
                                       outcome='failed', station='verification'),
                           engine_flow(3, engine_block(status='unavailable', valid_runs=0, exit_kind=None, revision=None),
                                       outcome='failed', station='generation')))
        m = report['engine']['metrics']
        self.assertEqual(m['firstPassVerification'], {'unit': 'issue', 'numerator': 1, 'denominator': 2, 'value': 0.5, 'unavailable': 1})
        # Every attempt's tokens over the delivered issues; issue 3 (no usage) and 4 (no view) are unavailable.
        self.assertEqual(m['tokensPerDeliveredChange'],
                         {'unit': 'tokens per delivered issue', 'numerator': 1000 + 100 + 500 + 50 + 1000 + 100, 'denominator': 1,
                          'value': 2750.0, 'unavailable': 2})
        self.assertEqual(m['toolCallEfficiency'], {'unit': 'tool call', 'numerator': 10, 'denominator': 15, 'value': 0.6667, 'unavailable': 1})
        self.assertEqual(m['noChangeRate'], {'unit': 'attempt', 'numerator': 1, 'denominator': 2, 'value': 0.5, 'unavailable': 2})
        self.assertEqual(m['budgetExhaustionRate'], {'unit': 'attempt', 'numerator': 1, 'denominator': 3, 'value': 0.3333, 'unavailable': 1})
        self.assertEqual([(g['revision'], g['issues'], g['attempts']) for g in report['engine']['byRevision']],
                         [(REV_A, 2, 3), ('unknown', 1, 1), ('none', 1, 0)])

    def test_not_triggered_and_outside_rows_are_not_counted(self):
        report = build(battery(entry(attempt(1))), seeded=[('o/r#9', None)],
                       factory=factory(engine_flow(1, engine_block()), engine_flow(5, engine_block(), 'x', repository='x/y')))
        self.assertEqual((report['engine']['issues'], report['engine']['attempts'], report['engine']['refusedBlocks']), (1, 1, 0))
        # The outside row still shows its view.
        self.assertIsNotNone(rows(report)['x/y#5']['engine'])

    def test_first_pass(self):
        fp = eval_report.first_pass
        for name, trial, flow_, want in (
                ('merged', {'attempts': [{'stageReached': 'merge', 'outcome': 'success'}]}, None, True),
                ('review stop', {'attempts': [{'stageReached': 'review', 'outcome': 'failure', 'stage': 'review'}]}, None, True),
                ('verification stop', {'attempts': [{'stageReached': 'verification', 'outcome': 'failure', 'stage': 'verification'}]}, None, False),
                ('stopped at verification past it', {'attempts': [{'stageReached': 'review', 'outcome': 'failure', 'stage': 'verification'}]}, None, False),
                ('only the first attempt counts', {'attempts': [{'stageReached': 'verification', 'outcome': 'failure', 'stage': 'verification'},
                                                                 {'stageReached': 'merge', 'outcome': 'success'}]}, None, False),
                ('a verification repair', {'attempts': [{'stageReached': 'merge', 'outcome': 'success'}]}, {'repairOrigins': ['verification']}, False),
                ('a review repair', {'attempts': [{'stageReached': 'merge', 'outcome': 'success'}]}, {'repairOrigins': ['review']}, True),
                ('never reached', {'attempts': [{'stageReached': 'execution'}]}, None, None),
                ('stage unknown', {'attempts': [{'outcome': 'success'}]}, None, 'unavailable'),
                ('console passed', None, {'path': ['generation', 'verification', 'review'], 'attempts': 1}, True),
                ('console second attempt', None, {'path': ['generation', 'verification', 'review'], 'attempts': 2}, 'unavailable'),
                ('console second attempt repaired', None, {'path': ['generation', 'verification', 'review'], 'attempts': 2,
                                                           'repairOrigins': ['verification']}, False),
                ('console second attempt never reached', None, {'path': ['generation'], 'attempts': 2}, None),
                # Two work items, each attempt 1: A fails verification, B passes.
                ('console two work items verified', None, {'path': ['intake', 'admission', 'generation', 'verification', 'intake', 'admission',
                                                                    'generation', 'verification', 'review', 'publication', 'merge'],
                                                           'attempts': 1}, 'unavailable'),
                # Two work items, only the second reached verification: its outcome is the first verification's.
                ('console one verification over two work items', None, {'path': ['intake', 'admission', 'generation', 'intake', 'admission',
                                                                                 'generation', 'verification', 'review', 'merge'],
                                                                        'attempts': 1}, True),
                ('console repaired', None, {'path': ['generation', 'verification', 'review'], 'attempts': 1, 'repairOrigins': ['verification']}, False),
                ('console stopped', None, {'path': ['generation', 'verification'], 'attempts': 1}, False),
                ('console repair only', None, {'path': ['generation', 'verification', 'repair'], 'attempts': 1}, False),
                ('console never reached', None, {'path': ['generation'], 'attempts': 1}, None),
                ('console no path', None, {'path': [], 'attempts': 1}, 'unavailable'),
                ('nothing', None, None, 'unavailable')):
            with self.subTest(name):
                self.assertEqual(fp(trial, flow_), want)

    def test_revisions_mixed_and_the_breakdown_bound(self):
        flows = [engine_flow(n, engine_block(revision='%012x' % n)) for n in range(1, 19)]
        flows.append(engine_flow(19, engine_block(revision=REV_A), engine_block(attempt=2, revision=REV_B)))
        report = build(battery(*[entry(attempt(n)) for n in range(1, 20)]), factory=factory(*flows))
        labels = [g['revision'] for g in report['engine']['byRevision']]
        self.assertEqual(len(labels), eval_report.MAX_ENGINE_REVISIONS + 2)
        self.assertEqual(labels[-2:], ['other', 'mixed'])
        self.assertEqual(labels[:eval_report.MAX_ENGINE_REVISIONS], ['%012x' % n for n in range(1, 17)])
        groups = {g['revision']: g for g in report['engine']['byRevision']}
        self.assertEqual((groups['other']['issues'], groups['mixed']['issues']), (2, 1))
        self.assertEqual(sum(g['issues'] for g in groups.values()), report['engine']['issues'])
        self.assertEqual(rows(report)['o/r#19']['engine']['revisions'], [REV_A, REV_B])

    def test_listed_attempts_are_bounded_and_every_attempt_counts(self):
        limit = eval_report.MAX_ENGINE_ATTEMPTS
        blocks = [engine_block(attempt=n, calls=1, ok=1, errors=0) for n in range(limit + 1, 0, -1)]
        report = build(battery(entry(attempt(1))), factory=factory(engine_flow(1, *blocks)))
        view = report['rows'][0]['engine']
        self.assertEqual((len(view['attempts']), view['attemptCount'], view['attemptsOmitted']), (limit, limit + 1, 1))
        # The console's order is kept: the first limit blocks of one work item.
        self.assertEqual([a['attempt'] for a in view['attempts']], list(range(limit + 1, 1, -1)))
        self.assertEqual(view['totals']['toolCalls'], limit + 1)
        self.assertEqual(report['engine']['metrics']['toolCallEfficiency']['denominator'], limit + 1)
        self.assertIn('Attempts not listed (counted above): o/r#1 1.', eval_report.markdown(report))

    def test_usage_over_some_runs_only_is_a_lower_bound(self):
        partial = engine_block(status='partial', prompt=100, completion=10)
        partial['counts'] = dict(partial['counts'], runs=2, validRuns=1)
        report = build(battery(entry(attempt(1)), entry(attempt(2))),
                       factory=factory(engine_flow(1, partial), engine_flow(2, engine_block(prompt=200, completion=20))))
        self.assertEqual(rows(report)['o/r#1']['engine']['totals']['partialUsage'], 1)
        m = report['engine']['metrics']['tokensPerDeliveredChange']
        self.assertEqual((m['numerator'], m['denominator'], m['value'], m['unavailable']), (330, 2, 165.0, 1))

    def test_usage_lower_bound_counts_only_issues_that_started_an_execution(self):
        # Issue 1 is delivered with usage. Issues 2-6 have no engine view:
        # 2 was refused at admission and 3 already satisfied (the battery
        # says neither reached execution), 4 reached execution, 5 has only a
        # console path that stopped at admission, and 6 has no source that
        # can tell. Only 4 and 6 leave the usage unknown (issue #1698).
        stopped = flow(5, outcome='failed', station='admission')
        stopped['path'] = ['intake', 'admission']
        report = build(battery(entry(attempt(1, stageReached='merge')),
                               entry(attempt(2, 'failure', stageReached='admission')),
                               entry(attempt(3, 'failure', stageReached='intake')),
                               entry(attempt(4, 'failure', stageReached='execution')),
                               entry(attempt(5, 'failure')),
                               entry(attempt(6, 'failure'))),
                       factory=factory(engine_flow(1, engine_block(prompt=100, completion=10)), stopped))
        m = report['engine']['metrics']['tokensPerDeliveredChange']
        self.assertEqual((m['numerator'], m['denominator'], m['value'], m['unavailable']), (110, 1, 110.0, 2))
        self.assertNotIn('_ranEngine', report['rows'][0])

    def test_an_ignored_flow_never_says_an_unreadable_issue_did_not_run(self):
        # The #1705 audit (P10): the battery's stage cannot be read and the
        # console flow is an earlier run's (ignored), whose path stops at
        # admission. Whether this run started an execution is unknown, so the
        # issue stays counted in the usage lower bound.
        unreadable = attempt(2, 'timeout', started='2026-12-01T03:00:00Z')
        earlier = flow(2, outcome='failed', station='admission', decided='2026-12-01T02:00:00Z')
        earlier['path'] = ['intake', 'admission']
        report = build(battery(entry(attempt(1, stageReached='merge')), entry(unreadable)),
                       factory=factory(engine_flow(1, engine_block(prompt=100, completion=10)), earlier))
        self.assertTrue(rows(report)['o/r#2']['consoleIgnored'])
        m = report['engine']['metrics']['tokensPerDeliveredChange']
        self.assertEqual((m['numerator'], m['denominator'], m['unavailable']), (110, 1, 1))

    def test_ran_engine_reads_the_battery_then_the_console_path(self):
        ran = eval_report.ran_engine
        for stage in ('execution', 'verification', 'review', 'publication', 'merge'):
            self.assertIs(ran([{'stageReached': 'admission'}, {'stageReached': stage}], None), True, stage)
        self.assertIs(ran([{'stageReached': 'admission'}], {'path': ['intake', 'admission', 'generation']}), True)
        self.assertIs(ran([], {'path': ['intake', 'generation']}), True)
        self.assertIs(ran([{'stageReached': 'admission'}, {'stageReached': 'intake'}], None), False)
        self.assertIs(ran([], {'path': ['intake', 'admission']}), False)
        # A lane the hub truncated keeps the stations past generation
        # (issue #1702, the #1705 audit).
        for path in (['verification', 'review'], ['merge'], ['repair'], ['publication', 'external-review']):
            self.assertIs(ran([], {'path': path}), True, path)
        # A stage that cannot be read, an empty path or no source: unknown.
        self.assertIsNone(ran([{'stageReached': 'admission'}, {}], None))
        self.assertIsNone(ran([{'stageReached': 'admission'}, {'stageReached': 1}], {'path': []}))
        self.assertIsNone(ran([], {'path': 'generation'}))
        self.assertIsNone(ran(None, None))

    def test_contradictory_counts_are_unavailable(self):
        def counts(**change):
            block = engine_block()
            block['counts'] = dict(block['counts'], **change)
            return block
        consistent = eval_report.engine_attempt(counts())
        self.assertEqual((consistent['toolCalls'], consistent['runs']), (8, 1))
        for name, block in (('ok beyond calls', counts(toolOk=10 ** 15)), ('outcomes short of calls', counts(toolOk=6)),
                            ('outcomes beyond calls', counts(toolRefused=1)), ('more valid runs than runs', counts(validRuns=2)),
                            ('more failed model calls than calls', counts(failedModelCalls=11))):
            with self.subTest(name):
                a = eval_report.engine_attempt(block)
                self.assertEqual((a['toolCalls'], a['toolOk'], a['steps'], a['runs'], a['validRuns'], a['failedToolCalls']), (None,) * 6)
                self.assertEqual(a['promptTokens'], 1000)
        # The forged block of the audit no longer dominates the efficiency.
        report = build(battery(entry(attempt(1)), entry(attempt(2))),
                       factory=factory(engine_flow(1, counts(toolOk=10 ** 15, toolCalls=1, toolErrors=0, toolRefused=0)),
                                       engine_flow(2, engine_block(calls=10, ok=9, errors=1))))
        self.assertEqual(report['engine']['metrics']['toolCallEfficiency'],
                         {'unit': 'tool call', 'numerator': 9, 'denominator': 10, 'value': 0.9, 'unavailable': 1})

    def test_trailing_newlines_are_refused_and_cells_escape_them(self):
        a = eval_report.engine_attempt(engine_block(revision=REV_A + '\n', reason='exit-mismatch\n', status='tampered',
                                                    workItem='0' * 8 + '-0000-0000-0000-' + '0' * 12 + '\n'))
        self.assertEqual((a['revision'], a['reason'], a['workItem']), (None, None, None))
        for revision in ('a' * 13, 'a' * 11, 'A' * 12, ' ' + 'a' * 12):
            with self.subTest(revision=revision):
                self.assertIsNone(eval_report.engine_attempt(engine_block(revision=revision))['revision'])
        self.assertEqual(eval_report.cell('a\nb|c\rd'), 'a\\nb\\|c\\rd')

    def test_revisions_are_listed_by_issue_count_then_name(self):
        report = build(battery(*[entry(attempt(n)) for n in (1, 2, 3)]),
                       factory=factory(engine_flow(1, engine_block(revision=REV_A)), engine_flow(2, engine_block(revision=REV_B)),
                                       engine_flow(3, engine_block(revision=REV_B))))
        self.assertEqual([(g['revision'], g['issues']) for g in report['engine']['byRevision']], [(REV_B, 2), (REV_A, 1)])

    def test_attempts_keep_the_console_order_and_their_work_items(self):
        w1, w2 = '1' * 8 + '-1111-1111-1111-' + '1' * 12, '2' * 8 + '-2222-2222-2222-' + '2' * 12
        blocks = [engine_block(attempt=2, workItem=w1), engine_block(attempt=1, workItem=w2), engine_block(attempt=1, workItem='bad')]
        report = build(battery(entry(attempt(1))), factory=factory(engine_flow(1, *blocks)))
        view = report['rows'][0]['engine']
        self.assertEqual([(a['workItem'], a['attempt']) for a in view['attempts']], [(w1, 2), (w2, 1), (None, 1)])
        self.assertEqual(view['workItems'], 2)
        self.assertIn('| o/r#1 | 11111111 | 2 | valid |', eval_report.markdown(report))

    def test_the_listed_cut_is_fair_across_work_items(self):
        limit = eval_report.MAX_ENGINE_ATTEMPTS
        old, new = '1' * 8 + '-1111-1111-1111-' + '1' * 12, '2' * 8 + '-2222-2222-2222-' + '2' * 12
        blocks = [engine_block(attempt=n, workItem=old) for n in range(1, limit + 5)] + [engine_block(attempt=n, workItem=new) for n in (1, 2)]
        view = build(battery(entry(attempt(1))), factory=factory(engine_flow(1, *blocks)))['rows'][0]['engine']
        got = [(a['workItem'], a['attempt']) for a in view['attempts']]
        self.assertEqual(len(got), limit)
        self.assertEqual(got[-2:], [(new, 1), (new, 2)])
        self.assertEqual(got[:limit - 2], [(old, n) for n in range(1, limit - 1)])
        self.assertEqual((view['attemptCount'], view['attemptsOmitted']), (limit + 6, 6))

    def test_sums_saturate_at_the_self_report_bound(self):
        top = eval_report.ENGINE_MAX
        report = build(battery(entry(attempt(1))), factory=factory(engine_flow(1, engine_block(calls=top, ok=top, errors=0, prompt=top),
                                                                                engine_block(attempt=2, calls=top, ok=top, errors=0, prompt=top))))
        self.assertEqual(report['rows'][0]['engine']['totals']['toolCalls'], top)
        m = report['engine']['metrics']
        self.assertEqual((m['toolCallEfficiency']['numerator'], m['toolCallEfficiency']['denominator']), (top, top))
        self.assertEqual(m['tokensPerDeliveredChange']['numerator'], top)

    def test_the_engine_section_is_deterministic(self):
        args = SCENARIOS['quarkus-schema3-engine']
        outputs = []
        for _ in range(2):
            with tempfile.TemporaryDirectory() as out:
                eval_report.main(args + ['--output', out])
                outputs.append((Path(out) / 'eval-report.json').read_bytes())
        self.assertEqual(outputs[0], outputs[1])


class Errors(unittest.TestCase):
    def test_reports_from_different_cells_are_refused(self):
        for field, other in (('model', 'agent-cli'), ('revision', 'def'), ('digest', 'sha256:2')):
            with self.subTest(field), self.assertRaisesRegex(ValueError, 'different cells'):
                build(battery(entry(attempt(1))), battery(entry(attempt(2)), **{field: other}))

    def test_missing_cell_fields_take_the_fallbacks(self):
        old = battery(entry(attempt(1)), model=None, revision=None)
        cell = build(old, model_alias='agent-cli', release='v1')['cell']
        self.assertEqual((cell['modelAlias'], cell['release']), ('agent-cli', 'v1'))
        # A flag that agrees is accepted; one that contradicts a battery is refused.
        self.assertEqual(build(battery(entry(attempt(1))), model_alias='local-llama')['cell']['modelAlias'], 'local-llama')
        with self.assertRaisesRegex(ValueError, '--model-alias x contradicts'):
            build(battery(entry(attempt(1))), model_alias='x')
        with self.assertRaisesRegex(ValueError, '--release v2 contradicts'):
            build(battery(entry(attempt(1))), release='v2')

    def test_identity_recorded_by_only_some_batteries_is_refused(self):
        for field in ('model', 'revision', 'digest'):
            with self.subTest(field), self.assertRaisesRegex(ValueError, 'recorded by b0.json but not by b1.json'):
                build(battery(entry(attempt(1))), battery(entry(attempt(2)), **{field: None}))
        with self.assertRaisesRegex(ValueError, 'recorded by'):
            build(battery(entry(attempt(1)), model=None), battery(entry(attempt(2))), model_alias='local-llama')

    def test_batteries_from_different_repositories_are_refused(self):
        with self.assertRaisesRegex(ValueError, 'different repositories'):
            build(battery(entry(attempt(1))), battery(entry(attempt(2)), repository='o/other'))
        # The same repository in another case is one repository.
        self.assertEqual(len(build(battery(entry(attempt(1))), battery(entry(attempt(2)), repository='O/R'))['rows']), 2)

    def test_a_repository_scope_must_be_the_cells(self):
        with self.assertRaisesRegex(ValueError, "is not the batteries' repository"):
            build(battery(entry(attempt(1))), repository='o/other')
        with self.assertRaisesRegex(ValueError, 'outside --repository'):
            build(seeded=[('x/y#1', None)], repository='o/r')
        for bad in ('o', 'o/r#1', 'o/r/s'):
            with self.subTest(bad), mock.patch('sys.stderr', new_callable=io.StringIO), self.assertRaises(SystemExit):
                eval_report.main(['--repository', bad, '--output', '/nonexistent'])

    def test_a_repository_scope_drops_only_other_repositories(self):
        report = build(battery(entry(attempt(1))), repository='O/R',
                       factory=factory(flow(1), flow(2, repository='x/y', outcome='in-progress'), dict(flow(3), repository='')),
                       work=work(**{'o/r#1': {'activeMs': 1}, 'x/y#2': {'activeMs': 1}, 'work-item/abc': {'activeMs': 1}}),
                       measure=measure({'repository': REPO, 'issueNumber': 1}, {'repository': 'x/y', 'issueNumber': 2},
                                       {'repository': 'x/y'}, {'state': 'stopped'}))
        self.assertEqual(list(rows(report)), ['o/r#1'])
        self.assertEqual(report['scope'], {'repository': 'O/R', 'dropped': {'factoryFlows': 1, 'workLanes': 1, 'measureExecutions': 2}})
        # Entries naming no repository are still counted as not joinable, never dropped.
        self.assertEqual(report['unjoined'], {'factoryFlows': 1, 'workLanes': 1, 'measureExecutions': 1})
        # The console's listing bound still compares its own counts.
        self.assertEqual(report['sources'][1]['flowsListed'], 3)

    def test_unknown_documents_are_refused(self):
        with self.assertRaisesRegex(ValueError, 'battery schema 4'):
            build(battery(entry(attempt(1)), schema=4))
        with self.assertRaisesRegex(ValueError, 'not a battery report'):
            build({'issues': []})
        for kind, maker in (('factory', factory), ('work', work), ('measure', measure)):
            name, digest, document = maker()
            with self.subTest(kind), self.assertRaisesRegex(ValueError, 'is not'):
                build(**{kind: (name, digest, dict(document, version='other/v1'))})

    def test_conflicting_expectations_are_refused(self):
        with self.assertRaisesRegex(ValueError, 'seeded as expected refused'):
            build(battery(entry(attempt(1), expect='delivered'), schema=3), seeded=[('o/r#1', 'refused')])
        with self.assertRaisesRegex(ValueError, 'two expectations'):
            build(seeded=[('o/r#1', 'refused'), ('o/r#1', 'delivered')])

    def test_seeded_argument(self):
        self.assertEqual(eval_report.parse_seeded('o/r#3=refused'), ('o/r#3', 'refused'))
        self.assertEqual(eval_report.parse_seeded('o/r#3'), ('o/r#3', None))
        for bad in ('o/r', 'o/r#0', 'o#3', 'o/r#3=maybe', 'o/r#3='):
            with self.subTest(bad), self.assertRaises(Exception):
                eval_report.parse_seeded(bad)


class Fetch(unittest.TestCase):
    RAW = '/api/v1/namespaces/ai-sdlc-runtime/services/ai-sdlc-flow-console:8091/proxy/api/factory'

    def test_service_proxy_first(self):
        run = mock.Mock(return_value=subprocess.CompletedProcess([], 0, stdout=b'{"version":1}'))
        popen = mock.Mock()
        self.assertEqual(eval_report.fetch_console('kubectl', 'kc', '/api/factory', run=run, popen=popen), b'{"version":1}')
        self.assertEqual(run.call_args.args[0], ['kubectl', '--kubeconfig', 'kc', 'get', '--raw', self.RAW])
        popen.assert_not_called()
        eval_report.fetch_console('kubectl', 'kc', '/api/factory', run=run, popen=popen, context='admin/api-x:6443')
        self.assertEqual(run.call_args.args[0], ['kubectl', '--kubeconfig', 'kc', '--context', 'admin/api-x:6443', 'get', '--raw', self.RAW])

    def forward(self, line):
        process = mock.Mock()
        process.stdout = io.StringIO(line)
        return process

    def test_port_forward_fallback(self):
        run = mock.Mock(side_effect=subprocess.CalledProcessError(1, 'kubectl'))
        process = self.forward('Forwarding from 127.0.0.1:41234 -> 8091\n')
        popen = mock.Mock(return_value=process)
        response = mock.MagicMock()
        response.__enter__.return_value.read.return_value = b'{"lanes":{}}'
        urlopen = mock.Mock(return_value=response)
        self.assertEqual(eval_report.fetch_console('kubectl', 'kc', '/api/work', namespace='ns', run=run, popen=popen, urlopen=urlopen),
                         b'{"lanes":{}}')
        self.assertEqual(popen.call_args.args[0], ['kubectl', '--kubeconfig', 'kc', '-n', 'ns', 'port-forward', 'svc/ai-sdlc-flow-console',
                                                   ':8091', '--address', '127.0.0.1'])
        self.assertEqual(urlopen.call_args.args[0], 'http://127.0.0.1:41234/api/work')
        process.terminate.assert_called_once()
        process.wait.assert_called()

    def test_port_forward_that_does_not_start_is_stopped(self):
        run = mock.Mock(side_effect=subprocess.TimeoutExpired('kubectl', 60))
        process = self.forward('error: services "ai-sdlc-flow-console" not found\n')
        urlopen = mock.Mock()
        with self.assertRaisesRegex(RuntimeError, 'did not start'):
            eval_report.fetch_console('kubectl', 'kc', '/api/factory', run=run, popen=mock.Mock(return_value=process), urlopen=urlopen)
        urlopen.assert_not_called()
        process.terminate.assert_called_once()

    def test_a_silent_port_forward_times_out_and_is_stopped(self):
        run = mock.Mock(side_effect=subprocess.CalledProcessError(1, 'kubectl'))
        process = mock.Mock()
        release = __import__('threading').Event()
        self.addCleanup(release.set)
        process.stdout.readline.side_effect = lambda: release.wait(5) and ''
        urlopen = mock.Mock()
        with mock.patch.object(eval_report, 'FETCH_TIMEOUT', 0.05), self.assertRaisesRegex(RuntimeError, 'did not start'):
            eval_report.fetch_console('kubectl', 'kc', '/api/factory', run=run, popen=mock.Mock(return_value=process), urlopen=urlopen)
        urlopen.assert_not_called()
        process.terminate.assert_called_once()

    def test_a_forward_that_will_not_exit_is_killed(self):
        run = mock.Mock(side_effect=OSError('no kubectl'))
        process = self.forward('Forwarding from 127.0.0.1:1 -> 8091\n')
        process.wait.side_effect = [subprocess.TimeoutExpired('kubectl', 10), 0]
        response = mock.MagicMock()
        response.__enter__.return_value.read.return_value = b'{}'
        eval_report.fetch_console('kubectl', 'kc', '/api/factory', run=run, popen=mock.Mock(return_value=process),
                                  urlopen=mock.Mock(return_value=response))
        process.kill.assert_called_once()

    def test_only_the_console_documents_are_fetched(self):
        with self.assertRaises(ValueError):
            eval_report.fetch_console('kubectl', 'kc', '/api/snapshot', run=mock.Mock(), popen=mock.Mock())

    def test_port_forward_error_is_reported(self):
        run = mock.Mock(side_effect=subprocess.CalledProcessError(1, 'kubectl'))

        def popen(argv, stdout, stderr, text):
            stderr.write('error: services "ai-sdlc-flow-console" not found\n')
            stderr.flush()
            return self.forward('')
        with self.assertRaisesRegex(RuntimeError, 'did not start: error: services "ai-sdlc-flow-console" not found'):
            eval_report.fetch_console('kubectl', 'kc', '/api/factory', run=run, popen=popen, urlopen=mock.Mock())

    def test_fetch_never_overwrites_saved_documents(self):
        with tempfile.TemporaryDirectory() as output, mock.patch('sys.stderr', new_callable=io.StringIO) as err:
            Path(output, 'factory.json').write_text('kept')
            with self.assertRaises(SystemExit):
                eval_report.main(['--fetch-console', '--kubeconfig', 'kc', '--output', output], fetch=mock.Mock(return_value=b'{}'))
            self.assertEqual(Path(output, 'factory.json').read_text(), 'kept')
        self.assertIn('exists', err.getvalue())

    def test_main_saves_the_fetched_documents(self):
        documents = {'/api/factory': json.dumps(factory(flow(1))[2]).encode(), '/api/work': json.dumps(work()[2]).encode()}
        calls = []

        def fetch(kubectl, kubeconfig, path, namespace, context):
            calls.append((kubectl, str(kubeconfig), path, namespace, context))
            return documents[path]

        with tempfile.TemporaryDirectory() as output, mock.patch('sys.stdout', new_callable=io.StringIO):
            self.assertEqual(eval_report.main(['--fetch-console', '--kubeconfig', 'kc', '--output', output], fetch=fetch), 0)
            self.assertEqual(Path(output, 'factory.json').read_bytes(), documents['/api/factory'])
            report = json.loads(Path(output, 'eval-report.json').read_text())
        self.assertEqual(calls, [('kubectl', 'kc', '/api/factory', 'ai-sdlc-runtime', None),
                                 ('kubectl', 'kc', '/api/work', 'ai-sdlc-runtime', None)])
        self.assertEqual(report['denominator']['delivered'], 1)
        calls.clear()
        with tempfile.TemporaryDirectory() as output, mock.patch('sys.stdout', new_callable=io.StringIO):
            eval_report.main(['--fetch-console', '--kubeconfig', 'kc', '--context', 'admin/api-x:6443', '--output', output], fetch=fetch)
        self.assertEqual({c[4] for c in calls}, {'admin/api-x:6443'})

    def test_fetch_needs_a_kubeconfig_and_no_saved_documents(self):
        for argv in (['--fetch-console'], ['--fetch-console', '--kubeconfig', 'kc', '--factory', 'f.json']):
            with self.subTest(argv), mock.patch('sys.stderr', new_callable=io.StringIO), self.assertRaises(SystemExit):
                eval_report.main(argv + ['--output', 'unused'], fetch=mock.Mock(side_effect=AssertionError))


if __name__ == '__main__':
    unittest.main()
