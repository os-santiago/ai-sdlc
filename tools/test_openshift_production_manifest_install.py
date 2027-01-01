"""The OpenShift project manifest variant of the production bootstrap
(tools/openshift_production_manifest.py;
docs/operations/openshift.md#production-bootstrap)."""
import contextlib
import io
import json
import os
from pathlib import Path
import stat
import shutil
import tempfile
import unittest

import openshift_production_manifest as tool

ROOT = Path(__file__).resolve().parents[1]
EXAMPLE = ROOT / 'examples/quarkus-super-heroes-rest-villains.project.json'
REGISTRY = 'image-registry.openshift-image-registry.svc:5000/ai-sdlc-production'
BASE = REGISTRY + '/superheroes-jvm-base@sha256:' + 'a' * 64


class OpenShiftProductionManifest(unittest.TestCase):
    def setUp(self):
        self.manifest = json.loads(EXAMPLE.read_text())
        self.tmp = Path(tempfile.mkdtemp(prefix='ai-sdlc-ocp-manifest-'))
        self.addCleanup(shutil.rmtree, self.tmp, ignore_errors=True)

    def test_variant_points_delivery_at_the_integrated_registry_and_keeps_the_rest(self):
        result = tool.variant(self.manifest, 'ai-sdlc-production', BASE)
        self.assertEqual(result['delivery']['registry'], REGISTRY)
        self.assertEqual(result['delivery']['baseImage'], BASE)
        self.assertTrue(result['delivery']['baseImage'].startswith(result['delivery']['registry'] + '/'),
                        'the manifest validation requires the base in the registry')
        self.assertEqual([m.get('nodePort') for m in result['delivery']['modules']], [None])
        expected = json.loads(EXAMPLE.read_text())
        for key in ('registry', 'baseImage'):
            del expected['delivery'][key], result['delivery'][key]
        for module in expected['delivery']['modules']:
            module.pop('nodePort', None)
        self.assertEqual(result, expected, 'nothing else changes')
        self.assertIn('nodePort', self.manifest['delivery']['modules'][0], 'the input is not modified')

    def test_variant_refuses_inputs_that_do_not_match(self):
        for manifest, namespace, base in (
                ({'version': 1}, 'ai-sdlc-production', BASE),
                (self.manifest, 'other-production', BASE.replace('ai-sdlc-production', 'other-production')),
                (self.manifest, 'ai-sdlc-production', 'registry.ai-sdlc-delivery.svc.cluster.local:5000/superheroes-jvm-base@sha256:' + 'a' * 64),
                (self.manifest, 'ai-sdlc-production', REGISTRY + '/superheroes-jvm-base:latest'),
                (self.manifest, 'ai-sdlc-production', REGISTRY.replace('ai-sdlc-production', 'other') + '/b@sha256:' + 'a' * 64),
                (self.manifest, 'Bad_Namespace', BASE)):
            with self.subTest(namespace=namespace, base=base), self.assertRaises(ValueError):
                tool.variant(manifest, namespace, base)

    def test_cli_writes_atomically_once_and_refuses_links_and_the_source(self):
        output = self.tmp / 'manifest.openshift.json'
        argv = ['--manifest', str(EXAMPLE), '--namespace', 'ai-sdlc-production', '--base-image', BASE, '--output', str(output)]
        for changed in (True, False):
            stream = io.StringIO()
            with contextlib.redirect_stdout(stream):
                self.assertEqual(tool.main(argv), 0)
            report = json.loads(stream.getvalue())
            self.assertEqual(report, {'output': str(output), 'registry': REGISTRY, 'baseImage': BASE, 'changed': changed})
        self.assertEqual(stat.S_IMODE(output.stat().st_mode), 0o644)
        self.assertEqual(json.loads(output.read_text())['delivery']['baseImage'], BASE)
        self.assertTrue(output.read_text().endswith('}\n'))
        self.assertEqual(sorted(p.name for p in self.tmp.iterdir()), ['manifest.openshift.json'], 'no temporary file left')
        link = self.tmp / 'link.json'
        os.symlink(self.tmp / 'elsewhere.json', link)
        with self.assertRaisesRegex(ValueError, 'symbolic link'):
            tool.main(argv[:-1] + [str(link)])
        self.assertFalse((self.tmp / 'elsewhere.json').exists())
        with self.assertRaisesRegex(ValueError, 'not already the integrated registry variant'):
            tool.main(argv[:-1] + [str(EXAMPLE)])
        with self.assertRaisesRegex(ValueError, 'Cannot read'):
            tool.main(['--manifest', str(self.tmp / 'missing.json')] + argv[2:])


    def test_cli_converges_when_the_source_is_the_variant_itself(self):
        """install.projectManifest names the variant (up's next step): the
        next bootstrap reads and writes the same file."""
        output = self.tmp / 'manifest.openshift.json'
        first = ['--manifest', str(EXAMPLE), '--namespace', 'ai-sdlc-production', '--base-image', BASE, '--output', str(output)]
        with contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(tool.main(first), 0)
        written = output.read_text()
        same = ['--manifest', str(output)] + first[2:]
        for base, changed in ((BASE, False), (BASE[:-1] + 'b', True), (BASE[:-1] + 'b', False)):
            stream = io.StringIO()
            with contextlib.redirect_stdout(stream):
                self.assertEqual(tool.main(same[:5] + [base] + same[6:]), 0)
            self.assertEqual(json.loads(stream.getvalue())['changed'], changed, base)
            self.assertEqual(json.loads(output.read_text())['delivery']['baseImage'], base)
        expected = json.loads(written)
        expected['delivery']['baseImage'] = BASE[:-1] + 'b'
        self.assertEqual(json.loads(output.read_text()), expected, 'only the digest changed')
        self.assertEqual(sorted(p.name for p in self.tmp.iterdir()), ['manifest.openshift.json'])
        # A source that is not a variant is never overwritten in place.
        plain = self.tmp / 'plain.json'
        plain.write_text(EXAMPLE.read_text())
        with self.assertRaisesRegex(ValueError, 'not already the integrated registry variant'):
            tool.main(['--manifest', str(plain)] + first[2:-1] + [str(plain)])
        self.assertEqual(plain.read_text(), EXAMPLE.read_text())
    def test_the_variant_of_a_variant_is_the_variant_of_the_source(self):
        """./install.sh openshift up validates a variant with a placeholder
        digest before the seed and installs the variant of the seeded digest
        (#1210); install.projectManifest may name a variant itself. Every
        path yields the same content, so the bound manifest digest only
        changes with the seeded base."""
        placeholder = REGISTRY + '/superheroes-jvm-base@sha256:' + '0' * 64
        direct = tool.render(tool.variant(self.manifest, 'ai-sdlc-production', BASE))
        through_placeholder = tool.variant(tool.variant(self.manifest, 'ai-sdlc-production', placeholder),
                                           'ai-sdlc-production', BASE)
        self.assertEqual(tool.render(through_placeholder), direct)
        twice = tool.variant(json.loads(direct), 'ai-sdlc-production', BASE)
        self.assertEqual(tool.render(twice), direct)
        output = self.tmp / 'variant.json'
        self.assertTrue(tool.write(output, direct))
        self.assertFalse(tool.write(output, tool.render(twice)), 'a rerun writes nothing')


if __name__ == '__main__':
    unittest.main()
