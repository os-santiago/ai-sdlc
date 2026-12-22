"""The model upstream's opt-in private CA bundle at install (issue #1594):
validation (tools/install_model_upstream_ca.py), the installer's plan, local
and preflight probe, and the OpenShift configuration key.

Every certificate is generated at test time with the openssl CLI; nothing is
read from the host trust store or committed.
"""
import contextlib
import io
import json
import shutil
import ssl
import subprocess
import tempfile
import threading
import unittest
from http.server import ThreadingHTTPServer
from pathlib import Path
from unittest.mock import patch

import candidate_install
import install
import install_doctor
import install_model_bridge
import install_model_probe as probe
import install_model_upstream_ca as ca
import openshift_up as up
import test_openshift_up_install as openshift_tests
import test_model_upstream_runtime_upgrade as switch_tests
import test_release_refresh_runtime_upgrade as refresh_tests
import vulnerability_intake_install as intake
from test_install_model_probe import Stub

HTTPS_UPSTREAM = {'adapter': 'openai', 'url': 'https://models.internal.example/v1/chat/completions',
                  'model': 'team-model', 'cidr': '10.20.30.40/32', 'port': 443, 'seconds': 300,
                  'directAnswers': False, 'callSeconds': 330, 'reviewCallSeconds': 170, 'credentialSecret': ''}
HTTP_UPSTREAM = dict(HTTPS_UPSTREAM, url='http://10.89.0.1:18090/v1/chat/completions', cidr='10.89.0.1/32',
                     port=18090)
CONFIG = '[req]\ndistinguished_name = dn\nprompt = no\n[dn]\nCN = unused\n'


def openssl(*args, check=True):
    return subprocess.run(['openssl', *map(str, args)], check=check, capture_output=True, timeout=60)


class PKI:
    """Test-time certificates in ``root``. ``ca`` and ``other`` are CA roots,
    ``int`` an intermediate CA under ``ca``, ``server`` a 127.0.0.1 server
    certificate issued by ``int`` (``chain.crt`` = server + int), ``leaf`` a
    self-signed CA:FALSE certificate, ``nobc`` a v3 certificate with keyUsage
    keyCertSign but no basicConstraints (OpenSSL alone would count it as a
    CA), ``pathlen`` a CA with a path length, ``cafalse`` an explicit
    CA:FALSE extension and ``v1`` a version 1 certificate."""

    def __init__(self, root):
        self.root = r = Path(root)
        (r / 'openssl.cnf').write_text(CONFIG)
        ca_ext = ('basicConstraints=critical,CA:TRUE', 'keyUsage=critical,keyCertSign,cRLSign')
        self.self_signed('ca', *ca_ext)
        self.self_signed('other', *ca_ext)
        self.self_signed('leaf', 'basicConstraints=critical,CA:FALSE')
        self.self_signed('nobc', 'keyUsage=critical,keyCertSign,cRLSign')
        self.self_signed('pathlen', 'basicConstraints=critical,CA:TRUE,pathlen:1')
        self.self_signed('cafalse', 'basicConstraints=CA:FALSE', 'keyUsage=critical,keyCertSign')
        (r / 'int.ext').write_text('basicConstraints=critical,CA:TRUE,pathlen:0\nkeyUsage=critical,keyCertSign,cRLSign\n')
        (r / 'server.ext').write_text('basicConstraints=critical,CA:FALSE\nkeyUsage=critical,digitalSignature\n'
                                      'extendedKeyUsage=serverAuth\nsubjectAltName=IP:127.0.0.1\n')
        self.issue('int', 'ca', r / 'int.ext')
        self.issue('server', 'int', r / 'server.ext')
        self.issue('v1', 'ca', None)
        (r / 'chain.crt').write_text(self.text('server.crt', 'int.crt'))

    def key(self, name):
        openssl('genpkey', '-algorithm', 'EC', '-pkeyopt', 'ec_paramgen_curve:P-256', '-out', self.root / (name + '.key'))

    def self_signed(self, name, *extensions):
        self.key(name)
        args = ['req', '-config', self.root / 'openssl.cnf', '-x509', '-new', '-key', self.root / (name + '.key'),
                '-days', '2', '-subj', '/CN=test-' + name, '-out', self.root / (name + '.crt')]
        for extension in extensions:
            args += ['-addext', extension]
        openssl(*args)

    def issue(self, name, issuer, ext):
        r = self.root
        self.key(name)
        openssl('req', '-config', r / 'openssl.cnf', '-new', '-key', r / (name + '.key'), '-subj', '/CN=test-' + name,
                '-out', r / (name + '.csr'))
        openssl('x509', '-req', '-in', r / (name + '.csr'), '-CA', r / (issuer + '.crt'), '-CAkey', r / (issuer + '.key'),
                '-CAcreateserial', '-days', '2', *(['-extfile', ext] if ext else []), '-out', r / (name + '.crt'))

    def path(self, name):
        return self.root / name

    def text(self, *names):
        return ''.join((self.root / n).read_text() for n in names)

    def der(self, name):
        return ssl.PEM_cert_to_DER_cert((self.root / name).read_text())


def reference_ca(der, scratch):
    """The reference verdict: OpenSSL parses the DER and prints CA:TRUE."""
    scratch.write_bytes(der)
    result = openssl('x509', '-inform', 'DER', '-in', scratch, '-noout', '-ext', 'basicConstraints', check=False)
    return result.returncode == 0 and b'CA:TRUE' in result.stdout


@unittest.skipUnless(shutil.which('openssl'), 'the openssl CLI generates the test PKI')
class BundleValidationTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.tmp = tempfile.TemporaryDirectory()
        cls.pki = PKI(cls.tmp.name)

    @classmethod
    def tearDownClass(cls):
        cls.tmp.cleanup()

    def refused(self, content, pattern):
        raw = content.encode() if isinstance(content, str) else content
        with self.assertRaisesRegex(ValueError, r'\AInvalid model upstream CA bundle \(--model-upstream-ca-file '
                                    r'\(OpenShift: install\.modelUpstreamCaFile\)\): ' + pattern) as caught:
            ca.parse(raw)
        message = str(caught.exception)
        self.assertIn(ca.GUIDE, message)
        # Never a fragment of the content: no base64 run from any block.
        for line in raw.decode('latin-1').splitlines():
            if len(line) >= 16 and not line.startswith('-----'):
                self.assertNotIn(line[:16], message)

    def test_ca_certificates_are_accepted_and_canonical(self):
        bundle = ca.parse(self.pki.text('ca.crt').encode())
        self.assertEqual(bundle['certificates'], 1)
        self.assertEqual(bundle['pem'], ssl.DER_cert_to_PEM_cert(self.pki.der('ca.crt')))
        several = ca.parse(self.pki.text('ca.crt', 'int.crt', 'pathlen.crt').encode())
        self.assertEqual(several['certificates'], 3)
        # Formatting does not change the digest: CRLF, indentation, trailing
        # spaces and blank lines between blocks.
        text = self.pki.text('ca.crt', 'int.crt', 'pathlen.crt')
        variants = (text.replace('\n', '\r\n'), '\n\n' + text.replace('\n', '  \n') + '\n\n',
                    '\n'.join('  ' + line for line in text.split('\n')))
        for variant in variants:
            self.assertEqual(ca.parse(variant.encode())['sha256'], several['sha256'])
        self.assertEqual(ca.report(several['pem']), {'configMap': 'ai-sdlc-model-upstream-ca',
                                                     'sha256': several['sha256'], 'certificates': 3})

    def test_non_ca_certificates_are_refused(self):
        for name in ('leaf.crt', 'server.crt', 'nobc.crt', 'cafalse.crt', 'v1.crt'):
            with self.subTest(name=name):
                self.refused(self.pki.text(name), r'certificate 1 is not a CA certificate')
        self.refused(self.pki.text('ca.crt', 'server.crt'), r'certificate 2 is not a CA certificate')
        self.refused(self.pki.text('chain.crt'), r'certificate 1 is not a CA certificate')

    def test_private_keys_are_refused(self):
        key = self.pki.text('ca.key')
        rsa = key.replace('BEGIN PRIVATE KEY', 'BEGIN RSA PRIVATE KEY').replace('END PRIVATE KEY', 'END RSA PRIVATE KEY')
        encrypted = key.replace('PRIVATE KEY', 'ENCRYPTED PRIVATE KEY')
        for content in (key, self.pki.text('ca.crt') + key, key + self.pki.text('ca.crt'), rsa, encrypted):
            with self.subTest(content=content[:30]):
                self.refused(content, r'it holds a private key')

    def test_garbage_is_refused(self):
        root = self.pki.text('ca.crt')
        body = root.split('\n')
        cases = (
            ('', r'it holds no certificate'),
            ('\n\n', r'it holds no certificate'),
            ('hello\n', r'line 1 is outside a PEM block'),
            ('# Internal root\n' + root, r'line 1 is outside a PEM block'),
            (root + 'trailing words\n', r'line \d+ is outside a PEM block'),
            (root.replace('CERTIFICATE', 'TRUSTED CERTIFICATE'), r'PEM block 1 is not a CERTIFICATE'),
            ('-----BEGIN X509 CRL-----\nAAAA\n-----END X509 CRL-----\n', r'PEM block 1 is not a CERTIFICATE'),
            (root.replace('-----END CERTIFICATE-----\n', ''), r'PEM block 1 has no END line'),
            (root.replace('\n-----END', '\n\n-----END'), r'PEM block 1 holds a line that is not base64'),
            (root.replace('END CERTIFICATE', 'END X509 CRL'), r'PEM block 1 ends with another label'),
            ('\n'.join(body[:2] + ['not base64!'] + body[2:]), r'PEM block 1 holds a line that is not base64'),
            ('\n'.join(body[:1] + [body[1][:-1]] + body[2:]), r'certificate 1 is not (valid base64|an X\.509)'),
            ('-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n', r'certificate 1 is not an X\.509'),
            (self.pki.der('ca.crt'), r'it is not PEM text'),
            ('café\n'.encode('utf-8'), r'it is not PEM text'),
            (root + '\x00', r'it is not PEM text'),
        )
        for content, pattern in cases:
            with self.subTest(pattern=pattern, content=content[:24]):
                self.refused(content, pattern)

    def test_bounds_and_duplicates(self):
        root = self.pki.text('ca.crt')
        self.refused(root + '\n' * ca.MAX_BUNDLE_BYTES, r'it exceeds 65536 bytes')
        self.refused(root * 2, r'certificate 2 repeats an earlier one')
        # 17 distinct CA certificates: generated only for the count bound.
        many = []
        for n in range(ca.MAX_CERTIFICATES + 1):
            self.pki.self_signed('many%d' % n, 'basicConstraints=critical,CA:TRUE')
            many.append('many%d.crt' % n)
        self.assertEqual(ca.parse(self.pki.text(*many[:ca.MAX_CERTIFICATES]).encode())['certificates'], 16)
        self.refused(self.pki.text(*many), r'it holds more than 16 certificates')

    @staticmethod
    def wide(text, width=128):
        """``text`` re-wrapped at ``width`` base64 columns (accepted input,
        shorter than the canonical 64-column form)."""
        out = []
        for block in text.split('-----END CERTIFICATE-----')[:-1]:
            body = ''.join(block.split('-----BEGIN CERTIFICATE-----')[1].split())
            out.append('-----BEGIN CERTIFICATE-----\n'
                       + '\n'.join(body[i:i + width] for i in range(0, len(body), width))
                       + '\n-----END CERTIFICATE-----\n')
        return ''.join(out)

    def test_the_canonical_form_is_bounded_not_only_the_input(self):
        """128-column input is shorter than its 64-column canonical form:
        the bound the chart and the gateway enforce applies to the canonical
        text, checked inside parse (before any caller's effect)."""
        wide = self.wide(self.pki.text('ca.crt', 'int.crt', 'pathlen.crt')).encode()
        canonical = ca.parse(wide)['pem']
        self.assertGreater(len(canonical), len(wide))
        with patch.object(ca, 'MAX_BUNDLE_BYTES', len(wide)):
            self.refused(wide, r'its canonical PEM form exceeds %d bytes' % len(wide))
        with patch.object(ca, 'MAX_BUNDLE_BYTES', len(canonical)):
            self.assertEqual(ca.parse(wide)['pem'], canonical)

    def test_the_bound_is_the_chart_and_gateway_bound(self):
        root = Path(__file__).resolve().parents[1]
        schema = json.loads((root / 'runtime/k8s/deploy/helm/ai-sdlc-k8s-runtime/values.schema.json').read_text())
        upstream = schema['properties']['modelGateway']['properties']['upstream']['properties']
        self.assertEqual(upstream['caBundle']['maxLength'], ca.MAX_BUNDLE_BYTES)
        gateway = (root / 'runtime/k8s/tools/model_adapters.py').read_text()
        self.assertIn('MAX_CA_BUNDLE_BYTES = %d' % ca.MAX_BUNDLE_BYTES, gateway)
        self.assertIn('MAX_CA_CERTIFICATES = %d' % ca.MAX_CERTIFICATES, gateway)

    def test_an_unreadable_file_names_its_path_only(self):
        missing = Path(self.tmp.name) / 'missing.pem'
        with self.assertRaisesRegex(ValueError, 'not readable: ' + str(missing)):
            ca.read_bundle(missing)
        self.assertEqual(ca.read_bundle(self.pki.path('ca.crt'))['certificates'], 1)

    def test_the_ca_check_agrees_with_openssl_over_mutations(self):
        """Parser rule (AGENTS.md): no false accept against the OpenSSL
        reference over generated DER mutations (bit flips, truncations,
        insertions). A false reject (fail closed, for example a BER-only
        encoding OpenSSL tolerates) is counted, never an accept."""
        scratch = Path(self.tmp.name) / 'mutant.der'
        counts = {'agree': 0, 'false-accept': 0, 'false-reject': 0}
        false_accepts = []
        for name in ('ca.crt', 'leaf.crt', 'nobc.crt', 'pathlen.crt'):
            der = self.pki.der(name)
            mutants = [der]
            for position in range(0, len(der), max(1, len(der) // 60)):
                for mask in (0x01, 0x80, 0xff):
                    mutants.append(der[:position] + bytes([der[position] ^ mask]) + der[position + 1:])
            mutants += [der[:cut] for cut in (1, 2, 4, len(der) // 2, len(der) - 1)]
            mutants += [der + b'\x00', der[:4] + b'\x00' + der[4:]]
            for mutant in mutants:
                pem = ssl.DER_cert_to_PEM_cert(mutant)
                try:
                    ca.parse(pem.encode())
                    ours = True
                except ValueError:
                    ours = False
                expected = reference_ca(mutant, scratch)
                if ours == expected:
                    counts['agree'] += 1
                elif ours:
                    counts['false-accept'] += 1
                    false_accepts.append((name, mutant.hex()[:40]))
                else:
                    counts['false-reject'] += 1
        self.assertEqual(false_accepts, [], counts)
        self.assertGreater(counts['agree'], 500, counts)


@unittest.skipUnless(shutil.which('openssl'), 'the openssl CLI generates the test PKI')
class ProbeTrustTests(unittest.TestCase):
    """The preflight probe uses the bundle as its only trust pool."""

    @classmethod
    def setUpClass(cls):
        cls.tmp = tempfile.TemporaryDirectory()
        cls.pki = PKI(cls.tmp.name)
        cls.server = ThreadingHTTPServer(('127.0.0.1', 0), Stub)
        cls.server.daemon_threads = True
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        context.load_cert_chain(cls.pki.path('chain.crt'), cls.pki.path('server.key'))
        cls.server.socket = context.wrap_socket(cls.server.socket, server_side=True)
        threading.Thread(target=cls.server.serve_forever, daemon=True).start()
        cls.url = 'https://127.0.0.1:%d/v1/chat/completions' % cls.server.server_address[1]

    @classmethod
    def tearDownClass(cls):
        cls.server.shutdown()
        cls.server.server_close()
        cls.tmp.cleanup()

    def setUp(self):
        Stub.seen = []

    def upstream(self, *names):
        upstream = dict(HTTPS_UPSTREAM, url=self.url)
        if names:
            upstream['caBundle'] = ca.parse(self.pki.text(*names).encode())['pem']
        return upstream

    def test_the_declared_ca_makes_the_endpoint_reachable(self):
        self.assertEqual(probe.probe(self.upstream('ca.crt'))['status'], 'reachable')
        self.assertEqual(len(Stub.seen), 2)
        self.assertEqual(probe.probe(self.upstream('int.crt'))['status'], 'reachable')

    def test_without_the_bundle_or_with_another_ca_it_is_tls(self):
        for names in ((), ('other.crt',)):
            with self.subTest(names=names):
                Stub.seen = []
                result = probe.probe(self.upstream(*names))
                self.assertEqual((result['status'], result['errorClass']), ('unavailable', 'tls'))
                self.assertEqual(Stub.seen, [])

    def test_a_tls_failure_with_a_bundle_names_the_bundle(self):
        with self.assertRaisesRegex(ValueError, r'tls; likely cause: the certificate must be valid for the name and '
                                    r'chain to a CA in --model-upstream-ca-file'):
            probe.preflight({'upstream': self.upstream('other.crt')}, None, False, None)
        with self.assertRaisesRegex(ValueError, r'tls; likely cause: .*public CA.*private \(internal\) CA, pass its '
                                    r'CA certificates with --model-upstream-ca-file \(OpenShift: '
                                    r'install\.modelUpstreamCaFile\)'):
            probe.preflight({'upstream': self.upstream()}, None, False, None)

    def test_the_plan_report_names_the_bundle_without_a_request(self):
        report = probe.plan_report({'upstream': self.upstream('ca.crt')}, False)
        self.assertEqual(report['caBundle'], ca.report(self.upstream('ca.crt')['caBundle']))
        self.assertEqual(probe.plan_report({'upstream': self.upstream('ca.crt')}, True)['caBundle'],
                         report['caBundle'])
        self.assertEqual(Stub.seen, [])


@unittest.skipUnless(shutil.which('openssl'), 'the openssl CLI generates the test PKI')
class InstallerTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.tmp = tempfile.TemporaryDirectory()
        cls.pki = PKI(cls.tmp.name)

    @classmethod
    def tearDownClass(cls):
        cls.tmp.cleanup()

    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.dir = Path(directory.name)
        self.upstream = self.dir / 'upstream.json'
        self.upstream.write_text(json.dumps(HTTPS_UPSTREAM))
        self.calls = []
        self.probed = []

    def run_main(self, command, *extra, probe_result=None):
        def run(args, **kwargs):
            self.calls.append([str(a) for a in args])
            return subprocess.CompletedProcess(args, 0, '', '')

        def fake_probe(upstream, credential=None, *args, **kwargs):
            self.probed.append(upstream)
            if probe_result is None:
                raise AssertionError('the plan sends no request')
            return probe_result
        stdout, stderr = io.StringIO(), io.StringIO()
        with patch.object(install, 'tools', return_value={'helm': 'helm', 'kind': 'kind', 'kubectl': 'kubectl'}), \
                patch.object(install, 'run', side_effect=run), \
                patch.object(install.host_resources, 'observe', return_value={'cpus': 16, 'memTotalMiB': 65536,
                                                                              'memAvailableMiB': 60000, 'disk': {}}), \
                patch.object(probe, 'probe', side_effect=fake_probe), \
                patch.object(install_model_bridge, 'address_present', return_value=True), \
                patch.object(install.shutil, 'which', side_effect=lambda name: '/usr/bin/' + name), \
                contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            result = install.main([command, '--profile', 'candidate', '--model-upstream', str(self.upstream), *extra])
        return result, stdout.getvalue(), stderr.getvalue()

    def test_plan_validates_and_reports_the_bundle(self):
        result, stdout, _ = self.run_main('plan', '--model-upstream-ca-file', str(self.pki.path('ca.crt')))
        self.assertEqual(result, 0)
        expected = ca.report(ca.read_bundle(self.pki.path('ca.crt'))['pem'])
        self.assertEqual(json.loads(stdout)['modelUpstream']['caBundle'], expected)
        self.assertEqual(self.probed, [])
        # Without the option the plan output is unchanged.
        _, stdout, _ = self.run_main('plan')
        self.assertNotIn('caBundle', json.loads(stdout)['modelUpstream'])

    def test_local_refuses_an_invalid_bundle_before_any_effect(self):
        for name, pattern in (('leaf.crt', 'is not a CA certificate'), ('ca.key', 'holds a private key')):
            with self.subTest(name=name):
                self.calls.clear()
                with self.assertRaisesRegex(ValueError, pattern):
                    self.run_main('local', '--model-upstream-ca-file', str(self.pki.path(name)),
                                  probe_result={'status': 'reachable'})
                self.assertEqual(self.calls, [])
                self.assertEqual(self.probed, [])

    def test_local_refuses_a_canonical_overflow_at_entry(self):
        wide = self.dir / 'wide.pem'
        wide.write_text(BundleValidationTests.wide(self.pki.text('ca.crt', 'int.crt')))
        with patch.object(ca, 'MAX_BUNDLE_BYTES', len(wide.read_bytes())), \
                self.assertRaisesRegex(ValueError, r'canonical PEM form exceeds'):
            self.run_main('local', '--model-upstream-ca-file', str(wide), probe_result={'status': 'reachable'})
        # Refused while reading the options: no render, probe, cluster or Helm call.
        self.assertEqual((self.calls, self.probed), ([], []))

    def test_an_invalid_bundle_is_refused_before_the_tools_are_acquired(self):
        for command in ('plan', 'local'):
            with self.subTest(command=command), \
                    patch.object(install, 'tools', side_effect=AssertionError('tools acquired')) as tools, \
                    patch.object(install, 'run', side_effect=AssertionError('command run')), \
                    self.assertRaisesRegex(ValueError, 'is not a CA certificate'):
                install.main([command, '--profile', 'candidate', '--model-upstream', str(self.upstream),
                              '--model-upstream-ca-file', str(self.pki.path('leaf.crt'))])
            tools.assert_not_called()

    def test_a_bundle_with_plain_http_is_refused_before_any_effect(self):
        self.upstream.write_text(json.dumps(HTTP_UPSTREAM))
        with self.assertRaisesRegex(ValueError, r'--model-upstream-ca-file requires an https:// model upstream'):
            self.run_main('local', '--model-upstream-ca-file', str(self.pki.path('ca.crt')),
                          probe_result={'status': 'reachable'})
        self.assertEqual((self.calls, self.probed), ([], []))

    def test_local_probes_with_the_bundle_before_any_cluster_effect(self):
        unavailable = {'status': 'unavailable', 'errorClass': 'tls'}
        with self.assertRaisesRegex(ValueError, r'tls; likely cause: [^;]*chain to a CA in --model-upstream-ca-file'):
            self.run_main('local', '--model-upstream-ca-file', str(self.pki.path('ca.crt')), probe_result=unavailable)
        self.assertEqual(len(self.probed), 1)
        self.assertEqual(self.probed[0]['caBundle'], ca.read_bundle(self.pki.path('ca.crt'))['pem'])
        # Only the offline chart render ran: no container runtime, kind or kubectl.
        self.assertEqual({c[0] for c in self.calls}, {'helm'})
        self.assertTrue(all(c[1] == 'template' for c in self.calls))

    def test_the_option_needs_plan_or_local_with_a_model_upstream(self):
        with patch.object(install, 'tools') as tools:
            for argv in (['local', '--profile', 'candidate', '--model-upstream-ca-file', '/x.pem'],
                         ['status', '--model-upstream-ca-file', '/x.pem']):
                with self.subTest(argv=argv), self.assertRaisesRegex(ValueError, '--model-upstream-ca-file requires'):
                    install.main(argv)
            tools.assert_not_called()

    def test_the_chart_values_carry_the_canonical_bundle(self):
        bundle = ca.read_bundle(self.pki.path('ca.crt'))
        execution = {'candidate': {'configJSON': json.dumps({'profile': {'maxSeconds': 900, 'maxSteps': 24,
                                                                         'maxTokens': 4096},
                                                             'model': {'ResponseLimit': 262144}})}}
        candidate_install.apply_model_upstream(execution, self.upstream, ca_bundle=bundle)
        self.assertEqual(execution['modelGateway']['upstream']['caBundle'], bundle['pem'])
        plain = {'candidate': dict(execution['candidate'])}
        candidate_install.apply_model_upstream(plain, self.upstream)
        self.assertNotIn('caBundle', plain['modelGateway']['upstream'])


class DoctorTests(unittest.TestCase):
    """The doctor's host probe never runs with the host's system trust for
    an installation whose upstream trusts a private CA (#1594): recorded in
    installation.json, or declared by any live gateway, in any order."""

    @staticmethod
    def gateway(private_ca, credential=True):
        env = [{'name': 'AI_SDLC_MODEL_ADAPTER', 'value': 'openai'},
               {'name': 'AI_SDLC_MODEL_UPSTREAM_URL', 'value': HTTPS_UPSTREAM['url']},
               {'name': 'AI_SDLC_MODEL_UPSTREAM_MODEL', 'value': 'team-model'},
               {'name': 'AI_SDLC_MODEL_UPSTREAM_SECONDS', 'value': '300'}]
        if credential:
            env.append({'name': 'AI_SDLC_MODEL_UPSTREAM_CREDENTIAL_FILE',
                        'value': '/var/run/ai-sdlc/model-upstream/credential'})
        if private_ca:
            env.append({'name': 'AI_SDLC_MODEL_UPSTREAM_CA_FILE', 'value': '/var/run/ai-sdlc/model-upstream-ca/ca.crt'})
        return {'spec': {'template': {'spec': {'containers': [{'name': 'model-gateway', 'env': env}]}}}}

    def deployments(self, *flags):
        # Sorted names fix the order gateway_configuration sees them in.
        return {'ai-sdlc-%d-gateway' % n: self.gateway(flag) for n, flag in enumerate(flags)}

    RECORD = {'modelUpstreamProbe': {'url': HTTPS_UPSTREAM['url'], 'model': 'team-model'}}
    RECORD_CA = dict(RECORD, modelUpstreamCA={'configMap': 'ai-sdlc-model-upstream-ca', 'sha256': 'a' * 64,
                                              'certificates': 1})

    def run_probe(self, flags, record):
        callbacks = []
        def read(path):
            callbacks.append(('read', str(path)))
            return 'fixture-token'
        def send(target, credential):
            callbacks.append(('probe', target['url'], credential))
            return {'status': 'reachable'}
        configured = install_doctor.gateway_configuration(self.deployments(*flags))
        result = install_doctor.host_probe(configured, Path('/operator/token'), send, read, record)
        return result, callbacks

    def test_any_private_ca_signal_skips_before_any_credential_access(self):
        skipped = {'status': 'skipped', 'reason': 'model-upstream-private-ca'}
        cases = [((True,), self.RECORD), ((True, False), self.RECORD), ((False, True), self.RECORD),
                 ((True, True), self.RECORD),
                 # Drift: the record declares a CA, a live gateway lost it.
                 ((False,), self.RECORD_CA), ((False, False), self.RECORD_CA),
                 ((True, False), self.RECORD_CA), ((False, True), self.RECORD_CA), ((True,), self.RECORD_CA)]
        for flags, record in cases:
            with self.subTest(flags=flags, recordCA='modelUpstreamCA' in record):
                result, callbacks = self.run_probe(flags, record)
                self.assertEqual(result, skipped)
                self.assertEqual(callbacks, [])
        self.assertIn('ai-sdlc-model-upstream-ca', install_doctor.SKIP_REMEDIES[install_doctor.PRIVATE_CA])

    def test_a_ca_flag_on_a_gateway_without_a_url_still_skips(self):
        unconfigured = self.gateway(True)
        container = unconfigured['spec']['template']['spec']['containers'][0]
        container['env'] = [e for e in container['env'] if e['name'] != 'AI_SDLC_MODEL_UPSTREAM_URL']
        for order in ((unconfigured, self.gateway(False)), (self.gateway(False), unconfigured)):
            with self.subTest(first_has_url='AI_SDLC_MODEL_UPSTREAM_URL' in str(order[0])):
                callbacks = []
                configured = install_doctor.gateway_configuration(
                    {'ai-sdlc-%d-gateway' % n: d for n, d in enumerate(order)})
                result = install_doctor.host_probe(
                    configured, Path('/operator/token'), lambda *a: callbacks.append('probe'),
                    lambda *a: callbacks.append('read'), self.RECORD)
                self.assertEqual(result, {'status': 'skipped', 'reason': 'model-upstream-private-ca'})
                self.assertEqual(callbacks, [])

    def test_without_any_private_ca_signal_the_probe_still_runs(self):
        result, callbacks = self.run_probe((False, False), self.RECORD)
        self.assertEqual(result, {'status': 'reachable'})
        self.assertEqual(callbacks, [('read', '/operator/token'),
                                     ('probe', HTTPS_UPSTREAM['url'], 'fixture-token')])


@unittest.skipUnless(shutil.which('openssl'), 'the openssl CLI generates the test PKI')
class OpenShiftUpValidationTests(openshift_tests.Base):
    """up validates the bundle while loading the configuration, before the
    operator credential bootstrap or any cluster call (#1596 review)."""

    @classmethod
    def setUpClass(cls):
        cls.pki_dir = tempfile.TemporaryDirectory()
        cls.pki = PKI(cls.pki_dir.name)

    @classmethod
    def tearDownClass(cls):
        cls.pki_dir.cleanup()

    def config(self, name):
        shutil.copy(self.pki.path(name), self.dir / 'internal-ca.pem')
        return self.write(install={'modelUpstreamCaFile': 'internal-ca.pem'})

    def test_up_refuses_an_invalid_bundle_while_loading(self):
        for name, pattern in (('leaf.crt', 'is not a CA certificate'), ('ca.key', 'holds a private key')):
            with self.subTest(name=name), self.assertRaisesRegex(ValueError, pattern):
                up.load(self.config(name), 'up')
        self.assertEqual(up.load(self.config('ca.crt'), 'up')['install']['modelUpstreamCaFile'],
                         str((self.dir / 'internal-ca.pem').resolve()))

    def test_status_and_down_never_read_the_bundle(self):
        path = self.config('leaf.crt')
        with patch.object(ca, 'read_bundle', side_effect=AssertionError('bundle read')):
            for action in ('status', 'down'):
                up.load(path, action)

    def test_up_refuses_before_the_operator_credential_and_any_cluster_call(self):
        path = self.config('leaf.crt')
        with patch.object(up, 'activate_operator_credential', side_effect=AssertionError('credential bootstrap')), \
                patch.object(up, 'cluster_tools', side_effect=AssertionError('tools acquired')), \
                self.assertRaisesRegex(ValueError, 'is not a CA certificate'):
            up.main(['up', '--config', str(path)], runner=lambda *a, **k: self.fail('cluster call'))


PEM_FIXTURE = '-----BEGIN CERTIFICATE-----\nTUlJQ0FBQUE=\n-----END CERTIFICATE-----\n'


class RuntimeUpgradeTests(unittest.TestCase):
    """Runtime upgrades never carry a bundle: an installation that recorded
    one is refused by name, so its trust is never dropped silently."""

    def test_the_model_upstream_switch_refuses_a_recorded_bundle(self):
        harness = switch_tests.Targets(methodName='run_targets')
        source = harness.source()
        source['values']['modelGateway'] = {'adapter': 'openai',
                                            'upstream': dict(HTTPS_UPSTREAM, caBundle=PEM_FIXTURE)}
        with self.assertRaisesRegex(ValueError, r'\AThe model upstream switch does not carry the recorded private '
                                    r'CA bundle .*--model-upstream-ca-file'):
            harness.run_targets(source)
        # Without a bundle the switch is unchanged (it runs from agent-cli).
        self.assertIn('modelGateway', harness.run_targets()['active']['values'])

    def test_release_refresh_refuses_a_recorded_bundle_by_name(self):
        source = refresh_tests.installed()
        source['values']['modelGateway']['upstream']['caBundle'] = PEM_FIXTURE
        with self.assertRaisesRegex(ValueError, r'\ARelease refresh does not carry the recorded private CA bundle'):
            refresh_tests.run_targets(source)
        self.assertEqual(refresh_tests.run_targets()['active']['values']['modelGateway'],
                         refresh_tests.installed()['values']['modelGateway'])


class VulnerabilityIntakeTests(unittest.TestCase):
    """The intake's model triage trusts only the system store: a private CA
    is refused explicitly instead of failing at TLS."""
    UPSTREAM = {'adapter': 'openai', 'url': 'https://10.20.30.40/v1/chat/completions', 'model': 'm',
                'cidr': '10.20.30.40/32', 'port': 443, 'seconds': 300}

    def test_the_renderer_refuses_the_ca_option_before_rendering(self):
        err = io.StringIO()
        with patch.object(intake, 'render', side_effect=AssertionError('rendered')), contextlib.redirect_stderr(err):
            code = intake.main(['render', '--repository', 'o/r', '--model-upstream-ca-file', '/ca.pem'])
        self.assertNotEqual(code, 0)
        self.assertIn('does not support a private CA bundle', err.getvalue())

    def test_an_upstream_document_naming_a_bundle_is_refused(self):
        for key in ('caBundle', 'caFile'):
            with self.subTest(key=key), self.assertRaisesRegex(ValueError, 'does not support a private CA bundle'):
                intake.validate_cluster_upstream(dict(self.UPSTREAM, **{key: 'x'}))
        self.assertEqual(intake.validate_cluster_upstream(self.UPSTREAM)['cidr'], '10.20.30.40/32')


class OpenShiftConfigurationTests(unittest.TestCase):
    def test_the_key_maps_to_the_installer_option_for_plan_and_local(self):
        config = {'cluster': 'c', 'kubeconfig': '/k', 'context': 'ctx',
                  'install': {'repository': 'o/r', 'profile': 'verification', 'modelUpstream': '/m.json',
                              'modelCredentialFile': '/t', 'modelUpstreamCaFile': '/ca.pem'}}
        for command in ('local', 'plan'):
            argv = up.installer_args(config, command)
            self.assertIn('--model-upstream-ca-file', argv, command)
            self.assertEqual(argv[argv.index('--model-upstream-ca-file') + 1], '/ca.pem')
        del config['install']['modelUpstreamCaFile']
        self.assertNotIn('--model-upstream-ca-file', up.installer_args(config, 'local'))

    def test_the_key_is_a_path_field_in_the_schema(self):
        schema = json.loads((Path(__file__).resolve().parents[1] / 'spec/openshift-beta.schema.json').read_text())
        install_properties = schema['properties']['install']['properties']
        self.assertEqual(install_properties['modelUpstreamCaFile']['type'], 'string')
        self.assertIn('modelUpstreamCaFile', up.PATH_FIELDS)
        self.assertNotIn('modelUpstreamCaFile', up.LOCAL_ONLY)


if __name__ == '__main__':
    unittest.main()
