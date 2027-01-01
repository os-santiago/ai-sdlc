"""The --dependency-cache-auto installer option (docs/operations/dependency-cache.md#automated-refresh-and-seal)."""
from argparse import Namespace
import unittest

import dependency_cache_auto_install as auto

MANIFEST = {'verification': {'dependencies': {'cachePath': '/deps', 'keyGlobs': ['**/pom.xml']}},
            'tekton': {'modules': {'rest-villains': {'services': ['postgres']}}}}
NEXUS = {'mode': 'nexus', 'upstreamCIDRs': []}
PINNED = {'mode': 'external', 'url': 'https://nexus.example.com/repository/maven-public/', 'egressCIDRs': ['198.51.100.0/24']}


def args(**changes):
    values = dict(command='local', configure_prepared=False, profile='verification', tekton_ci=True,
                  dependency_cache_auto=True, dependency_cache_auto_size=None, dependency_cache_auto_wait=None)
    values.update(changes)
    return Namespace(**values)


class OptionTests(unittest.TestCase):
    def test_off_by_default(self):
        self.assertIsNone(auto.parse(args(dependency_cache_auto=None), MANIFEST, NEXUS))
        self.assertIsNone(auto.parse(args(dependency_cache_auto=None), None, None))
        for extra in ({'dependency_cache_auto_size': '4Gi'}, {'dependency_cache_auto_wait': 300}):
            with self.assertRaises(ValueError):
                auto.parse(args(dependency_cache_auto=None, **extra), MANIFEST, NEXUS)

    def test_defaults_and_values(self):
        options = auto.parse(args(), MANIFEST, NEXUS)
        self.assertEqual(options, {'storageSize': '8Gi', 'waitSeconds': 1200})
        self.assertEqual(auto.values(options, False), {'enabled': True, 'storageSize': '8Gi', 'storageClass': '',
                                                       'accessMode': 'ReadWriteOnce', 'waitSeconds': 1200})
        self.assertEqual(auto.values(options, True), {'enabled': True, 'storageSize': '8Gi', 'storageClass': 'ai-sdlc-shared',
                                                      'accessMode': 'ReadWriteMany', 'waitSeconds': 1200})
        self.assertEqual(auto.parse(args(dependency_cache_auto_size='16Gi', dependency_cache_auto_wait=3600), MANIFEST, PINNED),
                         {'storageSize': '16Gi', 'waitSeconds': 3600})
        # A reader credential is fine: the installed Task reads it from its Secret.
        self.assertIsNotNone(auto.parse(args(), MANIFEST, dict(PINNED, credential=('u', 'p'))))

    def test_refusals_before_any_effect(self):
        nine = {'verification': MANIFEST['verification'], 'tekton': {'modules': {'m%d' % i: {'services': ['none']} for i in range(9)}}}
        cases = {
            'scope': (args(command='status'), MANIFEST, NEXUS),
            'prepared': (args(configure_prepared=True), MANIFEST, NEXUS),
            'profile': (args(profile='candidate'), MANIFEST, NEXUS),
            'tekton': (args(tekton_ci=None), MANIFEST, NEXUS),
            'manager': (args(), MANIFEST, None),
            'unpinned external manager': (args(), MANIFEST, {'mode': 'external', 'url': 'https://x.example/r/', 'credential': ('u', 'p')}),
            'no manifest': (args(), None, NEXUS),
            'no dependencies': (args(), {'verification': {}, 'tekton': MANIFEST['tekton']}, NEXUS),
            'no modules': (args(), {'verification': MANIFEST['verification']}, NEXUS),
            'empty modules': (args(), {'verification': MANIFEST['verification'], 'tekton': {'modules': {}}}, NEXUS),
            'nine modules': (args(), nine, NEXUS),
            'size': (args(dependency_cache_auto_size='1Ti'), MANIFEST, NEXUS),
            'non-canonical': (args(dependency_cache_auto_size='1024Mi'), MANIFEST, NEXUS),
            'short wait': (args(dependency_cache_auto_wait=59), MANIFEST, NEXUS),
            'long wait': (args(dependency_cache_auto_wait=3601), MANIFEST, NEXUS),
            'bool wait': (args(dependency_cache_auto_wait=True), MANIFEST, NEXUS),
        }
        for label, (a, manifest, manager) in cases.items():
            with self.assertRaises(ValueError, msg=label) as error:
                auto.parse(a, manifest, manager)
            self.assertNotIn("'p'", str(error.exception), 'a credential never reaches a message')


if __name__ == '__main__':
    unittest.main()
