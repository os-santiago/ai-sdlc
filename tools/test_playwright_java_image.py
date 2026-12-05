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
        self.assertRegex(base, r'^docker\.io/library/eclipse-temurin@sha256:[0-9a-f]{64}$')
        froms = [line.split()[1] for line in self.instructions if line.startswith('FROM ')]
        self.assertEqual(froms, ['${BASE}', '${BASE}', 'toolchain', 'toolchain'])
        adds = [line for line in self.instructions if line.startswith('ADD ')]
        self.assertEqual(len(adds), 3)
        for add in adds:
            self.assertRegex(add, r'^ADD --checksum=sha256:[0-9a-f]{64} +https://(repo1\.maven\.org|archive\.apache\.org)/')
        # No unpinned fetch in a RUN step.
        runs = ' '.join(line for line in self.instructions if line.startswith('RUN '))
        self.assertNotRegex(runs, r'\b(curl|wget)\b')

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
        self.assertIn('SIZE_BUDGET_BYTES', smoke)
        workflow = (ROOT / '.github/workflows/containers.yml').read_text()
        self.assertIn('runtime/k8s/components/playwright-java/smoke.sh', workflow)


if __name__ == '__main__':
    unittest.main()
