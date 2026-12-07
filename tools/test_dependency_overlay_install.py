"""The --dependency-overlay installer option (docs/operations/dependency-cache.md#candidate-overlays)."""
from argparse import Namespace
import unittest

import dependency_overlay_install as overlay

MANIFEST = {'verification': {'dependencies': {'cachePath': '/deps', 'keyGlobs': ['**/pom.xml'], 'overlayPath': '/deps-overlay'}}}
NEXUS = {'mode': 'nexus', 'upstreamCIDRs': []}


def args(**changes):
    values = dict(command='local', configure_prepared=False, profile='verification', tekton_ci=True,
                  dependency_overlay=True, dependency_overlay_size=None, dependency_overlay_wait=None)
    values.update(changes)
    return Namespace(**values)


class OptionTests(unittest.TestCase):
    def test_off_by_default(self):
        self.assertIsNone(overlay.parse(args(dependency_overlay=None), MANIFEST, NEXUS))
        self.assertIsNone(overlay.parse(args(dependency_overlay=None), None, None))
        for extra in ({'dependency_overlay_size': '4Gi'}, {'dependency_overlay_wait': 300}):
            with self.assertRaises(ValueError):
                overlay.parse(args(dependency_overlay=None, **extra), MANIFEST, NEXUS)

    def test_defaults_and_values(self):
        options = overlay.parse(args(), MANIFEST, NEXUS)
        self.assertEqual(options, {'storageSize': '2Gi', 'waitSeconds': 1200})
        self.assertEqual(overlay.values(options, False), {'enabled': True, 'storageSize': '2Gi', 'storageClass': '',
                                                          'accessMode': 'ReadWriteOnce', 'waitSeconds': 1200})
        # Shared storage: the work claim uses the shared ReadWriteMany class.
        self.assertEqual(overlay.values(options, True), {'enabled': True, 'storageSize': '2Gi', 'storageClass': 'ai-sdlc-shared',
                                                         'accessMode': 'ReadWriteMany', 'waitSeconds': 1200})
        self.assertEqual(overlay.parse(args(dependency_overlay_size='16Gi', dependency_overlay_wait=1800), MANIFEST,
                                       {'mode': 'external', 'url': 'https://nexus.example.com/repository/maven-public/'}),
                         {'storageSize': '16Gi', 'waitSeconds': 1800})

    def test_refusals_before_any_effect(self):
        no_overlay = {'verification': {'dependencies': {'cachePath': '/deps', 'keyGlobs': ['**/pom.xml']}}}
        cases = {
            'scope': (args(command='status'), MANIFEST, NEXUS),
            'prepared': (args(configure_prepared=True), MANIFEST, NEXUS),
            'profile': (args(profile='candidate'), MANIFEST, NEXUS),
            'tekton': (args(tekton_ci=None), MANIFEST, NEXUS),
            'manager': (args(), MANIFEST, None),
            'credential': (args(), MANIFEST, {'mode': 'external', 'url': 'https://x.example/r/', 'credential': ('u', 'p')}),
            'no manifest': (args(), None, NEXUS),
            'no overlay path': (args(), no_overlay, NEXUS),
            'no dependencies': (args(), {'verification': {}}, NEXUS),
            'size': (args(dependency_overlay_size='1Ti'), MANIFEST, NEXUS),
            'size zero': (args(dependency_overlay_size='0Gi'), MANIFEST, NEXUS),
            'non-canonical': (args(dependency_overlay_size='1024Mi'), MANIFEST, NEXUS),
            'size 1Ti': (args(dependency_overlay_size='1024Gi'), MANIFEST, NEXUS),
            'short wait': (args(dependency_overlay_wait=59), MANIFEST, NEXUS),
            'long wait': (args(dependency_overlay_wait=1801), MANIFEST, NEXUS),
        }
        for label, (a, manifest, manager) in cases.items():
            with self.assertRaises(ValueError, msg=label) as error:
                overlay.parse(a, manifest, manager)
            self.assertNotIn("'p'", str(error.exception), 'a credential never reaches a message')


if __name__ == '__main__':
    unittest.main()
