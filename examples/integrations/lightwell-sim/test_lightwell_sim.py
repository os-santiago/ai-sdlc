"""SIMULATED Lightwell advisory service: routes, auth, standard formats, catalog validation and manifests.

The CSAF 2.0 documents and provider metadata are validated against the
official OASIS JSON schemas, and the OSV records against the OSV 1.6.0
schema. Those schemas are fetched from their canonical URLs and checked
against pinned SHA-256 digests (the OASIS terms do not clearly allow
vendoring them); the schema tests are skipped when the network or the
jsonschema package (tools/quality-requirements.txt) is unavailable, unless
LIGHTWELL_SIM_REQUIRE_SCHEMAS=1 (CI) makes that a failure.
"""
import copy
import hashlib
import json
import os
from pathlib import Path
import shutil
import sys
import tempfile
import threading
import unittest
import urllib.error
import urllib.request

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[2]
sys.path[:0] = [str(HERE), str(ROOT / 'tools')]
import lightwell_sim as sim  # noqa: E402
import vuln_fetch  # noqa: E402
import vuln_parsers  # noqa: E402

TOKEN = 'lw-sim-TOKEN-0123456789abcdef'
PUBLIC = 'https://lightwell.test'
CSAF_URL = 'https://docs.oasis-open.org/csaf/csaf/v2.0/csaf_json_schema.json'
PROVIDER_URL = 'https://docs.oasis-open.org/csaf/csaf/v2.0/provider_json_schema.json'
OSV_URL = 'https://raw.githubusercontent.com/ossf/osv-schema/v1.6.0/validation/schema.json'
SCHEMAS = {
    CSAF_URL: '29c114b35b0a30831f1674f2ab8b3ed9b2890cfeaa63b924ac6ed9d70ef44262',
    PROVIDER_URL: '0270d0cfadf5202ff83a63502012a407e0e8ec3194a07296f13641c9f5630aba',
    'https://www.first.org/cvss/cvss-v2.0.json': 'cd1a7c0815b7a47dc12fb7dded10622b96d562841f7bc6d2d8765c5d937a28f2',
    'https://www.first.org/cvss/cvss-v3.0.json': 'b2b587e5dfa6d9a4be89e25cb593df04f14e7ffbe8fe5b167ceee17b6097d919',
    'https://www.first.org/cvss/cvss-v3.1.json': '77ff3df106e4588e2bb5c9cf0237f962c62d35c5002443c4bf7cc7ca16ee171f',
    OSV_URL: 'b30f59611f61a5c233dc5666379b683eeca6bb42e8c5acba172415d445f4f86e',
}
_schema_cache = {}


def official_schemas(test):
    """{url: schema} of the pinned official schemas, or skip the test when they cannot be fetched."""
    # CI sets LIGHTWELL_SIM_REQUIRE_SCHEMAS=1 so that a missing dependency or network fails instead of skipping.
    skip = test.fail if os.environ.get('LIGHTWELL_SIM_REQUIRE_SCHEMAS') == '1' else test.skipTest
    try:
        import jsonschema  # noqa: F401
        import referencing  # noqa: F401
    except ImportError:
        skip('jsonschema is not installed (tools/quality-requirements.txt)')
    if not _schema_cache:
        for url, digest in SCHEMAS.items():
            try:
                with urllib.request.urlopen(url, timeout=30) as response:
                    raw = response.read(4 * 1024 * 1024)
            except (urllib.error.URLError, OSError) as error:
                skip(f'official schema not reachable offline: {url} ({error.__class__.__name__})')
            actual = hashlib.sha256(raw).hexdigest()
            test.assertEqual(actual, digest, f'{url} changed upstream; review it and update the pinned digest')
            _schema_cache[url] = json.loads(raw)
    return _schema_cache


def validator(test, url):
    schemas = official_schemas(test)  # skips the test without jsonschema or network
    import jsonschema
    from referencing import Registry, Resource
    from referencing.jsonschema import DRAFT7
    registry = Registry().with_resources(
        (u, Resource.from_contents(s, default_specification=DRAFT7)) for u, s in schemas.items())
    return jsonschema.Draft202012Validator(schemas[url], registry=registry, format_checker=jsonschema.FormatChecker())


def catalog():
    return json.loads((HERE / 'catalog.json').read_text())


class Server(unittest.TestCase):
    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp(prefix='lightwell-sim-'))
        self.addCleanup(shutil.rmtree, self.tmp, True)
        self.token = self.tmp / 'token'
        self.token.write_text(TOKEN + '\n')
        self.server = sim.make_server(str(HERE / 'catalog.json'), str(self.token), PUBLIC, '127.0.0.1:0')
        self.server.RequestHandlerClass.log_message = lambda *args: None
        threading.Thread(target=self.server.serve_forever, kwargs={'poll_interval': 0.05}, daemon=True).start()
        self.addCleanup(self.server.server_close)
        self.addCleanup(self.server.shutdown)
        self.base = f'http://127.0.0.1:{self.server.server_address[1]}'

    def get(self, path, token=TOKEN, method='GET'):
        headers = {'Authorization': f'Bearer {token}'} if token else {}
        request = urllib.request.Request(self.base + path, headers=headers, method=method)
        try:
            with urllib.request.urlopen(request, timeout=5) as response:
                return response.status, dict(response.headers), response.read()
        except urllib.error.HTTPError as error:
            body = error.read()
            error.close()
            return error.code, dict(error.headers), body

    def json(self, path):
        status, _, body = self.get(path)
        self.assertEqual(status, 200, path)
        return json.loads(body)

    # ------------------------------------------------------------ routes and auth

    def test_token_required_except_metadata_and_health(self):
        for path in ('/csaf/v2/vex/feed.json', '/csaf/v2/advisories/lw-2026-0001.json',
                     '/csaf/v2/advisories/lw-2026-0001.json.sha256', '/osv/v1/vulns/LW-2026-0001'):
            with self.subTest(path=path):
                self.assertEqual(self.get(path, token=None)[0], 401)
                self.assertEqual(self.get(path, token='wrong-token-0123456789abcd')[0], 401)
                status, headers, _ = self.get(path)
                self.assertEqual(status, 200)
                self.assertEqual(headers['Cache-Control'], 'no-store')
        for path in ('/.well-known/csaf/provider-metadata.json', '/healthz'):
            with self.subTest(path=path):
                self.assertEqual(self.get(path, token=None)[0], 200)

    def test_rotated_token_applies_without_restart(self):
        self.token.write_text('rotated-TOKEN-0123456789abcdef\n')
        self.assertEqual(self.get('/csaf/v2/vex/feed.json')[0], 401)
        self.assertEqual(self.get('/csaf/v2/vex/feed.json', token='rotated-TOKEN-0123456789abcdef')[0], 200)

    def test_unreadable_token_file_refuses_everything(self):
        self.token.write_text('short\n')
        self.assertEqual(self.get('/csaf/v2/vex/feed.json')[0], 401)
        self.assertEqual(self.get('/csaf/v2/vex/feed.json', token='short')[0], 401)

    def test_not_found_and_methods(self):
        for path in ('/csaf/v2/advisories/LW-2026-9999.json', '/csaf/v2/advisories/../../etc/passwd',
                     '/osv/v1/vulns/GHSA-ccrj-gw8r-854m', '/', '/csaf/v2/advisories/lw-2026-0001.JSON'):
            with self.subTest(path=path):
                self.assertEqual(self.get(path)[0], 404)
        self.assertEqual(self.get('/csaf/v2/vex/feed.json', method='POST')[0], 405)
        self.assertEqual(self.get('/x' * 300)[0], 414)

    def test_ids_match_case_insensitively(self):
        canonical = self.get('/csaf/v2/advisories/lw-2026-0001.json')[2]
        self.assertEqual(self.get('/csaf/v2/advisories/LW-2026-0001.json')[2], canonical)
        self.assertEqual(self.get('/osv/v1/vulns/lw-2026-0001')[2], self.get('/osv/v1/vulns/LW-2026-0001')[2])

    def test_head_has_no_body(self):
        status, headers, body = self.get('/csaf/v2/vex/feed.json', method='HEAD')
        self.assertEqual((status, body), (200, b''))
        self.assertGreater(int(headers['Content-Length']), 0)

    # ------------------------------------------------------------ feed and documents

    def test_feed_links_resolve_and_hash_matches(self):
        metadata = self.json('/.well-known/csaf/provider-metadata.json')
        [feed_ref] = metadata['distributions'][0]['rolie']['feeds']
        self.assertEqual(feed_ref['url'], f'{PUBLIC}/csaf/v2/vex/feed.json')
        feed = self.json('/csaf/v2/vex/feed.json')['feed']
        [entry] = feed['entry']
        self.assertEqual(entry['id'], 'LW-2026-0001')
        self.assertEqual(entry['content']['src'], f'{PUBLIC}/csaf/v2/advisories/lw-2026-0001.json')
        self.assertEqual(entry['format'], {'schema': CSAF_URL, 'version': '2.0'})
        body = self.get(entry['content']['src'][len(PUBLIC):])[2]
        hash_link = next(link['href'] for link in entry['link'] if link['rel'] == 'hash')
        digest, name = self.get(hash_link[len(PUBLIC):])[2].decode().split()
        self.assertEqual((digest, name), (hashlib.sha256(body).hexdigest(), 'lw-2026-0001.json'))

    def test_simulated_everywhere(self):
        document = self.json('/csaf/v2/advisories/lw-2026-0001.json')['document']
        self.assertIn('SIMULATED', document['title'])
        self.assertIn('SIMULATED', document['publisher']['name'])
        self.assertIn('SIMULATED', document['notes'][0]['text'])
        self.assertEqual(document['notes'][0]['category'], 'legal_disclaimer')
        self.assertIn('SIMULATED', document['distribution']['text'])
        osv = self.json('/osv/v1/vulns/LW-2026-0001')
        self.assertTrue(osv['summary'].startswith('SIMULATED'))
        self.assertTrue(osv['database_specific']['simulated'])
        self.assertIn('SIMULATED', self.json('/csaf/v2/vex/feed.json')['feed']['title'])
        self.assertIn('SIMULATED', self.json('/.well-known/csaf/provider-metadata.json')['publisher']['name'])

    def test_real_upstream_advisory_is_cited(self):
        """GHSA-ccrj-gw8r-854m / CVE-2026-118259 (GitHub advisory database, reviewed 2026-10-28):
        io.opentelemetry:opentelemetry-api <= 1.66.0, fixed in 1.67.0, CVSS 3.1 5.3, CWE-1333."""
        vulnerability = self.json('/csaf/v2/advisories/lw-2026-0001.json')['vulnerabilities'][0]
        self.assertEqual(vulnerability['cve'], 'CVE-2026-118259')
        self.assertEqual(vulnerability['ids'], [{'system_name': 'GitHub Security Advisory', 'text': 'GHSA-ccrj-gw8r-854m'}])
        self.assertEqual(vulnerability['cwe']['id'], 'CWE-1333')
        self.assertEqual(vulnerability['scores'][0]['cvss_v3']['vectorString'],
                         'CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:N/I:N/A:L')
        self.assertEqual(vulnerability['scores'][0]['cvss_v3']['baseScore'], 5.3)
        self.assertEqual(vulnerability['product_status'], {'known_affected': ['opentelemetry-api-1.57.0'],
                                                           'fixed': ['opentelemetry-api-1.67.0']})
        self.assertEqual(vulnerability['remediations'][0]['category'], 'vendor_fix')
        self.assertEqual(vulnerability['remediations'][0]['details'], 'Upgrade to 1.67.0.')
        osv = self.json('/osv/v1/vulns/LW-2026-0001')
        self.assertEqual(osv['aliases'], ['CVE-2026-118259', 'GHSA-ccrj-gw8r-854m'])
        self.assertEqual(osv['affected'][0]['ranges'][0]['events'], [{'introduced': '0'}, {'fixed': '1.67.0'}])
        self.assertIn({'type': 'ADVISORY', 'url': 'https://github.com/advisories/GHSA-ccrj-gw8r-854m'}, osv['references'])

    def test_intake_reads_the_feed_document(self):
        """The intake's own fetch (bearer token, bounded, no redirects) and CSAF parser accept the document."""
        port = self.server.server_address[1]

        class Opener:
            def open(self, request, timeout=None):
                local = request.full_url.replace(PUBLIC, f'http://127.0.0.1:{port}')
                return urllib.request.urlopen(urllib.request.Request(local, headers=dict(request.header_items())),
                                              timeout=timeout)
        envelope = vuln_fetch.fetch_lightwell('os-santiago/otel-example-quarkus',
                                              url=f'{PUBLIC}/csaf/v2/advisories/lw-2026-0001.json',
                                              token_file=str(self.token), opener=Opener())
        [obs] = vuln_parsers.parse_envelope(envelope)
        self.assertEqual((obs['provider'], obs['tool'], obs['severity']), ('lightwell', 'csaf-vex', 'medium'))
        self.assertEqual(obs['package']['name'], 'io.opentelemetry:opentelemetry-api')
        self.assertEqual((obs['package']['versions'], obs['package']['fixedVersion']), (['1.57.0'], '1.67.0'))
        self.assertEqual((obs['cve'], obs['ghsa'], obs['cwe']), (['CVE-2026-118259'], ['GHSA-ccrj-gw8r-854m'], ['CWE-1333']))

    # ------------------------------------------------------------ official schemas

    def test_csaf_documents_validate_against_the_official_schema(self):
        csaf = validator(self, CSAF_URL)
        for document in (self.json('/csaf/v2/advisories/lw-2026-0001.json'), products_document()):
            errors = sorted(e.message for e in csaf.iter_errors(document))
            self.assertEqual(errors, [])

    def test_provider_metadata_validates(self):
        errors = [e.message for e in validator(self, PROVIDER_URL).iter_errors(
            self.json('/.well-known/csaf/provider-metadata.json'))]
        self.assertEqual(errors, [])

    def test_osv_record_validates_against_osv_1_6(self):
        errors = [e.message for e in validator(self, OSV_URL).iter_errors(self.json('/osv/v1/vulns/LW-2026-0001'))]
        self.assertEqual(errors, [])


def products_document():
    """A catalog entry with parent products: relationships make the module locatable by the intake."""
    entry = copy.deepcopy(catalog()['advisories'][0])
    entry['products'] = [{'id': 'otel-quarkus-crud', 'name': 'otel-quarkus-crud', 'vendor': 'os-santiago',
                          'purl': 'pkg:maven/br.com.arquivolivre/otel-quarkus-crud@1.0.0'}]
    advisory = sim.validate_advisory(entry)
    return sim.Site([advisory], PUBLIC).csaf(advisory, f'{PUBLIC}/csaf/v2/advisories/lw-2026-0001.json')


class Documents(unittest.TestCase):
    def test_mandatory_consistency(self):
        """A subset of the CSAF 2.0 mandatory tests (section 6.1) the JSON schema cannot express."""
        site = sim.Site(sim.validate_catalog(catalog()), PUBLIC)
        for document in (json.loads(site.documents['/csaf/v2/advisories/lw-2026-0001.json'][1]), products_document()):
            with self.subTest(relationships='relationships' in document['product_tree']):
                defined = set()
                stack = list(document['product_tree']['branches'])
                while stack:
                    branch = stack.pop()
                    if 'product' in branch:
                        defined.add(branch['product']['product_id'])
                    stack.extend(branch.get('branches', []))
                for relation in document['product_tree'].get('relationships', []):
                    self.assertIn(relation['product_reference'], defined)            # 6.1.1
                    self.assertIn(relation['relates_to_product_reference'], defined)
                    defined.add(relation['full_product_name']['product_id'])
                [vulnerability] = document['vulnerabilities']
                status = vulnerability['product_status']
                referenced = set(status['known_affected']) | set(status['fixed'])
                for remediation in vulnerability['remediations']:
                    referenced |= set(remediation['product_ids'])
                for score in vulnerability['scores']:
                    referenced |= set(score['products'])
                self.assertLessEqual(referenced, defined)                            # 6.1.1
                remediated = {p for r in vulnerability['remediations'] for p in r['product_ids']}
                self.assertLessEqual(set(status['known_affected']), remediated)      # 6.1.27.9 action statement
                tracking = document['document']['tracking']
                self.assertEqual(tracking['revision_history'][-1]['number'], tracking['version'])  # 6.1.16
                self.assertEqual(tracking['status'], 'final')
                self.assertTrue(vulnerability.get('cve') or vulnerability.get('ids'))  # 6.1.27.8
                observations = vuln_parsers.parse_csaf_vex(document)
                self.assertEqual([(o['package']['versions'], o['package']['fixedVersion']) for o in observations],
                                 [(['1.57.0'], '1.67.0')])

    def test_documents_are_deterministic(self):
        first = sim.Site(sim.validate_catalog(catalog()), PUBLIC).documents
        second = sim.Site(sim.validate_catalog(catalog()), PUBLIC).documents
        self.assertEqual(first, second)

    def test_csaf_filename_rule(self):
        self.assertEqual(sim.csaf_filename('LW-2026-0001'), 'lw-2026-0001.json')
        self.assertEqual(sim.csaf_filename('Example Co:2026/01'), 'example_co_2026_01.json')


class Catalog(unittest.TestCase):
    def refuse(self, mutate):
        document = catalog()
        mutate(document)
        with self.assertRaises(sim.CatalogError):
            sim.validate_catalog(document)

    def test_refusals(self):
        entry = lambda d: d['advisories'][0]  # noqa: E731
        cases = {
            'not simulated': lambda d: d.pop('simulated'),
            'wrong schema': lambda d: d.update(schema='x/v1'),
            'bad id': lambda d: entry(d).update(id='RHSA-2026:0001'),
            'severity mismatch': lambda d: entry(d)['cvss'].update(baseSeverity='HIGH'),
            'cvss vector': lambda d: entry(d)['cvss'].update(vectorString='CVSS:3.0/AV:N'),
            'affected and fixed': lambda d: entry(d).update(knownAffected=['1.67.0']),
            'non-maven purl': lambda d: entry(d)['package'].update(purl='pkg:npm/left-pad'),
            'purl with version': lambda d: entry(d)['package'].update(purl='pkg:maven/a/b@1'),
            'no upstream': lambda d: entry(d).pop('upstream'),
            'bad ghsa': lambda d: entry(d)['upstream'].update(ghsa='GHSA-0000-0000-0000'),
            'http reference': lambda d: entry(d)['upstream'].update(url='http://example.com'),
            'range fix not fixed': lambda d: entry(d)['affectedRange'].update(fixed='1.68.0'),
            'release order': lambda d: entry(d).update(initialReleaseDate='2027-01-01T00:00:00Z'),
            'duplicate id': lambda d: d['advisories'].append(copy.deepcopy(entry(d))),
            'not vendor fix': lambda d: entry(d)['remediation'].update(category='workaround'),
            'empty': lambda d: d.update(advisories=[]),
        }
        for name, mutate in cases.items():
            with self.subTest(name):
                self.refuse(mutate)

    def test_public_url_must_be_an_https_origin(self):
        advisories = sim.validate_catalog(catalog())
        for url in ('http://lightwell.test', 'https://lightwell.test/feed', 'https://user@lightwell.test'):
            with self.subTest(url=url), self.assertRaises(sim.CatalogError):
                sim.Site(advisories, url)

    def test_start_refuses_without_token_file(self):
        with tempfile.TemporaryDirectory() as tmp, self.assertRaises(sim.CatalogError):
            sim.make_server(str(HERE / 'catalog.json'), str(Path(tmp) / 'missing'), PUBLIC, '127.0.0.1:0')


class Manifests(unittest.TestCase):
    def documents(self):
        try:
            import yaml
        except ImportError:
            self.skipTest('PyYAML is not installed')
        out = []
        for path in sorted((HERE / 'deploy').glob('*.yaml')):
            out += [(path.name, d) for d in yaml.safe_load_all(path.read_text()) if d]
        return out, yaml.safe_load((HERE / 'kustomization.yaml').read_text())

    def test_kustomization_lists_every_manifest(self):
        documents, kustomization = self.documents()
        self.assertEqual(sorted(kustomization['resources']), sorted(f'deploy/{p.name}' for p in (HERE / 'deploy').glob('*.yaml')))
        generated = {g['name']: g['files'] for g in kustomization['configMapGenerator']}
        self.assertEqual(generated, {'lightwell-sim-code': ['lightwell_sim.py'], 'lightwell-sim-catalog': ['catalog.json']})

    def test_restricted_pod_and_pinned_image(self):
        documents, _ = self.documents()
        kinds = sorted(d['kind'] for _, d in documents)
        self.assertEqual(kinds, ['Deployment', 'Namespace', 'NetworkPolicy', 'Route', 'Service'])
        self.assertNotIn('Secret', kinds, 'the token Secret is created from a file, never committed')
        [deployment] = [d for _, d in documents if d['kind'] == 'Deployment']
        pod = deployment['spec']['template']['spec']
        self.assertIs(pod['automountServiceAccountToken'], False)
        self.assertIs(pod['securityContext']['runAsNonRoot'], True)
        self.assertNotIn('runAsUser', pod['securityContext'], 'OpenShift restricted-v2 assigns the UID')
        [container] = pod['containers']
        self.assertRegex(container['image'], r'^gcr\.io/distroless/python3-debian12:nonroot@sha256:[0-9a-f]{64}$')
        containerfile = (HERE / 'Containerfile').read_text()
        self.assertIn(f'FROM {container["image"]}\n', containerfile, 'the Containerfile and the Deployment share one base')
        security = container['securityContext']
        self.assertEqual((security['readOnlyRootFilesystem'], security['allowPrivilegeEscalation'],
                          security['capabilities']), (True, False, {'drop': ['ALL']}))
        self.assertIn('limits', container['resources'])
        self.assertEqual(pod['volumes'][2]['secret']['secretName'], 'lightwell-sim-token')

    def test_route_is_edge_tls_only_and_network_is_closed(self):
        documents, _ = self.documents()
        [route] = [d for _, d in documents if d['kind'] == 'Route']
        self.assertEqual(route['spec']['tls'], {'termination': 'edge', 'insecureEdgeTerminationPolicy': 'None'})
        [policy] = [d for _, d in documents if d['kind'] == 'NetworkPolicy']
        self.assertEqual(policy['spec']['policyTypes'], ['Ingress', 'Egress'])
        self.assertEqual(policy['spec']['egress'], [])
        self.assertEqual(policy['spec']['ingress'][0]['ports'], [{'protocol': 'TCP', 'port': 8080}])


if __name__ == '__main__':
    unittest.main()
