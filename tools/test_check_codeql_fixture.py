"""Tests for tools/check_codeql_fixture.py (#1827): the comparison, without the CodeQL CLI.

The real run (CLI, database, queries) is the 'SecretRef CodeQL fixture' step of the codeql (python) job.
"""
from pathlib import Path
import tempfile
import unittest
from unittest import mock

import check_codeql_fixture as fixture

LOG = 'py/clear-text-logging-sensitive-data'
STORE = 'py/clear-text-storage-sensitive-data'
HASH = 'py/weak-sensitive-data-hashing'
RULES = {LOG, STORE, HASH}


def sarif(results, rules=RULES):
    return {'runs': [{'tool': {'driver': {'rules': [{'id': rule} for rule in sorted(rules)]}},
                      'results': [{'ruleId': rule, 'locations': [{'physicalLocation': {
                          'artifactLocation': {'uri': uri}, 'region': {'startLine': line}}}]}
                                  for uri, line, rule in results]}]}


class ExpectationTests(unittest.TestCase):
    def test_markers_are_read_per_line(self):
        with tempfile.TemporaryDirectory() as root:
            path = Path(root, 'cases.py')
            path.write_text('a = 1\nprint(x)  # codeql-expect: %s\nf(y)  #codeql-expect: %s, %s\n'
                            'g()  # codeql-expect: Not A Rule\n' % (LOG, STORE, HASH))
            expected, findings = fixture.expectations([path])
        self.assertEqual(expected, {('cases.py', 2): {LOG}, ('cases.py', 3): {STORE, HASH}})
        self.assertEqual(findings, ['cases.py:4: malformed codeql-expect marker'])

    def test_the_committed_fixture_exercises_every_query(self):
        expected, findings = fixture.expectations(sorted(fixture.FIXTURE.glob('*.py')))
        self.assertEqual(findings, [])
        self.assertEqual(set().union(*expected.values()), set(fixture.QUERIES.values()))
        self.assertTrue(all(path.exists() for path in fixture.SUPPORT))


class CompareTests(unittest.TestCase):
    expected = {('cases.py', 10): frozenset({LOG}), ('cases.py', 20): frozenset({STORE}),
                ('cases.py', 30): frozenset({HASH})}
    matching = [('cases.py', 10, LOG), ('cases.py', 20, STORE), ('src/cases.py', 30, HASH)]

    def check(self, document):
        actual, ran, findings = fixture.actual_results(document)
        return findings + fixture.compare(self.expected, actual, ran, RULES)

    def test_exact_match_passes(self):
        self.assertEqual(self.check(sarif(self.matching)), [])

    def test_a_missing_real_value_alert_fails(self):
        self.assertEqual(self.check(sarif(self.matching[1:])),
                         ['cases.py:10: expected %s, not reported (a real value is no longer detected)' % LOG])

    def test_an_alert_on_a_secret_name_line_fails(self):
        self.assertEqual(self.check(sarif(self.matching + [('cases.py', 5, LOG)])),
                         ['cases.py:5: unexpected %s (a Secret-name case is reported again)' % LOG])

    def test_the_right_line_with_the_wrong_rule_fails(self):
        self.assertEqual(len(self.check(sarif([('cases.py', 10, STORE)] + self.matching[1:]))), 2)

    def test_a_query_that_did_not_run_fails(self):
        self.assertIn('%s: query did not run' % HASH, self.check(sarif(self.matching[:2], rules={LOG, STORE})))

    def test_a_query_no_marker_exercises_fails(self):
        actual, ran, _ = fixture.actual_results(sarif(self.matching[:2]))
        expected = {key: rules for key, rules in self.expected.items() if HASH not in rules}
        self.assertEqual(fixture.compare(expected, actual, ran, RULES),
                         ['%s: no codeql-expect marker exercises it' % HASH])

    def test_unreadable_sarif_fails_closed(self):
        for document in ({}, {'runs': []}, [], None):
            with self.subTest(document=document):
                self.assertIn('sarif: no run', self.check(document))
        broken = sarif(self.matching)
        broken['runs'][0]['results'].append({'ruleId': LOG, 'locations': []})
        self.assertIn('sarif: a result without a rule, file and line', self.check(broken))


class MainTests(unittest.TestCase):
    def test_a_failing_cli_fails(self):
        with mock.patch('sys.stdout'):
            self.assertEqual(fixture.main(['--codeql', '/nonexistent/codeql']), 1)


if __name__ == '__main__':
    unittest.main()
