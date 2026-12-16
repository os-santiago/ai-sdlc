"""openshift up's in-cluster check of console.route.oauthCIDRs (#1315) against a mocked cluster."""
import copy
import json
import subprocess
from types import SimpleNamespace
import unittest

import openshift_bridge_egress as bridge
import openshift_console_route_dns as oauth
import openshift_up as up

UID = 'kube-system-uid-1'
HOST = 'oauth-openshift.apps.beta.example.net'
DISCOVERY = {'issuer': 'https://' + HOST, 'authorization_endpoint': 'https://' + HOST + '/oauth/authorize',
             'token_endpoint': 'https://' + HOST + '/oauth/token'}
# getent ahostsv4 prints each address once per socket type.
SPLIT_HORIZON = ('198.51.100.101    STREAM ' + HOST + '\n198.51.100.101    DGRAM  \n198.51.100.101    RAW    \n')
PUBLIC = '203.0.113.10/32'


def completed(stdout='', returncode=0, stderr=''):
    return SimpleNamespace(stdout=stdout, returncode=returncode, stderr=stderr)


class FakeKube:
    """kubectl for the check: the OAuth metadata, namespaces that are ready
    at once, and a resolver pod that finishes in phase and prints output."""

    def __init__(self, discovery=DISCOVERY, output=SPLIT_HORIZON, phase='Succeeded', discovery_error=None,
                 logs_error=False):
        self.discovery, self.output, self.phase = discovery, output, phase
        self.discovery_error, self.logs_error = discovery_error, logs_error
        self.namespaces = {'ai-sdlc-netcheck': {'metadata': {'name': 'ai-sdlc-netcheck', 'annotations': {
            bridge.UID_RANGE_ANNOTATION: '1000/10000'}}}}
        self.pods, self.created, self.deleted, self.calls = {}, [], [], []
        self.now = 0.0

    def clock(self):
        return self.now

    def sleep(self, seconds):
        self.now += seconds

    def __call__(self, command, input=None, capture_output=False, check=True, timeout=None):
        argv = [str(a) for a in command]
        self.calls.append(argv)
        verb, rest = argv[7], argv[8:]
        assert 'secret' not in ' '.join(rest).lower(), 'never a Secret'
        if verb == 'get' and rest[0] == '--raw':
            assert rest[1] == oauth.DISCOVERY, rest
            if self.discovery_error:
                return completed(returncode=1, stderr=self.discovery_error)
            return completed(json.dumps(self.discovery))
        if verb == 'get':
            resource = rest[0]
            name = rest[1] if len(rest) > 1 and not rest[1].startswith('-') else None
            if resource == 'namespace':
                item = self.namespaces.get(name)
                return completed(json.dumps(item) if item else '')
            if resource == 'namespaces':
                return completed(json.dumps({'items': list(self.namespaces.values())}))
            if resource == 'serviceaccount':
                return completed(json.dumps({'metadata': {'name': name}}))
            if resource == 'pods':
                pod = self.pods.get(name)
                return completed(json.dumps(dict(pod, status={'phase': self.phase})) if pod else '')
            raise AssertionError(argv)
        if verb == 'create':
            item = json.loads(input)
            self.created.append(item)
            if item['kind'] == 'Namespace':
                item['metadata'].setdefault('annotations', {})[bridge.UID_RANGE_ANNOTATION] = '1000/10000'
                self.namespaces[item['metadata']['name']] = item
            else:
                self.pods[item['metadata']['name']] = item
            return completed()
        if verb == 'delete':
            if rest[0] == 'namespace' and getattr(self, 'fail_namespace_delete', False):
                # As install.run with check: Cluster.delete raises on failure.
                raise subprocess.CalledProcessError(1, argv, stderr='Error from server (Forbidden): forbidden')
            self.deleted.append(tuple(rest[:2]))
            (self.namespaces if rest[0] == 'namespace' else self.pods).pop(rest[1], None)
            return completed()
        if verb == 'logs':
            if self.logs_error:
                return completed(returncode=1, stderr='error: container not found')
            assert rest[2] in self.pods, rest
            return completed(self.output)
        raise AssertionError(argv)


def config(cidrs=(PUBLIC,), mode='serviceaccount'):
    return {'cluster': 'ai-sdlc-beta', 'kubeconfig': 'kubeconfig', 'context': 'admin',
            'installerIdentity': {'mode': mode},
            'console': {'route': {'group': 'ai-sdlc-console', 'proxyImage': 'registry.example/p@sha256:' + 'a' * 64,
                                  'oauthCIDRs': list(cidrs)}}}


class Base(unittest.TestCase):
    def run_check(self, kube=None, cidrs=(PUBLIC,), mode='serviceaccount'):
        kube = kube or FakeKube()
        settings = config(cidrs, mode)
        before = copy.deepcopy(settings)
        cluster = up.Cluster(settings, {'kubectl': 'kubectl', 'helm': 'helm'}, runner=kube, sleep=kube.sleep,
                             clock=kube.clock)
        report = oauth.check(cluster, settings, UID, mode == 'serviceaccount')
        self.assertEqual(settings, before, 'the check never changes the configured networks')
        self.assertEqual(kube.pods, {}, 'the resolver pod is always deleted')
        return report, kube


class CheckTests(Base):
    def test_split_horizon_vip_outside_the_networks_is_a_warning_with_the_address_to_add(self):
        report, kube = self.run_check()
        self.assertEqual(report['warning'], oauth.UNCOVERED)
        self.assertEqual(report['host'], HOST)
        self.assertEqual(report['resolvedInCluster'], ['198.51.100.101'])
        self.assertEqual(report['uncovered'], ['198.51.100.101'])
        self.assertIn('"198.51.100.101/32"', report['remedy'])
        self.assertIn('504', report['detail'])
        self.assertIn(oauth.DOCS, report['remedy'])
        self.assertIn('198.51.100.101', oauth.warning_line(report))
        # One pod in the prepared network probe namespace; no namespace created.
        pods = [i for i in kube.created if i['kind'] == 'Pod']
        self.assertEqual(len(pods), 1)
        self.assertEqual([i for i in kube.created if i['kind'] == 'Namespace'], [])
        self.assertEqual(pods[0]['metadata']['namespace'], 'ai-sdlc-netcheck')
        self.assertEqual(kube.deleted, [('pod', pods[0]['metadata']['name'])])

    def test_the_resolver_pod_is_restricted_v2_compatible_and_holds_no_credential(self):
        _, kube = self.run_check()
        pod = next(i for i in kube.created if i['kind'] == 'Pod')
        spec, container = pod['spec'], pod['spec']['containers'][0]
        self.assertEqual(container['command'], ['getent', 'ahostsv4', HOST])
        self.assertEqual(container['image'], bridge.PROBE_IMAGE)
        self.assertEqual(pod['metadata']['annotations'][bridge.REQUIRED_SCC_ANNOTATION], 'restricted-v2')
        self.assertFalse(spec['automountServiceAccountToken'])
        self.assertFalse(spec['enableServiceLinks'])
        self.assertEqual(spec['restartPolicy'], 'Never')
        self.assertEqual(spec['activeDeadlineSeconds'], oauth.RESOLVE_SECONDS)
        self.assertEqual(spec['securityContext'], {'runAsNonRoot': True, 'seccompProfile': {'type': 'RuntimeDefault'}})
        self.assertEqual(container['securityContext'], {'allowPrivilegeEscalation': False, 'readOnlyRootFilesystem': True,
                                                        'runAsNonRoot': True, 'capabilities': {'drop': ['ALL']}})
        self.assertNotIn('runAsUser', json.dumps(pod))
        self.assertNotIn('env', container)
        self.assertNotIn('volumes', spec)

    def test_covered_addresses_pass_without_a_warning(self):
        for cidrs in ((PUBLIC, '198.51.100.101/32'), ('198.51.0.0/16',)):
            with self.subTest(cidrs=cidrs):
                report, _ = self.run_check(cidrs=cidrs)
                self.assertNotIn('warning', report)
                self.assertTrue(report['checked'])
                self.assertEqual(report['resolvedInCluster'], ['198.51.100.101'])

    def test_every_uncovered_address_of_several_is_named(self):
        kube = FakeKube(output='203.0.113.10 STREAM h\n198.51.100.102 STREAM\n198.51.100.101 STREAM\n')
        report, _ = self.run_check(kube)
        self.assertEqual(report['resolvedInCluster'], ['198.51.100.101', '198.51.100.102', '203.0.113.10'])
        self.assertEqual(report['uncovered'], ['198.51.100.101', '198.51.100.102'])
        self.assertIn('"198.51.100.101/32", "198.51.100.102/32"', report['remedy'])

    def test_kubeconfig_mode_uses_a_temporary_owned_probe_namespace_and_deletes_it(self):
        report, kube = self.run_check(mode='kubeconfig')
        self.assertEqual(report['warning'], oauth.UNCOVERED)
        namespaces = [i for i in kube.created if i['kind'] == 'Namespace']
        self.assertEqual(len(namespaces), 1)
        name = namespaces[0]['metadata']['name']
        self.assertTrue(name.startswith(bridge.NAMESPACE + '-'))
        # Labelled and owned like the bridge probe's, so the stale cleanup and down remove a leftover.
        self.assertEqual(namespaces[0]['metadata']['labels'][bridge.PROBE_LABEL], 'true')
        self.assertTrue(up.is_up_owned(namespaces[0], UID, 'ai-sdlc-beta'))
        pod = next(i for i in kube.created if i['kind'] == 'Pod')
        self.assertEqual(pod['metadata']['namespace'], name)
        self.assertEqual(kube.deleted[-1], ('namespace', name))
        self.assertNotIn(name, kube.namespaces)


    def test_an_address_literal_token_endpoint_is_compared_without_a_pod(self):
        kube = FakeKube(discovery={'token_endpoint': 'https://10.0.0.1:6443/oauth/token'})
        report, _ = self.run_check(kube)
        self.assertEqual(report['resolvedInCluster'], ['10.0.0.1'])
        self.assertEqual(report['warning'], oauth.UNCOVERED)
        self.assertEqual(kube.created, [])


    def test_kubeconfig_mode_deletes_its_namespace_when_the_check_fails(self):
        kube = FakeKube(phase='Failed')
        report, _ = self.run_check(kube, mode='kubeconfig')
        self.assertEqual(report['warning'], oauth.UNCHECKED)
        name = next(i for i in kube.created if i['kind'] == 'Namespace')['metadata']['name']
        self.assertIn(('namespace', name), kube.deleted)
        self.assertNotIn(name, kube.namespaces)
        # A failed namespace deletion never hides the check's own result.
        kube = FakeKube(phase='Failed')
        kube.fail_namespace_delete = True
        report, _ = self.run_check(kube, mode='kubeconfig')
        self.assertEqual(report['warning'], oauth.UNCHECKED)
        self.assertRegex(report['detail'], 'found no IPv4 address')

    def test_kubeconfig_mode_removes_stale_probe_namespaces_first(self):
        now = bridge.datetime.datetime.now(bridge.datetime.timezone.utc)
        kube = FakeKube()
        for suffix, hours in (('stale', bridge.STALE_SECONDS / 3600 + 1), ('recent', 1)):
            item = bridge.namespace_object(bridge.NAMESPACE + '-' + suffix, UID, 'ai-sdlc-beta')
            item['metadata']['creationTimestamp'] = (now - bridge.datetime.timedelta(hours=hours)).strftime(
                '%Y-%m-%dT%H:%M:%SZ')
            kube.namespaces[item['metadata']['name']] = item
        self.run_check(kube, mode='kubeconfig')
        self.assertIn(('namespace', bridge.NAMESPACE + '-stale'), kube.deleted)
        self.assertNotIn(('namespace', bridge.NAMESPACE + '-recent'), kube.deleted)
        self.assertIn(bridge.NAMESPACE + '-recent', kube.namespaces)
        # The prepared namespace (serviceaccount mode) never sweeps.
        kube = FakeKube()
        kube.namespaces[bridge.NAMESPACE + '-stale'] = dict(item, metadata=dict(
            item['metadata'], name=bridge.NAMESPACE + '-stale', creationTimestamp='2000-01-01T00:00:00Z'))
        self.run_check(kube)
        self.assertNotIn(('namespace', bridge.NAMESPACE + '-stale'), kube.deleted)


class UncheckedTests(Base):
    def assert_unchecked(self, kube, reason):
        report, _ = self.run_check(kube)
        self.assertEqual(report['warning'], oauth.UNCHECKED)
        self.assertFalse(report['checked'])
        self.assertRegex(report['detail'], reason)
        self.assertIn('getent ahostsv4', report['remedy'])
        self.assertIn('required-scc=restricted-v2', report['remedy'])
        return report

    def test_unreadable_oauth_metadata(self):
        report = self.assert_unchecked(FakeKube(discovery_error='Error from server (Forbidden): forbidden'),
                                       'cannot read /.well-known/oauth-authorization-server.*Forbidden')
        self.assertIn('OAUTH_HOST', report['remedy'])

    def test_metadata_without_an_https_dns_token_endpoint(self):
        for document in ({}, {'token_endpoint': 'http://' + HOST + '/oauth/token'},
                         {'token_endpoint': 'https://Bad_Host/oauth/token'}, {'token_endpoint': 7}, ['x']):
            with self.subTest(document=document):
                self.assert_unchecked(FakeKube(discovery=document), 'advertises no https token URL')

    def test_the_host_is_bounded_to_253_characters(self):
        def host(length):
            labels, left = [], length - len('.example')
            while left > 0:
                size = min(63, left - (1 if labels else 0))
                labels.append('a' * size)
                left -= size + (1 if len(labels) > 1 else 0)
            name = '.'.join(labels) + '.example'
            self.assertEqual(len(name), length)
            return name
        report, _ = self.run_check(FakeKube(discovery={'token_endpoint': 'https://' + host(253) + '/oauth/token'}))
        self.assertTrue(report['checked'])
        self.assertEqual(report['host'], host(253))
        self.assert_unchecked(FakeKube(discovery={'token_endpoint': 'https://' + host(254) + '/oauth/token'}),
                              'advertises no https token URL')

    def test_a_name_without_an_ipv4_address_inside_the_cluster(self):
        report = self.assert_unchecked(FakeKube(phase='Failed'), 'found no IPv4 address for ' + HOST)
        self.assertEqual(report['host'], HOST)

    def test_a_pod_that_never_finishes_is_bounded_and_deleted(self):
        kube = FakeKube(phase='Pending')
        self.assert_unchecked(kube, 'did not finish within %d s' % oauth.RESOLVE_SECONDS)
        self.assertLessEqual(kube.now, oauth.RESOLVE_SECONDS + oauth.POLL_SECONDS)

    def test_more_addresses_than_the_cap_are_unchecked_never_a_partial_coverage(self):
        # The dropped tail would be outside the networks: a truncated list
        # would have declared coverage.
        covered_head = ''.join('203.0.113.%d STREAM\n' % n for n in range(1, oauth.MAX_ADDRESSES + 1))
        report = self.assert_unchecked(FakeKube(output=covered_head + '198.51.100.250 STREAM\n'),
                                       'resolves to %d IPv4 addresses inside the cluster, more than the %d'
                                       % (oauth.MAX_ADDRESSES + 1, oauth.MAX_ADDRESSES))
        self.assertNotIn('resolvedInCluster', report)
        report, _ = self.run_check(FakeKube(output=covered_head), cidrs=('203.0.113.0/24',))
        self.assertTrue(report['checked'])
        self.assertEqual(len(report['resolvedInCluster']), oauth.MAX_ADDRESSES)
        self.assertNotIn('warning', report)

    def test_the_manual_command_targets_the_checked_cluster_by_path_and_context(self):
        report = self.assert_unchecked(FakeKube(phase='Failed'), 'found no IPv4 address')
        self.assertIn('oc --kubeconfig=kubeconfig --context=admin run oauth-resolve', report['remedy'])
        command = oauth.manual_check(HOST, '/home/op/my configs/k.yaml', "ctx'1")
        self.assertIn("oc --kubeconfig='/home/op/my configs/k.yaml' --context='ctx'\"'\"'1' run", command)
        self.assertIn('getent ahostsv4 ' + HOST, command)
        self.assertIn('getent ahostsv4 OAUTH_HOST', oauth.manual_check(None))
        self.assertNotIn('--kubeconfig', oauth.manual_check(None))

    def test_empty_or_unreadable_output(self):
        self.assert_unchecked(FakeKube(output='getent: nothing\n'), 'printed no IPv4 address')
        self.assert_unchecked(FakeKube(logs_error=True), 'cannot read the resolver pod log')


class DocsTests(unittest.TestCase):
    def test_the_documented_manual_command_uses_the_pinned_image(self):
        text = (up.install.ROOT / 'docs/operations/openshift.md').read_text()
        section = text[text.index('### OAuth host addresses'):text.index('### Verification state')]
        self.assertIn('--image=' + bridge.PROBE_IMAGE, section)
        self.assertNotRegex(section, r'ubi-minimal(?!@sha256:)')
        self.assertIn('--image=' + bridge.PROBE_IMAGE, oauth.manual_check('h'))


class ParseTests(unittest.TestCase):
    def test_parse_keeps_distinct_ipv4_addresses_sorted(self):
        self.assertEqual(oauth.parse_addresses('10.0.0.2 STREAM a\n10.0.0.10 DGRAM\n\n::1 STREAM\nnot-an-ip x\n'
                                               '10.0.0.2 RAW\n999.1.1.1 STREAM\n'), ['10.0.0.2', '10.0.0.10'])
        self.assertEqual(oauth.parse_addresses(None), [])
        many = ''.join('10.0.1.%d STREAM\n' % n for n in range(40))
        self.assertEqual(len(oauth.parse_addresses(many)), 40, 'every address is kept for the comparison')


if __name__ == '__main__':
    unittest.main()
