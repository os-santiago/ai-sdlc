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
        self.assertRegex(self.text, r"reverse_proxy 127\.0\.0\.1:\{\$MODEL_SERVICE_PORT:18090\}")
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


class CloudflaredTests(unittest.TestCase):
    def test_only_the_api_paths_and_a_catch_all_404(self):
        text = (DEPLOY / "cloudflared.yml").read_text()
        self.assertIn("path: ^/v1/(chat/completions|models)$", text)
        self.assertIn("service: http://127.0.0.1:18090", text)
        self.assertTrue(text.rstrip().endswith("- service: http_status:404"))


class UnitTests(unittest.TestCase):
    HARDENING = {"DynamicUser": "yes", "NoNewPrivileges": "yes", "ProtectSystem": "strict", "ProtectHome": "yes",
                 "PrivateTmp": "yes", "PrivateDevices": "yes", "RestrictSUIDSGID": "yes", "SystemCallErrorNumber": "EPERM"}

    def test_both_units_are_hardened(self):
        for name in ("ai-sdlc-local-maas.service", "ai-sdlc-model-caddy.service"):
            with self.subTest(unit=name):
                section = unit(name)["Service"]
                for key, value in self.HARDENING.items():
                    self.assertEqual(section.get(key), value, key)

    def test_service_unit_holds_the_token_as_a_credential_and_no_capability(self):
        section = unit("ai-sdlc-local-maas.service")["Service"]
        self.assertEqual(section["LoadCredential"], "token:/etc/ai-sdlc-local-maas/token")
        self.assertEqual(section["CapabilityBoundingSet"], "")
        self.assertIn("--config /etc/ai-sdlc-local-maas/config.json", section["ExecStart"])

    def test_caddy_unit_may_only_bind_low_ports(self):
        section = unit("ai-sdlc-model-caddy.service")["Service"]
        self.assertEqual(section["CapabilityBoundingSet"], "CAP_NET_BIND_SERVICE")
        self.assertEqual(section["AmbientCapabilities"], "CAP_NET_BIND_SERVICE")
        self.assertIn("/etc/ai-sdlc-model-caddy/Caddyfile", section["ExecStart"])


class ExampleConfigTests(unittest.TestCase):
    def test_example_is_loopback_token_only_and_rate_limited(self):
        config = json.loads((DEPLOY / "remote-service.example.json").read_text())
        self.assertEqual(config["address"], "127.0.0.1")
        self.assertEqual(config["tokenFile"], "/run/credentials/ai-sdlc-local-maas.service/token")
        self.assertNotIn("allowedClients", config)
        self.assertNotIn("environmentValues", config)
        self.assertEqual(config["rateLimitPerMinute"], service.RATE_LIMIT_PER_MINUTE)
        # Without its token the same configuration is refused by the service's rule.
        self.assertIsNotNone(service.exposure_error(config["address"], None, config.get("allowedClients")))


if __name__ == "__main__":
    unittest.main()
