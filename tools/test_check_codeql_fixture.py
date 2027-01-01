"""Tests for tools/check_codeql_fixture.py (#1827): the comparison, without the CodeQL CLI.

The real run (CLI, database, queries) is the 'SecretRef CodeQL fixture' step of the codeql (python) job.
"""
import json
import os
from pathlib import Path
import re
import sys
import tempfile
import textwrap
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
                            'g()  # codeql-expect: Not A Rule\nh()  # codeql-residual: %s\n'
                            'i()  # codeql-residual:\n' % (LOG, STORE, HASH, LOG))
            expected, residual, findings = fixture.expectations([path])
        self.assertEqual(expected, {('cases.py', 2): {LOG}, ('cases.py', 3): {STORE, HASH}})
        self.assertEqual(residual, {('cases.py', 5): {LOG}})
        self.assertEqual(findings, ['cases.py:4: malformed codeql-expect marker',
                                    'cases.py:6: malformed codeql-residual marker'])

    def test_the_committed_fixture_exercises_every_query(self):
        expected, residual, findings = fixture.expectations(sorted(fixture.FIXTURE.glob('*.py')))
        self.assertEqual(findings, [])
        self.assertEqual(set().union(*expected.values()), set(fixture.QUERIES.values()))
        self.assertTrue(residual)
        self.assertTrue(all(path.exists() for path in fixture.SUPPORT))
        self.assertEqual(fixture.case_findings(sorted(fixture.FIXTURE.glob('*.py'))), [])

    def case_findings_after(self, old, new):
        text = (fixture.FIXTURE / 'cases.py').read_text()
        self.assertEqual(text.count(old), 1, old)
        with tempfile.TemporaryDirectory() as root:
            path = Path(root, 'cases.py')
            path.write_text(text.replace(old, new))
            return fixture.case_findings([path])

    def test_weakening_the_fixture_is_a_finding(self):
        expect = '# codeql-expect: %s' % LOG
        cases = {
            'expect case turned residual': (
                "admin_password))  " + expect, "admin_password))  # codeql-residual: %s" % LOG,
                ['real_value_next_to_a_secret_ref_is_reported: pinned codeql-expect case is missing',
                 'real_value_next_to_a_secret_ref_is_reported: codeql-residual marker on a case that is not pinned '
                 'as residual']),
            'expect case deleted': (
                "    print('the password is %s' % password)  " + expect + "\n", "",
                ['real_password_is_reported: pinned codeql-expect case is missing']),
            'expect marker dropped': (
                "    print('the value is %s' % holder.name)  " + expect, "    print('the value is %s' % holder.name)",
                ['real_value_stored_in_another_object_is_reported: pinned codeql-expect case is missing']),
            'expect rule changed': (
                "        output.write(password)  # codeql-expect: py/clear-text-storage-sensitive-data",
                "        output.write(password)  # codeql-expect: %s" % LOG,
                ["real_value_stored_is_reported: codeql-expect rules ['%s'], pinned "
                 "['py/clear-text-storage-sensitive-data']" % LOG]),
            'residual marker on a Secret-name line': (
                "        steps.append('keep Secret %s/%s' % (NAMESPACE, name))",
                "        steps.append('keep Secret %s/%s' % (NAMESPACE, name))  # codeql-residual: " + LOG,
                ['secret_names_through_secret_ref: codeql-residual marker on a case that is not pinned as '
                 'residual']),
            'residual case deleted': (
                "    print('the Secret is %s' % type(SIM_SECRET)(password).name)  # codeql-residual: " + LOG,
                "    print('the Secret is %s' % type(SIM_SECRET)(password).name)",
                ['value_through_type_of_an_instance: pinned codeql-residual case is missing']),
            'second marker in a case': (
                "    password = getpass.getpass()\n    print('the password is %s'",
                "    password = getpass.getpass()  " + expect + "\n    print('the password is %s'",
                ['second codeql-expect marker in real_password_is_reported']),
            'marker outside a case function': (
                "NAMESPACE = 'example'", "NAMESPACE = 'example'  " + expect,
                ['codeql-expect marker outside a case function']),
        }
        for label, (old, new, wanted) in cases.items():
            with self.subTest(label):
                # Line numbers move with the edit; the finding names the case.
                self.assertEqual([re.sub(r'^cases\.py:\d+: ', '', finding)
                                  for finding in self.case_findings_after(old, new)], wanted)

    def test_the_analysis_excludes_exactly_the_files_the_check_reads(self):
        config = (fixture.ROOT / '.github' / 'codeql' / 'codeql-config.yml').read_text()
        entries = [line.strip()[2:].strip("'") for line in config.splitlines() if 'fixtures' in line
                   and line.strip().startswith('- ')]
        self.assertEqual(entries, [fixture.FIXTURE.relative_to(fixture.ROOT).as_posix() + '/*.py'])
        self.assertEqual(sorted(fixture.FIXTURE.rglob('*.py')), sorted(fixture.FIXTURE.glob('*.py')))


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

    def test_a_residual_line_may_or_may_not_be_reported_but_nothing_else(self):
        residual = {('cases.py', 40): frozenset({LOG})}
        for extra in ([], [('cases.py', 40, LOG)]):
            with self.subTest(extra=extra):
                actual, ran, _ = fixture.actual_results(sarif(self.matching + extra))
                self.assertEqual(fixture.compare(self.expected, actual, ran, RULES, residual), [])
        actual, ran, _ = fixture.actual_results(sarif(self.matching + [('cases.py', 40, STORE)]))
        self.assertEqual(fixture.compare(self.expected, actual, ran, RULES, residual),
                         ['cases.py:40: unexpected %s (a Secret-name case is reported again)' % STORE])

    def test_unreadable_sarif_fails_closed(self):
        for document in ({}, {'runs': []}, [], None):
            with self.subTest(document=document):
                self.assertIn('sarif: no run', self.check(document))
        broken = sarif(self.matching)
        broken['runs'][0]['results'].append({'ruleId': LOG, 'locations': []})
        self.assertIn('sarif: a result without a rule, file and line', self.check(broken))


FAKE_CLI = textwrap.dedent("""\
    import os, pathlib, shutil, sys
    args = sys.argv[1:]
    log = pathlib.Path(os.environ['FAKE_CODEQL_LOG'])
    log.write_text(log.read_text() + ' '.join(args[:2]) + '\\n' if log.exists() else ' '.join(args[:2]) + '\\n')
    if args[:2] == ['database', 'create']:
        pathlib.Path(args[2]).mkdir()
        sys.exit(0)
    if args[:2] == ['database', 'analyze']:
        source = os.environ['FAKE_SARIF']
        if source == 'fail':
            sys.exit(2)
        shutil.copy(source, args[args.index('--output') + 1])
        sys.exit(0)
    sys.exit(3)
""")


class MainTests(unittest.TestCase):
    def test_a_failing_cli_fails(self):
        with mock.patch('sys.stdout'):
            self.assertEqual(fixture.main(['--codeql', '/nonexistent/codeql']), 1)

    def run_main(self, results, rules=RULES, raw=None, fail=False):
        """main() end to end against a fake CLI that returns the given SARIF; (exit status, output)."""
        with tempfile.TemporaryDirectory() as root:
            cli = Path(root, 'codeql')
            cli.write_text('#!' + sys.executable + '\n' + FAKE_CLI)
            cli.chmod(0o755)
            document = Path(root, 'fake.sarif')
            document.write_text(raw if raw is not None else json.dumps(sarif(results, rules)))
            env = {'FAKE_SARIF': 'fail' if fail else str(document), 'FAKE_CODEQL_LOG': str(Path(root, 'log'))}
            with mock.patch.dict(os.environ, env), mock.patch('sys.stdout') as stdout:
                status = fixture.main(['--codeql', str(cli)])
            output = ''.join(call.args[0] for call in stdout.write.call_args_list)
            return status, output, Path(root, 'log').read_text()

    def committed(self):
        expected, _, _ = fixture.expectations(sorted(fixture.FIXTURE.glob('*.py')))
        return [(name, line, rule) for (name, line), rules in sorted(expected.items()) for rule in rules]

    def test_main_passes_on_the_committed_expectations(self):
        status, output, log = self.run_main(self.committed())
        self.assertEqual(status, 0, output)
        self.assertIn('expected alert line(s) reported', output)
        self.assertEqual(log, 'database create\ndatabase analyze\n')

    def test_main_fails_when_a_real_value_alert_disappears(self):
        status, output, _ = self.run_main(self.committed()[1:])
        self.assertEqual(status, 1)
        self.assertIn('not reported (a real value is no longer detected)', output)

    def test_main_fails_on_an_unexpected_alert(self):
        status, output, _ = self.run_main(self.committed() + [('cases.py', 1, LOG)])
        self.assertEqual(status, 1)
        self.assertIn('cases.py:1: unexpected', output)

    def test_main_fails_when_an_expect_case_is_downgraded_to_residual(self):
        # The SARIF still reports the line, so only the case pins can catch this (B19).
        text = (fixture.FIXTURE / 'cases.py').read_text()
        old = "admin_password))  # codeql-expect: " + LOG
        self.assertEqual(text.count(old), 1)
        with tempfile.TemporaryDirectory() as root:
            Path(root, 'cases.py').write_text(text.replace(old, "admin_password))  # codeql-residual: " + LOG))
            with mock.patch.object(fixture, 'FIXTURE', Path(root)):
                status, output, _ = self.run_main(self.committed())
        self.assertEqual(status, 1)
        self.assertIn('real_value_next_to_a_secret_ref_is_reported: pinned codeql-expect case is missing', output)

    def test_main_fails_on_unreadable_sarif_and_a_failing_analysis(self):
        status, output, _ = self.run_main([], raw='{not json')
        self.assertEqual((status, output.strip()), (1, 'sarif: unreadable: JSONDecodeError'))
        status, output, log = self.run_main(self.committed(), fail=True)
        self.assertEqual(status, 1)
        self.assertTrue(output.startswith('codeql: '), output)
        self.assertEqual(log, 'database create\ndatabase analyze\n')


if __name__ == '__main__':
    unittest.main()
