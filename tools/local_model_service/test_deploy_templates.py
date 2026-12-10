"""Remote-cluster deploy templates (issue #1142): the invariants the guide
promises, checked statically (no network, no Caddy or systemd run)."""
import configparser
import json
import re
import sys
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parent
DEPLOY = HERE / "deploy"
sys.path.insert(0, str(HERE))
import agent_cli_openai_service as service  # noqa: E402


def unit(name):
    parser = configparser.ConfigParser(strict=False, interpolation=None, delimiters=("=",))
    parser.optionxform = str
    # Repeated keys (SystemCallFilter=) are legal in systemd; keep the last.
    parser.read_string((DEPLOY / name).read_text())
    return parser


class CaddyfileTests(unittest.TestCase):
    def setUp(self):
        # Comments removed: only directives count.
        self.text = "\n".join(line.split("#", 1)[0] for line in (DEPLOY / "Caddyfile").read_text().splitlines())

    def test_only_the_api_paths_reach_the_loopback_service(self):
        self.assertIn("@api path /v1/chat/completions /v1/models", self.text)
        self.assertRegex(self.text, r"reverse_proxy 127\.0\.0\.1:\{\$MODEL_SERVICE_PORT:18091\}")
        self.assertEqual(self.text.count("reverse_proxy"), 1)
        self.assertRegex(self.text, r"handle \{\s*respond 404")

    def test_cluster_egress_allowlist_is_required_and_uses_the_peer_address(self):
        self.assertIn("@outside not remote_ip {$CLUSTER_EGRESS}", self.text)
        # No default: an unset allowlist fails instead of opening the service.
        self.assertNotIn("{$CLUSTER_EGRESS:", self.text)
        self.assertNotIn("client_ip", self.text)
        self.assertNotIn("trusted_proxies", self.text)

    def test_body_limit_matches_the_service(self):
        size = re.search(r"max_size (\d+)KiB", self.text)
        self.assertIsNotNone(size)
        self.assertEqual(int(size.group(1)) * 1024, service.MAX_REQUEST_BYTES)

    def test_no_admin_api_and_no_headers_in_the_access_log(self):
        self.assertRegex(self.text, r"\badmin off\b")
        self.assertIn("request>headers delete", self.text)
        self.assertIn("resp_headers delete", self.text)
        self.assertNotIn("log_credentials", self.text)

    def test_the_server_header_is_removed_from_proxied_responses(self):
        self.assertRegex(self.text, r"header \{\s*defer\s*-Server")


class CloudflaredTests(unittest.TestCase):
    def test_only_the_api_paths_and_a_catch_all_404(self):
        text = (DEPLOY / "cloudflared.yml").read_text()
        self.assertIn("path: ^/v1/(chat/completions|models)$", text)
        self.assertIn("service: http://127.0.0.1:18091", text)
        self.assertTrue(text.rstrip().endswith("- service: http_status:404"))

    def test_request_bodies_are_never_chunked(self):
        # The service refuses Transfer-Encoding (400): a chunked tunnel body
        # would fail every completion while GET /v1/models looks healthy.
        text = (DEPLOY / "cloudflared.yml").read_text()
        self.assertIn("disableChunkedEncoding: true", text)
        self.assertNotIn("disableChunkedEncoding: false", text)


class UnitTests(unittest.TestCase):
    HARDENING = {"DynamicUser": "yes", "NoNewPrivileges": "yes", "ProtectSystem": "strict", "ProtectHome": "yes",
                 "PrivateTmp": "yes", "PrivateDevices": "yes", "RestrictSUIDSGID": "yes", "SystemCallErrorNumber": "EPERM"}

    def test_both_units_are_hardened(self):
        for name in ("ai-sdlc-remote-maas.service", "ai-sdlc-remote-caddy.service"):
            with self.subTest(unit=name):
                section = unit(name)["Service"]
                for key, value in self.HARDENING.items():
                    self.assertEqual(section.get(key), value, key)

    def test_service_unit_holds_the_token_as_a_credential_and_no_capability(self):
        section = unit("ai-sdlc-remote-maas.service")["Service"]
        self.assertEqual(section["LoadCredential"], "token:/etc/ai-sdlc-remote-maas/token")
        self.assertEqual(section["CapabilityBoundingSet"], "")
        self.assertIn("--config /etc/ai-sdlc-remote-maas/config.json", section["ExecStart"])

    def test_caddy_unit_may_only_bind_low_ports(self):
        section = unit("ai-sdlc-remote-caddy.service")["Service"]
        self.assertEqual(section["CapabilityBoundingSet"], "CAP_NET_BIND_SERVICE")
        self.assertEqual(section["AmbientCapabilities"], "CAP_NET_BIND_SERVICE")
        self.assertIn("/etc/ai-sdlc-remote-caddy/Caddyfile", section["ExecStart"])


class SideBySideTests(unittest.TestCase):
    """The remote deployment never reuses the kind bridge service's names."""

    def test_own_unit_directory_and_port(self):
        names = {p.name for p in DEPLOY.iterdir()}
        self.assertNotIn("ai-sdlc-local-maas.service", names)
        for path in DEPLOY.iterdir():
            text = path.read_text()
            with self.subTest(path=path.name):
                self.assertNotIn("ai-sdlc-local-maas", text)
                self.assertNotIn("18090", text)
        config = json.loads((DEPLOY / "remote-service.example.json").read_text())
        self.assertEqual(config["port"], 18091)


class ExampleConfigTests(unittest.TestCase):
    def test_example_is_loopback_token_only_and_rate_limited(self):
        config = json.loads((DEPLOY / "remote-service.example.json").read_text())
        self.assertEqual(config["address"], "127.0.0.1")
        self.assertEqual(config["tokenFile"], "/run/credentials/ai-sdlc-remote-maas.service/token")
        self.assertNotIn("allowedClients", config)
        self.assertNotIn("environmentValues", config)
        self.assertEqual(config["rateLimitPerMinute"], service.RATE_LIMIT_PER_MINUTE)
        # Without its token the same configuration is refused by the service's rule.
        self.assertIsNotNone(service.exposure_error(config["address"], None, config.get("allowedClients")))


if __name__ == "__main__":
    unittest.main()
