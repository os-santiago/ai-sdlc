"""Remote-cluster deploy templates (issue #1142): the invariants the guide
promises, checked statically (no network, no Caddy or systemd run)."""
import configparser
import json
import os
import re
import subprocess
import sys
import tempfile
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
        # Every body the runtime's gateway can send passes both (#1015).
        self.assertGreaterEqual(service.MAX_REQUEST_BYTES, service.MAX_UPSTREAM_REQUEST_BYTES)

    def test_no_admin_api_and_no_headers_in_the_access_log(self):
        self.assertRegex(self.text, r"\badmin off\b")
        self.assertIn("request>headers delete", self.text)
        self.assertIn("resp_headers delete", self.text)
        self.assertNotIn("log_credentials", self.text)

    def test_the_server_header_is_removed_from_proxied_responses(self):
        self.assertRegex(self.text, r"header \{\s*defer\s*-Server")


    def test_the_acme_email_is_optional(self):
        # Caddy refuses "email" without a value (#1163): the contact lives in
        # an optional import, and the main file never requires ACME_EMAIL.
        self.assertNotIn("ACME_EMAIL", self.text)
        self.assertRegex(self.text, r"\n\s*import acme-email\*\.caddy\n")
        example = (DEPLOY / "acme-email.caddy.example").read_text()
        directives = [line.strip() for line in example.splitlines() if line.strip() and not line.startswith("#")]
        self.assertEqual(directives, ["email {$ACME_EMAIL}"])
        # The example itself is never matched by the import glob.
        self.assertFalse(Path("acme-email.caddy.example").match("acme-email*.caddy"))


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

    def test_every_service_unit_is_hardened(self):
        for name in ("ai-sdlc-remote-maas.service", "ai-sdlc-remote-caddy.service", "ai-sdlc-duckdns.service"):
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

    def test_duckdns_unit_reads_the_token_as_a_credential_every_five_minutes(self):
        section = unit("ai-sdlc-duckdns.service")["Service"]
        self.assertEqual(section["Type"], "oneshot")
        self.assertEqual(section["LoadCredential"], "token:/etc/ai-sdlc-duckdns/token")
        self.assertEqual(section["CapabilityBoundingSet"], "")
        self.assertEqual(section["ExecStart"], "/usr/local/libexec/ai-sdlc-duckdns-update")
        self.assertNotIn("token", section.get("EnvironmentFile", ""))
        self.assertEqual((section["PrivateUsers"], section["PrivateIPC"]), ("yes", "yes"))
        filters = [line.split("=", 1)[1] for line in (DEPLOY / "ai-sdlc-duckdns.service").read_text().splitlines()
                   if line.startswith("SystemCallFilter=")]
        self.assertEqual(filters, ["@system-service", "~@privileged", "~@resources"])
        self.assertIn("install -D -m 0755 duckdns-update.sh /usr/local/libexec/",
                      (DEPLOY / "ai-sdlc-duckdns.service").read_text())
        timer = unit("ai-sdlc-duckdns.timer")
        self.assertEqual(timer["Timer"]["OnUnitActiveSec"], "5min")
        self.assertEqual(timer["Install"]["WantedBy"], "timers.target")

    def test_bridge_sync_unit_runs_only_the_sync_every_fifteen_minutes(self):
        text = (DEPLOY / "ai-sdlc-bridge-sync.service").read_text()
        section = unit("ai-sdlc-bridge-sync.service")["Service"]
        self.assertEqual(section["Type"], "oneshot")
        self.assertIn("exec ./install.sh openshift bridge-sync --config \"$AI_SDLC_OPENSHIFT_CONFIG\"", section["ExecStart"])
        self.assertEqual(section["EnvironmentFile"], "/etc/ai-sdlc-bridge-sync/bridge-sync.env")
        self.assertNotIn("LoadCredential", section)  # it holds no credential: the kubeconfig path is in the configuration
        for key in ("NoNewPrivileges", "PrivateTmp", "PrivateDevices", "RestrictSUIDSGID"):
            self.assertEqual(section[key], "yes", key)
        self.assertEqual(section["TimeoutStartSec"], "2h")
        self.assertEqual(section["Environment"], "HOME=/root")
        self.assertIn("owned by root", text)
        self.assertIn("docs/operations/remote-model-bridge.md#keep-it-matched-bridge-sync", text)
        timer = unit("ai-sdlc-bridge-sync.timer")
        self.assertEqual(timer["Timer"]["OnUnitActiveSec"], "15min")
        self.assertEqual(timer["Install"]["WantedBy"], "timers.target")


FIXTURE_TOKEN = "f1x7u7e0-0000-4000-8000-000000000000"
FAKE_CURL = """#!/usr/bin/env bash
printf '%s\\n' "$@" > "$FAKE_DIR/argv"
cat > "$FAKE_DIR/stdin"
echo "curl: request with $(cat "$FAKE_DIR/stdin")" >&2
printf '%s' "$FAKE_ANSWER"
exit "$FAKE_EXIT"
"""


class DuckDnsUpdaterTests(unittest.TestCase):
    """duckdns-update.sh with a stand-in curl: no network."""

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.root = Path(self.directory.name)
        (self.root / "bin").mkdir()
        curl = self.root / "bin" / "curl"
        curl.write_text(FAKE_CURL)
        curl.chmod(0o755)
        (self.root / "credentials").mkdir()

    def tearDown(self):
        self.directory.cleanup()

    def run_script(self, domain="ai-sdlc-model", token=FIXTURE_TOKEN, answer="OK", exit_code=0, credentials=True):
        if token is not None:
            (self.root / "credentials" / "token").write_text(token + "\n")
        env = {"PATH": "%s:/usr/bin:/bin" % (self.root / "bin"), "FAKE_DIR": str(self.root), "FAKE_ANSWER": answer,
               "FAKE_EXIT": str(exit_code), "DUCKDNS_DOMAIN": domain,
               # Pinned in the script: an endpoint override is never honoured.
               "DUCKDNS_ENDPOINT": "https://elsewhere.example/update"}
        if credentials:
            env["CREDENTIALS_DIRECTORY"] = str(self.root / "credentials")
        result = subprocess.run(["bash", str(DEPLOY / "duckdns-update.sh")], env=env, capture_output=True,
                                text=True, timeout=30, check=False)
        self.assertNotIn(token or FIXTURE_TOKEN, result.stdout + result.stderr)
        return result

    def test_updates_without_the_token_on_a_command_line(self):
        result = self.run_script()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("ai-sdlc-model updated (OK)", result.stdout)
        argv = (self.root / "argv").read_text()
        self.assertEqual(argv.splitlines()[0], "-q")   # no .curlrc
        self.assertNotIn(FIXTURE_TOKEN, argv)
        for option in ("--config", "--ipv4", "--fail", "=https"):
            self.assertIn(option, argv)
        self.assertEqual((self.root / "stdin").read_text(),
                         'url = "https://www.duckdns.org/update?domains=ai-sdlc-model&token=%s&ip="\n' % FIXTURE_TOKEN)

    def test_refusals_and_failures_never_print_the_token(self):
        refused = self.run_script(answer="KO")
        self.assertEqual(refused.returncode, 1)
        self.assertIn("refused the update", refused.stderr)
        failed = self.run_script(answer="", exit_code=6)
        self.assertEqual(failed.returncode, 1)
        self.assertIn("curl exit 6", failed.stderr)
        for domain in ("", "Bad.Domain", "ai-sdlc-model.duckdns.org", "a&token=x"):
            with self.subTest(domain=domain):
                self.assertEqual(self.run_script(domain=domain).returncode, 2)
        self.assertEqual(self.run_script(credentials=False).returncode, 2)
        quoted = 'abc"defgh\nurl = "https://elsewhere'
        result = self.run_script(token=quoted)
        self.assertEqual(result.returncode, 2)
        self.assertFalse((self.root / "argv").exists() and quoted in (self.root / "stdin").read_text())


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
