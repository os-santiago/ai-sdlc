"""Tests for the deterministic Maven update marker and pom editor (tools/maven_update.py, #1570)."""
import hashlib
import json
import os
import pathlib
import subprocess
import sys
import tempfile
import stat
import unittest
from unittest import mock

import maven_update as mu

ROOT = pathlib.Path(__file__).resolve().parents[1]
MARKER_CASES = ROOT / 'runtime' / 'k8s' / 'internal' / 'project' / 'testdata' / 'maven-update-markers.json'
OTEL_POM = pathlib.Path(__file__).resolve().parent / 'fixtures' / 'vulnerability-intake' / 'platform' / 'otel-pom.xml'

POM = b'''<?xml version="1.0" encoding="UTF-8"?>
<project xmlns="http://maven.apache.org/POM/4.0.0">
    <modelVersion>4.0.0</modelVersion>
    <groupId>org.example</groupId>
    <artifactId>villains</artifactId>
    <version>1.0.0</version>

    <properties>
        <!-- keep this comment -->
        <jackson.version>2.17.0</jackson.version>
        <quarkus.platform.group-id>io.quarkus.platform</quarkus.platform.group-id>
        <quarkus.platform.version>3.32.1</quarkus.platform.version>
    </properties>

    <dependencyManagement>
      <dependencies>
        <dependency>
          <groupId>io.quarkus.platform</groupId>
          <artifactId>quarkus-bom</artifactId>
          <version>${quarkus.platform.version}</version>
          <type>pom</type>
          <scope>import</scope>
        </dependency>
        <dependency>
          <groupId>com.google.guava</groupId>
          <artifactId>guava</artifactId>
          <version>33.0.0-jre</version>
        </dependency>
      </dependencies>
    </dependencyManagement>

    <dependencies>
        <dependency>
            <groupId>org.apache.commons</groupId>
            <artifactId>commons-text</artifactId>
            <version>1.9</version>   <!-- pinned -->
        </dependency>
        <dependency>
            <groupId>com.fasterxml.jackson.core</groupId>
            <artifactId>jackson-databind</artifactId>
            <version>${jackson.version}</version>
        </dependency>
        <dependency>
            <groupId>com.google.guava</groupId>
            <artifactId>guava</artifactId>
        </dependency>
        <dependency>
            <groupId>io.quarkus</groupId>
            <artifactId>quarkus-rest</artifactId>
        </dependency>
    </dependencies>

    <build>
        <plugins>
            <plugin>
                <groupId>${quarkus.platform.group-id}</groupId>
                <artifactId>quarkus-maven-plugin</artifactId>
                <version>${quarkus.platform.version}</version>
            </plugin>
        </plugins>
    </build>
</project>
'''


def plan(*edits, module='.'):
    return {'pipeline': mu.PIPELINE, 'module': module, 'edits': list(edits)}


def changed_lines(before, after):
    """The lines that differ, as (old, new) pairs; the editor must touch only planned spans."""
    old, new = before.decode().splitlines(), after.decode().splitlines()
    return [(a, b) for a, b in zip(old, new) if a != b], len(new) - len(old)


class MarkerTests(unittest.TestCase):
    def test_shared_marker_cases(self):
        cases = json.loads(MARKER_CASES.read_text())['cases']
        self.assertGreater(len(cases), 20)
        for case in cases:
            with self.subTest(case['label']):
                if case['want'] is None:
                    with self.assertRaises(mu.MarkerError):
                        mu.parse_marker(case['body'])
                else:
                    self.assertEqual(mu.parse_marker(case['body']), case['want'])

    def test_render_and_parse_round_trip(self):
        edits = [{'kind': 'platform', 'coordinates': 'io.quarkus.platform:quarkus-bom',
                  'property': 'quarkus.platform.version', 'from': '3.32.1', 'to': '3.33.5'}]
        line = mu.render_marker('.', edits)
        self.assertEqual(line, '<!-- ai-sdlc-maven-update: {"pipeline":"ai-sdlc-maven-update","module":".","edits":'
                               '[{"kind":"platform","coordinates":"io.quarkus.platform:quarkus-bom","property":'
                               '"quarkus.platform.version","from":"3.32.1","to":"3.33.5"}]} -->')
        self.assertEqual(mu.parse_marker(f'body\n\n{line}\n<!-- ai-sdlc-finding: x -->\n')['edits'], edits)

    def test_render_puts_keys_in_canonical_order(self):
        line = mu.render_marker('.', [{'to': '2', 'from': '1', 'coordinates': 'a:b', 'kind': 'dependency'}])
        self.assertIn('{"kind":"dependency","coordinates":"a:b","from":"1","to":"2"}', line)

    def test_render_refuses_an_invalid_plan(self):
        for edits in ([], [{'kind': 'dependency', 'coordinates': 'a', 'from': '1', 'to': '2'}],
                      [{'kind': 'dependency', 'coordinates': 'a:b', 'from': '1', 'to': '1'}] * 1,
                      [{'kind': 'bom-import', 'coordinates': 'a:b', 'to': '1', 'before': 'c:d'}] * 2,
                      [{'kind': 'dependency', 'coordinates': 'a:b', 'from': '1', 'to': '2'}] * (mu.MAX_EDITS + 1)):
            with self.subTest(edits=edits[:1]), self.assertRaises(mu.MarkerError):
                mu.render_marker('.', edits)

    def test_platform_property_and_its_import_cannot_both_be_edited(self):
        with self.assertRaises(mu.MarkerError):
            mu.render_marker('.', [
                {'kind': 'platform', 'coordinates': 'a:b', 'property': 'p', 'from': '1', 'to': '2'},
                {'kind': 'property', 'property': 'p', 'from': '1', 'to': '3'}])

    def test_reserved_property_names_are_a_copy_of_the_intake_rule(self):
        import vuln_platform
        self.assertEqual(mu.RESERVED_PREFIXES, vuln_platform.RESERVED_PROPERTY_PREFIXES)
        self.assertEqual(mu.RESERVED_NAMES, vuln_platform.RESERVED_PROPERTY_NAMES)
        names = ['version', 'groupId', 'ArtifactId', 'parent', 'parent.version', 'build.directory', 'plugin.x',
                 'mojo.x', 'awt.toolkit', 'localRepository', 'quarkus.version', 'quarkus.platform.version',
                 'jackson-version', 'my_prop', 'Project.version', 'basedir.x', 'versions', 'builder.x', '1x', 'a..b',
                 'a.', 'x' * 100, 'x' * 101]
        for name in names:
            with self.subTest(name):
                self.assertEqual(mu._property(name), vuln_platform.editable_property(name) and len(name) <= 100)

    def test_an_unhashable_or_missing_kind_is_a_named_refusal(self):
        for edit in ('{"kind":[]}', '{"kind":{}}', '{"kind":1}', '{}', '[]'):
            body = ('<!-- ai-sdlc-maven-update: {"pipeline":"ai-sdlc-maven-update","module":".","edits":[' + edit
                    + ']} -->\n')
            with self.subTest(edit), self.assertRaises(mu.MarkerError):
                mu.parse_marker(body)
        script = str(pathlib.Path(mu.__file__))
        cli = subprocess.run([sys.executable, '-I', script, 'check', '--plan',
                              '{"pipeline":"ai-sdlc-maven-update","module":".","edits":[{"kind":[]}]}'],
                             capture_output=True, text=True, check=False)
        self.assertEqual(cli.returncode, 2)
        self.assertNotIn('Traceback', cli.stderr)
        self.assertEqual(json.loads(cli.stderr)['refusal'], 'invalid-plan')

    def test_module_segments_follow_the_contract_clean_path(self):
        for module in ('.git', 'a/.git', 'a/.GIT', '...', 'a/..', '.', 'a//b', '/a', 'a/'):
            with self.subTest(module):
                self.assertEqual(mu.valid_module(module), module == '.')
        for module in ('rest-villains', 'a/b.c', '.mvn-x', 'a/.hidden'):
            with self.subTest(module):
                self.assertTrue(mu.valid_module(module))

    def test_marker_size_is_bounded(self):
        edits = [{'kind': 'platform', 'coordinates': f'{"g" * 100}:{"a" * 99}{n}', 'property': f'{"p" * 99}{n}',
                  'from': '1' * 64, 'to': '2' * 64} for n in range(mu.MAX_EDITS)]
        with self.assertRaises(mu.MarkerError):
            mu.render_marker('m' * 100 + '/' + 'n' * 99, edits)
        line = mu.render_marker('.', edits)
        self.assertLessEqual(len(line.encode()), mu.MAX_MARKER_BYTES)
        self.assertEqual(mu.parse_marker(line)['edits'], edits)
        padded = line.replace('{"pipeline"', '{' + ' ' * mu.MAX_MARKER_BYTES + '"pipeline"')
        with self.assertRaises(mu.MarkerError):
            mu.parse_marker(padded)


class EditorTests(unittest.TestCase):
    def edit(self, raw, *edits):
        return mu.apply_edits(raw, plan(*edits))

    def refused(self, raw, *edits):
        with self.assertRaises(mu.EditError) as caught:
            self.edit(raw, *edits)
        self.assertIn(caught.exception.code, mu.REFUSALS)
        return str(caught.exception)

    def refusal(self, raw, *edits):
        with self.assertRaises(mu.EditError) as caught:
            self.edit(raw, *edits)
        return caught.exception.code

    def test_direct_dependency_keeps_every_other_byte(self):
        after = self.edit(POM, {'kind': 'dependency', 'coordinates': 'org.apache.commons:commons-text',
                                'from': '1.9', 'to': '1.10.0'})
        self.assertEqual(after, POM.replace(b'<version>1.9</version>   <!-- pinned -->',
                                            b'<version>1.10.0</version>   <!-- pinned -->'))

    def test_dependency_management_entry(self):
        after = self.edit(POM, {'kind': 'dependency', 'coordinates': 'com.google.guava:guava',
                                'from': '33.0.0-jre', 'to': '33.4.0-jre'})
        self.assertEqual(changed_lines(POM, after), ([('          <version>33.0.0-jre</version>',
                                                       '          <version>33.4.0-jre</version>')], 0))

    def test_version_property(self):
        after = self.edit(POM, {'kind': 'property', 'property': 'jackson.version', 'from': '2.17.0', 'to': '2.17.1'})
        self.assertEqual(changed_lines(POM, after), ([('        <jackson.version>2.17.0</jackson.version>',
                                                       '        <jackson.version>2.17.1</jackson.version>')], 0))

    def test_platform_bom_property_moves_the_import_and_its_plugin(self):
        after = self.edit(POM, {'kind': 'platform', 'coordinates': 'io.quarkus.platform:quarkus-bom',
                                'property': 'quarkus.platform.version', 'from': '3.32.1', 'to': '3.33.5'})
        self.assertEqual(changed_lines(POM, after), (
            [('        <quarkus.platform.version>3.32.1</quarkus.platform.version>',
              '        <quarkus.platform.version>3.33.5</quarkus.platform.version>')], 0))

    def test_platform_bom_literal_version(self):
        raw = POM.replace(b'<version>${quarkus.platform.version}</version>\n          <type>',
                          b'<version>3.32.1</version>\n          <type>').replace(
            b'<version>${quarkus.platform.version}</version>\n            </plugin>',
            b'<version>3.30.0</version>\n            </plugin>')
        after = self.edit(raw, {'kind': 'platform', 'coordinates': 'io.quarkus.platform:quarkus-bom',
                                'from': '3.32.1', 'to': '3.33.5'})
        self.assertEqual(after, raw.replace(b'<version>3.32.1</version>\n          <type>',
                                            b'<version>3.33.5</version>\n          <type>'))

    def test_literal_platform_edit_refuses_a_plugin_left_behind(self):
        literal = POM.replace(b'<version>${quarkus.platform.version}</version>\n          <type>',
                              b'<version>3.32.1</version>\n          <type>')
        plugin_literal = literal.replace(b'<version>${quarkus.platform.version}</version>\n            </plugin>',
                                         b'<version>3.32.1</version>\n            </plugin>')
        managed = plugin_literal.replace(b'<build>\n        <plugins>', b'<build>\n        <pluginManagement><plugins>'
                                         b'<plugin><groupId>io.quarkus.platform</groupId><artifactId>q</artifactId>'
                                         b'<version>3.32.1</version></plugin></plugins></pluginManagement>\n'
                                         b'        <plugins>').replace(b'<version>3.32.1</version>\n            '
                                                                    b'</plugin>', b'<version>3.0</version>\n'
                                                                                  b'            </plugin>')
        edit = {'kind': 'platform', 'coordinates': 'io.quarkus.platform:quarkus-bom', 'from': '3.32.1', 'to': '3.33.5'}
        for label, raw in {'plugin through the property': literal, 'literal plugin': plugin_literal,
                           'pluginManagement': managed}.items():
            with self.subTest(label):
                self.assertEqual(self.refusal(raw, edit), 'plugin-left-behind')

    def test_real_otel_pom_platform_upgrade(self):
        raw = OTEL_POM.read_bytes()
        after = self.edit(raw, {'kind': 'platform', 'coordinates': 'io.quarkus.platform:quarkus-bom',
                                'property': 'quarkus.version', 'from': '3.32.1', 'to': '3.33.5'})
        self.assertEqual(changed_lines(raw, after), ([('        <quarkus.version>3.32.1</quarkus.version>',
                                                       '        <quarkus.version>3.33.5</quarkus.version>')], 0))

    def test_bom_import_goes_first_with_the_file_indentation(self):
        raw = OTEL_POM.read_bytes()
        after = self.edit(raw, {'kind': 'bom-import', 'coordinates': 'io.opentelemetry:opentelemetry-bom',
                                'to': '1.67.0', 'before': 'io.quarkus.platform:quarkus-bom'})
        inserted = (b'            <dependency>\n'
                    b'                <groupId>io.opentelemetry</groupId>\n'
                    b'                <artifactId>opentelemetry-bom</artifactId>\n'
                    b'                <version>1.67.0</version>\n'
                    b'                <type>pom</type>\n'
                    b'                <scope>import</scope>\n'
                    b'            </dependency>\n')
        anchor = b'            <dependency>\n                <groupId>io.quarkus.platform</groupId>'
        self.assertEqual(after, raw.replace(anchor, inserted + anchor, 1))

    def test_bom_import_keeps_crlf_line_endings(self):
        raw = POM.replace(b'\n', b'\r\n')
        after = self.edit(raw, {'kind': 'bom-import', 'coordinates': 'io.opentelemetry:opentelemetry-bom',
                                'to': '1.67.0', 'before': 'io.quarkus.platform:quarkus-bom'})
        self.assertNotIn(b'\n', after.replace(b'\r\n', b''))
        self.assertIn(b'        <dependency>\r\n          <groupId>io.opentelemetry</groupId>\r\n', after)

    def test_several_edits_apply_together(self):
        after = self.edit(POM, {'kind': 'dependency', 'coordinates': 'org.apache.commons:commons-text',
                                'from': '1.9', 'to': '1.10.0'},
                          {'kind': 'property', 'property': 'jackson.version', 'from': '2.17.0', 'to': '2.17.1'})
        self.assertEqual(len(changed_lines(POM, after)[0]), 2)

    def test_ambiguous_and_unknown_targets_are_refused(self):
        cases = {
            'version from parent or BOM': (POM, {'kind': 'dependency', 'coordinates': 'io.quarkus:quarkus-rest',
                                                 'from': '1', 'to': '2'}),
            'unknown package': (POM, {'kind': 'dependency', 'coordinates': 'a:b', 'from': '1', 'to': '2'}),
            'interpolated version': (POM, {'kind': 'dependency', 'coordinates': 'com.fasterxml.jackson.core:'
                                           'jackson-databind', 'from': '2.17.0', 'to': '2.17.1'}),
            'from mismatch': (POM, {'kind': 'dependency', 'coordinates': 'org.apache.commons:commons-text',
                                    'from': '1.8', 'to': '1.10.0'}),
            'unknown property': (POM, {'kind': 'property', 'property': 'nope.version', 'from': '1', 'to': '2'}),
            'property read outside a version': (
                POM, {'kind': 'property', 'property': 'quarkus.platform.group-id', 'from': '1', 'to': '2'}),
            'platform property read by a foreign plugin': (
                POM.replace(b'<artifactId>quarkus-maven-plugin</artifactId>\n                <version>',
                            b'<artifactId>quarkus-maven-plugin</artifactId>\n                <version>').replace(
                    b'</plugins>', b'<plugin><artifactId>x</artifactId><version>${quarkus.platform.version}</version>'
                                   b'</plugin></plugins>'),
                {'kind': 'platform', 'coordinates': 'io.quarkus.platform:quarkus-bom',
                 'property': 'quarkus.platform.version', 'from': '3.32.1', 'to': '3.33.5'}),
            'platform property also in a name': (
                POM.replace(b'<artifactId>villains</artifactId>', b'<artifactId>v-${quarkus.platform.version}'
                                                                 b'</artifactId>'),
                {'kind': 'platform', 'coordinates': 'io.quarkus.platform:quarkus-bom',
                 'property': 'quarkus.platform.version', 'from': '3.32.1', 'to': '3.33.5'}),
            'platform literal planned on a property': (
                POM, {'kind': 'platform', 'coordinates': 'io.quarkus.platform:quarkus-bom',
                      'from': '3.32.1', 'to': '3.33.5'}),
            'not imported': (POM, {'kind': 'platform', 'coordinates': 'io.quarkus:quarkus-bom', 'from': '1', 'to': '2'}),
            'already imported': (POM, {'kind': 'bom-import', 'coordinates': 'com.google.guava:guava', 'to': '34.0.0',
                                       'before': 'io.quarkus.platform:quarkus-bom'}),
            'before not imported': (POM, {'kind': 'bom-import', 'coordinates': 'io.opentelemetry:opentelemetry-bom',
                                          'to': '1.67.0', 'before': 'a:b'}),
            'declared twice with a version': (
                POM.replace(b'<artifactId>quarkus-rest</artifactId>',
                            b'<artifactId>quarkus-rest</artifactId><version>1</version>').replace(
                    b'<artifactId>guava</artifactId>\n        </dependency>',
                    b'<artifactId>guava</artifactId><version>33.0.0-jre</version>\n        </dependency>'),
                {'kind': 'dependency', 'coordinates': 'com.google.guava:guava', 'from': '33.0.0-jre', 'to': '34'}),
            'duplicated version element': (
                POM.replace(b'<version>1.9</version>', b'<version>1.9</version><version>1.9</version>'),
                {'kind': 'dependency', 'coordinates': 'org.apache.commons:commons-text', 'from': '1.9', 'to': '2'}),
            'profile redefines the property': (
                POM.replace(b'</project>', b'<profiles><profile><id>x</id><properties><jackson.version>1'
                                           b'</jackson.version></properties></profile></profiles></project>'),
                {'kind': 'property', 'property': 'jackson.version', 'from': '2.17.0', 'to': '2.17.1'}),
            'property defined twice': (
                POM.replace(b'<jackson.version>2.17.0</jackson.version>',
                            b'<jackson.version>2.17.0</jackson.version><jackson.version>2.17.0</jackson.version>'),
                {'kind': 'property', 'property': 'jackson.version', 'from': '2.17.0', 'to': '2.17.1'}),
            'interpolated coordinates elsewhere': (
                POM.replace(b'<artifactId>quarkus-rest</artifactId>', b'<artifactId>${x}</artifactId>'),
                {'kind': 'dependency', 'coordinates': 'org.apache.commons:commons-text', 'from': '1.9', 'to': '2'}),
            'only in a profile': (
                POM.replace(b'</project>', b'<profiles><profile><id>x</id><dependencies><dependency><groupId>a'
                                           b'</groupId><artifactId>b</artifactId><version>1</version></dependency>'
                                           b'</dependencies></profile></profiles></project>'),
                {'kind': 'dependency', 'coordinates': 'a:b', 'from': '1', 'to': '2'}),
            'version with a comment inside': (
                POM.replace(b'<version>1.9</version>', b'<version>1.9<!-- x --></version>'),
                {'kind': 'dependency', 'coordinates': 'org.apache.commons:commons-text', 'from': '1.9', 'to': '2'}),
        }
        for label, (raw, edit) in cases.items():
            with self.subTest(label):
                self.refused(raw, edit)

    def test_malformed_or_unsafe_xml_is_refused(self):
        edit = {'kind': 'dependency', 'coordinates': 'org.apache.commons:commons-text', 'from': '1.9', 'to': '2'}
        cases = {
            'not well formed': POM.replace(b'</dependencies>\n\n    <build>', b'\n\n    <build>'),
            'truncated': POM[:400],
            'doctype': POM.replace(b'<project', b'<!DOCTYPE project [<!ENTITY x "1.9">]>\n<project', 1),
            'bom': b'\xef\xbb\xbf' + POM,
            'latin-1 declared': POM.replace(b'encoding="UTF-8"', b'encoding="ISO-8859-1"'),
            'not utf-8': POM.replace(b'villains', b'villa\xefns'),
            'cdata': POM.replace(b'<name>', b'<name>').replace(b'<!-- keep this comment -->',
                                                               b'<x><![CDATA[a]]></x>'),
            'processing instruction': POM.replace(b'<!-- keep this comment -->', b'<?x y?>'),
            'prefixed element': POM.replace(b'<!-- keep this comment -->', b'<m:x xmlns:m="u"/>'),
            'other root': POM.replace(b'<project ', b'<model ').replace(b'</project>', b'</model>'),
            'entity reference': POM.replace(b'<version>1.9</version>', b'<version>1.9&amp;</version>'),
            'too large': POM + b'<!--' + b'x' * mu.MAX_POM_BYTES + b'-->',
        }
        for label, raw in cases.items():
            with self.subTest(label):
                self.refused(raw, edit)

    def test_ambiguous_property_is_refused(self):
        revision = POM.replace(b'<version>1.0.0</version>', b'<version>${jackson.version}</version>', 1)
        parent = POM.replace(b'<modelVersion>4.0.0</modelVersion>',
                             b'<modelVersion>4.0.0</modelVersion><parent><groupId>p</groupId><artifactId>p</artifactId>'
                             b'<version>${jackson.version}</version></parent>')
        extension = POM.replace(b'</build>', b'<extensions><extension><groupId>e</groupId><artifactId>e</artifactId>'
                                             b'<version>${jackson.version}</version></extension></extensions></build>')
        attribute = POM.replace(b'<build>', b'<build x="${jackson.version}">')
        in_property = POM.replace(b'<!-- keep this comment -->', b'<other.version>${jackson.version}</other.version>')
        only_in_profile = POM.replace(b'<jackson.version>2.17.0</jackson.version>', b'').replace(
            b'</project>', b'<profiles><profile><id>x</id><properties><jackson.version>2.17.0</jackson.version>'
                           b'</properties></profile></profiles></project>')
        unread = POM.replace(b'<version>${jackson.version}</version>', b'<version>2.17.0</version>')
        edit = {'kind': 'property', 'property': 'jackson.version', 'from': '2.17.0', 'to': '2.17.1'}
        cases = {'the project version': revision, 'the parent version': parent, 'a build extension': extension,
                 'an attribute': attribute, 'another property': in_property, 'defined only in a profile':
                 only_in_profile, 'read nowhere': unread}
        for label, raw in cases.items():
            with self.subTest(label):
                self.refused(raw, edit)

    def test_property_read_by_a_dependency_and_a_plugin(self):
        raw = POM.replace(b'</plugins>', b'<plugin><artifactId>x</artifactId><version>${jackson.version}</version>'
                                         b'</plugin></plugins>')
        after = self.edit(raw, {'kind': 'property', 'property': 'jackson.version', 'from': '2.17.0', 'to': '2.17.1'})
        self.assertEqual(after, raw.replace(b'<jackson.version>2.17.0<', b'<jackson.version>2.17.1<'))

    def test_multiple_matching_dependencies_are_refused(self):
        commons = b'<groupId>org.apache.commons</groupId><artifactId>commons-text</artifactId>'
        anchor = b'<dependencies>\n        <dependency>\n          <groupId>io.quarkus.platform'
        managed_and_direct = POM.replace(anchor, b'<dependencies><dependency>' + commons + b'<version>1.9</version>'
                                         b'</dependency>' + anchor[len(b'<dependencies>'):])
        plugin_dependency = POM.replace(b'<artifactId>quarkus-maven-plugin</artifactId>',
                                        b'<artifactId>quarkus-maven-plugin</artifactId><dependencies><dependency>'
                                        + commons + b'<version>1.9</version></dependency></dependencies>')
        profile_managed = POM.replace(b'</project>', b'<profiles><profile><id>x</id><dependencyManagement>'
                                                     b'<dependencies><dependency>' + commons + b'<version>1.9</version>'
                                                     b'</dependency></dependencies></dependencyManagement></profile>'
                                                     b'</profiles></project>')
        classifier = POM.replace(b'</dependencies>\n\n    <build>',
                                 b'<dependency>' + commons + b'<version>1.9</version><classifier>tests</classifier>'
                                 b'</dependency></dependencies>\n\n    <build>')
        only_in_plugin = POM.replace(b'<artifactId>quarkus-maven-plugin</artifactId>',
                                     b'<artifactId>quarkus-maven-plugin</artifactId><dependencies><dependency>'
                                     b'<groupId>a</groupId><artifactId>b</artifactId><version>1</version></dependency>'
                                     b'</dependencies>')
        edit = {'kind': 'dependency', 'coordinates': 'org.apache.commons:commons-text', 'from': '1.9', 'to': '1.10.0'}
        cases = {'managed and direct': (managed_and_direct, edit), 'direct and in a plugin': (plugin_dependency, edit),
                 'direct and in a profile': (profile_managed, edit), 'another classifier': (classifier, edit),
                 'only in a plugin': (only_in_plugin, dict(edit, coordinates='a:b', **{'from': '1', 'to': '2'})),
                 'a BOM import': (POM, {'kind': 'dependency', 'coordinates': 'io.quarkus.platform:quarkus-bom',
                                        'from': '3.32.1', 'to': '3.33.5'})}
        for label, (raw, change) in cases.items():
            with self.subTest(label):
                self.refused(raw, change)

    def test_bom_ordering_refusals(self):
        bom = {'kind': 'bom-import', 'coordinates': 'io.opentelemetry:opentelemetry-bom', 'to': '1.67.0',
               'before': 'io.quarkus.platform:quarkus-bom'}
        quarkus_import = (b'<dependency><groupId>io.quarkus.platform</groupId><artifactId>quarkus-bom</artifactId>'
                          b'<version>3.32.1</version><type>pom</type><scope>import</scope></dependency>')
        twice = POM.replace(b'</dependencies>\n    </dependencyManagement>',
                            quarkus_import + b'</dependencies>\n    </dependencyManagement>')
        in_profile = POM.replace(b'</project>', b'<profiles><profile><id>x</id><dependencyManagement><dependencies>'
                                                b'<dependency><groupId>io.opentelemetry</groupId><artifactId>'
                                                b'opentelemetry-bom</artifactId><version>1.60.0</version><type>pom'
                                                b'</type><scope>import</scope></dependency></dependencies>'
                                                b'</dependencyManagement></profile></profiles></project>')
        same_line = POM.replace(b'<dependencies>\n        <dependency>\n          <groupId>io.quarkus.platform',
                                b'<dependencies><dependency>\n          <groupId>io.quarkus.platform')
        before_only_in_profile = POM.replace(b'<scope>import</scope>', b'<scope>compile</scope>', 1).replace(
            b'</project>', b'<profiles><profile><id>x</id><dependencyManagement><dependencies>' + quarkus_import
            + b'</dependencies></dependencyManagement></profile></profiles></project>')
        not_a_bom = dict(bom, before='com.google.guava:guava')
        platform = {'kind': 'platform', 'coordinates': 'io.quarkus.platform:quarkus-bom',
                    'property': 'quarkus.platform.version', 'from': '3.32.1', 'to': '3.33.5'}
        cases = {'before imported twice': (twice, bom), 'family BOM already in a profile': (in_profile, bom),
                 'first entry shares a line': (same_line, bom), 'before only in a profile':
                 (before_only_in_profile, bom), 'before not a BOM import': (POM, not_a_bom),
                 'platform imported twice': (twice, platform)}
        for label, (raw, change) in cases.items():
            with self.subTest(label):
                self.refused(raw, change)

    def test_bom_import_goes_ahead_of_every_managed_entry(self):
        raw = POM.replace(b'<dependencies>\n        <dependency>\n          <groupId>io.quarkus.platform',
                          b'<dependencies>\n        <!-- first -->\n        <dependency><groupId>x</groupId>'
                          b'<artifactId>y</artifactId><version>1</version></dependency>\n'
                          b'        <dependency>\n          <groupId>io.quarkus.platform')
        bom = {'kind': 'bom-import', 'coordinates': 'io.opentelemetry:opentelemetry-bom', 'to': '1.67.0',
               'before': 'io.quarkus.platform:quarkus-bom'}
        platform = {'kind': 'platform', 'coordinates': 'io.quarkus.platform:quarkus-bom',
                    'property': 'quarkus.platform.version', 'from': '3.32.1', 'to': '3.33.5'}
        after = self.edit(raw, bom, platform)
        project = mu.parse_pom(after)
        managed = mu._section(project, 'dependencyManagement', 'dependencies').named('dependency')
        self.assertEqual([mu._coordinates(after, n) for n in managed][:3],
                         ['io.opentelemetry:opentelemetry-bom', 'x:y', 'io.quarkus.platform:quarkus-bom'])
        self.assertIn(b'<!-- first -->\n        <dependency>\n          <groupId>io.opentelemetry</groupId>', after)
        self.assertIn(b'<quarkus.platform.version>3.33.5</quarkus.platform.version>', after)
        self.assertEqual(after.count(b'\n'), raw.count(b'\n') + 7)

    def test_refusals_carry_stable_codes(self):
        commons = {'kind': 'dependency', 'coordinates': 'org.apache.commons:commons-text', 'from': '1.9', 'to': '2'}
        literal_import = POM.replace(b'<version>${quarkus.platform.version}</version>\n          <type>',
                                     b'<version>3.32.1</version>\n          <type>')
        bom = {'kind': 'bom-import', 'coordinates': 'io.opentelemetry:opentelemetry-bom', 'to': '1.67.0',
               'before': 'io.quarkus.platform:quarkus-bom'}
        cases = {
            'transitive': (POM, {'kind': 'dependency', 'coordinates': 'a:b', 'from': '1', 'to': '2'}, 'not-declared'),
            'managed by a parent or BOM': (POM, {'kind': 'dependency', 'coordinates': 'io.quarkus:quarkus-rest',
                                                 'from': '1', 'to': '2'}, 'managed-elsewhere'),
            'version from a property': (POM, {'kind': 'dependency', 'coordinates': 'com.fasterxml.jackson.core:'
                                              'jackson-databind', 'from': '2.17.0', 'to': '2.17.1'},
                                        'version-from-property'),
            'from mismatch': (POM, dict(commons, **{'from': '1.8'}), 'from-mismatch'),
            'twice': (POM.replace(b'<version>1.9</version>', b'<version>1.9</version><version>1.9</version>'),
                      commons, 'ambiguous'),
            'interpolated coordinates': (POM.replace(b'<artifactId>quarkus-rest</artifactId>',
                                                     b'<artifactId>${x}</artifactId>'), commons, 'interpolated'),
            # A dependency edit cannot move a literal BOM import past the platform rules.
            'literal BOM import': (literal_import, {'kind': 'dependency', 'coordinates':
                                                    'io.quarkus.platform:quarkus-bom', 'from': '3.32.1',
                                                    'to': '3.33.5'}, 'wrong-kind'),
            # A character reference could hide a second declaration from the coordinate match.
            'character reference in a groupId': (
                POM.replace(b'</dependencies>\n\n    <build>',
                            b'<dependency><groupId>org&#46;apache.commons</groupId><artifactId>commons-text'
                            b'</artifactId><version>1.9</version></dependency></dependencies>\n\n    <build>'),
                commons, 'unsupported-markup'),
            'unknown property': (POM, {'kind': 'property', 'property': 'nope.version', 'from': '1', 'to': '2'},
                                 'unknown-property'),
            'property read elsewhere': (POM.replace(b'<artifactId>villains</artifactId>',
                                                    b'<artifactId>v-${jackson.version}</artifactId>'),
                                        {'kind': 'property', 'property': 'jackson.version', 'from': '2.17.0',
                                         'to': '2.17.1'}, 'foreign-reader'),
            'not imported': (POM, {'kind': 'platform', 'coordinates': 'a:b', 'from': '1', 'to': '2'}, 'not-imported'),
            'already declared': (POM, dict(bom, coordinates='com.google.guava:guava'), 'already-declared'),
            'layout': (POM.replace(b'<dependencies>\n        <dependency>\n          <groupId>io.quarkus.platform',
                                   b'<dependencies><dependency>\n          <groupId>io.quarkus.platform'),
                       bom, 'layout'),
            'malformed': (POM[:400], commons, 'malformed-pom'),
            'only in a profile': (
                POM.replace(b'</project>', b'<profiles><profile><id>x</id><dependencies><dependency><groupId>a'
                                           b'</groupId><artifactId>b</artifactId><version>1</version></dependency>'
                                           b'</dependencies></profile></profiles></project>'),
                {'kind': 'dependency', 'coordinates': 'a:b', 'from': '1', 'to': '2'}, 'outside-scope'),
        }
        for label, (raw, edit, code) in cases.items():
            with self.subTest(label):
                self.assertEqual(self.refusal(raw, edit), code)

    def test_the_edited_pom_is_checked_again(self):
        """A splice that does not re-read as the planned value refuses (check-failed)."""
        original = mu.EDITORS['dependency']

        def corrupting(raw, project, edit):
            return [(span, value + '<x/>') for span, value in original(raw, project, edit)]

        with mock.patch.dict(mu.EDITORS, {'dependency': corrupting}):
            self.assertEqual(self.refusal(POM, {'kind': 'dependency', 'coordinates': 'org.apache.commons:commons-text',
                                                'from': '1.9', 'to': '1.10.0'}), 'check-failed')

    def test_reserved_property_names_are_refused_in_the_plan(self):
        for name in ('version', 'groupId', 'Version', 'parent.version', 'build.directory', 'plugin.x', 'mojo.x',
                     'project.version', 'env.HOME', 'localRepository.x', 'basedir'):
            for edit in ({'kind': 'property', 'property': name, 'from': '1', 'to': '2'},
                         {'kind': 'platform', 'coordinates': 'a:b', 'property': name, 'from': '1', 'to': '2'}):
                with self.subTest(name=name, kind=edit['kind']), self.assertRaises(mu.MarkerError):
                    self.edit(POM, edit)

    def test_values_are_trimmed_as_maven_trims_them(self):
        """Java trim removes code points up to U+0020 only; a value left with U+00A0 or another space
        or control character is refused rather than read as Maven would not."""
        commons = {'kind': 'dependency', 'coordinates': 'org.apache.commons:commons-text', 'from': '1.9', 'to': '2'}
        tabs = POM.replace(b'<version>1.9</version>', b'<version>\t1.9\n </version>')
        self.assertEqual(self.edit(tabs, commons), tabs.replace(b'\t1.9\n', b'\t2\n'))
        for label, value in {'no-break space': '\u00a01.9\u00a0', 'ideographic space': '1.9\u3000',
                             'inner space': '1 .9', 'format character': '1.9\u200b'}.items():
            with self.subTest(label):
                raw = POM.replace(b'<version>1.9</version>', f'<version>{value}</version>'.encode())
                self.assertEqual(self.refusal(raw, commons), 'unsupported-markup')
        group = POM.replace(b'<groupId>io.quarkus</groupId>', '<groupId>io.quarkus\u00a0</groupId>'.encode())
        self.assertEqual(self.refusal(group, commons), 'unsupported-markup')

    def test_a_deeply_nested_pom_does_not_exhaust_recursion(self):
        depth = 5000
        raw = POM.replace(b'<artifactId>quarkus-maven-plugin</artifactId>',
                          b'<artifactId>quarkus-maven-plugin</artifactId><configuration>' + b'<a>' * depth
                          + b'</a>' * depth + b'</configuration>')
        commons = {'kind': 'dependency', 'coordinates': 'org.apache.commons:commons-text', 'from': '1.9',
                   'to': '1.10.0'}
        self.assertIn(b'<version>1.10.0</version>', self.edit(raw, commons))
        self.assertEqual(self.refusal(raw, dict(commons, coordinates='a:b')), 'not-declared')

    def test_property_readers_must_be_model_versions(self):
        edit = {'kind': 'property', 'property': 'jackson.version', 'from': '2.17.0', 'to': '2.17.1'}
        for label, nested in {'configuration dependency': b'<configuration><dependency><version>${jackson.version}'
                                                          b'</version></dependency></configuration>',
                              'configuration dependencies': b'<configuration><dependencies><dependency><version>'
                                                            b'${jackson.version}</version></dependency></dependencies>'
                                                            b'</configuration>',
                              'configuration plugin': b'<configuration><plugin><version>${jackson.version}</version>'
                                                      b'</plugin></configuration>'}.items():
            with self.subTest(label):
                raw = POM.replace(b'<artifactId>quarkus-maven-plugin</artifactId>',
                                  b'<artifactId>quarkus-maven-plugin</artifactId>' + nested)
                self.assertEqual(self.refusal(raw, edit), 'foreign-reader')
        profile = POM.replace(b'</project>', b'<profiles><profile><id>x</id><dependencies><dependency><groupId>a'
                                             b'</groupId><artifactId>b</artifactId><version>${jackson.version}'
                                             b'</version></dependency></dependencies></profile></profiles></project>')
        self.assertEqual(self.edit(profile, edit),
                         profile.replace(b'<jackson.version>2.17.0<', b'<jackson.version>2.17.1<'))

    def test_literal_platform_edit_to_the_version_a_plugin_already_has(self):
        raw = POM.replace(b'<version>${quarkus.platform.version}</version>\n          <type>',
                          b'<version>3.32.1</version>\n          <type>').replace(
            b'<version>${quarkus.platform.version}</version>\n            </plugin>',
            b'<version>3.33.5</version>\n            </plugin>')
        after = self.edit(raw, {'kind': 'platform', 'coordinates': 'io.quarkus.platform:quarkus-bom',
                                'from': '3.32.1', 'to': '3.33.5'})
        self.assertEqual(after, raw.replace(b'<version>3.32.1</version>\n          <type>',
                                            b'<version>3.33.5</version>\n          <type>'))

    def test_invalid_plan_is_refused_before_reading_the_pom(self):
        with self.assertRaises(mu.MarkerError):
            mu.apply_edits(b'not xml', plan({'kind': 'dependency', 'coordinates': 'a', 'from': '1', 'to': '2'}))

    def test_a_pom_without_a_trailing_newline_diffs_for_git_apply(self):
        raw = POM.rstrip(b'\n').replace(b'</project>', b'<!-- end --></project>')
        after = self.edit(raw, {'kind': 'dependency', 'coordinates': 'org.apache.commons:commons-text',
                                'from': '1.9', 'to': '1.10.0'})
        diff = mu.unified_diff(raw, after, 'pom.xml')
        with tempfile.TemporaryDirectory() as work:
            pathlib.Path(work, 'pom.xml').write_bytes(raw)
            subprocess.run(['git', 'init', '-q', work], check=True)
            applied = subprocess.run(['git', '-C', work, 'apply', '--check', '-'], input=diff, capture_output=True)
            self.assertEqual(applied.returncode, 0, applied.stderr)
            subprocess.run(['git', '-C', work, 'apply', '-'], input=diff, check=True)
            self.assertEqual(pathlib.Path(work, 'pom.xml').read_bytes(), after)


class RunTests(unittest.TestCase):
    def setUp(self):
        self.work = tempfile.TemporaryDirectory()
        self.addCleanup(self.work.cleanup)
        self.source = pathlib.Path(self.work.name, 'source')
        (self.source / 'rest-villains').mkdir(parents=True)
        (self.source / 'rest-villains' / 'pom.xml').write_bytes(POM)
        self.plan = plan({'kind': 'dependency', 'coordinates': 'org.apache.commons:commons-text',
                          'from': '1.9', 'to': '1.10.0'}, module='rest-villains')

    def test_run_writes_the_pom_diff_and_result(self):
        result, diff = mu.run(str(self.source), self.plan, write=True)
        self.assertTrue(result['applied'], result)
        self.assertEqual(result['manifest'], 'rest-villains/pom.xml')
        self.assertEqual(result['diffSHA256'], hashlib.sha256(diff).hexdigest())
        self.assertIn(b'+++ b/rest-villains/pom.xml', diff)
        self.assertIn(b'<version>1.10.0</version>', (self.source / 'rest-villains' / 'pom.xml').read_bytes())

    def test_run_without_write_leaves_the_pom(self):
        result, _ = mu.run(str(self.source), self.plan)
        self.assertTrue(result['applied'])
        self.assertEqual((self.source / 'rest-villains' / 'pom.xml').read_bytes(), POM)

    def test_refusal_changes_nothing_and_names_the_reason(self):
        bad = dict(self.plan, edits=[dict(self.plan['edits'][0], **{'from': '1.8'})])
        result, diff = mu.run(str(self.source), bad, write=True)
        self.assertFalse(result['applied'])
        self.assertIn('not 1.8', result['reason'])
        self.assertEqual(diff, b'')
        self.assertEqual((self.source / 'rest-villains' / 'pom.xml').read_bytes(), POM)

    def test_refusal_code_is_in_the_result(self):
        bad = dict(self.plan, edits=[dict(self.plan['edits'][0], coordinates='a:b')])
        result, _ = mu.run(str(self.source), bad, write=True)
        self.assertEqual((result['applied'], result['refusal']), (False, 'not-declared'))
        self.assertIn('transitive', result['reason'])
        result, _ = mu.run(str(self.source), self.plan)
        self.assertIsNone(result['refusal'])
        result, _ = mu.run(str(self.source), dict(self.plan, module='nope'))
        self.assertEqual(result['refusal'], 'unreadable')

    def test_line_separators_inside_xml_text_keep_the_diff_applicable(self):
        """U+2028, U+2029 and NEL are legal XML characters, not git line ends: the diff splits at
        LF only, so git apply accepts it."""
        pom = POM.replace(b'<version>1.9</version>   <!-- pinned -->',
                          '<version>1.9</version>   <!-- pinned\u2028here\u0085and\u2029there -->'.encode())
        (self.source / 'rest-villains' / 'pom.xml').write_bytes(pom)
        git = ['git', '-c', 'user.name=t', '-c', 'user.email=t@example.invalid']
        subprocess.run(git + ['init', '-q', str(self.source)], check=True)
        result, diff = mu.run(str(self.source), self.plan)
        self.assertTrue(result['applied'], result)
        self.assertNotIn(b'No newline at end of file', diff)
        self.assertEqual(sum(1 for line in diff.split(b'\n') if line.startswith((b'+<', b'+ '))), 1)
        patch = pathlib.Path(self.work.name, 'd.patch')
        patch.write_bytes(diff)
        subprocess.run(git + ['-C', str(self.source), 'apply', '--check', str(patch)], check=True)
        subprocess.run(git + ['-C', str(self.source), 'apply', str(patch)], check=True)
        self.assertEqual((self.source / 'rest-villains' / 'pom.xml').read_bytes(),
                         mu.apply_edits(pom, self.plan))

    def test_write_replaces_the_file_atomically_and_keeps_its_mode(self):
        path = self.source / 'rest-villains' / 'pom.xml'
        path.chmod(0o640)
        before = path.stat().st_ino
        result, _ = mu.run(str(self.source), self.plan, write=True)
        self.assertTrue(result['applied'], result)
        self.assertNotEqual(path.stat().st_ino, before)
        self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o640)
        self.assertEqual(sorted(p.name for p in path.parent.iterdir()), ['pom.xml'])

    def test_a_pom_swapped_after_the_read_is_not_written(self):
        path = self.source / 'rest-villains' / 'pom.xml'
        real = mu._read_pom

        def swapping(source, module):
            read = real(source, module)
            # Keep the read file alive under another name so its inode cannot be reused by the new one.
            path.rename(path.with_name('kept.xml'))
            path.write_bytes(POM)
            return read

        with mock.patch.object(mu, '_read_pom', swapping):
            result, _ = mu.run(str(self.source), self.plan, write=True)
        self.assertEqual((result['applied'], result['refusal']), (False, 'unsafe-path'))
        self.assertEqual(path.read_bytes(), POM)
        self.assertEqual(sorted(p.name for p in path.parent.iterdir()), ['kept.xml', 'pom.xml'])

    def test_a_fifo_is_refused_without_blocking(self):
        path = self.source / 'rest-villains' / 'pom.xml'
        path.unlink()
        os.mkfifo(path)
        result, _ = mu.run(str(self.source), self.plan)
        self.assertEqual((result['applied'], result['refusal']), (False, 'unsafe-path'))

    def test_an_oversized_marker_file_is_refused(self):
        line = mu.render_marker('rest-villains', self.plan['edits'])
        body = pathlib.Path(self.work.name, 'body.md')
        body.write_text(line + '\n' + 'x' * mu.MAX_BODY_BYTES + '\n' + line + '\n')
        script = str(pathlib.Path(mu.__file__))
        cli = subprocess.run([sys.executable, '-I', script, 'check', '--marker-file', str(body)],
                             capture_output=True, text=True, check=False)
        self.assertEqual(cli.returncode, 2)
        self.assertEqual(json.loads(cli.stderr)['refusal'], 'invalid-plan')
        body.write_text('x' * (mu.MAX_BODY_BYTES - len(line) - 2) + '\n' + line + '\n')
        self.assertEqual(body.stat().st_size, mu.MAX_BODY_BYTES)
        cli = subprocess.run([sys.executable, '-I', script, 'check', '--marker-file', str(body)],
                             capture_output=True, text=True, check=False)
        self.assertEqual(cli.returncode, 0, cli.stderr)

    def test_symbolic_links_are_not_followed(self):
        os.symlink(self.source / 'rest-villains', self.source / 'linked')
        result, _ = mu.run(str(self.source), dict(self.plan, module='linked'))
        self.assertEqual((result['applied'], result['refusal']), (False, 'unsafe-path'))
        (self.source / 'other').mkdir()
        os.symlink(self.source / 'rest-villains' / 'pom.xml', self.source / 'other' / 'pom.xml')
        result, _ = mu.run(str(self.source), dict(self.plan, module='other'))
        self.assertEqual((result['refusal'], result['reason']), ('unsafe-path', 'pom.xml is a symbolic link'))

    def test_cli_apply_and_check(self):
        body = pathlib.Path(self.work.name, 'body.md')
        body.write_text('Upgrade.\n\n' + mu.render_marker('rest-villains', self.plan['edits']) + '\n')
        script = str(pathlib.Path(mu.__file__))
        check = subprocess.run([sys.executable, '-I', script, 'check', '--marker-file', str(body)],
                               capture_output=True, text=True)
        self.assertEqual((check.returncode, json.loads(check.stdout)), (0, self.plan))
        out = pathlib.Path(self.work.name)
        applied = subprocess.run([sys.executable, '-I', script, 'apply', '--marker-file', str(body), '--source',
                                  str(self.source), '--write', '--diff', str(out / 'd.diff'), '--result',
                                  str(out / 'r.json')], capture_output=True, text=True)
        self.assertEqual(applied.returncode, 0, applied.stderr)
        self.assertTrue(json.loads((out / 'r.json').read_text())['applied'])
        self.assertTrue((out / 'd.diff').read_bytes().startswith(b'diff --git a/rest-villains/pom.xml'))
        again = subprocess.run([sys.executable, '-I', script, 'apply', '--plan', json.dumps(self.plan), '--source',
                                str(self.source)], capture_output=True, text=True)
        self.assertEqual(again.returncode, 1)
        self.assertIn('not 1.9', json.loads(again.stdout)['reason'])
        refused = subprocess.run([sys.executable, '-I', script, 'check', '--plan', '{"pipeline":1}'],
                                 capture_output=True, text=True)
        self.assertEqual(refused.returncode, 2)


if __name__ == '__main__':
    unittest.main()
