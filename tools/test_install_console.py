"""./install.sh console on OpenShift: the authenticated Route URL instead of a
port-forward, read with the installation's own kubeconfig; kind unchanged.
Stubbed tools only: no cluster is contacted."""
import contextlib
import io
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import install
import install_console


def completed(returncode=0, stdout=''):
    return subprocess.CompletedProcess([], returncode, stdout, '')


def route(host, admitted='True'):
    """kubectl get route -o json: the Route as a router admitted it (or not)."""
    return completed(stdout=json.dumps({'kind': 'Route', 'spec': {'host': host}, 'status': {'ingress': [
        {'host': host, 'routerName': 'default', 'conditions': [{'type': 'Admitted', 'status': admitted}]}]}}))


class OpenShiftConsoleTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        root = Path(self.tmp.name)
        environment = patch.dict(os.environ, {'XDG_STATE_HOME': str(root / 'state'), 'XDG_CONFIG_HOME': str(root / 'config'),
                                              'XDG_CACHE_HOME': str(root / 'cache')})
        environment.start()
        self.addCleanup(environment.stop)
        tools = patch.object(install, 'tools', return_value={'kubectl': '/cache/kubectl'})
        tools.start()
        self.addCleanup(tools.stop)

    def record(self, platform='openshift'):
        state = install.state_dir('beta')
        state.mkdir(parents=True, exist_ok=True)
        (state / 'kubeconfig').write_text('fixture')
        (state / 'installation.json').write_text(json.dumps({'cluster': 'beta', 'platform': platform, 'flowConsoleEnabled': True}))
        if platform == 'openshift':
            (state / 'openshift-ownership.json').write_text(json.dumps({'context': 'admin'}))
        return state

    def main(self, answers, *argv):
        calls = []

        def run(line, **kwargs):
            calls.append(line)
            return answers.pop(0)
        out, err = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err), \
                patch.object(install_console, 'free_port', return_value=18080):
            code = install_console.main(['--cluster', 'beta', *argv], run=run)
        return code, calls, out.getvalue(), err.getvalue()

    def test_openshift_prints_the_route_url_and_starts_no_port_forward(self):
        state = self.record()
        code, calls, out, err = self.main([route('ai-sdlc-flow-console-ai-sdlc-runtime.apps.beta.example')])
        self.assertEqual(code, 0)
        # One read-only call, with the installation's kubeconfig and recorded context.
        self.assertEqual(calls, [['/cache/kubectl', '--kubeconfig', str(state / 'kubeconfig'), '--context', 'admin',
                                  '-n', install.NAMESPACE, 'get', 'route.route.openshift.io', install.CONSOLE_SERVICE,
                                  '--ignore-not-found', '-o', 'json']])
        self.assertEqual(out, 'https://ai-sdlc-flow-console-ai-sdlc-runtime.apps.beta.example/\n')
        self.assertIn('OpenShift login', err)
        self.assertNotIn('port-forward', ' '.join(calls[0]))
        # --print behaves the same: the Route is the access path.
        code, calls, out, _ = self.main([route('console.apps.beta.example')], '--print')
        self.assertEqual((code, out, len(calls)), (0, 'https://console.apps.beta.example/\n', 1))

    def test_openshift_without_a_console_route_keeps_the_port_forward(self):
        state = self.record()
        code, calls, _, err = self.main([completed(stdout=''), completed()])
        self.assertEqual(code, 0)
        self.assertEqual(calls[1], ['/cache/kubectl', '--kubeconfig', str(state / 'kubeconfig'), '--context', 'admin',
                                    '-n', install.NAMESPACE, 'port-forward', '--address', '127.0.0.1',
                                    'svc/' + install.CONSOLE_SERVICE, '18080:8091'])
        self.assertIn('http://127.0.0.1:18080/', err)

    def test_openshift_refuses_an_unreadable_route_or_an_invalid_host(self):
        self.record()
        with self.assertRaisesRegex(ValueError, 'Cannot read the flow console Route'):
            self.main([completed(returncode=1)])
        for host in ('evil.example/path', 'UPPER.example', 'host', 'a..b.example', 'x.example:443', 'h.example\nother'):
            with self.subTest(host=host), self.assertRaisesRegex(ValueError, 'invalid host'):
                self.main([route(host)])
        # A Route no router admitted (for example a host already claimed) is not an access path.
        with self.assertRaisesRegex(ValueError, 'No router has admitted'):
            self.main([route('console.apps.beta.example', admitted='False')])
        with self.assertRaisesRegex(ValueError, 'No router has admitted'):
            self.main([completed(stdout=json.dumps({'kind': 'Route', 'spec': {'host': 'console.apps.beta.example'}}))])
        stale = json.loads(route('console.apps.old.example').stdout)
        stale['spec']['host'] = 'console.apps.beta.example'
        with self.assertRaisesRegex(ValueError, 'No router has admitted'):
            self.main([completed(stdout=json.dumps(stale))])
        with self.assertRaisesRegex(ValueError, 'unreadable'):
            self.main([completed(stdout='not json')])

    def test_kind_never_reads_a_route(self):
        self.record(platform='kind')
        code, calls, out, _ = self.main([], '--print')
        self.assertEqual(code, 0)
        self.assertEqual(calls, [])
        self.assertIn('port-forward', out)
        self.assertIn('http://127.0.0.1:18080/', out)


if __name__ == '__main__':
    unittest.main()
