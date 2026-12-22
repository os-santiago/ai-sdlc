"""The gateway's opt-in private CA bundle for its HTTPS upstream (issue #1594).

Every certificate is generated at test time with the openssl CLI: a root CA,
an intermediate CA, a server certificate for 127.0.0.1 issued by the
intermediate, and an unrelated CA. Nothing is read from the host's trust
store or committed to the repository.
"""
import contextlib
import io
import json
import os
import shutil
import ssl
import subprocess
import tempfile
import threading
import unittest
import unittest.mock
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path

import model_adapters as adapters
import model_gateway

ANSWER = {"choices": [{"index": 0, "message": {"role": "assistant", "content": "done"}}],
          "usage": {"prompt_tokens": 7, "completion_tokens": 1}}
REQUEST = {"model": "codex-cli", "messages": [{"role": "user", "content": "Say done."}]}


def openssl(*args):
    subprocess.run(["openssl", *args], check=True, capture_output=True, timeout=60)


class PKI:
    """A throwaway PKI in ``root``: ``ca.crt`` (root), ``int.crt``
    (intermediate), ``server.crt`` and ``server.key`` (127.0.0.1, issued by
    the intermediate), ``chain.crt`` (server + intermediate), ``other.crt``
    (an unrelated CA), ``leaf.crt`` (a self-signed non-CA certificate) and
    ``wrong.crt``/``wrong.key`` (a server certificate for another name,
    issued by the root)."""

    def __init__(self, root):
        self.root = Path(root)
        r = self.root
        ca_ext = ["-addext", "basicConstraints=critical,CA:TRUE", "-addext", "keyUsage=critical,keyCertSign,cRLSign"]
        for name in ("ca", "other"):
            openssl("req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes", "-days", "2",
                    "-subj", "/CN=test-%s-root" % name, "-keyout", r / (name + ".key"), "-out", r / (name + ".crt"),
                    *ca_ext)
        (r / "int.ext").write_text("basicConstraints=critical,CA:TRUE,pathlen:0\nkeyUsage=critical,keyCertSign,cRLSign\n")
        (r / "server.ext").write_text("basicConstraints=critical,CA:FALSE\nkeyUsage=critical,digitalSignature\n"
                                      "extendedKeyUsage=serverAuth\nsubjectAltName=IP:127.0.0.1\n")
        (r / "wrong.ext").write_text("basicConstraints=critical,CA:FALSE\nkeyUsage=critical,digitalSignature\n"
                                     "extendedKeyUsage=serverAuth\nsubjectAltName=DNS:models.example.com\n")
        self._issue("int", "ca", "int.ext")
        self._issue("server", "int", "server.ext")
        self._issue("wrong", "ca", "wrong.ext")
        (r / "chain.crt").write_text((r / "server.crt").read_text() + (r / "int.crt").read_text())
        openssl("req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes", "-days", "2",
                "-subj", "/CN=test-leaf", "-keyout", r / "leaf.key", "-out", r / "leaf.crt",
                "-addext", "basicConstraints=critical,CA:FALSE")

    def _issue(self, name, issuer, ext):
        r = self.root
        openssl("req", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes", "-subj", "/CN=test-" + name,
                "-keyout", r / (name + ".key"), "-out", r / (name + ".csr"))
        openssl("x509", "-req", "-in", r / (name + ".csr"), "-CA", r / (issuer + ".crt"), "-CAkey", r / (issuer + ".key"),
                "-CAcreateserial", "-days", "2", "-extfile", r / ext, "-out", r / (name + ".crt"))

    def path(self, name):
        return str(self.root / name)

    def text(self, *names):
        return "".join((self.root / n).read_text() for n in names)


class Upstream(BaseHTTPRequestHandler):
    calls = 0

    def log_message(self, *_):
        pass

    def do_POST(self):
        self.rfile.read(int(self.headers["Content-Length"]))
        Upstream.calls += 1
        raw = json.dumps(ANSWER).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)


@unittest.skipUnless(shutil.which("openssl"), "the openssl CLI generates the test PKI")
class PrivateCATest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.tmp = tempfile.TemporaryDirectory()
        cls.pki = PKI(cls.tmp.name)
        cls.servers = {}
        for name, certificate in (("good", "chain.crt"), ("wrong", "wrong.crt")):
            server = HTTPServer(("127.0.0.1", 0), Upstream)
            context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
            key = "server.key" if name == "good" else "wrong.key"
            context.load_cert_chain(cls.pki.path(certificate), cls.pki.path(key))
            server.socket = context.wrap_socket(server.socket, server_side=True)
            threading.Thread(target=server.serve_forever, daemon=True).start()
            cls.servers[name] = server

    @classmethod
    def tearDownClass(cls):
        for server in cls.servers.values():
            server.shutdown()
            server.server_close()
        cls.tmp.cleanup()

    def url(self, name="good"):
        return "https://127.0.0.1:%d/v1/chat/completions" % self.servers[name].server_address[1]

    def bundle(self, text):
        path = Path(self.tmp.name) / ("bundle-%d.pem" % id(text))
        path.write_text(text) if isinstance(text, str) else path.write_bytes(text)
        return str(path)

    def adapter(self, ca=None, name="good"):
        context = adapters.upstream_tls_context(ca) if ca else None
        return adapters.OpenAIAdapter(self.url(name), "m", 30, tls_context=context)

    # -- trust ---------------------------------------------------------------

    def test_the_declared_root_ca_is_trusted(self):
        before = Upstream.calls
        completion = self.adapter(self.pki.path("ca.crt")).complete(REQUEST)
        self.assertEqual("done", completion.message["content"])
        self.assertEqual(before + 1, Upstream.calls)

    def test_the_declared_intermediate_alone_is_a_trust_anchor(self):
        completion = self.adapter(self.pki.path("int.crt")).complete(REQUEST)
        self.assertEqual("done", completion.message["content"])

    def test_without_the_bundle_the_private_ca_is_not_trusted(self):
        before = Upstream.calls
        with self.assertRaisesRegex(RuntimeError, "completion backend failed"):
            self.adapter().complete(REQUEST)
        self.assertEqual(before, Upstream.calls)

    def test_an_unrelated_ca_is_not_trusted(self):
        with self.assertRaisesRegex(RuntimeError, "completion backend failed"):
            self.adapter(self.pki.path("other.crt")).complete(REQUEST)

    def test_the_bundle_is_the_only_trust_pool(self):
        # The system store is never loaded: no default verify paths are read.
        with unittest.mock.patch.object(ssl.SSLContext, "load_default_certs") as defaults, \
                unittest.mock.patch.object(ssl.SSLContext, "set_default_verify_paths") as paths:
            context = adapters.upstream_tls_context(self.pki.path("ca.crt"))
        defaults.assert_not_called()
        paths.assert_not_called()
        self.assertEqual({"crl": 0, "x509": 1, "x509_ca": 1}, context.cert_store_stats())
        self.assertTrue(context.check_hostname)
        self.assertEqual(ssl.CERT_REQUIRED, context.verify_mode)
        self.assertEqual(ssl.TLSVersion.TLSv1_2, context.minimum_version)

    def test_hostname_verification_is_unchanged(self):
        # Issued by the declared root, but for another name.
        with self.assertRaisesRegex(RuntimeError, "completion backend failed"):
            self.adapter(self.pki.path("ca.crt"), name="wrong").complete(REQUEST)

    def test_a_bundle_of_several_cas_trusts_each(self):
        completion = self.adapter(self.bundle(self.pki.text("other.crt", "ca.crt"))).complete(REQUEST)
        self.assertEqual("done", completion.message["content"])

    def test_the_anthropic_adapter_uses_the_same_trust(self):
        url = "https://127.0.0.1:%d/v1/messages" % self.servers["good"].server_address[1]
        other = adapters.upstream_tls_context(self.pki.path("other.crt"))
        before = Upstream.calls
        with self.assertRaisesRegex(RuntimeError, "completion backend failed"):
            adapters.AnthropicAdapter(url, "m", 30, "k", tls_context=other).complete(REQUEST)
        self.assertEqual(before, Upstream.calls)
        # Trusted, the request reaches the upstream (whose OpenAI-shaped
        # answer the Messages adapter then refuses).
        trusted = adapters.upstream_tls_context(self.pki.path("ca.crt"))
        with self.assertRaises(ValueError):
            adapters.AnthropicAdapter(url, "m", 30, "k", tls_context=trusted).complete(REQUEST)
        self.assertEqual(before + 1, Upstream.calls)

    # -- refused bundles -----------------------------------------------------

    def assert_refused(self, content):
        with self.assertRaisesRegex(RuntimeError, r"\Amodel upstream CA bundle unavailable\Z") as caught:
            adapters.upstream_tls_context(self.bundle(content))
        self.assertIsNone(caught.exception.__cause__)

    def test_a_non_ca_certificate_is_refused(self):
        self.assert_refused(self.pki.text("leaf.crt"))
        self.assert_refused(self.pki.text("ca.crt", "server.crt"))

    def test_a_private_key_is_refused(self):
        self.assert_refused(self.pki.text("ca.crt", "ca.key"))
        self.assert_refused(self.pki.text("ca.key"))

    def test_garbage_empty_and_binary_bundles_are_refused(self):
        for content in ("", "\n", "not a certificate\n", "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n",
                        b"\x30\x82\x01\x00" + b"\x00" * 256, "-----BEGIN X509 CRL-----\nAA==\n-----END X509 CRL-----\n",
                        self.pki.text("ca.crt").replace("CERTIFICATE", "TRUSTED CERTIFICATE")):
            with self.subTest(content=content[:40]):
                self.assert_refused(content)

    def test_text_outside_the_certificate_blocks_is_refused(self):
        # OpenSSL skips such text silently; the gateway does not (#1596 review).
        root = self.pki.text("ca.crt")
        for content in (root + "garbage\n", "garbage\n" + root, root + "# note\n" + self.pki.text("int.crt"),
                        root.replace("-----END CERTIFICATE-----", "-----END CERTIFICATE----- trailing")):
            with self.subTest(content=content[-40:]):
                self.assert_refused(content)
        # Whitespace between and around blocks stays accepted.
        context = adapters.upstream_tls_context(self.bundle("\n\n" + root + "\n  \n" + self.pki.text("int.crt") + "\n"))
        self.assertEqual(2, context.cert_store_stats()["x509_ca"])

    def test_oversized_and_overfull_bundles_are_refused(self):
        root = self.pki.text("ca.crt")
        self.assert_refused(root + "#" * adapters.MAX_CA_BUNDLE_BYTES)
        self.assert_refused(root * (adapters.MAX_CA_CERTIFICATES + 1))

    def test_an_unreadable_bundle_is_refused(self):
        with self.assertRaisesRegex(RuntimeError, "model upstream CA bundle unavailable"):
            adapters.upstream_tls_context(os.path.join(self.tmp.name, "missing.pem"))

    # -- installation wiring ---------------------------------------------------

    def environ(self, **extra):
        return dict({"AI_SDLC_MODEL_ADAPTER": "openai", "AI_SDLC_MODEL_UPSTREAM_URL": self.url(),
                     "AI_SDLC_MODEL_UPSTREAM_MODEL": "m", "AI_SDLC_MODEL_UPSTREAM_SECONDS": "30"}, **extra)

    def test_the_environment_selects_the_bundle(self):
        self.assertIsNone(adapters.adapter_from_environ(self.environ()).tls_context)
        self.assertIsNone(adapters.adapter_from_environ(self.environ(AI_SDLC_MODEL_UPSTREAM_CA_FILE="")).tls_context)
        adapter = adapters.adapter_from_environ(self.environ(AI_SDLC_MODEL_UPSTREAM_CA_FILE=self.pki.path("ca.crt")))
        self.assertEqual("done", adapter.complete(REQUEST).message["content"])

    def test_a_bundle_with_plain_http_refuses_to_start(self):
        environ = self.environ(AI_SDLC_MODEL_UPSTREAM_URL="http://10.0.5.20:8000/v1/chat/completions",
                               AI_SDLC_MODEL_UPSTREAM_CA_FILE=self.pki.path("ca.crt"))
        with self.assertRaisesRegex(RuntimeError, "model upstream CA bundle unavailable"):
            adapters.adapter_from_environ(environ)

    def test_an_invalid_bundle_names_itself_in_the_termination_message(self):
        environ = self.environ(AI_SDLC_MODEL_UPSTREAM_CA_FILE=self.bundle(self.pki.text("leaf.crt")),
                               CODEX_WRAPPER_TOKEN="t" * 40)
        termination = Path(self.tmp.name) / "termination-log"
        out = io.StringIO()
        with unittest.mock.patch.dict(os.environ, environ, clear=True), \
                unittest.mock.patch.object(model_gateway, "TERMINATION_LOG", str(termination)), \
                unittest.mock.patch.object(model_gateway, "write_termination",
                                           lambda message: termination.write_text(message)), \
                contextlib.redirect_stdout(out), \
                self.assertRaises(RuntimeError):
            model_gateway.main()
        self.assertEqual("model upstream CA bundle unavailable", termination.read_text())
        event = json.loads(out.getvalue())
        self.assertEqual({"event": "model-gateway-exit", "reason": "model-gateway-configuration",
                          "message": "model upstream CA bundle unavailable"}, event)
        self.assertNotIn("BEGIN", out.getvalue())


if __name__ == "__main__":
    unittest.main()
