"""Static checks of the Playwright Java toolchain image (issue #991).

The CI smoke test (runtime/k8s/components/playwright-java/smoke.sh) checks the
built image; these checks keep its build reproducible and its contract stable.
"""
from pathlib import Path
import re
import unittest

ROOT = Path(__file__).resolve().parents[1]
COMPONENT = ROOT / 'runtime/k8s/components/playwright-java'


class PlaywrightJavaImageTests(unittest.TestCase):
    def setUp(self):
        self.containerfile = (COMPONENT / 'Containerfile').read_text()
        self.instructions = [line for line in re.sub(r'\\\n', ' ', self.containerfile).splitlines()
                             if line.strip() and not line.lstrip().startswith('#')]

    def test_base_and_every_download_are_pinned(self):
        base = re.search(r'^ARG BASE=(\S+)$', self.containerfile, re.MULTILINE).group(1)
        self.assertRegex(base, r'^docker\.io/library/eclipse-temurin:[0-9][^@:]*-jdk-noble@sha256:[0-9a-f]{64}$')
        froms = [line.split()[1] for line in self.instructions if line.startswith('FROM ')]
        self.assertEqual(froms, ['${BASE}', '${BASE}', 'toolchain', 'toolchain'])
        # Every file download is checksum-verified, and only in the build-only stage.
        code = re.sub(r'(?m)^[ \t]*#.*\n', '', self.containerfile)
        stages = re.split(r'^FROM ', re.sub(r'\\\n', ' ', code), flags=re.MULTILINE)
        driver = next(stage for stage in stages if stage.startswith('${BASE} AS driver'))
        fetches = re.findall(r'&& fetch (\S+) "\$(\w+)"', driver)
        self.assertEqual([name for name, _ in fetches], [
            'driver.jar', 'driver-bundle.jar', 'maven.tar.gz',
            '"/opt/playwright-mirror/$cft/chrome-linux64.zip"',
            '"/opt/playwright-mirror/$cft/chrome-headless-shell-linux64.zip"',
            '"/opt/playwright-mirror/$ffmpeg"'])
        for _, checksum in fetches:
            self.assertRegex(driver, r'ARG ' + checksum + r'=[0-9a-f]{64}\n')
        self.assertIn('echo "$sum  $out" | sha256sum -c -', driver)
        self.assertIn("--proto '=https'", driver)
        self.assertNotRegex(self.containerfile, r'(?m)^ADD ', 'remote ADD bypasses the fetch checks')
        for stage in stages:
            if not stage.startswith('${BASE} AS driver'):
                self.assertNotRegex(stage, r'\b(curl|wget)\b')
        # The browsers come only from the local mirror of the verified archives.
        toolchain = next(stage for stage in stages if stage.startswith('${BASE} AS toolchain'))
        self.assertIn('PLAYWRIGHT_DOWNLOAD_HOST=http://127.0.0.1:8099', toolchain)
        self.assertIn('playwright-mirror.js /mnt/driver/playwright-mirror 8099', toolchain)
        self.assertIn('b.chromium.browserVersion !== chromium', driver)
        # apt resolves against a dated Ubuntu snapshot in both stages that install packages.
        snapshot = re.findall(r'ARG UBUNTU_SNAPSHOT=(\d{8}T\d{6}Z)', self.containerfile)
        self.assertEqual(len(snapshot), 2)
        self.assertEqual(len(set(snapshot)), 1)
        self.assertLess(driver.index('APT::Snapshot'), driver.index('apt-get update'))
        self.assertLess(toolchain.index('APT::Snapshot'), toolchain.index('install --with-deps chromium'))

    def test_chromium_only_with_the_verifier_contract(self):
        self.assertIn('ARG PLAYWRIGHT_VERSION=1.61.0', self.containerfile)
        self.assertRegex(self.containerfile, r'cli\.js install --with-deps chromium\s')
        self.assertNotRegex(self.containerfile, r'install[^\n]*\b(firefox|webkit)\b')
        self.assertIn('PLAYWRIGHT_BROWSERS_PATH=/ms-playwright', self.containerfile)
        self.assertIn('PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1', self.containerfile)
        users = [line for line in self.instructions if line.startswith('USER ')]
        self.assertEqual(users, ['USER 1000:1000'])
        # The published image is the last stage: the toolchain, not the smoke target.
        self.assertEqual(self.instructions[-1], 'FROM toolchain')

    def test_smoke_test_runs_as_the_verifier_pod(self):
        smoke = (COMPONENT / 'smoke.sh').read_text()
        for flag in ('--network=none', '--read-only', '--user 1000:1000', '--cap-drop=ALL', 'no-new-privileges'):
            self.assertIn(flag, smoke)
        # ...and as the Tekton -browser step does (#991): uid 65532, HOME on a volume.
        self.assertIn('--user 65532:65532', smoke)
        self.assertIn('-e HOME=/home/ci', smoke)
        self.assertIn('"${tekton[@]}" "$smoke"', smoke)
        self.assertIn('SIZE_BUDGET_BYTES', smoke)
        self.assertIn('--entrypoint du "$toolchain" -sbx /', smoke)
        workflow = (ROOT / '.github/workflows/containers.yml').read_text()
        self.assertIn('runtime/k8s/components/playwright-java/smoke.sh', workflow)
        # The smoke test runs mvn with the verification runner's fixed PATH.
        runner = (ROOT / 'runtime/k8s/internal/repositorytests/runner.go').read_text()
        search = re.search(r'^var searchPath = \[\]string\{([^}]*)\}', runner, re.MULTILINE).group(1)
        expected = ':'.join(re.findall(r'"([^"]+)"', search))
        self.assertIn('env -i PATH=' + expected + ' ', smoke)


    def test_every_apt_fetch_retries_transient_failures(self):
        # Issue #1392: a snapshot.ubuntu.com 503 failed main's image build.
        # Every stage that runs apt (directly or via --with-deps) configures
        # apt's bounded retry, and the published stage drops the file again.
        code = re.sub(r'\\\n', ' ', re.sub(r'(?m)^[ \t]*#.*\n', '', self.containerfile))
        stages = re.split(r'^FROM ', code, flags=re.MULTILINE)
        apt_stages = [stage for stage in stages if 'apt-get' in stage or '--with-deps' in stage]
        self.assertEqual(len(apt_stages), 2)
        for stage in apt_stages:
            self.assertIn('Acquire::Retries "5";', stage)
            self.assertIn('> /etc/apt/apt.conf.d/80retries', stage)
        toolchain = next(stage for stage in stages if stage.startswith('${BASE} AS toolchain'))
        self.assertIn('rm -f /etc/apt/apt.conf.d/50snapshot /etc/apt/apt.conf.d/80retries', toolchain)

if __name__ == '__main__':
    unittest.main()
