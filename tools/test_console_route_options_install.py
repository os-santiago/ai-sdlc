"""The flow console Route options of the installer (#1155, docs/operations/openshift.md#flow-console-route)."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import unittest
from types import SimpleNamespace
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parent))
import console_route_options as options  # noqa: E402
import install as installer  # noqa: E402

ROOT = Path(__file__).resolve().parents[1]
LOCK = str(ROOT / 'runtime/k8s/deploy/local/images.lock.json')
IMAGE = 'registry.redhat.io/openshift4/ose-oauth-proxy@sha256:' + 'a' * 64
OPENSHIFT = ['--platform', 'openshift', '--kubeconfig', 'k', '--context', 'admin', '--images', LOCK]
ROUTE = ['--flow-console', '--console-route', '--console-route-group', 'ai-sdlc-console',
         '--console-route-proxy-image', IMAGE, '--console-route-oauth-cidr', '203.0.113.10/32']
HELM = os.environ.get('AI_SDLC_TEST_HELM', 'helm')


def args(**kw):
    base = dict({'command': 'plan', 'platform': 'openshift', 'flow_console': True}, **{name: None for name in options.OPTIONS})
    base.update(console_route=True, console_route_group='ai-sdlc-console', console_route_proxy_image=IMAGE,
                console_route_oauth_cidr=['203.0.113.10/32'])
    base.update(kw)
    return SimpleNamespace(**base)


class OptionTests(unittest.TestCase):
    def test_without_options_nothing_changes(self):
        empty = SimpleNamespace(command='local', platform='kind', flow_console=False, **{n: None for n in options.OPTIONS})
        self.assertIsNone(options.validate(empty, ROOT))
        self.assertEqual(options.chart_values(None), {})
        self.assertEqual(options.report(None), {})

    def test_values_follow_the_chart_schema(self):
        route = options.validate(args(console_route_cookie_secret='proxy-cookie', console_route_host='console.apps.example.net',
                                      console_route_api_cidr=['10.0.0.10/32', '10.0.0.11/32'],
                                      console_route_cookie_expire_hours=12), ROOT)
        self.assertEqual(route, {'enabled': True, 'group': 'ai-sdlc-console', 'proxyImage': IMAGE,
                                 'cookieSecret': 'proxy-cookie', 'host': 'console.apps.example.net',
                                 'oauthCIDRs': ['203.0.113.10/32'], 'apiServerCIDRs': ['10.0.0.10/32', '10.0.0.11/32'],
                                 'cookieExpireHours': 12})
        minimal = options.validate(args(), ROOT)
        self.assertEqual(options.chart_values(minimal, ['192.0.2.1/32'])['route']['apiServerCIDRs'], ['192.0.2.1/32'])
        self.assertNotIn('apiServerCIDRs', options.chart_values(minimal)['route'])
        # An explicit list is never replaced by the read addresses.
        self.assertEqual(options.chart_values(route, ['192.0.2.1/32'])['route']['apiServerCIDRs'], ['10.0.0.10/32', '10.0.0.11/32'])
        self.assertIn('(name only)', options.report(minimal)['consoleRoute']['cookieSecret'])

    def test_refusals(self):
        cases = {
            'kind': args(platform='kind'), 'konflux': args(platform='konflux'), 'status': args(command='status'),
            'no console': args(flow_console=False), 'no group': args(console_route_group=None),
            'no image': args(console_route_proxy_image=None), 'no oauth': args(console_route_oauth_cidr=None),
            'tag only': args(console_route_proxy_image='registry.redhat.io/openshift4/ose-oauth-proxy:v4.4'),
            'short digest': args(console_route_proxy_image='registry.example/oauth-proxy@sha256:abc'),
            'bad group': args(console_route_group='-group'), 'bad secret': args(console_route_cookie_secret='Bad_Secret'),
            'bad host': args(console_route_host='Console.Example'), 'any network': args(console_route_oauth_cidr=['0.0.0.0/0']),
            'not a network': args(console_route_api_cidr=['10.0.0.300/32']), 'duplicate': args(console_route_oauth_cidr=['203.0.113.10/32'] * 2),
            'too many': args(console_route_api_cidr=['10.0.0.%d/32' % i for i in range(9)]),
            'hours low': args(console_route_cookie_expire_hours=0), 'hours high': args(console_route_cookie_expire_hours=25),
            'without the switch': args(console_route=None),
        }
        for name, case in cases.items():
            with self.subTest(name), self.assertRaises(ValueError):
                options.validate(case, ROOT)


class LocalApiCidrTests(unittest.TestCase):
    """./install.sh local: which API networks the proxy egress gets."""

    def read(self):
        self.reads += 1
        return ['172.30.0.1/32', '10.0.0.10/32']

    def setUp(self):
        self.reads = 0

    def test_candidate_api_cidrs_win_without_a_read(self):
        values = options.local_values(options.validate(args(), ROOT), {'candidate': {'apiServerCIDRs': ['10.0.0.5/32']}},
                                      self.read)
        self.assertNotIn('apiServerCIDRs', values['route'])  # the chart falls back to candidate.apiServerCIDRs
        self.assertEqual(self.reads, 0)

    def test_an_explicit_list_is_kept_without_a_read(self):
        route = options.validate(args(console_route_api_cidr=['10.0.0.11/32']), ROOT)
        for public in ({}, {'candidate': {'apiServerCIDRs': ['10.0.0.5/32']}}):
            self.assertEqual(options.local_values(route, public, self.read)['route']['apiServerCIDRs'], ['10.0.0.11/32'])
        self.assertEqual(self.reads, 0)

    def test_otherwise_the_endpoints_are_read(self):
        for public in ({}, {'candidate': {}}, {'candidate': {'apiServerCIDRs': []}}):
            values = options.local_values(options.validate(args(), ROOT), public, self.read)
            self.assertEqual(values['route']['apiServerCIDRs'], ['172.30.0.1/32', '10.0.0.10/32'])
        self.assertEqual(self.reads, 3)
        self.assertEqual(options.local_values(None, {}, self.read), {})

    def test_the_preview_placeholder_never_reaches_local_values(self):
        route = options.validate(args(), ROOT)
        for public in ({}, {'candidate': {'apiServerCIDRs': ['10.0.0.5/32']}}):
            self.assertNotIn(options.PREVIEW_API_CIDR, json.dumps(options.local_values(route, public, self.read)))
        # In the installer, the placeholder is used only by the plan preview,
        # and local takes its route values from local_values.
        source = (ROOT / 'tools/install.py').read_text()
        preview_end = source.index('json.dump(generated_values(args.platform, preview_values), preview)')
        self.assertEqual(source.find('PREVIEW_API_CIDR', preview_end), -1)
        self.assertIn("public_values['console'].update(console_route_options.local_values(", source[preview_end:])


def completed(stdout=''):
    return subprocess.CompletedProcess([], 0, stdout, '')


class InstallerRouteTests(unittest.TestCase):
    def plan(self, extra, real_helm=False):
        rendered = []
        self.manifests = ''

        def run(command, **kwargs):
            files = [str(command[i + 1]) for i, arg in enumerate(command) if arg == '-f']
            rendered.append(json.loads(Path(files[-1]).read_text()))
            if real_helm:
                result = subprocess.run([str(c) for c in command], check=True, capture_output=True, text=True)
                self.manifests += result.stdout
                return result
            return completed()
        with patch.object(installer, 'tools', return_value={'helm': HELM}), patch.object(installer, 'run', side_effect=run), \
                patch('sys.stdout') as out, patch('sys.stderr'):
            self.assertEqual(installer.main(['plan', *extra]), 0)
        return rendered[-1], json.loads(''.join(c.args[0] for c in out.write.call_args_list))

    def test_plan_without_the_route_is_unchanged(self):
        values, plan = self.plan([*OPENSHIFT, '--flow-console'])
        self.assertNotIn('route', values['console'])
        self.assertNotIn('consoleRoute', plan)

    def test_plan_renders_the_route_values_with_a_preview_api_placeholder(self):
        values, plan = self.plan([*OPENSHIFT, *ROUTE, '--console-route-cookie-expire-hours', '4'])
        self.assertEqual(values['console']['route'], {'enabled': True, 'group': 'ai-sdlc-console', 'proxyImage': IMAGE,
                                                      'oauthCIDRs': ['203.0.113.10/32'], 'cookieExpireHours': 4,
                                                      'apiServerCIDRs': [options.PREVIEW_API_CIDR]})
        self.assertEqual(plan['consoleRoute']['group'], 'ai-sdlc-console')
        values, _ = self.plan([*OPENSHIFT, *ROUTE, '--console-route-api-cidr', '10.0.0.10/32'])
        self.assertEqual(values['console']['route']['apiServerCIDRs'], ['10.0.0.10/32'])

    @unittest.skipUnless(shutil.which(HELM), 'needs the pinned helm (AI_SDLC_TEST_HELM)')
    def test_the_chart_accepts_the_rendered_route(self):
        values, _ = self.plan([*OPENSHIFT, *ROUTE, '--console-route-host', 'console.apps.example.net'], real_helm=True)
        self.assertTrue(values['console']['route']['enabled'])
        self.assertIn('kind: Route', self.manifests)
        self.assertIn('host: console.apps.example.net', self.manifests)

    def test_refusals_before_any_tool(self):
        for extra in (['--platform', 'kind', *ROUTE], [*OPENSHIFT, *ROUTE[1:]],
                      [*OPENSHIFT, '--flow-console', '--console-route-group', 'g'],
                      [*OPENSHIFT, *ROUTE, '--console-route-proxy-image', 'oauth-proxy:latest']):
            with self.subTest(extra=extra), patch.object(installer, 'tools') as tools, patch.object(installer, 'run') as run:
                with self.assertRaises(ValueError):
                    installer.main(['plan', *extra])
                tools.assert_not_called()
                run.assert_not_called()


if __name__ == '__main__':
    unittest.main()
