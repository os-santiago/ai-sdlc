"""Advised dependency overrides of BOM-managed Maven findings that no platform upgrade fixes (issue #1531).

Fixtures: the platform fixtures (tools/fixtures/vulnerability-intake/platform/, see test_vuln_platform)
plus, in tools/fixtures/vulnerability-intake/override/maven/, the real io.opentelemetry:opentelemetry-bom
1.67.0 POM from Maven Central, recorded unmodified (SHA-1 88331e615463ab578635503dab06016724cbef64, as
published next to it). The tests read both from one temporary repository directory. No test touches the
network.
"""
import copy
import io
import json
from pathlib import Path
import re
import shutil
import tempfile
import unittest
import unittest.mock
from contextlib import redirect_stderr, redirect_stdout

import vuln_issues as issues
import vuln_platform as platform
import vulnerability_intake as cli
from test_vuln_platform import BOM, CONTRACT, FIXTURES, MAVEN, OTEL, POLICY, by_name, document, pom

ROOT = Path(__file__).resolve().parents[1]
OVERRIDE_MAVEN = FIXTURES.parent / 'override' / 'maven'
OTEL_BOM = 'io.opentelemetry:opentelemetry-bom'
# The real upstream advisory for opentelemetry-api below 1.67.0 is GHSA-ccrj-gw8r-854m (CVE-2026-118259),
# severity MEDIUM. The operator's override policy arms medium advisories from allowed sources through
# advisedOverride.minSeverity, without lowering dependencyTrigger.minSeverity (high).
ADVISORY = ('GHSA-ccrj-gw8r-854m', 'CVE-2026-118259')
SOURCES = ['dependabot/dependabot', 'lightwell/csaf-vex']


# The recorded quarkus-bom manages io.quarkus:quarkus-opentelemetry, an artifact built against
# io.opentelemetry internals (advisedOverride.dependents), so an override of the family is armed only with
# a compatibility entry for the platform release and family version. The arming tests below record one for
# the fixture's releases, to exercise the other gates; CompatibilityTests covers the gate itself, and the
# live case (quarkus-bom 3.33.5 with opentelemetry-bom 1.67.0) is in fact incompatible.
FIXTURE_COMPATIBLE = {'platform': 'io.quarkus.platform:quarkus-bom', 'platformVersion': '3.32.1',
                      'bom': 'io.opentelemetry:opentelemetry-bom', 'version': '1.67.0',
                      'evidence': 'test fixture: the arming tests record this pair to exercise the other gates'}


def override_policy(**settings):
    return dict(POLICY, dependencyTrigger=dict(POLICY['dependencyTrigger'], allowedSources=SOURCES),
                advisedOverride={'enabled': True, 'allowedSources': SOURCES, 'minSeverity': 'medium',
                                 'compatible': [FIXTURE_COMPATIBLE], **settings})


ENABLED = override_policy()
MARKER_LINE = '<!-- ai-sdlc-advised-override: pom.xml io.opentelemetry:opentelemetry-bom:1.67.0 -->'
PLATFORM_IMPORT = '<dependency>\n                <groupId>io.quarkus.platform</groupId>'
# The admission controller's reviewability rules (runtime/k8s/.../admission/reviewability.go).
DELIVERY_OBLIGATION = re.compile(
    r'(?i)(\b(obtain|pass(ing)?|require[sd]?)\b[^.;]{0,40}\bindependent (behavior )?(verification|review)\b'
    r'|\bpassing required checks\b|\bsigned (build|provenance)\b|\bbuild/provenance\b'
    r'|\bprovenance (verification|components?)\b'
    r'|\b(promot(e|ion)|deploy(ed|ment)?)\b[^.;]{0,60}\b(to|into|through)\b[^.;]{0,40}\b(environment|production|cluster|components?)\b'
    r'|\brecord the deployed\b)')
BASELINE_COMPARISON = re.compile(r'(?i)(byte-for-byte|every other (line|file)|all other (lines|files)|otherwise unchanged)')
OPERATIONAL = re.compile(r'(?i)\b(approvals?|expir(es|y|ation)|renew(al|s)?|budgets?|authority|deadline)\b')


def advisory_document(source=None):
    """The fork's recorded findings: the OpenTelemetry finding is the real advisory (medium). With
    source ('lightwell/csaf-vex'), its only source is that provider instead, as the simulated
    Lightwell export states it (a finding's identity does not depend on its provider)."""
    doc = document()
    finding = by_name(doc, OTEL)
    assert set(ADVISORY) <= set(finding['identifiers']['ghsa'] + finding['identifiers']['cve']) and finding['severity'] == 'medium'
    if source:
        provider, tool = source.split('/')
        finding['sources'] = [{'provider': provider, 'tool': tool, 'providerId': 'LIGHTWELL-SIM-2026-0002'}]
    return doc


class RecordedRepository:
    """The platform and override fixtures merged into one temporary Maven repository directory."""

    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self._tmp.cleanup)
        shutil.copytree(MAVEN, self._tmp.name, dirs_exist_ok=True)
        shutil.copytree(OVERRIDE_MAVEN, self._tmp.name, dirs_exist_ok=True)
        global RECORDED
        RECORDED = self._tmp.name


RECORDED = None


def context(doc, policy, manifest=None, repository=None):
    override = policy['advisedOverride']
    return platform.prepare(doc['findings'], lambda path: pom() if manifest is None else manifest,
                            repository or platform.MavenRepository(directory=RECORDED),
                            override_boms=override['boms'] if override['enabled'] else None,
                            override_dependents=override['dependents'])


def run_plan(policy=ENABLED, project=CONTRACT, doc=None, manifest=None, repository=None, existing=()):
    doc = doc or advisory_document()
    policy = issues.load_policy(policy)
    return issues.plan(doc, list(existing), policy, project, context(doc, policy, manifest, repository)), doc


def overrides(result):
    return [i for i in result['issues'] if i['kind'] == 'advised-override']


def holder(result, doc):
    otel = by_name(doc, OTEL)
    found = [i for i in result['issues'] if otel['fingerprint'] in i['findings']]
    assert len(found) == 1, found
    return found[0]


def verifier_marker():
    """The verifier's marker grammar, read from its source so the two cannot drift."""
    source = (ROOT / 'runtime' / 'k8s' / 'internal' / 'project' / 'pomoverride.go').read_text()
    return re.compile(re.search(r'advisedOverrideMarker = regexp\.MustCompile\(`([^`]+)`\)', source).group(1))


def with_bom(directory, version, managed, extra='', metadata=False):
    """A local Maven repository with the recorded Quarkus BOMs and opentelemetry-bom at version managing
    {group:artifact: version} (version None: no opentelemetry-bom at all); metadata also lists it as the
    BOM's only release."""
    quarkus = Path(directory) / 'io' / 'quarkus'
    if not quarkus.exists():
        shutil.copytree(MAVEN / 'io' / 'quarkus', quarkus)
    if version is None:
        return platform.MavenRepository(directory=str(directory))
    entries = ''.join(f'<dependency><groupId>{p.split(":")[0]}</groupId><artifactId>{p.split(":")[1]}</artifactId>'
                      f'<version>{v}</version></dependency>' for p, v in managed.items())
    target = Path(directory) / 'io' / 'opentelemetry' / 'opentelemetry-bom' / version
    target.mkdir(parents=True)
    (target / f'opentelemetry-bom-{version}.pom').write_text(
        '<?xml version="1.0" encoding="UTF-8"?>\n<project xmlns="http://maven.apache.org/POM/4.0.0">'
        f'<modelVersion>4.0.0</modelVersion>{extra}<groupId>io.opentelemetry</groupId>'
        f'<artifactId>opentelemetry-bom</artifactId><version>{version}</version><packaging>pom</packaging>'
        f'<dependencyManagement><dependencies>{entries}</dependencies></dependencyManagement></project>\n')
    if metadata:
        (target.parent / 'maven-metadata.xml').write_text(
            f'<metadata><versioning><versions><version>{version}</version></versions></versioning></metadata>\n')
    return platform.MavenRepository(directory=str(directory))


class OtelOverrideTests(RecordedRepository, unittest.TestCase):
    def test_one_armed_override_with_exact_instructions(self):
        result, doc = run_plan()
        planned = overrides(result)
        self.assertEqual(len(planned), 1)
        issue = planned[0]
        self.assertIs(holder(result, doc), issue)
        self.assertTrue(issue['armed'])
        self.assertIn(issues.load_policy(ENABLED)['triggerLabel'], issue['labels'])
        self.assertEqual(issue['title'], 'fix(deps): import opentelemetry-bom 1.67.0 ahead of quarkus-bom (fixes 2 advisories)')
        self.assertLessEqual(len(issue['title']), 90)
        body = issue['body']
        self.assertIn('```xml\n<dependency>\n  <groupId>io.opentelemetry</groupId>\n  <artifactId>opentelemetry-bom</artifactId>\n'
                      '  <version>1.67.0</version>\n  <type>pom</type>\n  <scope>import</scope>\n</dependency>\n```', body)
        self.assertIn('as the first entry of `<dependencyManagement><dependencies>`, before the '
                      '`io.quarkus.platform:quarkus-bom` import', body)
        self.assertIn('| `io.opentelemetry:opentelemetry-api` | medium | 1.57.0 | 1.67.0 | 1.57.0 | 1.67.0 | '
                      'GHSA-ccrj-gw8r-854m, GHSA-rcgg-9c38-7xpx |', body)
        self.assertIn('[GHSA-ccrj-gw8r-854m](https://github.com/advisories/GHSA-ccrj-gw8r-854m)', body)
        self.assertIn('it manages 23 package(s), all in the `io.opentelemetry` group', body)
        self.assertEqual(body.count('<!-- ai-sdlc-advised-override:'), 1)
        self.assertIn(MARKER_LINE + '\n', body)
        self.assertIn(f'<!-- ai-sdlc-finding: {by_name(doc, OTEL)["fingerprint"]} -->', body)
        # The marker is exactly what the verifier reads, on a line of its own.
        line = next(l for l in body.splitlines() if 'ai-sdlc-advised-override' in l)
        self.assertTrue(verifier_marker().fullmatch(line), line)
        self.assertEqual(issues.parse_advised_override(body), {'manifest': 'pom.xml', 'groupId': 'io.opentelemetry',
                                                               'artifactId': 'opentelemetry-bom', 'version': '1.67.0'})
        # The reservation's grammar is the verifier's, character for character.
        self.assertEqual(verifier_marker().pattern, '^' + issues.OVERRIDE_MARKER.pattern + '$')
        # Admission: no delivery obligation, baseline comparison or operational note.
        criteria = body.split('## Acceptance criteria\n\n', 1)[1].split('\n\n', 1)[0].splitlines()
        self.assertEqual(len(criteria), 4)
        for criterion in criteria:
            self.assertFalse(DELIVERY_OBLIGATION.search(criterion) or BASELINE_COMPARISON.search(criterion), criterion)
        self.assertEqual(OPERATIONAL.findall(body), [])
        self.assertNotIn('OpenTelemetry API', body)  # no provider prose
        # The platform upgrade is planned as before, next to the override.
        self.assertEqual([i['kind'] for i in result['issues']], ['platform-upgrade', 'advised-override'])
        self.assertEqual(result['overrides'], [{'manifest': 'pom.xml', 'bom': OTEL_BOM, 'version': '1.67.0', 'armed': True,
                                                'covers': [by_name(doc, OTEL)['id']], 'reason': None, 'refusal': None}])
        self.assertNotIn('## Compatibility', body)
        self.assertTrue(any(OTEL in w and 'an advised override issue covers it' in w for w in result['warnings']))
        self.assertFalse(any(OTEL in w and 'keeps the per-package path' in w for w in result['warnings']))

    def test_the_override_carries_a_maven_update_marker_the_editor_applies(self):
        import maven_update
        result, _doc = run_plan()
        [issue] = overrides(result)
        expected = {'pipeline': 'ai-sdlc-maven-update', 'module': '.', 'edits': [
            {'kind': 'bom-import', 'coordinates': OTEL_BOM, 'to': '1.67.0', 'before': BOM}]}
        self.assertEqual(issue['mavenUpdate'], expected)
        self.assertEqual(maven_update.parse_marker(issue['body']), expected)
        # The verifier's own marker is still the only advised-override marker, on its own line.
        self.assertEqual(issues.parse_advised_override(issue['body'])['version'], '1.67.0')
        edited = maven_update.apply_edits(pom(), expected).decode()
        entries = edited.split('<dependencyManagement>', 1)[1]
        self.assertLess(entries.index('<artifactId>opentelemetry-bom</artifactId>'),
                        entries.index('<artifactId>quarkus-bom</artifactId>'))

    def test_off_by_default_the_plan_is_unchanged(self):
        """Differential: without the policy key, with it disabled, and with prepare given no override
        BOMs, every plan is identical (overrides is empty)."""
        doc = advisory_document()
        plans = []
        for policy in (POLICY, dict(POLICY, advisedOverride={'enabled': False}),
                       dict(POLICY, advisedOverride={'enabled': False, 'allowedSources': ['dependabot/dependabot']})):
            plans.append(run_plan(policy, doc=copy.deepcopy(doc))[0])
        loaded = issues.load_policy(POLICY)
        plans.append(issues.plan(copy.deepcopy(doc), [], loaded, CONTRACT,
                                 platform.prepare(doc['findings'], lambda path: pom(), platform.MavenRepository(directory=RECORDED))))
        for result in plans:
            self.assertEqual(result, plans[0])
            self.assertEqual(result['overrides'], [])
            self.assertEqual(holder(result, doc)['kind'], 'dependency-update')
        # Enabled, but a context prepared without override BOMs plans no override either.
        enabled = issues.load_policy(ENABLED)
        result = issues.plan(copy.deepcopy(doc), [], enabled, CONTRACT,
                             platform.prepare(doc['findings'], lambda path: pom(), platform.MavenRepository(directory=RECORDED)))
        self.assertEqual(overrides(result), [])
        self.assertEqual({k: v for k, v in result.items() if k != 'warnings'},
                         {k: v for k, v in plans[0].items() if k != 'warnings'})

    def test_policy_validation(self):
        self.assertEqual(issues.load_policy(None)['advisedOverride'],
                         {'enabled': False, 'allowedSources': [], 'minSeverity': 'high',
                          'boms': {'io.opentelemetry': OTEL_BOM},
                          'dependents': {'io.opentelemetry': ['io.quarkus:quarkus-opentelemetry*',
                                                              'io.quarkus:quarkus-micrometer-opentelemetry*',
                                                              'io.opentelemetry.instrumentation:*']},
                          'compatible': []})
        # The override's own minimum never changes the global gates.
        loaded = issues.load_policy(ENABLED)
        self.assertEqual((loaded['dependencyTrigger']['minSeverity'], loaded['trigger']['minSeverity']), ('high', 'high'))
        for value in ({'enabled': 'yes'}, {'minSeverity': 'urgent'}, {'minSeverity': None}, {'allowedSources': ['nope']}, {'allowedSources': 'lightwell/csaf-vex'},
                      {'boms': []}, {'boms': {'io.opentelemetry': 'io.other:opentelemetry-bom'}},
                      {'boms': {'io.opentelemetry': 'io.opentelemetry:bad bom'}}, {'boms': {'io/x': 'io/x:y'}},
                      # Coordinates the marker grammar refuses would file an issue no verifier accepts.
                      {'boms': {'io.opentelemetry': 'io.opentelemetry:-bom'}}, {'boms': {'-io': '-io:bom'}},
                      {'boms': {'io.opentelemetry': 'io.opentelemetry:.bom'}},
                      {'unknown': True}):
            with self.assertRaises(issues.PolicyError, msg=value):
                issues.load_policy(dict(POLICY, advisedOverride=value))
        with self.assertRaises(issues.PolicyError):
            issues.load_policy({'schema': issues.POLICY_SCHEMA, 'advisedOverride': {'enabled': True}})
        custom = issues.load_policy(dict(ENABLED, advisedOverride={'enabled': True, 'boms': {}}))
        self.assertEqual(custom['advisedOverride']['boms'], {})


class GatingTests(RecordedRepository, unittest.TestCase):
    def assertUnarmed(self, result, doc, warning):
        issue = holder(result, doc)
        self.assertEqual(issue['kind'], 'advised-override')
        self.assertFalse(issue['armed'])
        self.assertIn('dependency-update', issue['labels'])
        self.assertNotIn(issues.load_policy(ENABLED)['triggerLabel'], issue['labels'])
        self.assertTrue(any(warning in w for w in result['warnings']), result['warnings'])

    def test_source_must_be_allowed_by_the_override_policy(self):
        result, doc = run_plan(override_policy(allowedSources=['lightwell/csaf-vex']))
        self.assertUnarmed(result, doc, 'not in advisedOverride.allowedSources')

    def test_a_medium_lightwell_advisory_arms_only_under_the_override_minimum(self):
        doc = advisory_document('lightwell/csaf-vex')
        result, _ = run_plan(doc=copy.deepcopy(doc))
        issue = holder(result, doc)
        self.assertEqual((issue['kind'], issue['armed']), ('advised-override', True))
        self.assertIn('reported by: lightwell/csaf-vex', issue['body'])
        self.assertIn('- Lightwell finding (simulated) csaf-vex LIGHTWELL-SIM-2026-0002', issue['body'])
        # The default override minimum (high) keeps the medium advisory unarmed; the dependencyTrigger
        # minimum (high) is never what arms it.
        policy = override_policy()
        del policy['advisedOverride']['minSeverity']
        result, _ = run_plan(policy, doc=copy.deepcopy(doc))
        self.assertUnarmed(result, doc, 'not armed')
        # A source that only the override allows, or only dependencyTrigger allows, does not arm.
        for only in (dict(override_policy(), dependencyTrigger=dict(POLICY['dependencyTrigger'])),
                     override_policy(allowedSources=['dependabot/dependabot'])):
            result, _ = run_plan(only, doc=copy.deepcopy(doc))
            self.assertUnarmed(result, doc, 'not armed')

    def test_dependency_trigger_gates_apply(self):
        result, doc = run_plan(dict(ENABLED, dependencyTrigger={'enabled': False, 'allowedSources': SOURCES}))
        self.assertUnarmed(result, doc, 'not armed')
        result, doc = run_plan(override_policy(minSeverity='high'))  # the medium advisory, below the minimum
        self.assertUnarmed(result, doc, 'not armed')

    def test_the_project_contract_must_allow_the_manifest(self):
        result, doc = run_plan(project=None)
        self.assertUnarmed(result, doc, 'no project contract was given')
        protected = copy.deepcopy(CONTRACT)
        protected['verification']['harnessGlobs'].append('pom.xml')
        result, doc = run_plan(project=protected)
        self.assertUnarmed(result, doc, 'the project contract protects the manifest')

    def test_without_an_official_bom_the_finding_keeps_the_per_package_path(self):
        result, doc = run_plan(override_policy(boms={}))
        self.assertEqual(holder(result, doc)['kind'], 'dependency-update')
        self.assertEqual(result['overrides'], [])


class RefusalTests(RecordedRepository, unittest.TestCase):
    """Every refusal keeps the per-package path, with the reason in the summary and the warnings."""

    def assertRefused(self, result, doc, reason):
        self.assertEqual(overrides(result), [])
        self.assertEqual(holder(result, doc)['kind'], 'dependency-update')
        self.assertEqual(len(result['overrides']), 1, result['overrides'])
        self.assertIn(reason, result['overrides'][0]['reason'])
        self.assertTrue(any(f'no advised override for {OTEL}' in w and reason in w for w in result['warnings']),
                        result['warnings'])

    def test_the_manifest_already_imports_the_family_bom(self):
        manifest = pom().replace(b'</dependencies>\n    </dependencyManagement>', (
            b'<dependency><groupId>io.opentelemetry</groupId><artifactId>opentelemetry-bom</artifactId>'
            b'<version>1.67.0</version><type>pom</type><scope>import</scope></dependency>'
            b'</dependencies>\n    </dependencyManagement>'), 1)
        with tempfile.TemporaryDirectory() as tmp:
            result, doc = run_plan(manifest=manifest, repository=with_bom(tmp, '1.67.0', {OTEL: '1.67.0'}, metadata=True))
        self.assertRefused(result, doc, f'the manifest already imports {OTEL_BOM}')

    def test_the_manifest_declares_a_family_member(self):
        manifest = pom().replace(b'<!-- Test Dependencies -->', (
            b'<dependency><groupId>io.opentelemetry</groupId><artifactId>opentelemetry-context</artifactId>'
            b'<version>1.57.0</version></dependency>'), 1)
        result, doc = run_plan(manifest=manifest)
        self.assertRefused(result, doc, 'declares io.opentelemetry:opentelemetry-context itself')

    def test_an_unreadable_family_bom(self):
        with tempfile.TemporaryDirectory() as tmp:
            result, doc = run_plan(repository=with_bom(tmp, None, {}))
        self.assertRefused(result, doc, 'the family BOM cannot be read')

    def test_a_bom_managing_outside_its_family(self):
        with tempfile.TemporaryDirectory() as tmp:
            repository = with_bom(tmp, '1.67.0', {OTEL: '1.67.0', 'com.google.guava:guava': '33.0.0-jre'})
            result, doc = run_plan(repository=repository)
        self.assertRefused(result, doc, 'manages com.google.guava:guava, outside the io.opentelemetry family')

    def test_a_bom_that_does_not_fix_the_package(self):
        with tempfile.TemporaryDirectory() as tmp:
            result, doc = run_plan(repository=with_bom(tmp, '1.67.0', {OTEL: '1.66.0'}))
        self.assertRefused(result, doc, f'does not manage {OTEL} at its fixed version or later')
        with tempfile.TemporaryDirectory() as tmp:
            result, doc = run_plan(repository=with_bom(tmp, '1.67.0', {'io.opentelemetry:opentelemetry-sdk': '1.67.0'}))
        self.assertRefused(result, doc, f'does not manage {OTEL} at its fixed version or later')

    def test_a_bom_outside_the_accepted_model(self):
        for extra in ('<parent><groupId>io.opentelemetry</groupId><artifactId>p</artifactId><version>1</version></parent>',
                      '<distributionManagement><relocation><groupId>x</groupId></relocation></distributionManagement>',
                      '<profiles><profile><id>p</id><dependencyManagement/></profile></profiles>'):
            with tempfile.TemporaryDirectory() as tmp:
                result, doc = run_plan(repository=with_bom(tmp, '1.67.0', {OTEL: '1.67.0'}, extra))
            self.assertRefused(result, doc, 'the family BOM cannot be read')
        with tempfile.TemporaryDirectory() as tmp:
            nested = with_bom(tmp, '1.67.0', {OTEL: '1.67.0'})
            path = Path(tmp) / 'io/opentelemetry/opentelemetry-bom/1.67.0/opentelemetry-bom-1.67.0.pom'
            path.write_text(path.read_text().replace(
                '</dependencies>', '<dependency><groupId>io.opentelemetry</groupId><artifactId>opentelemetry-bom-alpha</artifactId>'
                '<version>1.67.0-alpha</version><type>pom</type><scope>import</scope></dependency></dependencies>'))
            result, doc = run_plan(repository=nested)
        self.assertRefused(result, doc, 'imports another BOM')

    def test_a_finding_the_platform_fixes_gets_no_override(self):
        """A package whose platform BOM release fixes it is never overridden (the platform path wins)."""
        result, doc = run_plan(override_policy(boms={'io.netty': 'io.netty:netty-bom'}))
        netty = by_name(doc, 'io.netty:netty-handler')
        self.assertEqual(holder(result, doc)['kind'], 'dependency-update')
        self.assertIn(netty['fingerprint'], next(i for i in result['issues'] if i['kind'] == 'platform-upgrade')['findings'])
        self.assertEqual(result['overrides'], [])


CONTEXT = 'io.opentelemetry:opentelemetry-context'


def excluded_finding(doc, fixed='1.68.0'):
    """A low-severity opentelemetry-context finding from sarif/other, fixed at fixed: below the global
    minimum (trigger.minSeverity medium) and in neither allowlist, so it never passes the gates."""
    finding = copy.deepcopy(by_name(doc, OTEL))
    finding['component'].update(name=CONTEXT, fixedVersion=fixed)
    key = issues.schema.fingerprint_key('dependency', ecosystem='maven', manifest='pom.xml', package=CONTEXT,
                                        version='1.57.0', fixed_version=fixed)
    fp = issues.schema.fingerprint(doc['repository'], key)
    finding.update(fingerprint=fp, id=issues.schema.finding_id(fp), severity='low',
                   title=f'Vulnerable maven package {CONTEXT} 1.57.0 in pom.xml',
                   sources=[{'provider': 'sarif', 'tool': 'other', 'providerId': 'ctx-1'}],
                   identifiers={'cwe': [], 'cve': [], 'ghsa': [], 'rules': ['ctx-1']},
                   evidence=['ctx-1 (low, fixed in ' + fixed + ')'])
    doc['findings'].append(finding)
    return finding


def two_family_boms(directory):
    """The recorded Quarkus BOMs with opentelemetry-context 1.57.0 added to the installed 3.32.1, and
    opentelemetry-bom 1.67.0 and 1.68.0, each managing the API and context at its own version."""
    repository = with_bom(directory, '1.67.0', {OTEL: '1.67.0', CONTEXT: '1.67.0'})
    with_bom(directory, '1.68.0', {OTEL: '1.68.0', CONTEXT: '1.68.0'})
    installed = Path(directory) / 'io/quarkus/platform/quarkus-bom/3.32.1/quarkus-bom-3.32.1.pom'
    text = installed.read_text()
    entry = ('<dependency><groupId>io.opentelemetry</groupId><artifactId>opentelemetry-context</artifactId>'
             '<version>1.57.0</version></dependency>')
    installed.write_text(text.replace('<dependencies>', '<dependencies>' + entry, 1))
    return repository


class GatedTargetTests(RecordedRepository, unittest.TestCase):
    """The override version comes only from the findings the issue covers (Codex review of #1535)."""

    def test_an_excluded_finding_does_not_move_the_target(self):
        with tempfile.TemporaryDirectory() as tmp:
            repository = two_family_boms(tmp)
            doc = advisory_document()
            excluded = excluded_finding(doc)
            result, _ = run_plan(doc=doc, repository=repository)
        issue = holder(result, doc)
        self.assertEqual((issue['kind'], issue['armed']), ('advised-override', True))
        self.assertIn('<!-- ai-sdlc-advised-override: pom.xml io.opentelemetry:opentelemetry-bom:1.67.0 -->', issue['body'])
        self.assertNotIn('1.68.0', issue['body'])
        self.assertNotIn(excluded['fingerprint'], issue['findings'])
        self.assertEqual([(o['version'], o['armed']) for o in result['overrides']], [('1.67.0', True)])

    def test_a_pending_but_ungated_finding_leaves_the_override_unarmed(self):
        # The same finding at medium passes the global minimum, so it is pending, but its source is in no
        # allowlist: the override that would cover it (at 1.68.0) is filed unarmed, never armed.
        with tempfile.TemporaryDirectory() as tmp:
            repository = two_family_boms(tmp)
            doc = advisory_document()
            excluded_finding(doc)['severity'] = 'medium'
            result, _ = run_plan(doc=doc, repository=repository)
        self.assertEqual([(o['version'], o['armed']) for o in result['overrides']], [('1.68.0', False)])


class CompatibilityTests(RecordedRepository, unittest.TestCase):
    """An advised override is armed only when no BOM import of the module manages an artifact built
    against the family (advisedOverride.dependents), or a reviewed advisedOverride.compatible entry names
    that platform release and the family version. The live case: quarkus-bom 3.33.5 manages
    io.quarkus:quarkus-opentelemetry, and with opentelemetry-bom 1.67.0 imported ahead of it Quarkus
    fails to start (NoSuchMethodError on ExporterBuilderUtil.validateEndpoint). The recorded 3.32.1
    manages it too."""

    REASON = ('override not armed: quarkus-bom 3.32.1 manages io.quarkus:quarkus-opentelemetry, which depends on '
              'io.opentelemetry internals; no compatibility evidence for opentelemetry-bom 1.67.0 '
              '(advisedOverride.compatible)')

    def assertRefusedUnarmed(self, result, doc, reason=REASON):
        issue = holder(result, doc)
        self.assertEqual(issue['kind'], 'advised-override')  # still filed, so a person sees it
        self.assertFalse(issue['armed'])
        self.assertIn('dependency-update', issue['labels'])
        self.assertNotIn(issues.load_policy(ENABLED)['triggerLabel'], issue['labels'])
        self.assertEqual([(o['armed'], o['reason'], o['refusal']) for o in result['overrides']],
                         [(False, None, reason)])
        self.assertIn(f'pom.xml: advised override for {OTEL} {reason}', result['warnings'])
        self.assertIn('## Compatibility\n\nThe intake filed this issue unarmed: '
                      + reason.removeprefix('override not armed: '), issue['body'])
        self.assertEqual(OPERATIONAL.findall(issue['body']), [])
        # The marker is unchanged: arming it later (a person adding the label) is a reviewed decision.
        self.assertIn(MARKER_LINE + '\n', issue['body'])

    def without_dependent(self):
        """The recorded repository with the installed quarkus-bom managing no io.quarkus:quarkus-opentelemetry."""
        path = Path(RECORDED) / 'io/quarkus/platform/quarkus-bom/3.32.1/quarkus-bom-3.32.1.pom'
        text = path.read_text()
        trimmed = re.sub(r'\s*<dependency>\s*<groupId>io\.quarkus</groupId>\s*<artifactId>quarkus-opentelemetry'
                         r'</artifactId>\s*<version>[^<]*</version>\s*</dependency>', '', text)
        self.assertNotEqual(trimmed, text)
        path.write_text(trimmed)

    def test_the_demo_case_is_filed_unarmed_with_the_reason(self):
        result, doc = run_plan(override_policy(compatible=[]))
        self.assertRefusedUnarmed(result, doc)
        # The default policy names the dependents; nothing else (gates, contract) is the cause.
        self.assertEqual(issues.load_policy(override_policy())['advisedOverride']['dependents'],
                         platform.DEFAULT_OVERRIDE_DEPENDENTS)

    def test_a_compatibility_entry_permits_arming(self):
        result, doc = run_plan(override_policy(compatible=[FIXTURE_COMPATIBLE]))
        self.assertTrue(holder(result, doc)['armed'])
        self.assertEqual([(o['armed'], o['refusal']) for o in result['overrides']], [(True, None)])

    def test_an_entry_for_other_releases_does_not_permit_arming(self):
        for field, value in (('platformVersion', '3.33.5'), ('version', '1.66.0'),
                             ('platform', 'io.quarkus:quarkus-bom'), ('bom', 'io.opentelemetry:opentelemetry-api')):
            with self.subTest(field=field):
                result, doc = run_plan(override_policy(compatible=[dict(FIXTURE_COMPATIBLE, **{field: value})]))
                self.assertRefusedUnarmed(result, doc)

    def test_without_a_platform_managed_dependent_the_override_arms(self):
        self.without_dependent()
        result, doc = run_plan(override_policy(compatible=[]))
        self.assertTrue(holder(result, doc)['armed'])
        self.assertEqual([(o['armed'], o['refusal']) for o in result['overrides']], [(True, None)])
        self.assertFalse(any('compatibility' in w for w in result['warnings']))

    def test_a_family_without_dependents_in_the_mapping_arms(self):
        result, doc = run_plan(override_policy(compatible=[], dependents={}))
        self.assertTrue(holder(result, doc)['armed'])

    def test_the_refusal_comes_before_the_other_gates(self):
        result, doc = run_plan(override_policy(compatible=[], allowedSources=['lightwell/csaf-vex']))
        self.assertRefusedUnarmed(result, doc)
        self.assertFalse(any('allowedSources' in w for w in result['warnings']))

    def test_dependents_matching(self):
        managed = platform.Managed({'io.quarkus:quarkus-opentelemetry': '3.32.1',
                                    'io.quarkus:quarkus-opentelemetry-deployment': '3.32.1',
                                    'io.quarkus:quarkus-opentelemetry-exporter-otlp': None,
                                    'io.quarkus:quarkus-arc': '3.32.1',
                                    'io.opentelemetry:opentelemetry-api': '1.57.0',
                                    'io.opentelemetry.instrumentation:opentelemetry-instrumentation-api': '2.20.0'})
        managed.variants.add('io.quarkus:quarkus-micrometer-opentelemetry')
        found = platform.override_dependents_of('io.opentelemetry', [('io.quarkus.platform:quarkus-bom', '3.32.1', managed)],
                                                platform.DEFAULT_OVERRIDE_DEPENDENTS)
        self.assertEqual(found, [{'platform': 'io.quarkus.platform:quarkus-bom', 'platformVersion': '3.32.1', 'artifacts': [
            'io.quarkus:quarkus-opentelemetry', 'io.quarkus:quarkus-opentelemetry-deployment',
            'io.quarkus:quarkus-opentelemetry-exporter-otlp', 'io.quarkus:quarkus-micrometer-opentelemetry',
            'io.opentelemetry.instrumentation:opentelemetry-instrumentation-api']}])
        # The family's own artifacts are never its dependents; a family without patterns has none.
        self.assertEqual(platform.override_dependents_of('io.opentelemetry', [('g:bom', '1', managed)],
                                                         {'io.opentelemetry': ['io.opentelemetry:*']}), [])
        self.assertEqual(platform.override_dependents_of('io.netty', [('g:bom', '1', managed)],
                                                         platform.DEFAULT_OVERRIDE_DEPENDENTS), [])
        # An unusable import manages unknown artifacts: absence cannot be proven.
        [unknown] = platform.override_dependents_of('io.opentelemetry', [], platform.DEFAULT_OVERRIDE_DEPENDENTS,
                                                    ['the BOM import x has no literal coordinates or version'])
        self.assertIsNone(unknown['platform'])
        reason = issues.override_compatibility({'bom': OTEL_BOM, 'version': '1.67.0', 'dependents': [unknown]},
                                               issues.load_policy(ENABLED))
        self.assertIn('override not armed: the BOM import x has no literal coordinates or version', reason)

    def test_policy_validation(self):
        for value in ({'dependents': []}, {'dependents': {'io.opentelemetry': 'io.quarkus:*'}},
                      {'dependents': {'io.opentelemetry': ['io.quarkus']}}, {'dependents': {'io.opentelemetry': [':x']}},
                      {'dependents': {'io.opentelemetry': ['io.*.quarkus:x']}}, {'dependents': {'io/x': ['a:b']}},
                      {'compatible': {}}, {'compatible': [{}]},
                      {'compatible': [dict(FIXTURE_COMPATIBLE, evidence='')]},
                      {'compatible': [dict(FIXTURE_COMPATIBLE, evidence='a\nb')]},
                      {'compatible': [dict(FIXTURE_COMPATIBLE, version='1.67.0-SNAPSHOT')]},
                      {'compatible': [dict(FIXTURE_COMPATIBLE, platform='quarkus-bom')]},
                      {'compatible': [dict(FIXTURE_COMPATIBLE, extra=True)]}):
            with self.subTest(value=value), self.assertRaises(issues.PolicyError):
                issues.load_policy(dict(ENABLED, advisedOverride=dict(ENABLED['advisedOverride'], **value)))
        loaded = issues.load_policy(override_policy(dependents={'io.opentelemetry': ['io.quarkus:*', 'org.x*:y']}))
        self.assertEqual(loaded['advisedOverride']['dependents'], {'io.opentelemetry': ['io.quarkus:*', 'org.x*:y']})


class ReadBudgetTests(unittest.TestCase):
    def test_family_bom_reads_are_bounded_per_run(self):
        # The intake grants MAX_OVERRIDES extra reads for the whole run, so the bound is shared across
        # manifests: once spent, a later manifest's family BOM is not read and that version is refused.
        class Counting:
            reads = 0

            def managed(self, group, artifact, version):
                Counting.reads += 1
                raise platform.PlatformError('not recorded')

        budget = {'reads': 0}
        pom_info = {'declared': set(), 'refused': {}, 'imported': []}
        for manifest in range(platform.MAX_OVERRIDES + 2):
            family = [{'fingerprint': f'{manifest}', 'component': {'name': OTEL, 'fixedVersion': '1.67.0'}}]
            with unittest.mock.patch.object(platform, 'override_candidates', lambda *a: {OTEL_BOM: family}):
                result = platform.advised_overrides(family, pom_info, {}, Counting(), {}, budget)
            reason = result[OTEL_BOM]['versions']['1.67.0']['reason']
            self.assertIn('more than' if manifest >= platform.MAX_OVERRIDES else 'cannot be read', reason)
        self.assertEqual(Counting.reads, platform.MAX_OVERRIDES)


class PlatformConflictTests(RecordedRepository, unittest.TestCase):
    """An override takes precedence over the platform BOM for every package it manages, so it must not
    move a package that a platform upgrade in the same plan covers (CodeRabbit review of #1535)."""

    def plan_with_platform_covered_context(self):
        # opentelemetry-context is managed by the installed Quarkus BOM at 1.57.0 and fixed by 3.36.3
        # (1.60.1): the platform upgrade covers it.
        for path in Path(RECORDED, 'io/quarkus/platform/quarkus-bom').glob('*/*.pom'):
            version = '1.57.0' if path.parent.name in ('3.32.1', '3.33.2.1') else '1.60.1'
            entry = ('<dependency><groupId>io.opentelemetry</groupId><artifactId>opentelemetry-context</artifactId>'
                     f'<version>{version}</version></dependency>')
            path.write_text(path.read_text().replace('<dependencies>', '<dependencies>' + entry, 1))
        doc = advisory_document()
        context_finding = excluded_finding(doc, fixed='1.60.1')
        context_finding.update(severity='medium', sources=by_name(doc, OTEL)['sources'])
        return doc, context_finding

    def test_an_override_never_moves_a_platform_covered_package(self):
        # Presence, not value (Codex review of 5904428): opentelemetry-bom 1.67.0 manages
        # opentelemetry-context literally, through a property (which the intake never resolves, so its
        # value is unknown) or through an undefined property; in every case, imported first, it would
        # select context's version over the platform BOM, so the override is refused. Only a BOM that
        # does not manage context at all leaves the override free.
        doc, context_finding = self.plan_with_platform_covered_context()
        bom = Path(RECORDED, 'io/opentelemetry/opentelemetry-bom/1.67.0/opentelemetry-bom-1.67.0.pom')
        recorded = bom.read_text()
        literal = ('<artifactId>opentelemetry-context</artifactId>\n        <version>1.67.0</version>\n')
        self.assertIn(literal, recorded)
        by_property = recorded.replace(literal, literal.replace('1.67.0', '${ctx.version}'))
        defined = by_property.replace('<dependencyManagement>',
                                      '<properties><ctx.version>1.57.0</ctx.version></properties>\n  <dependencyManagement>', 1)
        absent = recorded.replace('<dependency>\n        <groupId>io.opentelemetry</groupId>\n        ' + literal
                                  + '      </dependency>\n', '')
        self.assertNotIn('opentelemetry-context', absent)
        # Only another management key of context (a classifier): not provably absent, so it clashes too.
        variant = absent.replace('<dependencies>', '<dependencies><dependency><groupId>io.opentelemetry</groupId>'
                                 '<artifactId>opentelemetry-context</artifactId><version>1.67.0</version>'
                                 '<classifier>tests</classifier></dependency>', 1)
        for label, text, clash in (('literal version', recorded, True), ('property-defined version', defined, True),
                                   ('unresolvable property', by_property, True), ('variant only', variant, True),
                                   ('absent package', absent, False)):
            with self.subTest(label):
                bom.write_text(text)
                result, _ = run_plan(doc=copy.deepcopy(doc))
                platform_issue = next(i for i in result['issues'] if context_finding['fingerprint'] in i['findings'])
                self.assertEqual(platform_issue['kind'], 'platform-upgrade')
                if clash:
                    self.assertEqual(overrides(result), [])
                    self.assertEqual(holder(result, doc)['kind'], 'dependency-update')
                    self.assertIn(f'a platform upgrade in this plan covers {CONTEXT}', result['overrides'][0]['reason'])
                else:
                    self.assertEqual([(o['version'], o['armed'], o['reason']) for o in result['overrides']],
                                     [('1.67.0', True, None)])
                    self.assertEqual(holder(result, doc)['kind'], 'advised-override')


class DedupTests(RecordedRepository, unittest.TestCase):
    def existing(self, state='open', login='intake-bot', body=None):
        result, _ = run_plan()
        return [{'number': 9, 'state': state, 'user': {'login': login},
                 'body': body if body is not None else overrides(result)[0]['body']}]

    def test_a_filed_finding_is_not_filed_again(self):
        result, doc = run_plan(existing=self.existing())
        self.assertEqual(overrides(result), [])
        self.assertFalse(any(by_name(doc, OTEL)['fingerprint'] in i['findings'] for i in result['issues']))

    def test_an_open_override_reserves_the_manifest_and_bom(self):
        # Another finding of the family while the override issue is open: no second override.
        marker_only = [{'number': 9, 'state': 'open', 'user': {'login': 'intake-bot'}, 'body': MARKER_LINE}]
        result, doc = run_plan(existing=marker_only)
        self.assertEqual(overrides(result), [])
        self.assertIn('already has an open advised-override issue #9', result['overrides'][0]['reason'])
        self.assertEqual(issues.existing_advised_overrides(marker_only, 'intake-bot'), {('pom.xml', OTEL_BOM): 9})
        for other in ([dict(marker_only[0], state='closed')], [dict(marker_only[0], user={'login': 'someone'})],
                      [dict(marker_only[0], body=MARKER_LINE.replace('pom.xml', '../pom.xml'))],
                      [dict(marker_only[0], pull_request={})]):
            self.assertEqual(issues.existing_advised_overrides(other, 'intake-bot'), {})
            result, _ = run_plan(existing=other)
            self.assertEqual(len(overrides(result)), 1)


MARKER_CASES = ROOT / 'runtime' / 'k8s' / 'internal' / 'project' / 'testdata' / 'advised-override-markers.json'


class MarkerParityTests(unittest.TestCase):
    """The reservation reads a marker exactly as the verifier does (Codex review of #1535): the cases are
    shared with pomoverride_test.go, so a marker the verifier refuses never reserves a manifest and BOM."""

    def test_the_shared_marker_cases(self):
        cases = json.loads(MARKER_CASES.read_text())['cases']
        self.assertGreater(len(cases), 30)
        for case in cases:
            with self.subTest(case['label']):
                want = case['want']
                self.assertEqual(issues.parse_advised_override(case['body']), want)
                reserved = issues.existing_advised_overrides(
                    [{'number': 9, 'state': 'open', 'user': {'login': 'intake-bot'}, 'body': case['body']}], 'intake-bot')
                self.assertEqual(reserved, {} if want is None else
                                 {(want['manifest'], f'{want["groupId"]}:{want["artifactId"]}'): 9})

    def test_a_refused_marker_does_not_suppress_a_valid_override(self):
        for label in ('inline', 'two', 'bare snapshot'):
            body = next(c['body'] for c in json.loads(MARKER_CASES.read_text())['cases'] if c['label'] == label)
            with self.subTest(label), tempfile.TemporaryDirectory() as tmp:
                global RECORDED
                shutil.copytree(MAVEN, tmp, dirs_exist_ok=True)
                shutil.copytree(OVERRIDE_MAVEN, tmp, dirs_exist_ok=True)
                RECORDED = tmp
                result, _ = run_plan(existing=[{'number': 9, 'state': 'open', 'user': {'login': 'intake-bot'},
                                                'body': body}])
                self.assertEqual([(o['version'], o['armed'], o['reason']) for o in result['overrides']],
                                 [('1.67.0', True, None)])


ENVELOPE_CASES = ROOT / 'runtime' / 'k8s' / 'internal' / 'project' / 'testdata' / 'pom-prolog-epilog-mutations.json'


class PomEnvelopeTests(unittest.TestCase):
    """The prolog and epilog insertions pomoverride_test.go runs against the verifier's parser: each recorded
    ElementTree verdict is re-checked here, so the Go test compares against ElementTree itself."""

    def test_recorded_verdicts_are_element_tree_verdicts(self):
        import xml.etree.ElementTree as ET
        pom_text = (ROOT / 'runtime' / 'k8s' / 'internal' / 'project' / 'testdata' / 'otel-example-quarkus-pom.xml'
                    ).read_text(encoding='utf-8')
        declaration, rest = pom_text.split('\n', 1)
        cases = json.loads(ENVELOPE_CASES.read_text())['cases']
        labels = {c['label'].split(': ', 1)[1] for c in cases}
        self.assertLessEqual({'cdata space', 'decimal character reference space', 'hex character reference space',
                              'predefined entity reference', 'processing instruction', 'comment', 'doctype'}, labels)
        self.assertEqual({c['where'] for c in cases}, {'prolog', 'epilog'})
        for case in cases:
            with self.subTest(case['label']):
                text = (declaration + '\n' + case['insert'] + rest if case['where'] == 'prolog'
                        else pom_text + case['insert'])
                try:
                    ET.fromstring(text.encode('utf-8'))
                    verdict = True
                except ET.ParseError:
                    verdict = False
                self.assertEqual(verdict, case['elementTree'])


class CliTests(RecordedRepository, unittest.TestCase):
    def test_the_read_budget_grows_only_with_the_override(self):
        # Off, the platform path's Maven read budget is exactly what it was before advised overrides.
        import argparse
        from unittest import mock
        seen = []
        real = cli.platform_bom.MavenRepository

        def recording(*args, **kwargs):
            seen.append(kwargs['max_reads'])
            return real(*args, **kwargs)

        with tempfile.TemporaryDirectory() as tmp:
            (Path(tmp) / 'maven.config').write_text('-B\n')
            args = argparse.Namespace(manifest_file=[f'pom.xml={FIXTURES / "otel-pom.xml"}',
                                                     f'.mvn/maven.config={Path(tmp) / "maven.config"}'],
                                      offline=True, maven_repository=None, maven_repository_dir=RECORDED)
            with mock.patch.object(cli.platform_bom, 'MavenRepository', recording), redirect_stderr(io.StringIO()):
                for policy in (POLICY, ENABLED):
                    cli.platform_context(args, issues.load_policy(policy), advisory_document(), None)
        base = issues.load_policy(POLICY)['platformUpgrade']['maxCandidates'] + 2 * platform.MAX_IMPORTS
        self.assertEqual(seen, [base, base + platform.MAX_OVERRIDES])

    def test_issues_dry_run_offline_against_recorded_fixtures(self):
        doc = advisory_document()
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            (tmp / 'findings.json').write_text(json.dumps(doc))
            (tmp / 'policy.json').write_text(json.dumps(ENABLED))
            (tmp / 'project.json').write_text(json.dumps(CONTRACT))
            (tmp / 'maven.config').write_text('-B\n')
            err = io.StringIO()
            with redirect_stderr(err), redirect_stdout(io.StringIO()):
                code = cli.main(['issues', '--findings', str(tmp / 'findings.json'), '--policy', str(tmp / 'policy.json'),
                                 '--offline', '--project-manifest', str(tmp / 'project.json'),
                                 '--manifest-file', f'pom.xml={FIXTURES / "otel-pom.xml"}',
                                 '--manifest-file', f'.mvn/maven.config={tmp / "maven.config"}',
                                 '--maven-repository-dir', RECORDED,
                                 '--output', str(tmp / 'plan.json'), '--summary', str(tmp / 'summary.json')])
            self.assertEqual(code, 0, err.getvalue())
            summary = json.loads((tmp / 'summary.json').read_text())
            plan = json.loads((tmp / 'plan.json').read_text())
        self.assertEqual(summary['armed'], 2)
        self.assertEqual(summary['advisedOverrides'], [{'manifest': 'pom.xml', 'bom': OTEL_BOM, 'version': '1.67.0',
                                                        'armed': True, 'reason': None, 'covers': 1}])
        self.assertEqual(summary['platformUpgrades'][0]['bom'], BOM)
        self.assertIn(MARKER_LINE, next(i for i in plan['issues'] if i['kind'] == 'advised-override')['body'])


if __name__ == '__main__':
    unittest.main()
