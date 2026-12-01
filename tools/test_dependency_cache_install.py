import copy
import json
import subprocess
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace

import dependency_cache_install as deps

IMAGE = 'docker.io/library/maven@sha256:' + 'b' * 64
SECTION = {'cachePath': '/deps', 'keyGlobs': ['**/pom.xml', '.mvn/**', 'mvnw']}
MANIFEST = {'version': 'ai-sdlc.project/v1', 'repository': 'example/service', 'baseBranch': 'main',
            'verification': {'image': IMAGE, 'command': ['mvn', '-o', 'test'], 'dependencies': SECTION}}
# The vector of project.TestDependencyKeyIsStableAndCoversItsInputs.
FILES = {'rest-villains/pom.xml': b'<project>villains</project>\n', 'pom.xml': b'<project>root</project>\n',
         '.mvn/wrapper/maven-wrapper.properties': b'distributionType=only-script\n',
         'rest-villains/src/main/java/A.java': b'class A {}\n'}
GO_VECTOR = 'dc42c7e381a6295819ee1e442d42f621130901df35f6b4930b5598a5d28accea'


def repository(directory):
    git = lambda *a: subprocess.run(['git', '-C', directory, '-c', 'user.name=t', '-c', 'user.email=t@example.invalid', *a],
                                    check=True, capture_output=True).stdout.decode().strip()
    git('init', '-q')
    for path, data in FILES.items():
        (Path(directory) / path).parent.mkdir(parents=True, exist_ok=True)
        (Path(directory) / path).write_bytes(data)
    git('add', '-A')
    git('commit', '-q', '-m', 'base')
    return git('rev-parse', 'HEAD')


class DependencyKeyTests(unittest.TestCase):
    def test_key_matches_the_runtime(self):
        verification, section = deps.dependencies(MANIFEST)
        self.assertEqual(deps.dependency_key(verification, section, FILES), GO_VECTOR)
        changed = dict(FILES, **{'rest-villains/src/main/java/A.java': b'class A { int x; }\n'})
        self.assertEqual(deps.dependency_key(verification, section, changed), GO_VECTOR)
        for name, files in {'pom': dict(FILES, **{'pom.xml': b'<project>2</project>\n'}),
                            'new pom': dict(FILES, **{'rest-heroes/pom.xml': b''})}.items():
            self.assertNotEqual(deps.dependency_key(verification, section, files), GO_VECTOR, name)
        other = copy.deepcopy(MANIFEST)
        other['verification']['dependencies']['cachePath'] = '/m2'
        self.assertNotEqual(deps.dependency_key(*deps.dependencies(other), FILES), GO_VECTOR)

    def test_canonical_section_uses_go_struct_order(self):
        shuffled = dict(reversed(list(SECTION.items())))
        self.assertEqual(deps.canonical(shuffled), json.dumps(SECTION, separators=(',', ':')).encode())
        self.assertIn(b'\\u2028', deps.canonical(dict(SECTION, keyGlobs=['a '])))

    def test_globs_match_like_the_runtime(self):
        for pattern, path, want in [('**/pom.xml', 'pom.xml', True), ('**/pom.xml', 'a/b/pom.xml', True),
                                    ('**/pom.xml', 'a/pom.xml.bak', False), ('.mvn/**', '.mvn/wrapper/x', True),
                                    ('.mvn/**', '.mvn', True), ('mvnw', 'mvnw.cmd', False), ('*/pom.xml', 'a/b/pom.xml', False),
                                    ('a/**/b/**/pom.xml', 'a/b/pom.xml', True), ('src/*.xml', 'src/a/b.xml', False)]:
            self.assertEqual(deps.match_glob(pattern, path), want, (pattern, path))

    def test_key_files_read_the_object_database_not_the_work_tree(self):
        with tempfile.TemporaryDirectory() as directory:
            revision = repository(directory)
            (Path(directory) / 'pom.xml').write_bytes(b'uncommitted')
            files = deps.key_files(subprocess.run, directory, revision, SECTION['keyGlobs'])
            self.assertEqual(set(files), {'pom.xml', 'rest-villains/pom.xml', '.mvn/wrapper/maven-wrapper.properties'})
            self.assertEqual(deps.revision_key(subprocess.run, MANIFEST, directory, revision), GO_VECTOR)
            with self.assertRaises(ValueError):
                deps.key_files(subprocess.run, directory, 'HEAD', SECTION['keyGlobs'])

    def test_key_files_follow_the_archive_attributes(self):
        """The runtime reads the forge's git archive, so export-ignore applies."""
        with tempfile.TemporaryDirectory() as directory:
            repository(directory)
            git = lambda *a: subprocess.run(['git', '-C', directory, '-c', 'user.name=t', '-c', 'user.email=t@example.invalid', *a],
                                            check=True, capture_output=True).stdout.decode().strip()
            (Path(directory) / '.gitattributes').write_text('rest-villains/pom.xml export-ignore\n')
            git('add', '-A')
            git('commit', '-q', '-m', 'attributes')
            files = deps.key_files(subprocess.run, directory, git('rev-parse', 'HEAD'), SECTION['keyGlobs'])
            self.assertEqual(set(files), {'pom.xml', '.mvn/wrapper/maven-wrapper.properties'})

    def test_incomplete_sections_are_refused(self):
        for name, change in {
            'missing': lambda v: v.pop('dependencies'),
            'mutable image': lambda v: v.update(image='maven:latest'),
            'extra field': lambda v: v['dependencies'].update(prefetch=[['mvn']]),
            'globs': lambda v: v['dependencies'].update(keyGlobs=[]),
            'relative cache': lambda v: v['dependencies'].update(cachePath='deps'),
        }.items():
            manifest = copy.deepcopy(MANIFEST)
            change(manifest['verification'])
            with self.assertRaises(ValueError, msg=name):
                deps.dependencies(manifest)

    def test_reactor_selection_with_a_per_module_cache_is_refused(self):
        """project.TestReactorSelectionWithAPerModuleCacheIsRefused, plus
        MAVEN_ARGS and .mvn/maven.config."""
        for name, command in {
            'short option': ['mvn', '-o', '-pl', 'rest-villains', 'test'],
            'long option': ['./mvnw', '-o', '--projects', 'a,b', 'test'],
            'long option equals': ['mvnd', '-o', '--projects=a,b', 'test'],
            'shell script': ['sh', '-c', 'set -e; mvn -o -f a/pom.xml test; mvn -o -pl b test'],
            'quoted in script': ['sh', '-c', "exec 'mvn' \"-pl\" a test"],
            'quoted concat': ['bash', '-c', "mvn -o --pro'jects'=a test"],
            'double concat': ['sh', '-c', 'mvn -o --pro"jects"=rest-villains test'],
            'env MAVEN_ARGS': ['env', 'MAVEN_ARGS=--projects=rest-villains', 'mvn', '-o', 'test'],
            'single-dash long': ['mvn', '-o', '-projects', 'a', 'test'],
            'single-dash equals': ['mvn', '-o', '-projects=a', 'test'],
            'resume short': ['mvn', '-o', '-rf', ':a', 'test'],
            'resume long equals': ['mvn', '-o', '--resume-from=a', 'test'],
            'resume single dash': ['mvn', '-o', '-resume-from', 'a', 'test'],
            'double-dash pl': ['mvn', '-o', '--pl', 'rest-villains', 'test'],
            'quoted separator': ['sh', '-c', "mvn -o '-Dlabel=a;b' -pl a test"],
            'escaped separator': ['sh', '-c', 'mvn -o -Dlabel=a\\;b -pl a test'],
            'literal argv pipe': ['mvn', '-Dpattern=a|b', '--projects=rest-villains', 'test'],
            'newline command': ['sh', '-c', 'mvn -o -f a/pom.xml test\nmvn -o -pl b test'],
            'second command': ['sh', '-c', 'mvn -o -f a/pom.xml test; mvn -o -pl b test'],
            'combined shell flag': ['bash', '-ec', 'mvn -o -pl a test'],
            'timeout duration': ['timeout', '600', 'mvn', '-o', '-pl', 'a', 'test'],
            'env options': ['env', '-i', 'MAVEN_ARGS=-pl a', 'mvn', '-o', 'test'],
            'dash c not a shell': ['mvn', '-o', '-c', 'x|y', '-pl', 'a', 'test'],
            'env then shell': ['env', 'FOO=1', 'sh', '-c', 'mvn -o -pl a test'],
            'double-dash pl equals': ['mvn', '-o', '--pl=a', 'test'],
            'double-dash rf': ['mvn', '-o', '--rf', ':a', 'test'],
        }.items():
            manifest = copy.deepcopy(MANIFEST)
            manifest['verification']['command'] = command
            with self.assertRaisesRegex(ValueError, r'-f <module>/pom\.xml', msg=name):
                deps.dependencies(manifest)
        manifest = copy.deepcopy(MANIFEST)
        manifest['verification']['command'] = ['sh', '-c', 'rm -rf target && mvn -o -rf :b test']
        with self.assertRaisesRegex(ValueError, "'-rf' in the command"):
            deps.dependencies(manifest)
        manifest['verification']['command'] = ['mvn', '--pl', 'a']
        with self.assertRaisesRegex(ValueError, "'--pl'"):
            deps.dependencies(manifest)
        manifest = copy.deepcopy(MANIFEST)
        manifest['verification']['analysis'] = {'commands': [['mvn', '-o', '-pl', 'b', 'verify']], 'timeoutSeconds': 60}
        with self.assertRaisesRegex(ValueError, 'analysis command'):
            deps.dependencies(manifest)
        manifest = copy.deepcopy(MANIFEST)
        manifest['verification']['env'] = {'MAVEN_ARGS': '-B -pl a'}
        with self.assertRaisesRegex(ValueError, 'MAVEN_ARGS'):
            deps.dependencies(manifest)
        for name, command in {'module pom': ['mvn', '-o', '-f', 'rest-villains/pom.xml', 'test'],
                              'per-module script': ['sh', '-c', 'mvn -o -f a/pom.xml test && mvn -o -f b/pom.xml test'],
                              'quoted module pom': ['sh', '-c', "mvn -o -f 'a/pom.xml' test"],
                              'env without selection': ['env', 'MAVEN_ARGS=-B', 'mvn', '-f', 'a/pom.xml', 'test'],
                              'projects property': ['mvn', '-o', '-Dprojects=a', '-f', 'projects/pom.xml', 'test'],
                              'rm -rf before mvn': ['sh', '-c', 'rm -rf target && mvn -o -f a/pom.xml test'],
                              'launcher options': ['timeout', '--pl', '600', 'mvn', '-o', '-f', 'a/pom.xml', 'test'],
                              'maven as argument': ['sh', '-c', "printf '%s' mvn -pl; mvn -o -f a/pom.xml test"],
                              'newline separates': ['sh', '-c', 'mvn -o -f a/pom.xml test\necho -pl done'],
                              'echo mvn': ['sh', '-c', 'echo mvn -pl a && mvn -o -f a/pom.xml test'],
                              'other tools': ['sh', '-c', 'date --rfc-3339=s; docker --platform x y; mvn -o test; cp -rf a b'],
                              'no maven': ['npm', 'test', '--', '-pl']}.items():
            manifest = copy.deepcopy(MANIFEST)
            manifest['verification']['command'] = command
            manifest['verification']['env'] = {'MAVEN_ARGS': '-pl a'} if name == 'no maven' else {}
            deps.dependencies(manifest)
        with self.assertRaisesRegex(ValueError, 'maven.config'):
            deps.refuse_reactor_selection(MANIFEST['verification'], b'-B\n-pl\nrest-villains\n')
        with self.assertRaisesRegex(ValueError, 'maven.config'):
            deps.refuse_reactor_selection(MANIFEST['verification'], b'-rf\n:rest-villains\n')
        deps.refuse_reactor_selection(MANIFEST['verification'], b'-B\n-ntp\n')

    def test_remaining_shell_forms_are_read_or_refused(self):
        """project.TestReactorSelectionInRemainingShellFormsIsRefused and
        TestReadableShellFormsWithACacheAreAccepted (issue #882)."""
        refused = {
            'if body': ['sh', '-c', 'if test -d a; then mvn -o -pl a test; fi'],
            'if condition': ['sh', '-c', 'if mvn -o -pl a test; then echo ok; fi'],
            'else body': ['sh', '-c', 'if false; then :; else mvn -o -pl a test; fi'],
            'for body': ['sh', '-c', 'for m in a b; do mvn -o -pl $m test; done'],
            'while condition': ['sh', '-c', 'while mvn -o -pl a test; do :; done'],
            'until body': ['sh', '-c', 'until false; do mvn -o -pl a test; done'],
            'group': ['sh', '-c', '{ mvn -o -pl a test; }'],
            'negation': ['sh', '-c', '! mvn -o -pl a test'],
            'nice value': ['nice', '-n', '10', 'mvn', '-o', '-pl', 'a', 'test'],
            'nice long value': ['nice', '--adjustment', '10', 'mvn', '-o', '-pl', 'a', 'test'],
            'timeout signal': ['timeout', '-s', 'KILL', '600', 'mvn', '-o', '-pl', 'a', 'test'],
            'timeout kill after': ['timeout', '-k', '5', '600', 'mvn', '-o', '-pl', 'a', 'test'],
            'env unset': ['env', '-u', 'X', 'mvn', '-o', '-pl', 'a', 'test'],
            'env chdir': ['env', '-C', '/workspaces', 'mvn', '-o', '-pl', 'a', 'test'],
            'env end of options': ['env', '--', 'mvn', '-o', '-pl', 'a', 'test'],
            'exec name': ['sh', '-c', 'exec -a maven mvn -o -pl a test'],
            'stdbuf value': ['stdbuf', '-o', 'L', 'mvn', '-o', '-pl', 'a', 'test'],
            'stdbuf attached': ['stdbuf', '-oL', 'mvn', '-o', '-pl', 'a', 'test'],
            'env cluster value': ['env', '-iu', 'SHELL', 'mvn', '-o', '-pl', 'a', 'test'],
            'env attached value': ['env', '-uSHELL', 'mvn', '-o', '-pl', 'a', 'test'],
            'nice attached': ['nice', '-n10', 'mvn', '-o', '-pl', 'a', 'test'],
            'comment after': ['sh', '-c', 'mvn -o -pl a test # per module'],
            'hash inside a word': ['sh', '-c', 'echo a#b; mvn -o -pl a test'],
            'options before -c': ['bash', '--norc', '-c', 'mvn -o -pl a test'],
            'export MAVEN_ARGS': ['sh', '-c', "export MAVEN_ARGS='-pl a'; mvn -o test"],
            'assign MAVEN_ARGS': ['sh', '-c', "MAVEN_ARGS='-rf :a'; export MAVEN_ARGS; mvn -o test"],
            'append MAVEN_ARGS': ['sh', '-c', "MAVEN_ARGS+=' --projects=a'; mvn -o test"],
            'MAVEN_ARGS to sh': ['env', 'MAVEN_ARGS=-pl a', 'sh', '-c', 'mvn -o test'],
            'nested shell': ['sh', '-c', 'sh -c "sh -c \'mvn -o -pl a test\'"'],
            'bash -c --': ['bash', '-c', '--', 'mvn -o -pl a test'],
            'separate flags': ['bash', '-e', '-o', 'pipefail', '-c', 'mvn -o -pl a test'],
            'eval': ['sh', '-c', 'eval mvn -o -pl a test'],
            'eval quoted': ['sh', '-c', 'eval "mvn -o -pl a test"'],
            'nested eval': ['sh', '-c', 'eval "sh -c \'mvn -o -pl a test\'"'],
            'analysis-like argv': ['/usr/bin/env', '-u', 'HOME', './mvnw', '-o', '-rf', ':a', 'test'],
        }
        for name, command in refused.items():
            manifest = copy.deepcopy(MANIFEST)
            manifest['verification']['command'] = command
            with self.assertRaisesRegex(ValueError, r'-f <module>/pom\.xml', msg=name):
                deps.dependencies(manifest)
        deep = 'mvn -o -pl a test'
        for _ in range(deps.MAX_SHELL_DEPTH):
            deep = 'sh -c ' + json.dumps(deep)
        unreadable = {
            'variable launcher': (['sh', '-c', 'M=mvn; $M -o -pl a test'], '$M'),
            'braced launcher': (['sh', '-c', '"${MVN:-mvn}" -o test'], '${MVN:-mvn}'),
            'substituted launcher': (['sh', '-c', '$(command -v mvn) -o -pl a test'], '$'),
            'backquoted launcher': (['sh', '-c', '`command -v mvn` -o -pl a test'], '`'),
            'backquote anywhere': (['sh', '-c', 'echo `date`; mvn -o test'], '`'),
            'wrapped variable': (['sh', '-c', 'nice -n 5 $MVN -o test'], '$MVN'),
            'argv variable': (['env', '$MVN', 'test'], '$MVN'),
            'env split string': (['env', '-S', 'mvn -o -pl a test'], '-S'),
            'env split attached': (['env', '-iSmvn -o -pl a'], '-iSmvn -o -pl a'),
            'env split long': (['env', '--split-string=mvn -o -pl a'], '--split-string=mvn -o -pl a'),
            'env split long value': (['env', '--split-string', 'mvn -o -pl a'], '--split-string'),
            'nested too deep': (['sh', '-c', deep], 'sh'),
            'unreadable, no maven': (['sh', '-c', '$RUN_TESTS'], '$RUN_TESTS'),
            'unreadable in eval': (['sh', '-c', "eval '$M test'"], '$M'),
            'unreadable after args': (['sh', '-c', 'mvn -o test', 'sh', '-c', '$M'], '$M'),
            'xargs appends': (['sh', '-c', 'echo -pl a | xargs mvn -o test'], 'xargs'),
            'xargs substitutes': (['sh', '-c', "printf '%s\\n' -pl | xargs -I OPT mvn -o OPT a test"], 'xargs'),
            'xargs argv': (['xargs', '-n', '1', 'mvn', '-o', '-pl'], 'xargs'),
            'xargs into shell': (['xargs', '-I', '{}', 'sh', '-c', 'mvn -o -pl {} test'], 'xargs'),
            'xargs other tool': (['xargs', '-n', '1', 'echo', '-pl'], 'xargs'),
            'wrapped xargs': (['nice', 'xargs', 'mvn'], 'xargs'),
            'env split in cluster': (['env', '-iS', 'mvn -o -pl a'], '-iS'),
        }
        for name, (command, found) in unreadable.items():
            manifest = copy.deepcopy(MANIFEST)
            manifest['verification']['command'] = command
            with self.assertRaises(deps.Unreadable, msg=name) as caught:
                deps.dependencies(manifest)
            self.assertIn('(%r: ' % found, str(caught.exception), name)
            self.assertNotIn('selects Maven reactor projects', str(caught.exception), name)
        shallow = 'mvn -o -f a/pom.xml test'
        for _ in range(deps.MAX_SHELL_DEPTH - 1):
            shallow = 'sh -c ' + json.dumps(shallow)
        manifest = copy.deepcopy(MANIFEST)
        manifest['verification']['command'] = ['sh', '-c', shallow]
        deps.dependencies(manifest)
        manifest['verification']['command'] = ['sh', '-c', shallow.replace('-f a/pom.xml', '-pl a')]
        with self.assertRaisesRegex(ValueError, r"'-pl' in the command"):
            deps.dependencies(manifest)
        manifest = copy.deepcopy(MANIFEST)
        manifest['verification']['analysis'] = {'commands': [['sh', '-c', '$LINT']], 'timeoutSeconds': 60}
        with self.assertRaises(deps.Unreadable):
            deps.dependencies(manifest)
        accepted = {
            'exit status script': ['sh', '-c', 'mvn -B -o -f rest-villains/pom.xml test; v=$?; mvn -B -o -f rest-heroes/pom.xml test || exit 1; exit $v'],
            'if per module': ['sh', '-c', 'if [ -d a ]; then mvn -o -f a/pom.xml test; fi'],
            'for per module': ['sh', '-c', 'for m in a b; do mvn -o -f $m/pom.xml test || exit 1; done'],
            'group per module': ['sh', '-c', '{ mvn -o -f a/pom.xml test; } && ! false'],
            'nice value': ['nice', '-n', '10', 'mvn', '-o', '-f', 'a/pom.xml', 'test'],
            'timeout signal': ['timeout', '-s', 'KILL', '600', 'mvn', '-o', '-f', 'a/pom.xml', 'test'],
            'env unset': ['env', '-u', 'X', 'mvn', '-o', '-f', 'a/pom.xml', 'test'],
            'stdbuf': ['stdbuf', '-o', 'L', 'mvn', '-o', 'test'],
            'export other args': ['sh', '-c', 'export MAVEN_ARGS=-B; mvn -o test'],
            'MAVEN_ARGS no mvn': ['sh', '-c', "export MAVEN_ARGS='-pl a'; npm test"],
            'bash -c --': ['bash', '-c', '--', 'mvn -o -f a/pom.xml test'],
            'nested shell': ['sh', '-c', 'sh -c "mvn -o -f \'a/pom.xml\' test"'],
            'eval': ['sh', '-c', 'eval mvn -o -f a/pom.xml test'],
            'expansion argument': ['sh', '-c', 'echo "$HOME" && mvn -o -f "$PWD/a/pom.xml" test'],
            'substituted value': ['sh', '-c', 'd=$(date +%s); mvn -o test'],
            'quoted substitute': ['sh', '-c', 'echo "`date`"; mvn -o test'],
            'env attached value': ['env', '-uSHELL', 'mvn', '-o', '-f', 'a/pom.xml', 'test'],
            'env cluster value': ['env', '-iu', 'SHELL', 'mvn', '-o', '-f', 'a/pom.xml', 'test'],
            'comment backquote': ['sh', '-c', 'mvn -o -f a/pom.xml test # uses `date`'],
            'comment selection': ['sh', '-c', 'mvn -o -f a/pom.xml test # not -pl a'],
            'script file args': ['bash', '--', 'run-tests.sh', '-c', 'mvn -o -pl a test'],
            'script file -c': ['bash', 'run-tests.sh', '-c', 'mvn -o -pl a test'],
            'valued shell opt': ['bash', '-o', '-c', 'run-tests.sh'],
            'selection as value': ['timeout', '-s', '-pl', '600', 'mvn', '-o', 'test'],
            'plain shell': ['sh', '-e', 'run-tests.sh'],
        }
        for name, command in accepted.items():
            manifest = copy.deepcopy(MANIFEST)
            manifest['verification']['command'] = command
            try:
                deps.dependencies(manifest)
            except ValueError as e:
                self.fail('%s: %s' % (name, e))
        # project.TestShellCommandsSkipComments
        self.assertEqual(deps.shell_commands('# uses `date`\nmvn -o -pl a test # x; mvn -o -pl b\necho a#b'),
                         [['mvn', '-o', '-pl', 'a', 'test'], ['echo', 'a#b']])
        self.assertEqual(deps.shell_commands('echo \'#\' "#" \\# x'), [['echo', '#', '#', '#', 'x']])

    def test_a_selection_in_the_revision_maven_config_is_refused(self):
        with tempfile.TemporaryDirectory() as directory:
            revision = repository(directory)
            self.assertEqual(deps.revision_key(subprocess.run, MANIFEST, directory, revision), GO_VECTOR)
            git = lambda *a: subprocess.run(['git', '-C', directory, '-c', 'user.name=t', '-c', 'user.email=t@example.invalid', *a],
                                            check=True, capture_output=True).stdout.decode().strip()
            (Path(directory) / '.mvn' / 'maven.config').write_text('--projects=rest-villains\n')
            git('add', '-A')
            git('commit', '-q', '-m', 'select')
            other = copy.deepcopy(MANIFEST)
            # Outside keyGlobs too: Maven still reads it.
            other['verification']['dependencies']['keyGlobs'] = ['**/pom.xml']
            for manifest in (MANIFEST, other):
                with self.assertRaisesRegex(ValueError, 'maven.config'):
                    deps.revision_key(subprocess.run, manifest, directory, git('rev-parse', 'HEAD'))

    def test_claims(self):
        claim = deps.work_claim(GO_VECTOR, 'ai-sdlc-ci', '8Gi', 'standard')
        self.assertEqual(claim['metadata']['labels']['ai-sdlc.io/dependency-state'], 'filling')
        self.assertEqual(claim['metadata']['annotations'], {'ai-sdlc.io/dependency-key': GO_VECTOR})
        self.assertEqual(claim['spec']['storageClassName'], 'standard')
        for bad in (('ai-sdlc-verifiers', '8Gi'), ('ai-sdlc-ci', '8Ti'), ('Bad', '8Gi')):
            with self.assertRaises(ValueError):
                deps.work_claim(GO_VECTOR, *bad)
        volume = {'metadata': {'name': 'pv-1'}, 'spec': {'accessModes': ['ReadWriteOnce'], 'storageClassName': 'standard',
                                                          'capacity': {'storage': '8Gi'}}}
        sealed = deps.sealed_claim(GO_VECTOR, volume)
        self.assertEqual(sealed['metadata'], {'name': 'deps-' + GO_VECTOR, 'namespace': 'ai-sdlc-verifiers',
                                              'labels': {'app.kubernetes.io/part-of': 'ai-sdlc', 'ai-sdlc.io/dependency-state': 'sealed'},
                                              'annotations': {'ai-sdlc.io/dependency-key': GO_VECTOR}})
        self.assertEqual(sealed['spec']['volumeName'], 'pv-1')
        volume['spec']['accessModes'] = ['ReadWriteOncePod']
        with self.assertRaises(ValueError):
            deps.sealed_claim(GO_VECTOR, volume)
        with self.assertRaises(ValueError):
            deps.claim_name('../x')


class FakeCluster:
    """A small API server: claims, volumes and the binder, with an optional
    failure injected at the n-th mutating call (before or after it applies)."""

    def __init__(self, reclaim='Delete'):
        self.calls, self.pods, self.bind = [], [], True
        self.claims, self.volumes = {}, {'pv-1': {'metadata': {'name': 'pv-1', 'annotations': {}, 'resourceVersion': '1'}, 'status': {'phase': 'Available'},
                                                  'spec': {'accessModes': ['ReadWriteOnce'], 'storageClassName': 'standard',
                                                           'capacity': {'storage': '8Gi'}, 'persistentVolumeReclaimPolicy': reclaim}}}
        self.mutations, self.fail_at, self.fail_after = 0, None, False

    def reconcile(self):
        for (namespace, name), claim in self.claims.items():
            if claim['status']['phase'] == 'Bound' or not self.bind:
                continue
            volume = self.volumes['pv-1']
            reference = volume['spec'].get('claimRef')
            wanted = claim['spec'].get('volumeName')
            if wanted is None and reference is None and volume['status']['phase'] == 'Available':
                claim['spec']['volumeName'] = 'pv-1'
                volume['spec']['claimRef'] = {'namespace': namespace, 'name': name}
            elif wanted != 'pv-1' or reference != {'apiVersion': 'v1', 'kind': 'PersistentVolumeClaim', 'namespace': namespace, 'name': name}:
                continue
            claim['status']['phase'] = 'Bound'
            volume['status']['phase'] = 'Bound'

    def reply(self, value):
        return SimpleNamespace(returncode=0 if value is not None else 1, stdout=json.dumps(value if value is not None else {}).encode())

    def run(self, args, input=None, capture_output=True, check=True):
        if args[0] == 'git':
            return subprocess.run(args, input=input, capture_output=capture_output, check=check)
        command = args[4:]
        self.calls.append(command)
        self.reconcile()
        if command[0] == 'get':
            if command[1] == 'pods':
                return self.reply({'items': self.pods})
            if command[1:3] == ['pv', '-o']:
                return self.reply({'items': list(self.volumes.values())})
            if command[1] == 'pv':
                return self.reply(copy.deepcopy(self.volumes.get(command[2])))
            if command[1] == 'runtimeclass':
                if getattr(self, 'runtime_class_error', False):
                    return SimpleNamespace(returncode=1, stdout=b'')
                value = getattr(self, 'runtime_class', None)
                return SimpleNamespace(returncode=0, stdout=json.dumps(value).encode() if value is not None else b'')
            if command[1] == 'node':
                return self.reply(copy.deepcopy(getattr(self, 'nodes', {}).get(command[2])))
            return self.reply(copy.deepcopy(self.claims.get((command[-1], command[2]))))
        self.mutations += 1
        fail = self.mutations == self.fail_at
        if fail and not self.fail_after:
            raise subprocess.CalledProcessError(1, args)
        if command[0] == 'create':
            for item in json.loads(input)['items']:
                key = (item['metadata']['namespace'], item['metadata']['name'])
                if key in self.claims:
                    raise subprocess.CalledProcessError(1, args)
                self.claims[key] = dict(copy.deepcopy(item), status={'phase': 'Pending'})
        elif command[:2] == ['delete', 'pvc']:
            claim = self.claims.pop((command[4], command[2]))
            volume = self.volumes['pv-1']
            if claim['spec'].get('volumeName') == 'pv-1':
                if volume['spec']['persistentVolumeReclaimPolicy'] == 'Delete':
                    del self.volumes['pv-1']
                else:
                    volume['status']['phase'] = 'Released'
        elif command[:2] == ['patch', 'pv']:
            volume, patch = self.volumes[command[2]], json.loads(command[-1])
            if isinstance(patch, list):
                for op in patch:
                    if op['op'] == 'test' and volume['metadata']['resourceVersion'] != op['value']:
                        return SimpleNamespace(returncode=1, stdout=b'')
                for op in patch:
                    if op['path'] == '/spec/claimRef':
                        volume['spec']['claimRef'] = op['value']
                        volume['status']['phase'] = 'Available'
                    elif op['path'] == '/metadata/annotations':
                        volume['metadata']['annotations'] = dict(op['value'])
                    elif op['path'] == '/spec/persistentVolumeReclaimPolicy':
                        volume['spec']['persistentVolumeReclaimPolicy'] = op['value']
            else:
                for key, value in patch.get('metadata', {}).get('annotations', {}).items():
                    if value is None:
                        volume['metadata']['annotations'].pop(key, None)
                    else:
                        volume['metadata']['annotations'][key] = value
                volume['spec'].update(patch.get('spec', {}))
            volume['metadata']['resourceVersion'] = str(int(volume['metadata']['resourceVersion']) + 1)
        self.reconcile()
        if fail:
            raise subprocess.CalledProcessError(1, args)
        return SimpleNamespace(returncode=0, stdout=b'{}')


class SealTests(unittest.TestCase):
    def cluster(self, reclaim='Delete'):
        self.fake = FakeCluster(reclaim)
        return deps.Cluster(self.fake.run, 'kind-test')

    def assert_sealed(self, reclaim):
        claim = self.fake.claims[('ai-sdlc-verifiers', 'deps-' + GO_VECTOR)]
        self.assertEqual(claim['status']['phase'], 'Bound')
        self.assertEqual(claim['metadata']['labels']['ai-sdlc.io/dependency-state'], 'sealed')
        self.assertEqual(claim['metadata']['annotations'], {'ai-sdlc.io/dependency-key': GO_VECTOR})
        volume = self.fake.volumes['pv-1']
        self.assertEqual(volume['spec']['persistentVolumeReclaimPolicy'], reclaim)
        self.assertNotIn(deps.RECLAIM_ANNOTATION, volume['metadata']['annotations'])
        self.assertNotIn(deps.KEY_ANNOTATION, volume['metadata']['annotations'])
        self.assertNotIn(('ai-sdlc-ci', 'deps-' + GO_VECTOR), self.fake.claims)

    def test_prepare_then_seal_hands_the_volume_over(self):
        cluster = self.cluster()
        self.assertEqual(deps.prepare(cluster, GO_VECTOR), 'deps-' + GO_VECTOR)
        self.assertEqual(self.fake.claims[('ai-sdlc-ci', 'deps-' + GO_VECTOR)]['spec']['accessModes'], ['ReadWriteOnce'])
        self.fake.calls.clear()
        self.assertEqual(deps.seal(cluster, GO_VECTOR, sleep=lambda _: None), 'deps-' + GO_VECTOR)
        verbs = [' '.join(c[:3]) for c in self.fake.calls if c[0] != 'get']
        self.assertEqual(verbs, ['patch pv pv-1', 'delete pvc deps-' + GO_VECTOR, 'patch pv pv-1', 'create -f -', 'patch pv pv-1'])
        self.assertIn('--wait=false', next(c for c in self.fake.calls if c[:2] == ['delete', 'pvc']))
        self.assert_sealed('Delete')
        # A sealed cache is final: seal is idempotent and prepare refuses it.
        self.fake.calls.clear()
        self.assertEqual(deps.seal(cluster, GO_VECTOR, sleep=lambda _: None), 'deps-' + GO_VECTOR)
        self.assertTrue(all(c[0] == 'get' for c in self.fake.calls))
        with self.assertRaises(ValueError):
            deps.prepare(cluster, GO_VECTOR)

    def test_a_node_local_cache_must_be_on_a_sandbox_node(self):
        affinity = {'required': {'nodeSelectorTerms': [{'matchExpressions': [
            {'key': 'kubernetes.io/hostname', 'operator': 'In', 'values': ['c-control-plane']}]}]}}
        cluster = self.cluster()
        self.fake.volumes['pv-1']['spec']['nodeAffinity'] = affinity
        self.fake.runtime_class = {'scheduling': {'nodeSelector': {'ai-sdlc.io/offline-runtime': 'ready'}}}
        self.fake.nodes = {'c-control-plane': {'metadata': {'labels': {}}},
                           'c-worker': {'metadata': {'labels': {'ai-sdlc.io/offline-runtime': 'ready'}}}}
        deps.prepare(cluster, GO_VECTOR)
        with self.assertRaisesRegex(RuntimeError, 'c-control-plane, where sandboxed verification pods cannot run'):
            deps.seal(cluster, GO_VECTOR, sleep=lambda _: None)
        self.assertEqual(self.fake.volumes['pv-1']['spec']['persistentVolumeReclaimPolicy'], 'Delete', 'refused before any change')
        affinity['required']['nodeSelectorTerms'][0]['matchExpressions'][0]['values'] = ['c-worker']
        self.assertEqual(deps.seal(cluster, GO_VECTOR, sleep=lambda _: None), 'deps-' + GO_VECTOR)
        self.assert_sealed('Delete')
        self.assertEqual(deps.volume_nodes({'spec': {}}), None)
        # Expressions of one term are ANDed, terms ORed.
        both = {'spec': {'nodeAffinity': {'required': {'nodeSelectorTerms': [
            {'matchExpressions': [{'key': 'kubernetes.io/hostname', 'operator': 'In', 'values': ['a', 'b']},
                                  {'key': 'kubernetes.io/hostname', 'operator': 'In', 'values': ['a']}]},
            {'matchExpressions': [{'key': 'kubernetes.io/hostname', 'operator': 'In', 'values': ['c']}]}]}}}}
        self.assertEqual(deps.volume_nodes(both), ['a', 'c'])
        # An unreadable RuntimeClass is never taken for an unrestricted one.
        self.fake.runtime_class_error = True
        with self.assertRaisesRegex(RuntimeError, 'Cannot read RuntimeClass'):
            deps.require_sandbox_node(cluster, {'spec': {}})
        with self.assertRaisesRegex(RuntimeError, 'cannot check'):
            deps.volume_nodes({'spec': {'nodeAffinity': {'required': {'nodeSelectorTerms': [{'matchFields': [{}]}]}}}})

    def test_an_original_retain_policy_is_kept(self):
        cluster = self.cluster('Retain')
        deps.prepare(cluster, GO_VECTOR)
        deps.seal(cluster, GO_VECTOR, sleep=lambda _: None)
        self.assert_sealed('Retain')

    def test_every_interruption_resumes(self):
        for reclaim in ('Delete', 'Retain'):
            for after in (False, True):
                for step in range(1, 6):
                    with self.subTest(reclaim=reclaim, after=after, step=step):
                        cluster = self.cluster(reclaim)
                        deps.prepare(cluster, GO_VECTOR)
                        self.fake.mutations, self.fake.fail_at, self.fake.fail_after = 0, step, after
                        with self.assertRaises(subprocess.CalledProcessError):
                            deps.seal(cluster, GO_VECTOR, sleep=lambda _: None)
                        self.fake.fail_at = None
                        self.assertEqual(deps.seal(cluster, GO_VECTOR, sleep=lambda _: None), 'deps-' + GO_VECTOR)
                        self.assert_sealed(reclaim)

    def test_a_bind_timeout_is_finished_by_a_rerun(self):
        cluster = self.cluster()
        deps.prepare(cluster, GO_VECTOR)
        self.fake.reconcile()
        self.fake.bind = False
        with self.assertRaisesRegex(RuntimeError, 'sealed claim to bind'):
            deps.seal(cluster, GO_VECTOR, sleep=lambda _: None)
        self.assertEqual(self.fake.volumes['pv-1']['spec']['persistentVolumeReclaimPolicy'], 'Retain')
        self.fake.bind = True
        deps.seal(cluster, GO_VECTOR, sleep=lambda _: None)
        self.assert_sealed('Delete')

    def test_a_concurrent_seal_cannot_record_retain_as_the_original(self):
        cluster = self.cluster()
        deps.prepare(cluster, GO_VECTOR)
        self.fake.reconcile()
        real = self.fake.run
        raced = []
        def racing(args, **kwargs):
            command = args[4:]
            if command[:2] == ['patch', 'pv'] and '"test"' in command[-1] and not raced:
                # Another seal retains the volume between this run's read and patch.
                raced.append(True)
                volume = self.fake.volumes['pv-1']
                volume['metadata']['annotations'] = {deps.KEY_ANNOTATION: GO_VECTOR, deps.RECLAIM_ANNOTATION: 'Delete'}
                volume['spec']['persistentVolumeReclaimPolicy'] = 'Retain'
                volume['metadata']['resourceVersion'] = str(int(volume['metadata']['resourceVersion']) + 1)
            return real(args, **kwargs)
        self.fake.run = racing
        cluster = deps.Cluster(racing, 'kind-test')
        deps.seal(cluster, GO_VECTOR, sleep=lambda _: None)
        self.assertTrue(raced)
        self.assert_sealed('Delete')

    def test_an_unreadable_volume_is_not_reported_as_sealed(self):
        cluster = self.cluster()
        deps.prepare(cluster, GO_VECTOR)
        deps.seal(cluster, GO_VECTOR, sleep=lambda _: None)
        self.fake.volumes['pv-1']['metadata']['annotations'][deps.RECLAIM_ANNOTATION] = 'Delete'
        hidden = self.fake.volumes.pop('pv-1')
        with self.assertRaisesRegex(RuntimeError, 'Could not read volume'):
            deps.seal(cluster, GO_VECTOR, sleep=lambda _: None)
        self.fake.volumes['pv-1'] = hidden

    def test_a_foreign_sealed_claim_is_refused(self):
        cluster = self.cluster()
        deps.prepare(cluster, GO_VECTOR)
        deps.seal(cluster, GO_VECTOR, sleep=lambda _: None)
        self.fake.claims[('ai-sdlc-verifiers', 'deps-' + GO_VECTOR)]['metadata']['labels']['ai-sdlc.io/dependency-state'] = 'filling'
        with self.assertRaisesRegex(RuntimeError, 'not the sealed cache'):
            deps.seal(cluster, GO_VECTOR, sleep=lambda _: None)

    def test_seal_refuses_a_claim_in_use_or_of_another_key(self):
        cluster = self.cluster()
        deps.prepare(cluster, GO_VECTOR, access_mode='ReadWriteMany')
        self.assertEqual(self.fake.claims[('ai-sdlc-ci', 'deps-' + GO_VECTOR)]['spec']['accessModes'], ['ReadWriteMany'])
        finished = [{'metadata': {'name': 'fill-pod'}, 'status': {'phase': 'Succeeded'},
                     'spec': {'volumes': [{'persistentVolumeClaim': {'claimName': 'deps-' + GO_VECTOR}}]}}]
        self.fake.pods = finished
        with self.assertRaisesRegex(RuntimeError, 'Finished pods still reference .*fill-pod'):
            deps.seal(cluster, GO_VECTOR, sleep=lambda _: None)
        self.fake.pods = [{'status': {'phase': 'Running'}, 'spec': {'volumes': [{'persistentVolumeClaim': {'claimName': 'deps-' + GO_VECTOR}}]}}]
        with self.assertRaisesRegex(RuntimeError, 'still uses'):
            deps.seal(cluster, GO_VECTOR, sleep=lambda _: None)
        self.fake.pods[0]['status']['phase'] = 'Succeeded'
        self.fake.claims[('ai-sdlc-ci', 'deps-' + GO_VECTOR)]['metadata']['annotations'][deps.KEY_ANNOTATION] = 'f' * 64
        with self.assertRaisesRegex(RuntimeError, 'No bound work claim'):
            deps.seal(cluster, GO_VECTOR, sleep=lambda _: None)
        with self.assertRaises(ValueError):
            deps.seal(cluster, GO_VECTOR, namespace='ai-sdlc-verifiers')
        with self.assertRaises(ValueError):
            deps.prepare(cluster, GO_VECTOR, access_mode='ReadWriteOncePod')
        self.assertFalse(any(c[0] == 'patch' for c in self.fake.calls))
        with self.assertRaises(ValueError):
            deps.Cluster(self.fake.run, '--kubeconfig=/x')

    def test_cli_key_needs_no_cluster(self):
        with tempfile.TemporaryDirectory() as directory, tempfile.NamedTemporaryFile('w', suffix='.json') as manifest:
            revision = repository(directory)
            json.dump(MANIFEST, manifest)
            manifest.flush()
            printed = []
            import builtins
            original, builtins.print = builtins.print, printed.append
            try:
                self.assertEqual(deps.main(['key', '--project-manifest', manifest.name, '--source', directory, '--revision', revision]), 0)
            finally:
                builtins.print = original
            self.assertEqual(printed, ['deps-' + GO_VECTOR])


if __name__ == '__main__':
    unittest.main()
