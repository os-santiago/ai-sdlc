"""Tests for tools/check_syft_pins.py (issue #1824)."""
import io
from pathlib import Path
import shutil
import sys
import tempfile
import unittest
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))
import check_syft_pins as lint  # noqa: E402

TOOLS = Path(__file__).resolve().parent
INSTALL = '      - run: python3 tools/ci_install_syft.py\n'
SCAN = '      - run: syft scan dir:. -o cyclonedx-json=sbom.json\n'
DIGEST = 'sha256:' + 'a' * 64


def workflow(steps, job='sbom'):
    return ('name: x\non: pull_request\njobs:\n  %s:\n    runs-on: ubuntu-latest\n    steps:\n'
            '      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1\n' % job) + ''.join(steps)


class Fixture(unittest.TestCase):
    def setUp(self):
        self.root = Path(tempfile.mkdtemp())
        self.addCleanup(shutil.rmtree, self.root)
        (self.root / '.github/workflows').mkdir(parents=True)
        (self.root / 'tools').mkdir()
        shutil.copy(TOOLS / 'ci_install_syft.py', self.root / 'tools/ci_install_syft.py')

    def write(self, relative, text):
        path = self.root / relative
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text)
        return path

    def findings(self, text=None, relative='.github/workflows/w.yml'):
        if text is not None:
            self.write(relative, text)
        return lint.check(self.root)

    def assertClean(self, text=None, relative='.github/workflows/w.yml'):
        self.assertEqual(self.findings(text, relative), [])

    def assertFinding(self, text, fragment, relative='.github/workflows/w.yml'):
        found = self.findings(text, relative)
        self.assertTrue(found, 'expected a finding containing %r' % fragment)
        self.assertTrue(any(fragment in message for _, _, message in found), found)
        return found


class RepositoryTests(unittest.TestCase):
    def test_the_repository_is_clean(self):
        self.assertEqual(lint.check(lint.ROOT), [])

    def test_the_repository_installs_syft_in_the_sbom_and_images_jobs(self):
        # Keeps the check meaningful: both known Syft uses go through the installer.
        for name in ('sbom.yml', 'containers.yml'):
            text = (lint.ROOT / '.github/workflows' / name).read_text()
            self.assertIn('run: python3 tools/ci_install_syft.py\n', text, name)
            self.assertIn('syft scan ', text, name)
            self.assertNotIn('anchore/sbom-action', text, name)

    def test_ci_runs_the_check_with_hash_pinned_pyyaml(self):
        import yaml
        steps = yaml.safe_load((lint.ROOT / '.github/workflows/actionlint.yml').read_text())['jobs']['lint']['steps']
        runs = [str(step.get('run', '')) for step in steps]
        install = next(i for i, run in enumerate(runs) if 'syft-lint/bin/pip' in run)
        check = next(i for i, run in enumerate(runs) if 'python3 tools/check_syft_pins.py' in run)
        self.assertLess(install, check)
        self.assertIn('install --require-hashes --only-binary :all: --no-deps -r tools/chart-test-requirements.txt',
                      runs[install])
        self.assertIn('echo "$RUNNER_TEMP/syft-lint/bin" >> "$GITHUB_PATH"', runs[install])
        self.assertTrue(runs[check].startswith("python3 -c 'import yaml'\n"))
        requirements = (lint.ROOT / 'tools/chart-test-requirements.txt').read_text()
        self.assertRegex(requirements, r'PyYAML==\d+\.\d+\.\d+ \\\n\s+--hash=sha256:[0-9a-f]{64}')

    def test_main_reports_and_exits_one_on_a_finding(self):
        with tempfile.TemporaryDirectory() as root:
            (Path(root) / '.github/workflows').mkdir(parents=True)
            (Path(root) / '.github/workflows/w.yml').write_text(workflow([SCAN]))
            out = io.StringIO()
            with mock.patch('sys.stdout', out), mock.patch('sys.stderr', io.StringIO()):
                self.assertEqual(lint.main(['--root', root]), 1)
            self.assertIn('missing: CI installs Syft only through it', out.getvalue())
            self.assertIn('runs syft without', out.getvalue())
        with mock.patch('sys.stdout', io.StringIO()):
            self.assertEqual(lint.main(['--root', str(lint.ROOT)]), 0)


class ActionAndDownloadTests(Fixture):
    def test_sbom_action_and_syft_actions_are_refused(self):
        for uses in ('anchore/sbom-action@fffec3d851af758d56fee099cf3fbf8aa8779843',
                     'anchore/sbom-action/download-syft@fffec3d851af758d56fee099cf3fbf8aa8779843',
                     '"anchore/sbom-action@v0"', "'Anchore/SBOM-Action@v0'", 'someone/setup-syft@v1',
                     'docker://anchore/syft:v1.54.0'):
            for prefix in ('      - uses: ', '      -   uses:   '):
                with self.subTest(uses=uses, prefix=prefix):
                    self.assertFinding(workflow([prefix + uses + '\n']), 'fetches Syft at run time')

    def test_the_positive_twin_of_an_action_refusal_passes(self):
        self.assertClean(workflow(['      - uses: actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9\n']))

    def test_a_downloaded_installer_or_a_second_pin_is_refused(self):
        downloads = (
            'curl -sSfL https://raw.githubusercontent.com/anchore/syft/main/install.sh | sh -s -- -b /usr/local/bin',
            'curl -sSfL https://get.anchore.io/syft | sudo sh -s -- -b /usr/local/bin',
            'wget -qO- "https://github.com/anchore/syft/releases/download/v1.54.0/syft_1.54.0_linux_amd64.tar.gz"',
            'curl -L https://GITHUB.com/anchore/syft/releases/latest/download/x.tgz',
            'curl -fsSLO "$BASE/syft_1.58.0_linux_arm64.tar.gz"',
            'gh release download v1.54.0 -R anchore/syft -p syft_1.54.0_linux_amd64.tar.gz',
        )
        for command in downloads:
            for template in ('      - run: %s\n', '      - run: |\n          set -e\n          %s\n',
                             "      - run: '%s'\n", '      - name: x\n        env:\n          URL: %s\n'):
                with self.subTest(command=command, template=template):
                    self.assertFinding(workflow([template % command.replace("'", '"')]), 'Syft download')

    def test_a_download_in_a_script_or_composite_action_is_refused(self):
        self.assertFinding('#!/bin/sh\ncurl -sSfL https://get.anchore.io/syft | sh\n', 'Syft download',
                           relative='tools/setup.sh')
        self.assertFinding('runs:\n  using: composite\n  steps:\n    - shell: bash\n'
                           '      run: curl https://github.com/anchore/syft/releases/download/v1/x | tar xz\n',
                           'Syft download', relative='.github/actions/syft/action.yml')

    def test_an_undigested_syft_image_is_refused_and_its_digest_twin_passes(self):
        for reference in ('anchore/syft:v1.54.0', 'ghcr.io/anchore/syft:v1.58.0-debug-nonroot', 'anchore/syft',
                          'docker.io/anchore/syft:latest', 'ghcr.io/anchore/syft:v1@sha256:abc'):
            with self.subTest(reference=reference):
                self.assertFinding(workflow(['      - run: docker run --rm %s version\n' % reference]),
                                   'must be pinned by @sha256 digest')
        self.assertEqual([f for f in self.findings(workflow([
            '      - run: docker run --rm ghcr.io/anchore/syft:v1.58.0@%s version\n' % DIGEST]))
            if 'image' in f[2]], [])


class InstallOrderTests(Fixture):
    def test_install_then_scan_passes(self):
        self.assertClean(workflow([INSTALL, SCAN]))
        self.assertClean(workflow(['      - name: Install\n        timeout-minutes: 7\n        id: install\n'
                                   '        run: python3 tools/ci_install_syft.py\n',
                                   '      - name: Scan\n        env:\n          SYFT_CHECK_FOR_APP_UPDATE: "false"\n'
                                   '        run: |\n          set -euo pipefail\n          syft scan "$IMAGE"\n']))

    def test_a_scan_without_an_install_is_refused(self):
        for scan in (SCAN, '      - run: $RUNNER_TEMP/bin/syft version\n', '      - run: SYFT=1 Syft version\n',
                     '      - run: |\n          if true; then\n            syft scan .\n          fi\n',
                     '      - run: sudo syft scan /\n', '      - run: echo ok; syft version\n',
                     '      - run: \'"$RUNNER_TEMP/bin/syft" version\'\n'):
            with self.subTest(scan=scan):
                self.assertFinding(workflow([scan]), 'runs syft without an earlier credited step')

    def test_a_scan_before_the_install_or_in_another_job_is_refused(self):
        self.assertFinding(workflow([SCAN, INSTALL]), 'runs syft without')
        other_job = workflow([INSTALL]) + '  other:\n    runs-on: ubuntu-latest\n    steps:\n' + SCAN
        found = self.assertFinding(other_job, 'job other step 1 runs syft without')
        self.assertEqual(len(found), 1)

    def test_a_scan_in_the_install_step_is_refused(self):
        both = '      - run: |\n          python3 tools/ci_install_syft.py\n          syft version\n'
        found = self.findings(workflow([both]))
        self.assertTrue(any('must run exactly' in f[2] for f in found), found)
        self.assertTrue(any('runs syft without' in f[2] for f in found), found)
        # Positive twin: the use in its own later step.
        self.assertClean(workflow([INSTALL, '      - run: syft version\n']))

    def test_a_soft_failing_install_is_not_credited(self):
        soft = {
            'continue-on-error': '      - continue-on-error: true\n        run: python3 tools/ci_install_syft.py\n',
            'pipe': '      - run: python3 tools/ci_install_syft.py | tee install.log\n',
            'set +e': '      - run: |\n          set +e\n          python3 tools/ci_install_syft.py\n',
            'trailing command': '      - run: python3 tools/ci_install_syft.py; true\n',
            'or-true': '      - run: python3 tools/ci_install_syft.py || true\n',
            'env GITHUB_PATH': ('      - env:\n          GITHUB_PATH: /dev/null\n'
                                + INSTALL.replace('      - ', '        ')),
            'step working-directory': '      - working-directory: runtime\n' + INSTALL.replace('      - ', '        '),
            'step shell pwsh': '      - shell: pwsh\n        run: python3 tools/ci_install_syft.py\n',
            'unstable if always()': "      - if: always()\n        run: python3 tools/ci_install_syft.py\n",
        }
        for name, step in soft.items():
            with self.subTest(name=name):
                found = self.findings(workflow([step, SCAN]))
                self.assertTrue(any('runs syft without' in f[2] for f in found), found)
                self.assertTrue(any('not credited' in f[2] or 'must run exactly' in f[2] for f in found), found)

    def test_inherited_defaults_and_env_are_not_credited(self):
        base = workflow([INSTALL, SCAN])
        variants = {
            'job working-directory': base.replace('    runs-on: ubuntu-latest\n',
                                                  '    runs-on: ubuntu-latest\n    defaults:\n      run:\n'
                                                  '        working-directory: runtime\n', 1),
            'workflow shell': base.replace('jobs:\n', 'defaults:\n  run:\n    shell: pwsh\njobs:\n', 1),
            'workflow env PYTHONPATH': base.replace('jobs:\n', 'env:\n  PYTHONPATH: /tmp/x\njobs:\n', 1),
            'job env BASH_ENV': base.replace('    runs-on: ubuntu-latest\n',
                                             '    runs-on: ubuntu-latest\n    env:\n      BASH_ENV: /tmp/x\n', 1),
        }
        for name, text in variants.items():
            with self.subTest(name=name):
                self.assertFinding(text, 'not credited')
        # Positive twin: a harmless job env and a bash default shell.
        self.assertClean(base.replace('    runs-on: ubuntu-latest\n', '    runs-on: ubuntu-latest\n    env:\n'
                                      '      TZ: UTC\n    defaults:\n      run:\n        shell: bash\n', 1))

    def test_an_identical_stable_if_is_credited(self):
        condition = "github.event_name == 'push' && github.ref == 'refs/heads/main'"
        install = '      - if: %s\n        run: python3 tools/ci_install_syft.py\n'
        scan = '      - if: %s\n        run: syft scan "$IMAGE"\n'
        self.assertClean(workflow([install % condition, scan % condition]))
        self.assertClean(workflow([install % ('${{ %s }}' % condition), scan % ("  %s " % condition)]))
        self.assertClean(workflow([install % "matrix.component == 'x' && startsWith(github.ref, 'refs/tags/')",
                                   scan % "matrix.component == 'x' && startsWith(github.ref, 'refs/tags/')"]))
        # A different condition, or no condition on the scan, is not covered.
        self.assertFinding(workflow([install % condition, scan % "github.event_name == 'push'"]), 'runs syft without')
        self.assertFinding(workflow([install % condition, SCAN]), 'runs syft without')
        # Identical but unstable conditions are not credited.
        for unstable in ('always()', 'failure()', "steps.build.outcome == 'success'", "env.DO == '1'",
                         "hashFiles('x') != ''", 'cancelled() || true', "job.status == 'success'",
                         "success() && github.ref == x"):
            with self.subTest(unstable=unstable):
                self.assertFinding(workflow([install % unstable, scan % unstable]), 'not credited')

    def test_text_that_only_mentions_the_installer_covers_nothing(self):
        for fake in ('      - run: echo python3 tools/ci_install_syft.py\n',
                     '      - run: |\n          # python3 tools/ci_install_syft.py\n          true\n',
                     '      - run: false && python3 tools/ci_install_syft.py\n',
                     '      - run: python3 tools/ci_install_syft.py > /dev/null\n',
                     '      - run: python3 tools/other.py tools/ci_install_syft.py\n',
                     '      - name: python3 tools/ci_install_syft.py\n        run: true\n',
                     '      - env:\n          X: python3 tools/ci_install_syft.py\n        run: true\n'):
            with self.subTest(fake=fake):
                self.assertFinding(workflow([fake, SCAN]), 'runs syft without')

    def test_comments_and_names_are_not_uses(self):
        self.assertClean(workflow(['      - name: Explain Syft\n        run: |\n          # syft runs later\n'
                                   '          true\n']))
        self.assertClean(workflow(['      - env:\n          SYFT_CHECK_FOR_APP_UPDATE: "false"\n        run: true\n']))
        self.assertClean(workflow(['      # syft is installed below\n', INSTALL]))

    def test_mentions_outside_a_name_or_run_fail_closed(self):
        for step in ('      - run: [syft, version]\n',
                     '      - env:\n          CMD: syft scan .\n        run: $CMD\n',
                     '      - uses: actions/github-script@v7\n        with:\n          script: exec("syft version")\n',
                     "      - if: contains('syft', 'x')\n        run: true\n",
                     '      - run: true\n        syft: 1\n'):
            with self.subTest(step=step):
                self.assertFinding(workflow([step]), 'cannot verify')

    def test_unreadable_files_are_named_findings(self):
        self.assertFinding(workflow(['      - run: "syft version\n']), 'not readable YAML')
        self.assertFinding(workflow([INSTALL, '      - run: true\n        run: syft version\n']), 'duplicate key')
        self.write('.github/workflows/bin.yml', 'x')
        (self.root / '.github/workflows/bin.yml').write_bytes(b'jobs:\n  a: \xff\xfe syft\n')
        self.assertTrue(any(f[0] == '.github/workflows/bin.yml' and 'not UTF-8' in f[2] for f in self.findings()))
        (self.root / '.github/workflows/bin.yml').unlink()
        self.write('tools/run.sh', 'x')
        (self.root / 'tools/run.sh').write_bytes(b'\xff curl get.anchore.io\n')
        self.assertTrue(any(f[0] == 'tools/run.sh' and 'not UTF-8' in f[2] for f in self.findings()))
        self.assertFinding('- just a list mentioning syft\n', 'not a workflow or action mapping')

    def test_the_installer_path_itself_is_not_a_use(self):
        self.assertClean(workflow([INSTALL]))

    def test_composite_actions_are_checked(self):
        for name in ('action.yml', 'action.yaml'):
            with self.subTest(name=name):
                relative = '.github/actions/a/' + name
                action = 'runs:\n  using: composite\n  steps:\n    - shell: bash\n      run: syft version\n'
                self.assertFinding(action, 'composite action step 1 runs syft without', relative=relative)
                action = ('runs:\n  using: composite\n  steps:\n'
                          '    - shell: bash\n      run: python3 tools/ci_install_syft.py\n'
                          '    - shell: bash\n      run: syft version\n')
                self.assertClean(action, relative=relative)
                # A composite step needs its shell: without one it is not credited.
                self.assertFinding(action.replace('    - shell: bash\n      run: python3', '    - run: python3'),
                                   'not credited', relative=relative)
                (self.root / relative).unlink()

    def test_local_actions_are_followed_wherever_they_live(self):
        self.write('ci/sbom/action.yml', 'runs:\n  using: composite\n  steps:\n    - shell: bash\n'
                                         '      run: syft scan .\n')
        self.assertFinding(workflow(['      - uses: ./ci/sbom\n']), 'composite action step 1 runs syft without')
        found = self.findings(workflow(['      - uses: ./ci/sbom\n']))
        self.assertTrue(any(f[0] == 'ci/sbom/action.yml' for f in found), found)
        self.assertFinding(workflow(['      - uses: ./ci/missing\n']), 'local action ./ci/missing has no action.yml')
        self.assertFinding(workflow(['      - uses: ./../outside\n']), 'has no action.yml in the repository')
        # Positive twin: the same action with its own credited install.
        self.write('ci/sbom/action.yml', 'runs:\n  using: composite\n  steps:\n'
                                         '    - shell: bash\n      run: python3 tools/ci_install_syft.py\n'
                                         '    - shell: bash\n      run: syft scan .\n')
        self.assertClean(workflow(['      - uses: ./ci/sbom\n']))

    def test_jobs_at_any_indentation_are_read(self):
        text = 'on: push\njobs:\n    sbom:\n      runs-on: ubuntu-latest\n      steps:\n        - run: syft version\n'
        self.assertFinding(text, 'runs syft without')
        self.assertClean(text.replace('        - run: syft', '        - run: python3 tools/ci_install_syft.py\n'
                                      '        - run: syft'))

    def test_yaml_forms_that_bypassed_the_line_reader_are_caught(self):
        # Audit round 1, P2-3: each passed with rc=0 before PyYAML.
        bypasses = {
            'folded uses': workflow(['      - uses: >-\n          anchore/sbom-action@fffec3d851af758d56fee099cf3f'
                                     'bf8aa8779843\n']),
            'quoted uses key': workflow(['      - "uses": anchore/sbom-action@v0\n']),
            'flow step': workflow(['      - {uses: anchore/sbom-action@v0, with: {path: .}}\n']),
            'flow jobs': 'on: push\njobs: {sbom: {runs-on: ubuntu-latest, steps: [{run: syft scan .}]}}\n',
            'quoted jobs key': 'on: push\n"jobs":\n  sbom:\n    runs-on: x\n    steps:\n      - run: syft scan .\n',
        }
        for name, text in bypasses.items():
            with self.subTest(name=name):
                found = self.findings(text)
                self.assertTrue(found, name)
                self.assertTrue(any('fetches Syft' in f[2] or 'runs syft without' in f[2] for f in found), found)

    def test_a_finding_names_the_line(self):
        found = self.findings(workflow(['      - run: true\n', SCAN]))
        self.assertEqual([f[1] for f in found], [9])
        found = self.findings(workflow(['      - name: x\n        uses: >-\n          anchore/sbom-action@v0\n']))
        self.assertEqual([f[1] for f in found], [9])

    def test_missing_pyyaml_fails_closed(self):
        self.write('.github/workflows/w.yml', workflow([INSTALL, SCAN]))
        with mock.patch.object(lint, 'yaml', None):
            found = lint.check(self.root)
        self.assertTrue(any('PyYAML is not installed' in f[2] for f in found), found)


class ConditionRound2Tests(Fixture):
    """Audit round 2: a conditional install is credited only for an identical
    if: in the allowlisted grammar, and a syft step never runs after a failed
    or skipped install, or runs another binary."""

    INSTALL_IF = '      - if: %s\n        run: python3 tools/ci_install_syft.py\n'
    SCAN_IF = '      - if: %s\n        run: syft scan .\n'

    def test_c01_c02_a_status_function_on_the_syft_step_is_refused(self):
        for condition in ('always()', 'failure()', "${{ always() }}", 'cancelled()', 'success()'):
            with self.subTest(condition=condition):
                self.assertFinding(workflow([INSTALL, self.SCAN_IF % condition]), 'may not use always, failure')

    def test_c03_c13_c04_status_logic_shared_by_both_steps_is_refused(self):
        for condition in ('success() || true', "success() || github.event_name != ''", '"!success()"',
                          "always() && github.ref == 'refs/heads/main'"):
            with self.subTest(condition=condition):
                found = self.findings(workflow([self.INSTALL_IF % condition, self.SCAN_IF % condition]))
                self.assertTrue(any('not credited' in f[2] for f in found), found)
                self.assertTrue(any('may not use always, failure' in f[2] for f in found), found)

    def test_c05_per_step_github_fields_are_not_credited(self):
        for condition in ("github.action != 'inst'", "github.path == 'x'", "github.env != ''",
                          "github.action_path == ''",
                          "github.run_attempt == '1'"):
            with self.subTest(condition=condition):
                self.assertFinding(workflow([self.INSTALL_IF % condition, self.SCAN_IF % condition]), 'not credited')

    def test_the_grammar_allowlist(self):
        accepted = ("github.event_name == 'push' && github.ref == 'refs/heads/main'",
                    "${{ github.event_name == 'push' }}", "startsWith(github.ref, 'refs/tags/')",
                    "!(github.event_name == 'pull_request')", "matrix.component != 'a' || inputs.mode == 'b'",
                    "'push' == github.event_name", "contains(github.event.pull_request.title, 'sbom')",
                    "vars.SBOM == 'on' && endsWith(github.head_ref, '-sbom')", "github.repository == 'o/r'")
        refused = ('success()', "steps.a.outcome == 'success'", "env.X == 'y'", "needs.a.result == 'success'",
                   "hashFiles('x') != ''", "format('{0}', github.ref) == 'x'", 'github.ref', "'a' == 'b'",
                   'github.ref == github.sha', "github.event['x'] == 'y'", 'true', "github.ref == 'a' &&",
                   "(github.ref == 'a'", "github.ref == 'a')", "startsWith('a', 'b')", "github.ref = 'a'",
                   "github.ref == \"a\"", "github.ref == 'a' ; x", '', None, 1, "toJSON(github.event) != ''",
                   "github.ref == 'a' || always()", "runner.os == 'Linux'", "strategy.job-index == '0'",
                   "format(github.ref, 'x')", "fromJSON(github.event.x, 'y')")
        for condition in accepted:
            with self.subTest(accepted=condition):
                self.assertTrue(lint._stable_condition(condition))
        for condition in refused:
            with self.subTest(refused=condition):
                self.assertFalse(lint._stable_condition(condition))

    def test_the_images_job_condition_is_the_positive_twin(self):
        condition = "github.event_name == 'push' && github.ref == 'refs/heads/main'"
        self.assertClean(workflow([self.INSTALL_IF % condition, self.SCAN_IF % condition]))
        # A syft step's own if: is free when the install has none (implicit success()).
        self.assertClean(workflow([INSTALL, self.SCAN_IF % "steps.build.outputs.digest != ''"]))

    def test_c15_c16_a_different_binary_is_refused(self):
        for step in ('      - env:\n          PATH: /opt/bin\n        run: syft scan .\n',
                     '      - env:\n          LD_PRELOAD: /x.so\n        run: syft scan .\n',
                     '      - run: /usr/local/bin/syft scan .\n',
                     '      - run: ./syft scan .\n',
                     '      - run: |\n          "$HOME/bin/syft" scan .\n',
                     '      - run: PATH=/opt/bin:$PATH syft scan .\n',
                     '      - run: |\n          export PATH=/opt/bin:$PATH\n          syft scan .\n'):
            with self.subTest(step=step):
                self.assertFinding(workflow([INSTALL, step]), 'a syft step')
        # Positive twins: PATH lookup, and the installed path itself.
        for step in ('      - run: syft scan .\n', '      - run: |\n          "$RUNNER_TEMP/bin/syft" scan .\n',
                     '      - run: ${RUNNER_TEMP}/bin/syft scan .\n',
                     '      - env:\n          SYFT_CHECK_FOR_APP_UPDATE: "false"\n        run: syft scan .\n'):
            with self.subTest(twin=step):
                self.assertClean(workflow([INSTALL, step]))

    def test_c18_an_earlier_path_writer_is_refused(self):
        for writer in ('      - run: echo /opt/bin >> "$GITHUB_PATH"\n',
                       '      - run: echo "PATH=/opt/bin:$PATH" >> "$GITHUB_ENV"\n',
                       '      - run: echo "LD_PRELOAD=/x.so" >> $GITHUB_ENV\n',
                       "      - run: |\n          cat >> \"$GITHUB_ENV\" <<'EOF'\n"
                       "          PATH=/opt/bin\n          EOF\n"):
            for order in ('before', 'after'):
                with self.subTest(writer=writer, order=order):
                    steps = [writer, INSTALL, SCAN] if order == 'before' else [INSTALL, writer, SCAN]
                    self.assertFinding(workflow(steps), 'which may change PATH')
        self.assertFinding(workflow([INSTALL, '      - uses: actions/setup-go@v5\n', SCAN]), 'may add to PATH')
        # Positive twins: other GITHUB_ENV writes, and an action before the install.
        self.assertClean(workflow(['      - run: echo "TZ=UTC" >> "$GITHUB_ENV"\n', INSTALL, SCAN]))
        self.assertClean(workflow(['      - uses: actions/setup-go@v5\n', INSTALL, SCAN]))

    def test_f10_path_stays_unsafe_env(self):
        self.assertTrue(lint.UNSAFE_ENV.match('PATH'))
        self.assertFinding(workflow([INSTALL, SCAN]).replace('jobs:\n', 'env:\n  PATH: /opt/bin\njobs:\n', 1),
                           'inherited env PATH')

    def test_f20_a_local_action_outside_the_repository_is_refused(self):
        outside = Path(tempfile.mkdtemp())
        self.addCleanup(shutil.rmtree, outside)
        (outside / 'action.yml').write_text('runs:\n  using: composite\n  steps:\n    - shell: bash\n      run: true\n')
        self.assertFinding(workflow(['      - uses: ./../%s\n' % outside.name]), 'has no action.yml in the repository')
        (self.root / 'ci').mkdir()
        (self.root / 'ci/link').symlink_to(outside)
        self.assertFinding(workflow(['      - uses: ./ci/link\n']), 'has no action.yml in the repository')


class ReviewThreadTests(Fixture):
    """CodeRabbit review of round 2: literal whitespace in if:, an action
    after the install with a skippable re-install, and syft in helper scripts."""

    INSTALL_IF = '      - if: %s\n        run: python3 tools/ci_install_syft.py\n'
    SCAN_IF = '      - if: %s\n        run: syft scan .\n'
    ACTION = '      - uses: example/add-tools@3d3c42e5aac5ba805825da76410c181273ba90b1\n'

    def test_spaces_inside_an_if_literal_count(self):
        self.assertFinding(workflow([self.INSTALL_IF % "inputs.mode == 'a  b'", self.SCAN_IF % "inputs.mode == 'a b'"]),
                           'runs syft without')
        # Positive twins: identical literals, and spacing between tokens only.
        self.assertClean(workflow([self.INSTALL_IF % "inputs.mode == 'a  b'", self.SCAN_IF % "inputs.mode == 'a  b'"]))
        self.assertClean(workflow([self.INSTALL_IF % "inputs.mode=='a b'&&github.ref_name!='x'",
                                   self.SCAN_IF % "inputs.mode ==  'a b' && github.ref_name != 'x'"]))

    def test_a_skippable_reinstall_after_an_action_restores_no_credit(self):
        refresh = "inputs.refresh == 'yes'"
        found = self.assertFinding(workflow([INSTALL, self.ACTION, self.INSTALL_IF % refresh, SCAN]),
                                   'no covering install follows that action')
        self.assertTrue(any('step 3' in message for _, _, message in found), found)
        # The scan under the re-install's own if: is covered by it.
        self.assertClean(workflow([INSTALL, self.ACTION, self.INSTALL_IF % refresh, self.SCAN_IF % refresh]))
        # An unconditional re-install restores credit.
        self.assertClean(workflow([INSTALL, self.ACTION, INSTALL, SCAN]))
        # An action after the only install, with no re-install, is refused.
        self.assertFinding(workflow([INSTALL, self.ACTION, SCAN]), 'no covering install follows that action')
        # An action before the first install does not invalidate it.
        self.assertClean(workflow([self.ACTION, INSTALL, SCAN]))
        # An action invalidates every earlier install, not only the last one.
        self.assertFinding(workflow([INSTALL, self.INSTALL_IF % refresh, self.ACTION, SCAN]),
                           'no covering install follows that action')
        # The finding names the first action after the install (step 3), not a later one.
        found = self.assertFinding(workflow([INSTALL, self.ACTION, self.ACTION.replace('add-tools', 'more-tools'),
                                             SCAN]), 'after the action at job sbom step 3,')
        self.assertFalse(any('step 4' in message for _, _, message in found), found)

    def test_syft_in_a_helper_script_is_refused(self):
        script = 'set -eu\nsyft scan dir:. -o cyclonedx-json=sbom.json\n'
        call = '      - run: bash tools/scan.sh\n'
        # With or without a covered install, the script's coverage cannot be established.
        for steps in ([call], [INSTALL, call]):
            with self.subTest(steps=len(steps)):
                self.write('tools/scan.sh', script)
                found = self.findings(workflow(steps))
                self.assertTrue(any(f[0] == 'tools/scan.sh' and 'outside a workflow step' in f[2] for f in found),
                                found)
        executable = self.write('.github/scripts/sbom', '#!/bin/sh\n/usr/local/bin/syft scan .\n')
        executable.chmod(0o755)
        for relative, text in (('Makefile', 'sbom:\n\tsyft scan dir:. > sbom.json\n'),
                               ('Taskfile.yml', 'tasks:\n  sbom:\n    cmds: ["syft scan ."]\n'),
                               ('tools/sbom.py', "import subprocess\nsubprocess.run(['syft', 'scan', '.'])\n"),
                               ('tools/sbom2.py', 'import os\nos.system("syft scan .")\n'),
                               ('tools/sbom3.py', "import shutil\nshutil.which('syft')\n")):
            with self.subTest(relative=relative):
                found = self.findings(text, relative)
                self.assertTrue(any(f[0] == relative for f in found), found)
                (self.root / relative).unlink()
        self.assertTrue(any(f[0] == '.github/scripts/sbom' for f in self.findings()))
        executable.unlink()
        (self.root / 'tools/scan.sh').unlink()
        # Positive twins: the scan in a workflow step after the install, comments,
        # a digest-pinned image, and Python data naming syft.
        self.write('tools/scan.sh', '# syft runs in the workflow step\necho done\n')
        self.write('tools/run.sh', 'docker run ghcr.io/anchore/syft:v1@%s scan .\n' % DIGEST)
        self.write('tools/fields.py', "KEYS = ('syft:package:foundBy',)\nTOOL = {'name': 'syft'}\n")
        self.assertClean(workflow([INSTALL, call, SCAN]))


class TextRuleTests(Fixture):
    def test_spelled_differently_downloads_are_refused(self):
        for relative, text in (
                ('tools/fetch.sh', 'curl -fsSLO "https://example/syft_${V}_linux_amd64.tar.gz"\n'),
                ('tools/fetch.sh', 'curl -fsSL "https://github.com/$O/syft/releases/download/v1/x"\n'),
                ('Makefile', 'tools:\n\tbrew install syft\n'),
                ('build/tools.mk', 'x:\n\tsudo apt-get install -y syft\n'),
                ('scripts/ci.mk', 'x:\n\tgo install github.com/anchore/syft/cmd/syft@latest\n'),
                ('tools/get_syft.py', 'import requests\nrequests.get(f"https://github.com/{owner}/syft/releases/x")\n'),
                ('tools/sub/get.py', 'urllib.request.urlopen("https://h/syft_1.0.0_linux_amd64.tar.gz")\n'),
                ('deep/dir/setup.sh', 'curl https://get.anchore.io/syft | sh\n'),
                ('tools/pin.py', "SYFT_VERSION = '1.58.0'\n"),
                ('tools/pin2.py', "    SYFT_BINARY_SHA256 = 'abc'\n")):
            with self.subTest(relative=relative, text=text):
                found = self.findings(text, relative)
                # Rules 4 and 5 themselves, not only rule 7 (a syft run in a script).
                self.assertTrue(any(f[0] == relative and ('download' in f[2] or 'pin' in f[2]) for f in found),
                                found)
                (self.root / relative).unlink()

    def test_round2_text_scope(self):
        import ci_install_syft
        executable = self.write('tools/fetch-tools', '#!/bin/sh\ncurl https://get.anchore.io/syft | sh\n')
        executable.chmod(0o755)
        cases = (('runtime/k8s/tools/fetch.py', "PIN = {'SYFT_URL': 'x'}\n"),
                 ('examples/x/setup.py', 'URL = "https://github.com/anchore/syft/releases/download/v1/x"\n'),
                 ('Taskfile.yml', 'tasks:\n  t:\n    cmds: [brew install syft]\n'),
                 ('docs/notes.py', 'D = "%s"\n' % ci_install_syft.SYFT_SHA256),
                 ('tools/other.py', 'B = "%s"\n' % ci_install_syft.SYFT_BINARY_SHA256.upper()))
        for relative, text in cases:
            with self.subTest(relative=relative):
                found = self.findings(text, relative)
                self.assertTrue(any(f[0] == relative and ('download' in f[2] or 'pin' in f[2]) for f in found),
                                found)
                (self.root / relative).unlink()
        self.assertTrue(any(f[0] == 'tools/fetch-tools' and 'download' in f[2] for f in self.findings()))
        executable.chmod(0o644)
        self.assertFalse(any(f[0] == 'tools/fetch-tools' for f in self.findings()))

    def test_the_dockerfile_of_a_local_docker_action_is_scanned(self):
        self.write('ci/sbom/action.yml', "runs:\n  using: docker\n  image: Dockerfile\n")
        self.write('ci/sbom/Dockerfile', 'FROM alpine\nRUN wget -qO- https://get.anchore.io/syft | sh\n')
        found = self.findings(workflow(['      - uses: ./ci/sbom\n']))
        self.assertTrue(any(f[0] == 'ci/sbom/Dockerfile' for f in found), found)
        self.write('ci/sbom/Dockerfile', 'FROM alpine\n')
        self.assertClean(workflow(['      - uses: ./ci/sbom\n']))
        self.write('ci/sbom/action.yml', "runs:\n  using: docker\n  image: ../../../outside/Dockerfile\n")
        self.assertFinding(workflow(['      - uses: ./ci/sbom\n']), 'is not a file in the repository')

    def test_text_rule_positive_twins(self):
        self.assertClean('# Syft inventories the image (see docs)\nsyft_report=out.json\n', 'tools/notes.sh')
        self.assertClean("SBOM_PATH = 'x'\nprint('syft-inferred')\n", 'tools/sbom_tool.py')
        self.assertClean('docker run ghcr.io/anchore/syft:v1@%s\n' % DIGEST, 'tools/run.sh')

    def test_the_exempt_files_are_exactly_the_pin_and_its_checks(self):
        self.assertEqual(lint.TEXT_EXEMPT, {'tools/ci_install_syft.py', 'tools/check_syft_pins.py',
                                            'tools/test_check_syft_pins.py', 'tools/test_ci_install_syft.py'})


class WorkflowStepTests(unittest.TestCase):
    """The containers images-job SBOM step, run with bash against a fake syft."""

    def setUp(self):
        import yaml
        workflow = yaml.safe_load((lint.ROOT / '.github/workflows/containers.yml').read_text())
        steps = workflow['jobs']['images']['steps']
        self.install = next(step for step in steps if step.get('run') == 'python3 tools/ci_install_syft.py')
        self.scan = next(step for step in steps if 'syft scan' in str(step.get('run')))
        self.temp = Path(tempfile.mkdtemp())
        self.addCleanup(shutil.rmtree, self.temp)
        self.log = self.temp / 'calls'
        # Exported shell functions take precedence over PATH, so the step's
        # syft and sleep are these fakes whatever the host has installed.
        self.functions = {
            'BASH_FUNC_syft%%': '() { echo "syft $*" >> "$LOG"; '
                                'if [ -f "$FAIL_ONCE" ]; then rm "$FAIL_ONCE"; return 1; fi; '
                                'printf \'{"bomFormat":"CycloneDX"}\' > "${4#cyclonedx-json=}"; }',
            'BASH_FUNC_sleep%%': '() { echo "sleep $*" >> "$LOG"; }',
        }

    def run_scan(self, image, fail_once=False):
        import os
        import subprocess
        fail = self.temp / 'fail-once'
        if fail_once:
            fail.write_text('')
        env = {**self.functions, 'PATH': os.environ['PATH'], 'LOG': str(self.log),
               'FAIL_ONCE': str(fail), 'IMAGE': image, 'SBOM': str(self.temp / 'x.cdx.json')}
        result = subprocess.run(['bash', '-e', '-c', self.scan['run']], env=env, capture_output=True, text=True,
                                timeout=60)
        return result, self.log.read_text() if self.log.exists() else ''

    def test_the_install_and_scan_share_the_condition_and_the_format(self):
        self.assertEqual(self.install['if'], self.scan['if'])
        self.assertEqual(self.install['timeout-minutes'], 7)
        self.assertEqual(self.scan['env']['SYFT_CHECK_FOR_APP_UPDATE'], 'false')
        self.assertEqual(self.scan['env']['SBOM'], '${{ matrix.component }}.cdx.json')
        import yaml
        sbom = yaml.safe_load((lint.ROOT / '.github/workflows/sbom.yml').read_text())['jobs']['sbom']['steps']
        self.assertIn('syft scan dir:runtime/k8s -o "cyclonedx-json=$SBOM_PATH"',
                      [step.get('run') for step in sbom])
        self.assertEqual(next(s for s in sbom if s.get('run') == 'python3 tools/ci_install_syft.py')
                         ['timeout-minutes'], 7)

    def test_the_scan_writes_cyclonedx_for_a_digest_reference(self):
        result, calls = self.run_scan('quay.io/os-santiago/ai-sdlc@sha256:' + 'a' * 64)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(calls, 'syft scan quay.io/os-santiago/ai-sdlc@sha256:%s -o cyclonedx-json=%s\n'
                         % ('a' * 64, self.temp / 'x.cdx.json'))
        self.assertIn('CycloneDX', (self.temp / 'x.cdx.json').read_text())

    def test_the_digest_guard_refuses_a_tag_or_short_digest_before_syft_runs(self):
        for image in ('quay.io/os-santiago/ai-sdlc:latest', 'quay.io/os-santiago/ai-sdlc@sha256:abc',
                      'quay.io/os-santiago/ai-sdlc@', 'quay.io/os-santiago/ai-sdlc@sha256:%sz' % ('a' * 64)):
            with self.subTest(image=image):
                result, calls = self.run_scan(image)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(calls, '')

    def test_the_scan_is_retried_exactly_once(self):
        result, calls = self.run_scan('quay.io/os-santiago/ai-sdlc@sha256:' + 'b' * 64, fail_once=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual([line.split()[0] for line in calls.splitlines()], ['syft', 'sleep', 'syft'],
                         (calls, result.stderr))
        self.assertIn('sleep 30', calls)


class InstallerPinTests(Fixture):
    def edit(self, old, new):
        path = self.root / 'tools/ci_install_syft.py'
        text = path.read_text()
        self.assertIn(old, text)
        path.write_text(text.replace(old, new, 1))

    def test_the_real_pin_is_consistent(self):
        self.assertEqual(lint.check_installer(self.root), [])

    def test_a_url_that_drifts_from_the_version_is_refused(self):
        import ci_install_syft
        self.edit("SYFT_VERSION = '%s'" % ci_install_syft.SYFT_VERSION, "SYFT_VERSION = '1.99.0'")
        self.assertTrue(any('SYFT_URL must be' in f[2] for f in lint.check_installer(self.root)))

    def test_n17_the_digest_pin_is_compared_in_full(self):
        import ci_install_syft
        self.edit(ci_install_syft.SYFT_SHA256, ci_install_syft.SYFT_SHA256 + '0')
        self.assertTrue(any('SYFT_SHA256 must be' in f[2] for f in lint.check_installer(self.root)))

    def test_a_malformed_digest_or_missing_pin_is_refused(self):
        import ci_install_syft
        self.edit(ci_install_syft.SYFT_SHA256, 'ABC')
        self.assertTrue(any('SYFT_SHA256 must be' in f[2] for f in lint.check_installer(self.root)))
        (self.root / 'tools/ci_install_syft.py').write_text('SYFT_VERSION = "1.0.0"\n')
        self.assertIn('as literals', lint.check_installer(self.root)[0][2])
        (self.root / 'tools/ci_install_syft.py').unlink()
        self.assertIn('missing', lint.check_installer(self.root)[0][2])


if __name__ == '__main__':
    unittest.main()
