"""inventory_publish.py: a delivered version and its CycloneDX SBOM to Ortelius (release + sync), fake API."""
import io
import json
from pathlib import Path
import shutil
import tempfile
import unittest
import unittest.mock
from contextlib import redirect_stderr, redirect_stdout

import fake_ortelius
import inventory_publish as publish

COMMIT = 'ae00455c01a7a50d89ae8f1db99483abd27abe25'
DIGEST = 'sha256:' + '0f' * 32
SBOM = {'bomFormat': 'CycloneDX', 'specVersion': '1.5', 'version': 1,
        'metadata': {'component': {'type': 'container', 'name': 'otel-example-quarkus'}},
        'components': [
            {'type': 'library', 'name': 'opentelemetry-api', 'version': '1.62.0',
             'purl': 'pkg:maven/io.opentelemetry/opentelemetry-api@1.62.0'},
            {'type': 'library', 'name': 'quarkus-core', 'version': '3.32.1',
             'purl': 'pkg:maven/io.quarkus/quarkus-core@3.32.1'},
            {'type': 'file', 'name': 'no-purl'}]}


class Publish(unittest.TestCase):
    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp(prefix='inventory-publish-'))
        self.addCleanup(shutil.rmtree, self.tmp, True)
        self.ortelius = fake_ortelius.FakeOrtelius()
        self.opener = fake_ortelius.LocalOpener({'ortelius.test': self.ortelius.start()})
        self.addCleanup(self.ortelius.stop)
        (self.tmp / 'sbom.json').write_text(json.dumps(SBOM))
        (self.tmp / 'password').write_text(self.ortelius.password + '\n')

    def run_main(self, *extra, sbom=None):
        if sbom is not None:
            (self.tmp / 'sbom.json').write_text(sbom if isinstance(sbom, str) else json.dumps(sbom))
        argv = ['--ortelius-url', 'https://ortelius.test', '--ortelius-user', self.ortelius.username,
                '--ortelius-password-file', str(self.tmp / 'password'), '--sbom', str(self.tmp / 'sbom.json'),
                '--name', 'os-santiago/otel-example-quarkus', '--version', '1.0.3', '--commit', COMMIT,
                '--image-digest', DIGEST, '--repository', 'os-santiago/otel-example-quarkus',
                '--endpoint', 'ai-sdlc-kind/otel-prod', '--synced-at', '2026-12-20T12:00:00Z', *extra]
        out, err = io.StringIO(), io.StringIO()
        with redirect_stdout(out), redirect_stderr(err):
            code = publish.main(argv, opener=self.opener)
        return code, out.getvalue(), err.getvalue()

    def test_publishes_release_then_sync(self):
        code, out, err = self.run_main()
        self.assertEqual(code, 0, err)
        self.assertEqual([r['path'] for r in self.ortelius.requests],
                         ['/api/v1/auth/login', f'/api/v1/releases/exists?contentsha={DIGEST}', '/api/v1/releases',
                          '/api/v1/sync'])
        [release] = self.ortelius.posted_releases
        self.assertEqual({k: v for k, v in release.items() if k != 'sbom'}, {
            'name': 'os-santiago/otel-example-quarkus', 'version': '1.0.3', 'gitcommit': COMMIT,
            'org': 'os-santiago', 'projecttype': 'docker', 'dockersha': DIGEST,
            'gitrepo': 'os-santiago/otel-example-quarkus', 'giturl': 'https://github.com/os-santiago/otel-example-quarkus'})
        self.assertEqual(release['sbom'], {'content': SBOM})
        [sync] = self.ortelius.posted_syncs
        self.assertEqual(sync, {
            'endpoint_name': 'ai-sdlc-kind/otel-prod',
            'endpoint': {'name': 'ai-sdlc-kind/otel-prod', 'endpoint_type': 'cluster', 'environment': 'production',
                         'org': 'os-santiago'},
            'synced_at': '2026-12-20T12:00:00Z',
            'releases': [{'release': {'name': 'os-santiago/otel-example-quarkus', 'version': '1.0.3',
                                      'projecttype': 'docker', 'gitcommit': COMMIT, 'dockersha': DIGEST}}]})
        self.assertEqual((self.ortelius.duplicates, self.ortelius.wiped), ([], []))
        for request in self.ortelius.requests[1:]:
            self.assertEqual(request['headers'].get('Cookie'), 'auth_token=' + self.ortelius.cookie)
        result = json.loads(out)
        self.assertEqual(result['sbom']['components'], 3)
        self.assertEqual(result['sbom']['purls'], 2)
        self.assertEqual(result['syncResponse']['created'], 1)
        self.assertNotIn(self.ortelius.password, out + err)
        self.assertNotIn(self.ortelius.cookie, out + err)

    def test_dry_run_sends_nothing(self):
        code, out, _ = self.run_main('--dry-run')
        self.assertEqual(code, 0)
        self.assertEqual(self.ortelius.requests, [])
        self.assertTrue(json.loads(out)['dryRun'])

    def test_skip_sync_publishes_only_the_release(self):
        code, _, _ = self.run_main('--skip-sync')
        self.assertEqual(code, 0)
        self.assertEqual([r['path'] for r in self.ortelius.requests],
                         ['/api/v1/auth/login', f'/api/v1/releases/exists?contentsha={DIGEST}', '/api/v1/releases'])

    def test_invalid_inputs_make_no_request(self):
        no_purls = dict(SBOM, components=[{'type': 'library', 'name': 'x'}])
        cases = {
            'not json': ([], '{'),
            'spdx': ([], {'spdxVersion': 'SPDX-2.3'}),
            'old spec': ([], dict(SBOM, specVersion='1.2')),
            'no components': ([], dict(SBOM, components=[])),
            'no purls': ([], no_purls),
            'short commit': (['--commit', 'abc123'], None),
            'bad digest': (['--image-digest', 'sha256:xyz'], None),
            'name without org': (['--name', 'otel'], None),
            'bad environment': (['--environment', 'Prod uction'], None),
            'bad synced-at': (['--synced-at', 'yesterday'], None),
            'plain http outside the cluster': (['--ortelius-url', 'http://ortelius.example.com'], None),
        }
        for name, (extra, sbom) in cases.items():
            with self.subTest(name):
                self.ortelius.requests.clear()
                code, _, err = self.run_main(*extra, sbom=sbom if sbom is not None else SBOM)
                self.assertEqual(code, 2, err)
                self.assertEqual(self.ortelius.requests, [])

    def test_wrong_password_fails_without_echo_or_writes(self):
        (self.tmp / 'password').write_text('wrong-password\n')
        code, out, err = self.run_main()
        self.assertEqual(code, 1)
        self.assertIn('Ortelius login on ortelius.test failed with HTTP 401', err)
        self.assertNotIn('wrong-password', out + err)
        self.assertEqual(self.ortelius.posted_releases, [])

    def test_republishing_skips_the_post_and_keeps_the_sbom(self):
        """Ortelius wipes a release's SBOM and CVE links when the identical release is posted again: the second
        run finds it by content SHA (200) and only syncs."""
        self.assertEqual(self.run_main()[0], 0)
        self.ortelius.requests.clear()
        code, out, err = self.run_main('--endpoint', 'ai-sdlc-kind/otel-staging', '--environment', 'staging')
        self.assertEqual(code, 0, err)
        self.assertEqual([r['path'] for r in self.ortelius.requests],
                         ['/api/v1/auth/login', f'/api/v1/releases/exists?contentsha={DIGEST}', '/api/v1/sync'])
        self.assertEqual(len(self.ortelius.posted_releases), 1)
        self.assertEqual(self.ortelius.wiped, [])
        self.assertEqual(json.loads(out)['releaseResponse'],
                         {'skipped': 'a release with this image digest already exists '
                                     '(--replace-sbom replaces its SBOM)'})
        self.assertEqual(self.ortelius.duplicates, [])

    def test_exists_lookup_failure_stops_before_any_write(self):
        self.ortelius.fail_paths['/api/v1/releases/exists'] = 500
        code, _, err = self.run_main()
        self.assertEqual(code, 1)
        self.assertIn('release lookup on ortelius.test failed with HTTP 500', err)
        self.assertEqual([r['path'] for r in self.ortelius.requests],
                         ['/api/v1/auth/login', f'/api/v1/releases/exists?contentsha={DIGEST}'])
        self.assertEqual((self.ortelius.posted_releases, self.ortelius.posted_syncs), ([], []))

    def test_only_the_two_documented_exists_answers_count(self):
        """200 {"exists": true} and 404 {"exists": false} only. A 200 null body used to read as "absent", so an
        existing release was re-posted identically and wiped; any other answer now stops before any write."""
        self.assertEqual(self.run_main('--skip-sync')[0], 0)  # the release exists now
        for answer in EXISTS_ANSWERS_REFUSED:
            with self.subTest(answer=answer):
                self.ortelius.requests.clear()
                self.ortelius.reply_paths['/api/v1/releases/exists'] = answer
                code, _, err = self.run_main()
                self.assertEqual(code, 1, err)
                self.assertIn('release lookup', err)
                self.assertEqual([r['path'] for r in self.ortelius.requests],
                                 ['/api/v1/auth/login', f'/api/v1/releases/exists?contentsha={DIGEST}'])
                self.assertEqual(len(self.ortelius.posted_releases), 1)
                self.assertEqual((self.ortelius.wiped, self.ortelius.posted_syncs), ([], []))

    def test_ingest_failure_stops_before_sync(self):
        self.ortelius.fail_paths['/api/v1/releases'] = 500
        code, _, err = self.run_main()
        self.assertEqual(code, 1)
        self.assertIn('release ingest on ortelius.test failed with HTTP 500', err)
        self.assertEqual(self.ortelius.posted_syncs, [])

    def test_unsuccessful_or_malformed_ingest_never_reaches_sync(self):
        """Ortelius answers the release ingest without a clear success: no sync may record the deployment
        (it would carry no SBOM). The full request trace stops at the ingest."""
        cases = {
            'success false': (201, {'success': False, 'message': 'SBOM rejected'}),
            'success missing': (201, {'message': 'Release processed'}),
            'success as a string': (201, {'success': 'true'}),
            'not an object': (201, ['ok']),
            'empty body': (201, None),
            'not JSON': (201, b'<html>gateway</html>'),
            'errors counted': (201, {'success': True, 'errors': 1}),
            'errors as a float': (201, {'success': True, 'errors': 1.0}),
            'errors as a string': (201, {'success': True, 'errors': '1'}),
            'errors as a bool': (201, {'success': True, 'errors': False}),
            'zero errors as a float': (201, {'success': True, 'errors': 0.0}),
        }
        for name, (status, body) in cases.items():
            with self.subTest(name):
                self.setUp()
                raw = body if isinstance(body, bytes) else b'' if body is None else json.dumps(body).encode()
                self.ortelius.reply_paths['/api/v1/releases'] = (status, raw)
                code, out, err = self.run_main()
                self.assertEqual(code, 1, err)
                self.assertEqual([r['path'] for r in self.ortelius.requests],
                                 ['/api/v1/auth/login', f'/api/v1/releases/exists?contentsha={DIGEST}',
                                  '/api/v1/releases'])
                self.assertEqual(self.ortelius.posted_syncs, [])
                self.assertIn('release ingest', err)

    def test_ingest_and_sync_answers_are_decoded_strictly(self):
        """A duplicate key (the last one would win), trailing data, NaN or a truncated body is not an answer."""
        cases = {
            '/api/v1/releases': [(201, b'{"success":false,"success":true}'), (201, b'{"success":true} {}'),
                                 (201, b'{"success":true,"errors":NaN}'), (201, b'{"success":true}', 40)],
            '/api/v1/sync': [(201, b'{"success":true,"errors":1,"errors":0}'), (201, b'{"errors":0}', 40)],
        }
        for path, answers in cases.items():
            for answer in answers:
                with self.subTest(path=path, answer=answer):
                    self.setUp()
                    self.ortelius.reply_paths[path] = answer
                    code, _, err = self.run_main()
                    self.assertEqual(code, 1, err)
                    self.assertIn('strict JSON' if len(answer) == 2 else 'truncated', err)
                    expected = ['/api/v1/auth/login', f'/api/v1/releases/exists?contentsha={DIGEST}',
                                '/api/v1/releases']
                    if path == '/api/v1/sync':
                        expected.append('/api/v1/sync')
                    self.assertEqual([r['path'] for r in self.ortelius.requests], expected)
                    if path == '/api/v1/releases':
                        self.assertEqual(self.ortelius.posted_syncs, [])

    def test_content_length_with_leading_zeros_is_accepted(self):
        self.ortelius.reply_paths['/api/v1/releases/exists'] = (404, b'{"exists":false}', '0000000000000016')
        code, _, err = self.run_main('--skip-sync')
        self.assertEqual(code, 0, err)
        self.assertEqual(len(self.ortelius.posted_releases), 1)

    def test_successful_ingest_then_sync_trace(self):
        for body in ({'success': True, 'message': 'ok'}, {'success': True, 'errors': 0}):
            with self.subTest(body=body):
                self.setUp()
                self.ortelius.reply_paths['/api/v1/releases'] = (201, json.dumps(body).encode())
                code, _, err = self.run_main()
                self.assertEqual(code, 0, err)
                self.assertEqual([r['path'] for r in self.ortelius.requests],
                                 ['/api/v1/auth/login', f'/api/v1/releases/exists?contentsha={DIGEST}',
                                  '/api/v1/releases', '/api/v1/sync'])

    def test_sync_answer_with_errors_in_any_shape_fails(self):
        for errors in (1, 1.0, '1', True):
            with self.subTest(errors=errors):
                self.setUp()
                self.ortelius.reply_paths['/api/v1/sync'] = (201, json.dumps({'success': True, 'errors': errors}).encode())
                code, _, err = self.run_main()
                self.assertEqual(code, 1, err)

    def test_subject_digest_other_than_image_digest_is_refused_before_any_request(self):
        """A stale SBOM of another image (syft writes the scanned reference's digest as the subject version)
        is never published under this digest; a subject without a digest (a directory scan) still is."""
        stale = json.loads(json.dumps(SBOM))
        stale['metadata']['component']['version'] = 'sha256:' + 'ab' * 32
        code, _, err = self.run_main(sbom=stale)
        self.assertEqual(code, 2, err)
        self.assertIn('another image digest', err)
        self.assertEqual(self.ortelius.requests, [])
        bound = json.loads(json.dumps(SBOM))
        bound['metadata']['component']['version'] = DIGEST
        code, out, err = self.run_main(sbom=bound)
        self.assertEqual(code, 0, err)
        self.assertEqual(json.loads(out)['sbom']['subject'], DIGEST)


def corrected(document):
    """The document with the first Maven purl's groupId corrected, as sbom_quarkus_coordinates.py does."""
    fixed = json.loads(json.dumps(document))
    fixed['components'][0]['purl'] = 'pkg:maven/io.opentelemetry.fixed/opentelemetry-api@1.62.0'
    return fixed


class ReplaceSbom(unittest.TestCase):
    """--replace-sbom: read the stored release and SBOM, refuse unless it is this release and the SBOM differs."""

    def setUp(self):
        Publish.setUp(self)
        self.published = json.loads(json.dumps(SBOM))
        self.published['metadata']['component']['version'] = DIGEST
        self.published['serialNumber'] = 'urn:uuid:00000000-0000-4000-8000-000000000001'
        self.published['metadata']['timestamp'] = '2026-12-20T10:00:00Z'
        code, _, err = self.run_main(sbom=self.published)
        self.assertEqual(code, 0, err)
        self.ortelius.requests.clear()

    def replace(self, sbom, *extra):
        return self.run_main('--replace-sbom', *extra, sbom=sbom, base=REPLACE_BASE)

    def run_main(self, *extra, sbom=None, base=None):
        if base is None:
            return Publish.run_main(self, *extra, sbom=sbom)
        if sbom is not None:
            (self.tmp / 'sbom.json').write_text(sbom if isinstance(sbom, str) else json.dumps(sbom))
        argv = ['--ortelius-url', 'https://ortelius.test', '--ortelius-user', self.ortelius.username,
                '--ortelius-password-file', str(self.tmp / 'password'), '--sbom', str(self.tmp / 'sbom.json'),
                *base, *extra]
        out, err = io.StringIO(), io.StringIO()
        with redirect_stdout(out), redirect_stderr(err):
            code = publish.main(argv, opener=self.opener)
        return code, out.getvalue(), err.getvalue()

    def stored(self):
        return self.ortelius.releases[('os-santiago/otel-example-quarkus', '1.0.3')]['record']['sbom']

    def assert_paths(self, *paths):
        self.assertEqual([r['path'] for r in self.ortelius.requests], ['/api/v1/auth/login', *paths])

    def assert_nothing_written(self):
        self.assertEqual(len(self.ortelius.posted_releases), 1)  # the setUp publication only
        self.assertEqual(self.ortelius.posted_syncs[1:], [])
        self.assertEqual((self.ortelius.wiped, self.ortelius.replaced), ([], []))

    def test_different_sbom_replaces_the_stored_one(self):
        before = self.stored()
        new = corrected(self.published)
        code, out, err = self.replace(new)
        self.assertEqual(code, 0, err)
        self.assertEqual([r['path'] for r in self.ortelius.requests],
                         ['/api/v1/auth/login', f'/api/v1/releases/exists?contentsha={DIGEST}', '/api/v1/graphql',
                          '/api/v1/releases', '/api/v1/graphql'])
        self.assertIn('release(name: $name, version: $version)', self.ortelius.requests[2]['body']['query'])
        self.assertEqual(self.ortelius.requests[2]['body']['variables'],
                         {'name': 'os-santiago/otel-example-quarkus', 'version': '1.0.3'})
        self.assertEqual(self.ortelius.replaced, [('os-santiago/otel-example-quarkus', '1.0.3')])
        self.assertEqual(self.ortelius.wiped, [])
        self.assertEqual(self.ortelius.posted_releases[-1]['sbom'], {'content': new})
        self.assertEqual(len(self.ortelius.posted_syncs), 1)  # no sync for a replacement
        result = json.loads(out)
        self.assertEqual(result['replace'], {'previousSbomSha256': before['contentsha'],
                                             'sbomSha256': self.stored()['contentsha'], 'verified': True})
        self.assertNotEqual(before['contentsha'], self.stored()['contentsha'])
        self.assertEqual(publish.ortelius_client.sbom_content_sha256(new), self.stored()['contentsha'])
        self.assertNotIn(self.ortelius.password, out + err)

    def test_identical_sbom_is_refused(self):
        """The identical re-post is the one that wipes the release's SBOM and CVE links."""
        code, out, err = self.replace(self.published)
        self.assertEqual(code, 3, err)
        self.assertIn('identical to the stored one', err)
        self.assertEqual(out, '')
        self.assert_paths(EXISTS, '/api/v1/graphql')
        self.assert_nothing_written()

    def test_same_inventory_with_only_volatile_fields_changed_is_refused(self):
        rerun = json.loads(json.dumps(self.published))
        rerun['serialNumber'] = 'urn:uuid:00000000-0000-4000-8000-000000000002'
        rerun['metadata']['timestamp'] = '2026-12-20T11:00:00Z'
        code, _, err = self.replace(rerun)
        self.assertEqual(code, 3, err)
        self.assertIn('same inventory', err)
        self.assert_paths(EXISTS, '/api/v1/graphql')
        self.assert_nothing_written()

    def test_missing_release_is_refused(self):
        other = 'sha256:' + '1e' * 32
        cases = {
            'no release with this digest': (['--image-digest', other], other,
                                            [f'/api/v1/releases/exists?contentsha={other}']),
            'no release with this name and version': (['--version', '1.0.4'], DIGEST, [EXISTS, '/api/v1/graphql']),
        }
        for name, (extra, digest, paths) in cases.items():
            with self.subTest(name):
                self.ortelius.requests.clear()
                new = corrected(self.published)
                new['metadata']['component']['version'] = digest
                code, _, err = self.replace(new, *extra)
                self.assertEqual(code, 3, err)
                self.assertIn('publish it without --replace-sbom', err)
                self.assert_paths(*paths)
                self.assert_nothing_written()

    def test_read_error_fails_closed(self):
        ident = {'name': 'os-santiago/otel-example-quarkus', 'version': '1.0.3', 'docker_sha': DIGEST,
                 'git_commit': COMMIT}
        cdx = json.dumps({'bomFormat': 'CycloneDX', 'components': []})

        def release(**fields):
            return {'data': {'release': {k: v for k, v in dict(ident, **fields).items() if v is not ...}}}
        graphql_cases = {
            'graphql HTTP 500': (500, None),
            'graphql error': (200, {'data': None, 'errors': [{'message': 'boom'}]}),
            'no release field': (200, {'data': {}}),
            'no sbom field': (200, release()),
            'no git_commit field': (200, release(git_commit=..., sbom=None)),
            'docker_sha not a string': (200, release(docker_sha=1, sbom=None)),
            'git_commit a list': (200, release(git_commit=[COMMIT], sbom=None)),
            'another release name': (200, release(name='different', sbom={'contentsha': '0' * 64, 'content': cdx})),
            'another release version': (200, release(version='9.9.9', sbom={'contentsha': '0' * 64, 'content': cdx})),
            'no name field': (200, release(name=..., sbom={'contentsha': '0' * 64, 'content': cdx})),
            'sbom without contentsha': (200, release(sbom={'content': cdx})),
            'content not JSON': (200, release(sbom={'contentsha': '0' * 64, 'content': '{'})),
            'content an empty object': (200, release(sbom={'contentsha': '0' * 64, 'content': '{}'})),
            'content not CycloneDX': (200, release(sbom={'contentsha': '0' * 64, 'content': '{"components": []}'})),
            'content without components': (200, release(sbom={'contentsha': '0' * 64,
                                                              'content': '{"bomFormat": "CycloneDX"}'})),
            'not JSON': (200, b'<html>gateway</html>'),
        }
        cases = {f'exists {answer!r}': ('/api/v1/releases/exists', answer, [EXISTS])
                 for answer in [(500, b'{}'), *EXISTS_ANSWERS_REFUSED]}
        cases.update({name: ('/api/v1/graphql',
                             (status, body if isinstance(body, bytes) else json.dumps(body).encode()),
                             [EXISTS, '/api/v1/graphql'])
                      for name, (status, body) in graphql_cases.items()})
        cases.update({name: ('/api/v1/graphql', answer, [EXISTS, '/api/v1/graphql'])
                      for name, answer in GRAPHQL_ANSWERS_REFUSED.items()})
        for name, (path, answer, paths) in cases.items():
            with self.subTest(name):
                self.ortelius.requests.clear()
                self.ortelius.reply_paths.clear()
                self.ortelius.reply_paths[path] = answer
                code, _, err = self.replace(corrected(self.published))
                self.assertEqual(code, 1, err)
                self.assertIn('Ortelius', err)
                self.assert_paths(*paths)
                self.assert_nothing_written()

    def test_read_back_must_name_this_release_digest_and_commit(self):
        """After the POST, the read-back is checked like the first read; a mismatch is never "verified"."""
        key = ('os-santiago/otel-example-quarkus', '1.0.3')
        real_post = publish.ortelius_client.Ortelius.post_release
        for field, value, message in (('name', 'different', 'another release than the one asked for'),
                                      ('version', '9.9.9', 'another release than the one asked for'),
                                      ('docker_sha', 'sha256:' + 'cd' * 32, 'not this digest and commit'),
                                      ('git_commit', 'f' * 40, 'not this digest and commit')):
            with self.subTest(field=field):
                self.setUp()

                def post_then_change(client, payload, field=field, value=value):
                    answer = real_post(client, payload)
                    self.ortelius.releases[key]['record'][field] = value
                    return answer
                with unittest.mock.patch.object(publish.ortelius_client.Ortelius, 'post_release', post_then_change):
                    code, out, err = self.replace(corrected(self.published))
                self.assertEqual(code, 1, err)
                self.assertIn(message, err)
                self.assertEqual(out, '')
                self.assert_paths(EXISTS, '/api/v1/graphql', '/api/v1/releases', '/api/v1/graphql')

    def test_subject_mismatch_is_refused(self):
        """The SBOM subject and the stored release must both be this image (and this commit)."""
        unbound = corrected(self.published)
        del unbound['metadata']['component']['version']
        stale = corrected(self.published)
        stale['metadata']['component']['version'] = 'sha256:' + 'ab' * 32
        for name, sbom in {'SBOM without a subject digest': unbound, 'SBOM of another image': stale}.items():
            with self.subTest(name):
                self.ortelius.requests.clear()
                code, _, err = self.replace(sbom)
                self.assertEqual(code, 2, err)
                self.assertIn('metadata.component.version', err)
                self.assertEqual(self.ortelius.requests, [])
        record = self.ortelius.releases[('os-santiago/otel-example-quarkus', '1.0.3')]['record']
        for name, (field, value, message) in {
                'stored release of another image': ('docker_sha', 'sha256:' + 'cd' * 32, 'another image digest'),
                'stored release of another commit': ('git_commit', 'f' * 40, 'another commit'),
                'stored release of another name': ('name', 'different',
                                                   'another release than the one asked for')}.items():
            with self.subTest(name):
                saved = record[field]
                record[field] = value
                self.ortelius.requests.clear()
                code, _, err = self.replace(corrected(self.published))
                record[field] = saved
                self.assertEqual(code, 1 if field == 'name' else 3, err)
                self.assertIn(message, err)
                self.assert_paths(EXISTS, '/api/v1/graphql')
                self.assert_nothing_written()

    def test_the_fake_wipes_on_an_identical_repost(self):
        """The hazard the guard prevents, as modelled: the same SBOM posted again wipes SBOM and CVE links."""
        self.ortelius.releases[('os-santiago/otel-example-quarkus', '1.0.3')]['vulnerabilities'] = [{'cve_id': 'CVE-1'}]
        client = publish.ortelius_client.Ortelius('https://ortelius.test', opener=self.opener)
        client.post_release(self.ortelius.posted_releases[0])
        self.assertEqual(self.ortelius.wiped, [('os-santiago/otel-example-quarkus', '1.0.3')])
        self.assertIsNone(self.stored())
        self.assertEqual(self.ortelius.releases[('os-santiago/otel-example-quarkus', '1.0.3')]['vulnerabilities'], [])

    def test_null_stored_identity_is_another_release(self):
        record = self.ortelius.releases[('os-santiago/otel-example-quarkus', '1.0.3')]['record']
        record['git_commit'] = None
        code, _, err = self.replace(corrected(self.published))
        self.assertEqual(code, 3, err)
        self.assertIn('another commit', err)
        self.assert_paths(EXISTS, '/api/v1/graphql')
        self.assert_nothing_written()

    def test_concurrent_replacement_that_wipes_is_detected(self):
        """Two replacements pass the read; the second post is identical and wipes. The read-back reports it."""
        new = corrected(self.published)
        real_post = publish.ortelius_client.Ortelius.post_release

        def racing_post(client, payload):
            real_post(client, payload)  # the concurrent run's replacement lands first
            return real_post(client, payload)

        with unittest.mock.patch.object(publish.ortelius_client.Ortelius, 'post_release', racing_post):
            code, out, err = self.replace(new)
        self.assertEqual(code, 1, err)
        self.assertIn('stored SBOM is not the new one', err)
        self.assertEqual(self.ortelius.wiped, [('os-santiago/otel-example-quarkus', '1.0.3')])
        self.assertEqual(out, '')

    def test_large_stored_sbom_is_read_within_its_own_bound(self):
        big = corrected(self.published)
        big['components'].append({'type': 'file', 'name': 'x' * (9 * 1024 * 1024)})
        self.ortelius.releases[('os-santiago/otel-example-quarkus', '1.0.3')]['record']['sbom'] = {
            'contentsha': publish.ortelius_client.sbom_content_sha256(big),
            'content': json.dumps(big, separators=(',', ':'))}
        code, _, err = self.replace(corrected(self.published))
        self.assertEqual(code, 0, err)

    def test_stored_release_without_sbom_is_refused(self):
        self.ortelius.releases[('os-santiago/otel-example-quarkus', '1.0.3')]['record']['sbom'] = None
        code, _, err = self.replace(corrected(self.published))
        self.assertEqual(code, 3, err)
        self.assertIn('no SBOM to compare with', err)
        self.assert_paths(EXISTS, '/api/v1/graphql')
        self.assert_nothing_written()

    def test_replace_refuses_an_endpoint_and_dry_run_sends_nothing(self):
        code, _, err = self.replace(corrected(self.published), '--endpoint', 'ai-sdlc-kind/otel-prod')
        self.assertEqual(code, 2, err)
        self.assertIn('drop --endpoint', err)
        code, out, err = self.replace(corrected(self.published), '--dry-run')
        self.assertEqual(code, 0, err)
        self.assertEqual(self.ortelius.requests, [])
        self.assertIsNone(json.loads(out)['sync'])


EXISTS = f'/api/v1/releases/exists?contentsha={DIGEST}'
# Lookup answers other than 200 {"exists": true} / 404 {"exists": false}: each must stop before any write.
# (HTTP status, raw body[, declared Content-Length]). The last block was found by an audit: each let a normal
# publish re-post an existing release (an identical re-post wipes its SBOM and CVE links).
EXISTS_ANSWERS_REFUSED = [
    (207, b'{"exists": true}'), (201, b'{"exists": true}'), (200, b'null'), (200, b''), (200, b'{}'),
    (200, b'{"exists": "true"}'), (200, b'{"exists": false}'), (200, b'{"exists": 1}'), (404, b'not json'),
    (404, b'{}'), (404, b''), (404, b'null'), (404, b'{"exists": true}'), (404, b'{"exists": 0}'),
    (200, b'{"exists":true,"exists":true}'), (200, b'{"exists":true,"note":"x"}'), (200, b'{"exists":true} x'),
    (200, b'{"exists":true}', 32), (200, b'{"exists":true,"n":NaN}'), (200, b'{"exists":true,"n":1e400}'),
    (404, b'{"exists":false}', 32),
    (404, b'{"exists":true,"exists":false}'),
    (404, b'{"exists":false,"error":"unknown"}'),
    (404, b'{"exists":false} {}'), (404, b'{"exists":false,"n":Infinity}'),
    # audit round 3: a Content-Length header present but empty, blank or not ASCII digits, or missing
    (404, b'{"exists":false}', ''), (404, b'{"exists":false}', '   '), (404, b'{"exists":false}', '+16'),
    (404, b'{"exists":false}', '1\u00b2'), (404, b'{"exists":false}', '0x10'), (404, b'{"exists":false}', False),
    (200, b'{"exists":true}', ''), (200, b'{"exists":true}', False),
    # audit round 4: repeated Content-Length headers, identical or conflicting
    (404, b'{"exists":false}', [16, 16]), (404, b'{"exists":false}', [16, 32]),
    (200, b'{"exists":true}', [15, 15]), (200, b'{"exists":true}', [15, 16]),
    (404, b'{"exists":false}', '1' + '0' * 15),
]
# GraphQL answers refused at the decoding layer (the release SBOM read decides whether to re-post).
_RELEASE = ('"name":"os-santiago/otel-example-quarkus","version":"1.0.3","docker_sha":"%s","git_commit":"%s"'
            % (DIGEST, COMMIT))
GRAPHQL_ANSWERS_REFUSED = {
    'graphql truncated': (200, b'{"data":{"release":null}}', 64),
    'graphql duplicate key': (200, ('{"data":{"release":{%s,"docker_sha":"sha256:%s","sbom":null}}}'
                                    % (_RELEASE, 'cd' * 32)).encode()),
    'graphql trailing data': (200, ('{"data":{"release":{%s,"sbom":null}}} []' % _RELEASE).encode()),
    'graphql NaN': (200, ('{"data":{"release":{%s,"sbom":null,"n":NaN}}}' % _RELEASE).encode()),
    'stored content with a duplicate key': (200, json.dumps({'data': {'release': dict(
        json.loads('{%s}' % _RELEASE), sbom={'contentsha': '0' * 64,
                                             'content': '{"bomFormat":"CycloneDX","components":[],"components":[]}'})}}
    ).encode()),
}
REPLACE_BASE = ['--name', 'os-santiago/otel-example-quarkus', '--version', '1.0.3', '--commit', COMMIT,
                '--image-digest', DIGEST, '--repository', 'os-santiago/otel-example-quarkus']


if __name__ == '__main__':
    unittest.main()
