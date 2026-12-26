"""Deterministic dependency dispositions: not affected, or already fixed (tools/vuln_disposition.py, #1732).

Fixtures (tools/fixtures/vulnerability-intake/dependency-disposition/):
- issue-124.md and issue-125.md: the bodies of the seeded battery cases os-santiago/quarkus-super-heroes#124
  (CVE-2022-22965 against rest-villains, which has no Spring Framework dependency) and #125
  (CVE-2022-42889 in commons-text, managed at 1.15.0 by the Quarkus 3.40.1 BOM);
- rest-villains-cc84539e.list: the real `maven-dependency-plugin:3.8.1:list` output of rest-villains at
  cc84539e (the battery's revision), resolved with the catalog's pinned Maven image;
- rest-villains-cc84539e.tree: the `maven-dependency-plugin:3.8.1:tree` output of the same module and
  revision (Maven 3.9.16), the independent count that detects a cut-off listing (#1732 stage 2);
- rest-villains-cc84539e.effective-pom.xml: the `maven-help-plugin:3.6.0:effective-pom` output of the
  same run, in the catalog's pinned Maven image (the checkout at /workspace/source/source);
- maven-plugin-parameters.json: the editable parameters of the goals the catalog task runs, read from
  each plugin jar's descriptor (META-INF/maven/plugin.xml);
- rest-villains-cc84539e.pom: rest-villains' own pom.xml at cc84539e (no parent; profiles native and
  it-coverage, keyed on plain properties), named so that no tool takes it for a project;
- rest-villains-cc84539e.profiles: the `maven-help-plugin:3.6.0:all-profiles` block of the baseline
  log for that module, in the catalog's pinned Maven image;
- maven-system-properties.json: the names of the system properties a Maven run in that image has
  (`maven-help-plugin:3.6.0:system`, names only).
No test touches the network.
"""
import atexit
import contextlib
import io
import json
import os
import re
import shutil
from pathlib import Path
import tempfile
import unittest
import unittest.mock

import vuln_disposition as disposition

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


def tree():
    """The dependency:tree output of rest-villains at cc84539e (Maven 3.9.16, maven-dependency-plugin
    3.8.1): the same 453 artifacts as the listing fixture."""
    return (FIXTURES / 'rest-villains-cc84539e.tree').read_text()


def effective_pom():
    """The effective POM of the same run as tree(): io.quarkus.sample.super-heroes:rest-villains:jar:1.0."""
    return (FIXTURES / 'rest-villains-cc84539e.effective-pom.xml').read_text()


def module_pom():
    """rest-villains' own pom.xml at cc84539e."""
    return (FIXTURES / 'rest-villains-cc84539e.pom').read_text()


def reported_profiles():
    """The all-profiles block of the baseline log of rest-villains (native and it-coverage)."""
    return (FIXTURES / 'rest-villains-cc84539e.profiles').read_text()


def models(text=None, coordinates='io.quarkus.sample.super-heroes:rest-villains:1.0'):
    return [{'source': 'checkout', 'coordinates': coordinates, 'text': module_pom() if text is None else text}]


def chain():
    """The model chain and reported profiles of the fixture run, for direct decide() calls."""
    return {'models': models(), 'profiles': reported_profiles()}


def raw_pom(coordinates='org.example:root:1', profiles='', parent=''):
    """A raw POM (group:artifact:version) with a parent element and profiles inside <project>."""
    group, artifact, version = coordinates.split(':')
    return (f'<project xmlns="http://maven.apache.org/POM/4.0.0"><modelVersion>4.0.0</modelVersion>{parent}'
            f'<groupId>{group}</groupId><artifactId>{artifact}</artifactId><version>{version}</version>'
            f'<profiles>{profiles}</profiles></project>\n')


def reported(root='org.example:root:jar:1', ids=(), settings=()):
    """An all-profiles block as the goal logs it, before the next goal."""
    lines = ([] if ids or settings else ['[WARNING] No profiles detected!']) + [f'[INFO] Listing Profiles for Project: {root}']
    lines += [f'  Profile Id: {i} (Active: false, Source: pom)' for i in ids]
    lines += [f'  Profile Id: {i} (Active: true, Source: settings)' for i in settings]
    return '\n'.join(lines) + '\n\n[INFO] \n'


def pom(build='', coordinates='org.example:root:jar:1', namespace=True, extra=''):
    """A minimal effective POM of the project coordinates (group:artifact:packaging:version) with build
    and extra inside <project>."""
    group, artifact, packaging, version = coordinates.split(':')
    packaging = '' if packaging == 'jar' else f'<packaging>{packaging}</packaging>'
    xmlns = ' xmlns="http://maven.apache.org/POM/4.0.0"' if namespace else ''
    return (f'<?xml version="1.0" encoding="UTF-8"?>\n<!-- Generated by Maven Help Plugin -->\n<project{xmlns}>'
            f'<modelVersion>4.0.0</modelVersion><groupId>{group}</groupId><artifactId>{artifact}</artifactId>'
            f'<version>{version}</version>{packaging}{extra}<build>{build}</build></project>\n')


def tree_of(text):
    """A flat dependency:tree output that resolves exactly the artifacts of listing text, or '' when
    the text is no listing (those cases are refused before the cross-check)."""
    try:
        artifacts = disposition.parse_listing(text)
    except disposition.ListingError:
        return ''
    lines = ['org.example:root:jar:1']
    for index, a in enumerate(artifacts):
        branch = '\\- ' if index == len(artifacts) - 1 else '+- '
        classifier = ':' + a['classifier'] if a['classifier'] else ''
        lines.append(f"{branch}{a['group']}:{a['artifact']}:{a['type']}{classifier}:{a['version']}:{a['scope']}")
    return '\n'.join(lines) + '\n'


def run(number_or_body, text=None, module='rest-villains', exit_code=0, tree_text=None, pom_text=None, baseline=None,
        model=None, profiles=None):
    """decide() on an issue; the tree defaults to the fixture's for the fixture listing and to a
    matching flat tree for any other listing, and the effective POM to the fixture's for the fixture
    tree and to a plain one of the tree's project otherwise, so a test changes only what it means to
    test."""
    issue = body(number_or_body) if isinstance(number_or_body, int) else number_or_body
    advisory, source = disposition.parse_advisory(issue)
    text = listing() if text is None else text
    if tree_text is None:
        tree_text = tree() if text == listing() else tree_of(text)
    if pom_text is None:
        root = tree_text.split('\n', 1)[0] if isinstance(tree_text, str) else ''
        pom_text = (effective_pom() if tree_text == tree() else
                    pom(coordinates=root) if disposition.TREE_ROOT.fullmatch(root) else pom())
    baseline = text if baseline is None else baseline
    if model is None or profiles is None:
        root = tree_text.split('\n', 1)[0] if isinstance(tree_text, str) else ''
        root = root if disposition.TREE_ROOT.fullmatch(root) else 'org.example:root:jar:1'
        group, artifact, _, version = root.split(':')
        fixture = tree_text == tree()
        model = model if model is not None else models() if fixture else models(raw_pom(f'{group}:{artifact}:{version}'))
        profiles = profiles if profiles is not None else reported_profiles() if fixture else reported(root)
    return disposition.decide(advisory, source, text, repository=REPO, revision=SHA, tree=tree_text, effective_pom=pom_text,
                              baseline=baseline, models=model, profiles=profiles,
                              module=module, resolver_exit=exit_code, unchecked=disposition.unchecked_packages(issue, advisory))


def tiny(*lines):
    return disposition.LIST_HEADER + '\n' + ''.join(f'   {line}\n' for line in lines)


def finding(coordinates, fixed, advisory='CVE-2099-0001', installed=None):
    return (f'> rest-villains: {advisory} high, package {coordinates}' + (f'@{installed}' if installed else '')
            + f', fixed in {fixed}.')


def marker_body(packages, module='rest-villains', advisories=('CVE-2022-42889',)):
    packages = [dict({'advisories': list(advisories)}, **p) for p in packages]
    return 'An issue.\n\n' + disposition.render_marker({'ecosystem': 'maven', 'module': module, 'packages': packages}) + '\n'


class SeededCaseTests(unittest.TestCase):
    """The battery's cases C and D end as evidenced not_affected dispositions, without a generation."""

    def test_issue_124_spring4shell_is_not_affected_component_not_present(self):
        advisory, source = disposition.parse_advisory(body(124))
        self.assertEqual(source, 'issue')
        self.assertEqual(advisory, {'ecosystem': 'maven', 'module': 'rest-villains',
                                    'packages': [{'advisories': ['CVE-2022-22965'], 'coordinates': SPRING, 'fixed': '5.3.18'}]})
        record = run(124)
        self.assertEqual((record['outcome'], record['justification'], record['reason']),
                         ('not_affected', 'component_not_present', None))
        self.assertEqual(record['advisories'], ['CVE-2022-22965'])
        self.assertEqual(record['packages'], [{'advisories': ['CVE-2022-22965'], 'coordinates': SPRING, 'fixed': '5.3.18',
                                               'status': 'not-present', 'resolved': [], 'resolvedCount': 0,
                                               'lowestResolved': None, 'scopes': []}])
        self.assertEqual(record['resolution']['artifacts'], 453)
        self.assertEqual(record['resolution']['tool'], disposition.RESOLVER)
        self.assertRegex(record['resolution']['sha256'], r'^[0-9a-f]{64}$')

    def test_issue_125_text4shell_is_not_affected_the_fixed_version_is_in_use(self):
        advisory, source = disposition.parse_advisory(body(125))
        self.assertEqual(advisory['packages'], [{'advisories': ['CVE-2022-42889'], 'coordinates': TEXT, 'fixed': '1.10.0',
                                                 'installed': '1.9'}])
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
        # An empty file is a resolver failure (#1732 stage 2), never a parsed listing.
        self.assertUndetermined(run(124, ''), 'resolution-failed')
        # Cut after its header: never "nothing resolved".
        self.assertUndetermined(run(124, '\n' + disposition.LIST_HEADER + '\n\n'), 'resolution-malformed')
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
        # "_" is no separator: _final, _ga and _rc1 are unknown qualifiers, never aliases.
        ('1.0', '1.0_final', None), ('1.0_ga', '1.0', None), ('1.0_rc1', '1.0', None),
        # Separators before a pre-release qualifier change Maven's order (independent audit of #1739).
        ('1.0-rc-1', '1.0.rc-1', None), ('1.0-beta-1', '1.0.beta-1', None), ('1.0-alpha-2', '1.0.alpha-2', None),
        ('1.0-beta.1', '1.0.beta.1', None), ('9.00-rc-1', '9.0.rc-1', None), ('1.0.rc-1', '1.0-rc-1', None),
        ('1.0-rc-1', '1.0-rc-1', True), ('1.0.Final', '1.0-final', True),
        # `_` after a pre-release qualifier: Maven sorts rc_1, alpha_1, snapshot_0 after the release (delta re-audit).
        ('1.0', '1.0-rc_1', None), ('1.0', '1.0-alpha_1', None), ('1.0', '1.0-snapshot_0', None), ('1.0-rc_1', '1.0', None),
        # Doubled separators: Maven reads 1..2 as 1.0.2.
        ('1.0.01.12.0', '1..20241201', None), ('1..20241201', '1.0.10', None), ('1.0--rc1', '1.0', None),
        # Zero-padded numbers with an equal pre-release tail are not claimed equal.
        ('0.2.9.rc.1', '0.2.9.0.0.rc.1', None), ('0.2.9.0.0.rc.1', '0.2.9.rc.1', None),
    ]

    def test_the_order_table(self):
        for resolved, fixed, want in self.CASES:
            with self.subTest(resolved=resolved, fixed=fixed):
                self.assertIs(disposition.decide_version(resolved, fixed), want)


class AdvisoryTests(unittest.TestCase):
    def test_the_marker_round_trips_canonically(self):
        line = disposition.render_marker({'ecosystem': 'maven', 'module': '.', 'packages': [
            {'fixed': '1.10.0', 'coordinates': TEXT, 'advisories': ['GHSA-xxph-c9ww-hj94', 'CVE-2022-42889']}]})
        self.assertEqual(line, '<!-- ai-sdlc-dependency-check: {"ecosystem":"maven","module":".","packages":[{"advisories":'
                               '["CVE-2022-42889","GHSA-xxph-c9ww-hj94"],"coordinates":"org.apache.commons:commons-text",'
                               '"fixed":"1.10.0"}]} -->')
        self.assertEqual(disposition.parse_advisory('text\r\n' + line + '\r\nmore\n'),
                         ({'ecosystem': 'maven', 'module': '.', 'packages': [
                             {'advisories': ['CVE-2022-42889', 'GHSA-xxph-c9ww-hj94'], 'coordinates': TEXT, 'fixed': '1.10.0'}]},
                          'marker'))

    def test_malformed_markers_refuse(self):
        good = disposition.render_marker({'ecosystem': 'maven', 'module': 'a', 'packages': [
            {'advisories': ['CVE-2022-42889'], 'coordinates': TEXT, 'fixed': '1.10.0'}]})
        bad = [
            good.replace('{"ecosystem"', '{ "ecosystem"'),               # not canonical
            'x ' + good,                                                   # not on a line of its own
            good + '\n' + good,                                            # twice
            good + '\n<!-- AI SDLC dependency_check: {} -->',              # a second spelling
            good.replace('"maven"', '"npm"'),                              # ecosystem
            good.replace('"module":"a"', '"module":"../a"'),               # module path
            good.replace('"fixed":"1.10.0"', '"fixed":">=1.10.0"'),        # range, not a version
            good.replace('commons-text"', 'commons-text:jar"'),            # coordinates
            good.replace('"CVE-2022-42889"', '"CVE-22-1"'),                # identifier
            good.replace('"fixed":"1.10.0"', '"fixed":"1.10.0","note":"x"'),  # unknown key
            good.replace('{"ecosystem"', '{"ecosystem":"maven","ecosystem"'),  # duplicate key
            good.replace('"advisories":["CVE-2022-42889"],', ''),         # a package without identifiers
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
        again = line + '\n' + line.replace('CVE-2022-42889', 'GHSA-xxph-c9ww-hj94')
        self.assertEqual(disposition.parse_advisory(again)[0]['packages'][0]['advisories'],
                         ['CVE-2022-42889', 'GHSA-xxph-c9ww-hj94'])
        self.assertEqual(disposition.parse_advisory('nothing here\n'), (None, None))
        for text in [
            line.replace('fixed in 1.10.0.', 'fixed in 1.10.0 or later.'),          # near miss
            line.replace('critical', 'severe'),                                     # unknown severity
            line.replace('rest-villains', 'rest villains'),                         # space in the module
            line.replace('villains:', 'villains'),                                  # no colon
            line.replace('CVE-', 'CVE -'),                                          # broken identifier
            '\t' + line.replace('package', 'PACKAGE'),                              # case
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
        self.assertIn('| `org.springframework:spring-beans` | CVE-2022-22965 | 5.3.18 | none | not resolved in any scope |', comment)
        self.assertIn('`component_not_present`', comment)
        self.assertIn('453 artifacts', comment)
        self.assertNotIn('acceptance criteria', comment.lower())  # never asks the author to rewrite the issue

    def test_the_comment_of_an_already_fixed_advisory_names_the_resolved_version(self):
        comment = disposition.render_comment(run(125))
        self.assertIn('**Not affected: the fixed version is already in use**', comment)
        self.assertIn('| `org.apache.commons:commons-text` | CVE-2022-42889 | 1.10.0 | 1.15.0 (compile) | fixed version in use |',
                      comment)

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
        self.assertNotEqual(vex['@id'], disposition.vex_document(record, '2026-12-24T17:00:01Z')['@id'])  # one id, one content
        spring = disposition.vex_document(run(124), TIME)['statements'][0]
        self.assertEqual(spring['products'][0]['subcomponents'], [{'@id': 'pkg:maven/org.springframework/spring-beans'}])
        for bad in ('2026-12-24 17:00', '2026-99-99T99:99:99Z', '2026-02-30T10:00:00Z'):
            with self.subTest(timestamp=bad), self.assertRaises(disposition.AdvisoryError):
                disposition.vex_document(record, bad)

    def test_each_statement_names_only_the_packages_of_its_identifier(self):
        text = ('> rest-villains: CVE-2022-42889 critical, package org.apache.commons:commons-text, fixed in 1.10.0.\n'
                '> rest-villains: CVE-2022-22965 critical, package org.springframework:spring-beans, fixed in 5.3.18.\n')
        vex = disposition.vex_document(run(text), TIME)
        statements = {s['vulnerability']['name']: s for s in vex['statements']}
        self.assertEqual(statements['CVE-2022-22965']['products'][0]['subcomponents'],
                         [{'@id': 'pkg:maven/org.springframework/spring-beans'}])
        self.assertEqual(statements['CVE-2022-22965']['justification'], 'component_not_present')
        self.assertEqual(statements['CVE-2022-42889']['products'][0]['subcomponents'],
                         [{'@id': 'pkg:maven/org.apache.commons/commons-text@1.15.0'}])
        self.assertEqual(statements['CVE-2022-42889']['justification'], 'vulnerable_code_not_present')

    def test_decide_refuses_invalid_identity(self):
        advisory, source = disposition.parse_advisory(body(124))
        for kwargs in ({'repository': 'not a repo'}, {'revision': 'cc84539e'}, {'module': '/abs'}):
            args = dict(dict(repository=REPO, revision=SHA, module='rest-villains', unchecked=[], tree=tree(),
                             effective_pom=effective_pom(), baseline=listing(), **chain()), **kwargs)
            with self.subTest(kwargs=kwargs):
                with self.assertRaises(disposition.AdvisoryError):
                    disposition.decide(advisory, source, listing(), **args)
        # unchecked has no default: an embedder must pass unchecked_packages' result.
        with self.assertRaises(TypeError):
            disposition.decide(advisory, source, listing(), repository=REPO, revision=SHA, module='rest-villains', tree=tree(),
                               effective_pom=effective_pom(), baseline=listing(), **chain())
        with self.assertRaises(disposition.AdvisoryError):
            disposition.decide(advisory, source, listing(), repository=REPO, revision=SHA, module='rest-villains', unchecked=None,
                               tree=tree(), effective_pom=effective_pom(), baseline=listing(), **chain())
        # Nor has the tree: no embedder can decide a listing without its cut-off check (#1732 stage 2).
        with self.assertRaises(TypeError):
            disposition.decide(advisory, source, listing(), repository=REPO, revision=SHA, module='rest-villains', unchecked=[],
                               effective_pom=effective_pom(), baseline=listing(), **chain())
        # Nor has the baseline: none can skip the drift check.
        with self.assertRaises(TypeError):
            disposition.decide(advisory, source, listing(), repository=REPO, revision=SHA, module='rest-villains', unchecked=[],
                               tree=tree(), effective_pom=effective_pom(), **chain())
        # Nor have the model chain and the reported profiles: none can skip the profile check.
        for missing in ('models', 'profiles'):
            with self.subTest(missing=missing), self.assertRaises(TypeError):
                disposition.decide(advisory, source, listing(), repository=REPO, revision=SHA, module='rest-villains',
                                   unchecked=[], tree=tree(), effective_pom=effective_pom(), baseline=listing(),
                                   **{k: v for k, v in chain().items() if k != missing})
        # Nor has the effective POM: none can skip the configuration check.
        with self.assertRaises(TypeError):
            disposition.decide(advisory, source, listing(), repository=REPO, revision=SHA, module='rest-villains', unchecked=[],
                               tree=tree(), baseline=listing(), **chain())


MAVEN_ORDER = FIXTURES / 'maven-version-order.tsv'
MAVEN_ORDER_DECIDED = 3003


class MavenOrderTests(unittest.TestCase):
    """decide_version against Maven 3.9.16 ComparableVersion (maven-version-order.tsv, see its header)."""

    def test_never_contradicts_maven_and_keeps_its_coverage(self):
        decided, wrong = 0, []
        for line in MAVEN_ORDER.read_text().splitlines():
            if line.startswith('#'):
                continue
            resolved, fixed, sign = line.split('\t')
            order = disposition.decide_version(resolved, fixed)
            if order is None:
                continue
            decided += 1
            if order != (int(sign) >= 0):
                wrong.append((resolved, fixed, sign, order))
        self.assertEqual(wrong, [])
        # A rule that stops deciding (for example dropping the release-alias tails) shows as lost coverage.
        self.assertEqual(decided, MAVEN_ORDER_DECIDED)


class AuditTests(unittest.TestCase):
    """The independent audit of #1739 (head 2d6a81fc)."""

    def test_the_separator_case_end_to_end_is_undetermined(self):
        record = run(finding('g.x:a', '1.0.rc-1'), tiny('g.x:a:jar:1.0-rc-1:compile'))
        self.assertEqual((record['outcome'], record['reason']), ('undetermined', 'version-order-unknown'))

    def test_a_relocated_package_is_never_component_not_present(self):
        record = run(finding('mysql:mysql-connector-java', '8.2.0', 'CVE-2023-22102', '8.0.33'),
                     tiny('com.mysql:mysql-connector-j:jar:8.0.33:runtime -- module com.mysql.cj'))
        self.assertEqual((record['outcome'], record['justification'], record['reason']),
                         ('undetermined', None, 'related-package-present'))
        self.assertEqual(record['packages'][0]['related'], ['com.mysql:mysql-connector-j'])
        hibernate = run(finding('org.hibernate:hibernate-core', '6.0.0'), tiny('org.hibernate.orm:hibernate-core:jar:6.4.4.Final:compile'))
        self.assertEqual(hibernate['reason'], 'related-package-present')
        # The same artifactId in an unrelated group is a possible relocation too.
        moved = run(finding('com.example:widget', '2.0'), tiny('org.other:widget:jar:1.0:compile'))
        self.assertEqual((moved['reason'], moved['packages'][0]['related']), ('related-package-present', ['org.other:widget']))

    def test_a_vulnerable_sibling_of_an_absent_package_is_not_hidden(self):
        # The audit's repro: spring-beans quoted (absent), spring-webmvc 5.3.17 resolved.
        record = run(body(124), tiny('org.springframework:spring-webmvc:jar:5.3.17:compile'))
        self.assertEqual((record['outcome'], record['reason']), ('undetermined', 'related-package-present'))

    def test_an_unrelated_listing_keeps_component_not_present(self):
        self.assertEqual(run(124)['packages'][0].get('related'), None)
        self.assertEqual(run(finding('org.springframework:spring-beans', '5.3.18'),
                             tiny('io.quarkus:quarkus-spring-di:jar:3.40.1:compile'))['justification'], 'component_not_present')

    def test_a_package_the_issue_names_but_does_not_quote_is_undetermined(self):
        self.assertEqual(disposition.unchecked_packages(body(124), disposition.parse_advisory(body(124))[0]), [])
        self.assertEqual(disposition.unchecked_packages(body(125), disposition.parse_advisory(body(125))[0]), [])
        text = body(124).replace('## Context', '## Context\n\nAlso see `org.springframework:spring-webmvc`.')
        record = run(text)
        self.assertEqual((record['outcome'], record['reason']), ('undetermined', 'unchecked-package'))
        # URLs, times and interpolation are no coordinates.
        noise = body(125) + '\nhttps://example.invalid:8443/x at 16:36:48Z, ${script:javascript:1+1}\n'
        self.assertEqual(run(noise)['justification'], 'vulnerable_code_not_present')

    def test_undotted_coordinates_count_as_named(self):
        advisory = disposition.parse_advisory(body(124))[0]
        for named in ('`log4j:log4j`', 'commons-io:commons-io.', 'see mysql:mysql-connector-java here'):
            with self.subTest(named=named):
                self.assertEqual(len(disposition.unchecked_packages(body(124) + '\n' + named + '\n', advisory)), 1)
        # A finding split over two list lines names its package on the second one.
        split = body(124) + '\n- rest-villains: CVE-2021-44228 critical,\n  package log4j:log4j, fixed in 2.17.1.\n'
        self.assertEqual(run(split)['reason'], 'unchecked-package')
        for named in ('g.b:other@1', 'g.b:2fa', 'g.b:_core'):
            with self.subTest(named=named):
                self.assertEqual(len(disposition.unchecked_packages(body(124) + '\n' + named + '\n', advisory)), 1)
        noise = ('${script:javascript:1+1} https://example.invalid/a pkg:maven/org.x/y@1 mailto:a@b.invalid '
                 'urn:ai-sdlc:vex:00 at 16:36:48Z, ratio 1:1, 12:30')
        self.assertEqual(disposition.unchecked_packages(body(124) + '\n' + noise + '\n', advisory), [])

    def test_a_present_package_next_to_its_relocation_is_undetermined(self):
        record = run(finding('mysql:mysql-connector-java', '5.1.49'),
                     tiny('mysql:mysql-connector-java:jar:5.1.49:runtime', 'com.mysql:mysql-connector-j:jar:8.2.0:runtime'))
        self.assertEqual((record['outcome'], record['reason']), ('undetermined', 'related-package-present'))
        # Siblings that share only the first segment do not count for a present package (#125 keeps its disposition).
        self.assertEqual(run(125)['justification'], 'vulnerable_code_not_present')
        # A vulnerable package stays affected whatever else resolves.
        vulnerable = run(finding('mysql:mysql-connector-java', '8.0.0'),
                         tiny('mysql:mysql-connector-java:jar:5.1.49:runtime', 'com.mysql:mysql-connector-j:jar:8.2.0:runtime'))
        self.assertEqual(vulnerable['outcome'], 'affected')

    def test_findings_in_other_shapes_refuse(self):
        line = finding('org.springframework:spring-webmvc', '5.3.18', 'CVE-2022-22965')
        for shape in ('- ' + line[2:], '\u00a0' + line, '\uff1e' + line[1:], '* ' + line, '1. ' + line[2:],
                      '<!--\n' + line + '\n-->', '<!-- ' + line + ' -->',
                      line.replace('CVE', '\uff23\uff36\uff25').replace('package', '\uff50\uff41\uff43\uff4b\uff41\uff47\uff45')):
            with self.subTest(shape=shape), self.assertRaises(disposition.AdvisoryError):
                disposition.parse_advisory(body(124) + '\n' + shape + '\n')

    def test_every_variant_must_be_orderable_and_fixed(self):
        # all(...) not any(...): a fixed variant next to an unorderable one is undetermined.
        record = run(finding('g.x:a', '1.10.0'), tiny('g.x:a:jar:1.10.0:compile', 'g.x:a:jar:tests:1.10.0.redhat-00001:test'))
        self.assertEqual((record['outcome'], record['reason']), ('undetermined', 'version-order-unknown'))

    def test_listing_integrity(self):
        artifact = 'g.x:a:jar:1.0:compile'
        self.assertEqual(disposition.parse_listing(tiny(artifact))[0]['artifact'], 'a')
        for text in ('   ' + artifact + '\n' + disposition.LIST_HEADER + '\n',        # artifact before the header
                     tiny(artifact) + tiny('g.y:b:jar:1.0:compile')):                  # two headers (an aggregator)
            with self.subTest(text=text), self.assertRaises(disposition.ListingError):
                disposition.parse_listing(text)

    def test_the_product_purl_is_lower_case(self):
        record = dict(run(125), repository='Os-Santiago/Quarkus-Super-Heroes')
        self.assertEqual(disposition.product_id(record), f'pkg:github/os-santiago/quarkus-super-heroes@{SHA}#rest-villains')



# The lookahead of NAMED_COORDINATE at 2f56c0f2, which refused any match followed by ':' (the mutant below).
COLON_REFUSING_LOOKAHEAD = r'(?![A-Za-z0-9_.:/-]|@[^0-9])'
CONFIGURATION2 = 'org.apache.commons:commons-configuration2:jar:2.7:compile'
GAV_FORMS = ('org.apache.commons:commons-configuration2:2.7', 'org.apache.commons:commons-configuration2:jar:2.7',
             'org.apache.commons:commons-configuration2:jar:tests:2.7', 'org.x:y:pom:1', 'org.x:y:war:1.0',
             'org.x:y:test-jar:1', 'org.x:y:aar:1', 'org.x:y:zip:1', 'org.x:y:bundle:1', 'org.x:y:maven-plugin:1',
             'log4j:log4j:1.2.17', '`log4j:log4j:jar:1.2.17`')


class SecondDeltaAuditTests(unittest.TestCase):
    """The second delta re-audit of #1739 (head 2f56c0f2): a GAV in the issue text is a named package."""

    ISSUE = body(125) + '\nThe same issue affects org.apache.commons:commons-configuration2:2.7 here.\n'

    def gav_repro(self):
        return run(self.ISSUE, listing().rstrip('\n') + '\n   ' + CONFIGURATION2 + '\n')

    def test_the_audit_repro_is_undetermined(self):
        record = self.gav_repro()
        self.assertEqual((record['outcome'], record['justification'], record['reason']),
                         ('undetermined', None, 'unchecked-package'))
        advisory = disposition.parse_advisory(self.ISSUE)[0]
        self.assertEqual(disposition.unchecked_packages(self.ISSUE, advisory), ['org.apache.commons:commons-configuration2'])

    def test_group_artifact_version_forms_are_named(self):
        advisory = disposition.parse_advisory(body(124))[0]
        for named in GAV_FORMS:
            with self.subTest(named=named):
                self.assertEqual(len(disposition.unchecked_packages(f'{body(124)}\nsee {named} here.\n', advisory)), 1)

    def test_name_segments_after_a_coordinate_stay_noise(self):
        advisory = disposition.parse_advisory(body(124))[0]
        for noise in ('${script:javascript:1+1}', 'urn:ai-sdlc:vex:00', 'a:b:c', 'x:z:jarx:1',
                      'https://example.invalid:8443/x', 'mailto:a@b.invalid', '16:36:48Z', 'pkg:maven/org.x/y@1'):
            with self.subTest(noise=noise):
                self.assertEqual(disposition.unchecked_packages(f'{body(124)}\n{noise}\n', advisory), [])

    def test_a_dotted_coordinate_is_named_whatever_follows(self):
        # Every form the first detector (3424d787) named: a dotted group is a coordinate before any suffix.
        advisory = disposition.parse_advisory(body(124))[0]
        for named in ('g.b:a:', 'g.b:a: it is affected', 'g.b:a:RELEASE', 'g.b:a:LATEST', 'g.b:a:[1.0,2.0)',
                      'g.b:a:${v}', 'g.b:a:sources', 'g.b:a:jar', 'g.b:a/x', 'g.b:a@host', '$g.b:a', '{g.b:a}'):
            with self.subTest(named=named):
                self.assertEqual(disposition.unchecked_packages(f'{body(124)}\nsee {named} here\n', advisory), ['g.b:a'])
        # Digit-led artifacts in a dotted group, and the whole artifact before a URL's `//` (never a prefix).
        for named, expected in (('g.b:123', ['g.b:123']), ('g.b:2fa:RELEASE', ['g.b:2fa']), ('g.b:abc//host', []),
                                ('g.b:a1//x', [])):
            with self.subTest(named=named):
                self.assertEqual(disposition.unchecked_packages(f'{body(124)}\nsee {named} here\n', advisory), expected)

    def mutated(self, name, pattern):
        current = getattr(disposition, name)
        setattr(disposition, name, re.compile(pattern, current.flags))
        self.addCleanup(setattr, disposition, name, current)

    def test_the_colon_refusing_lookahead_is_killed(self):
        pattern = disposition.NAMED_COORDINATE.pattern
        self.assertIn(r'|:(?![0-9]|', pattern)
        self.mutated('NAMED_COORDINATE', pattern[:pattern.index('(?![A-Za-z0-9_.-]|/')] + COLON_REFUSING_LOOKAHEAD)
        advisory = disposition.parse_advisory(body(124))[0]
        for named in ('log4j:log4j:1.2.17', '`log4j:log4j:jar:1.2.17`', 'x:y:pom:1'):
            with self.subTest(named=named):
                self.assertEqual(disposition.unchecked_packages(f'{body(124)}\nsee {named} here.\n', advisory), [])

    def test_dropping_the_dotted_detector_is_killed(self):
        self.mutated('NAMED_DOTTED', r'(?!)(.)(.)')
        advisory = disposition.parse_advisory(body(124))[0]
        # Forms only the dotted detector names (RELEASE and ranges now count for undotted groups too).
        for named in ('g.b:a: it is affected', 'g.b:a:sources', 'g.b:a@host', '$g.b:a'):
            with self.subTest(named=named):
                self.assertEqual(disposition.unchecked_packages(f'{body(124)}\nsee {named} here\n', advisory), [])


class Issue1745Tests(unittest.TestCase):
    """The low follow-ups of the #1739 audit (#1745): more coordinate forms, hidden coordinates, NFKC."""

    def named(self, text):
        return disposition.unchecked_packages(f'{body(124)}\nsee {text} here\n', disposition.parse_advisory(body(124))[0])

    def test_undotted_coordinates_with_a_version_keyword_range_or_path_are_named(self):
        for named in ('log4j:log4j:RELEASE', 'log4j:log4j:LATEST', 'log4j:log4j:[1.2,1.3)', 'log4j:log4j:(,1.2.17]',
                      'log4j:log4j:${log4j.version}', 'log4j:log4j/1.2.17', '`log4j:log4j/1.2.17`'):
            with self.subTest(named=named):
                self.assertEqual(self.named(named), ['log4j:log4j'])

    def test_a_coordinate_in_braces_is_named(self):
        for named in ('${log4j:log4j}', '{log4j:log4j}', '`${log4j:log4j}`', '${org.x:y}'):
            with self.subTest(named=named):
                self.assertEqual(self.named(named), [named.strip('`${}')])

    def test_the_noise_exclusions_hold(self):
        for noise in ('${script:javascript:1+1}', '${jndi:ldap://x.invalid/a}', 'urn:ai-sdlc:vex:00', 'a:b:c',
                      'x:z:jarx:1', 'x:z:release', 'https://example.invalid:8443/x', 'mailto:a@b.invalid', '16:36:48Z',
                      'pkg:maven/org.x/y@1', 'pkg:maven/x/y', 'ratio 1:1', '12:30', 'at 16:36/2', '${a:b:c}'):
            with self.subTest(noise=noise):
                self.assertEqual(self.named(noise), [])

    def test_a_coordinate_hidden_by_an_invisible_character_is_named(self):
        for named in ('log4j\u200b:log4j', 'log4j:\u200blog4j', 'log\u20604j:log4j',
                      'log4j\u00ad:log4j', 'log4j\ufeff:log4j', 'log4j\u034f:log4j', 'log4j\ufe0f:log4j',
                      'log4j\U000e0020:log4j', 'log4j\u200d\u200c:log4j'):
            with self.subTest(named=named):
                self.assertIn('log4j:log4j', self.named(named))

    def test_a_coordinate_hidden_by_an_entity_or_an_escape_is_named(self):
        for named in ('log4j&#58;log4j', 'log4j&#x3A;log4j', 'log4j&colon;log4j', 'log4j&amp;#58;log4j',
                      'log4j&#8203;:log4j', 'log4j\\:log4j', '`log4j&#58;log4j:1.2.17`'):
            with self.subTest(named=named):
                self.assertEqual(self.named(named), ['log4j:log4j'])

    def test_removing_a_character_never_loses_the_coordinate_before_it(self):
        # Read as rendered, log4j:log4j\u200bcore is log4j:log4jcore; read as written it names log4j:log4j.
        self.assertEqual(self.named('log4j:log4j\u200bcore'), ['log4j:log4j', 'log4j:log4jcore'])
        # Both readings are normalized: NFKC as written finds what the rendered reading joins away.
        self.assertIn('log4j:log4j', self.named('log4j\uff1alog4j\u200bcore'))

    def test_a_full_width_colon_is_a_colon(self):
        # NFKC maps the full-width colon (and full-width letters) to ASCII before any detector runs.
        for named in ('log4j\uff1alog4j', 'org.example\uff1awidget', '\uff4c\uff4f\uff47\uff14\uff4a:log4j',
                      'log4j\u200b\uff1alog4j'):
            with self.subTest(named=named):
                self.assertEqual(len(self.named(named)), 1)
        record = run(body(125) + '\nAlso org.apache.commons\uff1acommons-configuration2.\n')
        self.assertEqual((record['outcome'], record['reason']), ('undetermined', 'unchecked-package'))

    def test_pom_xml_names_its_coordinates(self):
        pom = ('<dependency>\n  <groupId>log4j</groupId>\n  <version>1.2.17</version>\n'
               '  <artifactId> log4j </artifactId>\n</dependency>')
        self.assertEqual(self.named(pom), ['log4j:log4j'])
        for named in ('<groupId>log4j</groupId><artifactId>log4j</artifactId>',
                      '<artifactId>log4j</artifactId><groupId>log4j</groupId>',
                      '<GroupId>log4j</GroupId>\n<ArtifactId >log4j</ArtifactId>',
                      '&lt;groupId&gt;log4j&lt;/groupId&gt;&lt;artifactId&gt;log4j&lt;/artifactId&gt;',
                      '<groupId>log4j</groupId><scope>test</scope><unknown/><artifactId>log4j</artifactId>',
                      '<m:groupId>log4j</m:groupId><m:artifactId>log4j</m:artifactId>'):
            with self.subTest(named=named):
                self.assertIn('log4j:log4j', self.named(named))
        # Each element pairs only its own fields; an exclusion is its own element.
        two = ('<dependencies><dependency><groupId>g.a</groupId><artifactId>x</artifactId><exclusions><exclusion>'
               '<groupId>g.b</groupId><artifactId>y</artifactId></exclusion></exclusions></dependency>'
               '<dependency><groupId>g.c</groupId><artifactId>z</artifactId></dependency></dependencies>')
        self.assertEqual(self.named(two), ['g.a:x', 'g.b:y', 'g.c:z'])
        # A child element between a dependency's fields keeps the dependency's pair (CodeRabbit on ce7b8467).
        for between in ('<exclusions/>', '<exclusions />',
                        '<exclusions><exclusion><groupId>g.b</groupId><artifactId>y</artifactId></exclusion></exclusions>'):
            with self.subTest(between=between):
                named = self.named(f'<dependency><groupId>log4j</groupId>{between}<artifactId>log4j</artifactId></dependency>')
                self.assertIn('log4j:log4j', named)
                self.assertNotIn('log4j:y', named)
                self.assertNotIn('g.b:log4j', named)
        hidden = body(124) + '\n<dependency><groupId>log4j</groupId><exclusions/><artifactId>log4j</artifactId></dependency>\n'
        self.assertEqual(run(hidden)['reason'], 'unchecked-package')
        # A snippet may start inside an element or leave one open.
        self.assertEqual(self.named('<groupId>g.a</groupId><artifactId>x</artifactId></dependency>'
                                    '<dependency><groupId>g.c</groupId><artifactId>z</artifactId>'), ['g.a:x', 'g.c:z'])
        self.assertEqual(self.named('<dependency><groupId>log4j</groupId><artifactId>log4j</artifactId><exclusions>'),
                         ['log4j:log4j'])
        # Past the pair bound, every field still pairs with its nearest neighbour (no quadratic output).
        many = '<list>' + ''.join(f'<groupId>g{n}</groupId><artifactId>a{n}</artifactId>' for n in range(9)) + '</list>'
        named = set(self.named(many))
        self.assertTrue({f'g{n}:a{n}' for n in range(9)} <= named)
        self.assertLessEqual(len(named), 17)
        # A property groupId is no coordinate.
        self.assertEqual(self.named('<groupId>${project.groupId}</groupId><artifactId>x</artifactId>'), [])

    def test_the_seeded_cases_keep_their_dispositions(self):
        self.assertEqual(run(124)['justification'], 'component_not_present')
        self.assertEqual(run(125)['justification'], 'vulnerable_code_not_present')

    def test_the_detectors_are_linear(self):
        # Each adversarial pattern at n and 4n bytes (4n within the body bound): a linear scan takes about 4 times
        # as long, a quadratic one about 16 times. The best of three runs damps runner noise.
        import time
        advisory = disposition.parse_advisory(body(124))[0]
        n = disposition.MAX_BODY_BYTES // 16
        patterns = ('a:', 'a.', '{a:', '${', '<', '<a', '&#', '&amp;', '\u200b', 'a\u200b:', '\\:', 'a:a/', 'a:a:[', '<groupId>',
                    '<groupId>g</groupId><artifactId>a</artifactId>', '< ', '</ ', '<!--', '-->', '<![CDATA[', '<dependency>',
                    '</dependency>', '</exclusion>', '<dependency><exclusions></dependency>', '&#0', '&#9', '\u2236',
                    '<a "', '<a "x"', "<a '", '<a b=">" ', '"', '&#58;\u2236\uff1a\u200b\\:')

        def seconds(text):
            best = float('inf')
            for _ in range(3):
                started = time.monotonic()
                disposition.unchecked_packages(text, advisory)
                best = min(best, time.monotonic() - started)
            return best

        cases = [(p, lambda size, p=p: p * (size // len(p))) for p in patterns]
        cases += [(name, build) for name, build in (
            ('<a x', lambda size: '<a ' + 'x' * size), ('< spaces !', lambda size: '<' + ' ' * size + '!'),
            ('</ spaces !', lambda size: '</' + ' ' * size + '!'), ('a.: then x', lambda size: 'a.' * (size // 2) + ':'),
            ('one huge reference', lambda size: '&#' + '9' * size), ('zeros then 58', lambda size: '&#' + '0' * size + '58;'),
            ('open then close', lambda size: '<dependency>' * (size // 24) + '</dependency>' * (size // 26)),
            ('long attributes', lambda size: '<groupId ' + 'a=">" ' * (size // 7)),
            ('unclosed quote', lambda size: '<groupId a="' + 'x' * size))]
        for name, build in cases:
            with self.subTest(pattern=name):
                small, large = seconds(build(n)), seconds(build(4 * n))
                self.assertLess(large, 2.0)
                self.assertLess(large, 9 * max(small, 0.002))

    def test_the_fallback_pairs_only_coordinates(self):
        # Past the pair bound, a 120,000-letter groupId next to 4,000 artifactIds must not build 4,000 long strings.
        valid = ''.join(f'<groupId>g{n}</groupId><artifactId>a{n}</artifactId>' for n in range(9))
        text = '<list>' + valid + '<groupId>' + 'g' * 120000 + '</groupId>' + ''.join(
            f'<artifactId>b{n}</artifactId>' for n in range(4000)) + '</list>'
        named = disposition.pom_coordinates(text)
        self.assertTrue({f'g{n}:a{n}' for n in range(9)} <= named)
        self.assertTrue(all(len(c) <= 2 * 100 + 1 for c in named))
        self.assertEqual(disposition.pom_coordinates(text.replace('<list>' + valid, '<list>')), set())
        self.assertEqual(disposition.pom_coordinates('<list>' + '<groupId>g.x</groupId>' * 9 + '<artifactId>a</artifactId>' * 9
                                                     + '</list>'), {'g.x:a'})
        self.assertEqual(disposition.pom_coordinates('<groupId>${g}</groupId><artifactId>a</artifactId>'), set())


class Issue1745AuditTests(unittest.TestCase):
    """The audit of #1748 at 9e018046."""

    def named(self, text):
        return disposition.unchecked_packages(f'{body(124)}\nsee {text} here\n', disposition.parse_advisory(body(124))[0])

    def test_a_huge_decimal_reference_is_read_as_it_renders(self):
        # int() refuses more than 4300 digits; html.unescape renders a reference above U+10FFFF as U+FFFD.
        for huge in ('&#' + '9' * 5000 + ';', '&#' + '9' * 5000, '&#' + '0' * 5000 + '58;', '&amp;#' + '9' * 9000 + ';'):
            with self.subTest(huge=huge[:8]):
                self.assertEqual(self.named(huge), [])
                self.assertEqual(self.named(huge + ' log4j&#58;log4j'), ['log4j:log4j'])
        self.assertEqual(self.named('log4j&#' + '0' * 5000 + '58;log4j'), ['log4j:log4j'])
        self.assertEqual(self.named('log4j&#0000058;log4j'), ['log4j:log4j'])
        for text in ('&#58;', '&#0058', '&#99999999;', '&#1114111;', '&#1114112;', '&#0;', '&#00;x', '&#' + '9' * 8,
                     '&#5;8', '&#0005;8', '&#00000000000005;8'):
            with self.subTest(text=text):
                import html
                self.assertEqual(disposition.visible_text(text), disposition.visible_text(html.unescape(text)))

    def test_a_decoder_refusal_refuses_the_body(self):
        def refuse(*args):
            raise ValueError('refused')
        with unittest.mock.patch.object(disposition.html, 'unescape', refuse):
            with self.assertRaises(disposition.AdvisoryError):
                self.named('x')
            with tempfile.TemporaryDirectory() as directory:
                code, _, err = CommandLineTests.cli(self, 'decide', '--issue', str(FIXTURES / 'issue-124.md'),
                                                    '--dependency-list', str(FIXTURES / 'rest-villains-cc84539e.list'),
                                                    '--module', 'rest-villains', '--repository', REPO, '--revision', SHA,
                                                    '--timestamp', TIME, '--out', directory)
                self.assertEqual(code, 2)
                self.assertIn('refused', err)
        # Any other ValueError on the way to a record is a refusal too (exit 2, no traceback).
        with unittest.mock.patch.object(disposition, 'unchecked_packages', refuse), tempfile.TemporaryDirectory() as directory:
            code, _, err = CommandLineTests.cli(self, 'decide', '--issue', str(FIXTURES / 'issue-124.md'), '--dependency-list',
                                                str(FIXTURES / 'rest-villains-cc84539e.list'), '--module', 'rest-villains',
                                                '--repository', REPO, '--revision', SHA, '--timestamp', TIME, '--out', directory)
            self.assertEqual((code, 'refused' in err), (2, True))

    def test_the_cli_decides_a_body_with_a_huge_reference(self):
        for extra, expected in (('', ('not_affected', None)), (' log4j&#58;log4j', ('undetermined', 'unchecked-package'))):
            with self.subTest(extra=extra), tempfile.TemporaryDirectory() as directory:
                issue = Path(directory) / 'issue.md'
                issue.write_text(body(124) + '\n&#' + '9' * 5000 + ';' + extra + '\n')
                code, out, _ = CommandLineTests.cli(self, 'decide', '--issue', str(issue), '--dependency-list',
                                                    str(FIXTURES / 'rest-villains-cc84539e.list'), '--module', 'rest-villains',
                                                    '--repository', REPO, '--revision', SHA, '--timestamp', TIME, '--out', directory)
                self.assertEqual(code, 0)
                self.assertEqual((json.loads(out)['outcome'], json.loads(out)['reason']), expected)
                self.assertTrue((Path(directory) / 'disposition.json').is_file())

    def test_colon_look_alikes_that_survive_nfkc_are_colons(self):
        for code in (0x02D0, 0x02F8, 0x0589, 0x05C3, 0x0703, 0x0704, 0x0903, 0x0A83, 0x1361, 0x1365, 0x16EC, 0x1803,
                     0x1804, 0x1809, 0x205A, 0x2236, 0x2982, 0xA4FD, 0xA789, 0xFE30, 0xFE13, 0xFE55):
            with self.subTest(code=hex(code)):
                self.assertEqual(self.named(f'log4j{chr(code)}log4j'), ['log4j:log4j'])
        # Only the rendered reading maps them: the written reading keeps the character.
        self.assertNotIn(':', disposition.unicodedata.normalize('NFKC', '∶꞉'))

    def test_pom_values_in_cdata_or_with_comments_are_read(self):
        for snippet in ('<groupId><![CDATA[log4j]]></groupId><artifactId>log4j</artifactId>',
                        '<groupId>log<!-- the group -->4j</groupId><artifactId>log4j</artifactId>',
                        '<groupId>log<!-- the group --!>4j</groupId><artifactId>log4j</artifactId>',
                        '<groupId>log<!-- a <!-- b -->4j</groupId><artifactId>log4j</artifactId>',
                        '<!-- <dependency><groupId>log4j</groupId><artifactId>log4j</artifactId></dependency> -->',
                        '<groupId>log4j</groupId><!-- unterminated <artifactId>log4j</artifactId>',
                        '<groupId>log<!-- c -->4j</groupId><!-- unterminated <artifactId>log4j</artifactId>',
                        '<dependency><groupId>log4j</groupId></exclusion><artifactId>log4j</artifactId></dependency>'):
            with self.subTest(snippet=snippet):
                self.assertIn('log4j:log4j', self.named(snippet))

    def test_closing_an_outer_element_closes_the_inner_ones(self):
        text = ('<dependency><groupId>g.a</groupId><artifactId>x</artifactId><exclusions><exclusion><groupId>g.b</groupId>'
                '</dependency><dependency><groupId>g.c</groupId><artifactId>z</artifactId></dependency>')
        self.assertEqual(disposition.pom_coordinates(text), {'g.a:x', 'g.c:z'})
        # After the outer close nothing is open: a stray closing tag restores no inner level's fields.
        self.assertEqual(disposition.pom_coordinates('<dependency><groupId>g.a</groupId><exclusions><exclusion></dependency>'
                                                     '</exclusions><artifactId>y</artifactId>'), set())
        # A closing tag outside any open element ends the fields before it (a snippet that starts inside one).
        self.assertEqual(disposition.pom_coordinates('<groupId>g.a</groupId></dependency><artifactId>x</artifactId>'), set())

    def test_every_group_of_an_element_pairs_with_its_artifact(self):
        # Under the pair bound every groupId pairs with every artifactId, not only the nearest one.
        self.assertEqual(disposition.pom_coordinates('<dependency><groupId>g.a</groupId><groupId>g.b</groupId>'
                                                     '<artifactId>x</artifactId></dependency>'), {'g.a:x', 'g.b:x'})

    def test_the_fallback_checks_the_field_it_reads(self):
        # Past the pair bound, a long artifactId read after a valid groupId builds no long string.
        valid = ''.join(f'<groupId>g{n}</groupId><artifactId>a{n}</artifactId>' for n in range(9))
        named = disposition.pom_coordinates('<list>' + valid + '<artifactId>' + 'a' * 120000 + '</artifactId></list>')
        self.assertTrue({f'g{n}:a{n}' for n in range(9)} <= named)
        self.assertTrue(all(len(c) <= 2 * 100 + 1 for c in named))


class Issue1745SecondReviewTests(unittest.TestCase):
    """CodeRabbit on 7ac15cf1: no rendering step may hide what an earlier reading showed."""

    def named(self, text):
        return disposition.unchecked_packages(f'{body(124)}\nsee {text} here\n', disposition.parse_advisory(body(124))[0])

    def test_a_step_that_adds_a_colon_after_the_artifact_keeps_the_earlier_reading(self):
        # Decoded, log4j&#58;log4j∶ x reads log4j:log4j∶ x (named); mapped, log4j:log4j: x (a further segment).
        for text in ('log4j&#58;log4j\u2236 text', 'log4j&#58;log4j\\:x', 'log4j\u2236log4j\\:x', 'log4j&#58;log4j\u200b:x',
                     'log4j\uff1alog4j&#58;x', 'log4j\\:log4j\u2236x', 'log4j\u200b:log4j\uff1ax',
                     # Full-width letters need NFKC and U+FE30 must be mapped before it (NFKC turns it into '..').
                     '\uff4c\uff4f\uff47\uff14\uff4a\ufe30log4j'):
            with self.subTest(text=text):
                self.assertIn('log4j:log4j', self.named(text))

    def test_readings_are_every_subset_of_the_steps(self):
        self.assertEqual(disposition.readings('plain text'), {'plain text'})
        self.assertEqual(len(disposition.readings('&#58;\u2236\uff1a\u200b\\:')), 32)
        self.assertIn(disposition.visible_text('a&#58;\u2236'), disposition.readings('a&#58;\u2236'))

    def test_a_quoted_attribute_may_hold_a_greater_than_sign(self):
        for snippet in ('<groupId data-x=">">log4j</groupId><artifactId>log4j</artifactId>',
                        "<groupId a='>'>log4j</groupId><artifactId b=\"x>y\">log4j</artifactId>",
                        '<dependency a=">"><groupId>log4j</groupId><exclusions b=">"/><artifactId>log4j</artifactId></dependency>',
                        '<groupId a=">log4j</groupId><artifactId>log4j</artifactId>',
                        '<groupId ' + 'a="1" ' * 400 + '>log4j</groupId><artifactId>log4j</artifactId>'):
            with self.subTest(snippet=snippet[:40]):
                self.assertIn('log4j:log4j', self.named(snippet))


class ListingIntegrityTests(unittest.TestCase):
    """#1732 stage 2: a missing, empty, partial or cut-off listing is never decided."""

    def assertUndetermined(self, record, reason):
        self.assertEqual((record['outcome'], record['reason'], record['justification']), ('undetermined', reason, None))

    def test_the_seeded_cases_pass_the_cross_check_of_the_real_tree(self):
        for number, justification in ((124, 'component_not_present'), (125, 'vulnerable_code_not_present')):
            record = run(number)
            self.assertEqual((record['outcome'], record['justification']), ('not_affected', justification))
            self.assertEqual(record['resolution']['crossCheck'], {
                'tool': disposition.TREE_RESOLVER, 'artifacts': 453,
                'sha256': disposition.hashlib.sha256(tree().encode()).hexdigest()})
            self.assertEqual(record['resolution']['artifacts'], 453)

    def test_a_missing_or_oversized_tree_is_never_decided(self):
        self.assertUndetermined(run(124, tree_text=''), 'resolution-incomplete')
        # None in run() means "pick the matching tree", so pass None to decide() directly.
        advisory, source = disposition.parse_advisory(body(124))
        record = disposition.decide(advisory, source, listing(), repository=REPO, revision=SHA, module='rest-villains',
                                    unchecked=[], tree=None, effective_pom=effective_pom(), baseline=listing(), **chain())
        self.assertUndetermined(record, 'resolution-too-large')
        self.assertUndetermined(run(124, tree_text=tree() * 60), 'resolution-too-large')

    def test_a_listing_cut_at_any_line_boundary_is_incomplete(self):
        lines = listing().split('\n')
        artifacts = [i for i, line in enumerate(lines) if line.startswith('   ')]
        self.assertEqual(len(artifacts), 453)
        for cut in artifacts:  # keeps every line before the cut artifact
            with self.subTest(cut=cut):
                self.assertUndetermined(run(124, '\n'.join(lines[:cut]) + '\n', tree_text=tree()),
                                        'resolution-incomplete' if cut > artifacts[0] else 'resolution-malformed')

    def test_a_tree_cut_at_any_line_boundary_is_incomplete(self):
        lines = tree().split('\n')
        for cut in range(1, len(lines) - 1):
            with self.subTest(cut=cut):
                self.assertUndetermined(run(124, tree_text='\n'.join(lines[:cut]) + '\n'), 'resolution-incomplete')

    def test_a_listing_cut_inside_its_last_line_is_incomplete(self):
        # The last line cut inside its module name still matches a listed artifact; only the missing
        # final newline shows the cut.
        text = listing().rstrip('\n')
        self.assertTrue(text.endswith(' -- module org.yaml.snakeyaml'))
        cut = text[:-4]
        self.assertTrue(disposition.LISTED.fullmatch(cut.split('\n')[-1]))
        self.assertUndetermined(run(124, cut, tree_text=tree()), 'resolution-incomplete')
        self.assertUndetermined(run(124, text, tree_text=tree()), 'resolution-incomplete')
        # The tree needs its final newline too.
        self.assertUndetermined(run(124, tree_text=tree().rstrip('\n')), 'resolution-incomplete')

    def test_every_byte_prefix_of_the_listing_is_undetermined(self):
        text = listing()
        last = text.rindex('\n   ') + 1  # the start of the last artifact line
        end = text.index('\n', last) + 1
        for size in list(range(0, len(text), 61)) + list(range(last, end)):
            if size >= end:
                continue
            with self.subTest(size=size):
                self.assertEqual(run(124, text[:size], tree_text=tree())['outcome'], 'undetermined')
        for size in range(end, len(text) + 1):  # every artifact line is whole
            self.assertEqual(run(124, text[:size], tree_text=tree())['outcome'], 'not_affected')

    def test_a_tree_that_disagrees_with_the_listing_is_incomplete(self):
        changes = [
            ('commons-text:jar:1.15.0:compile', 'commons-text:jar:1.14.0:compile'),  # another version
            ('commons-text:jar:1.15.0:compile', 'commons-text:jar:1.15.0:test'),      # another scope
            ('org.apache.commons:commons-text', 'org.apache.commons:commons-texts'),   # another artifact
        ]
        for old, new in changes:
            with self.subTest(old=old, new=new):
                self.assertIn(old, tree())
                self.assertUndetermined(run(125, tree_text=tree().replace(old, new, 1)), 'resolution-incomplete')
        # A duplicated node: the same set, another multiset.
        line = next(line for line in tree().split('\n') if 'commons-text' in line)
        self.assertUndetermined(run(125, tree_text=tree().replace(line, line + '\n' + line, 1)), 'resolution-incomplete')
        # The listing loses the line the tree keeps, and the other way round.
        listed = next(line for line in listing().split('\n') if 'commons-text:jar' in line)
        self.assertUndetermined(run(125, listing().replace(listed + '\n', ''), tree_text=tree()), 'resolution-incomplete')

    def test_the_tree_is_read_strictly(self):
        root = 'org.example:app:jar:1\n'
        good = root + '+- g:a:jar:1:compile\n|  \\- g:b:jar:1:compile\n\\- g:c:jar:1:test (optional)\n'
        self.assertEqual(disposition.parse_tree(good), [('g', 'a', 'jar', '', '1', 'compile'), ('g', 'b', 'jar', '', '1', 'compile'),
                                                        ('g', 'c', 'jar', '', '1', 'test')])
        self.assertEqual(disposition.parse_tree(root), [])
        self.assertEqual(disposition.parse_tree(root + '\\- g:a:test-jar:tests:1:test\n'), [('g', 'a', 'test-jar', 'tests', '1', 'test')])
        bad = {
            'no project line': '+- g:a:jar:1:compile\n',
            'cut inside a branch': root + '+- g:a:jar:1:compile\n',
            'cut below an open branch': root + '+- g:a:jar:1:compile\n|  \\- g:b:jar:1:compile\n',
            'an open child branch': root + '+- g:a:jar:1:compile\n|  +- g:b:jar:1:compile\n\\- g:c:jar:1:compile\n',
            'a sibling after the last child': root + '\\- g:a:jar:1:compile\n\\- g:c:jar:1:compile\n',
            'a skipped level': root + '\\- g:a:jar:1:compile\n      \\- g:b:jar:1:compile\n',
            'a wrong ancestor rail': root + '+- g:a:jar:1:compile\n   \\- g:b:jar:1:compile\n\\- g:c:jar:1:compile\n',
            'a rail below a last child': root + '\\- g:a:jar:1:compile\n|  \\- g:b:jar:1:compile\n',
            'log noise': root + '[INFO] BUILD SUCCESS\n\\- g:a:jar:1:compile\n',
            'no scope': root + '\\- g:a:jar:1\n',
            'verbose omission': root + '\\- (g:a:jar:1:compile - omitted for duplicate)\n',
            'no final newline': root + '\\- g:a:jar:1:compile',
            'empty': '',
        }
        for name, text in bad.items():
            with self.subTest(name), self.assertRaises(disposition.ListingError) as caught:
                disposition.parse_tree(text)
            self.assertEqual(caught.exception.code, 'resolution-incomplete', name)

    def test_a_module_without_dependencies_needs_a_tree_without_nodes(self):
        none = disposition.LIST_HEADER + '\n   none\n\n'
        self.assertEqual(run(124, none, tree_text='org.example:app:pom:1\n')['justification'], 'component_not_present')
        self.assertUndetermined(run(124, none, tree_text='org.example:app:pom:1\n\\- g:a:jar:1:compile\n'),
                                'resolution-incomplete')

    def test_the_cli_treats_a_missing_empty_or_unreadable_listing_as_a_resolver_failure(self):
        with tempfile.TemporaryDirectory() as directory:
            empty = Path(directory) / 'empty.list'
            empty.write_text('')
            for path in (Path(directory) / 'missing.list', empty, Path(directory)):
                with self.subTest(path=path.name):
                    code, out, _ = CommandLineTests.cli(self, 'decide', '--issue', str(FIXTURES / 'issue-124.md'), '--dependency-list',
                                                        str(path), '--module', 'rest-villains', '--repository', REPO,
                                                        '--revision', SHA, '--timestamp', TIME, '--out', directory + '/out')
                    self.assertEqual((code, json.loads(out)['reason']), (0, 'resolution-failed'))
                    self.assertFalse((Path(directory) / 'out' / 'vex.json').exists())
            # Undecodable bytes never pass a line check: a record, not a refusal.
            broken = Path(directory) / 'broken.list'
            broken.write_bytes(listing().encode().replace(b'commons-text', b'commons-t\xffxt', 1))
            code, out, _ = CommandLineTests.cli(self, 'decide', '--issue', str(FIXTURES / 'issue-124.md'), '--dependency-list',
                                                str(broken), '--module', 'rest-villains', '--repository', REPO,
                                                '--revision', SHA, '--timestamp', TIME, '--out', directory + '/out')
            self.assertEqual((code, json.loads(out)['reason']), (0, 'resolution-malformed'))

    def test_the_cli_requires_the_tree_and_refuses_to_decide_without_it(self):
        with tempfile.TemporaryDirectory() as directory, contextlib.redirect_stderr(io.StringIO()):
            with self.assertRaises(SystemExit) as caught:
                CommandLineTests.cli(self, 'decide', '--no-tree', '--issue', str(FIXTURES / 'issue-124.md'), '--dependency-list',
                                     str(FIXTURES / 'rest-villains-cc84539e.list'), '--module', 'rest-villains',
                                     '--repository', REPO, '--revision', SHA, '--timestamp', TIME, '--out', directory)
            self.assertEqual(caught.exception.code, 2)
            for tree_path, reason in ((Path(directory) / 'missing.tree', 'resolution-incomplete'), (Path(directory), 'resolution-incomplete')):
                code, out, _ = CommandLineTests.cli(self, 'decide', '--issue', str(FIXTURES / 'issue-124.md'), '--dependency-list',
                                                    str(FIXTURES / 'rest-villains-cc84539e.list'), '--dependency-tree', str(tree_path),
                                                    '--module', 'rest-villains', '--repository', REPO, '--revision', SHA,
                                                    '--timestamp', TIME, '--out', directory + '/out')
                self.assertEqual((code, json.loads(out)['reason']), (0, reason))
            big = Path(directory) / 'big.tree'
            big.write_text(tree() * 60)
            code, out, _ = CommandLineTests.cli(self, 'decide', '--issue', str(FIXTURES / 'issue-124.md'), '--dependency-list',
                                                str(FIXTURES / 'rest-villains-cc84539e.list'), '--dependency-tree', str(big),
                                                '--module', 'rest-villains', '--repository', REPO, '--revision', SHA,
                                                '--timestamp', TIME, '--out', directory + '/out')
            self.assertEqual((code, json.loads(out)['reason']), (0, 'resolution-too-large'))

    def test_a_non_zero_exit_reads_neither_file(self):
        with tempfile.TemporaryDirectory() as directory, \
                unittest.mock.patch.object(disposition, '_resolver_output', side_effect=AssertionError('read')):
            code, out, _ = CommandLineTests.cli(self, 'decide', '--issue', str(FIXTURES / 'issue-124.md'), '--dependency-list',
                                                str(FIXTURES / 'rest-villains-cc84539e.list'), '--resolver-exit', '124',
                                                '--module', 'rest-villains', '--repository', REPO, '--revision', SHA,
                                                '--timestamp', TIME, '--out', directory)
            self.assertEqual((code, json.loads(out)['reason']), (0, 'resolution-failed'))


_CHECKOUT = []


def fixture_checkout():
    """A checkout holding rest-villains/pom.xml (the fixture), made once per test run."""
    if not _CHECKOUT:
        directory = tempfile.mkdtemp()
        atexit.register(shutil.rmtree, directory, True)
        os.makedirs(directory + '/rest-villains')
        shutil.copyfile(FIXTURES / 'rest-villains-cc84539e.pom', directory + '/rest-villains/pom.xml')
        _CHECKOUT.append(directory)
    return _CHECKOUT[0]


class CommandLineTests(unittest.TestCase):
    def cli(self, *argv):
        # A decide call that names no tree gets the fixture's, the tree of the listing fixture's run;
        # ListingIntegrityTests covers the tree argument itself, including its absence.
        if argv and argv[0] == 'decide' and '--dependency-tree' not in argv and '--no-tree' not in argv:
            argv = argv + ('--dependency-tree', str(FIXTURES / 'rest-villains-cc84539e.tree'))
        # Likewise the effective POM of that run; EffectivePomTests covers the argument.
        if argv and argv[0] == 'decide' and '--effective-pom' not in argv and '--no-pom' not in argv:
            argv = argv + ('--effective-pom', str(FIXTURES / 'rest-villains-cc84539e.effective-pom.xml'))
        # And the baseline: the listing of the same project without overrides (BaselineTests).
        if argv and argv[0] == 'decide' and '--baseline-list' not in argv and '--no-baseline' not in argv:
            argv = argv + ('--baseline-list', str(FIXTURES / 'rest-villains-cc84539e.list'))
        # And the profile check's inputs: the reported profiles and a checkout holding the module's POM
        # (ProfileTests).
        if argv and argv[0] == 'decide' and '--reported-profiles' not in argv and '--no-profiles' not in argv:
            argv = argv + ('--reported-profiles', str(FIXTURES / 'rest-villains-cc84539e.profiles'))
        if argv and argv[0] == 'decide' and '--checkout' not in argv:
            argv = argv + ('--checkout', fixture_checkout(), '--local-repository', fixture_checkout() + '/no-repository')
        argv = tuple(a for a in argv if a not in ('--no-tree', '--no-pom', '--no-baseline', '--no-profiles'))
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

    def test_an_oversized_listing_is_recorded_as_undetermined(self):
        with tempfile.TemporaryDirectory() as directory:
            self.decide(directory, 124)
            big = Path(directory) / 'big.list'
            big.write_text(listing() * 60)
            code, out, _ = self.cli('decide', '--issue', str(FIXTURES / 'issue-124.md'), '--dependency-list', str(big),
                                    '--module', 'rest-villains', '--repository', REPO, '--revision', SHA, '--timestamp', TIME,
                                    '--out', directory)
            self.assertEqual((code, json.loads(out)['reason']), (0, 'resolution-too-large'))
            self.assertFalse((Path(directory) / 'comment.md').exists())
            self.assertFalse((Path(directory) / 'vex.json').exists())

    def test_the_output_directory_is_created(self):
        with tempfile.TemporaryDirectory() as directory:
            out = Path(directory) / 'new' / 'out'
            self.assertEqual(self.decide(str(out), 125)[0], 0)
            self.assertTrue((out / 'vex.json').is_file())

    def test_the_cli_passes_unchecked_packages(self):
        # A versioned, digit-led or underscore-led coordinate is a named package too (end to end through the CLI).
        for named in ('`org.springframework:spring-webmvc`', 'g.b:other@1', 'g.b:2fa', 'g.b:_core'):
            with self.subTest(named=named), tempfile.TemporaryDirectory() as directory:
                issue = Path(directory) / 'issue.md'
                issue.write_text(body(124) + f'\nAlso named: {named}.\n')
                code, out, _ = self.cli('decide', '--issue', str(issue), '--dependency-list',
                                        str(FIXTURES / 'rest-villains-cc84539e.list'), '--module', 'rest-villains',
                                        '--repository', REPO, '--revision', SHA, '--timestamp', TIME, '--out', directory)
                self.assertEqual((code, json.loads(out)['reason']), (0, 'unchecked-package'))

    def test_the_finding_detector_is_linear(self):
        import time
        line = 'CVE-' * 8192 + ' ' + 'x' * 1000  # within the body bound, no package or fixed
        started = time.monotonic()
        self.assertFalse(disposition.finding_like(line * 8))
        self.assertLess(time.monotonic() - started, 0.5)
        self.assertTrue(disposition.finding_like('- m: CVE-2099-0001 high, package g:a, fixed in 2.'))
        # Either order: a line with an identifier and a package or fix word is a finding-like line.
        self.assertTrue(disposition.finding_like('fixed in 2, see CVE-2099-0001'))
        self.assertTrue(disposition.finding_like('package g:a, CVE-2099-0002 high'))
        self.assertFalse(disposition.finding_like('see CVE-2099-0001 for details'))

    def test_a_finding_in_reverse_order_refuses_the_body(self):
        with tempfile.TemporaryDirectory() as directory:
            issue = Path(directory) / 'issue.md'
            issue.write_text(body(125) + '\npackage org.apache.commons:commons-text, CVE-2099-0002 high\n')
            code, out, err = self.cli('decide', '--issue', str(issue), '--dependency-list',
                                      str(FIXTURES / 'rest-villains-cc84539e.list'), '--module', 'rest-villains',
                                      '--repository', REPO, '--revision', SHA, '--timestamp', TIME, '--out', directory)
            self.assertNotEqual(code, 0)
            self.assertFalse((Path(directory) / 'vex.json').exists())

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


class EffectivePomTests(unittest.TestCase):
    """#1732 stage 2 audit: a plugin <configuration> wins over the command line and narrows the listing and
    the tree alike, so the effective POM of the same run must configure none of their parameters."""

    PLUGIN = '<plugin><artifactId>maven-dependency-plugin</artifactId><version>3.8.1</version>%s</plugin>'

    def assertUndetermined(self, record, reason):
        self.assertEqual((record['outcome'], record['justification'], record['reason']), ('undetermined', None, reason))
        self.assertIsNone(record['resolution']['effectivePom']['sha256'])

    def decided(self, record):
        self.assertEqual(record['outcome'], 'not_affected', record['reason'])

    def test_the_parameter_set_is_the_plugin_descriptors(self):
        descriptor = json.loads((FIXTURES / 'maven-plugin-parameters.json').read_text())
        goals = descriptor['plugins']['org.apache.maven.plugins:maven-dependency-plugin:3.8.1']['goals']
        self.assertEqual(sorted(goals), ['list', 'tree'])
        self.assertEqual(disposition.DEPENDENCY_PLUGIN_PARAMETERS,
                         {p['name'] for goal in goals.values() for p in goal} | {p['alias'] for goal in goals.values()
                                                                                 for p in goal if p['alias']})
        self.assertEqual(disposition.EFFECTIVE_POM_RESOLVER,
                         next(iter(set(descriptor['plugins']) - {'org.apache.maven.plugins:maven-dependency-plugin:3.8.1'}))
                         + ':effective-pom')

    def test_the_real_effective_pom_is_decided_with_its_evidence(self):
        for number in (124, 125):
            record = run(number)
            self.decided(record)
            self.assertEqual(record['resolution']['effectivePom'], {
                'tool': disposition.EFFECTIVE_POM_RESOLVER,
                'sha256': disposition.hashlib.sha256(effective_pom().encode()).hexdigest()})

    def test_every_list_or_tree_parameter_configured_anywhere_is_refused(self):
        managed = '<artifactId>maven-dependency-plugin</artifactId>\n          <version>3.7.0</version>\n'
        self.assertEqual(effective_pom().count(managed), 1, 'the real pluginManagement entry')
        for name in sorted(disposition.DEPENDENCY_PLUGIN_PARAMETERS):
            element = f'<{name}>x</{name}>'
            config = f'<configuration>{element}</configuration>'
            places = {
                'plugins': pom(f'<plugins>{self.PLUGIN % config}</plugins>'),
                'pluginManagement': pom(f'<pluginManagement><plugins>{self.PLUGIN % config}</plugins></pluginManagement>'),
                'default-cli': pom('<plugins>' + self.PLUGIN % f'<executions><execution><id> default-cli </id>{config}'
                                   '</execution></executions>' + '</plugins>'),
                'reportSet': pom('', extra='<reporting><plugins>' + self.PLUGIN % (
                    f'<reportSets><reportSet><id>r</id>{config}</reportSet></reportSets>') + '</plugins></reporting>'),
                'profile': pom('', extra=f'<profiles><profile><id>p</id><build><plugins>{self.PLUGIN % config}</plugins>'
                               '</build></profile></profiles>'),
                'groupId': pom('<plugins><plugin><groupId>org.apache.maven.plugins</groupId><artifactId>maven-dependency-plugin'
                               f'</artifactId>{config}</plugin></plugins>'),
                'no-namespace': pom(f'<plugins>{self.PLUGIN % config}</plugins>', namespace=False),
                'empty-element': pom(f'<plugins>{self.PLUGIN % f"<configuration><{name}/></configuration>"}</plugins>'),
                'real-pluginManagement': effective_pom().replace(managed, managed + f'          {config}\n'),
            }
            for place, text in places.items():
                with self.subTest(name=name, place=place):
                    tree_text = tree() if place.startswith('real') else None
                    self.assertUndetermined(run(124, tiny('org.example:x:jar:1:compile') if not tree_text else None,
                                                tree_text=tree_text, pom_text=text), 'resolution-narrowed')

    def test_configuration_that_cannot_reach_the_command_line_goals_is_decided(self):
        controls = {
            # Another execution's configuration applies to that execution only; copy-dependencies is common.
            'other-execution': '<plugins>' + self.PLUGIN % (
                '<executions><execution><id>copy</id><goals><goal>copy-dependencies</goal></goals><configuration>'
                '<includeScope>runtime</includeScope></configuration></execution></executions>') + '</plugins>',
            'default-execution': '<plugins>' + self.PLUGIN % (
                '<executions><execution><configuration><includeScope>runtime</includeScope></configuration>'
                '</execution></executions>') + '</plugins>',
            # A parameter of another goal (analyze) is not one of list's or tree's.
            'analyze-parameter': '<plugins>' + self.PLUGIN % (
                '<configuration><ignoredUnusedDeclaredDependencies><i>a:b</i></ignoredUnusedDeclaredDependencies>'
                '</configuration>') + '</plugins>',
            'other-plugin': '<plugins><plugin><artifactId>maven-assembly-plugin</artifactId><configuration>'
                            '<includeScope>compile</includeScope><excludes>x</excludes></configuration></plugin></plugins>',
            'version-only': '<pluginManagement><plugins>' + self.PLUGIN % '' + '</plugins></pluginManagement>',
            'build-extension': '<extensions><extension><groupId>g</groupId><artifactId>e</artifactId><version>1</version>'
                               '</extension></extensions>',
        }
        for name, build in controls.items():
            with self.subTest(name):
                self.decided(run(124, tiny('org.example:x:jar:1:compile'), pom_text=pom(build)))

    def test_the_effective_pom_must_be_the_trees_project(self):
        text = tiny('org.example:x:jar:1:compile')
        for coordinates in ('org.example:other:jar:1', 'org.other:root:jar:1', 'org.example:root:jar:2',
                            'org.example:root:war:1', 'org.example:root:pom:1'):
            with self.subTest(coordinates):
                self.assertUndetermined(run(124, text, pom_text=pom(coordinates=coordinates)), 'resolution-malformed')
        # The packaging defaults to jar, as in Maven.
        self.decided(run(124, text, tree_text='org.example:root:jar:1\n\\- org.example:x:jar:1:compile\n',
                         pom_text=pom(coordinates='org.example:root:jar:1')))
        self.decided(run(124, text, tree_text='org.example:root:war:1\n\\- org.example:x:jar:1:compile\n',
                         pom_text=pom(coordinates='org.example:root:war:1')))
        self.assertUndetermined(run(124, pom_text=pom(coordinates='org.example:root:jar:1')), 'resolution-malformed')

    def test_a_missing_oversized_or_malformed_effective_pom_is_never_decided(self):
        text = tiny('org.example:x:jar:1:compile')
        cases = {
            'missing': ('', 'resolution-failed'),
            'not-xml': ('not xml\n', 'resolution-malformed'),
            'cut': (pom()[:-20], 'resolution-malformed'),
            'doctype': ('<!DOCTYPE project>' + pom().split('?>', 1)[1], 'resolution-malformed'),
            'entity': (pom().replace('<build>', '<build>&x;'), 'resolution-malformed'),
            'internal-entity': ('<?xml version="1.0"?><!DOCTYPE p [<!ENTITY x "y">]>' + pom().split('?>', 1)[1],
                                'resolution-malformed'),
            'projects': ('<projects>' + pom().split('?>', 1)[1] + '</projects>', 'resolution-malformed'),
            'other-namespace': (pom().replace('http://maven.apache.org/POM/4.0.0', 'urn:x'), 'resolution-malformed'),
            'two-group-ids': (pom().replace('<groupId>', '<groupId>org.example</groupId><groupId>', 1), 'resolution-malformed'),
            'oversized': (pom(extra='<!--' + 'x' * disposition.MAX_POM_BYTES + '-->'), 'resolution-too-large'),
        }
        for name, (pom_text, reason) in cases.items():
            with self.subTest(name):
                self.assertUndetermined(run(124, text, pom_text=pom_text), reason)
        advisory, source = disposition.parse_advisory(body(124))
        record = disposition.decide(advisory, source, listing(), repository=REPO, revision=SHA, module='rest-villains',
                                    unchecked=[], tree=tree(), effective_pom=None, baseline=listing(), **chain())
        self.assertUndetermined(record, 'resolution-too-large')
        # The tree's cut-off check comes first, and a narrowing configuration never hides a cut-off.
        self.assertEqual(run(124, tree_text='', pom_text='')['reason'], 'resolution-incomplete')

    def test_the_cli_requires_the_effective_pom(self):
        with tempfile.TemporaryDirectory() as directory, contextlib.redirect_stderr(io.StringIO()):
            args = ('--issue', str(FIXTURES / 'issue-124.md'), '--dependency-list', str(FIXTURES / 'rest-villains-cc84539e.list'),
                    '--module', 'rest-villains', '--repository', REPO, '--revision', SHA, '--timestamp', TIME,
                    '--out', directory + '/out')
            with self.assertRaises(SystemExit) as caught:
                CommandLineTests.cli(self, 'decide', '--no-pom', *args)
            self.assertEqual(caught.exception.code, 2)
            big = Path(directory) / 'big.xml'
            big.write_text(effective_pom() * 20)
            narrowed = Path(directory) / 'narrowed.xml'
            narrowed.write_text(pom(f'<plugins>{self.PLUGIN % "<configuration><includeScope>compile</includeScope></configuration>"}'
                                    '</plugins>', coordinates='io.quarkus.sample.super-heroes:rest-villains:jar:1.0'))
            # Its own bound (8 MiB), not the listing's 2 MiB: large BOM-managed projects stay decidable.
            large = Path(directory) / 'large.xml'
            large.write_text(effective_pom().replace('<project ', '<!--' + 'x' * (3 * 1024 * 1024) + '-->\n<project ', 1))
            for path, reason in ((Path(directory) / 'missing.xml', 'resolution-failed'), (Path(directory), 'resolution-failed'),
                                 (big, 'resolution-too-large'), (narrowed, 'resolution-narrowed'), (large, None)):
                code, out, _ = CommandLineTests.cli(self, 'decide', '--effective-pom', str(path), *args)
                self.assertEqual((code, json.loads(out)['reason']), (0, reason), path.name)


class BaselineTests(unittest.TestCase):
    """#1732 stage 2 delta audit: the run's overrides are inputs of profile activation too (a profile
    activated by !mdep.skip is active in every normal build and inactive only in the decided run), so a
    baseline list goal without any override must resolve the same artifacts."""

    def assertDrift(self, record):
        self.assertEqual((record['outcome'], record['justification'], record['reason']),
                         ('undetermined', None, 'resolution-drift'))
        self.assertIsNone(record['resolution']['baseline']['sha256'])

    def test_the_same_artifacts_are_decided_with_the_baseline_as_evidence(self):
        for number in (124, 125):
            record = run(number)
            self.assertEqual(record['outcome'], 'not_affected')
            self.assertEqual(record['resolution']['baseline'], {
                'tool': disposition.RESOLVER, 'overrides': False, 'artifacts': 453,
                'sha256': disposition.hashlib.sha256(listing().encode()).hexdigest()})
        # Order and the JPMS module names do not count, as in the cross-check.
        lines = listing().split('\n')
        body = [line for line in lines if line.startswith('   ')]
        reordered = '\n'.join(lines[:lines.index(body[0])] + sorted(re.sub(' -- module .*', '', line) for line in body)
                              + lines[lines.index(body[-1]) + 1:])
        self.assertEqual(run(124, baseline=reordered)['outcome'], 'not_affected')

    def test_a_baseline_that_resolved_other_artifacts_is_drift(self):
        text = tiny('org.apache.commons:commons-text:jar:1.10.0:compile', 'org.yaml:snakeyaml:jar:2.6:test')
        issue = '> rest-villains: CVE-2099-0002 high, package org.yaml:snakeyaml@2.5, fixed in 2.7.\n'
        self.assertEqual(run(issue, text)['outcome'], 'affected')
        cases = {
            # An absence-activated profile declares the dependency in every normal build only.
            'missing-from-the-run': (tiny('org.apache.commons:commons-text:jar:1.10.0:compile'), text),
            # A pom property narrowed the plain goal.
            'missing-from-the-baseline': (text, tiny('org.apache.commons:commons-text:jar:1.10.0:compile')),
            # A value-activated profile pinned another version in the run only.
            'version': (tiny('org.apache.commons:commons-text:jar:1.10.0:compile', 'org.yaml:snakeyaml:jar:2.7:test'), text),
            'scope': (text, text.replace(':2.6:test', ':2.6:compile')),
            'classifier': (text, text.replace('snakeyaml:jar:2.6', 'snakeyaml:jar:android:2.6')),
            'type': (text, text.replace('snakeyaml:jar:2.6', 'snakeyaml:pom:2.6')),
            'duplicate': (text, text + '   org.yaml:snakeyaml:jar:2.6:test\n'),
            'not-a-listing': (text, 'not a listing\n'),
            'header-only': (text, disposition.LIST_HEADER + '\n'),
        }
        for name, (decided, baseline) in cases.items():
            with self.subTest(name):
                self.assertDrift(run(issue, decided, baseline=baseline))

    def test_a_missing_or_oversized_baseline_is_never_decided(self):
        self.assertEqual(run(124, baseline='')['reason'], 'resolution-failed')
        advisory, source = disposition.parse_advisory(body(124))
        record = disposition.decide(advisory, source, listing(), repository=REPO, revision=SHA, module='rest-villains',
                                    unchecked=[], tree=tree(), effective_pom=effective_pom(), baseline=None, **chain())
        self.assertEqual(record['reason'], 'resolution-too-large')
        # The listing's own checks come first: a cut-off listing is never reported as drift.
        self.assertEqual(run(124, tree_text='', baseline='')['reason'], 'resolution-incomplete')

    def test_the_cli_requires_the_baseline(self):
        with tempfile.TemporaryDirectory() as directory, contextlib.redirect_stderr(io.StringIO()):
            args = ('--issue', str(FIXTURES / 'issue-124.md'), '--dependency-list', str(FIXTURES / 'rest-villains-cc84539e.list'),
                    '--module', 'rest-villains', '--repository', REPO, '--revision', SHA, '--timestamp', TIME,
                    '--out', directory + '/out')
            with self.assertRaises(SystemExit) as caught:
                CommandLineTests.cli(self, 'decide', '--no-baseline', *args)
            self.assertEqual(caught.exception.code, 2)
            big = Path(directory) / 'big.list'
            big.write_text(listing() * 60)
            drift = Path(directory) / 'drift.list'
            drift.write_text(listing().replace('commons-text:jar:1.15.0', 'commons-text:jar:1.14.0', 1))
            for path, reason in ((Path(directory) / 'missing.list', 'resolution-failed'), (big, 'resolution-too-large'),
                                 (drift, 'resolution-drift'), (FIXTURES / 'rest-villains-cc84539e.list', None)):
                code, out, _ = CommandLineTests.cli(self, 'decide', '--baseline-list', str(path), *args)
                self.assertEqual((code, json.loads(out)['reason']), (0, reason), path.name)


def profile(activation='', ident='p'):
    return f'<profile><id>{ident}</id>{activation}</profile>'


class ProfileTests(unittest.TestCase):
    """#1732 stage 2 second delta audit: a profile keyed on what both task runs share but a default build
    does not (-Dmaven.repo.local, a step environment variable, the image's JDK, a file under user.home)
    hid a dependency in both runs alike, so the drift check could not see it. Every profile of the module
    and its parents that the build environment decides is refused."""

    ROOT = 'org.example:root:jar:1'
    cli = CommandLineTests.cli

    def decide(self, chain_models, ids=None, settings=()):
        listed = disposition.parse_listing(listing())
        text = ''.join(f"   {a['group']}:{a['artifact']}:{a['type']}:{a['version']}:{a['scope']}\n" for a in listed[:3])
        text = 'The following files have been resolved:\n' + text + '\n'
        if ids is None:
            ids = sorted({i for m in chain_models for i in re.findall(r'<id>([^<]*)</id>', m['text'])})
        return run(124, text, model=chain_models, profiles=reported(self.ROOT, ids, settings))

    def assertOutcome(self, record, reason):
        self.assertEqual((record['outcome'], record['reason']), ('undetermined', reason), record['reason'])
        self.assertIsNone(record['resolution']['profiles']['sha256'])

    def test_rest_villains_profiles_are_decided_and_recorded(self):
        record = run(124)
        self.assertEqual((record['outcome'], record['justification']), ('not_affected', 'component_not_present'))
        evidence = record['resolution']['profiles']
        self.assertEqual(evidence['tool'], 'org.apache.maven.plugins:maven-help-plugin:3.6.0:all-profiles')
        self.assertEqual(evidence['scope'], 'default-profile-build')
        self.assertEqual(evidence['propertyKeyed'], ['it-coverage:it-coverage', 'native:native'])
        self.assertEqual(evidence['explicitOnly'], [])
        self.assertEqual(evidence['uncovered'], ['it-coverage:it-coverage', 'native:native'])
        self.assertEqual(evidence['models'], [{'source': 'checkout',
                                               'coordinates': 'io.quarkus.sample.super-heroes:rest-villains:1.0',
                                               'sha256': disposition._digest(module_pom())}])
        self.assertEqual(evidence['sha256'], disposition._digest(reported_profiles()))
        self.assertEqual(run(125)['justification'], 'vulnerable_code_not_present')

    def test_a_profile_the_environment_decides_is_refused_in_the_module_or_any_parent(self):
        conditions = {
            'jdk': '<jdk>[11,25)</jdk>', 'os': '<os><family>unix</family></os>',
            'file exists': '<file><exists>${user.home}/.m2</exists></file>', 'file missing': '<file><missing>x</missing></file>',
            'env': '<property><name>env.LISTING</name></property>', 'not env': '<property><name>!env.LISTING</name></property>',
            'local repository': '<property><name>!maven.repo.local</name></property>',
            'tail': '<property><name>maven.repo.local.tail</name></property>',
            'system': '<property><name>java.version</name><value>25</value></property>',
            'underscore': '<property><name>!guice_custom_class_loading</name></property>',
            'task absence': '<property><name>!excludeReactor</name></property>',
            'task value': '<property><name>scope</name><value>test</value></property>',
            'task dotted': '<property><name>!mdep.skip</name></property>',
            'interpolated': '<property><name>${x}</name></property>', 'no name': '<property><value>x</value></property>',
            'two properties': '<property><name>a</name></property><property><name>b</name></property>',
            # CodeRabbit: the value is interpolated from the environment, which env -i clears in both runs.
            'environment value': '<property><name>packaging</name><value>${env.PACKAGING}</value></property>',
            'system value': '<property><name>!flavour</name><value>${java.version}</value></property>',
            'unknown property child': '<property><name>a</name><other/></property>',
            'packaging (Maven 4)': '<packaging>jar</packaging>', 'condition (Maven 4)': '<condition>true</condition>',
            'activeByDefault not boolean': '<activeByDefault>yes</activeByDefault>',
            'with activeByDefault': '<activeByDefault>true</activeByDefault><jdk>25</jdk>',
        }
        parent = '<parent><groupId>org.example</groupId><artifactId>parent</artifactId><version>1</version></parent>'
        for name, condition in conditions.items():
            activation = profile(f'<activation>{condition}</activation>')
            with self.subTest(name=name, where='module'):
                self.assertOutcome(self.decide(models(raw_pom(profiles=activation), 'org.example:root:1')),
                                   'resolution-profile-conditional')
            with self.subTest(name=name, where='parent'):
                chain_models = [{'source': 'checkout', 'coordinates': 'org.example:root:1', 'text': raw_pom(parent=parent)},
                                {'source': 'repository', 'coordinates': 'org.example:parent:1',
                                 'text': raw_pom('org.example:parent:1', profiles=activation)}]
                self.assertOutcome(self.decide(chain_models), 'resolution-profile-conditional')

    def test_profiles_a_default_build_and_the_task_decide_alike_are_allowed_and_listed(self):
        profiles = (profile('<activation><activeByDefault>true</activeByDefault></activation>', 'on')
                    + profile('<activation><property><name>native</name></property></activation>', 'native')
                    + profile('<activation><property><name>!skip-it</name></property></activation>', 'it')
                    + profile('<activation><property><name>release</name><value>true</value></property></activation>', 'rel')
                    + profile('', 'production') + profile('<activation><activeByDefault>false</activeByDefault></activation>', 'off'))
        record = self.decide(models(raw_pom(profiles=profiles), 'org.example:root:1'))
        self.assertEqual(record['outcome'], 'not_affected', record['reason'])
        evidence = record['resolution']['profiles']
        self.assertEqual(evidence['propertyKeyed'], ['it:skip-it', 'native:native', 'rel:release'])
        self.assertEqual(evidence['explicitOnly'], ['off', 'production'])
        # Every profile here is uncovered: the default one has activatable siblings (#1795 audit, P1).
        self.assertEqual(evidence['uncovered'], ['it:skip-it', 'native:native', 'off', 'on', 'production', 'rel:release'])
        self.assertEqual(disposition.uncovered_profiles(record), evidence['uncovered'])

    def test_every_system_property_of_the_pinned_image_is_refused(self):
        names = json.loads((FIXTURES / 'maven-system-properties.json').read_text())['names']
        self.assertIn('java.version', names)
        self.assertIn('guice_custom_class_loading', names)
        for name in names:
            with self.subTest(name=name):
                self.assertIsNone(disposition.PROFILE_PROPERTY.fullmatch(name))
        for name in ('native', 'it-coverage', 'skipTests', 'quick'):
            self.assertIsNotNone(disposition.PROFILE_PROPERTY.fullmatch(name), name)

    def test_the_walked_chain_must_have_the_profiles_maven_reported(self):
        chain_models = models(raw_pom(profiles=profile('', 'a') + profile('', 'b')), 'org.example:root:1')
        self.assertEqual(self.decide(chain_models)['outcome'], 'not_affected')
        self.assertEqual(self.decide(chain_models, settings=('mirror',))['outcome'], 'not_affected', 'settings profiles')
        for ids in (['a'], ['a', 'b', 'hidden-parent-profile'], []):
            with self.subTest(ids=ids):
                self.assertOutcome(self.decide(chain_models, ids=ids), 'resolution-malformed')

    def test_the_reported_profiles_are_read_strictly(self):
        good = reported(self.ROOT, ['a'])
        cases = {
            'another project': reported('org.example:other:jar:1', ['a']),
            'two headers': good + '[INFO] Listing Profiles for Project: org.example:root:jar:1\n',
            'no header': '  Profile Id: a (Active: false, Source: pom)\n',
            'foreign line': good + '[INFO]    org.yaml:snakeyaml:jar:2.6:test\n',
            'a warning': good + '[WARNING] something\n',
            'none and some': '[WARNING] No profiles detected!\n' + good,
            'odd source': good.replace('Source: pom', 'Source: external'),
            'odd id': good.replace('Profile Id: a', 'Profile Id: a b'),
        }
        chain_models = models(raw_pom(profiles=profile('', 'a')), 'org.example:root:1')
        for name, text in cases.items():
            with self.subTest(name=name):
                self.assertOutcome(self._with_profiles(chain_models, text), 'resolution-malformed')
        self.assertOutcome(self._with_profiles(chain_models, ''), 'resolution-failed')
        self.assertOutcome(self._with_profiles(chain_models, None), 'resolution-too-large')

    def _with_profiles(self, chain_models, text):
        listed = 'The following files have been resolved:\n   org.example:a:jar:1:compile\n\n'
        advisory, source = disposition.parse_advisory(body(124))
        return disposition.decide(advisory, source, listed, repository=REPO, revision=SHA, module='rest-villains',
                                  unchecked=[], tree=tree_of(listed), effective_pom=pom(), baseline=listed,
                                  models=chain_models, profiles=text)

    def test_a_chain_that_could_not_be_read_is_never_decided(self):
        self.assertOutcome(run(124, model=disposition.ListingError('resolution-malformed', 'x')), 'resolution-malformed')
        self.assertOutcome(run(124, model=[]), 'resolution-failed')
        many = profile('', 'p') * (disposition.MAX_PROFILES + 1)
        self.assertOutcome(self.decide(models(raw_pom(profiles=many), 'org.example:root:1'), ids=['p']), 'resolution-too-large')
        for text in ('<!DOCTYPE project [<!ENTITY a "b">]><project/>', '<project', '<other/>'):
            with self.subTest(text=text):
                self.assertOutcome(self.decide(models(text), ids=[]), 'resolution-malformed')
        bad_id = raw_pom(profiles='<profile><id>a b</id></profile>')
        self.assertOutcome(self.decide(models(bad_id), ids=[]), 'resolution-malformed')
        twice = raw_pom(profiles='<profile><id>a</id><activation/><activation/></profile>')
        self.assertOutcome(self.decide(models(twice)), 'resolution-malformed')

    def test_the_cli_reads_the_chain_and_records_its_errors(self):
        with tempfile.TemporaryDirectory() as directory:
            code, out, _ = CommandLineTests.decide(self, directory + '/out', 124)
            self.assertEqual((code, json.loads(out)['outcome']), (0, 'not_affected'))
            checkout = directory + '/checkout'
            os.makedirs(checkout + '/rest-villains')
            Path(checkout, 'rest-villains/pom.xml').write_text(
                module_pom().replace('<id>native</id>', '<id>native</id><activation><jdk>25</jdk></activation>', 1)
                .replace('<activation>\n        <property>\n          <name>native</name>\n        </property>\n      </activation>', ''))
            code, out, _ = CommandLineTests.decide(self, directory + '/out', 124, '--checkout', checkout,
                                                   '--local-repository', directory)
            self.assertEqual((code, json.loads(out)['reason']), (0, 'resolution-profile-conditional'))
            os.unlink(checkout + '/rest-villains/pom.xml')
            code, out, _ = CommandLineTests.decide(self, directory + '/out', 124, '--checkout', checkout,
                                                   '--local-repository', directory)
            self.assertEqual((code, json.loads(out)['reason']), (0, 'resolution-failed'))


class ModelChainTests(unittest.TestCase):
    """read_models: the module's POM and its parents, where Maven 3.9 reads them."""

    PARENT = '<parent><groupId>org.example</groupId><artifactId>{a}</artifactId><version>1</version>{rel}</parent>'

    def setUp(self):
        self.directory = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.directory)
        self.checkout = self.directory + '/checkout'
        self.private, self.tail = self.directory + '/private', self.directory + '/tail'
        os.makedirs(self.checkout + '/child')

    def write(self, path, text):
        os.makedirs(os.path.dirname(path), exist_ok=True)
        Path(path).write_text(text)

    def in_repository(self, repository, artifact, text):
        self.write(f'{repository}/org/example/{artifact}/1/{artifact}-1.pom', text)

    def parent(self, artifact, rel=''):
        return self.PARENT.format(a=artifact, rel=rel)

    def chain(self, module='child'):
        return [(m['source'], m['coordinates']) for m in
                disposition.read_models(self.checkout, module, [self.private, self.tail])]

    def assertRefused(self, reason, module='child'):
        with self.assertRaises(disposition.ListingError) as caught:
            self.chain(module)
        self.assertEqual(caught.exception.code, reason)

    def test_a_module_without_parent(self):
        self.write(self.checkout + '/child/pom.xml', raw_pom('org.example:child:1'))
        self.assertEqual(self.chain(), [('checkout', 'org.example:child:1')])
        self.write(self.checkout + '/pom.xml', raw_pom('org.example:root:1'))
        self.assertEqual(self.chain('.'), [('checkout', 'org.example:root:1')])

    def test_a_local_parent_then_a_repository_grandparent(self):
        self.write(self.checkout + '/child/pom.xml', raw_pom('org.example:child:1', parent=self.parent('local')))
        self.write(self.checkout + '/pom.xml', raw_pom('org.example:local:1', parent=self.parent('remote')))
        self.in_repository(self.tail, 'remote', raw_pom('org.example:remote:1'))
        self.assertEqual(self.chain(), [('checkout', 'org.example:child:1'), ('checkout', 'org.example:local:1'),
                                        ('repository', 'org.example:remote:1')])

    def test_a_relative_path_to_a_directory_or_a_file(self):
        self.write(self.checkout + '/parent/pom.xml', raw_pom('org.example:local:1'))
        for rel in ('../parent', '../parent/pom.xml'):
            with self.subTest(rel=rel):
                self.write(self.checkout + '/child/pom.xml', raw_pom('org.example:child:1',
                                                                     parent=self.parent('local', f'<relativePath>{rel}</relativePath>')))
                self.assertEqual(self.chain()[1], ('checkout', 'org.example:local:1'))

    def test_the_coordinates_decide_between_the_checkout_and_the_repository(self):
        # ../pom.xml is another project: Maven falls back to the repository, as with an empty relativePath.
        self.write(self.checkout + '/pom.xml', raw_pom('org.example:aggregator:1'))
        self.in_repository(self.tail, 'local', raw_pom('org.example:local:1'))
        for rel in ('', '<relativePath/>'):
            with self.subTest(rel=rel):
                self.write(self.checkout + '/child/pom.xml', raw_pom('org.example:child:1', parent=self.parent('local', rel)))
                self.assertEqual(self.chain()[1], ('repository', 'org.example:local:1'))
        # A local parent inherits its group and version from its own parent.
        self.write(self.checkout + '/pom.xml', '<project><parent><groupId>org.example</groupId><artifactId>remote</artifactId>'
                   '<version>1</version><relativePath/></parent><artifactId>local</artifactId></project>')
        self.in_repository(self.tail, 'remote', raw_pom('org.example:remote:1'))
        self.write(self.checkout + '/child/pom.xml', raw_pom('org.example:child:1', parent=self.parent('local')))
        self.assertEqual(self.chain()[1:], [('checkout', 'org.example:local:1'), ('repository', 'org.example:remote:1')])

    def test_the_private_repository_comes_before_the_cache(self):
        self.write(self.checkout + '/child/pom.xml', raw_pom('org.example:child:1', parent=self.parent('remote', '<relativePath/>')))
        self.in_repository(self.tail, 'remote', raw_pom('org.example:remote:1', profiles=profile('', 'tail')))
        self.in_repository(self.private, 'remote', raw_pom('org.example:remote:1', profiles=profile('', 'private')))
        models_read = disposition.read_models(self.checkout, 'child', [self.private, self.tail])
        self.assertIn('<id>private</id>', models_read[1]['text'])
        # A repository parent's own parent comes from a repository, whatever its relativePath says.
        self.write(self.checkout + '/pom.xml', raw_pom('org.example:grand:1'))
        self.in_repository(self.private, 'remote', raw_pom('org.example:remote:1', parent=self.parent('grand', '<relativePath>../pom.xml</relativePath>')))
        self.in_repository(self.tail, 'grand', raw_pom('org.example:grand:1'))
        self.assertEqual(self.chain()[2], ('repository', 'org.example:grand:1'))

    def test_a_chain_that_cannot_be_read_as_maven_did_is_refused(self):
        child = self.checkout + '/child/pom.xml'
        self.write(child, raw_pom('org.example:child:1', parent=self.parent('remote', '<relativePath/>')))
        self.assertRefused('resolution-malformed')  # in no repository
        self.write(child, raw_pom('org.example:child:1', parent=self.PARENT.format(a='remote', rel='').replace('1</version>', '${revision}</version>')))
        self.assertRefused('resolution-malformed')
        self.write(child, raw_pom('org.example:child:1', parent=self.parent('remote', '<relativePath/>') * 2))
        self.assertRefused('resolution-malformed')
        # A cycle.
        self.write(child, raw_pom('org.example:child:1', parent=self.parent('remote', '<relativePath/>')))
        self.in_repository(self.tail, 'remote', raw_pom('org.example:remote:1', parent=self.parent('remote')))
        self.assertRefused('resolution-malformed')
        # Too large.
        self.in_repository(self.tail, 'remote', raw_pom('org.example:remote:1') + ' ' * disposition.MAX_MODEL_BYTES)
        self.assertRefused('resolution-too-large')
        # The module has no POM.
        os.unlink(child)
        self.assertRefused('resolution-failed')

    def test_no_symbolic_link_and_nothing_outside_the_checkout(self):
        self.write(self.directory + '/elsewhere/pom.xml', raw_pom('org.example:local:1'))
        os.symlink(self.directory + '/elsewhere/pom.xml', self.checkout + '/pom.xml')
        self.write(self.checkout + '/child/pom.xml', raw_pom('org.example:child:1', parent=self.parent('local')))
        self.assertRefused('resolution-malformed')
        os.unlink(self.checkout + '/pom.xml')
        os.symlink(self.directory + '/elsewhere', self.checkout + '/parent')
        self.write(self.checkout + '/child/pom.xml', raw_pom('org.example:child:1', parent=self.parent('local', '<relativePath>../parent</relativePath>')))
        self.assertRefused('resolution-malformed')
        # Out of the checkout: refused when a file is there, the repository when none is.
        self.in_repository(self.tail, 'local', raw_pom('org.example:local:1'))
        self.write(self.checkout + '/child/pom.xml', raw_pom('org.example:child:1', parent=self.parent('local', '<relativePath>../../elsewhere</relativePath>')))
        self.assertRefused('resolution-malformed')
        self.write(self.checkout + '/child/pom.xml', raw_pom('org.example:child:1', parent=self.parent('local', '<relativePath>../../nothing</relativePath>')))
        self.assertEqual(self.chain()[1], ('repository', 'org.example:local:1'))
        self.write(self.checkout + '/pom.xml', raw_pom('org.example:root:1', parent=self.parent('local')))
        self.assertEqual(self.chain('.')[1], ('repository', 'org.example:local:1'), 'the root module: ../pom.xml is outside')


class SuppliedScopeTests(unittest.TestCase):
    """#1732 stage 3 design review V5: the runtime supplies a provided or system artifact, so a fixed
    version there proves nothing about the copy that runs."""

    def decide(self, scope, version='1.15.0'):
        text = tiny(f'org.apache.commons:commons-text:jar:{version}:{scope}', 'org.example:other:jar:1:compile')
        return run(marker_body([{'coordinates': TEXT, 'fixed': '1.10.0'}]), text)

    def test_a_fixed_package_in_provided_or_system_scope_is_undetermined(self):
        for scope in ('provided', 'system'):
            with self.subTest(scope=scope):
                record = self.decide(scope)
                self.assertEqual((record['outcome'], record['reason']), ('undetermined', 'provided-scope-only'))
                self.assertEqual(record['packages'][0]['status'], 'unknown')
                self.assertTrue(record['packages'][0]['supplied'])

    def test_the_positive_twins(self):
        for scope in ('compile', 'runtime', 'test'):
            with self.subTest(scope=scope):
                record = self.decide(scope)
                self.assertEqual((record['outcome'], record['justification']), ('not_affected', 'vulnerable_code_not_present'))
                self.assertNotIn('supplied', record['packages'][0])

    def test_a_vulnerable_provided_package_stays_affected(self):
        self.assertEqual(self.decide('provided', '1.9')['outcome'], 'affected')

    def test_any_supplied_variant_is_enough(self):
        text = tiny('org.apache.commons:commons-text:jar:1.15.0:compile', 'org.apache.commons:commons-text:jar:tests:1.15.0:provided')
        record = run(marker_body([{'coordinates': TEXT, 'fixed': '1.10.0'}]), text)
        self.assertEqual(record['reason'], 'provided-scope-only')


class RepositoryGrammarTests(unittest.TestCase):
    def test_the_repository_grammar_is_the_disposition_column_check(self):
        # #1805 item 3: one grammar for the check, the task and the dependency_dispositions column (0102).
        migration = (Path(__file__).resolve().parent.parent / 'runtime/k8s/internal/store/migrations/'
                     '0102_dependency_dispositions.sql').read_text()
        found = re.findall(r"repository text NOT NULL CHECK \(repository ~ '\^(.+?)\$'\)", migration)
        # Both tables of 0102 (dependency_dispositions and disposition_feedback) carry the check.
        self.assertEqual(len(found), 2)
        self.assertEqual(set(found), {disposition.REPOSITORY.pattern})


class UncoveredProfileTests(unittest.TestCase):
    """#1732 stage 3 design review V5: a profile outside the default build (explicitOnly, or keyed on a
    property a default build does not set) that could change the resolution refuses not_affected."""

    decide = ProfileTests.decide
    ROOT = ProfileTests.ROOT

    def outcome(self, profiles, project_extra=''):
        text = raw_pom(profiles=profiles).replace('<profiles>', project_extra + '<profiles>')
        record = self.decide(models(text, 'org.example:root:1'), ids=['p'])
        return record['outcome'], record['reason']

    def test_dependencies_dependency_management_or_repositories_are_refused(self):
        bodies = {'dependencies': '<dependencies><dependency><groupId>g</groupId><artifactId>a</artifactId>'
                                  '<version>1</version></dependency></dependencies>',
                  'dependencyManagement': '<dependencyManagement><dependencies/></dependencyManagement>',
                  'repositories': '<repositories><repository><id>r</id><url>https://example.org</url></repository></repositories>'}
        activations = {'explicit': '', 'property': '<activation><property><name>native</name></property></activation>',
                       'value': '<activation><property><name>release</name><value>true</value></property></activation>',
                       'inactive by default': '<activation><activeByDefault>false</activeByDefault></activation>'}
        for name, content in bodies.items():
            for kind, activation in activations.items():
                with self.subTest(element=name, activation=kind):
                    self.assertEqual(self.outcome(f'<profile><id>p</id>{activation}{content}</profile>'),
                                     ('undetermined', 'uncovered-profile-dependencies'))

    PIN = ('<dependencyManagement><dependencies><dependency><groupId>g</groupId><artifactId>a</artifactId>'
           '<version>1</version></dependency></dependencies></dependencyManagement>')

    def decided(self, profiles, ids):
        record = self.decide(models(raw_pom(profiles=profiles), 'org.example:root:1'), ids=ids)
        return (record['outcome'], record['reason']), record

    def test_a_profile_a_production_build_can_turn_off_may_not_pin(self):
        # #1795 audit P1: Maven turns off every activeByDefault profile of a POM when any sibling is
        # activated (-P or its property), and a !prop profile with -Dprop. A production -Pnative build
        # would drop the pin while the disposition says not_affected.
        default = f'<profile><id>p</id><activation><activeByDefault>true</activeByDefault></activation>{self.PIN}</profile>'
        explicit = '<profile><id>native</id><properties><quarkus.native.enabled>true</quarkus.native.enabled></properties></profile>'
        keyed = ('<profile><id>native</id><activation><property><name>native</name></property></activation>'
                 '<properties><quarkus.native.enabled>true</quarkus.native.enabled></properties></profile>')
        refused = ('undetermined', 'uncovered-profile-dependencies')
        for name, profiles, ids, tokens in (
                ('default plus an explicit sibling', default + explicit, ['p', 'native'], ['native', 'p']),
                ('default plus a property-keyed sibling', default + keyed, ['p', 'native'], ['native:native', 'p']),
                ('a negated property', f'<profile><id>p</id><activation><property><name>!skipPin</name></property>'
                                       f'</activation>{self.PIN}</profile>', ['p'], ['p:skipPin']),
                ('a negated value', f'<profile><id>p</id><activation><property><name>flavour</name><value>!lite</value>'
                                    f'</property></activation>{self.PIN}</profile>', ['p'], ['p:flavour'])):
            with self.subTest(name):
                outcome, record = self.decided(profiles, ids)
                self.assertEqual(outcome, refused)
                self.assertEqual(record['resolution']['profiles']['uncovered'], tokens)

    def test_a_covered_default_profile_may_not_pin_either(self):
        # #1805: an explicit -P !p drops a lone default profile, so a pin there is refused too
        # (profile-dependencies), wherever it sits; a covered profile still records no uncovered token.
        default = f'<profile><id>p</id><activation><activeByDefault>true</activeByDefault></activation>{self.PIN}</profile>'
        other = '<profile><id>q</id><activation><activeByDefault>true</activeByDefault></activation></profile>'
        later = ('<profile><id>q</id><activation><activeByDefault>true</activeByDefault></activation>'
                 f'{self.PIN}</profile>')
        empty = '<profile><id>p</id><activation><activeByDefault>true</activeByDefault></activation></profile>'
        for name, profiles, ids in (('alone', default, ['p']), ('with another default profile', default + other, ['p', 'q']),
                                    ('the second default profile', empty + later, ['p', 'q'])):
            with self.subTest(name):
                outcome, record = self.decided(profiles, ids)
                self.assertEqual(outcome, ('undetermined', 'profile-dependencies'))
        for element in ('<dependencies><dependency><groupId>g</groupId><artifactId>a</artifactId><version>1</version>'
                        '</dependency></dependencies>',
                        '<repositories><repository><id>r</id><url>https://example.org</url></repository></repositories>'):
            with self.subTest(element=element):
                self.assertEqual(self.decided('<profile><id>p</id><activation><activeByDefault>true</activeByDefault>'
                                              f'</activation>{element}</profile>', ['p'])[0],
                                 ('undetermined', 'profile-dependencies'))
        outcome, record = self.decided(other.replace('<id>q</id>', '<id>p</id>'), ['p'])
        self.assertEqual((outcome, record['resolution']['profiles']['uncovered']), (('not_affected', None), []))
        # A default profile next to an explicit sibling is uncovered, and allowed when it holds only build
        # properties no version reads.
        build = ('<profile><id>p</id><activation><activeByDefault>true</activeByDefault></activation>'
                 '<properties><quarkus.package.type>jar</quarkus.package.type></properties></profile>')
        outcome, record = self.decided(build + '<profile><id>native</id></profile>', ['p', 'native'])
        self.assertEqual(outcome, ('not_affected', None))
        self.assertEqual(record['resolution']['profiles']['uncovered'], ['native', 'p'])
        self.assertEqual(disposition.uncovered_profiles(record), ['native', 'p'])

    VERSIONED = ('<dependencyManagement><dependencies><dependency><groupId>g</groupId><artifactId>a</artifactId>'
                 '<version>${a.version}</version></dependency></dependencies></dependencyManagement>')
    OVERRIDE = '<properties><a.version>9</a.version></properties>'

    def test_coverage_is_decided_per_profile_and_per_pom(self):
        # #1805 item 2: the twins of the declared loop, on a version property. Both refuse it since the
        # #1805 audit P2; the reason says which: uncovered-profile-properties for an uncovered profile,
        # profile-properties for a covered one.
        def outcome(profiles, ids):
            text = raw_pom(profiles=profiles).replace('<profiles>', self.VERSIONED + '<profiles>')
            record = self.decide(models(text, 'org.example:root:1'), ids=ids)
            return record['outcome'], record['reason']
        default = '<activation><activeByDefault>true</activeByDefault></activation>'
        keyed_default = '<activation><activeByDefault>true</activeByDefault><property><name>flavour</name></property></activation>'
        refused = ('undetermined', 'uncovered-profile-properties')
        # A default profile that is also property-keyed is uncovered, even beside another default profile.
        self.assertEqual(outcome(f'<profile><id>p</id>{keyed_default}{self.OVERRIDE}</profile>'
                                 f'<profile><id>q</id>{default}</profile>', ['p', 'q']), refused)
        # Default + default + explicit: the explicit sibling uncovers both defaults.
        self.assertEqual(outcome(f'<profile><id>p</id>{default}{self.OVERRIDE}</profile><profile><id>q</id>{default}</profile>'
                                 '<profile><id>r</id></profile>', ['p', 'q', 'r']), refused)
        # The twin: default + default alone stays covered, and -P !p still drops the override.
        self.assertEqual(outcome(f'<profile><id>p</id>{default}{self.OVERRIDE}</profile><profile><id>q</id>{default}</profile>',
                                 ['p', 'q']), ('undetermined', 'profile-properties'))
        # activeByDefault is decided per POM: a keyed profile in the parent leaves the child's default covered.
        parent = '<parent><groupId>org.example</groupId><artifactId>parent</artifactId><version>1</version></parent>'
        child = raw_pom(parent=parent, profiles=f'<profile><id>p</id>{default}{self.OVERRIDE}</profile>').replace(
            '<profiles>', self.VERSIONED + '<profiles>')
        parent_model = raw_pom('org.example:parent:1', profiles='<profile><id>native</id><activation><property>'
                                                                '<name>native</name></property></activation></profile>')
        record = self.decide([{'source': 'checkout', 'coordinates': 'org.example:root:1', 'text': child},
                              {'source': 'repository', 'coordinates': 'org.example:parent:1', 'text': parent_model}],
                             ids=['p', 'native'])
        self.assertEqual((record['outcome'], record['reason']), ('undetermined', 'profile-properties'))
        self.assertEqual(record['resolution']['profiles']['uncovered'], ['native:native'])

    def test_a_default_profile_pin_is_refused_anywhere_in_the_chain(self):
        # #1805 audit LOW 1: every profile of every POM is checked (not only the last POM's), a pin in
        # the child's default profile and one in a repository-fetched parent's default profile alike.
        default = '<activation><activeByDefault>true</activeByDefault></activation>'
        parent = '<parent><groupId>org.example</groupId><artifactId>parent</artifactId><version>1</version></parent>'
        plain = f'<profile><id>q</id>{default}</profile>'
        pinned = f'<profile><id>p</id>{default}{self.PIN}</profile>'
        for name, child_profiles, parent_profiles, ids in (('the child', pinned, plain, ['p', 'q']),
                                                           ('the parent', plain, pinned, ['q', 'p'])):
            with self.subTest(name):
                record = self.decide([
                    {'source': 'checkout', 'coordinates': 'org.example:root:1',
                     'text': raw_pom(parent=parent, profiles=child_profiles)},
                    {'source': 'repository', 'coordinates': 'org.example:parent:1',
                     'text': raw_pom('org.example:parent:1', profiles=parent_profiles)}], ids=ids)
                self.assertEqual((record['outcome'], record['reason']), ('undetermined', 'profile-dependencies'))
                self.assertEqual(record['resolution']['profiles']['uncovered'], [])

    def test_a_refused_profile_need_not_be_the_first_uncovered_one(self):
        # #1795 audit P2: every uncovered profile is checked, not only the first.
        harmless = '<profile><id>a</id><properties><quarkus.native.enabled>true</quarkus.native.enabled></properties></profile>'
        self.assertEqual(self.decided(harmless + f'<profile><id>b</id>{self.PIN}</profile>', ['a', 'b'])[0],
                         ('undetermined', 'uncovered-profile-dependencies'))
        dependency = ('<dependencyManagement><dependencies><dependency><groupId>g</groupId><artifactId>a</artifactId>'
                      '<version>${a.version}</version></dependency></dependencies></dependencyManagement>')
        overrides = harmless + '<profile><id>b</id><properties><a.version>9</a.version></properties></profile>'
        record = self.decide(models(raw_pom(profiles=overrides).replace('<profiles>', dependency + '<profiles>'),
                                    'org.example:root:1'), ids=['a', 'b'])
        self.assertEqual((record['outcome'], record['reason']), ('undetermined', 'uncovered-profile-properties'))

    def test_a_property_a_version_reads_is_refused(self):
        dependency = ('<dependencyManagement><dependencies><dependency><groupId>g</groupId><artifactId>a</artifactId>'
                      '<version>${a.version}</version></dependency></dependencies></dependencyManagement>')
        chained = '<properties><a.version>${base}.1</a.version><base>1</base></properties>' + dependency
        override = lambda name: f'<profile><id>p</id><properties><{name}>9</{name}></properties></profile>'
        self.assertEqual(self.outcome(override('a.version'), dependency), ('undetermined', 'uncovered-profile-properties'))
        self.assertEqual(self.outcome(override('base'), chained), ('undetermined', 'uncovered-profile-properties'))
        scope = ('<dependencies><dependency><groupId>g</groupId><artifactId>a</artifactId><scope>${s}</scope>'
                 '</dependency></dependencies>')
        self.assertEqual(self.outcome(override('s'), scope), ('undetermined', 'uncovered-profile-properties'))
        plugin = '<build><plugins><plugin><artifactId>x</artifactId><version>${p.version}</version></plugin></plugins></build>'
        self.assertEqual(self.outcome(override('p.version'), plugin), ('undetermined', 'uncovered-profile-properties'))

    def test_a_property_no_version_reads_is_allowed(self):
        dependency = ('<dependencyManagement><dependencies><dependency><groupId>g</groupId><artifactId>a</artifactId>'
                      '<version>${a.version}</version></dependency></dependencies></dependencyManagement>')
        self.assertEqual(self.outcome('<profile><id>p</id><properties><quarkus.native.enabled>true'
                                      '</quarkus.native.enabled></properties></profile>', dependency), ('not_affected', None))
        # #1805 audit P2: a lone covered default profile may not override a version property either:
        # production's -P !p drops it and resolves the project's own value.
        self.assertEqual(self.outcome('<profile><id>p</id><activation><activeByDefault>true</activeByDefault></activation>'
                                      '<properties><a.version>9</a.version></properties></profile>', dependency),
                         ('undetermined', 'profile-properties'))
        # Every covered profile is checked, not only the first one.
        two = ('<profile><id>p</id><activation><activeByDefault>true</activeByDefault></activation></profile>'
               '<profile><id>q</id><activation><activeByDefault>true</activeByDefault></activation>'
               '<properties><a.version>9</a.version></properties></profile>')
        record = self.decide(models(raw_pom(profiles=two).replace('<profiles>', dependency + '<profiles>'),
                                    'org.example:root:1'), ids=['p', 'q'])
        self.assertEqual((record['outcome'], record['reason']), ('undetermined', 'profile-properties'))
        # Its twin: the same default profile with a property no version reads.
        self.assertEqual(self.outcome('<profile><id>p</id><activation><activeByDefault>true</activeByDefault></activation>'
                                      '<properties><quarkus.package.type>jar</quarkus.package.type></properties></profile>',
                                      dependency), ('not_affected', None))

    def test_a_parent_version_property_counts(self):
        parent = '<parent><groupId>org.example</groupId><artifactId>parent</artifactId><version>1</version></parent>'
        dependency = ('<dependencyManagement><dependencies><dependency><groupId>g</groupId><artifactId>a</artifactId>'
                      '<version>${a.version}</version></dependency></dependencies></dependencyManagement>')
        child = raw_pom(parent=parent, profiles='<profile><id>p</id><properties><a.version>9</a.version></properties></profile>')
        parent_model = raw_pom('org.example:parent:1').replace('<profiles>', dependency + '<profiles>')
        chain_models = [{'source': 'checkout', 'coordinates': 'org.example:root:1', 'text': child},
                        {'source': 'repository', 'coordinates': 'org.example:parent:1', 'text': parent_model}]
        record = self.decide(chain_models, ids=['p'])
        self.assertEqual((record['outcome'], record['reason']), ('undetermined', 'uncovered-profile-properties'))

    def test_a_value_ignores_a_negated_name(self):
        # Maven compares the value and ignores the ! on the name: inactive by default, so uncovered.
        content = ('<dependencies><dependency><groupId>g</groupId><artifactId>a</artifactId><version>1</version>'
                   '</dependency></dependencies>')
        activation = '<activation><property><name>!x</name><value>1.0</value></property></activation>'
        self.assertEqual(self.outcome(f'<profile><id>p</id>{activation}{content}</profile>'),
                         ('undetermined', 'uncovered-profile-dependencies'))

    def test_a_default_profile_with_any_activatable_sibling_is_uncovered(self):
        content = ('<dependencies><dependency><groupId>g</groupId><artifactId>a</artifactId><version>1</version>'
                   '</dependency></dependencies>')
        default = f'<profile><id>p</id><activation><activeByDefault>true</activeByDefault></activation>{content}</profile>'
        active = '<profile><id>q</id><activation><property><name>!name</name></property></activation></profile>'
        inactive = '<profile><id>q</id><activation><property><name>name</name></property></activation></profile>'
        for sibling in (active, inactive):
            with self.subTest(sibling=sibling):
                record = self.decide(models(raw_pom(profiles=default + sibling), 'org.example:root:1'), ids=['p', 'q'])
                self.assertEqual((record['outcome'], record['reason']), ('undetermined', 'uncovered-profile-dependencies'))

    def test_a_vulnerable_version_stays_affected_despite_an_uncovered_profile(self):
        text = 'The following files have been resolved:\n   org.springframework:spring-beans:jar:5.3.17:compile\n\n'
        repositories = ('<profile><id>p</id><repositories><repository><id>r</id><url>https://example.org</url>'
                        '</repository></repositories></profile>')
        record = run(124, text, model=models(raw_pom(profiles=repositories), 'org.example:root:1'),
                     profiles=reported(ProfileTests.ROOT, ['p']))
        self.assertEqual((record['outcome'], record['reason']), ('affected', None))
        fixed = run(124, text.replace('5.3.17', '5.3.18'), model=models(raw_pom(profiles=repositories), 'org.example:root:1'),
                    profiles=reported(ProfileTests.ROOT, ['p']))
        self.assertEqual((fixed['outcome'], fixed['reason']), ('undetermined', 'uncovered-profile-dependencies'))

    def test_rest_villains_keeps_its_dispositions(self):
        self.assertEqual(run(124)['justification'], 'component_not_present')
        self.assertEqual(run(125)['justification'], 'vulnerable_code_not_present')


def task_summary(record, **extra):
    """A summary as the disposition task's decide step builds it from a record."""
    summary = {'module': record['module'], 'revision': record['revision'], 'mavenExitCode': 0, 'listingVerified': True,
               'outcome': record['outcome'], 'justification': record['justification'], 'reason': record['reason'],
               'listingArtifacts': record['resolution']['artifacts'], 'listingSHA256': record['resolution']['sha256'],
               'treeArtifacts': record['resolution']['crossCheck']['artifacts'], 'recordSHA256': '0' * 64,
               'comment': True, 'vex': True, 'issueSHA256': 'a' * 64, 'repository': record['repository'], 'advisories': record['advisories'],
               'advisorySource': record['advisorySource'], 'packages': disposition.summary_packages(record),
               'uncoveredProfiles': disposition.uncovered_profiles(record), 'wrapperMavenVersion': '3.10.1'}
    summary.update(extra)
    return summary


class SummaryTests(unittest.TestCase):
    """#1732 stage 3 design review V7: the bounded summary routing reads."""


    def test_aggregates_cover_variants_beyond_the_shown_ones(self):
        lines = [f'   org.springframework:spring-beans:jar:c{n}:10.0:compile' for n in range(8)]
        lines.append('   org.springframework:spring-beans:jar:z9:2.0:provided')
        text = 'The following files have been resolved:\n' + '\n'.join(lines) + '\n\n'
        record = run(124, text)
        row = disposition.summary_packages(record)[0]
        self.assertEqual(len(record['packages'][0]['resolved']), disposition.MAX_RESOLVED_SHOWN)
        self.assertEqual((row['lowestResolved'], row['resolvedCount'], row['scopes']), ('2.0', 9, ['compile', 'provided']))
    def test_the_seeded_cases_summarize_their_packages(self):
        self.assertEqual(disposition.summary_packages(run(124)),
                         [{'coordinates': SPRING, 'fixed': '5.3.18', 'status': 'not-present', 'lowestResolved': None,
                           'resolvedCount': 0, 'scopes': []}])
        self.assertEqual(disposition.summary_packages(run(125)),
                         [{'coordinates': TEXT, 'fixed': '1.10.0', 'status': 'fixed', 'lowestResolved': '1.15.0',
                           'resolvedCount': 1, 'scopes': ['compile']}])
        self.assertEqual(disposition.uncovered_profiles(run(124)), ['it-coverage:it-coverage', 'native:native'])

    def test_the_lowest_version_is_claimed_only_when_ordered(self):
        self.assertEqual(disposition.lowest_version(['1.15.0', '1.10.0', '1.12']), '1.10.0')
        self.assertEqual(disposition.lowest_version(['2.0', '10.0']), '2.0', 'numeric, not lexical')
        self.assertEqual(disposition.lowest_version(['1.0']), '1.0')
        self.assertIsNone(disposition.lowest_version(['1.0.redhat-00001', '1.0']))

    def test_a_realistic_summary_fits_and_the_grammar_maximum_does_not(self):
        record = run(125)
        realistic = task_summary(record, module='services/' + 'm' * 40,
                                 advisories=[f'CVE-2026-{n:05d}' for n in range(8)],
                                 packages=[{'coordinates': f'org.example.platform.component{n}:artifact-name-{n}-core',
                                            'fixed': '12.4.17.Final', 'status': 'fixed', 'lowestResolved': '12.5.0.Final',
                                            'resolvedCount': 3, 'scopes': ['compile', 'runtime', 'test']} for n in range(4)],
                                 uncoveredProfiles=[f'profile-{n}:property-{n}' for n in range(6)])
        text = disposition.encode_summary(realistic)
        self.assertEqual(json.loads(text), realistic)
        self.assertLessEqual(disposition.marshalled_size(text), disposition.SUMMARY_BUDGET)
        long = 'g' * 100 + ':' + 'a' * 100
        maximal = task_summary(record, advisories=[f'CVE-2026-{n:07d}' for n in range(32)],
                               packages=[{'coordinates': long, 'fixed': '1' * 64, 'status': 'not-present',
                                          'lowestResolved': None, 'resolvedCount': 0, 'scopes': []}] * 16,
                               outcome='not_affected', justification='component_not_present')
        refused = json.loads(disposition.encode_summary(maximal))
        self.assertEqual((refused['outcome'], refused['justification'], refused['reason']),
                         ('undetermined', None, 'summary-too-large'))
        self.assertEqual((refused['packages'], refused['advisories'], refused['uncoveredProfiles'], refused['comment'],
                          refused['vex']), ([], [], [], False, False))
        self.assertEqual(sorted(refused), sorted(disposition.SUMMARY_FIELDS), 'every field, so a strict reader parses it')
        self.assertEqual(refused['issueSHA256'], 'a' * 64, 'the binding survives')

    def test_profile_tokens_count_against_the_budget(self):
        record = run(125)
        many = task_summary(record, uncoveredProfiles=[f'profile-{n:03d}:property-{n:03d}' for n in range(120)])
        self.assertEqual(json.loads(disposition.encode_summary(many))['reason'], 'summary-too-large')

    def test_the_budget_counts_go_escapes(self):
        self.assertEqual(disposition.marshalled_size('a"b'), len('"a\\"b"'))
        self.assertEqual(disposition.marshalled_size('<&>'), 2 + 18)
        record = run(125)
        base = task_summary(record)
        size = disposition.marshalled_size(json.dumps(base, separators=(',', ':'), sort_keys=True))
        filler = disposition.SUMMARY_BUDGET - size
        # A module that fits by raw length but not once its quotes are escaped is over budget.
        self.assertGreater(len(json.dumps(base, separators=(',', ':'))) + filler, 0)
        fits = task_summary(record, wrapperMavenVersion='9' * (len('3.10.1') + filler))
        self.assertEqual(json.loads(disposition.encode_summary(fits))['outcome'], 'not_affected')
        over = task_summary(record, wrapperMavenVersion='9' * (len('3.10.1') + filler + 1))
        self.assertEqual(json.loads(disposition.encode_summary(over))['reason'], 'summary-too-large')

    def test_the_budget_is_2300_bytes_and_fits_the_step_message(self):
        # #1795 audit LOW-1: the value is pinned. A summary of exactly 2300 marshalled bytes is kept, and
        # the step's whole termination message then stays within 12288 / 5 = 2457 bytes; one byte more
        # is summary-too-large.
        record = run(125)
        base = task_summary(record)
        size = disposition.marshalled_size(json.dumps(base, separators=(',', ':'), sort_keys=True))
        exact = task_summary(record, wrapperMavenVersion='9' * (len('3.10.1') + 2300 - size))
        text = disposition.encode_summary(exact)
        self.assertEqual((disposition.marshalled_size(text), json.loads(text)), (2300, exact))
        message = ('[{"key":"summary","value":' + json.dumps(text) + ',"type":1},'
                   '{"key":"StartedAt","value":"2026-11-27T21:18:36.996Z","type":3}]').encode()
        self.assertLessEqual(len(message), 12288 // 5)
        over = task_summary(record, wrapperMavenVersion='9' * (len('3.10.1') + 2301 - size))
        self.assertEqual(json.loads(disposition.encode_summary(over))['reason'], 'summary-too-large')

    def test_the_minimal_summary_fits_at_the_grammar_maximum_of_its_kept_fields(self):
        # #1795 audit LOW-7: what the minimal form keeps (the binding and the evidence fields) fits.
        record = run(125)
        maximal = task_summary(record, module='m' * 200, repository='o' * 100 + '/' + 'r' * 100,
                               revision='f' * 40, issueSHA256='e' * 64, recordSHA256='d' * 64, listingSHA256='c' * 64,
                               listingArtifacts=10 ** 9, treeArtifacts=10 ** 9, mavenExitCode=255,
                               wrapperMavenVersion='9' * 64, advisorySource='marker',
                               advisories=[f'CVE-2026-{n:07d}' for n in range(32)],
                               packages=[{'coordinates': 'g' * 100 + ':' + 'a' * 100, 'fixed': '1' * 64, 'status': 'fixed',
                                          'lowestResolved': '2' * 64, 'resolvedCount': 10 ** 6,
                                          'scopes': ['compile', 'provided', 'runtime', 'system', 'test']}] * 16)
        text = disposition.encode_summary(maximal)
        self.assertEqual(json.loads(text)['reason'], 'summary-too-large')
        self.assertLessEqual(disposition.marshalled_size(text), disposition.SUMMARY_BUDGET)

    def test_a_summary_has_exactly_the_summary_fields(self):
        summary = task_summary(run(125))
        with self.assertRaises(ValueError):
            disposition.encode_summary(dict(summary, extra=1))
        missing = dict(summary)
        del missing['issueSHA256']
        with self.assertRaises(ValueError):
            disposition.encode_summary(missing)



class FindingCorpusTests(unittest.TestCase):
    """The intake's Go pre-filter (runtime/k8s/internal/intake/finding.go, #1732 stage 3 part 2b) reads the
    same reported-finding grammar: both test the shared corpus finding-lines.json."""

    def test_the_shared_corpus_is_the_finding_grammar(self):
        corpus = json.loads((FIXTURES / 'finding-lines.json').read_text())['lines']
        self.assertTrue(any(c['finding'] for c in corpus) and not all(c['finding'] for c in corpus))
        for case in corpus:
            with self.subTest(line=case['line']):
                self.assertEqual(disposition.FINDING.fullmatch(case['line']) is not None, case['finding'])
                if case['finding']:
                    # The line is read as a finding: the check decides it (an advisory, or a refusal of
                    # its module or package), never "no finding".
                    try:
                        self.assertIsNotNone(disposition.parse_findings(case['line']))
                    except disposition.AdvisoryError:
                        pass


if __name__ == '__main__':
    unittest.main()
