"""Golden tests of the project manifest generator (tools/install_init_manifest.py).

Each fixture is a small repository written to a temporary directory. The
proposals are compared with the golden manifests in
runtime/k8s/internal/project/testdata/initmanifest/, which the Go manifest
validator also parses (initmanifest_golden_test.go). Regenerate them with
AI_SDLC_UPDATE_GOLDEN=1 and review the diff.
"""
import contextlib
import io
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import install_init_manifest as init

GOLDEN = Path(__file__).resolve().parent.parent / 'runtime/k8s/internal/project/testdata/initmanifest'

POM = '''<?xml version="1.0" encoding="UTF-8"?>
<project xmlns="http://maven.apache.org/POM/4.0.0">
  <modelVersion>4.0.0</modelVersion>
  <groupId>org.example</groupId>
  <artifactId>%s</artifactId>
  <version>1.0.0</version>
  <packaging>%s</packaging>
  %s
  <dependencies>%s</dependencies>
</project>
'''


def pom(artifact, dependencies=(), modules=(), packaging='jar'):
    deps = ''.join('<dependency><groupId>%s</groupId><artifactId>%s</artifactId></dependency>' % tuple(d.split(':'))
                   for d in dependencies)
    mods = '<modules>%s</modules>' % ''.join('<module>%s</module>' % m for m in modules) if modules else ''
    return POM % (artifact, packaging, mods, deps)


QUARKUS = ['io.quarkus:quarkus-junit5', 'io.quarkus:quarkus-rest', 'io.quarkus:quarkus-opentelemetry']
WORKFLOW = 'name: ci\non: [pull_request]\njobs:\n  %s:\n    runs-on: ubuntu-latest\n%s    steps:\n      - run: true\n'

FIXTURES = {
    'maven-single': {
        'pom.xml': pom('calculator', ['org.junit.jupiter:junit-jupiter']),
        'src/main/java/org/example/Calculator.java': 'package org.example;\nclass Calculator {}\n',
        'src/test/java/org/example/CalculatorTest.java': 'package org.example;\nclass CalculatorTest {}\n',
        '.github/workflows/ci.yml': WORKFLOW % ('test', ''),
    },
    # Shaped like os-santiago/quarkus-super-heroes: an aggregator, a JDBC and a
    # reactive PostgreSQL service, a MongoDB/Kafka service and a UI without tests.
    'quarkus-super-heroes': {
        'pom.xml': pom('quarkus-super-heroes', modules=['rest-villains', 'rest-heroes', 'rest-fights',
                                                        'ui-super-heroes'], packaging='pom'),
        'rest-villains/pom.xml': pom('rest-villains', QUARKUS + ['io.quarkus:quarkus-jdbc-postgresql']),
        'rest-villains/src/main/resources/application.properties':
            'quarkus.datasource.db-kind=postgresql\n'
            '%prod.quarkus.datasource.jdbc.url=jdbc:postgresql://localhost:5432/villains_database\n'
            'quarkus.hibernate-orm.database.generation=drop-and-create\n',
        'rest-villains/src/main/resources/import.sql': 'INSERT INTO villain VALUES (1);\n',
        'rest-villains/src/main/java/io/quarkus/sample/villains/Villain.java': 'package io.quarkus.sample.villains;\n',
        'rest-villains/src/test/java/io/quarkus/sample/villains/VillainResourceTests.java': 'package x;\n',
        'rest-heroes/pom.xml': pom('rest-heroes', QUARKUS + ['io.quarkus:quarkus-reactive-pg-client',
                                                             'io.quarkus:quarkus-hibernate-reactive-panache']),
        'rest-heroes/src/main/resources/application.properties':
            '%prod.quarkus.datasource.reactive.url=postgresql://localhost:5432/heroes_database\n',
        'rest-heroes/src/main/java/io/quarkus/sample/heroes/Hero.java': 'package io.quarkus.sample.heroes;\n',
        'rest-heroes/src/test/java/io/quarkus/sample/heroes/HeroResourceTests.java': 'package x;\n',
        'rest-fights/pom.xml': pom('rest-fights', QUARKUS + ['io.quarkus:quarkus-mongodb-panache',
                                                             'io.quarkus:quarkus-messaging-kafka']),
        'rest-fights/src/main/java/io/quarkus/sample/fights/Fight.java': 'package io.quarkus.sample.fights;\n',
        'rest-fights/src/test/java/io/quarkus/sample/fights/FightResourceTests.java': 'package x;\n',
        'ui-super-heroes/pom.xml': pom('ui-super-heroes', QUARKUS),
        'ui-super-heroes/src/main/java/io/quarkus/sample/ui/Ui.java': 'package io.quarkus.sample.ui;\n',
        '.github/workflows/simple-build-test.yml': WORKFLOW % ('build-test', '    name: "build"\n'),
    },
    'gradle-spring': {
        'settings.gradle': "rootProject.name = 'orders'\ninclude 'app'\n",
        'gradlew': '#!/bin/sh\n',
        'app/build.gradle': "plugins { id 'org.springframework.boot' version '3.5.0' }\n"
                            "dependencies { runtimeOnly 'org.postgresql:postgresql'\n"
                            "  testImplementation 'org.springframework.boot:spring-boot-starter-test' }\n",
        'app/src/main/resources/application.properties': 'spring.datasource.url=jdbc:postgresql://db:5432/orders\n',
        'app/src/main/java/org/example/Orders.java': 'package org.example;\n',
        'app/src/test/java/org/example/OrdersTest.java': 'package org.example;\n',
        'docker-compose.yml': 'services:\n  db:\n    image: postgres:16\n  cache:\n    image: "redis:7"\n',
    },
    'npm': {
        'package.json': json.dumps({'name': 'widgets', 'scripts': {'test': 'jest'},
                                    'devDependencies': {'jest': '^30.0.0'}}),
        'package-lock.json': '{"lockfileVersion": 3}\n',
        'src/index.js': 'module.exports = {};\n',
        'test/index.test.js': "test('ok', () => {});\n",
        '.github/workflows/node.yml': WORKFLOW % ('unit', '    name: unit tests\n'),
    },
    'pnpm': {
        'package.json': json.dumps({'name': 'gadgets', 'scripts': {'test': 'vitest run'}}),
        'pnpm-lock.yaml': "lockfileVersion: '9.0'\n",
        'lib/index.ts': 'export {};\n',
    },
    'python': {
        'pyproject.toml': '[project]\nname = "tally"\n[project.optional-dependencies]\ntest = ["pytest"]\n',
        'tally/__init__.py': '',
        'tests/test_tally.py': 'import unittest\n',
    },
    'go': {
        'go.mod': 'module example.com/sample\n\ngo 1.26\n\nrequire golang.org/x/text v0.20.0\n',
        'main.go': 'package main\n',
        'main_test.go': 'package main\n',
        '.github/workflows/go.yml': 'name: go\non: [push, pull_request]\njobs:\n  lint:\n    runs-on: ubuntu-latest\n'
                                    '    steps:\n      - run: true\n  test:\n    name: Go tests\n'
                                    '    runs-on: ubuntu-latest\n    steps:\n      - run: true\n',
    },
}


def materialize(files, directory):
    root = Path(directory)
    for name, content in files.items():
        path = root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content)
    return root


class GoldenProposalTests(unittest.TestCase):
    def propose(self, fixture, **options):
        with tempfile.TemporaryDirectory() as directory:
            root = materialize(FIXTURES[fixture], directory)
            return init.propose_manifest('example/' + fixture, root, **options)

    def test_golden_proposals(self):
        for fixture in FIXTURES:
            with self.subTest(fixture=fixture):
                manifest, notes = self.propose(fixture)
                golden = GOLDEN / (fixture + '.project.json')
                text = json.dumps(manifest, indent=2) + '\n'
                if os.environ.get('AI_SDLC_UPDATE_GOLDEN') == '1':
                    golden.parent.mkdir(parents=True, exist_ok=True)
                    golden.write_text(text)
                self.assertEqual(text, golden.read_text())
                self.assertTrue(notes[0].startswith('merge.rulesetID is a placeholder'))

    def test_never_weakens_defaults(self):
        for fixture in FIXTURES:
            with self.subTest(fixture=fixture):
                manifest, _ = self.propose(fixture)
                v = manifest['verification']
                self.assertEqual(v['network'], 'none')
                self.assertIs(v['result']['exitCode'], True)
                self.assertEqual({k: manifest['merge'][k] for k in init.MERGE_FLOOR}, init.MERGE_FLOOR)
                self.assertTrue(set(init.HARNESS[self.ecosystem(v)]) <= set(v['harnessGlobs']))
                self.assertNotIn('**', manifest['publication']['allow'])
                for glob in manifest['publication']['allow']:
                    self.assertFalse(glob.startswith(('.github', '**/.github')), glob)

    @staticmethod
    def ecosystem(verification):
        return next(name for name, image in init.IMAGES.items() if image == verification['image'])

    def test_quarkus_services_replace_dev_services(self):
        manifest, notes = self.propose('quarkus-super-heroes')
        v = manifest['verification']
        self.assertEqual([(s['name'], s['port'], s['env']['POSTGRES_DB']) for s in v['services']],
                         [('villains-db', 5432, 'villains_database'), ('heroes-db', 5433, 'heroes_database')])
        self.assertEqual(v['services'][1]['args'], ['-p', '5433'])
        self.assertEqual(v['env']['QUARKUS_DEVSERVICES_ENABLED'], 'false')
        self.assertEqual(v['env']['QUARKUS_DATASOURCE_JDBC_URL'], 'jdbc:postgresql://localhost:5432/villains_database')
        self.assertEqual(v['env']['QUARKUS_DATASOURCE_REACTIVE_URL'], 'postgresql://localhost:5433/heroes_database')
        # One mvn -f per module (a reactor selection is refused with the cache);
        # the UI module has no tests and is not verified.
        script = v['command'][2]
        self.assertTrue(script.startswith("M='rest-villains rest-heroes rest-fights'; "))
        self.assertIn('-f "$m/pom.xml" test || s=1', script)
        self.assertNotIn('-pl', script.split())
        self.assertNotIn('ui-super-heroes', script)
        self.assertTrue(script.endswith('exit $s'))
        self.assertEqual(v['result']['junitPath'], 'ai-sdlc-junit.xml')
        self.assertIn('**/src/main/resources/import.sql', v['harnessGlobs'])
        self.assertEqual(manifest['merge']['required'], [{'context': 'build', 'appID': 15368}])
        self.assertTrue(any('MongoDB' in n for n in notes) and any('Kafka' in n for n in notes))

    def test_module_selection(self):
        manifest, _ = self.propose('quarkus-super-heroes', modules=['rest-villains'])
        self.assertEqual(manifest['verification']['testGlobs'], ['rest-villains/src/test/**'])
        self.assertEqual([s['name'] for s in manifest['verification']['services']], ['villains-db'])
        with self.assertRaisesRegex(ValueError, 'detected test-bearing modules: rest-villains, rest-heroes'):
            self.propose('quarkus-super-heroes', modules=['ui-super-heroes'])

    def test_check_and_ecosystem_overrides(self):
        manifest, notes = self.propose('npm', check='ci / unit')
        self.assertEqual(manifest['merge']['required'][0]['context'], 'ci / unit')
        manifest, notes = self.propose('pnpm')
        self.assertEqual(manifest['merge']['required'][0]['context'], 'test')
        self.assertTrue(any('No GitHub Actions job' in n for n in notes))
        self.assertTrue(any('pnpm is not in the pinned' in n for n in notes))
        with self.assertRaisesRegex(ValueError, 'Unknown ecosystem'):
            self.propose('npm', ecosystem='cargo')

    def test_refuses_references_and_empty_repositories(self):
        with tempfile.TemporaryDirectory() as directory:
            root = materialize(FIXTURES['go'], directory)
            with self.assertRaisesRegex(ValueError, 'built-in reference'):
                init.propose_manifest('os-santiago/homedir', root)
            with self.assertRaisesRegex(ValueError, 'OWNER/REPO'):
                init.propose_manifest('not a repository', root)
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaisesRegex(ValueError, 'No supported build tool'):
                init.propose_manifest('example/empty', directory)

    def test_symlinks_are_not_followed(self):
        with tempfile.TemporaryDirectory() as outside, tempfile.TemporaryDirectory() as directory:
            secret = Path(outside, 'application.properties')
            secret.write_text('spring.datasource.url=jdbc:postgresql://x:5432/leaked\n')
            root = materialize(FIXTURES['gradle-spring'], directory)
            target = root / 'app/src/main/resources/application.properties'
            target.unlink()
            target.symlink_to(secret)
            manifest, _ = init.propose_manifest('example/gradle-spring', root)
            self.assertNotIn('leaked', json.dumps(manifest))


class ReviewFindingTests(unittest.TestCase):
    """Edge cases found in review of #1115."""

    def propose(self, files, **options):
        with tempfile.TemporaryDirectory() as directory:
            return init.propose_manifest('example/edge', materialize(files, directory), **options)

    def test_linked_workflow_directory_is_not_read(self):
        with tempfile.TemporaryDirectory() as outside, tempfile.TemporaryDirectory() as directory:
            Path(outside, 'x.yml').write_text(WORKFLOW % ('outside-job', ''))
            root = materialize({'go.mod': 'module x\n', 'a_test.go': 'package x\n'}, directory)
            (root / '.github').mkdir()
            (root / '.github' / 'workflows').symlink_to(outside)
            manifest, _ = init.propose_manifest('example/edge', root)
            self.assertEqual(manifest['merge']['required'][0]['context'], 'test')

    def test_many_modules_fit_one_command_argument(self):
        files = {'pom.xml': pom('root', modules=list('abcdefgh'), packaging='pom')}
        for name in 'abcdefgh':
            files[name + '/pom.xml'] = pom(name)
            files[name + '/src/test/java/T.java'] = 'class T {}\n'
        manifest, _ = self.propose(files)
        self.assertLessEqual(len(manifest['verification']['command'][2].encode()), 1024)
        self.assertEqual(len(manifest['verification']['testGlobs']), 8)
        long = {'pom.xml': pom('root', modules=['module-with-a-rather-long-name-' + 'x' * 100 + '-%d' % i for i in range(8)],
                               packaging='pom')}
        for i in range(8):
            name = 'module-with-a-rather-long-name-' + 'x' * 100 + '-%d' % i
            long[name + '/pom.xml'] = pom('m%d' % i)
            long[name + '/src/test/java/T.java'] = 'class T {}\n'
        manifest, notes = self.propose(long)
        self.assertLessEqual(len(manifest['verification']['command'][2].encode()), 1024)
        self.assertTrue(any('fit one verification command' in n for n in notes))

    def test_modules_sharing_a_datasource_variable_are_not_mixed(self):
        files = {'settings.gradle': 'include ' + ', '.join("'m%d'" % i for i in range(3)) + '\n', 'gradlew': ''}
        for i in range(3):
            files['m%d/build.gradle' % i] = ("implementation 'org.springframework.boot:spring-boot-starter'\n"
                                             "runtimeOnly 'org.postgresql:postgresql'\n")
            files['m%d/src/test/java/T.java' % i] = 'class T {}\n'
        manifest, notes = self.propose(files)
        v = manifest['verification']
        self.assertEqual([s['name'] for s in v['services']], ['m0-db'])
        self.assertEqual(v['testGlobs'], ['m0/src/test/**'])
        self.assertIn(':m0:test', v['command'][2])
        self.assertNotIn(':m1:test', v['command'][2])
        self.assertTrue(any('m1 is not verified' in n and 'SPRING_DATASOURCE_URL' in n for n in notes))

    def test_commented_gradle_includes_are_ignored(self):
        files = {'settings.gradle': "include 'app'\n// include 'legacy'\n/* include 'old' */\n", 'gradlew': '',
                 'app/src/test/java/T.java': '', 'legacy/src/test/java/T.java': '', 'old/src/test/java/T.java': ''}
        manifest, _ = self.propose(files)
        self.assertEqual(manifest['verification']['testGlobs'], ['app/src/test/**'])

    def test_push_only_workflows_are_not_required(self):
        manifest, notes = self.propose({'go.mod': 'module x\n', 'a_test.go': '',
                                        '.github/workflows/release.yml': 'on:\n  push:\n    branches: [main]\n'
                                        'jobs:\n  build:\n    runs-on: x\n',
                                        '.github/workflows/pr.yml': 'on:\n  pull_request:\njobs:\n  lint:\n'
                                        '    runs-on: x\n'})
        self.assertEqual(manifest['merge']['required'][0]['context'], 'lint')
        manifest, notes = self.propose({'go.mod': 'module x\n', 'a_test.go': '',
                                        '.github/workflows/release.yml': 'on: [push]\njobs:\n  test:\n    runs-on: x\n'})
        self.assertTrue(any('runs on pull requests' in n for n in notes))

    def test_python_tests_outside_packages_are_flagged(self):
        _, notes = self.propose({'setup.py': '', 'tests/test_math.py': ''})
        self.assertTrue(any(n.startswith('WARNING: unittest discovery') and 'tests' in n for n in notes))
        _, notes = self.propose({'setup.py': '', 'tests/__init__.py': '', 'tests/test_math.py': ''})
        self.assertFalse(any(n.startswith('WARNING') for n in notes))

    def test_command_arguments_are_bounded_in_bytes(self):
        manifest, _ = self.propose({'go.mod': 'module x\n', 'a_test.go': ''})
        manifest['verification']['command'] = ['go', '\u00e1' * 600]
        with self.assertRaisesRegex(ValueError, 'verification.command'):
            init.validate_manifest(manifest)
        manifest['verification']['command'] = ['go', 'a' * 1024]
        init.validate_manifest(manifest)

    def test_a_failed_write_leaves_no_manifest_without_notes(self):
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory, 'x.project.json')
            manifest, notes = self.propose({'go.mod': 'module x\n', 'a_test.go': ''})
            real_replace = os.replace
            calls = []

            def failing_replace(source, target):
                calls.append(target)
                if len(calls) == 2:
                    raise OSError('disk full')
                return real_replace(source, target)

            with patch.object(init.os, 'replace', failing_replace), self.assertRaises(OSError):
                init.write_manifest(output, manifest, notes)
            self.assertFalse(output.exists())
            self.assertEqual([p.name for p in Path(directory).iterdir()], ['x.project.json.review.md'])

    def test_gradle_runs_only_selected_modules(self):
        files = {'settings.gradle': "include 'app', 'integration'\n", 'gradlew': '',
                 'app/build.gradle': '', 'app/src/test/java/T.java': '',
                 'integration/build.gradle': '', 'integration/src/test/java/T.java': ''}
        manifest, _ = self.propose(files, modules=['app'])
        script = manifest['verification']['command'][2]
        self.assertIn(':app:test', script)
        self.assertNotIn('integration', script)

    def test_explicit_root_module_is_kept(self):
        files = {'pom.xml': pom('root', modules=['app']), 'src/test/java/T.java': '',
                 'app/pom.xml': pom('app'), 'app/src/test/java/T.java': ''}
        manifest, _ = self.propose(files, modules=['.', 'app'])
        self.assertEqual(manifest['verification']['testGlobs'], ['src/test/**', 'app/src/test/**'])

    def test_go_workspace_leaves_module_mode_unset(self):
        manifest, notes = self.propose({'go.mod': 'module x\n', 'go.work': 'use .\n', 'a_test.go': ''})
        self.assertNotIn('GOFLAGS', manifest['verification']['env'])
        self.assertTrue(any('go.work' in n for n in notes))

    def test_python_test_globs_match_what_runs(self):
        manifest, notes = self.propose({'setup.py': '', 'pkg/math_test.py': '', 'pkg/test_x.py': ''})
        self.assertEqual(manifest['verification']['testGlobs'], ['**/test_*.py'])
        self.assertTrue(any('*_test.py' in n for n in notes))

    def test_check_context_is_bounded_in_bytes(self):
        with self.assertRaisesRegex(ValueError, 'merge.required'):
            self.propose({'go.mod': 'module x\n', 'a_test.go': ''}, check='\u00e1' * 65)

    def test_review_target_must_be_a_regular_file(self):
        with tempfile.TemporaryDirectory() as directory:
            root = materialize(FIXTURES['go'], Path(directory, 'repo'))
            output = Path(directory, 'x.project.json')
            Path(str(output) + '.review.md').mkdir()
            with self.assertRaisesRegex(ValueError, 'not a regular file'):
                init.init_manifest('example/x', path=root, output=output, force=True)
            self.assertFalse(output.exists())


class ValidationTests(unittest.TestCase):
    def manifest(self):
        with tempfile.TemporaryDirectory() as directory:
            return init.propose_manifest('example/go', materialize(FIXTURES['go'], directory))[0]

    def test_rejects_weakened_or_invalid_values(self):
        cases = [
            ('verification', 'network', 'host'),
            ('verification', 'image', 'docker.io/library/golang:1.26'),
            ('verification', 'testGlobs', ['src/[ab]/**']),
            ('verification', 'harnessGlobs', ['../outside']),
            ('verification', 'repeat', 0),
            ('merge', 'humanApprovals', 1),
            ('merge', 'strictChecks', False),
            ('publication', 'maxFileBytes', 10 ** 6),
        ]
        for section, key, value in cases:
            with self.subTest(key=key):
                manifest = self.manifest()
                manifest[section][key] = value
                with self.assertRaises(ValueError):
                    init.validate_manifest(manifest)
        manifest = self.manifest()
        manifest['verification']['env']['HOME'] = '/root'
        with self.assertRaisesRegex(ValueError, 'verification.env'):
            init.validate_manifest(manifest)
        manifest = self.manifest()
        manifest['verification']['command'] = ['go', 'test', '\u202e./...']
        with self.assertRaisesRegex(ValueError, 'verification.command'):
            init.validate_manifest(manifest)
        manifest = self.manifest()
        manifest['comment'] = 'REVIEW BEFORE USE'
        with self.assertRaisesRegex(ValueError, 'top-level'):
            init.validate_manifest(manifest)


class OutputTests(unittest.TestCase):
    def test_writes_manifest_and_review_notes_without_overwriting(self):
        with tempfile.TemporaryDirectory() as directory:
            root = materialize(FIXTURES['python'], Path(directory, 'repo'))
            output = Path(directory, 'out', 'tally.project.json')
            summary = init.init_manifest('Example/Tally', path=root, output=output)
            self.assertEqual(json.loads(output.read_text())['repository'], 'example/tally')
            review = Path(summary['review'])
            self.assertEqual(review.name, 'tally.project.json.review.md')
            self.assertTrue(review.read_text().startswith('# REVIEW BEFORE USE'))
            self.assertIn('pytest', review.read_text())
            with self.assertRaisesRegex(ValueError, 'Refusing to overwrite'):
                init.init_manifest('example/tally', path=root, output=output)
            init.init_manifest('example/tally', path=root, output=output, force=True)

    def test_cli_reports_review_on_stderr(self):
        with tempfile.TemporaryDirectory() as directory:
            root = materialize(FIXTURES['maven-single'], Path(directory, 'repo'))
            output = Path(directory, 'calc.project.json')
            stderr, stdout = io.StringIO(), io.StringIO()
            with contextlib.redirect_stderr(stderr), contextlib.redirect_stdout(stdout):
                self.assertEqual(init.main(['--repository', 'example/calc', '--path', str(root),
                                            '--output', str(output)]), 0)
            self.assertIn('REVIEW BEFORE USE', stderr.getvalue())
            # The notes themselves, read from the written review file.
            review = Path(str(output) + '.review.md').read_text()
            self.assertIn(review, stderr.getvalue())
            self.assertIn('merge.rulesetID is a placeholder', stderr.getvalue())
            self.assertEqual(json.loads(stdout.getvalue())['manifest'], str(output))

    def test_shallow_clone_without_path(self):
        calls = []

        def clone(command, **kwargs):
            calls.append((command, kwargs['env']['GIT_TERMINAL_PROMPT']))
            materialize(FIXTURES['go'], command[-1])

        with tempfile.TemporaryDirectory() as directory, patch.object(init.subprocess, 'run', clone):
            summary = init.init_manifest('example/sample', output=Path(directory, 'sample.project.json'))
        command, prompt = calls[0]
        self.assertEqual(prompt, '0')
        self.assertIn('--depth', command)
        self.assertEqual(command[-2], 'https://github.com/example/sample.git')
        self.assertEqual(summary['document']['verification']['command'], ['go', 'test', './...'])

    def test_quickstart_seam_writes_the_proposal(self):
        import install_quickstart
        self.assertIs(install_quickstart.seam('manifest'), init.write_proposal)
        with tempfile.TemporaryDirectory() as directory:
            root = materialize(FIXTURES['go'], Path(directory, 'repo'))
            stderr = io.StringIO()
            with contextlib.redirect_stderr(stderr):
                path = init.write_proposal('example/go', Path(directory, 'p.json'), path=root)
            self.assertEqual(json.loads(path.read_text())['repository'], 'example/go')
            self.assertIn('REVIEW BEFORE USE', stderr.getvalue())

    def test_quickstart_stops_after_generating_and_reuses_the_reviewed_pair(self):
        import install_quickstart
        with tempfile.TemporaryDirectory() as directory:
            workdir = Path(directory)
            calls = []

            def proposal(repository, output, force=False):
                calls.append(force)
                output.write_text('{}')
                output.with_name(output.name + '.review.md').write_text('# REVIEW BEFORE USE')
                return output

            answers = {'profile': 'maintenance', 'repository': 'example/x', 'generateManifest': True,
                       'images': str(workdir / 'images.lock.json')}
            with patch.object(install_quickstart, 'seam', return_value=proposal):
                with self.assertRaisesRegex(ValueError, 'REVIEW BEFORE USE'):
                    install_quickstart.materialize(dict(answers), workdir)
                files = install_quickstart.materialize(dict(answers), workdir)
                self.assertEqual(files['projectManifest'], workdir / 'project-manifest.proposed.json')
                self.assertEqual(calls, [True])
                # A manifest without its notes is not a complete proposal.
                (workdir / 'project-manifest.proposed.json.review.md').unlink()
                with self.assertRaisesRegex(ValueError, 'REVIEW BEFORE USE'):
                    install_quickstart.materialize(dict(answers), workdir)

    def test_installer_dispatches_init_manifest(self):
        import install
        with patch.object(init, 'main', return_value=0) as delegated:
            self.assertEqual(install.main(['init-manifest', '--repository', 'example/x']), 0)
        delegated.assert_called_once_with(['--repository', 'example/x'])


if __name__ == '__main__':
    unittest.main()
