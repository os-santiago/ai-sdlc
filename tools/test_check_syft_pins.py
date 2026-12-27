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
            for prefix in ('      - uses: ', '      -   uses:   ', '        uses: '):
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
        self.assertClean(workflow(['      - name: Install\n        run: python3 tools/ci_install_syft.py\n',
                                   '      - name: Scan\n        env:\n          SYFT_CHECK_FOR_APP_UPDATE: "false"\n'
                                   '        run: |\n          set -euo pipefail\n          syft scan "$IMAGE"\n']))

    def test_a_scan_without_an_install_is_refused(self):
        for scan in (SCAN, '      - run: $RUNNER_TEMP/bin/syft version\n', '      - run: SYFT=1 Syft version\n',
                     '      - run: |\n          if true; then\n            syft scan .\n          fi\n',
                     '      - run: sudo syft scan /\n', '      - run: echo ok; syft version\n'):
            with self.subTest(scan=scan):
                self.assertFinding(workflow([scan]), 'runs syft without an earlier unconditional step')

    def test_a_scan_before_the_install_or_in_another_job_is_refused(self):
        self.assertFinding(workflow([SCAN, INSTALL]), 'runs syft without')
        other_job = workflow([INSTALL]) + '  other:\n    runs-on: ubuntu-latest\n    steps:\n' + SCAN
        found = self.assertFinding(other_job, 'job other runs syft without')
        self.assertEqual(len(found), 1)

    def test_a_scan_in_the_install_step_is_refused(self):
        self.assertFinding(workflow(['      - run: |\n          python3 tools/ci_install_syft.py\n'
                                     '          syft version\n']), 'GITHUB_PATH reaches later steps only')
        # Positive twin: an earlier install already put syft on PATH.
        self.assertClean(workflow([INSTALL, '      - run: |\n          python3 tools/ci_install_syft.py\n'
                                   '          syft version\n']))

    def test_a_conditional_or_soft_failing_install_covers_nothing(self):
        for flag in ("        if: github.event_name == 'push'\n", '        continue-on-error: true\n'):
            with self.subTest(flag=flag):
                text = workflow(['      - name: Install\n' + flag + '        run: python3 tools/ci_install_syft.py\n',
                                 SCAN])
                found = self.findings(text)
                self.assertTrue(any('must run unconditionally' in f[2] for f in found), found)
                self.assertTrue(any('runs syft without' in f[2] for f in found), found)

    def test_a_non_posix_shell_install_covers_nothing(self):
        text = workflow(['      - shell: pwsh\n        run: python3 tools/ci_install_syft.py\n', SCAN])
        self.assertFinding(text, 'non-POSIX shell')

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

    def test_comments_and_names_are_not_uses_but_undecodable_nodes_fail_closed(self):
        self.assertClean(workflow(['      - name: Explain Syft\n        run: |\n          # syft runs later\n'
                                   '          true\n']))
        self.assertClean(workflow(['      - env:\n          SYFT_CHECK_FOR_APP_UPDATE: "false"\n        run: true\n']))
        self.assertFinding(workflow(['      - run: [syft, version]\n']), 'cannot read')
        self.assertFinding(workflow(['      - run: "syft version\n']), 'cannot read')

    def test_the_installer_path_itself_is_not_a_use(self):
        self.assertClean(workflow([INSTALL]))

    def test_composite_actions_are_checked(self):
        action = 'runs:\n  using: composite\n  steps:\n    - shell: bash\n      run: syft version\n'
        self.assertFinding(action, 'job composite runs syft without', relative='.github/actions/a/action.yml')
        action = ('runs:\n  using: composite\n  steps:\n'
                  '    - shell: bash\n      run: python3 tools/ci_install_syft.py\n'
                  '    - shell: bash\n      run: syft version\n')
        self.assertClean(action, relative='.github/actions/a/action.yml')

    def test_misindented_jobs_that_mention_syft_are_reported(self):
        text = 'on: push\njobs:\n    sbom:\n      runs-on: ubuntu-latest\n      steps:\n        - run: syft version\n'
        self.assertFinding(text, 'no jobs found under jobs:')
        self.assertClean(text.replace('syft version', 'true'))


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
