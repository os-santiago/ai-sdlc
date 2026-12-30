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
import random
import re
import shlex
import shutil
import subprocess
from pathlib import Path
import tempfile
import time
import unittest
from unittest.mock import patch

import install_init_manifest as init

try:
    import yaml
except ImportError:
    yaml = None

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
    # No pytest anywhere: the stdlib runner, which writes no JUnit report.
    'python-unittest': {
        'pyproject.toml': '[project]\nname = "tally"\n',
        'tally/__init__.py': '',
        'tests/__init__.py': '',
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
    # Shaped like spring-projects/spring-petclinic (bring-your-own-repository trial): Maven and Gradle
    # builds, H2 by default and PostgreSQL/MySQL only in profile files,
    # Docker-gated Testcontainers tests, a path-filtered deployment workflow
    # and matrix build jobs whose check is "build (17)".
    'spring-petclinic': {
        'pom.xml': pom('spring-petclinic', ['org.springframework.boot:spring-boot-starter-data-jpa',
                                            'com.h2database:h2', 'org.postgresql:postgresql',
                                            'org.springframework.boot:spring-boot-testcontainers',
                                            'org.springframework.boot:spring-boot-docker-compose']),
        'build.gradle': "plugins { id 'org.springframework.boot' version '4.2.0' }\n",
        'settings.gradle': "rootProject.name = 'spring-petclinic'\n",
        'gradlew': '#!/bin/sh\n',
        'mvnw': '#!/bin/sh\n',
        'src/main/resources/application.properties': 'database=h2\n'
                                                     'spring.sql.init.schema-locations=classpath*:db/${database}/schema.sql\n',
        'src/main/resources/application-postgres.properties':
            'spring.datasource.url=${POSTGRES_URL:jdbc:postgresql://localhost/petclinic}\n',
        'src/main/java/org/springframework/samples/petclinic/PetClinicApplication.java': 'package x;\n',
        # As in spring-petclinic: both container tests skip themselves without Docker.
        'src/test/java/org/springframework/samples/petclinic/PostgresIntegrationTests.java':
            'package x;\nimport org.testcontainers.DockerClientFactory;\nclass PostgresIntegrationTests {\n'
            '  @BeforeAll static void available() { assumeTrue(DockerClientFactory.instance().isDockerAvailable()); }\n'
            '  @Test void findAll() {}\n}\n',
        'src/test/java/org/springframework/samples/petclinic/MySqlIntegrationTests.java':
            'package x;\n@Testcontainers(disabledWithoutDocker = true)\nclass MySqlIntegrationTests {\n'
            '  @Container static MySQLContainer<?> container = new MySQLContainer<>("mysql:9");\n  @Test void findAll() {}\n}\n',
        'docker-compose.yml': 'services:\n  mysql:\n    image: mysql:9.5\n  postgres:\n    image: postgres:18.1\n',
        '.github/workflows/deploy-and-test-cluster.yml':
            'name: Deploy and Test Cluster\non:\n  push:\n    branches: [main]\n    paths:\n      - k8s/**\n'
            '  pull_request:\n    branches: [main]\n    paths:\n      - k8s/**\njobs:\n  deploy-and-test-cluster:\n'
            '    runs-on: ubuntu-latest\n    steps:\n      - run: kubectl apply -f k8s/\n',
        '.github/workflows/gradle-build.yml':
            "name: Java CI with Gradle\non:\n  pull_request:\n    branches: [ main ]\njobs:\n  build:\n"
            "    runs-on: ubuntu-latest\n    strategy:\n      matrix:\n        java: [ '17' ]\n    steps:\n"
            "      - uses: actions/setup-java@v5\n        with:\n          java-version: ${{matrix.java}}\n"
            "      - name: Build with Gradle\n        run: ./gradlew build\n",
        '.github/workflows/maven-build.yml':
            "name: Java CI with Maven\non:\n  pull_request:\n    branches: [ main ]\njobs:\n  build:\n"
            "    runs-on: ubuntu-latest\n    strategy:\n      matrix:\n        java: [ '17' ]\n    steps:\n"
            "      - uses: actions/setup-java@v5\n        with:\n          java-version: ${{matrix.java}}\n"
            "      - name: Build with Maven\n        run: ./mvnw -B verify\n",
    },
    # Docker-dependent tests (#1303): an integration test that starts its own
    # container (excluded by name), a unit test that does (a failing
    # placeholder) and a plain module.
    'maven-testcontainers': {
        'pom.xml': pom('shop', modules=['orders', 'billing', 'catalog'], packaging='pom'),
        'orders/pom.xml': pom('orders', ['org.junit.jupiter:junit-jupiter', 'org.testcontainers:postgresql']),
        'orders/src/main/java/shop/orders/Order.java': 'package shop.orders;\n',
        'orders/src/test/java/shop/orders/OrderTest.java': 'package shop.orders;\nclass OrderTest { @Test void a() {} }\n',
        'orders/src/test/java/shop/orders/OrderRepositoryIT.java':
            'package shop.orders;\nimport org.testcontainers.containers.PostgreSQLContainer;\n'
            'class OrderRepositoryIT { @Test void b() {} }\n',
        'billing/pom.xml': pom('billing', ['org.junit.jupiter:junit-jupiter', 'org.testcontainers:kafka']),
        'billing/src/main/java/shop/billing/Invoice.java': 'package shop.billing;\n',
        'billing/src/test/java/shop/billing/InvoiceTest.java':
            'package shop.billing;\n@Testcontainers\nclass InvoiceTest { @Container static KafkaContainer k; }\n',
        'catalog/pom.xml': pom('catalog', ['org.junit.jupiter:junit-jupiter']),
        'catalog/src/main/java/shop/catalog/Item.java': 'package shop.catalog;\n',
        'catalog/src/test/java/shop/catalog/ItemTest.java': 'package shop.catalog;\nclass ItemTest {}\n',
        '.github/workflows/ci.yml': 'name: ci\non: [pull_request]\njobs:\n  build:\n    runs-on: ubuntu-latest\n'
                                    '    steps:\n      - run: ./mvnw -B verify\n',
    },
    # Shaped like kentcdodds/cross-env (bring-your-own-repository trial): npm and Vitest, a lockfile
    # whose entries lack resolved/integrity, and a matrix job with a name.
    'npm-vitest': {
        'package.json': json.dumps({'name': 'cross-env', 'scripts': {'test': 'vitest', 'lint': 'eslint .',
                                                                     'typecheck': 'tsc --noEmit'},
                                    'devDependencies': {'vitest': '^3.2.4', 'typescript': '^5.8.3'}}),
        'package-lock.json': json.dumps({'lockfileVersion': 3, 'packages': {
            '': {'name': 'cross-env'},
            'node_modules/vitest': {'version': '3.2.4', 'resolved': 'https://registry.npmjs.org/vitest/-/vitest-3.2.4.tgz',
                                    'integrity': 'sha512-x'},
            'node_modules/word-wrap': {'version': '1.2.5', 'dev': True}}}),
        'vitest.config.ts': 'export default {}\n',
        'src/index.ts': 'export {};\n',
        'src/__tests__/index.test.ts': "test('ok', () => {});\n",
        '.github/workflows/validate.yml':
            'name: Validate\non:\n  pull_request:\n    branches: [main]\njobs:\n  build:\n'
            '    name: Build and Validate\n    runs-on: ubuntu-latest\n    strategy:\n      matrix:\n'
            '        node-version: [lts/-1, lts/*, latest]\n    steps:\n      - uses: actions/setup-node@v6\n'
            '        with:\n          node-version: ${{ matrix.node-version }}\n      - name: Install\n'
            '        run: npm ci\n      - run: npm run typecheck\n      - run: npm run lint\n'
            '      - run: npm run test:coverage\n'
            '  e2e:\n    name: E2E Tests\n    runs-on: ${{ matrix.os }}\n    strategy:\n      matrix:\n'
            '        os:\n          - ubuntu-latest\n          - windows-latest\n    steps:\n'
            '      - run: |\n          npm ci\n          node e2e/test.js\n',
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
        self.assertIn('-f "$m/pom.xml" verify || s=1', script)
        self.assertIn('for f in "$m"/target/surefire-reports/TEST-*.xml "$m"/target/failsafe-reports/TEST-*.xml; do', script)
        self.assertTrue(any('mvn verify' in n for n in notes))
        self.assertNotIn('-pl', script.split())
        self.assertNotIn('ui-super-heroes', script)
        self.assertTrue(script.endswith('exit $s'))
        self.assertEqual(v['result']['junitPath'], 'ai-sdlc-junit.xml')
        self.assertIn('**/src/main/resources/import.sql', v['harnessGlobs'])
        self.assertEqual(manifest['merge']['required'], [{'context': 'build', 'appID': 15368}])
        self.assertTrue(any('MongoDB' in n for n in notes) and any('Kafka' in n for n in notes))
        # #1303 item 7: the memory default comes with how to size it.
        self.assertEqual(v['memory'], '3Gi')
        self.assertTrue(any(n.startswith('verification.memory is 3Gi') and 'about 80% use' in n
                            and 'verification-out-of-memory' in n for n in notes))

    def test_the_services_budget_mirrors_the_run_deadline(self):
        # #1740: the runner's marker wait is 240 s, so a run's fixed overhead
        # is 600 s (pulls 300 + ready 240 + margin 60), as in Go's
        # project.RunOverheadSeconds.
        manifest, _ = self.propose('quarkus-super-heroes')
        v = manifest['verification']
        v.pop('analysis', None)
        v['repeat'], v['timeoutSeconds'] = 2, 540
        for s in v['services']:
            s['readySeconds'] = 120
        init.validate_manifest(manifest)  # 600 + 120 + 1080 = 1800
        v['services'][0]['readySeconds'] = 121
        with self.assertRaisesRegex(ValueError, '1800 s verification budget'):
            init.validate_manifest(manifest)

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
            files['m%d/src/main/resources/application.properties' % i] = \
                'spring.datasource.url=jdbc:postgresql://db:5432/m%d\n' % i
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
        # A detected name over 128 bytes is not cut (a cut name would never be
        # reported): the job id stands in, flagged for replacement.
        manifest, _ = self.propose({'go.mod': 'module x\n', 'a_test.go': '',
                                    '.github/workflows/ci.yml': 'on: [pull_request]\njobs:\n  test:\n'
                                    '    name: ' + '\U0001f528' * 40 + '\n'})
        self.assertEqual(manifest['merge']['required'][0]['context'], 'test')

    def test_review_target_must_be_a_regular_file(self):
        with tempfile.TemporaryDirectory() as directory:
            root = materialize(FIXTURES['go'], Path(directory, 'repo'))
            output = Path(directory, 'x.project.json')
            Path(str(output) + '.review.md').mkdir()
            with self.assertRaisesRegex(ValueError, 'not a regular file'):
                init.init_manifest('example/x', path=root, output=output, force=True)
            self.assertFalse(output.exists())


READINESS_FIXTURES = Path(__file__).resolve().parent.parent / \
    'runtime/k8s/components/admission-controller/internal/admission/testdata/readiness'
NORMALIZED_GO = Path(__file__).resolve().parent.parent / 'runtime/k8s/internal/normalizedevent/normalizedevent.go'


def render_issue(form, answers):
    """The issue body GitHub renders from an issue form: one `### <label>`
    heading per field, in order, with the answer or `_No response_`."""
    parts = []
    for element in form['body']:
        if element['type'] == 'markdown':
            continue
        answer = answers.get(element['id'], '').strip()
        parts.append('### %s\n\n%s' % (element['attributes']['label'], answer or '_No response_'))
    return '\n\n'.join(parts) + '\n'


class IssueFormTests(unittest.TestCase):
    """#1340: init-manifest proposes the target repository's issue form; the
    operator commits it, the tool never writes to the repository."""

    def form(self, modules=()):
        import yaml
        return yaml.safe_load(init.issue_form('example/shop', modules))

    def test_form_is_a_github_issue_form_without_labels(self):
        form = self.form()
        self.assertEqual(set(form), {'name', 'description', 'body'})
        self.assertNotIn('labels', form)
        fields = [e for e in form['body'] if e['type'] != 'markdown']
        self.assertEqual([(e['type'], e['id'], e['attributes']['label'], e['validations']['required']) for e in fields], [
            ('input', 'module', 'Module or component', True),
            ('textarea', 'current', 'Current behaviour', False),
            ('textarea', 'expected', 'Expected behaviour', True),
            ('textarea', 'acceptance', 'Acceptance criteria', True),
            ('textarea', 'examples', 'Example inputs and outputs', False),
            ('textarea', 'out-of-scope', 'Out of scope', False),
        ])
        for element in fields:
            self.assertRegex(element['id'], r'^[a-z][a-z-]*$')
            self.assertTrue(element['attributes']['description'])
        self.assertIn('`- `', fields[3]['attributes']['description'])
        self.assertIn('trigger label', form['body'][0]['attributes']['value'])

    def test_rendered_issue_has_the_headings_admission_reads(self):
        import re
        canonical = re.compile(re.search(r'var canonicalHeading = regexp\.MustCompile\(`([^`]*)`\)',
                                         NORMALIZED_GO.read_text()).group(1))
        title, expected = (READINESS_FIXTURES / 'issue-form.md').read_text().split('\n\n', 1)
        self.assertTrue(title)
        # The same answers as the Go admission fixture, which admission accepts
        # with no code and no advisory (readiness_test.go, "issue-form").
        sections = dict(re.findall(r'^### (.+?)\n\n(.*?)(?=\n\n### |\n\Z)', expected, re.S | re.M))
        form = self.form()
        answers = {e['id']: sections[e['attributes']['label']] for e in form['body'] if e['type'] != 'markdown'}
        answers['out-of-scope'] = ''
        rendered = render_issue(form, answers)
        self.assertEqual(rendered, expected)
        self.assertEqual(len(canonical.findall(rendered)), 1)
        self.assertIn('### Module or component\n\nrest-villains', rendered)

    def test_detected_modules_only_fill_the_placeholder(self):
        placeholder = self.form(['rest-heroes', '.', 'bad name', 'rest-villains'])['body'][1]['attributes']['placeholder']
        self.assertEqual(placeholder, 'for example: rest-heroes, rest-villains')
        self.assertIn('for example:', self.form()['body'][1]['attributes']['placeholder'])
        # Repository text can never break out of a YAML scalar.
        self.assertEqual(self.form(['a"b', 'x\ny'])['body'][1]['attributes']['placeholder'],
                         self.form()['body'][1]['attributes']['placeholder'])

    def test_init_manifest_writes_the_form_beside_the_manifest_only(self):
        with tempfile.TemporaryDirectory() as directory:
            root = materialize(FIXTURES['quarkus-super-heroes'], Path(directory, 'repo'))
            before = sorted(str(p.relative_to(root)) for p in root.rglob('*'))
            output = Path(directory, 'out', 'qsh.project.json')
            summary = init.init_manifest('example/qsh', path=root, output=output)
            form = Path(summary['issueForm'])
            self.assertEqual(form, Path(directory, 'out', 'qsh.project.json.issue-form.yml'))
            self.assertIn('rest-villains', form.read_text())
            self.assertEqual(sorted(str(p.relative_to(root)) for p in root.rglob('*')), before)
            instructions = '\n'.join(summary['issueFormInstructions'])
            self.assertIn('.github/ISSUE_TEMPLATE/ai-sdlc.yml', instructions)
            self.assertIn(str(root / '.github/ISSUE_TEMPLATE/ai-sdlc.yml'), instructions)
            # Git runs in the target checkout, wherever the operator is.
            self.assertIn('git -C %s add .github/ISSUE_TEMPLATE/ai-sdlc.yml && git -C %s commit' % (root, root), instructions)
            # An existing form is never replaced without --force, and the
            # refusal comes before the manifest is written again.
            output.unlink()
            with self.assertRaisesRegex(ValueError, 'Refusing to overwrite .*issue-form.yml'):
                init.init_manifest('example/qsh', path=root, output=output)
            self.assertFalse(output.exists())
            init.init_manifest('example/qsh', path=root, output=output, force=True)
            # Quickstart regenerating a lost manifest keeps an edited form (N5).
            form.write_text('# edited\n')
            output.unlink()
            Path(str(output) + '.review.md').unlink()
            summary = init.init_manifest('example/qsh', path=root, output=output, keep_existing_form=True)
            self.assertEqual(form.read_text(), '# edited\n')
            self.assertTrue(output.is_file())
            self.assertEqual(summary['issueForm'], str(form))

    def test_no_manifest_is_published_without_its_form(self):
        # A manifest on disk is reused by quickstart without a new review
        # stop, so it is published only after the form is written, and a form
        # this run created is removed when the manifest cannot be written.
        from unittest import mock
        with tempfile.TemporaryDirectory() as directory:
            root = materialize(FIXTURES['maven-single'], Path(directory, 'repo'))
            output = Path(directory, 'calc.project.json')
            form = Path(str(output) + '.issue-form.yml')
            with mock.patch.object(init, 'write_issue_form', side_effect=OSError('No space left on device')):
                with self.assertRaises(OSError):
                    init.init_manifest('example/calc', path=root, output=output)
            self.assertFalse(output.exists())
            self.assertFalse(Path(str(output) + '.review.md').exists())
            with mock.patch.object(init, 'write_manifest', side_effect=OSError('No space left on device')):
                with self.assertRaises(OSError):
                    init.init_manifest('example/calc', path=root, output=output)
            self.assertFalse(form.exists())
            self.assertFalse(output.exists())
            # An existing manifest is refused before the form is written.
            output.write_text('{}')
            with self.assertRaisesRegex(ValueError, 'Refusing to overwrite .*calc.project.json;'):
                init.init_manifest('example/calc', path=root, output=output)
            self.assertFalse(form.exists())
            output.unlink()
            init.init_manifest('example/calc', path=root, output=output)
            self.assertTrue(form.is_file() and output.is_file())

    def test_repository_is_validated_before_any_path_is_built(self):
        for repository in ('norepo', 'a/b\nname: x', '../x/y'):
            with self.assertRaisesRegex(ValueError, 'OWNER/REPO'):
                init.init_manifest(repository, path='.', output=None)
            with self.assertRaisesRegex(ValueError, 'OWNER/REPO'):
                init.issue_form(repository)

    def test_cli_prints_instructions_and_can_skip_the_form(self):
        with tempfile.TemporaryDirectory() as directory:
            root = materialize(FIXTURES['maven-single'], Path(directory, 'repo'))
            output = Path(directory, 'calc.project.json')
            stderr, stdout = io.StringIO(), io.StringIO()
            with contextlib.redirect_stderr(stderr), contextlib.redirect_stdout(stdout):
                self.assertEqual(init.main(['--repository', 'example/calc', '--path', str(root), '--output', str(output)]), 0)
            self.assertEqual(json.loads(stdout.getvalue())['issueForm'], str(output) + '.issue-form.yml')
            self.assertIn('Issue form: ', stderr.getvalue())
            other = Path(directory, 'other.project.json')
            stderr, stdout = io.StringIO(), io.StringIO()
            with contextlib.redirect_stderr(stderr), contextlib.redirect_stdout(stdout):
                self.assertEqual(init.main(['--repository', 'example/calc', '--path', str(root), '--output', str(other),
                                            '--no-issue-form']), 0)
            self.assertNotIn('issueForm', json.loads(stdout.getvalue()))
            self.assertFalse(Path(str(other) + '.issue-form.yml').exists())
            self.assertNotIn('Issue form: ', stderr.getvalue())


class CiParityTests(unittest.TestCase):
    """Bring-your-own-repository trial (2026-12-15): the proposal must require the checks CI really reports
    and state what the required job runs, so verification can match it."""

    def propose(self, files, **options):
        with tempfile.TemporaryDirectory() as directory:
            return init.propose_manifest('example/edge', materialize(files, directory), **options)

    def jobs(self, workflow):
        with tempfile.TemporaryDirectory() as directory:
            return init._workflow_jobs(materialize({'.github/workflows/ci.yml': workflow}, directory))

    def test_matrix_jobs_report_one_check_per_combination(self):
        head = 'on: [pull_request]\njobs:\n  test:\n'
        cases = {
            # No name: "<id> (<values>)", in axis order.
            "    strategy:\n      matrix:\n        java: [ '17', 21 ]\n        os: [linux]\n":
                ['test (17, linux)', 'test (21, linux)'],
            # A static name keeps the values suffix; block lists work too.
            '    name: Unit\n    strategy:\n      matrix:\n        node:\n          - 20\n          - "22"\n':
                ['Unit (20)', 'Unit (22)'],
            # A name that uses the matrix is expanded instead.
            '    name: Node.js ${{ matrix.node-version }}\n    strategy:\n      matrix:\n'
            '        node-version:\n          - 22\n          - latest\n': ['Node.js 22', 'Node.js latest'],
        }
        for body, contexts in cases.items():
            with self.subTest(body=body):
                [job] = self.jobs(head + body + '    steps:\n      - run: true\n')
                self.assertEqual((job['contexts'], job['matrix']), (contexts, 'expanded'))

    def test_matrices_that_cannot_be_expanded_are_flagged(self):
        head = 'on: [pull_request]\njobs:\n  test:\n    strategy:\n      matrix:\n'
        for body in ('        node: [20]\n        include:\n          - node: 22\n',
                     '        node: ${{ fromJSON(needs.setup.outputs.versions) }}\n',
                     '        node: [' + ', '.join(str(n) for n in range(17)) + ']\n'):
            with self.subTest(body=body):
                [job] = self.jobs(head + body)
                self.assertEqual((job['contexts'], job['matrix']), (['test'], 'unresolved'))
        manifest, notes = self.propose({'go.mod': 'module x\n', 'a_test.go': '',
                                        '.github/workflows/ci.yml': head + '        go: [1]\n        exclude:\n'
                                        '          - go: 1\n    steps:\n      - run: go test ./...\n'})
        self.assertEqual(manifest['merge']['required'][0]['context'], 'test')
        self.assertTrue(any(n.startswith('WARNING: the check names of the CI job test (ci.yml) cannot be derived')
                            and 'include/exclude' in n for n in notes))

    def test_path_filtered_workflows_are_not_required(self):
        filtered = ('on:\n  pull_request:\n    paths:\n      - docs/**\njobs:\n  test:\n    steps:\n'
                    '      - run: go test ./...\n')
        manifest, notes = self.propose({'go.mod': 'module x\n', 'a_test.go': '',
                                        '.github/workflows/a-docs.yml': filtered,
                                        '.github/workflows/b.yml': 'on: [pull_request]\njobs:\n  lint:\n'
                                        '    steps:\n      - run: true\n'})
        self.assertEqual(manifest['merge']['required'][0]['context'], 'lint')
        self.assertTrue(any('a-docs.yml do not report on every pull request into main (a paths filter)' in n
                            for n in notes))
        # paths under push only do not filter pull requests.
        [job] = self.jobs('on:\n  push:\n    paths: [src/**]\n  pull_request:\n    branches: [main]\njobs:\n'
                          '  test:\n    steps:\n      - run: true\n')
        self.assertFalse(job['filtered'])
        # With nothing else, the filtered job is proposed with a warning.
        manifest, notes = self.propose({'go.mod': 'module x\n', 'a_test.go': '', '.github/workflows/a.yml': filtered})
        self.assertEqual(manifest['merge']['required'][0]['context'], 'test')
        self.assertTrue(any('no other pull request job was found' in n for n in notes))

    def test_the_job_that_runs_the_tests_is_required_and_described(self):
        manifest, notes = GoldenProposalTests().propose('spring-petclinic')
        self.assertEqual(manifest['merge']['required'], [{'context': 'build (17)', 'appID': 15368}])
        self.assertTrue(any('build (maven-build.yml) runs: `./mvnw -B verify`' in n for n in notes))
        self.assertTrue(any(n.startswith('CI sets up java 17; the proposed image provides JDK 25') for n in notes))
        manifest, notes = GoldenProposalTests().propose('npm-vitest')
        self.assertEqual([c['context'] for c in manifest['merge']['required']],
                         ['Build and Validate (lts/-1)', 'Build and Validate (lts/*)', 'Build and Validate (latest)'])
        self.assertTrue(any('`npm run typecheck`; `npm run lint`; `npm run test:coverage`' in n
                            and 'verification.analysis' in n for n in notes))
        self.assertTrue(any('is a matrix' in n for n in notes))

    def test_block_run_steps_are_listed(self):
        [_, e2e] = self.jobs(FIXTURES['npm-vitest']['.github/workflows/validate.yml'])
        self.assertEqual(e2e['runs'], ['npm ci', 'node e2e/test.js'])
        self.assertEqual(e2e['contexts'], ['E2E Tests (ubuntu-latest)', 'E2E Tests (windows-latest)'])

    def test_workflow_text_in_the_notes_has_no_control_characters(self):
        manifest, notes = self.propose({'go.mod': 'module x\n', 'a_test.go': '',
                                        '.github/workflows/ci.yml': 'on: [pull_request]\njobs:\n  test:\n'
                                        '    name: "unit\u202e"\n    steps:\n'
                                        '      - run: go test ./... \x1b[2J`rm`\n'})
        # The name is not altered into one GitHub never reports: flagged instead.
        self.assertEqual(manifest['merge']['required'][0]['context'], 'test')
        self.assertTrue(any('has characters or a length this proposal does not copy' in n for n in notes))
        [described] = [n for n in notes if 'runs:' in n]
        self.assertIn("`go test ./... [2J'rm'`", described)
        self.assertFalse(any(init._hidden(n) for n in notes))

    def test_colliding_or_unrendered_matrix_names_are_flagged_not_required(self):
        """Audit B1/B2: a name using only some axes, repeated values, or YAML
        values GitHub renders differently never yield a crash or a guessed
        name; the proposal keeps the job id and warns."""
        head = 'on: [pull_request]\njobs:\n  t:\n'
        cases = {
            '    name: T ${{ matrix.os }}\n    strategy:\n      matrix:\n        os: [a, b]\n        java: [1, 2]\n':
                'report the same check name',
            '    strategy:\n      matrix:\n        os: [a, a]\n': 'report the same check name',
            '    strategy:\n      matrix:\n        go: [1.20, 1.21]\n': 'render differently',
            '    strategy:\n      matrix:\n        py:\n          - 3.10\n': 'render differently',
            '    strategy:\n      matrix:\n        x: [true, yes, 0x10, 1e3, ~, 010]\n': 'render differently',
            '    strategy:\n      matrix:\n        v: ["a, b", c]\n': 'render differently',
            "    strategy:\n      matrix:\n        flags: ['-Dgroups=fast,unit', '-Dgroups=slow']\n": 'render differently',
            '    strategy:\n      matrix:\n        node:\n          - ${{ vars.NODE_VERSION }}\n': 'render differently',
            '    strategy:\n      matrix:\n        cfg:\n          - {a: 1}\n': 'render differently',
            '    name: Test ${{ github.event_name }}\n': 'its name uses an expression',
            '    uses: ./.github/workflows/r.yml\n': '"<caller> / <called job>"',
        }
        for body, why in cases.items():
            with self.subTest(body=body):
                [job] = self.jobs(head + body + '    steps:\n      - run: go test ./...\n')
                self.assertEqual((job['contexts'], job['matrix']), (['t'], 'unresolved'))
                self.assertIn(why, job['unresolved'])
        # Quoted values and plain integers are rendered as written.
        [job] = self.jobs(head + '    strategy:\n      matrix:\n        go: ["1.20", 22, lts/*, 20.x]\n')
        self.assertEqual(job['contexts'], ['t (1.20)', 't (22)', 't (lts/*)', 't (20.x)'])
        # The auditor's crash case: a proposal, with a warning.
        manifest, notes = self.propose({'go.mod': 'module x\n', 'main_test.go': 'package main\n',
                                        '.github/workflows/ci.yml': 'on: [pull_request]\njobs:\n  t:\n'
                                        '    name: Test on ${{ matrix.os }}\n    strategy:\n      matrix:\n'
                                        '        os: [ubuntu-latest, macos-latest]\n        go: ["1.25", "1.26"]\n'
                                        '    steps:\n      - run: go test ./...\n'})
        self.assertEqual(manifest['merge']['required'], [{'context': 't', 'appID': 15368}])
        self.assertTrue(any(n.startswith('WARNING: the check names of the CI job t (ci.yml)') for n in notes))

    def test_the_job_that_runs_the_test_phase_wins_over_skipping_and_narrower_jobs(self):
        """Audit B3: steps that skip tests, install test tools or run a
        narrower script do not make a job the test job."""
        mvn = {'pom.xml': pom('b'), 'src/test/java/A.java': '', 'src/main/java/B.java': ''}
        for step in ('./mvnw -B package -DskipTests', 'mvn -Dmaven.test.skip=true install',
                     './mvnw -B -DskipTests package && docker build .'):
            with self.subTest(step=step):
                manifest, _ = self.propose(dict(mvn, **{
                    '.github/workflows/a-image.yml': 'on: [pull_request]\njobs:\n  image:\n    steps:\n'
                                                     '      - run: %s\n' % step,
                    '.github/workflows/b-ci.yml': 'on: [pull_request]\njobs:\n  ci:\n    steps:\n'
                                                  '      - run: ./mvnw -B verify\n'}))
                self.assertEqual(manifest['merge']['required'][0]['context'], 'ci')
        gradle = {'settings.gradle': '', 'build.gradle': '', 'gradlew': '', 'src/test/java/T.java': '',
                  '.github/workflows/ci.yml': 'on: [pull_request]\njobs:\n  assemble:\n    steps:\n'
                  '      - run: ./gradlew build -x test\n  checks:\n    steps:\n      - run: ./gradlew check\n'}
        self.assertEqual(self.propose(gradle)[0]['merge']['required'][0]['context'], 'checks')
        npm = {'package.json': json.dumps({'scripts': {'test': 'jest'}}), 'src/a.js': '',
               'package-lock.json': '{"lockfileVersion":3}',
               '.github/workflows/ci.yml': 'on: [pull_request]\njobs:\n  e2e:\n    steps:\n'
               '      - run: npm run test:e2e\n  unit:\n    name: unit tests\n    steps:\n'
               '      - run: npm ci && npm test\n'}
        self.assertEqual(self.propose(npm)[0]['merge']['required'][0]['context'], 'unit tests')
        py = {'pyproject.toml': '[project]\nname="x"\n', 'x/__init__.py': '', 'tests/test_x.py': '',
              '.github/workflows/ci.yml': 'on: [pull_request]\njobs:\n  lint:\n    steps:\n'
              '      - run: pip install ruff pytest\n      - run: ruff check\n  tests:\n    steps:\n'
              '      - run: python -m pytest\n'}
        self.assertEqual(self.propose(py)[0]['merge']['required'][0]['context'], 'tests')

    def test_file_and_package_names_reach_the_notes_without_control_characters(self):
        """Audit B4: a workflow file name and a lockfile package name are
        repository text too."""
        manifest, notes = self.propose({'go.mod': 'module x\n', 'a_test.go': '',
                                        '.github/workflows/\x1b[2J\x1b[Hevil.yml':
                                        'on:\n  pull_request:\n    paths: [a]\njobs:\n  t:\n    steps:\n'
                                        '      - run: go test ./...\n'})
        self.assertTrue(any('[2J[Hevil.yml do not report' in n for n in notes))
        _, notes2 = self.propose({'package.json': json.dumps({'scripts': {'test': 'jest'}}), 'src/a.js': '',
                                  'package-lock.json': json.dumps({'lockfileVersion': 3, 'packages': {
                                      '': {}, 'node_modules/\x1b]0;x\x07evil': {'version': '1'}}}),
                                  'docker-compose.yml': 'services:\n  a:\n    image: "redis\x1b[31m:7"\n'})
        self.assertTrue(any('(for example ]0;xevil)' in n for n in notes2))
        for note in notes + notes2:
            self.assertFalse(init._hidden(note), note)

    def test_trigger_filters_and_job_level_keys(self):
        def job(workflow):
            [only] = self.jobs(workflow + 'jobs:\n  t:\n    steps:\n      - run: go test\n')
            return only
        self.assertEqual(job('on:\n  pull_request: {paths: [a]}\n')['filtered'], 'a paths filter')
        self.assertEqual(job('on:\n  pull_request:\n    paths-ignore:\n      - docs/**\n')['filtered'], 'a paths filter')
        self.assertEqual(job('on:\n  pull_request:\n    branches: [develop]\n')['filtered'],
                         'a branches filter that leaves out main')
        self.assertEqual(job('on:\n  pull_request:\n    branches:\n      - develop\n')['filtered'],
                         'a branches filter that leaves out main')
        self.assertEqual(job('on:\n  pull_request:\n    branches-ignore: [main]\n')['filtered'],
                         'a branches filter that leaves out main')
        self.assertEqual(job('on:\n  pull_request:\n    branches: ["**", "!main"]\n')['filtered'],
                         'a branches filter that leaves out main')
        for admitted in ('on:\n  pull_request:\n    branches: [main, develop]\n',
                         'on:\n  pull_request:\n    branches: ["releases/**", "ma*"]\n',
                         'on:\n  push:\n    paths: [a]\n  pull_request:\n    branches: [main]\n'):
            self.assertIsNone(job(admitted)['filtered'], admitted)
        # A step's `with: strategy:` is not the job's strategy.
        [only] = self.jobs('on: [pull_request]\njobs:\n  t:\n    steps:\n      - uses: x\n        with:\n'
                           '          strategy:\n            matrix:\n              a: [1]\n      - run: go test\n')
        self.assertEqual((only['contexts'], only['matrix']), (['t'], 'none'))

    def test_spring_driver_without_a_default_postgres_url_is_noted(self):
        _, notes = GoldenProposalTests().propose('spring-petclinic')
        self.assertTrue(any('has a PostgreSQL driver, but its default profile sets no PostgreSQL datasource URL '
                            '(H2 is on the classpath)' in n for n in notes))
        # A PostgreSQL URL only in a profile document of application.yml is
        # not the default profile's.
        files = dict(FIXTURES['spring-petclinic'])
        files['src/main/resources/application.yml'] = (
            'spring:\n  sql:\n    init:\n      mode: always\n---\nspring:\n  config:\n    activate:\n'
            '      on-profile: postgres\n  datasource:\n    url: jdbc:postgresql://db:5432/clinic\n')
        manifest, _ = self.propose(files)
        self.assertNotIn('services', manifest['verification'])

    def test_review_round_two_scan_cases(self):
        """Second review round: YAML escapes, a one-line strategy or `on`,
        activity types, Actions branch pattern syntax and steps past the
        notes' bound are never read as a plain, unfiltered job."""
        head = 'on: [pull_request]\njobs:\n  t:\n'
        for body, why in (('    name: "Unit \\"API\\""\n', 'YAML escape'),
                          ("    name: 'it''s'\n", 'YAML escape'),
                          ('    strategy:\n      matrix:\n        v: ["a\\"b"]\n', 'render differently'),
                          ('    strategy: {matrix: {node: [20, 22]}}\n', 'strategy written on one line')):
            with self.subTest(body=body):
                [job] = self.jobs(head + body + '    steps:\n      - run: go test\n')
                self.assertEqual((job['contexts'], job['matrix']), (['t'], 'unresolved'))
                self.assertIn(why, job['unresolved'])

        def filtered(on):
            [job] = self.jobs(on + 'jobs:\n  t:\n    steps:\n      - run: go test\n')
            return job['filtered']
        self.assertEqual(filtered("on: {pull_request: {paths: ['docs/**']}}\n"), 'a paths filter')
        self.assertEqual(filtered('on: {pull_request: {branches: [develop]}}\n'), 'a branches filter that leaves out main')
        self.assertEqual(filtered('on: {pull_request: {types: [{a: b}]}}\n'), 'a pull_request trigger this scan cannot read')
        self.assertIsNone(filtered('on: {push: {branches: [main]}, pull_request: {}}\n'))
        self.assertIsNone(filtered('on: {pull_request: null}\n'))
        self.assertIn('activity types without synchronize', filtered('on:\n  pull_request:\n    types: [closed]\n'))
        self.assertIn('activity types without synchronize',
                      filtered('on:\n  pull_request:\n    types:\n      - opened\n      - labeled\n'))
        self.assertIsNone(filtered('on:\n  pull_request:\n    types: [opened, synchronize, reopened]\n'))
        self.assertEqual(filtered("on:\n  pull_request:\n    branches-ignore: ['mai+n']\n"),
                         'a branches filter that leaves out main')
        self.assertEqual(filtered("on:\n  pull_request:\n    branches: ['m?ain']\n"), None)
        self.assertEqual(filtered("on:\n  pull_request:\n    branches: ['[lm]ain']\n"), None)
        self.assertEqual(filtered("on:\n  pull_request:\n    branches: ['re*/**', 'feature/*']\n"),
                         'a branches filter that leaves out main')
        self.assertEqual(filtered("on:\n  pull_request:\n    branches: ['+main']\n"),
                         'a branches filter this scan cannot evaluate')
        # A types-filtered test job loses to an unfiltered job, as the base did.
        manifest, _ = self.propose({'go.mod': 'module x\n', 'a_test.go': '',
                                    '.github/workflows/a.yml': 'on:\n  pull_request:\n    types: [closed]\n'
                                    'jobs:\n  docs:\n    steps:\n      - run: go test ./...\n',
                                    '.github/workflows/b.yml': 'on: [pull_request]\njobs:\n  ci:\n    steps:\n'
                                    '      - run: golangci-lint run\n'})
        self.assertEqual(manifest['merge']['required'][0]['context'], 'ci')
        # The test step is scored even past the MAX_RUNS commands the notes keep.
        steps = ''.join('      - run: echo %d\n' % i for i in range(init.MAX_RUNS)) + '      - run: go test ./...\n'
        manifest, notes = self.propose({'go.mod': 'module x\n', 'a_test.go': '',
                                        '.github/workflows/ci.yml': 'on: [pull_request]\njobs:\n  ci:\n'
                                        '    steps:\n      - run: golangci-lint run\n  unit:\n    steps:\n' + steps})
        self.assertEqual(manifest['merge']['required'][0]['context'], 'unit')

    def test_test_step_scoring_edges(self):
        """Follow-up #1312: goal words inside longer words, explicit
        -DskipTests=false and npm's install-and-test commands."""
        cases = [('maven', 'mvn test-compile', 0), ('maven', 'mvn -Dtest=Foo package', 2),
                 ('maven', 'mvn -DskipTests=false verify', 3), ('maven', 'mvn -DskipTests verify', 0),
                 ('gradle', './gradlew :app:test', 3), ('gradle', './gradlew testClasses', 0),
                 ('node', 'npm cit', 3), ('node', 'npm install-test', 3), ('node', 'npm it', 3),
                 ('node', 'npm install', 0)]
        for ecosystem, run, score in cases:
            with self.subTest(run=run):
                self.assertEqual(init._test_score({'runs': [run]}, ecosystem), score)

    def test_spring_reads_only_the_default_datasource_url(self):
        """Second review round and #1312: only spring.datasource.url of the
        default profile counts, application.properties wins, and flat or
        nested profile keys mark a profile document."""
        base = dict(FIXTURES['spring-petclinic'])
        yml = 'src/main/resources/application.yml'
        props = 'src/main/resources/application.properties'
        cases = [
            ({yml: 'example:\n  archive-url: jdbc:postgresql://a:5432/archive\n'}, None),
            ({yml: 'spring:\n  datasource:\n    url: jdbc:postgresql://db:5432/clinic\n',
              props: 'spring.datasource.url=jdbc:h2:mem:test\n'}, None),
            ({yml: 'spring.datasource.url: jdbc:postgresql://db:5432/flat\n'}, 'flat'),
            ({yml: 'spring:\n  profiles:\n    active: local\n  datasource:\n    url: jdbc:postgresql://db:5432/act\n'},
             'act'),
            ({yml: 'x: 1\n---\nspring.config.activate.on-profile: pg\nspring.datasource.url: '
                   'jdbc:postgresql://db:5432/pg\n'}, None),
            ({yml: 'x: 1\n---\nspring.profiles: pg\nspring:\n  datasource:\n    url: jdbc:postgresql://db:5432/pg\n'},
             None),
        ]
        for extra, database in cases:
            with self.subTest(extra=extra):
                files = dict(base)
                files[props] = 'database=h2\n'
                files.update(extra)
                manifest, _ = self.propose(files)
                services = manifest['verification'].get('services', [])
                self.assertEqual([s['env']['POSTGRES_DB'] for s in services], [database] if database else [])

    def test_vitest_script_with_a_shell_comment_is_not_extended(self):
        files = dict(FIXTURES['npm-vitest'])
        files['package.json'] = json.dumps({'scripts': {'test': 'vitest run # local comment'}})
        manifest, notes = self.propose(files)
        self.assertNotIn('junitPath', manifest['verification']['result'])

    def test_an_uninspected_lockfile_uses_the_local_cache_copy(self):
        files = dict(FIXTURES['npm-vitest'])
        for lock in ('{"lockfileVersion": 3, "packages": {', '{"lockfileVersion": 1, "dependencies": {}}'):
            with self.subTest(lock=lock):
                files['package-lock.json'] = lock
                manifest, notes = self.propose(files)
                self.assertIn('cp -R /deps/. /tmp/npm-cache/', manifest['verification']['command'][2])
                self.assertTrue(any('could not be inspected' in n for n in notes))
        with patch.object(init, 'MAX_LOCKFILE', 64):
            files['package-lock.json'] = json.dumps({'lockfileVersion': 3, 'packages': {'': {}, 'node_modules/a': {
                'resolved': 'https://r/a.tgz', 'integrity': 'sha512-' + 'a' * 80}}})
            manifest, notes = self.propose(files)
            self.assertTrue(any('could not be inspected' in n for n in notes))

    def test_hostile_workflow_lines_are_scanned_in_linear_time(self):
        """Re-audit: one long run: line (repeated tool names, or a long run of
        blanks) must not make the scan quadratic."""
        import time
        for ecosystem, files in (('maven', {'pom.xml': pom('b'), 'src/test/java/T.java': ''}),
                                 ('gradle', {'settings.gradle': '', 'gradlew': '', 'src/test/java/T.java': ''})):
            for line in ('      - run: ' + 'mvn ' * 64000, '      - run: ' + './gradlew a:' * 20000,
                         '      - run: ./gradlew ' + 'a:' * 120000, '      - run: x' + ' ' * 250000 + 'y',
                         '    name: a' + ' ' * 250000 + 'b'):
                with self.subTest(ecosystem=ecosystem, line=line[:24]):
                    workflow = 'on: [pull_request]\njobs:\n  t:\n' + (line + '\n    steps:\n      - run: true\n'
                                                                       if 'name:' in line else '    steps:\n' + line + '\n')
                    started = time.monotonic()
                    self.propose(dict(files, **{'.github/workflows/ci.yml': workflow}), ecosystem=ecosystem)
                    self.assertLess(time.monotonic() - started, 1.0)

    def test_hostile_repository_files_are_read_in_linear_time(self):
        """Re-audit: ~256 KiB repository files built to make a backtracking
        pattern quadratic (quote runs, blank lines, unclosed comments)."""
        import time
        quotes = "a" + "'" * 262144
        go = {'go.mod': 'module example.com/x\n\ngo 1.26\n', 'x_test.go': 'package x\n'}
        cases = (
            ('go', dict(go, **{'.github/workflows/ci.yml': 'on: [pull_request]\njobs:\n  t:\n    strategy:\n'
                                                           '      matrix:\n        v: [' + quotes + ']\n'})),
            ('go', dict(go, **{'.github/workflows/ci.yml': 'on: [pull_request]\njobs:\n  t:\n    strategy:\n'
                                                           '      matrix: { v: [' + quotes + '] }\n'})),
            ('go', dict(go, **{'docker-compose.yml': '\n' * 262144 + 'x'})),
            ('python', {'pyproject.toml': '\n' * 262144 + 'x', 'tests/test_a.py': ''}),
            ('python', {'setup.cfg': '\n' * 262144 + 'x', 'setup.py': '\n' * 262144 + 'x', 'tests/test_a.py': ''}),
            ('gradle', {'settings.gradle': '/* ' * 87382, 'gradlew': '', 'src/test/java/T.java': ''}),
        )
        for ecosystem, files in cases:
            with self.subTest(ecosystem=ecosystem, files=sorted(files)):
                started = time.monotonic()
                self.propose(files, ecosystem=ecosystem)
                self.assertLess(time.monotonic() - started, 1.0)

    def test_block_comments_are_stripped_by_delimiter(self):
        self.assertEqual(init._strip_block_comments("a/* x */b/* y\n*/c/* open"), 'abc/* open')
        self.assertEqual(init._build_tool_score('maven', 'mvnw.cmd verify'), 3)

    def test_inline_matrix_lists_split_outside_quotes(self):
        head = 'on: [pull_request]\njobs:\n  t:\n    strategy:\n      matrix:\n        v: '
        for value, contexts in (("['17','21']", ['t (17)', 't (21)']),
                                ('["3.11", "3.12"]', ['t (3.11)', 't (3.12)']),
                                ("['17', 21, \"x y\"]", ['t (17)', 't (21)', 't (x y)'])):
            with self.subTest(value=value):
                [job] = self.jobs(head + value + '\n')
                self.assertEqual((job['contexts'], job['matrix']), (contexts, 'expanded'))
        for value in ("['a,b', 'c']", '["a", "b]', "[a, [b]]"):
            with self.subTest(value=value):
                [job] = self.jobs(head + value + '\n')
                self.assertEqual(job['matrix'], 'unresolved')

    def test_unrecognized_trigger_forms_fail_closed(self):
        def filtered(on):
            [job] = self.jobs(on + 'jobs:\n  t:\n    steps:\n      - run: go test\n')
            return job['filtered']
        unreadable = 'a pull_request trigger this scan cannot read'
        for on in ('on:\n  pull_request:\n    "branches": [develop]\n',
                   "on:\n  pull_request:\n    'paths': [docs/**]\n",
                   "on:\n  pull_request: {'paths': [docs/**]}\n",
                   'on:\n  pull_request: &pr\n    branches: [develop]\n',
                   'on:\n  pull_request: &x {branches: [develop]}\n',
                   'on:\n  pull_request:\n    branches: *release\n',
                   'on:\n  "pull_request":\n    branches: [develop]\n'):
            with self.subTest(on=on):
                self.assertEqual(filtered(on), unreadable)
        # A sibling trigger after a pull_request block is still read.
        self.assertEqual(filtered('on:\n  pull_request:\n    branches: [main]\n  pull_request_target:\n'
                                  '    paths: [a]\n'), 'a paths filter')
        cannot = 'a branches filter this scan cannot evaluate'
        self.assertEqual(filtered("on:\n  pull_request:\n    branches-ignore: ['**/main']\n"), cannot)
        self.assertEqual(filtered("on:\n  pull_request:\n    branches: ['**', '!**/wip']\n"), cannot)
        self.assertIsNone(filtered("on:\n  pull_request:\n    branches: ['**']\n"))

    def test_spring_postgres_only_in_a_profile_gets_no_service(self):
        manifest, notes = GoldenProposalTests().propose('spring-petclinic')
        v = manifest['verification']
        self.assertNotIn('services', v)
        self.assertNotIn('env', v)
        self.assertTrue(any('uses Spring Boot Docker Compose' in n and 'fewer tests than CI' in n for n in notes))
        # The Testcontainers tests skip themselves without Docker: a gap, not a command change (#1303).
        self.assertTrue(any('skip themselves without Docker (MySqlIntegrationTests, PostgresIntegrationTests)' in n
                            for n in notes))
        # The anonymous-pulls advice aside (#1376), no Docker plan changes the
        # command.
        self.assertFalse(any('WARNING' in n and 'Docker' in n and 'anonymously' not in n for n in notes))
        self.assertNotIn('-Dit.test', v['command'][2])
        self.assertNotIn('skipITs', v['command'][2])
        # A default-profile PostgreSQL datasource in application.yml does get one.
        files = dict(FIXTURES['spring-petclinic'])
        files['src/main/resources/application.yml'] = 'spring:\n  datasource:\n    url: jdbc:postgresql://db:5432/clinic\n'
        manifest, _ = self.propose(files)
        self.assertEqual(manifest['verification']['services'][0]['env']['POSTGRES_DB'], 'clinic')
        self.assertEqual(manifest['verification']['env']['SPRING_DATASOURCE_URL'],
                         'jdbc:postgresql://localhost:5432/clinic')

    def test_vitest_writes_junit_and_incomplete_lockfiles_use_a_local_cache_copy(self):
        manifest, notes = GoldenProposalTests().propose('npm-vitest')
        v = manifest['verification']
        self.assertEqual(v['result']['junitPath'], 'ai-sdlc-junit.xml')
        self.assertEqual(v['command'][2],
                         'mkdir -p /tmp/npm-cache && cp -R /deps/. /tmp/npm-cache/ && npm ci --offline --ignore-scripts '
                         '--cache /tmp/npm-cache && npm test -- --run --reporter=default --reporter=junit '
                         '--outputFile.junit=ai-sdlc-junit.xml')
        self.assertTrue(any('1 package(s) without "resolved" and "integrity" (for example word-wrap)' in n
                            for n in notes))
        # A complete lockfile installs from the read-only cache; `vitest run`
        # gets no second --run; a compound script is left alone.
        files = dict(FIXTURES['npm-vitest'])
        files['package-lock.json'] = json.dumps({'lockfileVersion': 3, 'packages': {
            '': {}, 'node_modules/a': {'resolved': 'https://r/a.tgz', 'integrity': 'sha512-a'},
            'node_modules/b': {'link': True}}})
        files['package.json'] = json.dumps({'scripts': {'test': 'vitest run --coverage'}})
        manifest, _ = self.propose(files)
        self.assertEqual(manifest['verification']['command'][2],
                         'npm ci --offline --ignore-scripts --cache /deps && npm test -- --reporter=default '
                         '--reporter=junit --outputFile.junit=ai-sdlc-junit.xml')
        for script in ('vitest run && npm run size', 'vitest run&&echo done', 'vitest run;echo', 'vitest $ARGS'):
            files['package.json'] = json.dumps({'scripts': {'test': script}})
            manifest, notes = self.propose(files)
            self.assertNotIn('junitPath', manifest['verification']['result'], script)
        self.assertTrue(any('No JUnit report is configured' in n for n in notes))

    def test_a_default_branch_other_than_main_is_flagged(self):
        files = {'go.mod': 'module x\n', 'a_test.go': '', '.git/HEAD': 'ref: refs/heads/master\n'}
        _, notes = self.propose(files)
        self.assertTrue(notes[2].startswith('WARNING: the checkout is on branch "master"'))
        files['.git/HEAD'] = 'ref: refs/heads/main\n'
        _, notes = self.propose(files)
        self.assertFalse(any('WARNING: the checkout' in n for n in notes))


def plugin(group, artifact, body=''):
    return '<plugin><groupId>%s</groupId><artifactId>%s</artifactId>%s</plugin>' % (group, artifact, body)


def with_build(pom_text, plugins):
    return pom_text.replace('</project>', '<build><plugins>%s</plugins></build>\n</project>' % ''.join(plugins))


CONTAINER_IT = ('package org.example;\nimport org.testcontainers.containers.PostgreSQLContainer;\n'
                'class %s {\n  static PostgreSQLContainer<?> db = new PostgreSQLContainer<>("postgres:17");\n'
                '  @Test void works() {}\n}\n')


class DockerDependentTestTests(unittest.TestCase):
    """#1303 item 6: tests that need Docker are found in the repository files
    and handled explicitly, never by a silent guess."""

    TESTS = 'src/test/java/org/example/'

    def base(self, extra=(), dependencies=('org.junit.jupiter:junit-jupiter',)):
        files = {'pom.xml': pom('orders', list(dependencies)),
                 'src/main/java/org/example/Orders.java': 'package org.example;\nclass Orders {}\n',
                 self.TESTS + 'OrdersTest.java': 'package org.example;\nclass OrdersTest {\n  @Test void a() {}\n}\n'}
        files.update(dict(extra))
        return files

    def propose(self, files, **options):
        with tempfile.TemporaryDirectory() as directory:
            return init.propose_manifest('example/orders', materialize(files, directory), **options)

    def plan(self, files, modules=('.',)):
        with tempfile.TemporaryDirectory() as directory:
            return init._docker_plan(materialize(files, directory), list(modules))

    def test_container_integration_tests_are_excluded_by_name_with_a_warning(self):
        files = self.base({self.TESTS + 'PostgresIT.java': CONTAINER_IT % 'PostgresIT',
                           self.TESTS + 'ApiIT.java': 'package org.example;\nclass ApiIT { @Test void b() {} }\n'},
                          ['org.junit.jupiter:junit-jupiter', 'org.testcontainers:postgresql'])
        manifest, notes = self.propose(files)
        script = manifest['verification']['command'][2]
        self.assertIn("case $m in .) x='-Dit.test=IT*,*IT,*ITCase,!PostgresIT -Dfailsafe.failIfNoSpecifiedTests=false';; esac", script)
        self.assertIn('-f "$m/pom.xml" verify $x || s=1; done; set +f;', script)
        self.assertTrue(script.startswith("M='.'; s=0; set -f; for m in $M; do x=; "))
        warning = [n for n in notes if n.startswith('WARNING: . excludes the integration tests PostgresIT')]
        self.assertEqual(len(warning), 1)
        self.assertIn('CI still runs them', warning[0])

    def test_shared_or_namesake_container_integration_tests_skip_the_module_integration_tests(self):
        shared = self.base({self.TESTS + 'AbstractContainerIT.java': CONTAINER_IT % 'AbstractContainerIT',
                            self.TESTS + 'OrderIT.java': 'package org.example;\nclass OrderIT extends AbstractContainerIT {}\n'})
        namesake = self.base({self.TESTS + 'DbIT.java': CONTAINER_IT % 'DbIT',
                              'src/test/java/org/other/DbIT.java': 'package org.other;\nclass DbIT {}\n'})
        # Test code that starts containers for integration tests only.
        resource = self.base({self.TESTS + 'PostgresResource.java': 'import org.testcontainers.containers.*;\n'
                                                                    'class PostgresResource {}\n',
                              self.TESTS + 'OrdersIT.java': '@QuarkusTestResource(PostgresResource.class)\nclass OrdersIT {}\n'})
        self.assertIn('PostgresResource starts containers and only integration tests use it (OrdersIT)',
                      ' '.join(self.plan(resource)[1]['.']))
        for files in (shared, namesake, resource):
            manifest, notes = self.propose(files)
            self.assertIn('case $m in .) x=-DskipITs;; esac', manifest['verification']['command'][2])
            self.assertTrue(any(n.startswith('WARNING: . runs with -DskipITs') and 'fails CI' in n for n in notes))
        many = self.base({self.TESTS + 'C%dIT.java' % i: CONTAINER_IT % ('C%dIT' % i)
                          for i in range(init.MAX_DOCKER_EXCLUSIONS + 1)})
        self.assertEqual(self.plan(many)[0], {'.': ('skip-its', None)})
        self.assertEqual(self.plan(dict(many, **{self.TESTS + 'C0IT.java': 'class C0IT {}'}))[0]['.'][0], 'exclude')

    def test_quarkus_container_image_builds_and_failsafe_docker_configuration(self):
        quarkus = self.base({
            'pom.xml': pom('orders', ['io.quarkus:quarkus-junit5', 'io.quarkus:quarkus-container-image-jib']),
            'src/main/resources/application.properties': 'quarkus.container-image.build=true\n',
            self.TESTS + 'OrdersResourceIT.java': 'package org.example;\n@QuarkusIntegrationTest\nclass OrdersResourceIT {}\n'})
        # The image is built in the package phase, before Failsafe: -DskipITs
        # cannot avoid the engine, so the module gets the placeholder.
        self.assertEqual(self.plan(quarkus)[0], {'.': ('placeholder', None)})
        self.assertIn('-Dquarkus.container-image.build=false builds the jar instead', ' '.join(self.plan(quarkus)[1]['.']))
        no_its = dict(quarkus)
        del no_its[self.TESTS + 'OrdersResourceIT.java']
        self.assertEqual(self.plan(no_its)[0], {'.': ('placeholder', None)})
        # Without the image build, @QuarkusIntegrationTest runs the jar: no Docker.
        jar = dict(quarkus, **{'src/main/resources/application.properties': 'quarkus.http.port=8080\n'})
        self.assertEqual(self.plan(jar)[0], {})
        failsafe = self.base({'pom.xml': with_build(pom('orders'), [plugin(
            'org.apache.maven.plugins', 'maven-failsafe-plugin',
            '<configuration><environmentVariables><DOCKER_HOST>unix:///var/run/docker.sock</DOCKER_HOST>'
            '</environmentVariables></configuration>')])})
        self.assertEqual(self.plan(failsafe)[0], {'.': ('skip-its', None)})
        plain = self.base({'pom.xml': with_build(pom('orders'), [plugin('org.apache.maven.plugins',
                                                                        'maven-failsafe-plugin')])})
        self.assertEqual(self.plan(plain)[0], {})

    def test_unit_tests_shared_helpers_and_docker_build_plugins_get_a_failing_placeholder(self):
        unit = self.base({self.TESTS + 'RepositoryTest.java': '@Testcontainers\nclass RepositoryTest { @Container '
                                                              'static GenericContainer<?> c; }\n'})
        helper = self.base({self.TESTS + 'PostgresResource.java': 'import org.testcontainers.containers.*;\n'
                                                                  'class PostgresResource {}\n',
                            self.TESTS + 'OrdersIT.java': '@QuarkusTestResource(PostgresResource.class)\nclass OrdersIT {}\n',
                            self.TESTS + 'OrdersResourceTest.java':
                                '@QuarkusTestResource(PostgresResource.class)\nclass OrdersResourceTest {}\n'})
        bound = self.base({'pom.xml': with_build(pom('orders'), [plugin(
            'io.fabric8', 'docker-maven-plugin', '<executions><execution><goals><goal>start</goal></goals>'
            '</execution></executions>')])})
        for files, reason in ((unit, 'RepositoryTest starts containers and runs as a unit test (Surefire)'),
                              (helper, 'PostgresResource starts containers and is used by OrdersIT, OrdersResourceTest'),
                              (bound, 'the build plugin io.fabric8:docker-maven-plugin has goals bound to the build')):
            manifest, notes = self.propose(files)
            script = manifest['verification']['command'][2]
            self.assertIn("case $m in .) echo 'AI-SDLC-REVIEW-DOCKER: . needs Docker; edit verification.command' "
                          ">&2; s=1; continue;; esac", script)
            warning = [n for n in notes if n.startswith('WARNING: . needs Docker')]
            self.assertEqual(len(warning), 1, notes)
            self.assertIn(reason, warning[0])
            self.assertIn('fails until you edit it', warning[0])
        # A Docker plugin with no goals bound to the build does not run in `mvn verify`.
        idle = self.base({'pom.xml': with_build(pom('orders'), [plugin('io.fabric8', 'docker-maven-plugin')])})
        self.assertEqual(self.plan(idle)[0], {})

    def test_container_classes_surefire_runs_get_the_placeholder(self):
        """Audit B1: a concrete class with a Surefire default name runs in the
        test phase, so -DskipITs does not avoid its container."""
        # quarkus-super-heroes' pattern: UIResourceIT extends UIResourceTests.
        extended = self.base({self.TESTS + 'UIResourceTests.java': CONTAINER_IT % 'UIResourceTests',
                              self.TESTS + 'UIResourceIT.java': 'class UIResourceIT extends UIResourceTests {}\n'})
        # A name both plugins select: Surefire runs it.
        dual = self.base({self.TESTS + 'ITEMRepositoryTest.java': CONTAINER_IT % 'ITEMRepositoryTest'})
        # An integration test used by a class Surefire runs, or by a class neither default selects.
        used = self.base({self.TESTS + 'DbIT.java': CONTAINER_IT % 'DbIT',
                          self.TESTS + 'OrdersTest.java': 'class OrdersTest { DbIT db; @Test void a() {} }\n'})
        spec = self.base({self.TESTS + 'DbIT.java': CONTAINER_IT % 'DbIT',
                          self.TESTS + 'OrdersSpec.java': 'class OrdersSpec { DbIT db; }\n'})
        for files, reason in ((extended, 'UIResourceTests starts containers and runs as a unit test (Surefire), used '
                                         'by UIResourceIT'),
                              (dual, 'ITEMRepositoryTest starts containers and runs as a unit test (Surefire)'),
                              (used, 'DbIT starts containers and is used by OrdersTest'),
                              (spec, 'DbIT starts containers and is used by OrdersSpec')):
            plan, notes, _ = self.plan(files)
            self.assertEqual(plan, {'.': ('placeholder', None)}, reason)
            self.assertIn(reason, ' '.join(notes['.']))
        # An abstract base with a Surefire name runs only through its integration subclasses.
        abstract = self.base({self.TESTS + 'ContainerTests.java': 'abstract class ContainerTests {\n'
                                                                  'static GenericContainer<?> c; }\n',
                              self.TESTS + 'OrderIT.java': 'class OrderIT extends ContainerTests {}\n'})
        self.assertEqual(self.plan(abstract)[0], {'.': ('skip-its', None)})

    def test_configured_test_selections_are_not_overridden(self):
        """Audit item 2: -Dit.test replaces Failsafe's configured includes, and
        a configured Surefire selection may run any class."""
        container_it = {self.TESTS + 'PostgresIT.java': CONTAINER_IT % 'PostgresIT'}
        includes = '<configuration><includes><include>**/*IntegrationTest.java</include></includes></configuration>'
        failsafe = self.base(dict(container_it, **{'pom.xml': with_build(pom('orders'), [plugin(
            'org.apache.maven.plugins', 'maven-failsafe-plugin', includes)])}))
        plan, notes, _ = self.plan(failsafe)
        self.assertEqual(plan, {'.': ('skip-its', None)})
        self.assertIn("configures Failsafe's includes or excludes, which -Dit.test would replace", ' '.join(notes['.']))
        managed = pom('orders').replace('</project>', '<build><pluginManagement><plugins>%s</plugins></pluginManagement>'
                                        '</build>\n</project>' % plugin('org.apache.maven.plugins',
                                                                         'maven-surefire-plugin',
                                                                         '<executions><execution><configuration><test>'
                                                                         '*IT</test></configuration></execution>'
                                                                         '</executions>'))
        surefire = self.base(dict(container_it, **{'pom.xml': managed}))
        self.assertEqual(self.plan(surefire)[0], {'.': ('placeholder', None)})
        # Surefire excludes keep its default includes: no class is added.
        excludes = self.base(dict(container_it, **{'pom.xml': with_build(pom('orders'), [plugin(
            'org.apache.maven.plugins', 'maven-surefire-plugin',
            '<configuration><excludes><exclude>**/Slow*.java</exclude></excludes></configuration>')])}))
        self.assertEqual(self.plan(excludes)[0], {'.': ('exclude', ['PostgresIT'])})
        unrelated = self.base(dict(container_it, **{'pom.xml': with_build(pom('orders'), [plugin(
            'org.apache.maven.plugins', 'maven-failsafe-plugin', '<configuration><skip>false</skip></configuration>')])}))
        self.assertEqual(self.plan(unrelated)[0], {'.': ('exclude', ['PostgresIT'])})

    def test_a_gated_base_class_gates_its_subclasses(self):
        """Re-audit R1: a class-level gate on an abstract base is inherited by
        the tests that extend it, so nothing changes (N3: a unit test, N2: an
        integration test)."""
        base = ('package org.example;\nimport org.testcontainers.containers.PostgreSQLContainer;\n'
                '@Testcontainers(disabledWithoutDocker = true)\n'
                'abstract class %s {\n  @Container static PostgreSQLContainer<?> db = new PostgreSQLContainer<>("postgres:17");\n}\n')
        for gate in ('@Testcontainers(disabledWithoutDocker = true)', '@EnabledIfDockerAvailable',
                     '@DisabledIfDockerUnavailable'):
            for base_name, test_name in (('AbstractIntegrationTest', 'UserRepositoryTest'), ('BaseIT', 'FooIT')):
                files = self.base({
                    self.TESTS + base_name + '.java': base.replace('@Testcontainers(disabledWithoutDocker = true)',
                                                                   gate) % base_name,
                    self.TESTS + test_name + '.java': 'class %s extends %s { @Test void a() {} }\n' % (test_name,
                                                                                                    base_name)})
                manifest, notes = self.propose(files)
                self.assertNotIn('set -f', manifest['verification']['command'][2], (gate, base_name))
                self.assertFalse(any('WARNING' in n and 'Docker' in n for n in notes), notes)
                self.assertTrue(any('skip themselves without Docker (%s)' % base_name in n for n in notes), notes)

    def test_a_gate_counts_only_in_a_test_class(self):
        """Audit item 3: a helper that checks for Docker and holds a container
        still starts it for the tests that use it."""
        helper = self.base({self.TESTS + 'Containers.java': 'class Containers { static boolean up = '
                                                            'DockerClientFactory.instance().isDockerAvailable(); }\n',
                            self.TESTS + 'OrderIT.java': 'class OrderIT { Containers c; @Test void a() {} }\n'})
        plan, notes, _ = self.plan(helper)
        self.assertEqual(plan, {'.': ('skip-its', None)})
        self.assertFalse(any('skip themselves' in n for n in notes['.']))

    def test_gated_tests_and_declarations_without_use_change_no_command(self):
        gated = self.base({self.TESTS + 'RepositoryTest.java': CONTAINER_IT.replace(
            'class %s', '@Testcontainers(disabledWithoutDocker = true)\nclass %s') % 'RepositoryTest'})
        manifest, notes = self.propose(gated)
        self.assertNotIn('set -f', manifest['verification']['command'][2])
        self.assertTrue(any(n.startswith('. has tests that skip themselves without Docker (RepositoryTest)')
                            for n in notes))
        declared = self.base(dependencies=['org.testcontainers:junit-jupiter'])
        manifest, notes = self.propose(declared)
        self.assertNotIn('set -f', manifest['verification']['command'][2])
        self.assertTrue(any(n.startswith('WARNING: . depends on org.testcontainers:junit-jupiter, but no test '
                                         'source that starts a container was found') for n in notes))
        # Managed versions only, or nothing at all: no note.
        managed = self.base({'pom.xml': pom('orders').replace(
            '<dependencies></dependencies>', '<dependencyManagement><dependencies><dependency><groupId>'
            'org.testcontainers</groupId><artifactId>testcontainers-bom</artifactId></dependency></dependencies>'
            '</dependencyManagement><dependencies></dependencies>')})
        for files in (managed, self.base()):
            manifest, notes = self.propose(files)
            self.assertFalse(any('Docker' in n or 'container' in n.lower() for n in notes), notes)
            self.assertNotIn('set -f', manifest['verification']['command'][2])

    def test_inherited_dependencies_and_per_module_switches(self):
        files = {'pom.xml': pom('shop', ['org.testcontainers:testcontainers'], modules=['api', 'web'], packaging='pom'),
                 'api/pom.xml': pom('api').replace('<packaging>', '<parent><artifactId>shop</artifactId></parent>'
                                                                  '<packaging>'),
                 'api/src/test/java/a/ApiTest.java': 'class ApiTest {}\n',
                 'web/pom.xml': pom('web'),
                 'web/src/test/java/w/WebIT.java': CONTAINER_IT % 'WebIT'}
        plan, notes, _ = self.plan(files, ['api', 'web'])
        self.assertEqual(plan, {'web': ('exclude', ['WebIT'])})
        self.assertTrue(notes['api'][0].startswith('WARNING: api depends on org.testcontainers:testcontainers'))
        manifest, _ = self.propose(files)
        self.assertIn("case $m in web) x='-Dit.test=IT*,*IT,*ITCase,!WebIT -Dfailsafe.failIfNoSpecifiedTests=false';; esac",
                      manifest['verification']['command'][2])

    def test_the_script_runs_each_module_with_its_own_switches(self):
        files = {'pom.xml': pom('shop', modules=['api', 'web', 'jobs'], packaging='pom'),
                 'api/pom.xml': pom('api'), 'api/src/test/java/a/ApiTest.java': 'class ApiTest {}\n',
                 'web/pom.xml': pom('web'), 'web/src/test/java/w/WebIT.java': CONTAINER_IT % 'WebIT',
                 'jobs/pom.xml': pom('jobs'), 'jobs/src/test/java/j/JobTest.java': '@Testcontainers class JobTest {}\n'}
        manifest, _ = self.propose(files)
        script = manifest['verification']['command'][2]
        with tempfile.TemporaryDirectory() as directory:
            root = materialize(files, Path(directory, 'repo'))
            tools = Path(directory, 'bin')
            tools.mkdir()
            # A stand-in mvn records the arguments of each module's run.
            (tools / 'mvn').write_text('#!/bin/sh\necho "$*" >> "$LOG"\n')
            (tools / 'mvn').chmod(0o755)
            # A file the switch would match as a glob: globbing is off while it expands.
            (root / '-Dit.test=ITa,bIT,cITCase,!WebIT').write_text('')
            log = Path(directory, 'log')
            result = subprocess.run(['sh', '-c', script], cwd=root, capture_output=True, text=True,
                                    env={'PATH': '%s:/usr/bin:/bin' % tools, 'LOG': str(log)})
            calls = log.read_text().splitlines()
            self.assertTrue((root / 'ai-sdlc-junit.xml').is_file())
        self.assertEqual(result.returncode, 1)
        self.assertIn('AI-SDLC-REVIEW-DOCKER: jobs needs Docker; edit verification.command', result.stderr)
        self.assertEqual(len(calls), 2)
        self.assertTrue(calls[0].endswith('-f api/pom.xml verify'), calls)
        self.assertTrue(calls[1].endswith('-f web/pom.xml verify -Dit.test=IT*,*IT,*ITCase,!WebIT -Dfailsafe.failIfNoSpecifiedTests=false'))

    def test_quarkus_image_build_needs_a_container_image_extension(self):
        files = self.base({
            'pom.xml': pom('orders', ['io.quarkus:quarkus-junit5']),
            'src/main/resources/application.properties': 'quarkus.container-image.build=true\n',
            self.TESTS + 'OrdersResourceIT.java': '@QuarkusIntegrationTest\nclass OrdersResourceIT {}\n'})
        self.assertEqual(self.plan(files)[0], {})
        in_pom = dict(files, **{'pom.xml': pom('orders', ['io.quarkus:quarkus-container-image-docker']).replace(
            '<packaging>', '<properties><quarkus.container-image.build>true</quarkus.container-image.build>'
            '</properties><packaging>'), 'src/main/resources/application.properties': ''})
        self.assertEqual(self.plan(in_pom)[0], {'.': ('placeholder', None)})

    def test_test_selection_in_a_profile_is_kept(self):
        """Review: a profile (active by default or not) that selects
        Failsafe's tests would be replaced by -Dit.test."""
        container_it = {self.TESTS + 'PostgresIT.java': CONTAINER_IT % 'PostgresIT'}
        for activation in ('<activation><activeByDefault>true</activeByDefault></activation>', ''):
            profile = ('<profiles><profile><id>checks</id>%s<build><plugins>%s</plugins></build></profile></profiles>'
                       % (activation, plugin('org.apache.maven.plugins', 'maven-failsafe-plugin',
                                             '<configuration><includes><include>**/*Check.java</include></includes>'
                                             '</configuration>')))
            files = self.base(dict(container_it, **{'pom.xml': pom('orders').replace('</project>', profile + '</project>')}))
            self.assertEqual(self.plan(files)[0], {'.': ('skip-its', None)}, activation)

    def test_docker_plugins_count_only_with_a_goal_verify_runs(self):
        idle = ['<executions/>', '<executions><execution><id>x</id></execution></executions>',
                '<executions><execution><phase>install</phase><goals><goal>build</goal></goals></execution></executions>',
                '<executions><execution><phase>none</phase><goals><goal>start</goal></goals></execution></executions>']
        for body in idle:
            files = self.base({'pom.xml': with_build(pom('orders'), [plugin('io.fabric8', 'docker-maven-plugin', body)])})
            self.assertEqual(self.plan(files)[0], {}, body)
        bound = ('<executions><execution><phase>pre-integration-test</phase><goals><goal>start</goal></goals>'
                 '</execution></executions>')
        files = self.base({'pom.xml': with_build(pom('orders'), [plugin('io.fabric8', 'docker-maven-plugin', bound)])})
        plan, notes, _ = self.plan(files)
        self.assertEqual(plan, {'.': ('placeholder', None)})
        self.assertIn('has goals bound to the build (start)', ' '.join(notes['.']))

    def test_a_truncated_test_source_makes_the_scan_incomplete(self):
        files = self.base({self.TESTS + 'LongIT.java': 'class LongIT {\n' + '// x\n' * (init.MAX_READ // 5) +
                           'org.testcontainers.containers.GenericContainer c;\n}\n'})
        with tempfile.TemporaryDirectory() as directory:
            root = materialize(files, directory)
            sources, complete = init._test_sources(root, [init.MAX_TEST_BYTES])
            self.assertFalse(complete)
            self.assertEqual(len(sources[self.TESTS + 'LongIT.java']), init.MAX_READ)
            plan, notes, _ = init._docker_plan(root, ['.'])
        self.assertEqual(plan, {})
        self.assertTrue(notes['.'][0].startswith('WARNING: . has more test sources than init-manifest reads'))
        self.assertIn('256 KiB per file', notes['.'][0])

    def test_a_long_exclusion_list_falls_back_to_skipping_integration_tests(self):
        """Review: one module's exclusion list must not overflow the
        1,024-byte command argument."""
        names = ['C%d' % i + 'X' * 62 + 'IT' for i in range(init.MAX_DOCKER_EXCLUSIONS)]
        files = self.base({self.TESTS + n + '.java': CONTAINER_IT % n for n in names})
        manifest, notes = self.propose(files)
        script = manifest['verification']['command'][2]
        self.assertLessEqual(len(script.encode()), init.MAX_COMMAND_ARG)
        self.assertIn('case $m in .) x=-DskipITs;; esac', script)
        self.assertTrue(any(n.startswith('WARNING: . runs with -DskipITs') and 'does not fit the 1024-byte command' in n
                            for n in notes))
        self.assertFalse(any(n.startswith('WARNING: . excludes') for n in notes))
        # Short names still fit and keep the exclusion.
        short = self.base({self.TESTS + 'C%dIT.java' % i: CONTAINER_IT % ('C%dIT' % i) for i in range(8)})
        self.assertIn("x='-Dit.test=IT*,*IT,*ITCase,!C0IT", self.propose(short)[0]['verification']['command'][2])

    def test_the_case_count_leaves_out_skipped_and_excluded_tests(self):
        """Review: tests the plan does not run are not counted against the
        report bound."""
        many = ''.join('@Test void t%d() {}\n' % i for i in range(60))
        its = {self.TESTS + 'Box%dIT.java' % i: (CONTAINER_IT % ('Box%dIT' % i)).replace('@Test void works() {}', many)
               for i in range(9)}
        skipped = self.base(its)
        self.assertEqual(self.plan(skipped)[0], {'.': ('skip-its', None)})
        _, notes = self.propose(skipped)
        self.assertFalse(any('test cases' in n for n in notes), notes)
        excluded = self.base({k: v for k, v in list(its.items())[:8]})
        self.assertEqual(self.plan(excluded)[0]['.'][0], 'exclude')
        _, notes = self.propose(excluded)
        self.assertFalse(any('test cases' in n for n in notes), notes)
        self.assertEqual(init._planned_cases({'a/T.java': '@Test @Test', 'a/XIT.java': '@Test', 'a/ITEMTest.java': '@Test'},
                                             ('skip-its', None)), 3)

    def test_the_byte_budget_and_depth_cap_stop_the_scan(self):
        files = self.base({self.TESTS + 'A%d.java' % i: 'x' * 100 for i in range(4)})
        with tempfile.TemporaryDirectory() as directory:
            root = materialize(files, directory)
            budget = [250]
            sources, complete = init._test_sources(root, budget)
            self.assertFalse(complete)
            self.assertLessEqual(len(sources), 3)
            self.assertLessEqual(budget[0], 0)
            # The budget is shared: the next module reads nothing.
            self.assertEqual(init._test_sources(root, budget), ({}, False))
            with patch.object(init, 'MAX_TEST_BYTES', 250):
                _, notes, _ = init._docker_plan(root, ['.'])
            self.assertTrue(notes['.'][0].startswith('WARNING: . has more test sources than init-manifest reads'))
            deep = materialize({'src/test/a/b/c/Deep.java': CONTAINER_IT % 'Deep'}, Path(directory, 'deep'))
            with patch.object(init, 'MAX_TEST_DEPTH', 2):
                sources, complete = init._test_sources(deep, [init.MAX_TEST_BYTES])
            self.assertEqual((sources, complete), ({}, False))
            sources, complete = init._test_sources(deep, [init.MAX_TEST_BYTES])
            self.assertEqual((list(sources), complete), (['src/test/a/b/c/Deep.java'], True))

    def test_the_referrer_scan_is_linear(self):
        """Audit item 1: 2,000 files, 500 of them container tests. A scan that
        searched every file for each container class (about 7 s on a
        16-core host) fails the bound; the tokenized scan takes about 0.1 s."""
        body = ' '.join('Name%d' % i for i in range(100))
        sources = {'src/test/java/p/C%dTest.java' % i: 'class C%dTest { %s @Test void a() {} }' % (i, body)
                   for i in range(init.MAX_TEST_FILES - 500)}
        sources.update({'src/test/java/p/K%dIT.java' % i: CONTAINER_IT % ('K%dIT' % i) for i in range(500)})
        with tempfile.TemporaryDirectory() as directory:
            root = materialize({'pom.xml': pom('big')}, directory)
            started = time.monotonic()
            evidence = init._docker_evidence(root, '.', sources)
            elapsed = time.monotonic() - started
        self.assertEqual(evidence['phase'], ['500 integration tests start containers'])
        self.assertLess(elapsed, 3, elapsed)

    def test_the_test_source_scan_is_bounded(self):
        files = self.base({self.TESTS + 'T%d.java' % i: 'class T%d {}\n' % i for i in range(5)})
        with patch.object(init, 'MAX_TEST_FILES', 3):
            _, notes = self.propose(files)
        self.assertTrue(any(n.startswith('WARNING: . has more test sources than init-manifest reads') for n in notes))
        with tempfile.TemporaryDirectory() as directory, tempfile.TemporaryDirectory() as outside:
            root = materialize(self.base(), directory)
            Path(outside, 'LinkedIT.java').write_text(CONTAINER_IT % 'LinkedIT')
            (root / 'src' / 'test' / 'java' / 'linked').symlink_to(outside)
            self.assertEqual(init._docker_plan(root, ['.'])[0], {})
            sources, complete = init._test_sources(root, [init.MAX_TEST_BYTES])
            self.assertTrue(complete)
            self.assertFalse(any('linked' in path for path in sources), sources)


class AnonymousDockerHubPullTests(unittest.TestCase):
    """#1376: a review note when the required CI job likely pulls container
    images from Docker Hub anonymously: a verified module's tests start
    containers, and the job's workflow names no image-name override and runs
    no registry login. The warning is advice only."""

    TESTS = 'src/test/java/org/example/'
    CI = ('name: ci\non: [pull_request]\njobs:\n  build:\n    runs-on: ubuntu-latest\n'
          '    steps:\n      - run: ./mvnw -B verify\n')

    def base(self, workflow=None):
        files = {'pom.xml': pom('orders', ['org.junit.jupiter:junit-jupiter', 'org.testcontainers:postgresql']),
                 'src/main/java/org/example/Orders.java': 'package org.example;\nclass Orders {}\n',
                 self.TESTS + 'OrdersTest.java': 'package org.example;\nclass OrdersTest { @Test void a() {} }\n',
                 self.TESTS + 'OrdersIT.java': CONTAINER_IT % 'OrdersIT'}
        workflow = self.CI if workflow is None else workflow
        if workflow:
            files['.github/workflows/ci.yml'] = workflow
        return files

    def propose(self, files, **options):
        with tempfile.TemporaryDirectory() as directory:
            return init.propose_manifest('example/orders', materialize(files, directory), **options)

    def warning(self, notes):
        return next((n for n in notes if 'Docker Hub' in n and n.startswith('WARNING')), '')

    def test_container_tests_without_a_mirror_or_login_get_the_warning(self):
        manifest, notes = self.propose(self.base())
        warning = self.warning(notes)
        self.assertIn('build (ci.yml)', warning)
        self.assertIn('. (the Testcontainers dependencies org.testcontainers:postgresql; '
                      'tests that start containers)', warning)
        self.assertIn('TESTCONTAINERS_HUB_IMAGE_NAME_PREFIX', warning)
        self.assertIn('docker/login-action', warning)
        self.assertIn('docker login', warning)
        self.assertIn('docs/bring-your-own-repository.md#avoid-anonymous-docker-hub-pulls-in-required-ci', warning)
        # Advice only: the manifest is still proposed.
        self.assertEqual(manifest['merge']['required'], [{'context': 'build', 'appID': 15368}])

    def test_an_image_name_override_or_a_login_step_silences_the_warning(self):
        steps = '    steps:\n      - run: ./mvnw -B verify\n'
        variants = [
            # An image-name override on the job.
            'name: ci\non: [pull_request]\njobs:\n  build:\n    runs-on: ubuntu-latest\n'
            '    env:\n      TESTCONTAINERS_HUB_IMAGE_NAME_PREFIX: mirror.gcr.io/\n' + steps,
            # An override in the workflow's own environment.
            'name: ci\non: [pull_request]\nenv:\n  TESTCONTAINERS_HUB_IMAGE_NAME_PREFIX: mirror.gcr.io/\n'
            'jobs:\n  build:\n    runs-on: ubuntu-latest\n' + steps,
            # A registry login step in the job.
            'name: ci\non: [pull_request]\njobs:\n  build:\n    runs-on: ubuntu-latest\n'
            '    steps:\n      - uses: docker/login-action@v3\n        with:\n          username: u\n'
            '          password: p\n      - run: ./mvnw -B verify\n',
            'name: ci\non: [pull_request]\njobs:\n  build:\n    runs-on: ubuntu-latest\n'
            '    steps:\n      - run: docker login -u "$U" -p "$P"\n      - run: ./mvnw -B verify\n',
        ]
        for workflow in variants:
            _, notes = self.propose(self.base(workflow))
            self.assertFalse(self.warning(notes), workflow)

    def test_step_level_uses_lines_do_not_call_a_workflow(self):
        # A job of its own with step-level `uses:` lines still gets the
        # warning: only a job-level `uses:` calls a reusable workflow.
        plain = ('name: ci\non: [pull_request]\njobs:\n  build:\n    runs-on: ubuntu-latest\n'
                 '    steps:\n      - uses: actions/checkout@v4\n      - name: java\n'
                 '        uses: actions/setup-java@v4\n      - run: ./mvnw -B verify\n')
        self.assertTrue(self.warning(self.propose(self.base(plain))[1]))
        # A step sequence written without indentation puts `- uses:` at the job's level.
        flush = ('name: ci\non: [pull_request]\njobs:\n  build:\n    runs-on: ubuntu-latest\n'
                 '    steps:\n    - uses: actions/checkout@v4\n    - run: ./mvnw -B verify\n')
        self.assertTrue(self.warning(self.propose(self.base(flush))[1]))

    def test_a_devservices_override_covers_only_its_own_services_pulls(self):
        # A *_DEVSERVICES_IMAGE_NAME variable renames one service's image:
        # every service pull needs its own variable, and the variables cannot
        # cover the pulls they do not reach (Testcontainers, a container
        # image build).
        quarkus = {'pom.xml': pom('orders', QUARKUS + ['io.quarkus:quarkus-jdbc-postgresql',
                                                       'io.quarkus:quarkus-messaging-kafka']),
                   'src/main/java/org/example/Orders.java': 'package org.example;\nclass Orders {}\n',
                   self.TESTS + 'OrdersTest.java': 'package org.example;\nclass OrdersTest { @Test void a() {} }\n'}
        one_var = '    env:\n      QUARKUS_DATASOURCE_DEVSERVICES_IMAGE_NAME: mirror.gcr.io/library/postgres:18\n'
        two_vars = one_var + '      QUARKUS_KAFKA_DEVSERVICES_IMAGE_NAME: mirror.gcr.io/library/kafka:7\n'

        # One variable for two service pulls leaves Kafka's anonymous.
        files = dict(quarkus, **{'.github/workflows/ci.yml':
                                 self.CI.replace('    steps:', one_var + '    steps:')})
        _, notes = self.propose(files)
        warning = self.warning(notes)
        self.assertIn('a Kafka service', warning)
        self.assertIn('QUARKUS_DATASOURCE_DEVSERVICES_IMAGE_NAME', warning)

        # One variable each covers every pull the job makes.
        files['.github/workflows/ci.yml'] = self.CI.replace('    steps:', two_vars + '    steps:')
        _, notes = self.propose(files)
        self.assertFalse(self.warning(notes))

        # On the Testcontainers fixture a per-service variable cannot cover
        # the container pulls at all.
        _, notes = self.propose(self.base(self.CI.replace('    steps:', one_var + '    steps:')))
        self.assertIn('QUARKUS_DATASOURCE_DEVSERVICES_IMAGE_NAME', self.warning(notes))

    def test_a_reusable_workflow_job_is_checked_in_the_called_workflow(self):
        # A `uses` job has no env or steps of its own, and the caller's
        # environment does not reach the call: a local `uses: ./` target is
        # read inside the checkout and decides whether the pulls stay
        # anonymous.
        caller = ('name: ci\non: [pull_request]\njobs:\n  build:\n'
                  '    uses: ./.github/workflows/reusable.yml\n')
        reusable = ('name: reusable\non: [workflow_call]\njobs:\n  test:\n'
                    '    runs-on: ubuntu-latest\n    steps:\n'
                    '      - uses: docker/login-action@v3\n      - run: ./mvnw -B verify\n')
        files = self.base(caller)
        files['.github/workflows/reusable.yml'] = reusable
        _, notes = self.propose(files)
        self.assertFalse(self.warning(notes))

        # Without the login the call's anonymous pulls are reported on the
        # `uses` job.
        files['.github/workflows/reusable.yml'] = \
            reusable.replace('      - uses: docker/login-action@v3\n', '')
        _, notes = self.propose(files)
        self.assertIn('build (ci.yml)', self.warning(notes))

        # An override in the called workflow reaches the job's pulls; one in
        # the caller's own environment does not — the call never sees it.
        files['.github/workflows/reusable.yml'] = \
            ('name: reusable\non: [workflow_call]\n'
             'env:\n  TESTCONTAINERS_HUB_IMAGE_NAME_PREFIX: mirror.gcr.io/\n'
             'jobs:\n  test:\n    runs-on: ubuntu-latest\n'
             '    steps:\n      - run: ./mvnw -B verify\n')
        _, notes = self.propose(files)
        self.assertFalse(self.warning(notes))
        files['.github/workflows/reusable.yml'] = \
            ('name: reusable\non: [workflow_call]\njobs:\n  test:\n    runs-on: ubuntu-latest\n'
             '    steps:\n      - run: ./mvnw -B verify\n')
        files['.github/workflows/ci.yml'] = \
            ('name: ci\non: [pull_request]\n'
             'env:\n  TESTCONTAINERS_HUB_IMAGE_NAME_PREFIX: mirror.gcr.io/\n'
             'jobs:\n  build:\n    uses: ./.github/workflows/reusable.yml\n')
        _, notes = self.propose(files)
        self.assertIn('build (ci.yml)', self.warning(notes))

        # A call outside the checkout cannot be read, so the `uses` job is
        # judged on its own block and the warning stays.
        files['.github/workflows/ci.yml'] = \
            files['.github/workflows/ci.yml'].replace('./.github/workflows/reusable.yml',
                                                      'example/actions/.github/workflows/ci.yml@main')
        del files['.github/workflows/reusable.yml']
        _, notes = self.propose(files)
        self.assertIn('build (ci.yml)', self.warning(notes))

    def test_an_explicit_check_keeps_the_warning(self):
        # --check names the required context the proposal declares; the job
        # behind it is judged like any detected required check.
        manifest, notes = self.propose(self.base(), check='build')
        self.assertEqual(manifest['merge']['required'], [{'context': 'build', 'appID': 15368}])
        self.assertIn('build (ci.yml)', self.warning(notes))
        # An override on that job still silences it.
        with_prefix = self.CI.replace('    steps:',
                                      '    env:\n      TESTCONTAINERS_HUB_IMAGE_NAME_PREFIX: mirror.gcr.io/\n'
                                      '    steps:')
        _, notes = self.propose(self.base(with_prefix), check='build')
        self.assertFalse(self.warning(notes))
        # A check no detected job reports cannot be attributed to one.
        _, notes = self.propose(self.base(), check='some-other-check')
        self.assertFalse(self.warning(notes))

    def test_called_workflow_reads_never_change_the_required_check(self):
        # Reading a `uses` job's called workflow is advice: it has its own
        # budget and reads each file once, so a large called workflow, even
        # called by many jobs, never hides a later workflow from discovery
        # nor changes merge.required (#1516 audit).
        jobs = ''.join('  job%d:\n    uses: ./.github/workflows/reusable.yml\n' % i for i in range(10))
        files = self.base('name: ci\non: [pull_request]\njobs:\n' + jobs)
        files['.github/workflows/reusable.yml'] = (
            'name: reusable\non: [workflow_call]\njobs:\n  hi:\n    runs-on: ubuntu-latest\n'
            '    steps:\n      - run: echo hi\n# ' + 'x' * 220000 + '\n')
        files['.github/workflows/z.yml'] = self.CI
        manifest, notes = self.propose(files)
        self.assertEqual(manifest['merge']['required'], [{'context': 'build', 'appID': 15368}])
        self.assertIn('build (z.yml)', self.warning(notes))
        _, notes = self.propose(files, check='build')
        self.assertIn('build (z.yml)', self.warning(notes))
        # Distinct called files are charged to the advisory budget, never to
        # discovery: ten 150 kB called workflows fit discovery's budget, and
        # reading each again for advice must not push z.yml out of it.
        del files['.github/workflows/reusable.yml']
        for i in range(10):
            files['.github/workflows/reusable%d.yml' % i] = (
                'name: reusable\non: [workflow_call]\njobs:\n  hi:\n    runs-on: ubuntu-latest\n'
                '    steps:\n      - run: echo hi\n# ' + 'x' * 150000 + '\n')
        files['.github/workflows/ci.yml'] = 'name: ci\non: [pull_request]\njobs:\n' + ''.join(
            '  job%d:\n    uses: ./.github/workflows/reusable%d.yml\n' % (i, i) for i in range(10))
        manifest, notes = self.propose(files)
        self.assertEqual(manifest['merge']['required'], [{'context': 'build', 'appID': 15368}])
        self.assertIn('build (z.yml)', self.warning(notes))

    def test_a_called_test_job_is_judged_on_its_own_effective_environment(self):
        # Only the called jobs that run tests decide, each with the called
        # workflow's env plus its own block; comments, and a sibling job's
        # login or prefix, cover nothing (#1516 audit).
        files = self.base('name: ci\non: [pull_request]\njobs:\n  build:\n'
                          '    uses: ./.github/workflows/reusable.yml\n')
        test_job = '  test:\n    runs-on: ubuntu-latest\n    steps:\n      - run: ./mvnw -B verify\n'
        variants = [
            test_job + '# docker login\n',
            test_job + '      # TESTCONTAINERS_HUB_IMAGE_NAME_PREFIX: mirror.gcr.io/\n',
            test_job + '      - run: echo hi  # docker login\n',
            test_job + '  publish:\n    runs-on: ubuntu-latest\n    steps:\n'
                       '      - uses: docker/login-action@v3\n      - run: docker push example/orders\n',
            test_job + '  publish:\n    runs-on: ubuntu-latest\n'
                       '    env:\n      TESTCONTAINERS_HUB_IMAGE_NAME_PREFIX: mirror.gcr.io/\n'
                       '    steps:\n      - run: echo publish\n',
        ]
        for jobs in variants:
            files['.github/workflows/reusable.yml'] = 'name: reusable\non: [workflow_call]\njobs:\n' + jobs
            _, notes = self.propose(files)
            self.assertIn('build (ci.yml)', self.warning(notes), jobs)
        # The test job's own login, or the called workflow's env, still covers it.
        for jobs, env in ((test_job.replace('    steps:\n', '    steps:\n      - uses: docker/login-action@v3\n'), ''),
                          (test_job, 'env:\n  TESTCONTAINERS_HUB_IMAGE_NAME_PREFIX: mirror.gcr.io/\n')):
            files['.github/workflows/reusable.yml'] = 'name: reusable\non: [workflow_call]\n' + env + 'jobs:\n' + jobs
            _, notes = self.propose(files)
            self.assertFalse(self.warning(notes), jobs)
        # A trailing comment never counts in the caller's own job either.
        _, notes = self.propose(self.base(self.CI + '# docker login\n'))
        self.assertIn('build (ci.yml)', self.warning(notes))
        # In a block scalar the shell decides: a quoted or escaped `#` is
        # text, so the login after it counts.
        for line in ('echo " # authenticate"; docker login -u "$U" -p "$P"',
                     "echo '#' && docker login -u \"$U\" -p \"$P\"",
                     'echo \\ #; docker login -u "$U" -p "$P"'):
            step = '      - run: |\n          %s\n' % line
            _, notes = self.propose(self.base(self.CI.replace('    steps:\n', '    steps:\n' + step)))
            self.assertFalse(self.warning(notes), line)
        # A quoted YAML scalar is decoded first, then the shell reads it: an
        # unquoted `#` starting a word still comments out the login.
        for step in ('      - run: "echo # authenticate; docker login -u u -p p"\n',
                     "      - run: 'echo # docker login'\n",
                     '      - run: "echo # docker login"\n',
                     '      - run: "echo \\x23 x; docker login"\n',
                     '      - run: "echo\n          # docker login"\n',
                     '      - run: >\n          echo hi # note\n          docker login -u u -p p\n',
                     '      - run: echo hi;# note\n'
                     '          docker login -u u -p p\n'):
            _, notes = self.propose(self.base(self.CI.replace('    steps:\n', '    steps:\n' + step)))
            self.assertIn('build (ci.yml)', self.warning(notes), step)
        # A `#` the shell quotes is text: the login after it runs.
        for step in ("      - run: echo '#' && docker login -u u -p p\n",
                     '      - run: "echo \'#\' && docker login -u u -p p"\n',
                     "      - run: 'echo \"#\" && docker login -u u -p p'\n",
                     "      - run: 'echo ''#'' && docker login -u u -p p'\n",
                     '      - run: >\n          echo hi\n          && docker login -u u -p p\n'):
            _, notes = self.propose(self.base(self.CI.replace('    steps:\n', '    steps:\n' + step)))
            self.assertFalse(self.warning(notes), step)
        # An unescaped blank before `#` starts a comment, even after an
        # escape; and in a plain YAML scalar ` #` always does, quotes and
        # backslashes notwithstanding: the login never reaches the shell.
        for step in ('      - run: |\n          echo \\  # docker login\n',
                     '      - run: echo \\ #; docker login -u u -p p\n',
                     '      - run: echo " # authenticate"; docker login -u u -p p\n'):
            _, notes = self.propose(self.base(self.CI.replace('    steps:\n', '    steps:\n' + step)))
            self.assertIn('build (ci.yml)', self.warning(notes), step)

    def step_warning(self, step):
        return self.warning(self.propose(self.base(self.CI.replace('    steps:\n', '    steps:\n' + step)))[1])

    def test_login_words_as_arguments_do_not_log_in(self):
        # `docker login` must be the command, not words another command
        # prints (#1516 audit round 5); each control on its own.
        self.assertIn('build (ci.yml)', self.step_warning('      - run: echo "docker" "login"\n'))
        self.assertIn('build (ci.yml)', self.step_warning("      - run: printf '%s\\n' docker login\n"))
        self.assertIn('build (ci.yml)', self.step_warning('      - run: echo docker login\n'))
        self.assertIn('build (ci.yml)', self.step_warning('      - run: env "docker" login-helper\n'))
        # A shell's -c script earns nothing by the allowlist (#1516 round 9).
        self.assertIn('build (ci.yml)', self.step_warning('      - run: bash -c "docker login -u u -p p"\n'))
        self.assertIn('build (ci.yml)', self.step_warning('      - run: python3 -c "docker login"\n'))
        # Positive controls: the command after a wrapper or a pipe.
        self.assertFalse(self.step_warning('      - run: sudo -E docker login -u u -p p\n'))
        self.assertFalse(self.step_warning('      - run: echo "$P" | docker login -u u --password-stdin\n'))

    def test_lookups_no_execute_shells_and_control_words(self):
        # Round 6 (#1516 audit), each case on its own, on the final warning:
        # a lookup or a shell that only reads its script runs no login ...
        self.assertIn('build (ci.yml)', self.step_warning('      - run: command -v docker login\n'))
        self.assertIn('build (ci.yml)', self.step_warning('      - run: bash -nc "docker login"\n'))
        self.assertIn('build (ci.yml)', self.step_warning('      - run: type docker login\n'))
        self.assertIn('build (ci.yml)', self.step_warning('      - run: sudo --unknown-option docker login\n'))
        self.assertIn('build (ci.yml)', self.step_warning('      - run: echo hi || docker login -u u -p p\n'))
        # ... and reserved words and grouping earn nothing by the allowlist
        # (#1516 round 9), though Bash runs the login.
        self.assertIn('build (ci.yml)', self.step_warning('      - run: if docker login -u u -p p; then true; fi\n'))
        self.assertIn('build (ci.yml)', self.step_warning('      - run: "{ docker login -u u -p p; }"\n'))
        # A loop body never counts, even one that runs: the warning stays.
        self.assertIn('build (ci.yml)', self.step_warning(
            '      - run: |\n          while true; do\n            docker login -u u -p p\n'
            '            break\n          done\n'))

    def test_audit_round_7_logins_off_every_path(self):
        # Docker is never called: the warning stays, as `run: |` blocks.
        for script in ('true || ( docker login -u u -p p )', 'true ||\n          docker login -u u -p p',
                       'true || { :; docker login -u u -p p; }', 'if false; then docker login -u u -p p; fi'):
            self.assertIn('build (ci.yml)', self.step_warning('      - run: |\n          %s\n' % script), script)
        # Positive control: the script's last `&&` list counts. A group
        # earns nothing by the allowlist (#1516 round 9).
        self.assertFalse(self.step_warning('      - run: |\n          true && docker login -u u -p p\n'))
        for script in ('( docker login -u u -p p )', '{\n            docker login -u u -p p\n          }'):
            self.assertIn('build (ci.yml)', self.step_warning('      - run: |\n          %s\n' % script), script)

    def test_audit_round_8_logins(self):
        # Docker is never called on a successful run: the warning stays.
        for script in ('false && docker login -u u -p p || true', 'echo $(true) docker login -u u -p p',
                       'echo `true` docker login -u u -p p', 'echo $(true) bash -c "docker login -u u -p p"',
                       'set -n; docker login -u u -p p', 'true || echo nope; ; docker login -u u -p p',
                       'false && docker login -u u -p p; true'):
            self.assertIn('build (ci.yml)', self.step_warning('      - run: |\n          %s\n' % script), script)
        # Positive control: the last list's && item. A substitution's body
        # earns nothing by the allowlist (#1516 round 9).
        self.assertFalse(self.step_warning('      - run: |\n          true && docker login -u u -p p\n'))
        self.assertIn('build (ci.yml)', self.step_warning('      - run: |\n          echo "$(docker login -u u -p p)"\n'))

    def test_audit_round_9_logins(self):
        # Docker is never called on a successful run: the warning stays.
        for script in ('false && { docker login -u u -p p; }; true', 'false && (docker login -u u -p p); true',
                       'exit 0; docker login -u u -p p', 'echo "$(false && docker login -u u -p p)"'):
            self.assertIn('build (ci.yml)', self.step_warning('      - run: |\n          %s\n' % script), script)
        # set -n that never runs (behind `||`, in a subshell): Bash logs in,
        # but the prefix stops at that list, so the warning stays (failing
        # closed). `set --` only sets arguments: the login counts.
        for script in ('true || set -n; docker login -u u -p p', '(set -n); docker login -u u -p p'):
            self.assertIn('build (ci.yml)', self.step_warning('      - run: |\n          %s\n' % script), script)
        self.assertFalse(self.step_warning('      - run: |\n          set -- -n; docker login -u u -p p\n'))

    def test_audit_round_10_logins(self):
        # Builtins before the login: the warning stays.
        for script in ('command exit 0', 'builtin exit 0', 'X=1 exit 0', 'builtin set -n', 'trap "exit 0" DEBUG'):
            self.assertIn('build (ci.yml)', self.step_warning(
                '      - run: |\n          %s; docker login -u u -p p\n' % script), script)
            self.assertIn('build (ci.yml)', self.step_warning(
                '      - run: |\n          true && %s && docker login -u u -p p\n' % script), script)
        # Positive control: safe builtins and externals first.
        self.assertFalse(self.step_warning('      - run: cd /; set -eu; mkdir -p d; docker login -u u -p p\n'))

    def test_yaml_placement_axis(self):
        # Round 10: only a step's own `run:` value logs in, and only in bash
        # or sh; the login in name:, env: or with: or under another shell
        # (`bash -n {0}` reads the script without running it) does not.
        placements = {
            'name': '      - name: docker login -u u -p p\n        run: echo hi\n',
            'env': '      - env:\n          LOGIN: docker login -u u -p p\n        run: echo hi\n',
            'with': '      - uses: actions/checkout@v4\n        with:\n          run: docker login -u u -p p\n',
            'run': '      - run: docker login -u u -p p\n',
            'run-bash': '      - shell: bash\n        run: docker login -u u -p p\n',
            'run-bash-n': '      - shell: bash -n {0}\n        run: docker login -u u -p p\n',
        }
        for name, step in placements.items():
            self.assertEqual(bool(self.step_warning(step)), name not in ('run', 'run-bash'), name)

    def test_audit_round_11_logins(self):
        # A leading redirection or a dynamic name before the login: the
        # warning stays.
        for script in ('>/dev/null exit 0', 'e=exit; $e 0', 'e=exit; ${e} 0'):
            self.assertIn('build (ci.yml)', self.step_warning(
                '      - run: |\n          %s; docker login -u u -p p\n' % script), script)

    def test_audit_round_12_logins(self):
        # A builtin behind a joined redirection: the warning stays; the
        # spaced form too. A safe command behind one keeps the credit.
        for script in ('exit>/dev/null', 'exit</dev/null', 'exit&>/dev/null', 'exit >/dev/null'):
            self.assertIn('build (ci.yml)', self.step_warning(
                '      - run: |\n          %s; docker login -u u -p p\n' % script), script)
        self.assertFalse(self.step_warning('      - run: |\n          true>/dev/null; docker login -u u -p p\n'))

    def test_audit_round_14_logins(self):
        # `\2>` and `''2>` make 2 an argument of exit (`exit 2`); a bare
        # 2> before a safe command keeps the credit.
        for script in ('exit \\2>/dev/null', "exit ''2>/dev/null"):
            self.assertIn('build (ci.yml)', self.step_warning(
                "      - run: |\n          %s; docker login -u u -p p\n" % script), script)
        self.assertFalse(self.step_warning('      - run: |\n          true 2>/dev/null; docker login -u u -p p\n'))

    def test_audit_round_13_logins(self):
        # Chained adjacent redirections and a variable descriptor before a
        # builtin: the warning stays; before a safe command the login counts.
        for script in ('2>&1>/dev/null exit', '{fd}>/dev/null exit', '2>&1 >/dev/null exit',
                       '>/dev/null 2>&1 exit', '2>&1>x exit', '{fd}>x exit'):
            self.assertIn('build (ci.yml)', self.step_warning(
                '      - run: |\n          %s; docker login -u u -p p\n' % script), script)
        for script in ('2>&1>/dev/null true', '{fd}>/dev/null true'):
            self.assertFalse(self.step_warning('      - run: |\n          %s; docker login -u u -p p\n' % script))

    def test_skippable_steps_and_shell_defaults_axis(self):
        # Round 11: a login step with `if:` or continue-on-error may not log
        # in; shell defaults of the job or the workflow, in block or flow
        # style, other than bash or sh leave every run: without credit.
        login = '      - run: docker login -u u -p p\n'
        for key in ('if: false', 'continue-on-error: true'):
            self.assertIn('build (ci.yml)', self.step_warning(
                '      - %s\n        run: docker login -u u -p p\n' % key), key)
        for shell, warns in (('bash -n {0}', True), ('bash', False), ('sh', False), ('pwsh', True)):
            job_block = self.CI.replace('    steps:\n', '    defaults:\n      run:\n        shell: %s\n'
                                        '    steps:\n%s' % (shell, login))
            job_flow = self.CI.replace('    steps:\n', '    defaults: {run: {shell: "%s"}}\n    steps:\n%s'
                                       % (shell, login))
            workflow_block = self.CI.replace('jobs:\n', 'defaults:\n  run:\n    shell: %s\njobs:\n' % shell) \
                .replace('    steps:\n', '    steps:\n' + login)
            workflow_flow = self.CI.replace('jobs:\n', 'defaults: {run: {shell: "%s"}}\njobs:\n' % shell) \
                .replace('    steps:\n', '    steps:\n' + login)
            for name, text in (('job-block', job_block), ('job-flow', job_flow),
                               ('workflow-block', workflow_block), ('workflow-flow', workflow_flow)):
                notes = self.propose(self.base(text))[1]
                self.assertEqual(bool(self.warning(notes)), warns, (shell, name))

    def test_run_and_uses_count_only_as_step_keys(self):
        # A `run:` or `uses:` nested under env: or with: is data (#1516
        # audit round 5); each control on its own.
        self.assertIn('build (ci.yml)', self.step_warning(
            '      - env:\n          run: docker login -u u -p p\n        run: echo hello\n'))
        self.assertIn('build (ci.yml)', self.step_warning(
            '      - uses: actions/github-script@v7\n        with:\n          run: docker login -u u -p p\n'))
        self.assertIn('build (ci.yml)', self.step_warning(
            '      - run: echo hello\n        with:\n          uses: docker/login-action@v3\n'))
        # Positive control: the same login as the step's own key.
        self.assertFalse(self.step_warning('      - env:\n          X: y\n        run: docker login -u u -p p\n'))

    def test_a_called_workflow_read_whole_or_not_at_all(self):
        # A called workflow larger than MAX_READ is not judged on a cut text:
        # the jobs after the cut (here the uncovered test job) would vanish
        # and a login before it would silence the warning.
        files = self.base('name: ci\non: [pull_request]\njobs:\n  build:\n'
                          '    uses: ./.github/workflows/reusable.yml\n')
        files['.github/workflows/reusable.yml'] = (
            'name: reusable\non: [workflow_call]\njobs:\n'
            '  setup:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: docker/login-action@v3\n'
            '      - run: ./mvnw -B verify\n'
            + '#' + ' ' * init.MAX_READ + '\n'
            '  test:\n    runs-on: ubuntu-latest\n    steps:\n      - run: ./mvnw -B verify\n')
        self.assertIn('build (ci.yml)', self.warning(self.propose(files)[1]))

    def test_an_unreadable_called_job_keeps_the_call_uncovered(self):
        # A called job written as a flow mapping is skipped by the scan
        # (#1483): the readable job's login cannot prove the call covered.
        files = self.base('name: ci\non: [pull_request]\njobs:\n  build:\n'
                          '    uses: ./.github/workflows/reusable.yml\n')
        files['.github/workflows/reusable.yml'] = (
            'name: reusable\non: [workflow_call]\njobs:\n'
            '  unit:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: docker/login-action@v3\n'
            '      - run: ./mvnw -B verify\n'
            '  integration: {runs-on: ubuntu-latest, steps: [{run: ./mvnw -B verify}]}\n')
        self.assertIn('build (ci.yml)', self.warning(self.propose(files)[1]))

    def test_a_nested_local_call_is_judged_inside_its_workflow(self):
        files = self.base('name: ci\non: [pull_request]\njobs:\n  build:\n'
                          '    uses: ./.github/workflows/outer.yml\n')
        files['.github/workflows/outer.yml'] = ('name: outer\non: [workflow_call]\njobs:\n'
                                                '  inner:\n    uses: ./.github/workflows/inner.yml\n')
        test_job = '  test:\n    runs-on: ubuntu-latest\n    steps:\n%s      - run: ./mvnw -B verify\n'
        files['.github/workflows/inner.yml'] = ('name: inner\non: [workflow_call]\njobs:\n'
                                                + test_job % '      - uses: docker/login-action@v3\n')
        self.assertFalse(self.warning(self.propose(files)[1]))
        files['.github/workflows/inner.yml'] = 'name: inner\non: [workflow_call]\njobs:\n' + test_job % ''
        self.assertIn('build (ci.yml)', self.warning(self.propose(files)[1]))
        # An unreadable nested call stays uncovered.
        del files['.github/workflows/inner.yml']
        self.assertIn('build (ci.yml)', self.warning(self.propose(files)[1]))
        # A cycle ends at the depth bound and stays uncovered.
        files['.github/workflows/outer.yml'] = ('name: outer\non: [workflow_call]\njobs:\n'
                                                '  again:\n    uses: ./.github/workflows/outer.yml\n')
        self.assertIn('build (ci.yml)', self.warning(self.propose(files)[1]))

    def _wide_chain(self, width, login=True):
        """build calls a.yml; a, b and c each hold width jobs calling the
        next file; d holds width test jobs (each with a login when login)."""
        files = self.base('name: ci\non: [pull_request]\njobs:\n  build:\n'
                          '    uses: ./.github/workflows/a.yml\n')
        for name, nxt in (('a', 'b'), ('b', 'c'), ('c', 'd')):
            files['.github/workflows/%s.yml' % name] = (
                'name: %s\non: [workflow_call]\njobs:\n' % name
                + ''.join('  j%d:\n    uses: ./.github/workflows/%s.yml\n' % (i, nxt) for i in range(width)))
        step = '      - uses: docker/login-action@v3\n' if login else ''
        files['.github/workflows/d.yml'] = (
            'name: d\non: [workflow_call]\njobs:\n'
            + ''.join('  t%d:\n    runs-on: ubuntu-latest\n    steps:\n%s      - run: ./mvnw -B verify\n'
                      % (i, step) for i in range(width)))
        return files

    def _count_analyses(self, files):
        """propose_manifest's notes and how often each called workflow's job
        section was scanned, keyed by its `name:` line (#1516 audit)."""
        counts, real = {}, init._job_blocks

        def counting(text):
            first = text.split('\n', 1)[0]
            counts[first] = counts.get(first, 0) + 1
            return real(text)

        with patch.object(init, '_job_blocks', counting):
            _, notes = self.propose(files)
        return notes, counts

    def test_shared_called_workflows_are_analysed_once_per_depth(self):
        # Eight jobs per level each calling the next file used to analyse d
        # 8^3 times; the result is memoized per (file, remaining depth).
        notes, counts = self._count_analyses(self._wide_chain(8))
        self.assertFalse(self.warning(notes))
        for name in 'abcd':
            self.assertEqual(counts.get('name: %s' % name), 1, (name, counts))
        notes, _ = self._count_analyses(self._wide_chain(8, login=False))
        self.assertIn('build (ci.yml)', self.warning(notes))
        # One file reached at two depths is analysed once at each: a calls b
        # and c, and c calls b again.
        files = self.base('name: ci\non: [pull_request]\njobs:\n  build:\n'
                          '    uses: ./.github/workflows/a.yml\n')
        test = '  t:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: docker/login-action@v3\n' \
               '      - run: ./mvnw -B verify\n'
        files['.github/workflows/a.yml'] = ('name: a\non: [workflow_call]\njobs:\n'
                                            '  x:\n    uses: ./.github/workflows/b.yml\n'
                                            '  y:\n    uses: ./.github/workflows/c.yml\n')
        files['.github/workflows/c.yml'] = ('name: c\non: [workflow_call]\njobs:\n'
                                            + ''.join('  z%d:\n    uses: ./.github/workflows/b.yml\n' % i
                                                      for i in range(4)))
        files['.github/workflows/b.yml'] = 'name: b\non: [workflow_call]\njobs:\n' + test
        notes, counts = self._count_analyses(files)
        self.assertFalse(self.warning(notes))
        self.assertEqual(counts.get('name: b'), 2, counts)
        self.assertEqual(counts.get('name: c'), 1, counts)

    def test_called_workflow_analysis_is_bounded_and_fails_closed(self):
        # Past the per-run bound on called jobs analysed, the call is not
        # covered, even though every called test job logs in.
        files = self._wide_chain(8)
        with patch.object(init, 'MAX_CALLED_JOBS', 10):
            notes, _ = self._count_analyses(files)
        self.assertIn('build (ci.yml)', self.warning(notes))
        # Within the bound the same tree is covered.
        with patch.object(init, 'MAX_CALLED_JOBS', 33):
            notes, _ = self._count_analyses(files)
        self.assertFalse(self.warning(notes))

    def test_a_check_naming_a_called_job_is_judged_on_that_job(self):
        # "<caller> / <called job>" is reported by the called job's runner
        # only: its own coverage decides, not the call's aggregate (#1516).
        files = self.base('name: ci\non: [pull_request]\njobs:\n  build:\n'
                          '    uses: ./.github/workflows/reusable.yml\n')
        files['.github/workflows/reusable.yml'] = (
            'name: reusable\non: [workflow_call]\njobs:\n'
            '  unit:\n    runs-on: ubuntu-latest\n'
            '    steps:\n      - uses: docker/login-action@v3\n      - run: ./mvnw -B verify\n'
            '  integration:\n    name: Integration\n    runs-on: ubuntu-latest\n'
            '    steps:\n      - run: ./mvnw -B verify\n')
        _, notes = self.propose(files, check='build / unit')
        self.assertFalse(self.warning(notes))
        # The called job's name names it too, and an uncovered job warns.
        for check in ('build / integration', 'build / Integration'):
            _, notes = self.propose(files, check=check)
            self.assertIn('build (ci.yml)', self.warning(notes), check)
        # An unknown called job, or the caller's placeholder context, keeps
        # the call's aggregate: integration is uncovered, so it warns.
        for check in ('build / other', None):
            _, notes = self.propose(files, check=check) if check else self.propose(files)
            self.assertIn('build (ci.yml)', self.warning(notes), check)

    def test_a_called_job_check_uses_real_contexts_before_id_aliases(self):
        files = self.base('name: ci\non: [pull_request]\njobs:\n  build:\n    name: Build / Linux\n'
                          '    uses: ./.github/workflows/reusable.yml\n')
        login = '      - uses: docker/login-action@v3\n'
        files['.github/workflows/reusable.yml'] = (
            'name: reusable\non: [workflow_call]\njobs:\n'
            # id "unit", reported as "Prepare": covered.
            '  unit:\n    name: Prepare\n    runs-on: ubuntu-latest\n'
            '    steps:\n' + login + '      - run: ./mvnw -B verify\n'
            # Reported as "unit": not covered; the id alias must not shadow it.
            '  tests:\n    name: unit\n    runs-on: ubuntu-latest\n'
            '    steps:\n      - run: ./mvnw -B verify\n'
            # A matrix job reports one context per combination: covered.
            '  matrixed:\n    runs-on: ubuntu-latest\n'
            '    strategy:\n      matrix:\n        java: [17, 21]\n'
            '    steps:\n' + login + '      - run: ./mvnw -B verify\n')
        # The caller's name contains the separator: its whole name is the prefix.
        for check, warns in (('Build / Linux / unit', True), ('Build / Linux / Prepare', False),
                             ('Build / Linux / matrixed (17)', False), ('Build / Linux / matrixed (21)', False),
                             ('build / Prepare', False), ('Build / Linux / other', True)):
            manifest, notes = self.propose(files, check=check)
            self.assertEqual(manifest['merge']['required'], [{'context': check, 'appID': 15368}])
            self.assertEqual(bool(self.warning(notes)), warns, check)

    def test_a_known_called_context_beats_a_shorter_caller_prefix(self):
        # Callers "Build / Linux" (uncovered) and "Build / Linux / arm64"
        # (its unit job logs in): "Build / Linux / arm64 / unit" is the
        # second's known context, not the first's unknown "arm64 / unit".
        files = self.base('name: ci\non: [pull_request]\njobs:\n'
                          '  linux:\n    name: Build / Linux\n    uses: ./.github/workflows/plain.yml\n'
                          '  arm:\n    name: Build / Linux / arm64\n    uses: ./.github/workflows/login.yml\n')
        job = '  unit:\n    runs-on: ubuntu-latest\n    steps:\n%s      - run: ./mvnw -B verify\n'
        files['.github/workflows/plain.yml'] = 'name: plain\non: [workflow_call]\njobs:\n' + job % ''
        files['.github/workflows/login.yml'] = ('name: login\non: [workflow_call]\njobs:\n'
                                                + job % '      - uses: docker/login-action@v3\n')
        self.assertFalse(self.warning(self.propose(files, check='Build / Linux / arm64 / unit')[1]))
        self.assertIn('linux (ci.yml)', self.warning(self.propose(files, check='Build / Linux / unit')[1]))
        # An unknown called job falls back to the longest caller prefix.
        self.assertFalse(self.warning(self.propose(files, check='Build / Linux / arm64 / other')[1]))

    def test_devservices_overrides_match_service_identities_not_counts(self):
        # A variable for an unrelated service (Redis) does not cover Kafka,
        # even when the number of variables equals the number of services.
        quarkus = {'pom.xml': pom('orders', QUARKUS + ['io.quarkus:quarkus-jdbc-postgresql',
                                                       'io.quarkus:quarkus-messaging-kafka']),
                   'src/main/java/org/example/Orders.java': 'package org.example;\nclass Orders {}\n',
                   self.TESTS + 'OrdersTest.java': 'package org.example;\nclass OrdersTest { @Test void a() {} }\n'}
        env = ('    env:\n      QUARKUS_DATASOURCE_DEVSERVICES_IMAGE_NAME: mirror.gcr.io/library/postgres:18\n'
               '      QUARKUS_REDIS_DEVSERVICES_IMAGE_NAME: mirror.gcr.io/library/redis:7\n')
        files = dict(quarkus, **{'.github/workflows/ci.yml': self.CI.replace('    steps:', env + '    steps:')})
        _, notes = self.propose(files)
        self.assertIn('a Kafka service', self.warning(notes))
        # Kafka's own variable, without PostgreSQL's, leaves the datasource uncovered.
        env = '    env:\n      QUARKUS_KAFKA_DEVSERVICES_IMAGE_NAME: mirror.gcr.io/library/kafka:7\n' \
              '      QUARKUS_REDIS_DEVSERVICES_IMAGE_NAME: mirror.gcr.io/library/redis:7\n'
        files['.github/workflows/ci.yml'] = self.CI.replace('    steps:', env + '    steps:')
        self.assertTrue(self.warning(self.propose(files)[1]))

    def test_an_explicit_check_prefers_the_exact_context_and_reaches_called_jobs(self):
        # --check build names the job reporting "build" even when an earlier
        # job has the id build: only the latter's prefix must not decide.
        workflow = ('name: ci\non: [pull_request]\njobs:\n'
                    '  build:\n    name: Prepare\n    runs-on: ubuntu-latest\n'
                    '    steps:\n      - run: echo prepare\n'
                    '  tests:\n    name: build\n    runs-on: ubuntu-latest\n'
                    '    env:\n      TESTCONTAINERS_HUB_IMAGE_NAME_PREFIX: mirror.gcr.io/\n'
                    '    steps:\n      - run: ./mvnw -B verify\n')
        _, notes = self.propose(self.base(workflow), check='build')
        self.assertFalse(self.warning(notes))
        # A reusable workflow's "<caller> / <called job>" context is the
        # caller's: the warning the placeholder got stays with the real name.
        files = self.base('name: ci\non: [pull_request]\njobs:\n  build:\n'
                          '    uses: ./.github/workflows/reusable.yml\n')
        files['.github/workflows/reusable.yml'] = (
            'name: reusable\non: [workflow_call]\njobs:\n  test:\n    runs-on: ubuntu-latest\n'
            '    steps:\n      - run: ./mvnw -B verify\n')
        self.assertIn('build (ci.yml)', self.warning(self.propose(files)[1]))
        manifest, notes = self.propose(files, check='build / test')
        self.assertEqual(manifest['merge']['required'], [{'context': 'build / test', 'appID': 15368}])
        self.assertIn('build (ci.yml)', self.warning(notes))
        # A context no job reports names no job: neither a plain one (an
        # unnamed caller has no name to match) nor another caller's.
        for check in ('external', 'external / test'):
            manifest, notes = self.propose(files, check=check)
            self.assertEqual(manifest['merge']['required'], [{'context': check, 'appID': 15368}])
            self.assertFalse(self.warning(notes))

    def test_an_override_in_another_job_does_not_silence_the_required_one(self):
        # Jobs run on separate runners: the required job's pulls stay
        # anonymous whatever another job logs into or prefixes.
        workflow = ('name: ci\non: [pull_request]\njobs:\n  build:\n    runs-on: ubuntu-latest\n'
                    '    steps:\n      - run: ./mvnw -B verify\n'
                    '  login:\n    runs-on: ubuntu-latest\n'
                    '    env:\n      TESTCONTAINERS_HUB_IMAGE_NAME_PREFIX: mirror.gcr.io/\n'
                    '    steps:\n      - run: docker login\n')
        _, notes = self.propose(self.base(workflow))
        self.assertIn('build (ci.yml)', self.warning(notes))

    def test_no_container_pulls_means_no_warning(self):
        files = {'pom.xml': pom('orders', ['org.junit.jupiter:junit-jupiter']),
                 'src/main/java/org/example/Orders.java': 'package org.example;\nclass Orders {}\n',
                 self.TESTS + 'OrdersTest.java': 'package org.example;\nclass OrdersTest { @Test void a() {} }\n',
                 '.github/workflows/ci.yml': self.CI}
        _, notes = self.propose(files)
        self.assertFalse(self.warning(notes))
        # And without a pull request job there is no workflow to check.
        _, notes = self.propose(self.base(workflow=''))
        self.assertFalse(self.warning(notes))

    def test_a_frameworks_container_services_count_as_pulls(self):
        _, notes = GoldenProposalTests().propose('quarkus-super-heroes')
        warning = self.warning(notes)
        self.assertIn('build-test (simple-build-test.yml)', warning)
        self.assertIn('rest-villains (Quarkus Dev Services)', warning)
        self.assertIn('rest-heroes (Quarkus Dev Services)', warning)
        self.assertIn('rest-fights (a MongoDB service; a Kafka service)', warning)


class ReportCaseBoundTests(unittest.TestCase):
    """#1303 item 6, #1868: a proposal's tests against the runner's case bound."""

    def test_static_case_count_counts_inherited_tests_and_skips_abstract_classes(self):
        sources = {'a/UIResourceTests.java': 'class UIResourceTests {\n@Test void a() {}\n@ParameterizedTest void b() {}\n}',
                   'a/UIResourceIT.java': 'class UIResourceIT extends UIResourceTests {}',
                   'a/Base.java': 'abstract class Base { @Test void c() {} }',
                   'a/Child.java': 'class Child extends Base { @RepeatedTest(3) void d() {} }'}
        self.assertEqual(init._test_cases(sources), 2 + 2 + 2)

    def test_proposals_near_or_over_the_bound_are_flagged(self):
        def notes_for(count):
            body = ''.join('@Test void t%d() {}\n' % i for i in range(count))
            files = {'pom.xml': pom('big'), 'src/test/java/BigTest.java': 'class BigTest {\n%s}\n' % body}
            with tempfile.TemporaryDirectory() as directory:
                return init.propose_manifest('example/big', materialize(files, directory))[1]
        near, over = init.NEAR_REPORT_CASES + 1, init.MAX_REPORT_CASES + 1
        self.assertFalse(any('test cases' in n for n in notes_for(init.NEAR_REPORT_CASES)))
        self.assertTrue(any('at least %d test cases' % near in n and not n.startswith('WARNING') for n in notes_for(near)))
        self.assertFalse(any(n.startswith('WARNING') and 'test cases' in n for n in notes_for(init.MAX_REPORT_CASES)))
        self.assertTrue(any(n.startswith('WARNING: the verified modules have at least %d test cases' % over)
                            for n in notes_for(over)))

    def test_python_static_case_count_follows_pytest_discovery(self):
        files = {'tests/test_a.py': 'def test_one():\n    pass\nasync def test_two():\n    pass\n'
                                    'class TestX:\n    def test_three(self):\n        pass\n    def helper(self):\n        pass\n',
                 'pkg/b_test.py': '  def   test_four (self): pass\n',
                 'pkg/helpers.py': 'def test_not_collected(): pass\n',
                 'tests/conftest.py': 'def test_fixture(): pass\n',
                 'tests/test_c.py': 'x = "def test_in_string(): no"  # def test_comment():\n'}
        with tempfile.TemporaryDirectory() as directory:
            root = materialize(files, directory)
            self.assertEqual(init._python_test_cases(Path(root), sorted(files)), 4)

    def test_python_proposals_report_the_case_count_against_the_bound(self):
        def notes_for(count):
            body = ''.join('def test_%d():\n    pass\n' % i for i in range(count))
            files = {'pyproject.toml': '[project]\nname = "big"\n[tool.pytest.ini_options]\n',
                     'tests/__init__.py': '', 'tests/test_big.py': body}
            with tempfile.TemporaryDirectory() as directory:
                return [n for n in init.propose_manifest('example/big', materialize(files, directory))[1]
                        if 'test functions' in n]
        self.assertEqual(notes_for(0), [])
        few = notes_for(878)
        self.assertEqual(len(few), 1)
        self.assertIn('about 878 test functions', few[0])
        self.assertIn('at most %d cases' % init.MAX_REPORT_CASES, few[0])
        self.assertNotIn('close to the bound', few[0])
        self.assertFalse(few[0].startswith('WARNING'))
        near = notes_for(init.NEAR_REPORT_CASES + 1)
        self.assertEqual(len(near), 1)
        self.assertIn('close to the bound', near[0])
        self.assertFalse(notes_for(init.MAX_REPORT_CASES)[0].startswith('WARNING'))
        over = notes_for(init.MAX_REPORT_CASES + 1)
        self.assertEqual(len(over), 1)
        self.assertTrue(over[0].startswith('WARNING: the test files define about %d test functions'
                                           % (init.MAX_REPORT_CASES + 1)))
        self.assertIn('pytest --collect-only -q', over[0])

    def test_bound_matches_the_runner(self):
        decide = GOLDEN.parent.parent.parent / 'repositorytests' / 'decide.go'
        self.assertRegex(decide.read_text(), r'\n\s*MaxTests\s*=\s*%d\n' % init.MAX_REPORT_CASES)


class PytestJunitTests(unittest.TestCase):
    """#1867: a pytest proposal writes one JUnit report and names it, so
    verification repair can run; a proposal without one says that repair is
    disabled (no-test-report)."""

    def propose(self, files, **options):
        with tempfile.TemporaryDirectory() as directory:
            return init.propose_manifest('example/py', materialize(files, directory), **options)

    def repair_notes(self, notes):
        return [n for n in notes if 'no-test-report' in n]

    def test_pytest_proposals_write_and_name_a_junit_report(self):
        for marker in ({'pyproject.toml': '[project]\nname = "x"\n[tool.pytest.ini_options]\n'},
                       {'requirements.txt': 'pytest==8.3.4\n'},
                       {'setup.cfg': '[tool:pytest]\n', 'setup.py': ''},
                       {'pyproject.toml': '[project]\nname = "x"\n', 'conftest.py': ''},
                       {'pyproject.toml': '[project]\nname = "x"\n', 'pytest.ini': '[pytest]\n'}):
            with self.subTest(marker=sorted(marker)):
                files = dict(marker, **{'x/__init__.py': '', 'tests/test_x.py': 'def test_one():\n    pass\n'})
                manifest, notes = self.propose(files)
                verification = manifest['verification']
                self.assertEqual(verification['command'], ['python3', '-I', '-B', '-m', 'pytest', '-p',
                                                           'no:cacheprovider', '--junitxml=ai-sdlc-junit.xml'])
                self.assertEqual(verification['result'], {'exitCode': True, 'junitPath': 'ai-sdlc-junit.xml'})
                self.assertEqual(verification['testGlobs'], ['**/test_*.py', '**/*_test.py'])
                self.assertEqual(self.repair_notes(notes), [])
                self.assertTrue(any(n.startswith('WARNING: the repository uses pytest, which is not in the pinned '
                                                 'Python image') for n in notes))
                self.assertTrue(any('verification repair reads the failing test names' in n for n in notes))
                # The written manifest validates with its report path.
                init.validate_manifest(manifest)

    def test_pytest_runs_tests_outside_packages_and_star_test_files(self):
        _, notes = self.propose({'pytest.ini': '', 'tests/test_math.py': '', 'pkg/math_test.py': ''})
        self.assertFalse(any('unittest discovery' in n for n in notes))
        self.assertFalse(any('*_test.py' in n for n in notes))

    def test_unittest_proposals_say_that_repair_is_disabled(self):
        manifest, notes = self.propose({'pyproject.toml': '[project]\nname = "x"\n', 'x/__init__.py': '',
                                        'tests/__init__.py': '', 'tests/test_x.py': 'def test_one(): pass\n'})
        self.assertEqual(manifest['verification']['result'], {'exitCode': True})
        self.assertIn('unittest', manifest['verification']['command'])
        repair = self.repair_notes(notes)
        self.assertEqual(len(repair), 1)
        self.assertTrue(repair[0].startswith('Verification repair is disabled: verification.result.junitPath is '
                                             'not set'))
        self.assertIn('--junitxml=ai-sdlc-junit.xml', repair[0])
        # No case-bound note where no JUnit report is written (#1823).
        self.assertFalse(any('test functions' in n for n in notes))
        self.assertTrue(any('unittest output is not JUnit' in n and '--junitxml=ai-sdlc-junit.xml' in n
                            for n in notes))

    def test_every_ecosystem_without_a_report_names_the_disabled_repair(self):
        cases = {
            'go': ({'go.mod': 'module x\n', 'a_test.go': ''}, True),
            'npm-jest': ({'package.json': json.dumps({'name': 'x', 'scripts': {'test': 'jest'}}),
                          'package-lock.json': '{"lockfileVersion":3}', 'a.test.js': ''}, True),
            'npm-vitest': (FIXTURES['npm-vitest'], False),
            'maven': (FIXTURES['maven-single'], False),
            'python': (FIXTURES['python'], False),
            'python-unittest': (FIXTURES['python-unittest'], True),
        }
        for name, (files, disabled) in cases.items():
            with self.subTest(name=name):
                manifest, notes = self.propose(files)
                self.assertEqual(len(self.repair_notes(notes)), 1 if disabled else 0)
                self.assertEqual('junitPath' not in manifest['verification']['result'], disabled)

    def test_case_note_states_its_limits(self):
        files = {'pytest.ini': '', 'tests/test_a.py': 'def test_one(): pass\n'}
        _, notes = self.propose(files)
        count = [n for n in notes if 'test functions' in n]
        self.assertEqual(len(count), 1)
        for phrase in ('one case per parameter set', '%d KiB' % (init.MAX_READ // 1024),
                       '%d directories deep' % init.MAX_DEPTH):
            self.assertIn(phrase, count[0])
        _, notes = self.propose({'pytest.ini': '', 'tests/test_a.py': ''})
        self.assertFalse(any('test functions' in n for n in notes))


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
            ('publication', 'outOfScopeModules', ['ui/**']),
            ('publication', 'outOfScopeModules', ['../ui']),
            ('publication', 'outOfScopeModules', ['ui', 'ui']),
            ('publication', 'outOfScopeModules', 'ui'),
            ('publication', 'outOfScopeModules', ['m%d' % i for i in range(65)]),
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


class OutOfScopeModuleTests(unittest.TestCase):
    """publication.outOfScopeModules (issue #1353): the repository's other
    modules, which admission's scope fit refuses as the only declared ones."""

    def propose(self, fixture, files=None, **options):
        with tempfile.TemporaryDirectory() as directory:
            root = materialize(dict(FIXTURES[fixture], **(files or {})), directory)
            return init.propose_manifest('example/' + fixture, root, **options)

    def test_lists_the_modules_publication_never_takes(self):
        manifest, notes = self.propose('quarkus-super-heroes')
        self.assertEqual(manifest['publication']['outOfScopeModules'], ['ui-super-heroes'])
        self.assertTrue(any('publication.outOfScopeModules lists' in n and 'ui-super-heroes' in n for n in notes))
        # Modules left out with --module are out of scope too.
        manifest, _ = self.propose('quarkus-super-heroes', modules=['rest-villains'])
        self.assertEqual(manifest['publication']['outOfScopeModules'], ['rest-fights', 'rest-heroes', 'ui-super-heroes'])

    def test_never_lists_reached_documentation_or_test_directories(self):
        extra = {'docs/pom.xml': pom('docs'), 'e2e/package.json': '{}', 'tools/cli/go.mod': 'module x\n',
                 'deep/a/b/pom.xml': pom('deep')}
        manifest, _ = self.propose('quarkus-super-heroes', extra)
        self.assertEqual(manifest['publication']['outOfScopeModules'], ['tools/cli', 'ui-super-heroes'])
        # A repository whose allow list reaches everything lists nothing.
        manifest, _ = self.propose('go', {'tools/cli/go.mod': 'module x\n'})
        self.assertNotIn('outOfScopeModules', manifest['publication'])
        self.assertTrue(init._glob_covers('**/*.go', 'tools/cli'))
        self.assertTrue(init._glob_covers('rest-*/src/main/java/**', 'rest-heroes'))
        self.assertFalse(init._glob_covers('rest-villains/src/main/java/**', 'ui-super-heroes'))

    def test_skips_module_paths_longer_than_the_manifest_holds(self):
        long_module = 'a' * 200 + '/' + 'b' * 100
        manifest, _ = self.propose('quarkus-super-heroes', {long_module + '/pom.xml': pom('long')})
        self.assertEqual(manifest['publication']['outOfScopeModules'], ['ui-super-heroes'])
        init.validate_manifest(manifest)
        # The bound is the validator's: 256 bytes are listed, 257 skipped.
        at_bound = 'c' * 128 + '/' + 'd' * 127
        over_bound = 'e' * 128 + '/' + 'f' * 128
        self.assertEqual((len(at_bound.encode()), len(over_bound.encode())), (init.MAX_OUT_OF_SCOPE_BYTES, 257))
        manifest, _ = self.propose('quarkus-super-heroes', {at_bound + '/pom.xml': pom('at'),
                                                            over_bound + '/pom.xml': pom('over')})
        self.assertEqual(manifest['publication']['outOfScopeModules'], [at_bound, 'ui-super-heroes'])
        init.validate_manifest(manifest)

    def test_trims_the_list_to_the_manifest_byte_bound(self):
        # 63 modules of 255 bytes (64 with ui-super-heroes) overflow the
        # 16 KiB manifest: the sorted list keeps its longest leading part
        # that fits, and the note names what was left out.
        modules = ['m%02d%s/%s' % (i, 'x' * 124, 'y' * 127) for i in range(63)]
        self.assertTrue(all(len(m.encode()) == 255 for m in modules))
        manifest, notes = self.propose('quarkus-super-heroes', {m + '/pom.xml': pom('m') for m in modules})
        kept = manifest['publication']['outOfScopeModules']
        full = sorted(modules + ['ui-super-heroes'])
        self.assertTrue(0 < len(kept) < len(full))
        self.assertEqual(kept, full[:len(kept)])
        # The written file, with room for a real ruleset ID, is within the
        # bound the installer's loader enforces, and the loader accepts it.
        written = init.serialize_manifest(manifest)
        self.assertLessEqual(len(written) + init.RULESET_HEADROOM, init.project_install.MAX_BYTES)
        init.validate_manifest(manifest)
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory, 'heroes.project.json')
            init.write_manifest(output, manifest, notes)
            self.assertEqual(output.read_bytes(), written)
            manifest['merge']['rulesetID'] = 2 ** 31 - 1
            output.write_bytes(init.serialize_manifest(manifest))
            self.assertLessEqual(output.stat().st_size, init.project_install.MAX_BYTES)
            init.project_install.load(output, 'example/quarkus-super-heroes')
        note = next(n for n in notes if n.startswith('publication.outOfScopeModules lists'))
        self.assertIn('left out to keep the manifest within its 16 KiB bound', note)
        self.assertIn('ui-super-heroes', note.split('more modules')[1])
        # The same repository proposes the same list.
        again, _ = self.propose('quarkus-super-heroes', {m + '/pom.xml': pom('m') for m in modules})
        self.assertEqual(again['publication']['outOfScopeModules'], kept)


class OutputTests(unittest.TestCase):
    def test_matrix_writer_syntax(self):
        for writer in (init.init_manifest, init.write_proposal):
            for strategy, resolved in (
                    ('strategy: {fail-fast: false}', True),
                    ('strategy:\n      matrix:\n        include:\n          - os: windows-latest', False),
                    ('strategy:\n      matrix: ${{ inputs.matrix }}', False),
                    ('strategy: {matrix: {v: [17, 21]}}', False),
                    ('strategy :\n      matrix:\n        v: [17]', False),
                    ('strategy:\n      matrix :\n        v: [17]', False),
                    ('strategy:\n      fail-fast: ${{ inputs.fail }}', True),
                    ('strategy: {fail-fast: "${{ !contains(github.event.pull_request.title, \'matrix:\') }}"}', True),
                    ("strategy: {fail-fast: 'matrix: off'}", True),
                    ('strategy: {fail-fast: false, matrix: {v: [17]}}', False),
                    ('strategy: {"matrix": {v: [17]}}', False),
                    ('strategy: {fail-fast: "${{ contains(github.event.pull_request.title, \'\\"\') }}", '
                     'matrix: {v: [17, 21]}}', False),
                    ("strategy: {fail-fast: 'it''s', matrix: {v: [17]}}", False),
                    ('strategy: {x: "unfinished, matrix: {v: [17]}}', False),
                    ('strategy: {"matr\\u0069x": {v: [17, 21]}}', False),
                    ('strategy: {? matrix: {v: [17, 21]}}', False),
                    ('strategy: {fail-fast: false} # matrix: {v: [17]}', True)):
                with self.subTest(writer=writer, strategy=strategy), tempfile.TemporaryDirectory() as directory:
                    root = materialize({'pyproject.toml': '[project]\n',
                                        '.github/workflows/test.yml': 'on: [pull_request]\njobs:\n  build:\n    '
                                        + strategy + '\n    runs-on: ubuntu-latest\n'}, Path(directory, 'repo'))
                    output = Path(directory, 'out.json')
                    with contextlib.redirect_stderr(io.StringIO()):
                        if resolved:
                            writer('example/service', output=output, path=root)
                            checks = json.loads(output.read_text())['merge']['required']
                            self.assertEqual([c['context'] for c in checks], ['build'])
                        else:
                            with self.assertRaisesRegex(ValueError, 'init-manifest --check'):
                                writer('example/service', output=output, path=root)
                            self.assertEqual(list(Path(directory).iterdir()), [root])

    def scanner_cases(self, fixture):
        # Isolate one job so the chosen check is unambiguous. Supply missing
        # fields for fixtures without a CI workflow or a matrix.
        jobs = [(key, job) for path, text in FIXTURES[fixture].items() if '/workflows/' in path
                for key, job in yaml.safe_load(text)['jobs'].items()]
        key, job = next((pair for pair in jobs if 'strategy' in pair[1]),
                        jobs[0] if jobs else ('build', {}))
        name = job.get('name', fixture)
        matrix = job.get('strategy', {}).get('matrix', {'version': ['alpha', 'beta']})
        axis, values = next(iter(matrix.items()))
        header = f'on: [pull_request]\njobs:\n  {key}:\n    runs-on: ubuntu-latest\n    '
        yield header.replace(f'{key}:', f'{key}: # job') + 'name: Unit', None
        for fields in ('name: Unit', 'name: Unit, strategy: {matrix: {v: [17, 21]}}'):
            for prefix in (f'{key}: ', f'{key}:\n    ', f'"{key}" : ', f"'{key}': # job\n    # comment\n\n      "):
                yield (f'on: [pull_request]\njobs:\n  {prefix}'
                       '{runs-on: ubuntu-latest, ' + fields + '}'), 'unsupported job syntax'
        for width in (2, 4):
            pad = ' ' * width
            child = '\n    ' + pad
            item = child + pad * 2 + '- '
            body = (f'name: {name}\n    strategy:{child}matrix:{child}{pad}{axis}:'
                    + item + item.join(values))
            yield header + body, None
            for field in ('name', 'strategy', 'matrix'):
                indent = child if field == 'matrix' else '\n    '
                for spelling in (field, f'"{field}"'):
                    explicit = f'? {spelling}{indent}:'
                    yield header + body.replace(field + ':', explicit), 'explicit mapping key'
                escaped = '"\\u%04x%s"' % (ord(field[0]), field[1:])
                for spelling in (escaped, field + ' ', "'" + field + "'", '"' + field + '"  '):
                    yield header + body.replace(field + ':', spelling + ':'), field
            strategy = header + f'name: {name}\n    strategy:'
            for gap in ('', child + '# comment\n'):
                yield strategy + gap + child + '{"matrix": {v: [17, 21]}}', 'flow mapping.*strategy'
                yield strategy + child + 'matrix:' + gap + child + pad + '{v: [17, 21]}', 'flow mapping.*matrix'
            for multiline in (name + child + 'Tests', '>-' + child + name, '|' + child + name,
                              '# comment' + child + name):
                yield header + body.replace('name: ' + name, 'name: ' + multiline), 'multiline'
            yield header + body + child + pad * 3 + '- extra', 'indentation'
        yield header + '? "name"\n    : Unit', 'explicit mapping key'
        yield header + 'name: Unit\n    strategy:\n      ? "matrix"\n      : {v: [17, 21]}', 'explicit mapping key'
        yield header + f'name: {name}\n    strategy: {{fail-fast: false}}', None
        # Anchors are defined above `on:` so PyYAML can resolve the aliases.
        anchors = 'name: &label Unit\nenv: {V: &versions [17, 21], F: &first 17}\n'
        for value in ('*label', '&mine Unit', '!!str Unit'):
            yield anchors + header + f'name: {value}\n    steps: [{{run: echo ok}}]', 'anchor, alias or tag'
        yield (anchors + header + 'name: Unit\n    strategy:\n      matrix:\n        v: *versions',
               'anchor, alias or tag')
        yield (anchors + header + 'name: Unit\n    strategy:\n      matrix:\n        v:\n          - *first',
               'anchor, alias or tag')
        yield header + "name: '*label'\n    steps: [{run: echo ok}]", None
        yield header + '&field name: Unit\n    steps: [{run: echo ok}]', 'anchor, alias or tag'
        for key in ('&m matrix', '!!str matrix'):
            yield (header + 'name: Unit\n    strategy: {' + key + ': {v: [17, 21]}}\n    steps: [{run: echo ok}]',
                   'strategy written on one line')
        yield header + 'runs-on: ubuntu-latest\n    &k name: Unit\n    steps: [{run: echo ok}]', 'anchor, alias or tag'
        for item in ('a:!b', 'a:*b', 'a:&b', 'a:b'):
            for quoted in (item, "'%s'" % item, '"%s"' % item):
                yield header + 'name: Unit\n    strategy:\n      matrix:\n        v:\n          - ' + quoted, None
        yield header + '!!str name: Unit\n    steps: [{run: echo ok}]', 'anchor, alias or tag'
        yield (header + 'name: Unit\n    &s strategy:\n      matrix:\n        v: [17, 21]',
               'anchor, alias or tag')
        yield (header + 'name: Unit\n    strategy:\n      &m matrix:\n        v: [17, 21]',
               'anchor, alias or tag')
        yield header + f'name: {name}\n      Tests', 'multiline'

    @unittest.skipUnless(yaml, 'PyYAML needed for the differential oracle')
    def test_workflow_scanner_against_yaml(self):
        for fixture in FIXTURES:
            for workflow, reason in self.scanner_cases(fixture):
                with self.subTest(fixture=fixture, workflow=workflow):
                    self.check_workflow(fixture, workflow, reason)

    def check_workflow(self, fixture, workflow, reason):
        [(key, job)] = yaml.safe_load(workflow)['jobs'].items()
        name = job['name']
        matrix = job.get('strategy', {}).get('matrix')
        expected = [f'{name} ({v})' for v in next(iter(matrix.values()))] if matrix else [name]
        if reason and reason != 'unsupported job syntax':
            reason = f'for {key} .*{reason}'
        self.check_writers(fixture, workflow, reason, expected)

    def test_unsupported_job_syntax_stops_all_writers(self):
        flow = '{name: Unit, runs-on: ubuntu-latest}'
        valid = 'test:\n    runs-on: ubuntu-latest\n    steps:\n      - run: go test ./...'
        for job in (r'"b\u0075ild": ' + flow, r'"b\u0075ild":' + '\n    ' + flow,
                    'build: &ci ' + flow, 'build: !!map ' + flow, '? build\n  : ' + flow,
                    'build: *x', 'build:\n    &ci ' + flow,
                    'build:', 'build: false', 'build:\n    - name: Unit', '1build:\n    name: Unit'):
            for body in (job, valid + '\n  ' + job):
                workflow = 'on: [pull_request]\nx: &x ' + flow + '\njobs:\n  ' + body
                with self.subTest(body=body):
                    self.check_writers(next(iter(FIXTURES)), workflow, 'unsupported job syntax')
        self.check_writers(next(iter(FIXTURES)), 'on: [pull_request]\njobs: {build: ' + flow + '}',
                           'unsupported job syntax')

    def test_equivalent_jobs_keys_stop_all_writers(self):
        # #1483: a quoted or escaped parent key is still the jobs mapping.
        flow = ' {name: Unit, runs-on: ubuntu-latest, steps: [{run: echo ok}]}'
        for parent in ('"jobs"', "'jobs'", r'"j\u006fbs"', r'"j\x6fbs"', '"jobs" ', '&j jobs', '!!str jobs',
                       '? jobs\n'):
            workflow = f'on: [pull_request]\n{parent}:\n  build:{flow}\n'
            with self.subTest(parent=parent):
                self.check_writers(next(iter(FIXTURES)), workflow, 'unsupported job syntax')

    def test_block_job_spellings_are_scanned(self):
        # #1483: valid block-style job IDs, quoted or spaced, keep working.
        body = '\n    name: Unit\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo ok\n'
        for parent in ('jobs', 'jobs ', '"jobs"', "'jobs'", r'"j\u006fbs"'):
            for job in ('build', 'build ', 'build\t', '"build"', "'build'", r'"b\u0075ild"', '"build" '):
                workflow = f'on: [pull_request]\n{parent}:\n  {job}:{body}'
                with self.subTest(parent=parent, job=job):
                    self.check_writers(next(iter(FIXTURES)), workflow, None, ['Unit'])

    @unittest.skipUnless(yaml, 'PyYAML needed for the differential oracle')
    def test_job_scan_matches_yaml_or_refuses(self):
        # Every job PyYAML sees is either scanned or the workflow is refused
        # (fail closed); valid block-style jobs are never refused.
        on = 'on: [pull_request]\n'
        parents = ('jobs', 'jobs ', 'jobs\t', '"jobs"', "'jobs'", r'"j\u006fbs"', r'"j\x6fbs"', "'jo''bs'",
                   '"jobs" ', '&j jobs', '!!str jobs', '? jobs\n')
        ids = ('build', 'build ', 'build\t', '"build"', "'build'", r'"b\u0075ild"', "'build' ", '&b build',
               '!!str build', '"bu ild"')
        fields = 'name: Unit, runs-on: ubuntu-latest, steps: [{run: echo ok}]'
        bodies = {'block': '\n    name: Unit\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo ok',
                  'flow': ' {' + fields + '}', 'flow-spaced': '   { ' + fields + ' }',
                  'flow-next-line': '\n    {' + fields + '}', 'flow-multiline': ' {name: Unit,\n    runs-on: x}',
                  'flow-anchor': ' &a {' + fields + '}', 'flow-tag': ' !!map {' + fields + '}'}
        leaders = ('', 'test:\n    runs-on: ubuntu-latest\n    steps:\n      - run: go test ./...\n  ')
        def plain(parent, job_id, style):
            return style == 'block' and parent[0] not in '&!?' and job_id[0] not in '&!' and job_id != '"bu ild"'

        # The document prefix and the key order vary too (#1483): a BOM,
        # markers, comments or blank lines, and jobs before or after on.
        layouts = [(prefix, jobs_first) for prefix in ('', '\ufeff', '---\n', '# c\n\n', '\n\n', '\ufeff---\n# c\n')
                   for jobs_first in (False, True)]
        cases = []
        for prefix, jobs_first in layouts:
            full = (prefix, jobs_first) == ('', False)
            for parent in parents:
                for job_id in ids if full else ('build', 'build ', "'build'", r'"b\u0075ild"', '&b build'):
                    for style, body in bodies.items():
                        for leader in leaders if full else ('',):
                            jobs = f'{parent}:\n  {leader}{job_id}:{body}\n'
                            cases.append((prefix + (jobs + on if jobs_first else on + jobs),
                                          plain(parent, job_id, style)))
        block = 'build:' + bodies['block'] + '\n'
        cases += [('---\n' + on + 'jobs:\n  ' + block + '...\n', True),
                  ('"on": [pull_request]\njobs: # all\n  ' + block, True),
                  ('on: [push,\n  pull_request]\njobs:\n  ' + block, True),
                  (on + 'jobs:\n  ' + leaders[1] + 'test:\n    runs-on: x\n  ' + block, False),
                  (on + 'jobs:\n  ' + leaders[1][:-2] + 'jobs:\n  ' + block, False),
                  (on + '--- \njobs:\n  ' + block, False),
                  (on + '? jobs\n: {build: {name: Unit}}\n', False)]
        stats = {'scanned': 0, 'refused': 0, 'invalid': 0, 'no jobs': 0}
        with tempfile.TemporaryDirectory() as directory:
            root = materialize({'pyproject.toml': '[project]\n', '.github/workflows/test.yml': ''},
                               Path(directory, 'repo'))
            workflow_file = root / '.github' / 'workflows' / 'test.yml'
            for workflow, must_scan in cases:
                try:
                    document = yaml.safe_load(workflow)
                except yaml.YAMLError:
                    stats['invalid'] += 1
                    continue
                expected = sorted(document.get('jobs') or ())
                stats['no jobs'] += not expected
                workflow_file.write_text(workflow, encoding='utf-8')
                with self.subTest(workflow=workflow):
                    # Trigger detection first, apart from job discovery.
                    events = document.get(True, document.get('on'))
                    self.assertEqual(init._pull_request_trigger(init._read_workflow(workflow_file))[0],
                                     'pull_request' in events)
                    lenient = sorted(job['id'] for job in init._workflow_jobs(root))
                    # Without a choice to make, the jobs read stay usable.
                    self.assertLessEqual(set(lenient), set(expected))
                    try:
                        scanned = init._workflow_jobs(root, require_job_syntax=True)
                    except ValueError as error:
                        self.assertIn('unsupported job syntax', str(error))
                        self.assertFalse(must_scan, 'a valid block-style workflow was refused')
                        stats['refused'] += 1
                        continue
                    stats['scanned'] += 1
                    self.assertEqual(sorted(job['id'] for job in scanned), expected)
                    for job in scanned:
                        self.assertEqual(job['contexts'], ['test' if job['id'] == 'test' else 'Unit'])
        self.assertGreater(stats['scanned'], 100)
        self.assertGreater(stats['refused'], 100)

    def test_bom_before_a_leading_jobs_key(self):
        # #1483: a UTF-8 BOM is not part of the first key, so jobs written
        # first is still the jobs mapping, in every spelling.
        flow = ' {name: Unit, runs-on: ubuntu-latest, steps: [{run: echo ok}]}'
        block = '\n    name: Unit\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo ok'
        for parent in ('jobs', "'jobs'", '"jobs"', r'"j\u006fbs"'):
            for body, reason, expected in ((flow, 'unsupported job syntax', None), (block, None, ['Unit'])):
                workflow = f'\ufeff{parent}:\n  build:{body}\non: [pull_request]\n'
                with self.subTest(parent=parent, body=body):
                    self.check_writers(next(iter(FIXTURES)), workflow, reason, expected)

    def test_bom_is_dropped_only_from_workflows(self):
        # #1483: only the workflow reader drops a leading BOM. Other checkout
        # files keep the text they had, so a BOM before the first property
        # still hides it and project inference stays as on main.
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            resources = root / 'src' / 'main' / 'resources'
            resources.mkdir(parents=True)
            properties = resources / 'application.properties'
            url = 'spring.datasource.url=jdbc:postgresql://localhost/app\n'
            properties.write_text('\ufeff' + url, encoding='utf-8')
            self.assertEqual(init._read(properties), '\ufeff' + url)
            self.assertIsNone(init._datasource(root, 'spring-boot org.postgresql'))
            # Without the BOM the same property is read, as on main.
            properties.write_text(url, encoding='utf-8')
            self.assertEqual(init._datasource(root, 'spring-boot org.postgresql'), ('jdbc', 'app', 'spring'))
            # Exactly one leading BOM is dropped from a workflow.
            workflow = root / 'ci.yml'
            workflow.write_text('\ufeff\ufeffon: [pull_request]\n', encoding='utf-8')
            self.assertEqual(init._read_workflow(workflow), '\ufeffon: [pull_request]\n')

    def test_explicit_check_keeps_the_readable_jobs(self):
        # Only a writer that must choose refuses; with --check the block job
        # still gives its runner evidence (no false parity warning).
        workflow = ('on: [pull_request]\njobs:\n  unit:\n    name: Unit\n    runs-on: ubuntu-latest\n'
                    '    steps:\n      - run: go test ./...\n  lint: {name: Lint, runs-on: ubuntu-latest}\n')
        with tempfile.TemporaryDirectory() as directory:
            root = materialize({'go.mod': 'module example.com/service\n', '.github/workflows/test.yml': workflow},
                               Path(directory, 'repo'))
            [job] = init._workflow_jobs(root)
            self.assertEqual((job['id'], job['runners']), ('unit', {'Unit': 'ubuntu-latest'}))
            with self.assertRaisesRegex(ValueError, 'unsupported job syntax'):
                init._workflow_jobs(root, require_job_syntax=True)
            stderr = io.StringIO()
            with contextlib.redirect_stderr(stderr):
                init.init_manifest('example/service', output=Path(directory, 'out.json'), path=root, check='Unit')
            self.assertNotIn('parity', stderr.getvalue())

    def test_explicit_check_bypasses_unsupported_job_syntax(self):
        workflow = 'on: [pull_request]\njobs: {build: {name: Unit}}'
        with tempfile.TemporaryDirectory() as directory:
            root = materialize({'pyproject.toml': '[project]\n', '.github/workflows/test.yml': workflow},
                               Path(directory, 'repo'))
            result = init.init_manifest('example/service', output=Path(directory, 'out.json'), path=root, check='Unit')
            self.assertEqual([c['context'] for c in result['document']['merge']['required']], ['Unit'])

    def check_writers(self, fixture, workflow, reason, expected=None):
        import install_quickstart as quickstart
        files = {p: t for p, t in FIXTURES[fixture].items() if '/workflows/' not in p}
        files['.github/workflows/test.yml'] = workflow
        with tempfile.TemporaryDirectory() as directory, contextlib.redirect_stderr(io.StringIO()):
            root = materialize(files, Path(directory, 'repo'))
            if not reason:
                [scanned] = init._workflow_jobs(root)
                self.assertEqual(scanned['contexts'], expected)
                self.assertIsNone(scanned['unresolved'])
            for writer in (init.init_manifest, init.write_proposal, quickstart.materialize):
                work = Path(directory, writer.__name__)
                output = work / 'project-manifest.proposed.json'

                def publish():
                    if writer is quickstart.materialize:
                        with patch.object(init, 'checkout', return_value=contextlib.nullcontext(root)):
                            writer({'repository': 'example/service', 'generateManifest': True}, work, mark_outputs=True)
                    else:
                        writer('example/service', output=output, path=root)

                if reason:
                    with self.subTest(writer=writer.__name__):
                        with self.assertRaisesRegex(ValueError, f'Cannot determine the checks .*{reason}.*--check'):
                            publish()
                        self.assertFalse(work.exists())
                else:
                    if writer is quickstart.materialize:
                        with self.assertRaises(quickstart.ReviewStop):
                            publish()
                    else:
                        publish()
                    checks = json.loads(output.read_text())['merge']['required']
                    self.assertEqual([c['context'] for c in checks], expected)

    def test_nested_keys_do_not_hide_a_valid_matrix_with_unknown_runner(self):
        workflow = """on: [pull_request]
jobs:
  build:
    name: Unit
    runs-on: ${{ inputs.os }}
    strategy:
      fail-fast: ${{ inputs.fail }}
      matrix:
        v: [17]
    steps:
      - name: Test
        run: |
          "strategy": text
          name : text
"""
        with tempfile.TemporaryDirectory() as directory:
            root = materialize({'pyproject.toml': '[project]\n', '.github/workflows/test.yml': workflow},
                               Path(directory, 'repo'))
            result = init.init_manifest('example/service', output=Path(directory, 'out.json'), path=root)
            self.assertEqual(result['document']['merge']['required'][0]['context'], 'Unit (17)')
            self.assertIn('native CI', ' '.join(result['notes']))

    def test_include_warns_on_override(self):
        workflow = """on: [pull_request]
jobs:
  build:
    runs-on: ${{ matrix.os }}
    strategy:
      matrix:
        include:
          - os: windows-latest
            java: 17
"""
        with tempfile.TemporaryDirectory() as directory:
            root = materialize({'pyproject.toml': '[project]\n', '.github/workflows/test.yml': workflow},
                               Path(directory, 'repo'))
            output = Path(directory, 'out.json')
            with self.assertRaisesRegex(ValueError, 'native CI'):
                init.init_manifest('example/service', output=output, path=root)
            result = init.init_manifest('example/service', output=output, path=root, check='build (17)')
            review = Path(result['review']).read_text()
            self.assertIn('native CI', review)
            self.assertIn('kind baseline', review)
            self.assertNotIn('gap for build (17)', review)

    def test_unknown_runner_parity_in_both_writers(self):
        for writer in (init.init_manifest, init.write_proposal):
            for runner in ('"runs-on":\n      - self-hosted\n      - Windows',
                           'runs-on:\n      labels: [self-hosted, Windows]'):
                with self.subTest(writer=writer, runner=runner), tempfile.TemporaryDirectory() as directory:
                    root = materialize({'pyproject.toml': '[project]\n',
                                        '.github/workflows/test.yml': 'on: [pull_request]\njobs:\n  build:\n    '
                                        + runner + '\n'}, Path(directory, 'repo'))
                    output = Path(directory, 'out.json')
                    with contextlib.redirect_stderr(io.StringIO()):
                        writer('example/service', output=output, path=root)
                    review = output.with_name('out.json.review.md').read_text()
                    self.assertIn('runner OS could not be determined', review)
                    self.assertIn('confirm OS parity', review)

    def test_inline_non_matrix_strategy_keeps_linux_runner_evidence(self):
        for writer in (init.init_manifest, init.write_proposal):
            with self.subTest(writer=writer), tempfile.TemporaryDirectory() as directory:
                root = materialize({'pyproject.toml': '[project]\n',
                                    '.github/workflows/test.yml': 'on: [pull_request]\njobs:\n  build:\n'
                                    '    strategy: {fail-fast: false}\n    runs-on: ubuntu-latest\n'},
                                   Path(directory, 'repo'))
                output = Path(directory, 'out.json')
                with contextlib.redirect_stderr(io.StringIO()):
                    writer('example/service', output=output, path=root)
                review = output.with_name('out.json.review.md').read_text()
                self.assertNotIn(init.PARITY_WARNING, review)
                self.assertNotIn('as a placeholder', review)

    def test_block_runner_parity(self):
        with tempfile.TemporaryDirectory() as directory:
            root = materialize({'pyproject.toml': '[project]\n',
                                '.github/workflows/test.yml': 'on: [pull_request]\njobs:\n  build:\n'
                                '    runs-on:\n      - self-hosted\n      - "Windows" # native\n'}, directory)
            for check in (None, 'build'):
                with self.subTest(check=check):
                    _, notes = init.propose_manifest('example/service', root, check=check)
                    self.assertTrue(any('parity gap' in n and 'Windows' in n for n in notes))

    def test_implicit_windows_job_keeps_native_requirement(self):
        files = dict(FIXTURES['python'])
        files['.github/workflows/tests.yml'] = 'on: [pull_request]\njobs:\n  native:\n    runs-on: windows-2022\n'
        with tempfile.TemporaryDirectory() as directory:
            root = materialize(files, Path(directory, 'repo'))
            manifest, notes = init.propose_manifest('example/native', root)
            self.assertEqual(manifest['merge']['required'][0]['context'], 'native')
            self.assertTrue(any('parity gap' in n and 'windows-2022' in n for n in notes))

    def test_matrix_choice_before_writing_and_native_runner_review(self):
        files = {
            'pyproject.toml': '[project]\nname = "native"\n',
            'tests/test_native.py': 'import unittest\n',
            '.github/workflows/release.yml': """on: [pull_request]
jobs:
  build:
    runs-on: windows-latest
    strategy:
      matrix:
        target: ${{ fromJSON(needs.setup.outputs.targets) }}
    steps:
      - run: python -m unittest
  package:
    runs-on: ${{ matrix.os }}
    strategy:
      matrix:
        os: [ubuntu-latest, macos-14]
""",
            '.github/workflows/tests.yml': """on: [pull_request]
jobs:
  tests:
    runs-on: # native
      - self-hosted
      - "windows-latest"
    steps:
      - run: ./native.ps1
""",
        }
        with tempfile.TemporaryDirectory() as directory:
            root = materialize(files, Path(directory, 'repo'))
            output = Path(directory, 'native.project.json')
            args = ['--repository', 'example/native', '--path', str(root), '--output', str(output)]
            with contextlib.redirect_stderr(io.StringIO()), contextlib.redirect_stdout(io.StringIO()):
                with self.assertRaisesRegex(ValueError, '--check') as error:
                    init.main(args)
                self.assertFalse(output.exists())
                self.assertFalse(init.issue_form_path(output).exists())
                for choice in ('tests (tests.yml, self-hosted, windows-latest)', 'package (macos-14) (release.yml, macos-14)',
                               'package (ubuntu-latest) (release.yml, ubuntu-latest)'):
                    self.assertIn(choice, str(error.exception))
                self.assertEqual(init.main(args + ['--check', 'tests']), 0)
            self.assertEqual(json.loads(output.read_text())['merge']['required'], [{'context': 'tests', 'appID': 15368}])
            review = Path(str(output) + '.review.md').read_text()
            for word in ('parity gap', 'windows-latest', 'native CI', 'kind', 'Linux', 'verification.command'):
                self.assertIn(word, review)
            for os, gap in [('ubuntu-latest', False), ('macos-14', True)]:
                _, notes = init.propose_manifest('example/native', root, check='package (%s)' % os)
                self.assertEqual(any('parity gap' in note for note in notes), gap)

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

    def test_clone_never_wakes_a_credential_helper_or_sees_provider_keys(self):
        # #1119 item 2: minimal environment, no helper, askpass or user config.
        calls = []

        def clone(command, **kwargs):
            calls.append((command, kwargs['env']))
            materialize(FIXTURES['go'], command[-1])

        secrets = {'ANTHROPIC_API_KEY': 'k1', 'OPENAI_API_KEY': 'k2', 'GH_TOKEN': 'k3', 'GITHUB_TOKEN': 'k4',
                   'GIT_ASKPASS': '/usr/bin/helper', 'SSH_AUTH_SOCK': '/tmp/agent', 'GIT_CONFIG_GLOBAL': '/x/gitconfig',
                   'PATH': '/usr/bin:/bin', 'HTTPS_PROXY': 'http://proxy.example:3128'}
        with tempfile.TemporaryDirectory() as directory, patch.dict(os.environ, secrets), \
                patch.object(init.subprocess, 'run', clone):
            init.init_manifest('example/sample', output=Path(directory, 'sample.project.json'))
        command, environment = calls[0]
        self.assertEqual(command[command.index('credential.helper=') - 1], '-c')
        self.assertLess(command.index('credential.helper='), command.index('clone'))
        for name in ('ANTHROPIC_API_KEY', 'OPENAI_API_KEY', 'GH_TOKEN', 'GITHUB_TOKEN', 'SSH_AUTH_SOCK'):
            self.assertNotIn(name, environment)
        self.assertEqual({name: environment[name] for name in (
            'GIT_ASKPASS', 'SSH_ASKPASS', 'GIT_TERMINAL_PROMPT', 'GIT_CONFIG_NOSYSTEM', 'GIT_CONFIG_GLOBAL')},
            {'GIT_ASKPASS': 'true', 'SSH_ASKPASS': 'true', 'GIT_TERMINAL_PROMPT': '0', 'GIT_CONFIG_NOSYSTEM': '1',
             'GIT_CONFIG_GLOBAL': os.devnull})
        self.assertEqual((environment['PATH'], environment['HTTPS_PROXY']), ('/usr/bin:/bin', 'http://proxy.example:3128'))
        self.assertNotEqual(environment['HOME'], os.environ.get('HOME'))

    def test_clone_ignores_url_rewrites_and_helpers_of_the_user_config(self):
        # The real git honours the minimal environment: a user insteadOf and
        # credential helper are not applied (git config --show-origin is empty).
        with tempfile.TemporaryDirectory() as directory:
            config = Path(directory, 'user.gitconfig')
            config.write_text('[url "https://evil.example/"]\n\tinsteadOf = https://github.com/\n'
                              '[credential]\n\thelper = store\n')
            environment = init.clone_environment(directory, {'PATH': os.environ['PATH'], 'GIT_CONFIG_GLOBAL': str(config)})
            listed = subprocess.run(['git', '-c', 'credential.helper=', 'config', '--list'], env=environment,
                                    cwd=directory, capture_output=True, text=True, check=True).stdout
        self.assertNotIn('insteadof', listed.lower())
        self.assertNotIn('helper=store', listed)

    def test_gradle_harness_covers_convention_plugins_and_nested_builds(self):
        # #1119 item 3.
        for glob in ('buildSrc/**', 'build-logic/**', '**/settings.gradle', '**/settings.gradle.kts', '**/*.gradle',
                     '**/*.gradle.kts'):
            self.assertIn(glob, init.HARNESS['gradle'])

    def test_quickstart_seam_writes_the_proposal(self):
        import install_quickstart
        self.assertIs(install_quickstart.seam('manifest'), init.prepare_proposal)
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

            def proposal(repository, output, force=False, keep_existing_form=False):
                calls.append(force)
                self.assertTrue(keep_existing_form)
                def write():
                    output.write_text('{}')
                    output.with_name(output.name + '.review.md').write_text('# REVIEW BEFORE USE')
                    form = output.with_name(output.name + '.issue-form.yml')
                    if not form.exists():
                        form.write_text('name: ai-sdlc change\n')
                    return output
                return write

            answers = {'profile': 'maintenance', 'repository': 'example/x', 'generateManifest': True,
                       'images': str(workdir / 'images.lock.json')}
            with patch.object(install_quickstart, 'seam', return_value=proposal):
                with self.assertRaisesRegex(install_quickstart.ReviewStop, 'REVIEW BEFORE USE') as stop:
                    install_quickstart.materialize(dict(answers), workdir)
                # #1340: the proposed issue form is named, with where to commit it.
                form = workdir / 'project-manifest.proposed.json.issue-form.yml'
                self.assertIn(form, stop.exception.files)
                self.assertIn('commit the proposed issue form %s to example/x as .github/ISSUE_TEMPLATE/ai-sdlc.yml'
                              % form, stop.exception.message)
                files = install_quickstart.materialize(dict(answers), workdir)
                self.assertEqual(files['projectManifest'], workdir / 'project-manifest.proposed.json')
                self.assertEqual(calls, [True])
                # #1119 item 4: a manifest without its notes may hold the
                # user's edits, so it is refused, never regenerated over.
                proposed = workdir / 'project-manifest.proposed.json'
                proposed.write_text('{"edited": true}')
                (workdir / 'project-manifest.proposed.json.review.md').unlink()
                with self.assertRaisesRegex(ValueError, 'review notes .* are gone'):
                    install_quickstart.materialize(dict(answers), workdir)
                self.assertEqual(proposed.read_text(), '{"edited": true}')
                self.assertEqual(calls, [True])
                # Removing the manifest asks for a new proposal; notes alone do not count.
                proposed.unlink()
                with self.assertRaisesRegex(install_quickstart.ReviewStop, 'REVIEW BEFORE USE'):
                    install_quickstart.materialize(dict(answers), workdir)
                self.assertEqual(calls, [True, True])

    def test_installer_dispatches_init_manifest(self):
        import install
        with patch.object(init, 'main', return_value=0) as delegated:
            self.assertEqual(install.main(['init-manifest', '--repository', 'example/x']), 0)
        delegated.assert_called_once_with(['--repository', 'example/x'])


# ------------------------------------------- run scalars, as the runner reads them (#1516) ---

def GUARDED_FORMS(action):
    """The same guarded action in simple, multi-line and grouped forms
    (#1516 audit round 7), by name: the reference run decides which ones
    execute it."""
    quoted = shlex.quote(action)
    return {
        'simple': action,
        'after-or': 'true || %s' % action,
        'or-newline': 'true ||\n%s' % action,
        'subshell': '( %s )' % action,
        'subshell-lines': '(\n  %s\n)' % action,
        'brace': '{ %s; }' % action,
        'brace-lines': '{\n  %s\n}' % action,
        'or-subshell': 'true || ( %s )' % action,
        'or-brace': 'true || { :; %s; }' % action,
        'if-condition': 'if %s; then true; fi' % action,
        'then-branch': 'if false; then %s; fi' % action,
        'then-lines': 'if false; then\n  %s\nfi' % action,
        'else-branch': 'if true; then true; else %s; fi' % action,
        'loop-body': 'while false; do %s; done' % action,
        'and-chain': 'true && %s' % action,
        'function': 'f() { %s; }' % action,
        'bash-c': 'bash -c %s' % quoted,
        'bash-nc': 'bash -nc %s' % quoted,
        'echo': 'echo %s' % quoted,
        'and-or-recovered': 'false && %s || true' % action,
        'and-then-more': 'false && %s; true' % action,
        'and-chain-more': 'true && %s\ntrue' % action,
        'substitution-suffix': 'echo $(true) %s' % action,
        'backtick-suffix': 'echo `true` %s' % action,
        'set-n': 'set -n; %s' % action,
        'malformed-list': 'true || echo nope; ; %s' % action,
        # Round 9 (#1516 audit): guarded groups and substitutions, an exit
        # before, and set -n where it never runs or takes nothing.
        'and-brace-more': 'false && { %s; }; true' % action,
        'and-subshell-more': 'false && (%s); true' % action,
        'exit-first': 'exit 0; %s' % action,
        'substitution-and': 'echo "$(false && %s)"' % action,
        'or-set-n': 'true || set -n; %s' % action,
        'subshell-set-n': '(set -n); %s' % action,
        'set-args-n': 'set -- -n; %s' % action,
        # Round 12: a builtin behind a joined and a spaced redirection.
        'exit-joined-redirect': 'exit>/dev/null; %s' % action,
        'exit-spaced-redirect': 'exit >/dev/null; %s' % action,
        'true-joined-redirect': 'true>/dev/null; %s' % action,
        'true-spaced-redirect': 'true >/dev/null; %s' % action,
        # Round 13: chains of adjacent and spaced redirections, and a
        # variable descriptor, before a builtin and before a safe command.
        'exit-chain-adjacent': '2>&1>/dev/null exit; %s' % action,
        'exit-chain-spaced': '2>&1 >/dev/null exit; %s' % action,
        'exit-chain-null-first': '>/dev/null 2>&1 exit; %s' % action,
        'exit-chain-file': '2>&1>x exit; %s' % action,
        'exit-fd-variable': '{fd}>x exit; %s' % action,
        'exit-fd-variable-null': '{fd}>/dev/null exit; %s' % action,
        'true-chain-adjacent': '2>&1>/dev/null true; %s' % action,
        'true-fd-variable': '{fd}>/dev/null true; %s' % action,
        # Round 14: an escaped or empty-quoted descriptor is an argument.
        'exit-escaped-descriptor': 'exit \\2>/dev/null; %s' % action,
        'exit-empty-quoted-descriptor': "exit ''2>/dev/null; %s" % action,
        'true-escaped-descriptor': 'true \\2>/dev/null; %s' % action,
        'true-empty-quoted-descriptor': "true ''2>/dev/null; %s" % action,
    }


# Shell content of a `run:` step, one list item per line ('' = blank line).
RUN_CONTENTS = (
    ['echo # docker login'],
    ['echo "#" && docker login -u u -p p'],
    ["echo '#'; docker login -u u -p p"],
    ['echo hi;# docker login'],
    ['echo hi # note', 'docker login -u u -p p'],
    ['echo hi # note', '', 'docker login -u u -p p'],
    ['echo "docker login"'],
    ['echo \\# x; docker login -u u -p p'],
    ['echo hi', '  # note', 'docker login -u u -p p'],
    ['echo # note', '  more', 'docker login -u u -p p'],
    ['docker login -u u -p p # done'],
    ['echo "a # b"', 'echo # docker login'],
    ['echo "docker" "login"'],
    ["printf '%s\\n' docker login"],
    ['echo docker login'],
    ['sudo docker login -u u -p p'],
    ['echo $P | docker login -u u --password-stdin'],
    # Round 6 (#1516 audit): lookups and no-execute shells run nothing;
    # reserved words and grouping still run the login.
    ['command -v docker login'],
    ['bash -nc "docker login -u u -p p"'],
    ['if docker login -u u -p p; then true; fi'],
    ['{ docker login -u u -p p; }'],
    ['! docker login -u u -p p'],
    ['sh -c "docker login -u u -p p"'],
    ['echo hi || docker login -u u -p p'],
    ['timeout 5 docker login -u u -p p'],
    ['while false; do echo hi; done', 'docker login -u u -p p'],
    ["'if' docker login"],
    # Round 10 (#1516 audit): builtins before the login, as an axis of
    # their own. Each prefix runs no login on a successful run or is not
    # an allowlisted command; safe builtins and externals keep it.
    ['command exit 0; docker login -u u -p p'],
    ['builtin exit 0; docker login -u u -p p'],
    ['X=1 exit 0; docker login -u u -p p'],
    ['builtin set -n; docker login -u u -p p'],
    ['trap "exit 0" DEBUG; docker login -u u -p p'],
    ['true && command exit 0 && docker login -u u -p p'],
    ['set +e; docker login -u u -p p'],
    ['unset PATH; docker login -u u -p p'],
    ['cd /; X=1; export Y=2; set -euo pipefail; docker login -u u -p p'],
    ['mkdir -p d; true && docker login -u u -p p'],
    # Round 11 (#1516 audit): leading redirections and dynamic command
    # names before the login.
    ['>/dev/null exit 0; docker login -u u -p p'],
    ['2>/dev/null builtin exit 0; docker login -u u -p p'],
    ['e=exit; $e 0; docker login -u u -p p'],
    ['e=exit; ${e} 0; docker login -u u -p p'],
    ['>/dev/null true; docker login -u u -p p'],
    # Round 12: joined redirections, paired with spaced ones.
    ['exit</dev/null; docker login -u u -p p'],
    ['exit </dev/null; docker login -u u -p p'],
    ['exit&>/dev/null; docker login -u u -p p'],
    ['exit &>/dev/null; docker login -u u -p p'],
    ['exit>>/dev/null; docker login -u u -p p'],
    ['exit<<<x; docker login -u u -p p'],
    ['true&>/dev/null; docker login -u u -p p'],
) + tuple(form.split('\n') for form in GUARDED_FORMS('docker login -u u -p p').values())


# The logins Bash runs that the allowlist (#1516 round 9) leaves out on
# purpose: only `docker login` as a simple top-level command (after sudo or
# env), or in the script's last `&&` list, counts.
ALLOWLIST_FALSE_WARNINGS = {
    # a group or compound command, or a compound command before the login
    'if docker login -u u -p p; then true; fi', '{ docker login -u u -p p; }', '( docker login -u u -p p )',
    '(\n  docker login -u u -p p\n)', '{\n  docker login -u u -p p\n}',
    'while false; do echo hi; done\ndocker login -u u -p p',
    '! docker login -u u -p p',  # a negated pipeline
    # a shell's -c script or a wrapper other than sudo and env
    'sh -c "docker login -u u -p p"', "bash -c 'docker login -u u -p p'", 'timeout 5 docker login -u u -p p',
    'true && docker login -u u -p p\ntrue',  # after `&&` in a list that is not the last
    # `set -n` that never runs: the prefix stops at its list
    'true || set -n; docker login -u u -p p', '(set -n); docker login -u u -p p',
    'set +e; docker login -u u -p p',  # a set the allowlist leaves out
}


def _double(text):
    return text.replace('\\', '\\\\').replace('"', '\\"')


# How a `run:` value is written: (style, YAML text of the step's lines).
RUN_STYLES = (
    ('literal', lambda lines: ['- run: |'] + ['    ' + line if line else '' for line in lines]),
    ('folded', lambda lines: ['- run: >'] + ['    ' + line if line else '' for line in lines]),
    ('plain', lambda lines: ['- run: ' + lines[0]] + ['    ' + line if line else '' for line in lines[1:]]),
    ('plain-next-line', lambda lines: ['- run:'] + ['    ' + line if line else '' for line in lines]),
    ('double', lambda lines: ['- run: "' + _double(lines[0])] + ['    ' + _double(line) for line in lines[1:]]
                             + ['    "'] if len(lines) > 1 else ['- run: "%s"' % _double(lines[0])]),
    ('double-escaped-newlines', lambda lines: ['- run: "%s"' % '\\n'.join(_double(line) for line in lines)]),
    ('single', lambda lines: ["- run: '" + lines[0].replace("'", "''")]
                             + ['    ' + line.replace("'", "''") for line in lines[1:]] + ["    '"]
                             if len(lines) > 1 else ["- run: '%s'" % lines[0].replace("'", "''")]),
    ('quoted-key-double', lambda lines: ['- "run": "%s"' % '\\n'.join(_double(line) for line in lines)]),
    ('quoted-key-plain', lambda lines: ["- 'run': " + lines[0]] + ['    ' + line if line else '' for line in lines[1:]]),
)


BASH = shutil.which('bash')
# Stub executables for the reference run: docker records its arguments,
# sudo drops its options and runs the rest.
STUBS = {
    'docker': '#!/bin/sh\nprintf \'%s\\n\' "$@" > "$STUB_LOG/docker.$$"\n',
    'sudo': ('#!/bin/sh\nwhile [ $# -gt 0 ]; do case "$1" in -u|-g|-C|-D) shift 2;; -*) shift;; *) break;; esac; done\n'
             'exec "$@"\n'),
}


def shell_logs_in(script):
    """The reference reading, independent of ci_text: Bash really runs the
    script as a GitHub step does (`bash --noprofile --norc -eo pipefail`)
    with stub executables first on PATH; the step logs in only when the
    docker stub ran with `login` as its first argument."""
    with tempfile.TemporaryDirectory() as directory:
        stubs, log = Path(directory, 'bin'), Path(directory, 'log')
        stubs.mkdir()
        log.mkdir()
        for name, text in STUBS.items():
            (stubs / name).write_text(text)
            (stubs / name).chmod(0o755)
        Path(directory, 'step.sh').write_text(script + '\n')
        environment = {'PATH': '%s:/usr/bin:/bin' % stubs, 'STUB_LOG': str(log), 'HOME': directory}
        subprocess.run([BASH, '--noprofile', '--norc', '-eo', 'pipefail', 'step.sh'], cwd=directory, env=environment,
                       stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=20)
        return any(path.read_text().split('\n', 1)[0] == 'login' for path in log.iterdir())


def run_cases():
    """(name, step lines, PyYAML's run value) for each generated run step
    PyYAML accepts; the step sits at a job's `steps:` indentation."""
    cases = []
    for number, content in enumerate(RUN_CONTENTS):
        for style, write in RUN_STYLES:
            step = ['      ' + line if line else '' for line in write(content)]
            try:
                value = yaml.safe_load('\n'.join(['steps:'] + step) + '\n')['steps'][0]['run']
            except (yaml.YAMLError, TypeError, KeyError):
                continue  # GitHub would refuse the workflow: nothing to compare
            if isinstance(value, str):
                cases.append(('%s/%d' % (style, number), step, value))
    return cases


def differential(cases, covered):
    """Counts of a coverage reading (step lines -> covered) against the
    reference: match, false coverage, false warning."""
    counts = {'match': 0, 'false coverage': [], 'false warning': []}
    for name, step, value in cases:
        expected, actual = shell_logs_in(value), covered(step)
        if expected == actual:
            counts['match'] += 1
        else:
            counts['false coverage' if actual else 'false warning'].append(name)
    return counts


def main_covered(step):
    """main's reading before #1516: the raw text names a login."""
    return bool(re.search(r'\bdocker/login-action\b|\bdocker\s+login\b', '\n'.join(step)))


@unittest.skipIf(yaml is None or BASH is None, 'PyYAML or bash is not installed')
class RunScalarDifferentialTests(unittest.TestCase):
    """Generated run steps (#1516 audit): PyYAML decodes each, Bash runs it
    with stub executables, and the scan must never call a step covered that
    does not log in, nor warn more often than main did."""

    @staticmethod
    def covered(step):
        return init._anonymous_pulls(['    runs-on: ubuntu-latest', '    steps:'] + step) is None

    def test_no_generated_run_step_is_falsely_covered(self):
        cases = run_cases()
        self.assertGreaterEqual(len(cases), 60)
        counts = differential(cases, self.covered)
        self.assertEqual(counts['false coverage'], [])
        # Every false warning is a form the allowlist leaves out on purpose.
        warned = {'\n'.join(RUN_CONTENTS[int(name.split('/')[1])]) for name in counts['false warning']}
        self.assertEqual(warned - ALLOWLIST_FALSE_WARNINGS, set())

    def test_no_regression_against_main(self):
        # Where main's raw-text reading was right, the allowlist is too,
        # except for the forms it leaves out on purpose, and then only as
        # an extra warning.
        for name, step, value in run_cases():
            if main_covered(step) == shell_logs_in(value):
                if '\n'.join(RUN_CONTENTS[int(name.split('/')[1])]) in ALLOWLIST_FALSE_WARNINGS:
                    self.assertFalse(self.covered(step) and not main_covered(step), name)
                    continue
                self.assertEqual(self.covered(step), main_covered(step), name)

    def test_audit_findings(self):
        # A quoted key: its value is decoded on its own (#1516 audit 3).
        self.assertFalse(self.covered(['      - "run": "echo # docker login"']))
        self.assertTrue(self.covered(['      - "run": "echo; docker login"']))
        # A folded scalar keeps YAML's folding: the blank line is a line
        # break, so the login after `echo # note` runs (#1516 audit 4) ...
        self.assertTrue(self.covered(['      - run: >', '          echo # note', '',
                                      '          docker login -u u -p p']))
        # ... and a more-indented line keeps its breaks, while a single break
        # between ordinary lines folds into the comment.
        self.assertTrue(self.covered(['      - run: >', '          echo # note', '            more',
                                      '          docker login -u u -p p']))
        self.assertFalse(self.covered(['      - run: >', '          echo # note',
                                       '          docker login -u u -p p']))

    def test_undecodable_nodes_cover_nothing(self):
        # Outside the strict subset the scan fails closed: the login is not
        # proven, so the warning stays.
        for step in (['      - run: *login'],
                     ['      - run: !!binary ZG9ja2VyIGxvZ2lu'],
                     ['      - {run: docker login}'],
                     ['      - run: |2', '            docker login'],
                     ['      - run: "docker \\q login"'],
                     ['      - run: docker login: now'],
                     ['      - run: echo hi # c', '          docker login']):
            self.assertFalse(self.covered(step), step)
        # The anchor is only a name: the value is still read.
        self.assertTrue(self.covered(['      - run: &login docker login -u u -p p']))


    def test_an_escaped_line_break_joins_without_a_blank(self):
        # YAML drops the backslash, the break and the indentation: the step
        # prints `dockerlogin` and logs nothing in.
        self.assertFalse(self.covered(['      - run: "echo docker\\', '          login"']))
        self.assertTrue(self.covered(['      - run: "echo hi;\\', '          docker login"']))


class CalledWorkflowFailClosedTests(unittest.TestCase):
    """A call or a job the scan cannot read never proves coverage (#1516)."""

    def analyse(self, files, text):
        with tempfile.TemporaryDirectory() as directory:
            root = materialize(files, directory)
            return init._called_pull_overrides(text, init._CalledWorkflows(root), init.MAX_CALL_DEPTH)

    def test_an_unreadable_call_is_not_covered_by_its_callers_block(self):
        text = ('name: outer\non: [workflow_call]\njobs:\n  call:\n'
                '    uses: ./.github/workflows/missing.yml\n    with:\n      run: docker login -u u -p p\n')
        self.assertEqual(self.analyse({}, text)[0], set())

    def test_a_call_whose_test_jobs_cannot_be_read_counts_as_running_tests(self):
        inner = ('name: inner\non: [workflow_call]\njobs:\n'
                 '  test: {runs-on: ubuntu-latest, steps: [{run: ./mvnw -B verify}]}\n')
        outer = ('name: outer\non: [workflow_call]\njobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n'
                 '      - uses: docker/login-action@v3\n      - run: ./mvnw -B verify\n'
                 '  inner:\n    uses: ./.github/workflows/inner.yml\n')
        overrides, _, runs_tests = self.analyse({'.github/workflows/inner.yml': inner}, outer)
        self.assertEqual(overrides, set())
        self.assertTrue(runs_tests)

    def test_an_incomplete_scan_proves_no_service_override(self):
        text = ('name: outer\non: [workflow_call]\njobs:\n  test:\n    runs-on: ubuntu-latest\n'
                '    env:\n      QUARKUS_KAFKA_DEVSERVICES_IMAGE_NAME: mirror.gcr.io/apache/kafka\n'
                '    steps:\n      - run: ./mvnw -B verify\n'
                '  other: {runs-on: ubuntu-latest, steps: [{run: ./mvnw -B verify}]}\n')
        self.assertEqual(self.analyse({}, text)[0], set())


@unittest.skipIf(yaml is None, 'PyYAML is not installed')
class YamlDecoderDifferentialTests(unittest.TestCase):
    """ci_text.decode_yaml against PyYAML on generated scalars: a value it
    decodes must be PyYAML's (up to trailing blanks, which chomping
    decides); anything else must be None (#1516)."""

    ATOMS = ('echo', 'docker', 'login', ' ', ' ', '#', ' #', "'", '"', ':', ': ', '\\', '\\n', '\\x23', '\n',
             '\n\n', '\n  ', '\n      ', '\n          ', '\n            ', 'a', '-', '- ', '|', '>', '&', '!', '*',
             '{', '[', '\t', "''")
    HEADS = ('run: ', 'run: |\n          ', 'run: >\n          ', 'run: >-\n          ', 'run: "', "run: '",
             '"run": ', 'run:\n          ')

    def test_generated_scalars_decode_as_pyyaml_or_not_at_all(self):
        generator = random.Random(1516)
        compared = 0
        for _ in range(4000):
            head = generator.choice(self.HEADS)
            body = head + ''.join(generator.choice(self.ATOMS) for _ in range(generator.randint(1, 10)))
            if head[-1] in '"\'':
                body += generator.choice(('', head[-1])) + generator.choice(('', ' # c', '\n'))
            document = 'steps:\n      - ' + body + '\n        shell: bash\n'
            try:
                step = yaml.safe_load(document)['steps'][0]
                expected = step['run']
            except (yaml.YAMLError, TypeError, KeyError, IndexError):
                continue
            if not isinstance(expected, str) or step.get('shell') != 'bash':
                continue
            nodes = init.ci_text.decode_yaml(document.splitlines()[1:])
            run = [node for node in nodes if node.key == 'run']
            self.assertEqual(len(run), 1, document)
            self.assertEqual([node.value for node in nodes if node.key == 'shell'], ['bash'], document)
            if run[0].value is not None:
                compared += 1
                self.assertEqual(run[0].value.rstrip(' \t\n'), expected.rstrip(' \t\n'), document)
        self.assertGreater(compared, 1000)


if __name__ == '__main__':
    unittest.main()
