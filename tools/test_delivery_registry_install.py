"""Delivery registry selection (tools/delivery_registry.py, installer
--delivery-registry, chart delivery.registryMode;
docs/operations/openshift.md#delivery-registry)."""
import ast
import contextlib
import copy
import hashlib
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import delivery_registry as registry
import install

try:
    import yaml
except ImportError:  # tools/quality-requirements.txt installs it
    yaml = None

ROOT = install.ROOT
CHART = ROOT / 'runtime/k8s/deploy/helm/ai-sdlc-k8s-runtime'
LOCAL = ROOT / 'runtime/k8s/deploy/local/values.yaml'
CATALOG = ROOT / 'runtime/k8s/deploy/tekton-ci/ci'
EXAMPLE = ROOT / 'examples/quarkus-super-heroes-rest-villains.project.json'
REPOSITORY = 'os-santiago/quarkus-super-heroes'
SCOPE = ['--profile', 'verification', '--repository', REPOSITORY, '--independent-review', '--publication', '--merge']
NAMESPACE = 'ai-sdlc-production'
INTERNAL = 'image-registry.openshift-image-registry.svc:5000/' + NAMESPACE
EXTERNAL = 'registry.example.net:8443/delivery'
DIGEST = 'sha256:' + 'f' * 64


def helm():
    return os.environ.get('AI_SDLC_TEST_HELM') or shutil.which('helm')


def external(**overrides):
    options = dict(host=EXTERNAL, push_secret='delivery-push', egress_cidrs=['203.0.113.0/24'])
    options.update(overrides)
    return registry.select('external', **options)


def internal():
    return registry.select('internal', platform='openshift', namespace=NAMESPACE)


def referrer_manifest(sha, size, subject, created='2024-12-20T02:00:00Z',
                      subject_type='application/vnd.oci.image.manifest.v1+json'):
    """The referrer manifest the pinned oras attach writes (observed with oras
    v1.5.0 against the pinned zot registry), compact as served."""
    kind = 'application/vnd.cyclonedx+json'
    return ('{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","artifactType":"%s",'
            '"config":{"mediaType":"application/vnd.oci.empty.v1+json",'
            '"digest":"sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a","size":2,"data":"e30="},'
            '"layers":[{"mediaType":"%s","digest":"%s","size":%d,"annotations":{"org.opencontainers.image.title":'
            '"sbom.cdx.json"}}],"subject":{"mediaType":"%s","digest":"%s","size":%d},'
            '"annotations":{"org.opencontainers.image.created":"%s"}}' % (kind, kind, sha, size, subject_type, subject, len(IMAGE_MANIFEST), created))


# The pushed image manifest and its digest (the attach step reads its
# descriptor from the pulled layout, verified against this blob).
IMAGE_MANIFEST = json.dumps({'schemaVersion': 2, 'mediaType': 'application/vnd.oci.image.manifest.v1+json',
                             'config': {'mediaType': 'application/vnd.oci.image.config.v1+json', 'size': 1469,
                                        'digest': 'sha256:' + 'a' * 64}, 'layers': []}, separators=(',', ':')).encode()
IMAGE_DIGEST = 'sha256:' + hashlib.sha256(IMAGE_MANIFEST).hexdigest()
STUB_LAYOUT = Path(__file__).resolve().parent / 'oci_layout_stub.py'


def oci_index(digest, size=len(IMAGE_MANIFEST), media_type='application/vnd.oci.image.manifest.v1+json'):
    """The OCI layout index crane pull --format=oci writes for the pushed
    image (observed with the pinned crane against the pinned zot)."""
    return ('{\n   "schemaVersion": 2,\n   "mediaType": "application/vnd.oci.image.index.v1+json",\n   "manifests": [\n'
            '      {\n         "mediaType": "%s",\n         "size": %d,\n         "digest": "%s",\n'
            '         "artifactType": "application/vnd.oci.image.config.v1+json"\n      }\n   ]\n}' % (media_type, size, digest))


def catalog_items():
    return [d for name in ('task-oci-image-append.yaml', 'network-policy.yaml')
            for d in yaml.safe_load_all((CATALOG / name).read_text()) if d]


class SelectionTests(unittest.TestCase):
    def test_default_is_the_zot_registry_unchanged(self):
        self.assertEqual(registry.select(), registry.select('zot'))
        zot = registry.select()
        self.assertEqual(zot['registry'], 'registry.ai-sdlc-delivery.svc.cluster.local:5000')
        self.assertEqual(zot['tls'], 'plain-http')
        self.assertEqual(zot['push'], {'secret': 'ai-sdlc-registry-push'})
        # The pins other modules keep agree with the selection.
        import project_install
        import tekton_ci_run
        self.assertEqual(zot['registry'], project_install.DELIVERY_REGISTRY)
        self.assertEqual(zot['registry'], tekton_ci_run.DELIVERY_REGISTRY)
        self.assertEqual(registry.chart_values(zot), {})
        self.assertEqual(registry.role_bindings(zot, NAMESPACE), [])
        self.assertIsNone(registry.network_policy(zot))

    def test_internal_is_the_openshift_registry_of_the_delivery_namespace(self):
        selection = internal()
        self.assertEqual(selection['registry'], INTERNAL)
        self.assertEqual(selection['tls'], 'service-ca')
        self.assertEqual(selection['push'], {'serviceAccount': 'ai-sdlc-ci/ai-sdlc-delivery-pusher',
                                             'secret': 'ai-sdlc-delivery-pusher-token', 'clusterRole': 'system:image-builder'})
        self.assertEqual(registry.push_identity(selection), [{
            'apiVersion': 'v1', 'kind': 'ServiceAccount', 'metadata': {'name': 'ai-sdlc-delivery-pusher', 'namespace': 'ai-sdlc-ci'},
            'automountServiceAccountToken': False}, {
            # The token Secret is a request only (#1207): no data or
            # stringData; the cluster's token controller fills it.
            'apiVersion': 'v1', 'kind': 'Secret', 'type': 'kubernetes.io/service-account-token',
            'metadata': {'name': 'ai-sdlc-delivery-pusher-token', 'namespace': 'ai-sdlc-ci',
                         'annotations': {'kubernetes.io/service-account.name': 'ai-sdlc-delivery-pusher'}}}])
        self.assertEqual(registry.push_identity(external()), [])
        self.assertEqual(registry.select('internal', platform='openshift', namespace='team-prod')['registry'],
                         'image-registry.openshift-image-registry.svc:5000/team-prod')
        self.assertEqual(registry.chart_values(selection), {'registryMode': 'internal', 'registry': INTERNAL})
        with self.assertRaisesRegex(ValueError, 'requires --platform openshift'):
            registry.select('internal', platform='kind')
        with self.assertRaisesRegex(ValueError, 'require --delivery-registry external'):
            registry.select('internal', platform='openshift', push_secret='x')

    def test_external_references_the_operator_secret_by_name(self):
        selection = external()
        self.assertEqual((selection['registry'], selection['host'], selection['tls']), (EXTERNAL, 'registry.example.net:8443', 'verified'))
        self.assertEqual(selection['push'], {'secret': 'delivery-push', 'namespace': 'ai-sdlc-ci'})
        self.assertEqual(registry.chart_values(selection), {
            'registryMode': 'external', 'registry': EXTERNAL, 'registryPushSecret': 'delivery-push',
            'registryInsecure': False, 'registryEgressCIDRs': ['203.0.113.0/24']})
        self.assertEqual(external(insecure=True)['tls'], 'insecure')
        self.assertEqual(external(host='10.20.0.5:5000')['host'], '10.20.0.5:5000')
        self.assertEqual(external(host='registry-1.example.net')['host'], 'registry-1.example.net')
        self.assertEqual(registry.port(external(host='quay.io/acme')), 443)
        self.assertEqual(registry.port(selection), 8443)
        for bad, message in (({'host': None}, 'requires --delivery-registry-host'),
                             ({'host': 'https://quay.io/acme'}, 'host'),
                             ({'host': 'quay.io/acme:tag'}, 'host'),
                             ({'host': 'Quay.io/acme'}, 'host'),
                             ({'host': 'quay.io:0/acme'}, 'host'),
                             ({'host': 'quay.io:70000/acme'}, 'host'),
                             ({'host': 'quay.io/acme@sha256:' + 'a' * 64}, 'host'),
                             ({'host': 'registry.ai-sdlc-delivery.svc.cluster.local:5000'}, 'must not name'),
                             ({'host': 'image-registry.openshift-image-registry.svc:5000/x'}, 'must not name'),
                             ({'host': 'image-registry.openshift-image-registry.svc.cluster.local:5000/x'}, 'must not name'),
                             ({'host': 'image-registry.openshift-image-registry:5000'}, 'must not name'),
                             ({'host': 'registry.ai-sdlc-delivery.svc:5000'}, 'must not name'),
                             ({'host': 'registry.ai-sdlc-delivery:5000'}, 'must not name'),
                             ({'host': 'localhost:5000'}, 'must not be localhost'),
                             ({'host': 'registry.localhost/x'}, 'must not be localhost'),
                             ({'host': '10.0.0.256:5000'}, 'numeric last label'),
                             ({'host': '010.0.0.1:5000'}, 'numeric last label'),
                             ({'host': '127.0.0.1:5000'}, 'numeric last label'),
                             ({'host': '169.254.169.254:5000'}, 'numeric last label'),
                             ({'host': 'registry.123:5000'}, 'numeric last label'),
                             ({'host': 'quay.io/acme', 'insecure': True}, 'requires an explicit port'),
                             ({'push_secret': 'ai-sdlc-delivery-pusher-token'}, 'must not be'),
                             ({'push_secret': None}, 'push-secret'),
                             ({'push_secret': 'Bad_Name'}, 'push-secret'),
                             ({'push_secret': 'ai-sdlc-registry-push'}, 'must not be'),
                             ({'egress_cidrs': None}, 'egress-cidr'),
                             ({'egress_cidrs': ['0.0.0.0/0']}, 'egress-cidr'),
                             ({'egress_cidrs': ['10.0.0.1/8']}, 'egress-cidr'),
                             ({'egress_cidrs': ['fd00::/8']}, 'egress-cidr'),
                             ({'insecure': 'yes'}, 'switch')):
            with self.subTest(bad=bad), self.assertRaisesRegex(ValueError, message):
                external(**bad)

    def test_options_of_another_mode_and_unknown_modes_are_refused(self):
        for options in ({'host': 'quay.io/acme'}, {'push_secret': 'x'}, {'insecure': True}, {'egress_cidrs': ['203.0.113.0/24']}):
            with self.subTest(options=options), self.assertRaisesRegex(ValueError, 'require --delivery-registry external'):
                registry.select('zot', **options)
        with self.assertRaisesRegex(ValueError, 'one of zot, internal, external'):
            registry.select('quay')

    def test_image_references_follow_the_mode(self):
        self.assertEqual(registry.image_reference(registry.select(), 'rest-villains', DIGEST),
                         'registry.ai-sdlc-delivery.svc.cluster.local:5000/rest-villains@' + DIGEST)
        self.assertEqual(registry.image_reference(internal(), 'rest-villains', DIGEST), INTERNAL + '/rest-villains@' + DIGEST)
        self.assertEqual(registry.image_reference(external(), 'rest-villains', DIGEST), EXTERNAL + '/rest-villains@' + DIGEST)
        with self.assertRaises(ValueError):
            registry.image_reference(internal(), 'rest-villains', 'latest')

    def test_rolebindings_exist_only_for_the_internal_registry(self):
        builder, puller = registry.role_bindings(internal(), NAMESPACE)
        self.assertEqual((builder['metadata'], builder['roleRef']['name'], builder['subjects']),
                         ({'name': 'ai-sdlc-delivery-image-builder', 'namespace': NAMESPACE}, 'system:image-builder',
                          [{'kind': 'ServiceAccount', 'name': 'ai-sdlc-delivery-pusher', 'namespace': 'ai-sdlc-ci'}]))
        self.assertEqual((puller['metadata']['namespace'], puller['roleRef']['name']), (NAMESPACE, 'system:image-puller'))
        self.assertEqual(puller['subjects'][0], {'apiGroup': 'rbac.authorization.k8s.io', 'kind': 'Group',
                                                 'name': 'system:serviceaccounts:' + NAMESPACE})
        # Bindings to the namespace-scoped use of reviewed cluster roles; no
        # ClusterRoleBinding and nothing bound to another namespace.
        self.assertEqual({b['kind'] for b in (builder, puller)}, {'RoleBinding'})
        self.assertEqual(registry.role_bindings(external(), NAMESPACE), [])

    def test_the_ci_runner_gets_no_registry_grant(self):
        # The runner runs candidate code (build and test): with an image
        # builder grant any CI step could overwrite production images.
        for selection in (registry.select(), internal(), external()):
            for binding in registry.role_bindings(selection, NAMESPACE):
                self.assertNotIn('ai-sdlc-ci-runner', json.dumps(binding['subjects']))
                self.assertNotIn({'kind': 'Group', 'name': 'system:serviceaccounts:ai-sdlc-ci'},
                                 [{k: v for k, v in s.items() if k != 'apiGroup'} for s in binding['subjects']])

    def test_no_credential_is_ever_read(self):
        # The module takes and returns names only: no process, file, network
        # or environment access at all.
        tree = ast.parse(Path(registry.__file__).read_text())
        imports = {a.name for n in ast.walk(tree) if isinstance(n, (ast.Import, ast.ImportFrom))
                   for a in (n.names if isinstance(n, ast.Import) else [ast.alias(n.module)])}
        self.assertEqual(imports, {'copy', 'hashlib', 'ipaddress', 'json', 're'})
        calls = {n.func.id for n in ast.walk(tree) if isinstance(n, ast.Call) and isinstance(n.func, ast.Name)}
        self.assertFalse(calls & {'open', 'exec', 'eval', '__import__'})
        summary = json.dumps(registry.summary(external()))
        self.assertIn('delivery-push', summary)
        self.assertNotIn('dockerconfigjson', summary.replace('"', ''))


@unittest.skipIf(yaml is None, 'PyYAML is installed by tools/quality-requirements.txt')
class PushTaskTests(unittest.TestCase):
    def task(self, items):
        [task] = [i for i in items if i['kind'] == 'Task' and i['metadata']['name'] == 'oci-image-append']
        return task

    def test_zot_keeps_the_committed_catalog(self):
        items = catalog_items()
        before = copy.deepcopy(items)
        self.assertIs(registry.catalog(items, registry.select()), items)
        self.assertIs(registry.push_task(items, registry.select()), items)
        self.assertEqual(items, before)

    def test_internal_pushes_as_the_dedicated_pusher_over_service_ca_tls(self):
        items = catalog_items()
        before = copy.deepcopy(items)
        applied = registry.catalog(items, internal())
        self.assertEqual(items, before, 'the input is not modified')
        spec = self.task(applied)['spec']
        # Only the pusher's token, by name, and only its token key.
        self.assertEqual([v for v in spec['volumes'] if 'secret' in v], [{'name': 'registry-auth', 'secret': {
            'secretName': 'ai-sdlc-delivery-pusher-token', 'defaultMode': 0o440, 'items': [{'key': 'token', 'path': 'token'}]}}])
        layer_step = next(s for s in spec['steps'] if s['name'] == 'layer')
        self.assertNotIn('registry-auth', json.dumps([layer_step, spec['stepTemplate']]))
        self.assertIn({'name': 'registry-ca', 'configMap': {'name': 'openshift-service-ca.crt', 'defaultMode': 0o444,
                                                            'items': [{'key': 'service-ca.crt', 'path': 'ca.crt'}]}}, spec['volumes'])
        push = next(s for s in spec['steps'] if s['name'] == 'push')
        env = {e['name']: e['value'] for e in push['env']}
        # crane's docker config, which holds the token, is in memory and
        # mounted into the push step only.
        self.assertEqual(env['DOCKER_CONFIG'], '/registry-config')
        self.assertIn({'name': 'registry-config', 'emptyDir': {'medium': 'Memory', 'sizeLimit': '1Mi'}}, spec['volumes'])
        self.assertIn({'name': 'registry-config', 'mountPath': '/registry-config'}, push['volumeMounts'])
        self.assertNotIn('registry-config', json.dumps([layer_step, spec['stepTemplate']]))
        self.assertNotIn('registry-', json.dumps(next(s for s in spec['steps'] if s['name'] == 'sbom')))
        self.assertEqual(push['volumeMounts'][0], {'name': 'registry-auth', 'mountPath': '/registry-token', 'readOnly': True})
        self.assertIn("crane auth login 'image-registry.openshift-image-registry.svc:5000' --username ai-sdlc-delivery-pusher "
                      "--password-stdin \\\n  < /registry-token/token > /dev/null\n", push['script'])
        self.assertNotIn('credentials.path', json.dumps(spec))
        self.assertEqual(env['SSL_CERT_FILE'], '/etc/ai-sdlc/registry-ca/ca.crt')
        self.assertNotIn('--insecure', push['script'])
        self.assertIn('host=' + INTERNAL + '\n', push['script'])
        self.assertNotIn('REGISTRY_ADDRESS', push['script'])
        # The attach step logs oras in the same way into the same in-memory
        # config; the sbom step holds nothing.
        attach = next(s for s in spec['steps'] if s['name'] == 'attach')
        attach_env = {e['name']: e['value'] for e in attach['env']}
        self.assertEqual(attach_env['DOCKER_CONFIG'], '/registry-config')
        self.assertEqual(attach_env['SSL_CERT_FILE'], '/etc/ai-sdlc/registry-ca/ca.crt')
        self.assertEqual(attach['volumeMounts'], [
            {'name': 'registry-auth', 'mountPath': '/registry-token', 'readOnly': True},
            {'name': 'registry-ca', 'mountPath': '/etc/ai-sdlc/registry-ca', 'readOnly': True},
            {'name': 'registry-config', 'mountPath': '/registry-config'}])
        self.assertIn("oras login 'image-registry.openshift-image-registry.svc:5000' --username ai-sdlc-delivery-pusher "
                      '--password-stdin \\\n  --registry-config "$DOCKER_CONFIG/config.json" < /registry-token/token > /dev/null\n',
                      attach['script'])
        self.assertNotIn('--plain-http', attach['script'])
        self.assertNotIn('--insecure', attach['script'])
        self.assertIn('host=' + INTERNAL + '\n', attach['script'])
        self.assertNotIn('REGISTRY_ADDRESS', attach['script'])
        for name in ('sbom', 'normalize'):
            current = next(s for s in spec['steps'] if s['name'] == name)
            self.assertIn('host=' + INTERNAL + '\n', current['script'], name)
            self.assertNotIn('volumeMounts', current, name)
            self.assertNotIn('DOCKER_CONFIG', json.dumps(current), name)
        layer = next(s for s in spec['steps'] if s['name'] == 'layer')['script']
        self.assertIn("registry='image-registry\\.openshift-image-registry\\.svc:5000/ai-sdlc-production'", layer)
        self.assertIn('[ "$REGISTRY_ADDRESS" = \'image-registry.openshift-image-registry.svc:5000\' ]', layer)
        for zot in ('ai-sdlc-delivery.svc', 'ai-sdlc-registry-push'):
            self.assertNotIn(zot, json.dumps([spec['steps'], spec['volumes']]))
        [policy] = [i for i in applied if i['kind'] == 'NetworkPolicy' and i['metadata']['name'] == 'ai-sdlc-ci-registry']
        self.assertEqual(policy['spec']['egress'][1], {
            'to': [{'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'openshift-image-registry'}},
                    'podSelector': {'matchLabels': {'docker-registry': 'default'}}}],
            'ports': [{'protocol': 'TCP', 'port': 5000}]})
        self.assertEqual(policy['spec']['egress'][0]['ports'], [{'protocol': 'UDP', 'port': 5353}, {'protocol': 'TCP', 'port': 5353}])
        self.assertEqual(registry.tekton_params(internal()), [{'name': 'registry-address',
                                                                'value': 'image-registry.openshift-image-registry.svc:5000'}])

    def test_external_mounts_the_operator_secret_by_name(self):
        applied = registry.catalog(catalog_items(), external(), openshift=False)
        spec = self.task(applied)['spec']
        [auth] = [v for v in spec['volumes'] if 'secret' in v]
        self.assertEqual(auth['secret']['secretName'], 'delivery-push')
        push = next(s for s in spec['steps'] if s['name'] == 'push')
        self.assertNotIn('--insecure', push['script'])
        self.assertEqual({e['name']: e['value'] for e in push['env']}['DOCKER_CONFIG'], '/registry-auth')
        [policy] = [i for i in applied if i['kind'] == 'NetworkPolicy' and i['metadata']['name'] == 'ai-sdlc-ci-registry']
        self.assertEqual(policy['spec']['egress'], [
            {'to': [{'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'kube-system'}}}],
             'ports': [{'protocol': 'UDP', 'port': 53}, {'protocol': 'TCP', 'port': 53}]},
            {'to': [{'ipBlock': {'cidr': '203.0.113.0/24'}}], 'ports': [{'protocol': 'TCP', 'port': 8443}]}])
        # Plain HTTP only when the operator asks for it explicitly.
        insecure = self.task(registry.push_task(catalog_items(), external(insecure=True)))['spec']
        self.assertEqual(next(s for s in insecure['steps'] if s['name'] == 'push')['script'].count('crane --insecure '), 4)
        # The attach step: the operator's Secret in the same volume, the
        # registry by name, verified TLS.
        attach = next(s for s in spec['steps'] if s['name'] == 'attach')
        self.assertEqual([m for m in attach['volumeMounts'] if m['name'] == 'registry-auth'],
                         [{'name': 'registry-auth', 'mountPath': '/registry-auth', 'readOnly': True}])
        self.assertIn('registry() { oras "$@" --registry-config "$DOCKER_CONFIG/config.json"; }\n', attach['script'])
        self.assertNotIn('--plain-http', attach['script'])
        self.assertNotIn('--insecure', attach['script'])
        self.assertIn('host=' + EXTERNAL + '\n', attach['script'])
        self.assertNotIn('REGISTRY_ADDRESS', attach['script'])
        for name in ('sbom', 'normalize'):
            self.assertIn('host=' + EXTERNAL + '\n', next(s for s in spec['steps'] if s['name'] == name)['script'], name)

    def run_attach(self, selection, errors):
        """Run the rewritten attach step with a stub oras whose first calls
        fail with the given messages (or (message, exit status) pairs), and
        which then behaves as a registry."""
        spec = self.task(registry.push_task(catalog_items(), selection))['spec']
        script = next(s for s in spec['steps'] if s['name'] == 'attach')['script']
        image = IMAGE_DIGEST
        with tempfile.TemporaryDirectory() as directory:
            work = Path(directory, 'work')
            work.mkdir()
            document = b'{"bomFormat": "CycloneDX"}\n'
            work.joinpath('sbom.cdx.json').write_bytes(document)
            work.joinpath('image.digest').write_text(image)
            work.joinpath('sbom.created').write_text('2024-12-20T02:00:00Z')
            work.joinpath('oci/blobs/sha256').mkdir(parents=True)
            work.joinpath('oci/blobs/sha256', image.split(':')[1]).write_bytes(IMAGE_MANIFEST)
            work.joinpath('oci/index.json').write_text(oci_index(image))
            sha = 'sha256:' + hashlib.sha256(document).hexdigest()
            Path(directory, 'sha256').write_text(sha)
            manifest = referrer_manifest(sha, len(document), image)
            referrer = 'sha256:' + hashlib.sha256(manifest.encode()).hexdigest()
            Path(directory, 'manifest').write_text(manifest)
            for n, error in enumerate(errors):
                message, status = error if isinstance(error, tuple) else (error, 1)
                Path(directory, 'error%d' % n).write_text(message)
                Path(directory, 'status%d' % n).write_text(str(status))
            log = Path(directory, 'oras.log')
            Path(directory, 'oras').write_text(
                '#!/bin/sh\ncase "$*" in *--oci-layout*) exec python3 "%(stub)s" "$@";; esac\n'
                'printf \'%%s\\n\' "$*" >> "%(log)s"\nn=$(wc -l < "%(log)s")\n'
                'if [ -f "%(d)s/error$((n - 1))" ]; then printf %%s "$(cat "%(d)s/error$((n - 1))")" >&2; '
                'exit "$(cat "%(d)s/status$((n - 1))")"; fi\n'
                'case "$1" in attach) echo %(ref)s;; discover) echo %(ref)s;; manifest) printf %%s "$(cat "%(d)s/manifest")";;'
                ' *) exit 3;; esac\n'
                % {'log': log, 'd': directory, 'ref': referrer, 'stub': STUB_LAYOUT})
            Path(directory, 'oras').chmod(0o755)
            env = {'HOME': directory, 'MODULE': 'rest-villains', 'REGISTRY_ADDRESS': selection['host'],
                   'DOCKER_CONFIG': '/registry-auth', 'SHA256_RESULT': directory + '/sha256', 'RESULT': directory + '/result',
                   'PATH': directory + ':/usr/bin:/bin'}
            result = subprocess.run(['sh', '-c', script.replace('/work', str(work))], env=env, capture_output=True, text=True,
                                    timeout=60)
            output = Path(directory, 'result').read_text() if Path(directory, 'result').exists() else None
            calls = [c.replace(directory, '$HOME') for c in log.read_text().splitlines()]
            anonymous = Path(directory, 'anonymous.json').read_text() if Path(directory, 'anonymous.json').exists() else None
            return result, calls, output and output.replace(referrer, 'REFERRER'), anonymous

    def test_insecure_attach_selects_plain_http_only_on_a_probed_transport_mismatch(self):
        selection = external(insecure=True)
        reference = EXTERNAL + '/rest-villains@' + IMAGE_DIGEST
        url = 'https://registry.example.net:8443/v2/delivery/rest-villains/manifests/' + IMAGE_DIGEST
        # What the pinned oras prints when the endpoint answers HTTPS with
        # HTTP (observed with oras v1.5.0 against a plain-HTTP server).
        mismatch = 'Error: failed to find "%s": Head "%s": http: server gave HTTP response to HTTPS client' % (reference, url)
        probe = 'manifest fetch --descriptor --insecure --registry-config $HOME/anonymous.json ' + reference

        def transports(calls):
            return [c.split(' ', 1)[0] + (' plain' if '--plain-http' in c else ' insecure' if '--insecure' in c else '')
                    for c in calls]

        # A genuine HTTP-only endpoint: the anonymous probe, made before any
        # credential is used, selects plain HTTP for every later call.
        result, calls, output, anonymous = self.run_attach(selection, [mismatch])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(output, EXTERNAL + '/rest-villains@REFERRER')
        self.assertEqual(anonymous, '{}', 'the probe holds no credential')
        self.assertEqual(calls[0], probe)
        self.assertEqual(transports(calls), ['manifest insecure', 'attach plain', 'discover plain', 'manifest plain'])
        self.assertTrue(all('--registry-config /registry-auth/config.json' in c for c in calls[1:]), calls)
        # Anything else keeps HTTPS: an HTTP error whose body quotes the
        # mismatch, a timeout, a refused connection, the mismatch of another
        # endpoint (a redirect) or with more output.
        for label, error in (
                ('500 quoting the phrase', 'Error response from registry: unknown: Head "%s": http: server gave HTTP '
                                           'response to HTTPS client' % url),
                ('500 quoting the whole line', 'Error response from registry: ' + mismatch),
                ('timeout', ('', 124)),
                ('i/o timeout', 'Error: failed to find "%s": Head "%s": dial tcp 203.0.113.7:8443: i/o timeout'
                                % (reference, url)),
                ('another endpoint', mismatch.replace('https://registry.example.net:8443/', 'https://other.example:8443/')),
                ('more output', mismatch + '\nhttp: server gave HTTP response to HTTPS client'),
                ('anonymous success', ('', 0)),
                # The exact diagnostic under a status the pinned oras never
                # gives it (it exits 1): a timeout, a signal, anything else.
                ('mismatch text, timeout 124', (mismatch, 124)),
                ('mismatch text, SIGKILL 137', (mismatch, 137)),
                ('mismatch text, SIGTERM 143', (mismatch, 143)),
                ('mismatch text, status 2', (mismatch, 2)),
                ('mismatch text, status 0', (mismatch, 0))):
            with self.subTest(label=label):
                result, calls, output, _ = self.run_attach(selection, [error])
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(transports(calls), ['manifest insecure', 'attach insecure', 'discover insecure',
                                                     'manifest insecure'])
        # The authenticated calls are never retried over plain HTTP.
        result, calls, output, _ = self.run_attach(selection, [('', 0), mismatch])
        self.assertEqual((result.returncode, transports(calls), output), (1, ['manifest insecure', 'attach insecure'], None))
        self.assertIn('server gave HTTP response', result.stderr)
        # Verified TLS probes nothing and tries nothing else.
        result, calls, output, anonymous = self.run_attach(external(), [])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(output, EXTERNAL + '/rest-villains@REFERRER')
        self.assertEqual([c.split(' ', 1)[0] for c in calls], ['attach', 'discover', 'manifest'])
        self.assertFalse([c for c in calls if '--insecure' in c or '--plain-http' in c])
        self.assertIsNone(anonymous)
        result, calls, output, _ = self.run_attach(external(), [mismatch])
        self.assertEqual((result.returncode, len(calls), output), (1, 1, None))

    def run_internal_attach(self, platform='linux amd64', attached=None, index_status=0):
        """Run the internal (OpenShift integrated registry) attach step with a
        stub oras that logs its calls, keeps the index the step pushes and
        otherwise behaves as the registry observed on OpenShift 4.21."""
        spec = self.task(registry.push_task(catalog_items(), internal()))['spec']
        script = next(s for s in spec['steps'] if s['name'] == 'attach')['script']
        image = IMAGE_DIGEST
        with tempfile.TemporaryDirectory() as directory:
            work = Path(directory, 'work')
            work.mkdir()
            document = b'{"bomFormat": "CycloneDX"}\n'
            work.joinpath('sbom.cdx.json').write_bytes(document)
            work.joinpath('image.digest').write_text(image)
            work.joinpath('sbom.created').write_text('2024-12-20T02:00:00Z')
            if platform is not None:
                work.joinpath('image.platform').write_bytes(platform.encode())
            work.joinpath('oci/blobs/sha256').mkdir(parents=True)
            work.joinpath('oci/blobs/sha256', image.split(':')[1]).write_bytes(IMAGE_MANIFEST)
            work.joinpath('oci/index.json').write_text(oci_index(image))
            Path(directory, 'token').write_text('stub-token')
            sha = 'sha256:' + hashlib.sha256(document).hexdigest()
            Path(directory, 'sha256').write_text(sha)
            manifest = referrer_manifest(sha, len(document), image)
            referrer = 'sha256:' + hashlib.sha256(manifest.encode()).hexdigest()
            Path(directory, 'manifest').write_text(manifest)
            Path(directory, 'attached').write_text(referrer if attached is None else attached)
            log = Path(directory, 'oras.log')
            Path(directory, 'oras').write_text(
                '#!/bin/sh\ncase "$*" in *--oci-layout*) exec python3 "%(stub)s" "$@";; esac\n'
                'printf \'%%s\\n\' "$*" >> "%(log)s"\n'
                'case "$1 $2" in "login "*) cat > /dev/null;;'
                ' "attach "*) cat "%(d)s/attached";;'
                ' "manifest push") cp referrers.json "%(d)s/index.json"; exit %(is)d;;'
                ' "discover "*) echo %(ref)s;;'
                ' "manifest fetch") cat "%(d)s/manifest";;'
                ' *) exit 3;; esac\n'
                % {'log': log, 'd': directory, 'ref': referrer, 'stub': STUB_LAYOUT, 'is': index_status})
            Path(directory, 'oras').chmod(0o755)
            env = {'HOME': directory, 'MODULE': 'rest-villains', 'DOCKER_CONFIG': directory + '/config',
                   'SHA256_RESULT': directory + '/sha256', 'RESULT': directory + '/result',
                   'PATH': directory + ':/usr/bin:/bin'}
            text = script.replace('/work', str(work)).replace('/registry-token/token', directory + '/token')
            result = subprocess.run(['sh', '-c', text], env=env, capture_output=True, text=True, timeout=60)
            output = Path(directory, 'result').read_text() if Path(directory, 'result').exists() else None
            index = Path(directory, 'index.json').read_text() if Path(directory, 'index.json').exists() else None
            calls = [c.replace(directory, '$HOME') for c in log.read_text().splitlines()]
            return result, calls, output, index, referrer, len(manifest)

    def test_internal_attach_indexes_the_referrer_with_the_image_platform(self):
        """The integrated registry refuses the referrers index oras writes
        (no platform on its entry; observed on OpenShift 4.21), so oras
        pushes the referrer alone and the step writes the tag scheme's index
        with the image's own platform; zot and external keep oras's own."""
        reference = INTERNAL + '/rest-villains'
        client = ' --registry-config $HOME/config/config.json'
        for platform, expected in (('linux amd64', {'architecture': 'amd64', 'os': 'linux'}),
                                   ('linux arm64 v8', {'architecture': 'arm64', 'os': 'linux', 'variant': 'v8'})):
            with self.subTest(platform=platform):
                result, calls, output, index, referrer, size = self.run_internal_attach(platform)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(output, reference + '@' + referrer)
                self.assertEqual([c.split(' --', 1)[0] for c in calls], [
                    'login image-registry.openshift-image-registry.svc:5000', 'attach', 'manifest push', 'discover',
                    'manifest fetch ' + reference + '@' + referrer])
                self.assertTrue(calls[1].startswith('attach --no-tty --distribution-spec v1.1-referrers-api '
                                                    '--artifact-type application/vnd.cyclonedx+json '), calls[1])
                self.assertEqual(calls[2], 'manifest push --media-type application/vnd.oci.image.index.v1+json '
                                 + reference + ':sha256-' + IMAGE_DIGEST.split(':')[1] + ' referrers.json' + client)
                self.assertEqual(json.loads(index), {
                    'schemaVersion': 2, 'mediaType': 'application/vnd.oci.image.index.v1+json',
                    'manifests': [{'mediaType': 'application/vnd.oci.image.manifest.v1+json', 'digest': referrer,
                                   'size': size, 'platform': expected, 'artifactType': 'application/vnd.cyclonedx+json',
                                   'annotations': {'org.opencontainers.image.created': '2024-12-20T02:00:00Z'}}]})
                self.assertIn('Indexed %s under the referrers tag sha256-%s' % (referrer, IMAGE_DIGEST.split(':')[1]),
                              result.stdout)
        # Refused before the index is written: no platform, a malformed one,
        # or a referrer that is not exactly this SBOM's.
        for label, platform, attached, message in (
                ('no platform file', None, None, 'names no os and architecture'),
                ('empty platform', '', None, 'names no os and architecture'),
                ('os only', 'linux', None, 'names no os and architecture'),
                ('upper case', 'Linux amd64', None, 'names no os and architecture'),
                ('four words', 'linux arm64 v8 x', None, 'names no os and architecture'),
                ('a quote', 'linux amd64"', None, 'names no os and architecture'),
                ('a line feed', 'linux amd64\nlinux', None, 'names no os and architecture'),
                ('a tab', 'linux\tamd64', None, 'names no os and architecture'),
                ('two spaces', 'linux  amd64', None, 'names no os and architecture'),
                ('a leading space', ' linux amd64', None, 'names no os and architecture'),
                ('a trailing space', 'linux amd64 ', None, 'names no os and architecture'),
                ('a long word', 'linux ' + 'a' * 33, None, 'names no os and architecture'),
                ('a glob', 'linux *', None, 'names no os and architecture'),
                ('a trailing line feed', 'linux amd64\n', None, 'names no os and architecture'),
                ('two trailing line feeds', 'linux amd64\n\n', None, 'names no os and architecture'),
                ('a trailing NUL', 'linux amd64\x00', None, 'names no os and architecture'),
                ('an embedded NUL', 'linux am\x0064', None, 'names no os and architecture'),
                ('another referrer', 'linux amd64', 'sha256:' + '0' * 64, 'is not exactly the CycloneDX referrer')):
            with self.subTest(label=label):
                result, calls, output, index, _, _ = self.run_internal_attach(platform, attached=attached)
                self.assertEqual(result.returncode, 1, result.stdout)
                self.assertIn(message, result.stderr)
                self.assertEqual((output, index), (None, None))
                self.assertEqual([c.split(' ', 1)[0] for c in calls], ['login', 'attach'])
                self.assertEqual(calls[0], "login image-registry.openshift-image-registry.svc:5000 --username "
                                 "ai-sdlc-delivery-pusher --password-stdin --registry-config $HOME/config/config.json")
                self.assertTrue(calls[1].startswith('attach --no-tty --distribution-spec v1.1-referrers-api '), calls[1])
                self.assertEqual(len(calls), 2)
        # A refused index fails the step: no result, nothing read back.
        result, calls, output, _, _, _ = self.run_internal_attach(index_status=1)
        self.assertEqual((result.returncode, output), (1, None))
        self.assertIn('the integrated registry refused the referrers index', result.stderr)
        self.assertEqual([c.split(' ', 1)[0] for c in calls], ['login', 'attach', 'manifest'])
        # zot and external registries keep oras's own referrer handling.
        for selection in (registry.select(), external(), external(insecure=True)):
            spec = self.task(registry.push_task(catalog_items(), selection))['spec']
            script = next(s for s in spec['steps'] if s['name'] == 'attach')['script']
            self.assertNotIn('--distribution-spec', script, selection['mode'])
            self.assertNotIn('referrers.json', script, selection['mode'])

    def test_an_internal_attach_with_another_index_call_is_refused(self):
        def edited(old, new):
            items = catalog_items()
            task = self.task(items)
            step = next(s for s in task['spec']['steps'] if s['name'] == 'attach')
            self.assertIn(old, step['script'])
            step['script'] = step['script'].replace(old, new)
            return items
        registry.push_task(catalog_items(), internal())
        for label, items in (
                ('the committed task already asks for the API', edited('registry attach --no-tty ',
                                                                       'registry attach --no-tty --distribution-spec v1.1-referrers-api ')),
                ('an extra manifest push', edited('# Read back:', 'registry manifest push "$image" x.json\n# Read back:'))):
            with self.subTest(label=label), self.assertRaises(ValueError):
                registry.push_task(items, internal())

    def test_tekton_credential_initialization_stays_disabled(self):
        # The internal push never relies on it: enabled, it would write
        # ServiceAccount credentials into every TaskRun, candidate builds
        # included.
        configuration = json.loads((ROOT / 'runtime/k8s/deploy/tekton-ci/configuration.json').read_text())
        self.assertEqual(configuration['configMaps']['tekton-pipelines/feature-flags']['disable-creds-init'], 'true')

    def test_an_unreviewed_task_is_refused(self):
        items = catalog_items()
        task = self.task(items)
        task['spec']['steps'][1]['script'] = task['spec']['steps'][1]['script'].replace('host=registry', 'host=other')
        with self.assertRaisesRegex(ValueError, 'not the reviewed push Task'):
            registry.push_task(items, internal())
        with self.assertRaisesRegex(ValueError, 'exactly one'):
            registry.push_task([], internal())

    def test_a_changed_sbom_or_attach_step_is_refused(self):
        def mounts_auth(step):
            step.setdefault('volumeMounts', []).append({'name': 'registry-auth', 'mountPath': '/registry-auth', 'readOnly': True})

        def by_name(task, name):
            return next(s for s in task['spec']['steps'] if s['name'] == name)

        mutations = {
            'sbom mounts the credential': lambda task: mounts_auth(by_name(task, 'sbom')),
            'normalize mounts the credential': lambda task: mounts_auth(by_name(task, 'normalize')),
            'normalize removed': lambda task: task['spec']['steps'].remove(by_name(task, 'normalize')),
            'layer mounts the credential': lambda task: mounts_auth(by_name(task, 'layer')),
            'the template mounts the credential': lambda task: task['spec']['stepTemplate']['volumeMounts'].append(
                {'name': 'registry-auth', 'mountPath': '/registry-auth', 'readOnly': True}),
            'attach mounts it twice': lambda task: mounts_auth(by_name(task, 'attach')),
            'attach without the credential': lambda task: by_name(task, 'attach').pop('volumeMounts'),
            'attach mounts it elsewhere': lambda task: by_name(task, 'attach')['volumeMounts'][0].__setitem__('mountPath', '/other'),
            'attach mounts it writable': lambda task: by_name(task, 'attach')['volumeMounts'][0].__setitem__('readOnly', False),
            'push mounts it elsewhere': lambda task: by_name(task, 'push')['volumeMounts'][0].__setitem__('mountPath', '/other'),
            'attach reads another config': lambda task: next(e for e in by_name(task, 'attach')['env']
                                                             if e['name'] == 'DOCKER_CONFIG').__setitem__('value', '/other'),
            'push reads another config': lambda task: next(e for e in by_name(task, 'push')['env']
                                                           if e['name'] == 'DOCKER_CONFIG').__setitem__('value', '/other'),
            'attach without DOCKER_CONFIG': lambda task: by_name(task, 'attach').__setitem__(
                'env', [e for e in by_name(task, 'attach')['env'] if e['name'] != 'DOCKER_CONFIG']),
            'steps reordered': lambda task: task['spec']['steps'].reverse(),
            'attach removed': lambda task: task['spec']['steps'].pop(),
            'extra step': lambda task: task['spec']['steps'].append(dict(by_name(task, 'sbom'), name='extra')),
            'attach client changed': lambda task: by_name(task, 'attach').__setitem__(
                'script', by_name(task, 'attach')['script'].replace('--plain-http --registry-config', '--registry-config')),
            'another plain-http call': lambda task: by_name(task, 'attach').__setitem__(
                'script', by_name(task, 'attach')['script'] + 'oras discover --plain-http "$image"\n'),
            'attach names another image': lambda task: by_name(task, 'attach').__setitem__(
                'script', by_name(task, 'attach')['script'].replace('image="$REGISTRY_ADDRESS/$MODULE@$digest"', 'image="x"')),
            'sbom names another registry': lambda task: by_name(task, 'sbom').__setitem__(
                'script', by_name(task, 'sbom')['script'].replace('host=registry.', 'host=other.')),
            'normalize checks another registry': lambda task: by_name(task, 'normalize').__setitem__(
                'script', by_name(task, 'normalize')['script'].replace('host=registry.', 'host=other.')),
            'one more crane call': lambda task: by_name(task, 'push').__setitem__(
                'script', by_name(task, 'push')['script'] + 'crane --insecure ls "$REGISTRY_ADDRESS/$MODULE"\n'),
            'pull of another image': lambda task: by_name(task, 'push').__setitem__(
                'script', by_name(task, 'push')['script'].replace('pull --format=oci "$REGISTRY_ADDRESS/$MODULE@$digest"',
                                                                  'pull --format=oci "$BASE_IMAGE"')),
        }
        for label, mutate in mutations.items():
            for selection in (internal(), external(), external(insecure=True)):
                items = catalog_items()
                mutate(self.task(items))
                with self.subTest(label=label, mode=selection['mode'], tls=selection['tls']), \
                        self.assertRaisesRegex(ValueError, 'not the reviewed push Task'):
                    registry.push_task(items, selection)

    def assert_refused(self, mutations, selections):
        for label, mutate in mutations.items():
            for selection in selections:
                items = catalog_items()
                mutate(self.task(items))
                with self.subTest(label=label, mode=selection['mode'], tls=selection['tls']), \
                        self.assertRaisesRegex(ValueError, 'not the reviewed push Task'):
                    registry.push_task(items, selection)

    def test_credential_isolation_is_checked_on_the_rewritten_task(self):
        """The final mount graph decides: only push and attach mount the push
        credential and the docker config the rewrite generates, exactly as
        reviewed, whatever the input declares ahead of the rewrite."""
        def by_name(task, name):
            return next(s for s in task['spec']['steps'] if s['name'] == name)

        def mounts(container, name, path='/extra', **extra):
            container.setdefault('volumeMounts', []).append(dict({'name': name, 'mountPath': path}, **extra))

        def sidecar(task, name):
            task['spec'].setdefault('sidecars', []).append(
                {'name': 'helper', 'image': 'docker.io/library/busybox@sha256:' + 'a' * 64,
                 'volumeMounts': [{'name': name, 'mountPath': '/extra'}]})

        mutations = {
            'sbom mounts the generated docker config': lambda task: mounts(by_name(task, 'sbom'), 'registry-config'),
            'layer mounts the generated docker config': lambda task: mounts(by_name(task, 'layer'), 'registry-config'),
            'sbom mounts the generated docker config at its path': lambda task: mounts(
                by_name(task, 'sbom'), 'registry-config', '/registry-config'),
            'the template mounts the generated docker config': lambda task: mounts(task['spec']['stepTemplate'],
                                                                                   'registry-config'),
            'a sidecar mounts the credential': lambda task: sidecar(task, 'registry-auth'),
            'a sidecar mounts the generated docker config': lambda task: sidecar(task, 'registry-config'),
            'the template mounts the credential read-only elsewhere': lambda task: mounts(
                task['spec']['stepTemplate'], 'registry-auth', '/elsewhere', readOnly=True),
            'sbom mounts the credential through a subPath': lambda task: mounts(by_name(task, 'sbom'), 'registry-auth',
                                                                                 subPath='config.json'),
            'push mounts the generated docker config ahead of the rewrite': lambda task: mounts(
                by_name(task, 'push'), 'registry-config', '/registry-config'),
            'the input declares the generated docker config': lambda task: task['spec']['volumes'].append(
                {'name': 'registry-config', 'emptyDir': {}}),
            'the input declares the generated CA volume': lambda task: task['spec']['volumes'].append(
                {'name': 'registry-ca', 'emptyDir': {}}),
            'another volume projects the push Secret': lambda task: task['spec']['volumes'].append(
                {'name': 'alias', 'projected': {'sources': [{'secret': {'name': 'ai-sdlc-registry-push'}}]}}),
            'another volume is a Secret': lambda task: task['spec']['volumes'].append(
                {'name': 'alias', 'secret': {'secretName': 'ai-sdlc-registry-push'}}),
            'push mounts another volume as its docker config': lambda task: by_name(task, 'push')['volumeMounts'].append(
                {'name': 'home', 'mountPath': '/registry-config'}),
        }
        self.assert_refused(mutations, (internal(), external(), external(insecure=True)))

    def test_registry_names_that_look_like_commands_or_flags_are_data(self):
        """The registry host and path are generated data, never read as a
        command word or a flag; the drift cases stay refused around them."""
        hosts = ('registry.example.org/team', 'oras.example.org/team', 'crane.example.org/team', 'eval.example.org/team',
                 'registry.example.org/insecure', 'registry.example.org/tls-verify')
        for host in hosts:
            for insecure in (False, True):
                registry_host = host.replace('.org/', '.org:8443/') if insecure else host
                with self.subTest(host=registry_host):
                    selection = external(host=registry_host, insecure=insecure)
                    self.task(registry.push_task(catalog_items(), selection))
        # A host named like a client keeps every other mention of it a call.
        for host in ('crane:5000', 'oras:5000', 'eval.example.org/insecure'):
            selection = external(host=host)
            for label, line in (('push', 'crane digest "$target"'), ('attach', 'oras discover "$image"'),
                                ('attach', 'registry discover --insecure "$image"'), ('push', 'eval true')):
                items = catalog_items()
                step = next(s for s in self.task(items)['spec']['steps'] if s['name'] == label)
                step['script'] += line + '\n'
                with self.subTest(host=host, line=line), self.assertRaisesRegex(ValueError, 'not the reviewed push Task'):
                    registry.push_task(items, selection)

    def test_every_registry_call_site_is_the_reviewed_one(self):
        def by_name(task, name):
            return next(s for s in task['spec']['steps'] if s['name'] == name)

        def edit(name, old, new):
            def mutate(task):
                step = by_name(task, name)
                self.assertEqual(step['script'].count(old), 1, old)
                step['script'] = step['script'].replace(old, new)
            return mutate

        def append(name, line):
            def mutate(task):
                by_name(task, name)['script'] += line + '\n'
            return mutate

        mutations = {
            'discover over insecure TLS': edit('attach', 'registry discover ', 'registry discover --insecure '),
            'an extra insecure digest call': append('push', 'crane digest --insecure "$target"'),
            'manifest fetch over plain HTTP': edit('attach', 'registry manifest fetch ', 'registry manifest fetch --plain-http '),
            'mutate without certificate checks': edit('push', 'mutate "$base"', 'mutate -k "$base"'),
            'an extra verified digest call': append('push', 'crane digest "$REGISTRY_ADDRESS/$MODULE:$REVISION"'),
            'an extra discover call': append('attach', 'registry discover "$image"'),
            'an oras call in the sbom step': append('sbom', 'oras version'),
            'a crane call in the layer step': append('layer', 'crane version'),
            'a quote-split insecure call': append('attach', 'o""ras discover --insec\'\'ure "$image"'),
            'an evaluated call': append('push', 'eval "$(printf %s c r a n e) digest $target"'),
        }
        self.assert_refused(mutations, (internal(), external()))
        # The baseline is accepted in every mode; the verified modes keep no
        # insecure client anywhere.
        for selection in (internal(), external(), external(insecure=True)):
            spec = self.task(registry.push_task(catalog_items(), selection))['spec']
            scripts = '\n'.join(s['script'] for s in spec['steps'])
            if selection['tls'] != 'insecure':
                for flag in ('insecure', 'plain-http', ' -k '):
                    self.assertNotIn(flag, scripts, (selection['mode'], flag))


class InstallerTests(unittest.TestCase):
    def manifest(self, directory, prefix, base=None):
        manifest = json.loads(EXAMPLE.read_text())
        manifest['delivery'] = dict(manifest['delivery'], registry=prefix,
                                    baseImage=(base or prefix) + '/superheroes-jvm-base@' + DIGEST)
        path = Path(directory) / ('manifest.json' if base is None else 'manifest-base.json')
        path.write_text(json.dumps(manifest))
        return path

    def plan(self, *options, manifest=EXAMPLE, platform=()):
        rendered, output = [], io.StringIO()
        def run(command, **kwargs):
            argv = [str(v) for v in command]
            self.assertEqual(argv[1], 'template')
            values = [json.loads(Path(argv[i + 1]).read_text()) for i, arg in enumerate(argv)
                      if arg == '-f' and argv[i + 1].endswith('.json') and 'images' not in argv[i + 1] and '/profiles/' not in argv[i + 1]]
            result = subprocess.run([helm()] + argv[1:], capture_output=True, text=True) if helm() else None
            if result is not None:
                self.assertEqual(result.returncode, 0, result.stderr)
            rendered.append((values[-1], result.stdout if result else None))
            return result
        with patch.object(install, 'tools', return_value={'helm': 'helm'}), patch.object(install, 'run', side_effect=run), \
             contextlib.redirect_stdout(output), contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(install.main(['plan', *platform, *SCOPE, '--tekton-ci', '--project-manifest', str(manifest), '--delivery',
                                           *options]), 0)
        [(values, stdout)] = rendered
        return values, stdout, json.loads(output.getvalue())

    def test_explicit_zot_plans_exactly_as_the_default(self):
        values, stdout, plan = self.plan()
        explicit = self.plan('--delivery-registry', 'zot')
        self.assertEqual((values, stdout, plan), explicit)
        self.assertEqual(values['delivery'], {'enabled': True, 'apiServerCIDRs': ['192.0.2.1/32']})
        self.assertEqual(plan['deliveryStation'], {'enabled': True, 'namespace': NAMESPACE})

    def test_external_plan_renders_its_values_and_reports_names_only(self):
        with tempfile.TemporaryDirectory() as directory:
            manifest = self.manifest(directory, EXTERNAL)
            values, stdout, plan = self.plan('--delivery-registry', 'external', '--delivery-registry-host', EXTERNAL,
                                             '--delivery-registry-push-secret', 'delivery-push',
                                             '--delivery-registry-egress-cidr', '203.0.113.0/24', manifest=manifest)
        self.assertEqual(values['delivery'], {'enabled': True, 'apiServerCIDRs': ['192.0.2.1/32'], 'registryMode': 'external',
                                              'registry': EXTERNAL, 'registryPushSecret': 'delivery-push', 'registryInsecure': False,
                                              'registryEgressCIDRs': ['203.0.113.0/24']})
        self.assertEqual(plan['deliveryStation']['registry'], {
            'mode': 'external', 'registry': EXTERNAL, 'tls': 'verified', 'push': {'secret': 'delivery-push', 'namespace': 'ai-sdlc-ci'},
            'egressCIDRs': ['203.0.113.0/24']})
        if stdout is not None:
            self.assertIn(EXTERNAL + "/' + {", stdout.replace('"', "'"))

    # Since #1141 O9 the installer plans and installs the outer loop on
    # OpenShift (--tekton-ci with the OpenShift Pipelines operator), and since
    # #1147 the delivery controller reads the internal and external
    # registries, so plan and local accept both there, unpatched.
    OPENSHIFT = ['--platform', 'openshift', '--kubeconfig', '/nonexistent/kubeconfig', '--context', 'admin']

    def test_internal_plan_renders_its_values_on_openshift(self):
        with tempfile.TemporaryDirectory() as directory:
            manifest = self.manifest(directory, INTERNAL)
            values, stdout, plan = self.plan('--delivery-registry', 'internal', manifest=manifest, platform=self.OPENSHIFT)
        self.assertEqual(values['delivery'], {'enabled': True, 'apiServerCIDRs': ['192.0.2.1/32'], 'registryMode': 'internal',
                                              'registry': INTERNAL})
        self.assertEqual(plan['deliveryStation']['registry'], {
            'mode': 'internal', 'registry': INTERNAL, 'tls': 'service-ca',
            'push': {'serviceAccount': 'ai-sdlc-ci/ai-sdlc-delivery-pusher', 'secret': 'ai-sdlc-delivery-pusher-token',
                     'clusterRole': 'system:image-builder'},
            'pull': {'clusterRole': 'system:image-puller'},
            'roleBindings': ['ai-sdlc-delivery-image-builder', 'ai-sdlc-delivery-image-puller']})
        self.assertEqual(plan['tektonCI']['platform'], 'openshift')
        self.assertIn('pipelinesOperator', plan['openshiftPrerequisites'])
        if stdout is not None:
            docs = [d for d in yaml.safe_load_all(stdout) if d]
            names = {(d['kind'], d['metadata'].get('namespace'), d['metadata']['name']) for d in docs}
            self.assertLessEqual({('RoleBinding', NAMESPACE, 'ai-sdlc-delivery-image-builder'),
                                  ('RoleBinding', NAMESPACE, 'ai-sdlc-delivery-image-puller'),
                                  ('ServiceAccount', 'ai-sdlc-ci', 'ai-sdlc-delivery-pusher'),
                                  ('Secret', 'ai-sdlc-ci', 'ai-sdlc-delivery-pusher-token')}, names)

    def test_external_plan_renders_its_values_on_openshift(self):
        with tempfile.TemporaryDirectory() as directory:
            manifest = self.manifest(directory, EXTERNAL)
            values, _, plan = self.plan('--delivery-registry', 'external', '--delivery-registry-host', EXTERNAL,
                                        '--delivery-registry-push-secret', 'delivery-push',
                                        '--delivery-registry-egress-cidr', '203.0.113.0/24', manifest=manifest,
                                        platform=self.OPENSHIFT)
        self.assertEqual(values['delivery']['registryMode'], 'external')
        self.assertEqual(plan['deliveryStation']['registry']['registry'], EXTERNAL)
        self.assertEqual(plan['tektonCI']['platform'], 'openshift')

    def test_openshift_runtime_class_reaches_the_delivery_controller(self):
        # Issue #1172: the image pipeline's build-test runs in the class the CI
        # admission policy admits, the installation's --runtime-class; kind
        # (and the default class) keeps the chart default and its renders.
        with tempfile.TemporaryDirectory() as directory:
            manifest = self.manifest(directory, INTERNAL)
            values, stdout, _ = self.plan('--delivery-registry', 'internal', '--runtime-class', 'kata', manifest=manifest,
                                          platform=self.OPENSHIFT)
            default, _, _ = self.plan('--delivery-registry', 'internal', manifest=manifest, platform=self.OPENSHIFT)
        self.assertEqual(values['delivery']['runtimeClass'], 'kata')
        self.assertNotIn('runtimeClass', default['delivery'])
        # Any RuntimeClass name the installer accepts (a DNS-1123 subdomain,
        # dotted or longer than a label) renders: the chart schema agrees.
        for runtime_class in ('kata.local', 'a' * 63 + '.' + 'b' * 17):
            with self.subTest(runtime_class=runtime_class), tempfile.TemporaryDirectory() as directory:
                manifest = self.manifest(directory, INTERNAL)
                long_values, _, _ = self.plan('--delivery-registry', 'internal', '--runtime-class', runtime_class,
                                              manifest=manifest, platform=self.OPENSHIFT)
                self.assertEqual(long_values['delivery']['runtimeClass'], runtime_class)
        if stdout is not None:
            docs = [d for d in yaml.safe_load_all(stdout) if d]
            env = [e for d in docs if d['kind'] == 'Deployment' for c in d['spec']['template']['spec']['containers']
                   for e in c.get('env', []) if e['name'] == 'AI_SDLC_DELIVERY_RUNTIME_CLASS']
            self.assertEqual(env, [{'name': 'AI_SDLC_DELIVERY_RUNTIME_CLASS', 'value': 'kata'}])

    def registry_cases(self, directory):
        for mode in ('internal', 'external'):
            os.mkdir(os.path.join(directory, mode))
        return {'internal': (self.manifest(os.path.join(directory, 'internal'), INTERNAL), ['--delivery-registry', 'internal']),
                'external': (self.manifest(os.path.join(directory, 'external'), EXTERNAL), [
                    '--delivery-registry', 'external', '--delivery-registry-host', EXTERNAL,
                    '--delivery-registry-push-secret', 'delivery-push', '--delivery-registry-egress-cidr', '203.0.113.0/24'])}

    def test_local_accepts_internal_and_external_now_that_the_controller_reads_them(self):
        # Since #1147 (merged with #1148) the controller reads both modes: local
        # passes every option check and goes on to bootstrap its tools.
        class Reached(Exception):
            pass
        with tempfile.TemporaryDirectory() as directory, patch.object(install, 'tools', side_effect=Reached), \
                patch.object(install, 'run', side_effect=AssertionError('no command before the tools')), \
                patch.object(install.project_install, 'compile_installation'):
            for mode, (manifest, options) in self.registry_cases(directory).items():
                with self.subTest(mode=mode), self.assertRaises(Reached):
                    install.main(['local', *self.OPENSHIFT, *SCOPE, '--github-auth', 'gh-cli', '--tekton-ci',
                                  '--project-manifest', str(manifest), '--delivery', *options])
            # external on kind too; internal still requires OpenShift.
            kind = os.path.join(directory, 'kind')
            os.mkdir(kind)
            cases = self.registry_cases(kind)
            manifest, options = cases['external']
            with self.assertRaises(Reached):
                install.main(['local', *SCOPE, '--github-auth', 'gh-cli', '--tekton-ci', '--project-manifest', str(manifest),
                              '--delivery', *options])
            with self.assertRaisesRegex(ValueError, 'requires --platform openshift'):
                install.main(['local', *SCOPE, '--github-auth', 'gh-cli', '--tekton-ci', '--project-manifest',
                              str(cases['internal'][0]), '--delivery', '--delivery-registry', 'internal'])

    def test_internal_preflight_refuses_a_redirecting_registry_read_only(self):
        def config(spec, returncode=0):
            calls = []

            def run(command, **kwargs):
                calls.append([str(c) for c in command])
                return SimpleNamespace(stdout=json.dumps({'spec': spec}) if returncode == 0 else '', returncode=returncode)
            return run, calls
        for spec in ({'storage': {'pvc': {'claim': 'r'}}}, {'storage': {'emptyDir': {}}},
                     {'storage': {'s3': {'bucket': 'b'}}, 'disableRedirect': True}):
            run, calls = config(spec)
            registry.internal_preflight(run, ['kubectl'])
            self.assertEqual(calls, [['kubectl', 'get', 'configs.imageregistry.operator.openshift.io', 'cluster', '-o', 'json']])
        for spec in ({'storage': {'s3': {'bucket': 'b'}}}, {'storage': {'gcs': {}}, 'disableRedirect': False},
                     {'storage': {'azure': {}}}):
            with self.subTest(spec=spec), self.assertRaisesRegex(ValueError, 'disableRedirect'):
                registry.internal_preflight(config(spec)[0], ['kubectl'])
        with self.assertRaisesRegex(ValueError, 'not readable'):
            registry.internal_preflight(config({}, returncode=1)[0], ['kubectl'])
        with self.assertRaisesRegex(ValueError, 'managementState is Removed'):
            registry.internal_preflight(config({'managementState': 'Removed', 'storage': {'emptyDir': {}}})[0], ['kubectl'])
        registry.internal_preflight(config({'managementState': 'Managed', 'storage': {'pvc': {'claim': 'r'}}})[0], ['kubectl'])

    def test_options_are_refused_before_any_tool(self):
        full = ['plan', *SCOPE, '--tekton-ci', '--project-manifest', str(EXAMPLE)]
        with tempfile.TemporaryDirectory() as directory:
            manifest = self.manifest(directory, EXTERNAL)
            ext = ['--delivery-registry', 'external', '--delivery-registry-host', EXTERNAL, '--delivery-registry-push-secret', 'p',
                   '--delivery-registry-egress-cidr', '203.0.113.0/24']
            cases = [
                (full + ['--delivery-registry', 'zot'], 'require --delivery'),
                (full + ['--delivery-registry-push-secret', 'p'], 'require --delivery'),
                (full + ['--delivery', '--delivery-registry', 'internal'], 'requires --platform openshift'),
                (full + ['--delivery', '--delivery-registry', 'external'], 'requires --delivery-registry-host'),
                (full + ['--delivery', '--delivery-registry-host', EXTERNAL], 'require --delivery-registry external'),
                # The manifest must name the selected registry.
                (full + ['--delivery'] + ext, r'pinned delivery registry \(registry.example.net:8443/delivery\)'),
                (['plan', *SCOPE, '--tekton-ci', '--project-manifest', str(manifest), '--delivery'],
                 r'pinned delivery registry \(registry.ai-sdlc-delivery'),
                (['plan', *SCOPE, '--tekton-ci', '--project-manifest', str(self.manifest(directory, EXTERNAL, base='quay.io/x')),
                  '--delivery'] + ext, 'baseImage must be an image of the delivery registry'),
                (full + ['--delivery', '--delivery-registry', 'external', '--delivery-registry-host', 'quay.io/acme',
                         '--delivery-registry-push-secret', 'p', '--delivery-registry-egress-cidr', '203.0.113.0/24',
                         '--delivery-registry-insecure'], 'requires an explicit port'),
            ]
            with patch.object(install, 'tools') as tools, patch.object(install, 'run') as run:
                for argv, message in cases:
                    with self.subTest(argv=argv), self.assertRaisesRegex(ValueError, message):
                        install.main(argv)
                tools.assert_not_called()
                run.assert_not_called()


@unittest.skipIf(helm() is None or yaml is None, 'needs helm (AI_SDLC_TEST_HELM) and PyYAML')
class ChartTests(unittest.TestCase):
    SECTION = {'namespace': NAMESPACE, 'rolloutSeconds': 300, 'smokeSeconds': 120,
               'modules': [{'name': 'rest-villains', 'paths': ['rest-villains/**'], 'deployment': 'rest-villains',
                            'container': 'rest-villains', 'port': 8084, 'smoke': ['/q/health/ready']}]}
    # The registry surfaces of a zot render as of 1bb1cc8c (before
    # registryMode existed); the full documents must not change either
    # (test_explicit_zot_renders_byte_identically).
    ZOT_GOLDEN = {
        'env': [{'name': 'AI_SDLC_DELIVERY_REGISTRY', 'value': 'registry.ai-sdlc-delivery.svc.cluster.local:5000'}],
        'registryAddress': "variables.pipeline != 'ai-sdlc-maven-image' || variables.params.exists(p, p.name == 'registry-address' &&\n"
                           "  string(p.value).matches('^(25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])([.](25[0-5]|2[0-4][0-9]|1[0-9]{2}|"
                           "[1-9]?[0-9])){3}:5000$'))",
        'egress': {'to': [{'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'ai-sdlc-delivery'}},
                           'podSelector': {'matchLabels': {'app.kubernetes.io/component': 'delivery-registry'}}}],
                   'ports': [{'protocol': 'TCP', 'port': 5000}]},
        'prefix': "'registry.ai-sdlc-delivery.svc.cluster.local:5000/'",
        'documents': [('Deployment', 'ai-sdlc-runtime', 'ai-sdlc-delivery-controller'),
                      ('NetworkPolicy', 'ai-sdlc-runtime', 'ai-sdlc-delivery-controller'),
                      ('Role', 'ai-sdlc-ci', 'ai-sdlc-delivery-controller'),
                      ('Role', 'ai-sdlc-production', 'ai-sdlc-delivery-controller'),
                      ('RoleBinding', 'ai-sdlc-ci', 'ai-sdlc-delivery-controller'),
                      ('RoleBinding', 'ai-sdlc-production', 'ai-sdlc-delivery-controller'),
                      ('ServiceAccount', 'ai-sdlc-runtime', 'ai-sdlc-delivery-controller'),
                      ('ValidatingAdmissionPolicy', None, 'ai-sdlc-delivery-controller-deployments'),
                      ('ValidatingAdmissionPolicy', None, 'ai-sdlc-delivery-controller-pipelineruns'),
                      ('ValidatingAdmissionPolicyBinding', None, 'ai-sdlc-delivery-controller-deployments'),
                      ('ValidatingAdmissionPolicyBinding', None, 'ai-sdlc-delivery-controller-pipelineruns')],
    }

    def values(self, delivery, prefix='registry.ai-sdlc-delivery.svc.cluster.local:5000', openshift=False):
        section = dict(self.SECTION, registry=prefix, baseImage=prefix + '/superheroes-jvm-base@' + DIGEST)
        manifest_json = json.dumps({'version': 'ai-sdlc.project/v1', 'repository': 'example/service', 'delivery': section},
                                   separators=(',', ':'))
        import hashlib
        policy = {'repository': 'example/service', 'projectSHA256': hashlib.sha256(manifest_json.encode()).hexdigest(),
                  'environment': NAMESPACE}
        result = {'runtime': {'mode': 'verification'}, 'verifier': {'digest': 'sha256:' + 'a' * 64},
                  'review': {'enabled': True, 'configJSON': '{}'}, 'publication': {'enabled': True},
                  'merge': {'enabled': True, 'configJSON': '{}'}, 'candidate': {'apiServerCIDRs': ['10.96.0.1/32']},
                  'project': {'manifestJSON': manifest_json}, 'authority': {'policyJSON': json.dumps(policy)},
                  'delivery': dict({'enabled': True, 'digest': DIGEST}, **delivery)}
        if openshift:
            result['openshift'] = {'enabled': True}
        return result

    def render(self, values):
        with tempfile.NamedTemporaryFile('w', suffix='.json') as file:
            json.dump(values, file)
            file.flush()
            return subprocess.run([helm(), 'template', 'ai-sdlc', str(CHART), '--namespace', 'ai-sdlc-runtime', '-f', str(LOCAL),
                                   '-f', file.name], capture_output=True, text=True)

    def documents(self, values):
        rendered = self.render(values)
        self.assertEqual(rendered.returncode, 0, rendered.stderr)
        return [d for d in yaml.safe_load_all(rendered.stdout) if d]

    def surfaces(self, docs):
        delivery = [d for d in docs if 'delivery' in d['metadata']['name']]
        controller = next(d for d in delivery if d['kind'] == 'Deployment')['spec']['template']['spec']['containers'][0]
        pipelineruns = next(d for d in delivery if d['metadata']['name'] == 'ai-sdlc-delivery-controller-pipelineruns'
                            and d['kind'] == 'ValidatingAdmissionPolicy')
        deployments = next(d for d in delivery if d['metadata']['name'] == 'ai-sdlc-delivery-controller-deployments'
                           and d['kind'] == 'ValidatingAdmissionPolicy')
        policy = next(d for d in delivery if d['kind'] == 'NetworkPolicy')
        prefixes = {e['expression'].split('.startsWith(', 1)[1].split(' + ', 1)[0]
                    for e in deployments['spec']['validations'] if '.startsWith(' in e['expression']}
        return {'env': [e for e in controller['env'] if e['name'].startswith('AI_SDLC_DELIVERY_REGISTRY')],
                'registryAddress': next(v['expression'] for v in pipelineruns['spec']['validations'] if 'registry-address' in v['expression']),
                'egress': policy['spec']['egress'][-2],
                'prefix': prefixes.pop() if len(prefixes) == 1 else prefixes,
                'documents': sorted((d['kind'], d['metadata'].get('namespace'), d['metadata']['name']) for d in delivery)}

    def test_explicit_zot_renders_byte_identically(self):
        for openshift in (False, True):
            default = self.render(self.values({}, openshift=openshift))
            self.assertEqual(default.returncode, 0, default.stderr)
            for explicit in ({'registryMode': 'zot'}, {'registryMode': 'zot', 'registryPushSecret': '', 'registryInsecure': False,
                                                       'registryEgressCIDRs': []}):
                with self.subTest(openshift=openshift, explicit=explicit):
                    rendered = self.render(self.values(explicit, openshift=openshift))
                    self.assertEqual(rendered.returncode, 0, rendered.stderr)
                    self.assertEqual(rendered.stdout, default.stdout)
        self.assertEqual(self.surfaces(self.documents(self.values({}))), self.ZOT_GOLDEN)

    def test_internal_renders_its_rolebindings_references_and_egress(self):
        selection = internal()
        docs = self.documents(self.values(registry.chart_values(selection), prefix=INTERNAL, openshift=True))
        surfaces = self.surfaces(docs)
        self.assertEqual(surfaces['prefix'], "'" + INTERNAL + "/'")
        self.assertEqual(surfaces['env'], [{'name': 'AI_SDLC_DELIVERY_REGISTRY', 'value': INTERNAL},
                                           {'name': 'AI_SDLC_DELIVERY_REGISTRY_MODE', 'value': 'internal'}])
        self.assertTrue(surfaces['registryAddress'].endswith('p.value == "image-registry.openshift-image-registry.svc:5000")'))
        self.assertEqual(surfaces['egress'], {
            'to': [{'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'openshift-image-registry'}},
                    'podSelector': {'matchLabels': {'docker-registry': 'default'}}}],
            'ports': [{'protocol': 'TCP', 'port': 5000}]})
        # The controller verifies the registry against the namespace's service CA
        # bundle (#1147) and holds no Secret: it reads with its projected token.
        pod = next(d for d in docs if d['kind'] == 'Deployment' and d['metadata']['name'] == 'ai-sdlc-delivery-controller')['spec']['template']['spec']
        self.assertIn({'name': 'registry-ca', 'configMap': {'name': registry.OPENSHIFT_SERVICE_CA_CONFIGMAP,
                       'items': [{'key': registry.OPENSHIFT_SERVICE_CA_KEY, 'path': 'ca.crt', 'mode': 0o444}]}}, pod['volumes'])
        self.assertIn({'name': 'registry-ca', 'mountPath': registry.REGISTRY_CA_DIR, 'readOnly': True},
                      pod['containers'][0]['volumeMounts'])
        self.assertFalse([v for v in pod['volumes'] if 'secret' in v])
        bindings = [d for d in docs if d['kind'] == 'RoleBinding' and 'image' in d['metadata']['name']]
        pusher = [d for d in docs if (d['kind'], d['metadata']['name']) in (
            ('ServiceAccount', 'ai-sdlc-delivery-pusher'), ('Secret', 'ai-sdlc-delivery-pusher-token'))]
        for doc in bindings + pusher:
            doc['metadata'].pop('labels')
        self.assertEqual(bindings, registry.role_bindings(selection, NAMESPACE))
        self.assertEqual(pusher, registry.push_identity(selection))
        added = sorted(set(map(tuple, surfaces['documents'])) - set(map(tuple, self.ZOT_GOLDEN['documents'])))
        self.assertEqual(added, [('RoleBinding', NAMESPACE, 'ai-sdlc-delivery-image-builder'),
                                 ('RoleBinding', NAMESPACE, 'ai-sdlc-delivery-image-puller'),
                                 ('Secret', 'ai-sdlc-ci', 'ai-sdlc-delivery-pusher-token'),
                                 ('ServiceAccount', 'ai-sdlc-ci', 'ai-sdlc-delivery-pusher')])
        # No rendered binding grants the CI runner (or all of ai-sdlc-ci) anything in production.
        for binding in (d for d in docs if d['kind'] in ('RoleBinding', 'ClusterRoleBinding')):
            subjects = json.dumps(binding.get('subjects', []))
            if binding['metadata'].get('namespace') == NAMESPACE or binding['kind'] == 'ClusterRoleBinding':
                self.assertNotIn('ai-sdlc-ci-runner', subjects)
                self.assertNotIn('system:serviceaccounts:ai-sdlc-ci', subjects)
        self.assertFalse([d for d in docs if d['kind'] == 'ClusterRoleBinding' and 'delivery' in d['metadata']['name']])
        # The only rendered Secret is the pusher's token request: no data, no
        # stringData, and no immutable flag (the controller must fill it).
        secrets = [d for d in docs if d['kind'] == 'Secret']
        self.assertEqual([(d['metadata']['name'], sorted(d)) for d in secrets],
                         [('ai-sdlc-delivery-pusher-token', ['apiVersion', 'kind', 'metadata', 'type'])])

    def test_external_references_the_secret_name_without_reading_it(self):
        selection = external()
        docs = self.documents(self.values(registry.chart_values(selection), prefix=EXTERNAL))
        surfaces = self.surfaces(docs)
        self.assertEqual(surfaces['prefix'], "'" + EXTERNAL + "/'")
        self.assertTrue(surfaces['registryAddress'].endswith('p.value == "registry.example.net:8443")'))
        self.assertEqual(surfaces['egress'], {'to': [{'ipBlock': {'cidr': '203.0.113.0/24'}}], 'ports': [{'protocol': 'TCP', 'port': 8443}]})
        self.assertEqual(surfaces['documents'], self.ZOT_GOLDEN['documents'])
        # The controller holds no push credential in any mode.
        pod = next(d for d in docs if d['kind'] == 'Deployment' and d['metadata']['name'] == 'ai-sdlc-delivery-controller')
        self.assertFalse([v for v in pod['spec']['template']['spec']['volumes'] if 'secret' in v])
        self.assertFalse([d for d in docs if d['kind'] == 'Secret' and 'delivery-push' in json.dumps(d)])
        insecure = self.surfaces(self.documents(self.values(registry.chart_values(external(insecure=True)), prefix=EXTERNAL)))
        self.assertIn({'name': 'AI_SDLC_DELIVERY_REGISTRY_INSECURE', 'value': 'true'}, insecure['env'])

    def test_inconsistent_selections_are_refused(self):
        ext = registry.chart_values(external())
        cases = [
            (self.values({'registryMode': 'internal', 'registry': INTERNAL}, prefix=INTERNAL), 'requires openshift.enabled'),
            (self.values({'registryMode': 'internal', 'registry': INTERNAL[:-1] + 'x'}, prefix=INTERNAL[:-1] + 'x', openshift=True),
             'requires delivery.registry image-registry'),
            (self.values({'registryMode': 'internal', 'registry': INTERNAL, 'registryPushSecret': 'x'}, prefix=INTERNAL, openshift=True),
             'takes no'),
            (self.values({'registryPushSecret': 'x'}), 'require delivery.registryMode external'),
            (self.values({'registryInsecure': True}), 'require delivery.registryMode external'),
            (self.values(dict(ext, registryPushSecret='')), 'requires delivery.registryPushSecret'),
            (self.values(dict(ext, registryEgressCIDRs=[])), 'requires delivery.registryEgressCIDRs'),
            (self.values(dict(ext, registryAddress='10.96.200.50:5000')), 'takes no registryAddress'),
            (self.values(dict(ext, registry='registry.ai-sdlc-delivery.svc.cluster.local:5000/x'),
                         prefix='registry.ai-sdlc-delivery.svc.cluster.local:5000/x'), 'must not name'),
            # The manifest's registry must equal the selection's.
            (self.values(ext), "must equal the pinned delivery.registry"),
            (self.values({'registryMode': 'quay'}), ''),
            # The schema: no /0, no invalid octets or prefixes.
            (self.values(dict(ext, registryEgressCIDRs=['0.0.0.0/0'])), 'registryEgressCIDRs'),
            (self.values(dict(ext, registryEgressCIDRs=['203.0.113.0/33'])), 'registryEgressCIDRs'),
            (self.values(dict(ext, registryEgressCIDRs=['256.0.113.0/24'])), 'registryEgressCIDRs'),
            (self.values(dict(ext, registryEgressCIDRs=['203.0.113.0/0'])), 'registryEgressCIDRs'),
            # Ports, plain HTTP without an explicit port, reserved and numeric hosts.
            (self.values(dict(ext, registry='registry.example.net:70000/d'), prefix='registry.example.net:70000/d'), 'port must be 1 to 65535'),
            (self.values(dict(ext, registry='quay.io/acme', registryInsecure=True), prefix='quay.io/acme'), 'requires an explicit port'),
            (self.values(dict(ext, registry='image-registry.openshift-image-registry.svc.cluster.local:5000/x'),
                         prefix='image-registry.openshift-image-registry.svc.cluster.local:5000/x'), 'must not name'),
            (self.values(dict(ext, registry='registry.ai-sdlc-delivery.svc:5000'), prefix='registry.ai-sdlc-delivery.svc:5000'),
             'must not name'),
            (self.values(dict(ext, registry='localhost:5000'), prefix='localhost:5000'), 'must not name localhost'),
            (self.values(dict(ext, registry='registry.localhost/x'), prefix='registry.localhost/x'), 'must not name localhost'),
            (self.values(dict(ext, registry='10.0.0.256:5000'), prefix='10.0.0.256:5000'), 'IPv4 address in dotted decimal'),
            (self.values(dict(ext, registry='registry.123:5000'), prefix='registry.123:5000'), 'IPv4 address in dotted decimal'),
            (self.values(dict(ext, registry='127.0.0.1:5000'), prefix='127.0.0.1:5000'), 'must be routable'),
            (self.values(dict(ext, registry='169.254.169.254:5000'), prefix='169.254.169.254:5000'), 'must be routable'),
        ]
        for values, message in cases:
            with self.subTest(delivery=values['delivery']):
                refused = self.render(values)
                self.assertNotEqual(refused.returncode, 0)
                self.assertIn(message, refused.stderr)

    def test_base_image_must_lie_in_the_selected_registry(self):
        values = self.values(registry.chart_values(external()), prefix=EXTERNAL)
        manifest = json.loads(values['project']['manifestJSON'])
        manifest['delivery']['baseImage'] = 'quay.io/other/base@' + DIGEST
        manifest_json = json.dumps(manifest, separators=(',', ':'))
        import hashlib
        policy = json.loads(values['authority']['policyJSON'])
        policy['projectSHA256'] = hashlib.sha256(manifest_json.encode()).hexdigest()
        values['project']['manifestJSON'], values['authority']['policyJSON'] = manifest_json, json.dumps(policy)
        refused = self.render(values)
        self.assertNotEqual(refused.returncode, 0)
        self.assertIn('delivery.baseImage must be an image of the selected delivery.registry', refused.stderr)
        self.assertEqual(self.render(self.values(registry.chart_values(external(host='10.20.0.5:5000')), prefix='10.20.0.5:5000')).returncode, 0)


if __name__ == '__main__':
    unittest.main()
