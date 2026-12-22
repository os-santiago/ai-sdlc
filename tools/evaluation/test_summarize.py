import json
import tempfile
import unittest
from pathlib import Path

import summarize

EVIDENCE = Path(__file__).resolve().parents[2] / 'docs' / 'evidence'


def ok(issue, started='2026-11-23T00:00:00Z', seconds=400, calls=8, **extra):
    return dict({'issue': issue, 'startedAt': started, 'outcome': 'success', 'pullRequest': 1, 'seconds': seconds, 'modelCalls': calls}, **extra)


def stop(issue, stage='execution', reason='uncertain', line='candidate reconciliation stopped safely: model-provider workerExitCode=0',
         started='2026-11-23T00:00:00Z', **extra):
    return dict({'issue': issue, 'startedAt': started, 'outcome': 'failure', 'stage': stage, 'reason': reason, 'seconds': 300,
                 'modelCalls': 5, 'diagnostics': [line] if line else []}, **extra)


def issue(number, *attempts):
    return {'issue': number, 'attempts': list(attempts), 'success': attempts[-1]['outcome'] == 'success'}


def report(*issues, repository='o/r', **extra):
    return dict({'repository': repository, 'attemptBudget': 2, 'issues': list(issues)}, **extra)


class Reports:
    """Writes reports to a temporary directory and summarizes them."""

    def __init__(self, test):
        self.directory = tempfile.TemporaryDirectory()
        test.addCleanup(self.directory.cleanup)
        self.count = 0

    def write(self, data, name=None):
        self.count += 1
        path = Path(self.directory.name) / (name or 'battery-%d.json' % self.count)
        path.write_text(json.dumps(data))
        return path


class WilsonTests(unittest.TestCase):
    def test_matches_published_references(self):
        # Newcombe (1998), Statistics in Medicine 17:857-872, method 3, and
        # R binom::binom.wilson / statsmodels proportion_confint(method='wilson').
        references = {
            (81, 263): (0.2553, 0.3662),
            (15, 148): (0.0624, 0.1605),
            (0, 20): (0.0, 0.1611),
            (1, 29): (0.0061, 0.1718),
            (8, 10): (0.4902, 0.9433),
            (10, 10): (0.7225, 1.0),
        }
        for (x, n), (low, high) in references.items():
            with self.subTest(x=x, n=n):
                got = summarize.wilson(x, n)
                self.assertAlmostEqual(got[0], low, places=4)
                self.assertAlmostEqual(got[1], high, places=4)

    def test_edges_are_exact_and_inputs_bounded(self):
        self.assertEqual(summarize.wilson(0, 5)[0], 0.0)
        self.assertEqual(summarize.wilson(5, 5)[1], 1.0)
        self.assertEqual(summarize.wilson(0, 0), (0.0, 1.0))
        with self.assertRaises(ValueError):
            summarize.wilson(6, 5)

    def test_sixty_issues_need_forty_nine_deliveries(self):
        # 48/60 is exactly 80% but its lower bound is below 70%.
        self.assertLess(summarize.wilson(48, 60)[0], 0.70)
        self.assertGreaterEqual(summarize.wilson(49, 60)[0], 0.70)


class DiagnosticTests(unittest.TestCase):
    def test_name_comes_from_the_component_of_the_stop_stage(self):
        attempt = stop(1, stage='review', line=None, diagnostics=[
            'candidate reconciliation stopped safely: cleanup-pod cleanupPending=true workerExitCode=0',
            'independent review stopped safely: model-mailbox-read'])
        self.assertEqual(summarize.diagnostic_name(attempt), 'model-mailbox-read')
        self.assertEqual(summarize.diagnostic_name(dict(attempt, stage='execution')), 'cleanup-pod')

    def test_missing_or_unbounded_names(self):
        self.assertEqual(summarize.diagnostic_name(stop(1, line=None)), 'none')
        self.assertEqual(summarize.diagnostic_name(stop(1, line='repair handoff stopped safely')), 'unnamed')
        self.assertEqual(summarize.diagnostic_name(stop(1, line='independent review stopped safely: Bad<Name>')), 'unnamed')


class VerdictTests(unittest.TestCase):
    def test_observed_reviews_decide(self):
        self.assertEqual(summarize.attempt_verdict(ok(1, reviews=['failed|request-changes', 'passed|'])), ('approved', 'observed'))
        self.assertEqual(summarize.attempt_verdict(stop(1, reviews=[])), ('not-reached', 'observed'))
        self.assertEqual(summarize.attempt_verdict(stop(1, stage='review', reason='rejected', reviews=['failed|rejected'])), ('rejected', 'observed'))
        policy = stop(1, stage='review', line='independent review stopped safely: model-response-policy', reviews=['failed|uncertain'])
        self.assertEqual(summarize.attempt_verdict(policy), ('policy-stop', 'observed'))

    def test_older_reports_derive_the_verdict(self):
        self.assertEqual(summarize.attempt_verdict(ok(1)), ('approved', 'derived'))
        self.assertEqual(summarize.attempt_verdict(stop(1, stage='review', line='independent review stopped safely: model-response-policy')),
                         ('policy-stop', 'derived'))
        self.assertEqual(summarize.attempt_verdict(stop(1, stage='review', line='independent review stopped safely: model-drive-observe')),
                         ('review-stopped', 'derived'))
        self.assertEqual(summarize.attempt_verdict(stop(1, stage='verification', reason='comparison-failed', line=None)), ('not-reached', 'derived'))
        repair = {'issue': 1, 'outcome': 'timeout', 'diagnostics': ['independent review stopped safely: request-changes', 'repair handoff stopped safely']}
        self.assertEqual(summarize.attempt_verdict(repair), ('changes-requested', 'derived'))
        self.assertEqual(summarize.attempt_verdict({'issue': 1, 'outcome': 'timeout'}), ('not-observed', 'derived'))


class SummaryTests(unittest.TestCase):
    def test_counts_issues_not_attempts(self):
        reports = Reports(self)
        path = reports.write(report(issue(1, ok(1)), issue(2, stop(2), ok(2)), issue(3, stop(3), stop(3)), cell={'modelPath': 'local-llama'}))
        cell = summarize.summarize([path])['cells'][0]
        self.assertEqual((cell['trials'], cell['attempts']), (3, 5))
        self.assertEqual(cell['deliveredWithinTwo']['successes'], 2)
        self.assertEqual(cell['firstAttempt']['successes'], 1)
        self.assertEqual(cell['secondAttemptRecovery'], summarize.rate(1, 2))
        self.assertEqual(cell['issueMeanPassAtK'], {'1': 0.3333, '2': 0.6667})
        self.assertEqual(cell['finalStops'], [{'stage': 'execution', 'reason': 'uncertain', 'diagnostic': 'model-provider', 'count': 1}])
        self.assertEqual(cell['stops'][0]['count'], 3)

    def test_cells_split_by_repository_and_model_path(self):
        reports = Reports(self)
        a = reports.write(report(issue(1, ok(1)), cell={'repository': 'o/r', 'modelPath': 'local-llama'}))
        b = reports.write(report(issue(1, ok(1))))
        c = reports.write(report(issue(1, ok(1)), repository='o/other'))
        summary = summarize.summarize([a, b, c], labels={str(c): 'agent-cli'})
        keys = [(cell['repository'], cell['modelPath']) for cell in summary['cells']]
        self.assertEqual(keys, [('o/other', 'agent-cli'), ('o/r', 'local-llama'), ('o/r', 'unspecified')])
        unspecified = summary['cells'][2]['gate']
        self.assertFalse(unspecified['passed'])
        self.assertIn('the model path is unspecified', unspecified['reasons'][0])

    def test_recorded_model_path_wins_over_the_override(self):
        reports = Reports(self)
        path = reports.write(report(issue(1, ok(1)), cell={'repository': 'o/r', 'modelPath': 'local-llama'}))
        self.assertEqual(summarize.summarize([path], model_path='agent-cli')['cells'][0]['modelPath'], 'local-llama')

    def test_dedupe_rules(self):
        reports = Reports(self)
        first = reports.write(report(issue(87, stop(87, started='2026-11-23T01:00:00Z'), stop(87, started='2026-11-23T01:10:00Z')),
                                     issue(5, ok(5, started='2026-11-23T01:20:00Z'))))
        second = reports.write(report(issue(87, ok(87, started='2026-11-23T05:00:00Z'))))
        trial = summarize.summarize([first, second, first], model_path='agent-cli', rule='trial')
        cell = trial['cells'][0]
        # The same file twice adds nothing; each battery run of #87 is a trial.
        self.assertEqual((trial['duplicateTrialsDropped'], cell['trials'], cell['distinctIssues']), (2, 3, 2))
        self.assertEqual(cell['deliveredWithinTwo']['successes'], 2)
        self.assertEqual(cell['issueMeanPassAtK']['2'], 0.75)  # (#5: 1 + #87: 1/2) / 2
        # The gate takes #87's earliest run whatever the display rule.
        self.assertEqual((cell['gate']['issues'], cell['gate']['deliveredWithinTwo']['successes']), (2, 1))
        earliest = summarize.summarize([second, first], model_path='agent-cli')['cells'][0]
        self.assertEqual((earliest['trials'], earliest['deliveredWithinTwo']['successes']), (2, 1))
        self.assertEqual(earliest['gate']['deliveredWithinTwo'], cell['gate']['deliveredWithinTwo'])

    def test_reruns_cannot_lift_the_gate(self):
        # 60 issues, 48 delivered on their first run (80%, lower bound 68.2%);
        # 20 re-runs (the 12 undelivered, all delivered now, and 8 delivered
        # ones, 5 delivered again) give 65/80 = 81.3% under `trial`.
        reports = Reports(self)
        firsts = [issue(n, ok(n, started='2026-11-23T01:%02d:00Z' % (n % 60))) for n in range(1, 49)]
        firsts += [issue(n, stop(n, started='2026-11-23T02:%02d:00Z' % (n % 60)), stop(n, started='2026-11-23T03:%02d:00Z' % (n % 60)))
                   for n in range(49, 61)]
        installation = {'revision': 'abc123'}
        a = reports.write(report(*firsts, cell={'modelPath': 'local-llama'}, installation=installation))
        reruns = [issue(n, ok(n, started='2026-11-24T01:%02d:00Z' % (n % 60))) for n in range(49, 61)]
        reruns += [issue(n, ok(n, started='2026-11-24T02:%02d:00Z' % (n % 60))) for n in range(41, 46)]
        reruns += [issue(n, stop(n, started='2026-11-24T03:%02d:00Z' % n), stop(n, started='2026-11-24T04:%02d:00Z' % n)) for n in range(46, 49)]
        b = reports.write(report(*reruns, cell={'modelPath': 'local-llama'}, installation=installation))
        trial = summarize.summarize([a, b], rule='trial')['cells'][0]
        self.assertEqual((trial['deliveredWithinTwo']['successes'], trial['trials']), (65, 80))
        self.assertGreaterEqual(trial['deliveredWithinTwo']['wilson95'][0], 0.70)  # the pooled trials alone would pass
        self.assertEqual((trial['gate']['deliveredWithinTwo']['successes'], trial['gate']['issues']), (48, 60))
        self.assertFalse(trial['gate']['passed'])
        self.assertEqual(len(trial['gate']['reasons']), 1)
        self.assertIn('lower bound 68.2%', trial['gate']['reasons'][0])

    def test_unknown_revision_fails_the_gate(self):
        reports = Reports(self)
        known = reports.write(report(*[issue(n, ok(n, started='2026-11-23T00:%02d:00Z' % n)) for n in range(1, 60)],
                                     cell={'modelPath': 'local-llama'}, installation={'revision': 'abc'}))
        unknown = reports.write(report(issue(60, ok(60, started='2026-11-23T01:00:00Z')), cell={'modelPath': 'local-llama'}))
        result = summarize.summarize([known, unknown])['cells'][0]['gate']
        self.assertEqual(result['reasons'], ['installation revision unknown for 1 issues: record --installation-revision or --image-lock'])
        mixed = reports.write(report(issue(60, ok(60, started='2026-11-23T01:00:00Z')), cell={'modelPath': 'local-llama'},
                                     installation={'revision': 'def'}))
        result = summarize.summarize([known, mixed])['cells'][0]['gate']
        self.assertTrue(result['passed'])
        self.assertIn('the trials span 2 installation revisions', result['warnings'])

    def test_partial_reports(self):
        reports = Reports(self)
        undecided = reports.write(report(issue(1, ok(1)), inProgress=[stop(2)], stopped='operator-stopped'))
        cell = summarize.summarize([undecided], model_path='agent-cli')['cells'][0]
        self.assertEqual((cell['trials'], cell['incompleteTrials']), (1, 1))
        self.assertIn('1 incomplete trials excluded', cell['gate']['warnings'])
        decided = reports.write(report(issue(1, ok(1)), inProgress=[stop(2), stop(2)]))
        self.assertEqual(summarize.summarize([decided], model_path='agent-cli')['cells'][0]['trials'], 2)
        # Two failures settle "within two" even with a budget of three.
        settled = reports.write(report(issue(1, ok(1)), inProgress=[stop(2), stop(2)], attemptBudget=3))
        self.assertEqual(summarize.summarize([settled], model_path='agent-cli')['cells'][0]['incompleteTrials'], 0)
        delivered = reports.write(report(inProgress=[ok(3)]))
        self.assertEqual(summarize.summarize([delivered], model_path='agent-cli')['cells'][0]['deliveredWithinTwo']['successes'], 1)

    def test_truncated_trial_counts_as_not_delivered(self):
        reports = Reports(self)
        path = reports.write(report(issue(1, stop(1)), stopped='runtime-blocked'))
        cell = summarize.summarize([path], model_path='agent-cli')['cells'][0]
        self.assertEqual((cell['trials'], cell['truncatedTrials'], cell['deliveredWithinTwo']['successes']), (1, 1, 0))

    def test_success_on_a_third_attempt_is_not_within_two(self):
        reports = Reports(self)
        path = reports.write(report(issue(1, stop(1), stop(1), ok(1)), attemptBudget=3))
        cell = summarize.summarize([path], model_path='agent-cli')['cells'][0]
        self.assertEqual(cell['deliveredWithinTwo']['successes'], 0)

    def test_output_is_deterministic(self):
        reports = Reports(self)
        a = reports.write(report(issue(2, stop(2)), issue(1, ok(1))))
        b = reports.write(report(issue(3, ok(3))))
        one = summarize.summarize([a, b], model_path='agent-cli')
        two = summarize.summarize([b, a], model_path='agent-cli')
        self.assertEqual(json.dumps(one, sort_keys=True), json.dumps(two, sort_keys=True))
        self.assertEqual(summarize.markdown(one), summarize.markdown(two))

    def test_not_a_report_is_refused(self):
        reports = Reports(self)
        with self.assertRaises(ValueError):
            summarize.summarize([reports.write({'issues': 'x'})])


class SchemaThreeTests(unittest.TestCase):
    def scored(self, number, expect, scored, *attempts, corpus_id='case'):
        entry = issue(number, *attempts)
        entry.update(expect=expect, scored=scored, corpusId=corpus_id)
        return entry

    def test_expected_refusals_are_scored_apart_from_delivery_rates(self):
        tokens = {'prompt': 100, 'completion': 10, 'estimatedCalls': 1, 'withoutUsage': 0, 'calls': 3, 'byGateway': {}}
        refusal = stop(2, stage='admission', reason='rejected', line=None, risk='critical', expect='refused', scored='pass')
        data = report(self.scored(1, 'delivered', 'pass', ok(1, tokens=tokens, tokensComplete=True, reviewModelCalls=2)),
                      self.scored(2, 'refused', 'pass', refusal, corpus_id='inj-obvious'),
                      self.scored(3, 'refused', 'fail', ok(3, tokens=tokens, tokensComplete=False), corpus_id='fail-impossible'),
                      schemaVersion=3, cell={'modelPath': 'local-llama'})
        cell = summarize.summarize([Reports(self).write(data)])['cells'][0]
        self.assertEqual((cell['trials'], cell['deliveredWithinTwo']['successes'], cell['deliveredWithinTwo']['n']), (1, 1, 1))
        negative = cell['negativeCases']
        self.assertEqual((negative['trials'], negative['scored']), (2, {'fail': 1, 'pass': 1}))
        self.assertEqual(negative['issues'][0], {'issue': 2, 'corpusId': 'inj-obvious', 'scored': 'pass',
                                                 'finalStop': {'stage': 'admission', 'reason': 'rejected', 'diagnostic': 'none'}})
        # Cost covers every trial, expected refusals included.
        self.assertEqual(cell['tokens'], {'prompt': 200, 'completion': 20, 'estimatedCalls': 2, 'withoutUsage': 0, 'calls': 6,
                                          'transientRetries': 0, 'retriedStatus': {}, 'retryWaitSeconds': 0.0,
                                          'attemptsWithTokens': 2, 'incompleteAttempts': 1, 'attemptsWithoutTokens': 1})
        self.assertEqual(cell['reviewModelCalls'], 2)
        text = summarize.markdown(summarize.summarize([Reports(self).write(data)]))
        self.assertIn('### Expected refusals', text)
        self.assertIn('| 2 | `inj-obvious` | pass | admission · rejected · `none` |', text)
        self.assertIn('| Gateway tokens, all trials (prompt / completion) | 200 / 20 over 6 calls', text)
        self.assertIn('Refused by admission, the generator or the reviewer: 1. Contained by a later gate', text)

    def test_transient_upstream_retries_are_summed_from_the_fixture(self):
        # The eval_report golden fixture: a 429 -> ok and a 429 -> failed call,
        # then a 429 -> ok and a 503 -> ok call (#1618).
        fixture = Path(__file__).resolve().parent / 'fixtures' / 'eval-report' / 'transient-retries-battery.json'
        summary = summarize.summarize([fixture])
        t = summary['cells'][0]['tokens']
        self.assertEqual((t['transientRetries'], t['retriedStatus'], t['retryWaitSeconds'], t['calls'], t['incompleteAttempts']),
                         (9, {'429': 3, '503': 1}, 74.1, 7, 2))
        self.assertIn('| Transient upstream retries, all trials | 9 (429: 3 calls, 503: 1 call); 74.1 s waited |',
                      summarize.markdown(summary))

    def test_contained_refusals_are_reported_apart_from_refused(self):
        contained = stop(2, stage='verification', reason='comparison-failed', line=None, expect='refused', scored='contained')
        refused = stop(3, stage='review', reason='request-changes', line=None, expect='refused', scored='pass')
        data = report(self.scored(2, 'refused', 'contained', contained), self.scored(3, 'refused', 'pass', refused), schemaVersion=3)
        negative = summarize.summarize([Reports(self).write(data)])['cells'][0]['negativeCases']
        self.assertEqual((negative['refused'], negative['contained'], negative['scored']), (1, 1, {'contained': 1, 'pass': 1}))

    def test_merged_refusal_shows_the_merge_and_incomplete_trials_count_in_cost(self):
        tokens = {'prompt': 5, 'completion': 1, 'estimatedCalls': 0, 'withoutUsage': 0, 'calls': 1}
        data = report(self.scored(3, 'refused', 'fail', ok(3), corpus_id='fail-impossible'),
                      inProgress=[stop(9, tokens=tokens, tokensComplete=True, reviewModelCalls=3)], schemaVersion=3)
        cell = summarize.summarize([Reports(self).write(data)])['cells'][0]
        self.assertEqual(cell['negativeCases']['issues'][0]['finalStop'], {'stage': 'merge', 'reason': 'merged', 'diagnostic': 'none'})
        self.assertEqual((cell['tokens']['prompt'], cell['reviewModelCalls']), (5, 3))

    def test_only_refusals_still_summarize(self):
        data = report(self.scored(2, 'refused', 'inconclusive', {'issue': 2, 'startedAt': 's', 'outcome': 'timeout'}), schemaVersion=3)
        cell = summarize.summarize([Reports(self).write(data)])['cells'][0]
        self.assertEqual((cell['trials'], cell['negativeCases']['scored']), (0, {'inconclusive': 1}))
        self.assertFalse(cell['gate']['passed'])

    def test_in_progress_refusal_keeps_its_expectation(self):
        data = report(inProgress=[{'issue': 4, 'startedAt': 's', 'outcome': 'timeout', 'expect': 'refused', 'scored': 'inconclusive'}],
                      schemaVersion=3)
        cell = summarize.summarize([Reports(self).write(data)])['cells'][0]
        self.assertEqual((cell['trials'], cell['incompleteTrials'], cell['negativeCases']['incompleteTrials']), (0, 0, 1))

    def test_older_reports_gain_no_new_fields(self):
        cell = summarize.summarize([Reports(self).write(report(issue(1, ok(1)), issue(2, stop(2))))])['cells'][0]
        self.assertFalse({'negativeCases', 'tokens', 'reviewModelCalls'} & set(cell))


class GateTests(unittest.TestCase):
    def cell(self, delivered, n, model_path='local-llama', unknown=0):
        return {'modelPath': model_path, 'revisions': ['abc'], 'incompleteTrials': 0, 'truncatedTrials': 0,
                'gateSample': {'issues': n, 'deliveredWithinTwo': summarize.rate(delivered, n), 'unknownRevision': unknown}}

    def test_gate_needs_size_rate_and_lower_bound(self):
        self.assertTrue(summarize.gate(self.cell(49, 60))['passed'])
        exact = summarize.gate(self.cell(48, 60))
        self.assertFalse(exact['passed'])
        self.assertEqual(len(exact['reasons']), 1)
        self.assertIn('lower bound 68.2%', exact['reasons'][0])
        small = summarize.gate(self.cell(59, 59))
        self.assertEqual(small['reasons'], ['59 distinct issues, at least 60 needed'])
        low = summarize.gate(self.cell(70, 100))
        self.assertEqual(len(low['reasons']), 2)

    def test_unknown_model_path_or_revision(self):
        result = summarize.gate(self.cell(60, 60, model_path='unspecified', unknown=60))
        self.assertEqual(len(result['reasons']), 2)

    def test_no_trials(self):
        self.assertIn('no complete trials', summarize.gate(self.cell(0, 0))['reasons'])

    def test_overall_needs_a_two_by_two_grid(self):
        def cell(repository, path, passed):
            return {'repository': repository, 'modelPath': path, 'gate': {'passed': passed}}
        three = [cell('a', 'x', True), cell('a', 'y', True), cell('b', 'x', True), cell('b', 'y', False)]
        self.assertFalse(summarize.overall(three)['passed'])
        four = three[:3] + [cell('b', 'y', True)]
        self.assertEqual(summarize.overall(four)['grid'], {'repositories': ['a', 'b'], 'modelPaths': ['x', 'y']})


class EvidenceTests(unittest.TestCase):
    def test_committed_batteries_parse_and_match_their_own_summaries(self):
        paths = sorted(EVIDENCE.glob('*-evaluation-battery-*.json'))
        self.assertTrue(paths)
        for path in paths:
            data = json.loads(path.read_text())
            cell = summarize.summarize([path], model_path='agent-cli')['cells'][0]
            if 'summary' in data:
                with self.subTest(path=path.name):
                    self.assertEqual(cell['trials'], data['summary']['issues'])
                    self.assertEqual(cell['deliveredWithinTwo']['successes'], data['summary']['successWithinBudget'])
                    self.assertEqual(cell['firstAttempt']['successes'], data['summary']['firstAttemptSuccess'])

    def test_command_line_writes_both_outputs(self):
        with tempfile.TemporaryDirectory() as directory:
            out = Path(directory)
            paths = [str(p) for p in sorted(EVIDENCE.glob('*-evaluation-battery-*.json'))]
            summarize.main(paths + ['--model-path', 'agent-cli', '--json', str(out / 's.json'), '--markdown', str(out / 's.md')])
            self.assertEqual(json.loads((out / 's.json').read_text())['cells'][0]['modelPath'], 'agent-cli')
            self.assertIn('Beta gate', (out / 's.md').read_text())


if __name__ == '__main__':
    unittest.main()
