"""CSAF products of a single-module Maven repository map to the root pom.xml (#1538).

A SIMULATED Lightwell export names a parent product by its Maven coordinates;
the module-directory rule (vuln_parsers._csaf_manifest) cannot place it when
the repository builds from one root-level pom.xml, so the finding had no
manifest and was filed unarmed. The root pom.xml is now used, deterministically,
only when it is the repository's single Maven manifest candidate.
"""
import copy
import io
import itertools
import json
from pathlib import Path
import tempfile
import unittest
from contextlib import redirect_stderr

import vuln_fetch as fetch
import vuln_issues as issues
import vuln_parsers as parsers
import vuln_platform as platform
import vuln_triage as triage
import vulnerability_intake as cli

ROOT = Path(__file__).resolve().parents[1]
FIXTURES = Path(__file__).resolve().parent / 'fixtures' / 'vulnerability-intake'
PLATFORM = FIXTURES / 'platform'
SAMPLE = ROOT / 'examples' / 'vulnerability-intake' / 'lightwell-sample-csaf-vex.json'
OTEL_REPO = 'os-santiago/otel-example-quarkus'
SHA = '0123456789abcdef0123456789abcdef01234567'
# The root project of the fork: its artifactId names no directory (and not the repository either).
ROOT_PRODUCT = 'pkg:maven/br.com.arquivolivre/otel-quarkus-crud@1.0.0'
BOM = 'io.quarkus.platform:quarkus-bom'
# The fork's contract (test_vuln_platform.CONTRACT) plus the single root Maven module it declares.
CONTRACT = {'version': 'ai-sdlc.project/v1', 'repository': OTEL_REPO,
            'verification': {'testGlobs': ['src/test/**'], 'harnessGlobs': ['.mvn/**', '**/src/test/resources/**'],
                             'dependencies': {'cachePath': '/deps', 'keyGlobs': ['**/pom.xml', '.mvn/**']}},
            'publication': {'allow': ['src/main/java/**', 'src/test/java/**', 'pom.xml']},
            'tekton': {'modules': {'.': {'services': ['none']}}}}
LIGHTWELL_POLICY = {'schema': issues.POLICY_SCHEMA, 'intakeLogin': 'intake-bot',
                    'dependencyTrigger': {'enabled': True, 'ecosystems': ['maven'],
                                          'allowedSources': ['lightwell/csaf-vex']},
                    'platformUpgrade': {'enabled': True}}


def tree_index(paths, repository=OTEL_REPO):
    """The index of a complete tree: GitHub states completeness only with an explicit false."""
    return fetch.build_index(repository, SHA, {'tree': [{'type': 'blob', 'path': p} for p in paths], 'truncated': False})


ROOT_ONLY = ('pom.xml', 'src/main/java/App.java', 'src/test/java/AppTest.java', '.mvn/wrapper/maven-wrapper.properties')
# A root Maven project with a web UI module (package.json): a module, but no other Maven build file.
ROOT_WITH_UI = ROOT_ONLY + ('src/main/webui/package.json',)


def quarkus_index():
    return fetch.build_index('os-santiago/quarkus-super-heroes', 'ae00455c01a7a50d89ae8f1db99483abd27abe25',
                             json.loads((FIXTURES / 'repository-tree.json').read_text()))


def csaf(packages, parent=ROOT_PRODUCT, tracking='LIGHTWELL-SIM-ROOT-1'):
    """A CSAF VEX document: each (group:artifact, installed, fixed, severity, cve) is a component of
    the parent product (a purl, or None for products without a parent)."""
    products, relationships, vulnerabilities = [], [], []
    if parent is not None:
        products.append({'name': 'parent', 'product_id': 'parent', 'product_identification_helper': {'purl': parent}})
    for n, (name, installed, fixed, severity, cve) in enumerate(packages):
        group, artifact = name.split(':')
        status = {'known_affected': [], 'fixed': []}
        for version, key in ((installed, 'known_affected'), (fixed, 'fixed')):
            pid = f'p{n}-{version}'
            products.append({'name': f'{artifact} {version}', 'product_id': pid,
                             'product_identification_helper': {'purl': f'pkg:maven/{group}/{artifact}@{version}'}})
            if parent is not None:
                relationships.append({'category': 'default_component_of', 'product_reference': pid,
                                      'relates_to_product_reference': 'parent',
                                      'full_product_name': {'name': f'{pid} in parent', 'product_id': f'parent:{pid}'}})
                pid = f'parent:{pid}'
            status[key].append(pid)
        vulnerabilities.append({'cve': cve, 'title': f'{name} advisory', 'product_status': status,
                                'scores': [{'cvss_v3': {'baseSeverity': severity.upper()},
                                            'products': status['known_affected']}]})
    return {'document': {'category': 'csaf_vex', 'csaf_version': '2.0', 'title': 'SIMULATED Lightwell export',
                         'tracking': {'id': tracking}},
            'product_tree': {'full_product_names': products, 'relationships': relationships},
            'vulnerabilities': vulnerabilities}


NETTY = ('io.netty:netty-handler', '4.1.130.Final', '4.1.137.Final', 'critical', 'CVE-2026-0001')
JACKSON = ('com.fasterxml.jackson.core:jackson-core', '2.20.1', '2.21.7', 'high', 'CVE-2026-0002')


def parse(document, index, project=None):
    warnings = []
    return parsers.parse_csaf_vex(document, index=index, project=project, warnings=warnings), warnings


def manifests(document, index, project=None):
    observations, warnings = parse(document, index, project)
    return [o['package']['manifest'] for o in observations], warnings


class RootMappingTests(unittest.TestCase):
    def test_a_root_only_repository_maps_to_the_root_pom(self):
        found, warnings = manifests(csaf([NETTY, JACKSON]), tree_index(ROOT_ONLY))
        self.assertEqual(found, ['pom.xml', 'pom.xml'])
        self.assertEqual(warnings, [])
        finding = triage.deterministic(OTEL_REPO, SHA, parse(csaf([NETTY]), tree_index(ROOT_ONLY))[0],
                                       tree_index(ROOT_ONLY))['findings'][0]
        self.assertEqual(finding['component']['manifest'], 'pom.xml')
        self.assertIs(finding['correlation']['pathExists'], True)
        self.assertIsNone(finding['module'], 'the root is no module directory, exactly as for Dependabot')
        self.assertTrue(platform.eligible(finding))

    def test_a_product_without_parent_and_the_repository_parent_also_map(self):
        self.assertEqual(manifests(csaf([NETTY], parent=None), tree_index(ROOT_ONLY))[0], ['pom.xml'])
        named = csaf([NETTY], parent='pkg:maven/os-santiago/otel-example-quarkus@1.0.3')
        self.assertEqual(manifests(named, tree_index(ROOT_ONLY))[0], ['pom.xml'])
        # Several versions of the one root project are still one product.
        two = csaf([NETTY])
        extra = csaf([JACKSON], parent=ROOT_PRODUCT.replace('1.0.0', '1.0.1'), tracking='x')
        for key in ('full_product_names', 'relationships'):
            two['product_tree'][key] += [dict(p, product_id='v2-' + p['product_id']) if key == 'full_product_names'
                                         else dict(p, product_reference='v2-' + p['product_reference'],
                                                   relates_to_product_reference='v2-parent',
                                                   full_product_name={'name': 'x', 'product_id': 'v2:' + p['full_product_name']['product_id']})
                                         for p in extra['product_tree'][key]]
        vulnerability = copy.deepcopy(extra['vulnerabilities'][0])
        vulnerability['product_status'] = {'known_affected': ['v2:parent:p0-2.20.1'], 'fixed': ['v2:parent:p0-2.21.7']}
        vulnerability['scores'][0]['products'] = ['v2:parent:p0-2.20.1']
        two['vulnerabilities'].append(vulnerability)
        self.assertEqual(manifests(two, tree_index(ROOT_ONLY)), (['pom.xml', 'pom.xml'], []))

    def test_the_project_contract_declares_a_single_root_module(self):
        document, index = csaf([NETTY]), tree_index(ROOT_WITH_UI)
        found, warnings = manifests(document, index)
        self.assertEqual(found, [None], 'another module (src/main/webui) without a contract: no guess')
        self.assertEqual(len(warnings), 1)
        self.assertIn('1 other module(s)', warnings[0])
        self.assertIn('stay unarmed', warnings[0])
        self.assertEqual(manifests(document, index, CONTRACT), (['pom.xml'], []))
        for project in (dict(CONTRACT, tekton={'modules': {'.': {}, 'src/main/webui': {}}}),
                        dict(CONTRACT, tekton={'modules': {'app': {}}}),
                        dict(CONTRACT, tekton={'modules': []}), dict(CONTRACT, tekton=None),
                        {k: v for k, v in CONTRACT.items() if k != 'tekton'},
                        dict(CONTRACT, repository='os-santiago/another-repository'),
                        dict(CONTRACT, version='ai-sdlc.project/v2'), 'not a contract'):
            with self.subTest(project=project):
                found, warnings = manifests(document, index, project)
                self.assertEqual(found, [None])
                self.assertEqual(len(warnings), 1)
        no_repository = {k: v for k, v in CONTRACT.items() if k != 'repository'}
        self.assertEqual(manifests(document, index, no_repository)[0], [None], 'a missing name proves nothing')

    def test_a_multi_module_repository_without_a_module_hint_stays_unknown(self):
        index = quarkus_index()
        for document in (csaf([NETTY], parent='pkg:maven/io.quarkus.sample.super-heroes/not-a-module@1.0'),
                         csaf([NETTY], parent=None)):
            for project in (None, dict(CONTRACT, repository='os-santiago/quarkus-super-heroes')):
                with self.subTest(document=document['product_tree']['full_product_names'][0]['name'], project=project):
                    found, warnings = manifests(document, index, project)
                    self.assertEqual(found, [None])
                    self.assertEqual(len(warnings), 1)
                    self.assertIn('9 other Maven build file(s)', warnings[0])

    def test_two_root_candidates_are_never_guessed_between(self):
        for paths, reason in (
                (('src/main/java/App.java',), 'no pom.xml at its root'),
                (ROOT_ONLY + ('build.gradle',), '1 other Maven build file(s)'),
                (ROOT_ONLY + ('examples/demo/pom.xml',), '1 other Maven build file(s)'),
                (ROOT_ONLY + ('src/test/resources/fixture/pom.xml',), '1 other Maven build file(s)')):
            with self.subTest(paths=paths):
                found, warnings = manifests(csaf([NETTY]), tree_index(paths), CONTRACT)
                self.assertEqual(found, [None])
                self.assertEqual(len(warnings), 1)
                self.assertIn(reason, warnings[0])
        # Two different parent products that match no module: they cannot both be the root.
        document = csaf([NETTY])
        other = csaf([JACKSON], parent='pkg:maven/org.example/another-product@2.0')
        document['product_tree']['full_product_names'] += [dict(p, product_id='o-' + p['product_id'])
                                                           for p in other['product_tree']['full_product_names']]
        document['product_tree']['relationships'] += [
            dict(r, product_reference='o-' + r['product_reference'], relates_to_product_reference='o-parent',
                 full_product_name={'name': 'x', 'product_id': 'o:' + r['full_product_name']['product_id']})
            for r in other['product_tree']['relationships']]
        vulnerability = copy.deepcopy(other['vulnerabilities'][0])
        vulnerability['product_status'] = {'known_affected': ['o:parent:p0-2.20.1'], 'fixed': ['o:parent:p0-2.21.7']}
        vulnerability['scores'][0]['products'] = ['o:parent:p0-2.20.1']
        document['vulnerabilities'].append(vulnerability)
        found, warnings = manifests(document, tree_index(ROOT_ONLY))
        self.assertEqual(found, [None, None])
        self.assertEqual(len(warnings), 1)
        self.assertIn('the report names 2 parent products that match no module directory', warnings[0])

    def test_parent_ids_reach_the_warning_only_as_bounded_tokens(self):
        document = csaf([NETTY, JACKSON], parent=None)
        for n, name in enumerate(('\x1b[31mred\nwarning: forged', 'other product')):
            document['product_tree']['full_product_names'].append({'name': 'x', 'product_id': name})
            document['product_tree']['relationships'].append(
                {'category': 'default_component_of', 'product_reference': f'p{n}-{(NETTY, JACKSON)[n][1]}',
                 'relates_to_product_reference': name,
                 'full_product_name': {'name': 'x', 'product_id': f'c{n}'}})
            document['vulnerabilities'][n]['product_status']['known_affected'] = [f'c{n}']
            document['vulnerabilities'][n]['scores'][0]['products'] = [f'c{n}']
        found, [warning] = manifests(document, tree_index(ROOT_ONLY))
        self.assertEqual(found, [None, None])
        self.assertIn('the report names 2 parent products that match', warning)
        self.assertNotIn('\n', warning)
        self.assertNotIn('\x1b', warning)

    def test_module_directory_mapping_is_unchanged(self):
        sample = json.loads(SAMPLE.read_text())
        for project in (None, CONTRACT):
            observations, warnings = parse(sample, quarkus_index(), project)
            self.assertEqual([o['package']['manifest'] for o in observations], ['rest-villains/pom.xml'])
            self.assertEqual(warnings, [])
        # A parent naming a module directory keeps it even when the root pom.xml exists, and a parent
        # naming two directories of that name stays unknown (no root fallback, no guess).
        index = tree_index(('pom.xml', 'app/pom.xml', 'src/App.java'))
        self.assertEqual(manifests(csaf([NETTY], parent='pkg:maven/org.example/app@1'), index)[0], ['app/pom.xml'])
        twice = tree_index(('pom.xml', 'a/app/pom.xml', 'b/app/pom.xml'))
        self.assertEqual(manifests(csaf([NETTY], parent='pkg:maven/org.example/app@1'), twice), ([None], []))

    def test_without_an_index_nothing_maps_and_nothing_warns(self):
        self.assertEqual(manifests(csaf([NETTY]), None, CONTRACT), ([None], []))


def reference_manifest(parent_purl, index):
    """The module-directory rule on main (before #1538), restated as the reference parser."""
    if not index or not parent_purl:
        return None
    coordinates = parsers.maven_purl(parent_purl)
    if not coordinates:
        return None
    paths = set(index['paths'])
    artifact = coordinates[0].split(':', 1)[1]
    matches = [m for m in index['modules'] if m.rsplit('/', 1)[-1] == artifact and f'{m}/pom.xml' in paths]
    return f'{matches[0]}/pom.xml' if len(matches) == 1 else None


def parent_mutations():
    """Generated mutations of a parent purl: spacing, quoting, escapes, case, malformed bytes."""
    bases = ['pkg:maven/io.quarkus.sample.super-heroes/rest-villains@1.0', ROOT_PRODUCT,
             'pkg:maven/org.example/app@1', 'pkg:maven/os-santiago/otel-example-quarkus@1.0.3']
    for base in bases:
        group, rest = base[len('pkg:maven/'):].split('/', 1)
        artifact, version = rest.split('@')
        yield base
        yield base.upper()
        yield base.replace(artifact, artifact.title())
        yield base.replace(artifact, f' {artifact}')
        yield base.replace(artifact, f'{artifact} ')
        yield base.replace(artifact, f'"{artifact}"')
        yield base.replace(artifact, f"'{artifact}'")
        yield base.replace(artifact, artifact.replace('-', '%2D'))
        yield base.replace(artifact, artifact + '%00')
        yield base.replace(artifact, artifact + '\x00')
        yield base.replace(artifact, artifact + '\udcff')
        yield base.replace(artifact, artifact + '\\')
        yield base + '?type=pom'
        yield base.split('@')[0]
        yield base.replace('pkg:maven/', 'pkg:npm/')
        yield base.replace(group + '/', '')
        yield '\t' + base
    yield None
    yield ''
    yield 'pkg:maven/a/b@1@2'


INDEXES = {'quarkus': quarkus_index, 'root-only': lambda: tree_index(ROOT_ONLY),
           'root-with-ui': lambda: tree_index(ROOT_WITH_UI),
           'root-and-app': lambda: tree_index(('pom.xml', 'app/pom.xml', 'src/App.java')),
           'no-root': lambda: tree_index(('app/pom.xml', 'src/App.java')), 'none': lambda: None}


class DifferentialTests(unittest.TestCase):
    """Against the reference (main's rule): no change outside the root fallback, which only turns an
    unknown manifest into the root pom.xml of a single-candidate repository."""

    def test_generated_mutations_against_the_reference(self):
        counts = {'same': 0, 'root-fallback': 0, 'refused-with-warning': 0}
        for parent, (name, make), project in itertools.product(list(parent_mutations()), INDEXES.items(),
                                                               (None, CONTRACT)):
            index = make()
            with self.subTest(parent=parent, index=name, project=bool(project)):
                expected = reference_manifest(parent, index)
                try:
                    [found], warnings = manifests(csaf([NETTY], parent=parent), index, project)
                except parsers.ReportError:
                    self.fail('a parent purl never refuses the report')
                if found == expected:
                    counts['same'] += 1
                    if expected is None and index is not None:
                        self.assertEqual(len(warnings), 1, 'an unknown manifest always says why')
                        counts['refused-with-warning'] += 1
                    continue
                self.assertIsNone(expected)
                self.assertEqual(found, 'pom.xml')
                self.assertIn(name, ('root-only', 'root-with-ui'))
                self.assertTrue(name == 'root-only' or project is not None)
                counts['root-fallback'] += 1
        self.assertEqual(sum(counts.values()) - counts['refused-with-warning'],
                         len(list(parent_mutations())) * len(INDEXES) * 2)
        self.assertGreater(counts['root-fallback'], 0)

    def test_existing_fixtures_are_unchanged(self):
        """Every existing fixture parses as before; the example Lightwell report changes only where the
        index (and contract) leave the root pom.xml as the single candidate."""
        sample = fetch.envelope('lightwell', 'os-santiago/quarkus-super-heroes', 'lw', 'csaf-vex',
                                json.loads(SAMPLE.read_text()))
        others = []
        for path in sorted(FIXTURES.glob('*.json')) + sorted(FIXTURES.glob('*.sarif')) + sorted(PLATFORM.glob('*.json')):
            if path.name not in ('repository-tree.json', 'model-answer-code-scanning.json'):
                others.append(fetch.envelope('file', 'os-santiago/quarkus-super-heroes', path.stem, 'json',
                                             json.loads(path.read_text())))
        self.assertGreaterEqual(len(others), 4)
        expected = {'quarkus': ('rest-villains/pom.xml',) * 2, 'root-only': ('pom.xml',) * 2,
                    'root-with-ui': (None, 'pom.xml'), 'root-and-app': (None, None), 'no-root': (None, None),
                    'none': (None, None)}
        for name, make in INDEXES.items():
            index = make()
            with self.subTest(index=name):
                for envelope in others:
                    before = parsers.parse_envelope(envelope, index)
                    self.assertEqual(parsers.parse_envelope(envelope, index, CONTRACT, []), before, envelope['name'])
                got = tuple(o['package']['manifest'] for project in (None, CONTRACT)
                            for o in parsers.parse_envelope(sample, index, project, []))
                self.assertEqual(got, expected[name])
                reference = reference_manifest('pkg:maven/io.quarkus.sample.super-heroes/rest-villains@1.0', index)
                self.assertTrue(all(m == reference or (reference is None and m == 'pom.xml') for m in got))


def otel_findings(source):
    """The otel fork's Dependabot findings, or the same packages and versions from a CSAF export."""
    alerts = json.loads((PLATFORM / 'otel-dependabot-alerts.json').read_text())
    index = tree_index(ROOT_ONLY)
    dependabot = triage.deterministic(OTEL_REPO, SHA, parsers.parse_dependabot_alerts(alerts), index)
    if source == 'dependabot':
        return dependabot
    packages = [(f['component']['name'], f['component']['versions'][0], f['component']['fixedVersion'],
                 f['severity'], f'CVE-2026-{1000 + n}') for n, f in enumerate(dependabot['findings'])]
    return triage.deterministic(OTEL_REPO, SHA, parse(csaf(packages), index)[0], index)


def platform_plan(document, policy=LIGHTWELL_POLICY, project=CONTRACT):
    policy = issues.load_policy(policy)
    context = platform.prepare(document['findings'], lambda path: (PLATFORM / 'otel-pom.xml').read_bytes(),
                               platform.MavenRepository(directory=PLATFORM / 'maven'))
    return issues.plan(document, [], policy, project, context)


class ArmingTests(unittest.TestCase):
    def test_a_root_only_lightwell_report_arms_like_dependabot_when_the_policy_allows(self):
        lightwell = platform_plan(otel_findings('lightwell'))
        dependabot = platform_plan(otel_findings('dependabot'), dict(
            LIGHTWELL_POLICY, dependencyTrigger=dict(LIGHTWELL_POLICY['dependencyTrigger'],
                                                     allowedSources=['dependabot/dependabot'])))
        [upgrade] = [i for i in lightwell['issues'] if i['kind'] == 'platform-upgrade']
        self.assertTrue(upgrade['armed'])
        self.assertIn('<!-- ai-sdlc-platform: pom.xml io.quarkus.platform:quarkus-bom -->', upgrade['body'])
        summary = [(p['manifest'], p['bom'], p['from'], p['to'], p['armed'], len(p['covers'])) for p in lightwell['platform']]
        self.assertEqual(summary, [(p['manifest'], p['bom'], p['from'], p['to'], p['armed'], len(p['covers']))
                                   for p in dependabot['platform']])
        self.assertEqual(summary[0][:5], ('pom.xml', BOM, '3.32.1', '3.40.2.1', True))

    def test_without_the_policy_or_the_contract_it_stays_unarmed(self):
        document = otel_findings('lightwell')
        default = platform_plan(document, {'schema': issues.POLICY_SCHEMA, 'platformUpgrade': {'enabled': True}})
        self.assertFalse(any(i['armed'] for i in default['issues']))
        no_contract = platform_plan(document, project=None)
        self.assertFalse(any(i['armed'] for i in no_contract['issues']))
        self.assertTrue(any('no project contract was given' in w for w in no_contract['warnings']))

    def test_a_multi_module_report_without_a_module_hint_is_filed_unarmed(self):
        index = quarkus_index()
        document = triage.deterministic('os-santiago/quarkus-super-heroes', SHA,
                                        parse(csaf([NETTY], parent=None), index)[0], index)
        [finding] = document['findings']
        self.assertIsNone(finding['component']['manifest'])
        plan = issues.plan(document, [], issues.load_policy(LIGHTWELL_POLICY), CONTRACT)
        self.assertEqual([(i['kind'], i['armed']) for i in plan['issues']], [('dependency-update', False)])


class CommandLineTests(unittest.TestCase):
    def run_parse(self, tmp, paths, project=None):
        tmp = Path(tmp)
        (tmp / 'index.json').write_text(json.dumps(tree_index(paths)))
        (tmp / 'lw.json').write_text(json.dumps(fetch.envelope('lightwell', OTEL_REPO, 'lw', 'csaf-vex', csaf([NETTY]))))
        argv = ['parse', '--input', str(tmp / 'lw.json'), '--index', str(tmp / 'index.json'), '--output', str(tmp / 'o.json')]
        if project is not None:
            (tmp / 'project.json').write_text(json.dumps(project))
            argv += ['--project-manifest', str(tmp / 'project.json')]
        err = io.StringIO()
        with redirect_stderr(err):
            code = cli.main(argv)
        observations = json.loads((tmp / 'o.json').read_text())['observations'] if code == 0 else None
        return code, observations, err.getvalue()

    def test_parse_takes_the_project_contract_and_logs_why_a_manifest_is_unknown(self):
        with tempfile.TemporaryDirectory() as tmp:
            code, observations, err = self.run_parse(tmp, ROOT_WITH_UI)
            self.assertEqual(code, 0)
            self.assertIsNone(observations[0]['package']['manifest'])
            self.assertEqual(err.count('warning: CSAF: 1 affected product(s) name no module directory'), 1)
        with tempfile.TemporaryDirectory() as tmp:
            code, observations, err = self.run_parse(tmp, ROOT_WITH_UI, CONTRACT)
            self.assertEqual((code, observations[0]['package']['manifest'], err), (0, 'pom.xml', ''))

    def test_a_malformed_contract_fails_closed_before_parsing(self):
        with tempfile.TemporaryDirectory() as tmp:
            code, observations, err = self.run_parse(tmp, ROOT_ONLY, {'version': 'ai-sdlc.project/v1'})
            self.assertEqual(code, 1)
            self.assertFalse((Path(tmp) / 'o.json').exists())
            self.assertIn('Project contract must be', err)


class AuditRegressionTests(unittest.TestCase):
    """Root inference only from complete, revalidated evidence (audit of #1539): for each ambiguous
    index, the CLI leaves the manifest unknown, logs exactly one single-line warning, and the plan
    arms nothing."""

    def parse_index(self, tmp, index, project=CONTRACT):
        tmp = Path(tmp)
        (tmp / 'index.json').write_text(json.dumps(index))
        (tmp / 'lw.json').write_text(json.dumps(fetch.envelope('lightwell', OTEL_REPO, 'lw', 'csaf-vex', csaf([NETTY]))))
        argv = ['parse', '--input', str(tmp / 'lw.json'), '--index', str(tmp / 'index.json'), '--output', str(tmp / 'o.json')]
        if project is not None:
            (tmp / 'project.json').write_text(json.dumps(project))
            argv += ['--project-manifest', str(tmp / 'project.json')]
        err = io.StringIO()
        with redirect_stderr(err):
            code = cli.main(argv)
        observations = json.loads((tmp / 'o.json').read_text())['observations'] if code == 0 else None
        return code, observations, err.getvalue()

    def assert_unknown_one_warning_unarmed(self, index, project=CONTRACT, refused=False):
        with tempfile.TemporaryDirectory() as tmp:
            code, observations, err = self.parse_index(tmp, index, project)
            if refused:
                self.assertEqual(code, 1, err)
                self.assertIn('Invalid repository index', err)
                self.assertEqual(err.count('\n'), 1, 'one error line, nothing forged')
                return
            self.assertEqual(code, 0, err)
            self.assertEqual([o['package']['manifest'] for o in observations], [None])
            lines = err.splitlines()
            self.assertEqual(len(lines), 1, err)
            self.assertTrue(lines[0].startswith('warning: CSAF: '), lines)
            self.assertTrue(all(32 <= ord(c) < 127 for c in lines[0]), 'printable ASCII only')
            self.assertLessEqual(len(lines[0]), 400)
            clean = fetch.build_index(OTEL_REPO, SHA, {'tree': [{'type': 'blob', 'path': p} for p in ROOT_ONLY]})
            document = triage.deterministic(OTEL_REPO, SHA, observations, clean)
            plan = platform_plan(document)
            self.assertFalse(any(i['armed'] for i in plan['issues']))

    def test_a_truncated_tree_never_proves_a_single_root_pom(self):
        tree = {'tree': [{'type': 'blob', 'path': p} for p in ROOT_ONLY], 'truncated': True}
        self.assert_unknown_one_warning_unarmed(fetch.build_index(OTEL_REPO, SHA, tree))

    def test_tree_entries_the_index_drops_never_prove_a_single_root_pom(self):
        for extra in ({'type': 'blob', 'path': 'other app/pom.xml'}, {'type': 'blob', 'path': 'app/pom.xml\n'},
                      {'type': 'blob', 'path': 7}, {'type': 'commit', 'path': 'vendored-module'},
                      {'type': 'blob', 'path': 'linked', 'mode': '120000'}, 'not an entry'):
            with self.subTest(extra=extra):
                tree = {'tree': [{'type': 'blob', 'path': p} for p in ROOT_ONLY] + [extra], 'truncated': False}
                self.assert_unknown_one_warning_unarmed(fetch.build_index(OTEL_REPO, SHA, tree))

    def test_an_index_without_completeness_evidence_is_refused_for_root_inference(self):
        index = tree_index(ROOT_ONLY)
        for key in ('truncated', 'unindexed'):
            with self.subTest(missing=key):
                self.assert_unknown_one_warning_unarmed({k: v for k, v in index.items() if k != key})
        self.assert_unknown_one_warning_unarmed(dict(index, truncated=None))  # recorded as not certified
        for bad in ({'truncated': 0}, {'truncated': 'false'}, {'unindexed': None}, {'unindexed': False},
                    {'unindexed': -1}, {'unindexed': '0'}):
            with self.subTest(bad=bad):
                self.assert_unknown_one_warning_unarmed(dict(index, **bad), refused=True)

    def test_serialized_caches_and_derived_fields_are_rebuilt_not_trusted(self):
        index = tree_index(('pom.xml', 'app/pom.xml', 'src/App.java'))
        # Caches are discarded (validate_index rebuilds from the paths), so the second pom.xml still counts.
        self.assert_unknown_one_warning_unarmed(dict(index, _pathset=['pom.xml'], _pomModules={}))
        self.assertNotIn('_pathset', fetch.validate_index(dict(index, _pathset=['pom.xml'])))
        self.assert_unknown_one_warning_unarmed(dict(index, modules=[]), refused=True)
        ui = tree_index(ROOT_WITH_UI)
        self.assert_unknown_one_warning_unarmed(dict(ui, modules=[]), project=None, refused=True)
        self.assert_unknown_one_warning_unarmed(dict(ui, modules=['ui\nFORGED']), refused=True)
        self.assert_unknown_one_warning_unarmed(dict(ui, paths=ui['paths'] + ['ui\nFORGED/pom.xml']), refused=True)
        self.assert_unknown_one_warning_unarmed(dict(ui, repository='not a repository'), refused=True)
        self.assert_unknown_one_warning_unarmed(dict(ui, paths=ui['paths'] + ['pom.xml']), refused=True)

    def test_the_contract_must_name_the_indexed_repository(self):
        index = tree_index(ROOT_WITH_UI)
        for project in ({k: v for k, v in CONTRACT.items() if k != 'repository'}, dict(CONTRACT, repository=None),
                        dict(CONTRACT, repository=''), dict(CONTRACT, repository='OS-SANTIAGO/otel-example-quarkus'),
                        dict(CONTRACT, repository='os-santiago/otel-example-quarkus/'),
                        dict(CONTRACT, repository=['os-santiago/otel-example-quarkus'])):
            with self.subTest(repository=project.get('repository', 'absent')):
                self.assert_unknown_one_warning_unarmed(index, project)

    def run_from_tree(self, tree, project=CONTRACT):
        """The raw recursive tree response through repository_index, then the CLI parse stage."""
        class Client:
            def get_json(self, path):
                assert path == f'/repos/{OTEL_REPO}/git/trees/{SHA}?recursive=1', path
                return copy.deepcopy(tree)
        index = fetch.repository_index(Client(), OTEL_REPO, SHA)
        with tempfile.TemporaryDirectory() as tmp:
            return index, self.parse_index(tmp, index, project)

    def test_completeness_is_certified_only_by_a_literal_false(self):
        entries = [{'type': 'blob', 'path': p} for p in ROOT_ONLY]
        for label, extra in (('omitted', {}), ('null', {'truncated': None}), ('zero', {'truncated': 0}),
                             ('string', {'truncated': 'false'}), ('empty string', {'truncated': ''}),
                             ('empty list', {'truncated': []}), ('true', {'truncated': True}),
                             ('one', {'truncated': 1})):
            with self.subTest(truncated=label):
                index, (code, observations, err) = self.run_from_tree(dict({'tree': entries}, **extra))
                self.assertIs(index['truncated'], True if extra.get('truncated') is True else None)
                self.assertEqual(code, 0, err)
                self.assertEqual([o['package']['manifest'] for o in observations], [None])
                self.assertEqual(len(err.splitlines()), 1, err)
                self.assertIn('does not prove it is complete', err)
                plan = platform_plan(triage.deterministic(OTEL_REPO, SHA, observations, index))
                self.assertFalse(any(i['armed'] for i in plan['issues']))
        index, (code, observations, err) = self.run_from_tree({'tree': entries, 'truncated': False})
        self.assertIs(index['truncated'], False)
        self.assertEqual(([o['package']['manifest'] for o in observations], err), (['pom.xml'], ''))
        plan = platform_plan(triage.deterministic(OTEL_REPO, SHA, observations, index))
        self.assertTrue(any(i['armed'] for i in plan['issues']), 'the complete tree still arms')

    def test_vendor_directories_are_excluded_by_whole_path_component(self):
        for directory in ('my_node_modules', 'node_modules_x', 'xnode_modules', 'Node_Modules', 'node_modules.bak'):
            with self.subTest(directory=directory):
                index = tree_index(ROOT_ONLY + (f'{directory}/package.json',))
                self.assertIn(directory, index['modules'])
                self.assert_unknown_one_warning_unarmed(index, project=None)
        for vendored in ('node_modules/left-pad/package.json', 'src/main/webui/node_modules/x/package.json',
                         'node_modules/package.json'):
            with self.subTest(vendored=vendored):
                index = tree_index(ROOT_ONLY + (vendored,))
                self.assertEqual(index['modules'], [])
                with tempfile.TemporaryDirectory() as tmp:
                    code, observations, err = self.parse_index(tmp, index, None)
                self.assertEqual((code, observations[0]['package']['manifest'], err), (0, 'pom.xml', ''))

    def test_the_index_and_the_parser_derive_the_same_modules(self):
        names = ('node_modules', 'my_node_modules', 'node_modules_x', 'xnode_modules', 'app', 'a b')
        markers = ('package.json', 'pom.xml', 'go.mod', 'README.md')
        paths = {'/'.join(parts) for depth in (1, 2, 3) for parts in itertools.product(names, repeat=depth - 1)
                 for parts in [parts + (m,) for m in markers]} - {''}
        paths = sorted(p for p in paths if fetch.schema.PATH.fullmatch(p))
        self.assertEqual((parsers.MODULE_MARKERS, parsers.VENDOR_DIRECTORIES),
                         (fetch.MODULE_MARKERS, fetch.VENDOR_DIRECTORIES))
        self.assertEqual(fetch._modules(paths), sorted(parsers._module_dirs(set(paths))))
        # Against the substring rule: only paths whose vendor-looking name is not a whole component change.
        changed = set(fetch._modules(paths)) ^ set(fetch._legacy_modules(paths))
        self.assertTrue(changed)
        self.assertTrue(all('node_modules' in m and 'node_modules' not in m.split('/') for m in changed), changed)
        self.assertTrue(all('node_modules' not in m.split('/') for m in fetch._modules(paths)))
        self.assertIn('my_node_modules/app', fetch._modules(paths))

    def test_serialized_module_lists_from_the_substring_rule_still_validate_and_are_rebuilt(self):
        paths = sorted(ROOT_ONLY + ('my_node_modules/package.json', 'node_modules/x/package.json'))
        legacy = {'schema': fetch.INDEX, 'repository': OTEL_REPO, 'revision': SHA, 'truncated': False, 'unindexed': 0,
                  'modules': [], 'paths': paths}  # what the substring rule wrote before #1538
        validated = fetch.validate_index(legacy)
        self.assertEqual(validated['modules'], ['my_node_modules'])
        self.assert_unknown_one_warning_unarmed(legacy, project=None)
        for forged in (['my_node_modules', 'extra'], ['node_modules/x']):
            with self.subTest(forged=forged), self.assertRaises(fetch.FetchError):
                fetch.validate_index(dict(legacy, modules=forged))

    def test_paths_and_parents_reach_the_warning_only_as_counts(self):
        index = tree_index(ROOT_ONLY + tuple(f'mod{n}/pom.xml' for n in range(50)))
        with tempfile.TemporaryDirectory() as tmp:
            _, _, err = self.parse_index(tmp, index)
        self.assertIn('50 other Maven build file(s)', err)
        self.assertNotIn('mod1', err)


if __name__ == '__main__':
    unittest.main()
