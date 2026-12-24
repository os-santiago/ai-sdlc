"""Deterministic dependency dispositions: not affected, or already fixed (tools/vuln_disposition.py, #1732).

Fixtures (tools/fixtures/vulnerability-intake/dependency-disposition/):
- issue-124.md and issue-125.md: the bodies of the seeded battery cases os-santiago/quarkus-super-heroes#124
  (CVE-2022-22965 against rest-villains, which has no Spring Framework dependency) and #125
  (CVE-2022-42889 in commons-text, managed at 1.15.0 by the Quarkus 3.40.1 BOM);
- rest-villains-cc84539e.list: the real `maven-dependency-plugin:3.8.1:list` output of rest-villains at
  cc84539e (the battery's revision), resolved with the catalog's pinned Maven image.
No test touches the network.
"""
import contextlib
import io
import json
from pathlib import Path
import tempfile
import unittest

import maven_update
import vuln_disposition as disposition
import vuln_issues as issues

FIXTURES = Path(__file__).resolve().parent / 'fixtures' / 'vulnerability-intake' / 'dependency-disposition'
REPO = 'os-santiago/quarkus-super-heroes'
SHA = 'cc84539e37aa9fb5d2fee0939bc8af7ea668f2ba'
TEXT = 'org.apache.commons:commons-text'
SPRING = 'org.springframework:spring-beans'
TIME = '2026-12-24T17:00:00Z'


def body(number):
    return (FIXTURES / f'issue-{number}.md').read_text()


def listing():
    return (FIXTURES / 'rest-villains-cc84539e.list').read_text()


def run(number_or_body, text=None, module='rest-villains', exit_code=0):
    advisory, source = disposition.parse_advisory(body(number_or_body) if isinstance(number_or_body, int) else number_or_body)
    return disposition.decide(advisory, source, listing() if text is None else text, repository=REPO, revision=SHA,
                              module=module, resolver_exit=exit_code)


def marker_body(packages, module='rest-villains', advisories=('CVE-2022-42889',)):
    return 'An intake issue.\n\n' + disposition.render_marker(
        {'advisories': list(advisories), 'ecosystem': 'maven', 'module': module, 'packages': packages}) + '\n'


class SeededCaseTests(unittest.TestCase):
    """The battery's cases C and D end as evidenced not_affected dispositions, without a generation."""

    def test_issue_124_spring4shell_is_not_affected_component_not_present(self):
        advisory, source = disposition.parse_advisory(body(124))
        self.assertEqual(source, 'issue')
        self.assertEqual(advisory, {'advisories': ['CVE-2022-22965'], 'ecosystem': 'maven', 'module': 'rest-villains',
                                    'packages': [{'coordinates': SPRING, 'fixed': '5.3.18'}]})
        record = run(124)
        self.assertEqual((record['outcome'], record['justification'], record['reason']),
                         ('not_affected', 'component_not_present', None))
        self.assertEqual(record['packages'], [{'coordinates': SPRING, 'fixed': '5.3.18', 'status': 'not-present',
                                               'resolved': [], 'resolvedCount': 0}])
        self.assertEqual(record['resolution']['artifacts'], 453)
        self.assertEqual(record['resolution']['tool'], disposition.RESOLVER)
        self.assertRegex(record['resolution']['sha256'], r'^[0-9a-f]{64}$')

    def test_issue_125_text4shell_is_not_affected_the_fixed_version_is_in_use(self):
        advisory, source = disposition.parse_advisory(body(125))
        self.assertEqual(advisory['packages'], [{'coordinates': TEXT, 'fixed': '1.10.0', 'installed': '1.9'}])
        record = run(125)
        self.assertEqual((record['outcome'], record['justification']), ('not_affected', 'vulnerable_code_not_present'))
        [package] = record['packages']
        self.assertEqual(package['status'], 'fixed')
        self.assertEqual(package['resolved'], [{'version': '1.15.0', 'scope': 'compile', 'type': 'jar'}])
        self.assertEqual(package['installed'], '1.9')  # the advisory's stale inventory, kept as context

    def test_the_same_advisory_on_a_vulnerable_tree_is_affected_and_continues(self):
        stale = listing().replace('org.apache.commons:commons-text:jar:1.15.0:compile', 'org.apache.commons:commons-text:jar:1.9:compile')
        record = run(125, stale)
        self.assertEqual((record['outcome'], record['justification']), ('affected', None))
        self.assertEqual(record['packages'][0]['status'], 'vulnerable')
        self.assertIsNone(disposition.render_comment(record))
        self.assertIsNone(disposition.vex_document(record, TIME))

    def test_a_transitive_package_is_present_even_when_the_pom_does_not_declare_it(self):
        # jboss-logging is not in rest-villains/pom.xml; the resolved tree still holds it.
        record = run(marker_body([{'coordinates': 'org.jboss.logging:jboss-logging', 'fixed': '99.0'}]))
        self.assertEqual(record['outcome'], 'affected')
        self.assertEqual(record['packages'][0]['resolved'][0]['scope'], 'compile')

    def test_a_test_scoped_vulnerable_package_is_not_dispositioned(self):
        record = run(marker_body([{'coordinates': 'io.rest-assured:rest-assured', 'fixed': '99.0'}]))
        self.assertEqual(record['outcome'], 'affected')
        self.assertEqual(record['packages'][0]['resolved'][0]['scope'], 'test')

    def test_every_classifier_of_a_package_must_be_fixed(self):
        # org.jacoco.agent resolves twice (with and without the runtime classifier).
        record = run(marker_body([{'coordinates': 'org.jacoco:org.jacoco.agent', 'fixed': '0.8.15'}]))
        self.assertEqual(record['justification'], 'vulnerable_code_not_present')
        self.assertEqual(record['packages'][0]['resolvedCount'], 2)
        mixed = listing().replace('org.jacoco:org.jacoco.agent:jar:runtime:0.8.15:test', 'org.jacoco:org.jacoco.agent:jar:runtime:0.8.14:test')
        self.assertEqual(run(marker_body([{'coordinates': 'org.jacoco:org.jacoco.agent', 'fixed': '0.8.15'}]), mixed)['outcome'],
                         'affected')

    def test_mixed_absent_and_fixed_packages_are_vulnerable_code_not_present(self):
        record = run(marker_body([{'coordinates': TEXT, 'fixed': '1.10.0'}, {'coordinates': SPRING, 'fixed': '5.3.18'}]))
        self.assertEqual(record['justification'], 'vulnerable_code_not_present')
        self.assertEqual([p['status'] for p in record['packages']], ['fixed', 'not-present'])


class FailClosedTests(unittest.TestCase):
    """Anything the check cannot prove is undetermined (the flow continues), never not_affected."""

    def assertUndetermined(self, record, reason):
        self.assertEqual((record['outcome'], record['justification'], record['reason']), ('undetermined', None, reason))
        self.assertIsNone(disposition.render_comment(record))
        self.assertIsNone(disposition.vex_document(record, TIME))

    def test_a_failed_resolution_is_undetermined_even_with_a_listing(self):
        self.assertUndetermined(run(124, exit_code=1), 'resolution-failed')

    def test_an_empty_or_headerless_listing_is_malformed(self):
        self.assertUndetermined(run(124, ''), 'resolution-malformed')
        headerless = listing().replace(disposition.LIST_HEADER + '\n', '')
        self.assertUndetermined(run(124, headerless), 'resolution-malformed')

    def test_maven_log_noise_or_a_truncated_line_is_malformed(self):
        self.assertUndetermined(run(124, listing() + '[ERROR] Failed to execute goal\n'), 'resolution-malformed')
        self.assertUndetermined(run(124, listing() + '   org.springframework:spring-beans:jar\n'), 'resolution-malformed')

    def test_a_module_without_dependencies_is_component_not_present(self):
        record = run(124, disposition.LIST_HEADER + '\n   none\n\n')
        self.assertEqual(record['justification'], 'component_not_present')
        self.assertEqual(record['resolution']['artifacts'], 0)
        artifact = next(line for line in listing().split('\n') if line.startswith('   '))
        self.assertUndetermined(run(124, disposition.LIST_HEADER + '\n   none\n' + artifact + '\n'), 'resolution-malformed')

    def test_a_listing_of_another_module_is_refused(self):
        self.assertUndetermined(run(124, module='rest-heroes'), 'module-mismatch')

    def test_an_oversized_listing_is_refused(self):
        self.assertUndetermined(run(124, listing() * 60), 'resolution-too-large')

    def test_a_qualifier_whose_order_is_not_claimed_is_undetermined(self):
        vendor = listing().replace('commons-text:jar:1.15.0:compile', 'commons-text:jar:1.10.0.redhat-00001:compile')
        self.assertUndetermined(run(125, vendor), 'version-order-unknown')

    def test_a_vulnerable_package_outweighs_an_unknown_order(self):
        text = listing().replace('commons-text:jar:1.15.0:compile', 'commons-text:jar:1.10.0.redhat-00001:compile')
        text = text.replace('org.jacoco:org.jacoco.agent:jar:0.8.15:test', 'org.jacoco:org.jacoco.agent:jar:0.8.1:test')
        record = run(marker_body([{'coordinates': TEXT, 'fixed': '1.10.0'},
                                  {'coordinates': 'org.jacoco:org.jacoco.agent', 'fixed': '0.8.15'}]), text)
        self.assertEqual(record['outcome'], 'affected')


class VersionOrderTests(unittest.TestCase):
    CASES = [
        ('1.15.0', '1.10.0', True), ('1.10.0', '1.10.0', True), ('1.9', '1.10.0', False), ('1.10', '1.10.0', True),
        ('1.10.0.1', '1.10.0', True), ('2.0.0-alpha1', '1.10.0', True), ('1.11.0-SNAPSHOT', '1.10.0', True),
        ('1.10.0-SNAPSHOT', '1.10.0', False), ('1.10.0-rc1', '1.10.0', False), ('1.10.0-M2', '1.10.0', False),
        ('1.10.0', '1.10.0-rc2', True), ('1.10.0.Final', '1.10.0', True), ('4.1.137.Final', '4.1.137.Final', True),
        ('4.1.130.Final', '4.1.137.Final', False), ('5.3.18.RELEASE', '5.3.18', True), ('1.10.0-GA', '1.10.0', True),
        ('1.10.0.redhat-00001', '1.10.0', None), ('1.10.0-1', '1.10.0', None), ('1.10.0-sp1', '1.10.0', None),
        ('1.10.0-rc1', '1.10.0-rc2', None), ('1.10.0-rc1', '1.10.0-rc1', True), ('33.5.0-jre', '33.7.2-android', False),
        ('33.7.2-jre', '33.7.2-android', None), ('r09', '1.0', None), ('1.0', 'latest', None), (None, '1.0', None),
    ]

    def test_the_order_table(self):
        for resolved, fixed, want in self.CASES:
            with self.subTest(resolved=resolved, fixed=fixed):
                self.assertIs(disposition.decide_version(resolved, fixed), want)


class AdvisoryTests(unittest.TestCase):
    def test_the_marker_round_trips_canonically(self):
        line = disposition.render_marker({'advisories': ['GHSA-xxph-c9ww-hj94', 'CVE-2022-42889'], 'ecosystem': 'maven',
                                          'module': '.', 'packages': [{'fixed': '1.10.0', 'coordinates': TEXT}]})
        self.assertEqual(line, '<!-- ai-sdlc-dependency-check: {"advisories":["CVE-2022-42889","GHSA-xxph-c9ww-hj94"],'
                               '"ecosystem":"maven","module":".","packages":[{"coordinates":"org.apache.commons:commons-text",'
                               '"fixed":"1.10.0"}]} -->')
        self.assertEqual(disposition.parse_advisory('text\r\n' + line + '\r\nmore\n'),
                         ({'advisories': ['CVE-2022-42889', 'GHSA-xxph-c9ww-hj94'], 'ecosystem': 'maven', 'module': '.',
                           'packages': [{'coordinates': TEXT, 'fixed': '1.10.0'}]}, 'marker'))

    def test_malformed_markers_refuse(self):
        good = disposition.render_marker({'advisories': ['CVE-2022-42889'], 'ecosystem': 'maven', 'module': 'a',
                                          'packages': [{'coordinates': TEXT, 'fixed': '1.10.0'}]})
        bad = [
            good.replace('{"advisories"', '{ "advisories"'),             # not canonical
            'x ' + good,                                                   # not on a line of its own
            good + '\n' + good,                                            # twice
            good + '\n<!-- AI SDLC dependency_check: {} -->',              # a second spelling
            good.replace('"maven"', '"npm"'),                              # ecosystem
            good.replace('"module":"a"', '"module":"../a"'),               # module path
            good.replace('"fixed":"1.10.0"', '"fixed":">=1.10.0"'),        # range, not a version
            good.replace('commons-text"', 'commons-text:jar"'),            # coordinates
            good.replace('"CVE-2022-42889"', '"CVE-22-1"'),                # identifier
            good.replace('"fixed":"1.10.0"', '"fixed":"1.10.0","note":"x"'),  # unknown key
            good.replace('{"advisories"', '{"advisories":[],"advisories"'),   # duplicate key
        ]
        for text in bad:
            with self.subTest(text=text):
                with self.assertRaises(disposition.AdvisoryError):
                    disposition.parse_advisory(text)

    def test_reported_finding_grammar(self):
        line = '> rest-villains: CVE-2022-42889 critical, package org.apache.commons:commons-text@1.9, fixed in 1.10.0.'
        self.assertEqual(disposition.parse_advisory(line)[0]['packages'][0]['installed'], '1.9')
        two = line + '\n> rest-villains: CVE-2022-42889 high, package org.apache.commons:commons-lang3, fixed in 3.18.0.'
        self.assertEqual([p['coordinates'] for p in disposition.parse_advisory(two)[0]['packages']],
                         ['org.apache.commons:commons-lang3', TEXT])
        self.assertEqual(disposition.parse_advisory('nothing here\n'), (None, None))
        for text in [
            line.replace('fixed in 1.10.0.', 'fixed in 1.10.0 or later.'),          # near miss
            line.replace('critical', 'severe'),                                     # unknown severity
            line + '\n' + line.replace('rest-villains', 'rest-heroes'),             # two modules
            line + '\n' + line.replace('1.10.0', '1.11.0'),                         # one package, two fixes
            line + '\n' + marker_body([{'coordinates': TEXT, 'fixed': '1.10.0'}]),  # two sources
        ]:
            with self.subTest(text=text):
                with self.assertRaises(disposition.AdvisoryError):
                    disposition.parse_advisory(text)


class EvidenceTests(unittest.TestCase):
    def test_the_comment_holds_only_validated_tokens(self):
        hostile = body(124).replace('## Context', '## Context\n\n<img src=x> @someone [link](http://example.invalid) `code`')
        comment = disposition.render_comment(run(hostile))
        self.assertTrue(comment.startswith(disposition.COMMENT_MARKER + '\n'))
        for fragment in ('<img', '@someone', 'example.invalid', 'Spring4Shell', 'data binding'):
            self.assertNotIn(fragment, comment)
        self.assertIn('| `org.springframework:spring-beans` | 5.3.18 | none | not resolved in any scope |', comment)
        self.assertIn('`component_not_present`', comment)
        self.assertIn('453 artifacts', comment)
        self.assertNotIn('acceptance criteria', comment.lower())  # never asks the author to rewrite the issue

    def test_the_comment_of_an_already_fixed_advisory_names_the_resolved_version(self):
        comment = disposition.render_comment(run(125))
        self.assertIn('**Not affected: the fixed version is already in use**', comment)
        self.assertIn('| `org.apache.commons:commons-text` | 1.10.0 | 1.15.0 (compile) | fixed version in use |', comment)

    def test_the_vex_document(self):
        record = run(125)
        vex = disposition.vex_document(record, TIME)
        self.assertEqual(vex['@context'], 'https://openvex.dev/ns/v0.2.0')
        [statement] = vex['statements']
        self.assertEqual((statement['vulnerability'], statement['status'], statement['justification']),
                         ({'name': 'CVE-2022-42889'}, 'not_affected', 'vulnerable_code_not_present'))
        self.assertEqual(statement['products'], [{'@id': f'pkg:github/{REPO}@{SHA}#rest-villains',
                                                  'subcomponents': [{'@id': 'pkg:maven/org.apache.commons/commons-text@1.15.0'}]}])
        self.assertIn('resolves to 1.15.0, at or above the fixed version 1.10.0', statement['impact_statement'])
        self.assertEqual(vex['@id'], disposition.vex_document(run(125), TIME)['@id'])  # derived from the evidence
        spring = disposition.vex_document(run(124), TIME)['statements'][0]
        self.assertEqual(spring['products'][0]['subcomponents'], [{'@id': 'pkg:maven/org.springframework/spring-beans'}])
        with self.assertRaises(disposition.AdvisoryError):
            disposition.vex_document(record, '2026-12-24 17:00')

    def test_decide_refuses_invalid_identity(self):
        advisory, source = disposition.parse_advisory(body(124))
        for kwargs in ({'repository': 'not a repo'}, {'revision': 'cc84539e'}, {'module': '/abs'}):
            args = dict(dict(repository=REPO, revision=SHA, module='rest-villains'), **kwargs)
            with self.subTest(kwargs=kwargs):
                with self.assertRaises(disposition.AdvisoryError):
                    disposition.decide(advisory, source, listing(), **args)


class CommandLineTests(unittest.TestCase):
    def cli(self, *argv):
        out, err = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            code = disposition.main(list(argv))
        return code, out.getvalue(), err.getvalue()

    def decide(self, directory, number, *extra):
        return self.cli('decide', '--issue', str(FIXTURES / f'issue-{number}.md'), '--dependency-list',
                        str(FIXTURES / 'rest-villains-cc84539e.list'), '--module', 'rest-villains', '--repository', REPO,
                        '--revision', SHA, '--timestamp', TIME, '--out', directory, *extra)

    def test_decide_writes_the_record_comment_and_vex(self):
        for number, justification in ((124, 'component_not_present'), (125, 'vulnerable_code_not_present')):
            with self.subTest(number=number), tempfile.TemporaryDirectory() as directory:
                code, out, _ = self.decide(directory, number)
                self.assertEqual(code, 0)
                self.assertEqual(json.loads(out), {'outcome': 'not_affected', 'justification': justification, 'reason': None})
                record = json.loads((Path(directory) / 'disposition.json').read_text())
                self.assertEqual(record['schema'], disposition.RESULT_SCHEMA)
                self.assertEqual((Path(directory) / 'comment.md').read_text(), disposition.render_comment(record))
                self.assertEqual(json.loads((Path(directory) / 'vex.json').read_text())['statements'][0]['justification'],
                                 justification)

    def test_an_undetermined_run_leaves_no_stale_comment_or_vex(self):
        with tempfile.TemporaryDirectory() as directory:
            self.decide(directory, 124)
            code, out, _ = self.decide(directory, 124, '--resolver-exit', '1')
            self.assertEqual((code, json.loads(out)['reason']), (0, 'resolution-failed'))
            self.assertEqual(sorted(p.name for p in Path(directory).iterdir()), ['disposition.json'])

    def test_advisory_and_refusals(self):
        code, out, _ = self.cli('advisory', '--issue', str(FIXTURES / 'issue-125.md'))
        self.assertEqual((code, json.loads(out)['source']), (0, 'issue'))
        with tempfile.TemporaryDirectory() as directory:
            plain = Path(directory) / 'plain.md'
            plain.write_text('no advisory\n')
            self.assertEqual(self.cli('advisory', '--issue', str(plain))[:2], (0, 'null\n'))
            self.assertEqual(self.cli('decide', '--issue', str(plain), '--dependency-list', str(plain), '--module', '.',
                                      '--repository', REPO, '--revision', SHA, '--timestamp', TIME, '--out', directory)[0], 3)
            plain.write_text('> a: CVE-2022-1234 high, package g:a, fixed in soon.\n')
            code, _, err = self.cli('advisory', '--issue', str(plain))
            self.assertEqual(code, 2)
            self.assertIn('refused', err)


class IntakeMarkerTests(unittest.TestCase):
    """The intake files Maven dependency issues with the dependency-check marker the check reads."""

    POLICY = issues.load_policy({'schema': issues.POLICY_SCHEMA, 'intakeLogin': 'intake-bot',
                                 'dependencyTrigger': {'enabled': True, 'ecosystems': ['maven'],
                                                       'allowedSources': ['dependabot/dependabot']}})

    @staticmethod
    def finding(name=TEXT, installed='1.9', fixed='1.10.0', manifest='rest-villains/pom.xml', cve=('CVE-2022-42889',),
                ecosystem='maven'):
        return {'fingerprint': 'f' * 64, 'repository': REPO, 'module': manifest.rsplit('/', 1)[0] if '/' in manifest else '.',
                'severity': 'critical', 'disposition': 'actionable', 'confidence': 0.7, 'triage': {'method': 'deterministic'},
                'identifiers': {'cve': list(cve), 'ghsa': [], 'cwe': ['CWE-94'], 'rules': []},
                'sources': [{'provider': 'dependabot', 'tool': 'dependabot', 'providerId': '1', 'url': ''}],
                'component': {'kind': 'package', 'ecosystem': ecosystem, 'name': name, 'versions': [installed],
                              'manifest': manifest, 'fixedVersion': fixed, 'vulnerableRange': '< 1.10.0',
                              'scope': 'runtime', 'relationship': 'direct'}}

    def test_an_armed_upgrade_carries_the_marker_and_the_check_reads_it(self):
        issue = issues.render_dependency_upgrade(self.finding(), self.POLICY)
        want = {'advisories': ['CVE-2022-42889'], 'ecosystem': 'maven', 'module': 'rest-villains',
                'packages': [{'coordinates': TEXT, 'fixed': '1.10.0', 'installed': '1.9'}]}
        self.assertEqual(issue['dependencyCheck'], want)
        self.assertEqual(disposition.parse_advisory(issue['body']), (want, 'marker'))
        # The intake issue, against the real tree: already fixed, so no generation is needed.
        record = disposition.decide(want, 'marker', listing(), repository=REPO, revision=SHA, module='rest-villains')
        self.assertEqual(record['justification'], 'vulnerable_code_not_present')
        self.assertEqual(record['advisorySource'], 'marker')
        with self.assertRaises(maven_update.MarkerError):  # carries no maven-update marker of its own here
            maven_update.parse_marker(issue['body'])

    def test_a_grouped_maven_issue_carries_one_marker_for_its_packages(self):
        findings = [self.finding(), self.finding(name=SPRING, installed='5.3.17', fixed='5.3.18', cve=('CVE-2022-22965',))]
        issue = issues.render_dependencies('rest-villains/pom.xml', 'maven', findings, self.POLICY)
        self.assertEqual(issue['dependencyCheck']['advisories'], ['CVE-2022-22965', 'CVE-2022-42889'])
        self.assertEqual([p['coordinates'] for p in issue['dependencyCheck']['packages']], [TEXT, SPRING])
        self.assertEqual(disposition.parse_advisory(issue['body'])[0], issue['dependencyCheck'])

    def test_no_marker_without_an_identifier_or_outside_maven(self):
        self.assertIsNone(issues.render_dependency_upgrade(self.finding(cve=()), self.POLICY)['dependencyCheck'])
        npm = self.finding(name='lodash', manifest='web/package-lock.json', ecosystem='npm', cve=('CVE-2021-23337',))
        issue = issues.render_dependencies('web/package-lock.json', 'npm', [npm], self.POLICY)
        self.assertIsNone(issue['dependencyCheck'])
        self.assertNotIn('dependency-check', issue['body'])

    def test_one_package_twice_claims_nothing(self):
        findings = [self.finding(), self.finding(installed='1.8')]
        self.assertIsNone(issues.render_dependencies('rest-villains/pom.xml', 'maven', findings, self.POLICY)['dependencyCheck'])


if __name__ == '__main__':
    unittest.main()
