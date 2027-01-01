"""Tests for tools/local_sno.py (#1593): rendering, ownership refusal, plan
mode, credential handling. No libvirt, root or network access needed."""
from __future__ import annotations

import contextlib
import errno
import io
import json
import os
import subprocess
import sys
import tempfile
import unittest
import xml.etree.ElementTree as ET
from contextlib import redirect_stdout
from pathlib import Path
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))
import local_sno  # noqa: E402

DNSMASQ_NS = "{http://libvirt.org/schemas/network/dnsmasq/1.0}"


class FakeHost(local_sno.Host):
    """Records commands; answers probes from a table keyed by argv prefix."""

    def __init__(self, answers=None, dry_run=False):
        super().__init__(dry_run=dry_run, log=self.capture)
        self.answers = answers or {}
        self.calls = []
        self.lines = []

    def capture(self, message):
        self.lines.append(message)

    def run(self, argv, *, input_text=None, check=True, capture=True, env=None, mutate=True, timeout=None):
        self.calls.append((list(argv), mutate))
        if mutate and self.dry_run:
            self.lines.append("PLAN: " + " ".join(argv))
            return subprocess.CompletedProcess(list(argv), 0, "", "")
        for prefix, (code, out) in self.answers.items():
            if " ".join(argv).startswith(prefix):
                if check and mutate and code != 0:  # like Host.run: a failed change raises
                    raise local_sno.SnoError(f"{argv[0]} failed ({code})")
                return subprocess.CompletedProcess(list(argv), code, out, "")
        return subprocess.CompletedProcess(list(argv), 0, "", "")


def config(tmp: Path, **overrides) -> local_sno.Config:
    values = dict(images_dir=tmp / "images", state_dir=tmp / "state", cache_dir=tmp / "cache",
                  nfs_dir=tmp / "nfs", exports_file=tmp / "exports.d" / "local-sno.exports")
    values.update(overrides)
    return local_sno.Config(**values)


class RenderingTest(unittest.TestCase):
    def setUp(self):
        self.cfg = local_sno.Config()

    def test_network_xml_dns_dhcp_and_owner(self):
        root = ET.fromstring(local_sno.render_network_xml(self.cfg))
        self.assertEqual(root.findtext("name"), "ai-sdlc-sno")
        self.assertEqual(root.find("forward").get("mode"), "nat")
        domain = root.find("domain")
        self.assertEqual((domain.get("name"), domain.get("localOnly"), domain.get("register")),
                         ("ai-sdlc.sno.lab", "yes", "yes"))
        host = root.find("dns/host")
        self.assertEqual(host.get("ip"), "192.168.150.10")
        names = {h.text for h in host.findall("hostname")}
        self.assertTrue({"api.ai-sdlc.sno.lab", "api-int.ai-sdlc.sno.lab"} <= names)
        reservation = root.find("ip/dhcp/host")
        self.assertEqual((reservation.get("mac"), reservation.get("ip")), ("52:54:00:a1:5d:10", "192.168.150.10"))
        self.assertEqual(root.find("ip").get("address"), "192.168.150.1")
        dhcp_range = root.find("ip/dhcp/range")
        self.assertEqual((dhcp_range.get("start"), dhcp_range.get("end")), ("192.168.150.100", "192.168.150.199"))
        option = root.find(f"{DNSMASQ_NS}options/{DNSMASQ_NS}option")
        self.assertEqual(option.get("value"), "address=/apps.ai-sdlc.sno.lab/192.168.150.10")
        self.assertTrue(local_sno.is_owned_xml(local_sno.render_network_xml(self.cfg)))
        # No upstream forwarder is configured: names outside the cluster domain go to the host resolver.
        self.assertIsNone(root.find("dns/forwarder"))

    def test_domain_xml_vm_shape(self):
        root = ET.fromstring(local_sno.render_domain_xml(self.cfg))
        self.assertEqual(root.find("cpu").get("mode"), "host-passthrough")
        self.assertEqual(root.findtext("vcpu"), "12")
        self.assertEqual((root.find("memory").text, root.find("memory").get("unit")), ("32768", "MiB"))
        self.assertEqual([b.get("dev") for b in root.findall("os/boot")], ["hd", "cdrom"])
        disks = root.findall("devices/disk")
        self.assertEqual([d.find("target").get("dev") for d in disks], ["vda", "vdb", "sda"])
        self.assertEqual(disks[1].findtext("serial"), "aisdlc-lvms")
        self.assertIsNotNone(disks[2].find("readonly"))
        iface = root.find("devices/interface")
        self.assertEqual(iface.find("mac").get("address"), self.cfg.node_mac)
        self.assertEqual(iface.find("source").get("network"), self.cfg.network)
        self.assertEqual(root.find("devices/graphics").get("listen"), "127.0.0.1")
        self.assertTrue(local_sno.is_owned_xml(local_sno.render_domain_xml(self.cfg)))

    def test_install_config_single_node_platform_none(self):
        secret = json.dumps({"auths": {"example.invalid": {"auth": "c2VjcmV0"}}}, separators=(",", ":"))
        doc = json.loads(local_sno.render_install_config(self.cfg, secret, "ssh-ed25519 AAAA test\n"))
        self.assertEqual(doc["controlPlane"]["replicas"], 1)
        self.assertEqual(doc["compute"][0]["replicas"], 0)
        self.assertEqual(doc["platform"], {"none": {}})
        self.assertEqual(doc["networking"]["machineNetwork"], [{"cidr": "192.168.150.0/24"}])
        self.assertEqual(doc["pullSecret"], secret)
        self.assertEqual(doc["sshKey"], "ssh-ed25519 AAAA test")
        self.assertEqual((doc["metadata"]["name"], doc["baseDomain"]), ("ai-sdlc", "sno.lab"))

    def test_agent_config_rendezvous_is_the_reserved_ip(self):
        doc = local_sno.render_agent_config(self.cfg)
        self.assertEqual(doc["rendezvousIP"], "192.168.150.10")
        host = doc["hosts"][0]
        self.assertEqual(host["interfaces"][0]["macAddress"], self.cfg.node_mac)
        self.assertEqual(host["rootDeviceHints"], {"deviceName": "/dev/vda"})
        self.assertNotIn("networkConfig", host)  # DHCP reservation: nmstatectl is not needed

    def test_exports_scoped_to_the_cluster_network_without_root(self):
        line = local_sno.render_exports(self.cfg).splitlines()[1]
        self.assertEqual(line.split()[0], "/srv/ai-sdlc-sno-nfs")
        self.assertTrue(line.split()[1].startswith("192.168.150.0/24("))
        self.assertIn("all_squash", line)
        self.assertNotIn("no_root_squash", line)

    def test_nfs_rich_rule_is_scoped_to_subnet(self):
        self.assertEqual(self.cfg.nfs_rule,
                         'rule family="ipv4" source address="192.168.150.0/24" service name="nfs" accept')


class ManifestTest(unittest.TestCase):
    def setUp(self):
        self.lock = local_sno.load_lock()
        self.cfg = local_sno.Config()

    def test_lock_pins_mirror_artifacts_and_image_digests(self):
        version = self.lock["openshift"]["version"]
        self.assertRegex(version, r"^4\.21\.\d+$")
        self.assertIn("@sha256:", self.lock["openshift"]["releaseImage"])
        for entry in self.lock["tools"].values():
            self.assertTrue(entry["url"].startswith("https://mirror.openshift.com/"))
            self.assertIn(version, entry["url"])
            self.assertRegex(entry["binarySha256"], r"^[0-9a-f]{64}$")

    def test_lock_refuses_unpinned_image(self):
        broken = json.loads(local_sno.LOCK_PATH.read_text())
        broken["images"]["probe"] = "registry.access.redhat.com/ubi9/ubi-minimal:latest"
        with tempfile.NamedTemporaryFile("w", suffix=".json") as handle:
            json.dump(broken, handle)
            handle.flush()
            with self.assertRaises(local_sno.SnoError):
                local_sno.load_lock(Path(handle.name))

    def test_lock_refuses_other_hosts(self):
        broken = json.loads(local_sno.LOCK_PATH.read_text())
        broken["tools"]["oc"]["url"] = "https://example.invalid/oc-4.21.47.tar.gz"
        with tempfile.NamedTemporaryFile("w", suffix=".json") as handle:
            json.dump(broken, handle)
            handle.flush()
            with self.assertRaises(local_sno.SnoError):
                local_sno.load_lock(Path(handle.name))

    def test_lvms_default_class_on_the_serial_disk(self):
        subscription = local_sno.lvms_operator_manifests(self.lock)[2]
        self.assertEqual(subscription["spec"]["name"], "lvms-operator")
        device_class = local_sno.lvms_cluster_manifest()["spec"]["storage"]["deviceClasses"][0]
        self.assertTrue(device_class["default"])
        self.assertEqual(device_class["deviceSelector"]["paths"], ["/dev/disk/by-id/virtio-aisdlc-lvms"])

    def test_nfs_provisioner_restricted_v2_compatible(self):
        items = local_sno.nfs_provisioner_manifests(self.cfg, self.lock)
        deployment = next(i for i in items if i["kind"] == "Deployment")
        pod = deployment["spec"]["template"]["spec"]
        # restricted-v2 forbids inline nfs volumes: the root share comes through a PVC.
        self.assertEqual([list(v) for v in pod["volumes"]], [["name", "persistentVolumeClaim"]])
        container = pod["containers"][0]
        self.assertIn("@sha256:", container["image"])
        self.assertFalse(container["securityContext"]["allowPrivilegeEscalation"])
        self.assertEqual(container["securityContext"]["capabilities"], {"drop": ["ALL"]})
        self.assertNotIn("runAsUser", container["securityContext"])
        env = {e["name"]: e["value"] for e in container["env"]}
        self.assertEqual(env["NFS_SERVER"], "192.168.150.1")
        pv = next(i for i in items if i["kind"] == "PersistentVolume")
        self.assertEqual(pv["spec"]["nfs"], {"server": "192.168.150.1", "path": "/srv/ai-sdlc-sno-nfs"})
        sc = next(i for i in items if i["kind"] == "StorageClass")
        self.assertEqual((sc["metadata"]["name"], sc["provisioner"]), ("nfs-rwx", env["PROVISIONER_NAME"]))
        self.assertNotIn("annotations", sc["metadata"])  # LVMS stays the default class
        self.assertFalse(any(i["kind"] == "SecurityContextConstraints" for i in items))


class ConfigValidationTest(unittest.TestCase):
    def test_defaults_valid(self):
        local_sno.Config().validate()

    def test_rejects_node_ip_outside_subnet_or_gateway(self):
        for ip in ("192.168.151.10", "192.168.150.1", "192.168.150.0"):
            with self.subTest(ip=ip), self.assertRaises(local_sno.SnoError):
                local_sno.Config(node_ip=ip).validate()

    def test_rejects_undersized_vm(self):
        with self.assertRaises(local_sno.SnoError):
            local_sno.Config(memory_mib=8192).validate()

    def test_rejects_long_bridge(self):
        with self.assertRaises(local_sno.SnoError):
            local_sno.Config(bridge="virbr-way-too-long-name").validate()


class CredentialTest(unittest.TestCase):
    def test_pull_secret_errors_do_not_echo_content(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "ps.txt"
            path.write_text("not-json SENSITIVE-VALUE")
            with self.assertRaises(local_sno.SnoError) as caught:
                local_sno.read_pull_secret(path)
            self.assertNotIn("SENSITIVE", str(caught.exception))
            path.write_text(json.dumps({"auths": {}}))
            with self.assertRaises(local_sno.SnoError):
                local_sno.read_pull_secret(path)
            path.write_text(json.dumps({"auths": {"r.example": {"auth": "eA=="}}}, indent=4))
            self.assertEqual(local_sno.read_pull_secret(path), '{"auths":{"r.example":{"auth":"eA=="}}}')

    def test_installer_password_lines_are_redacted(self):
        line = 'INFO Login to the console with user: "kubeadmin", and password: "abcde-fghij"'
        self.assertEqual(local_sno.redact(line), local_sno.REDACTED)
        self.assertEqual(local_sno.redact("INFO Cluster is installed"), "INFO Cluster is installed")

    def test_installer_output_redacted_and_pinned_oc_first_on_path(self):
        with tempfile.TemporaryDirectory() as tmp:
            host = FakeHost()
            sno = local_sno.LocalSno(config(Path(tmp)), host, local_sno.load_lock())
            fake = mock.MagicMock()
            fake.stdout = io.StringIO('INFO password: "abc"\nINFO Cluster is installed\n')
            fake.wait.return_value = 0
            fake.poll.return_value = 0
            fake.returncode = 0
            with mock.patch.object(local_sno.subprocess, "Popen", return_value=fake) as popen:
                sno.stream(["openshift-install", "agent", "wait-for"], timeout=60)
            env = popen.call_args.kwargs["env"]
            self.assertTrue(env["PATH"].startswith(str(sno.tool_dir()) + ":"))
            self.assertEqual(host.lines, [local_sno.REDACTED, "INFO Cluster is installed"])

    def test_write_private_mode(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "f"
            local_sno.write_private(path, "x")
            self.assertEqual(path.stat().st_mode & 0o777, 0o600)


class OwnershipTest(unittest.TestCase):
    def test_down_refuses_foreign_vm(self):
        with tempfile.TemporaryDirectory() as tmp:
            host = FakeHost({"virsh -c qemu:///system list": (0, "ai-sdlc-sno\n"),
                             "virsh -c qemu:///system dumpxml": (0, "<domain><name>ai-sdlc-sno</name></domain>")})
            sno = local_sno.LocalSno(config(Path(tmp)), host, local_sno.load_lock())
            with self.assertRaises(local_sno.SnoError):
                sno.down_plan()
            self.assertFalse(any(c[0][3:4] == ["destroy"] for c in host.calls))

    def test_down_refuses_unmarked_nfs_dir(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg = config(Path(tmp))
            cfg.nfs_dir.mkdir()
            host = FakeHost({"virsh -c qemu:///system list": (0, ""), "virsh -c qemu:///system net-list": (0, ""),
                             "firewall-cmd": (1, "")})
            with self.assertRaises(local_sno.SnoError):
                local_sno.LocalSno(cfg, host, local_sno.load_lock()).down_plan()

    def test_down_plan_lists_owned_objects_and_changes_nothing(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg = config(Path(tmp))
            owned = local_sno.render_domain_xml(cfg)
            host = FakeHost({"virsh -c qemu:///system list": (0, "ai-sdlc-sno\n"),
                             "virsh -c qemu:///system dumpxml": (0, owned),
                             "virsh -c qemu:///system net-list": (0, "ai-sdlc-sno\n"),
                             "virsh -c qemu:///system net-dumpxml": (0, local_sno.render_network_xml(cfg)),
                             "firewall-cmd": (0, "yes")})
            cfg.nfs_dir.mkdir()
            (cfg.nfs_dir / local_sno.NFS_MARKER).write_text("x")
            cfg.state_dir.mkdir()
            rules = [{"zone": "libvirt", "rule": cfg.nfs_rule, "scope": scope} for scope in ("runtime", "permanent")]
            cfg.state_file.write_text(json.dumps({"created": {"firewall_rules": rules}}))
            cfg.exports_file.parent.mkdir()
            cfg.exports_file.write_text(local_sno.render_exports(cfg))
            out = io.StringIO()
            with redirect_stdout(out):
                self.assertEqual(local_sno.LocalSno(cfg, host, local_sno.load_lock()).down(plan=True, confirm=None), 0)
            text = out.getvalue()
            for expected in ("libvirt domain ai-sdlc-sno", "libvirt network ai-sdlc-sno", "runtime firewalld",
                             "permanent firewalld", str(cfg.exports_file), str(cfg.nfs_dir)):
                self.assertIn(expected, text)
            self.assertTrue(all(not mutate for _, mutate in host.calls), host.calls)
            self.assertTrue(cfg.nfs_dir.exists())

    def test_down_requires_matching_confirmation(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg = config(Path(tmp))
            cfg.state_dir.mkdir()
            cfg.state_file.write_text("{}")
            host = FakeHost({"virsh -c qemu:///system list": (0, ""), "virsh -c qemu:///system net-list": (0, ""),
                             "firewall-cmd": (1, "")})
            sno = local_sno.LocalSno(cfg, host, local_sno.load_lock())
            with redirect_stdout(io.StringIO()), self.assertRaises(local_sno.SnoError):
                sno.down(plan=False, confirm="wrong")
            self.assertTrue(cfg.state_file.exists())
            with redirect_stdout(io.StringIO()):
                sno.down(plan=False, confirm=cfg.vm)
            self.assertFalse(cfg.state_file.exists())

    def test_existing_foreign_exports_file_refused(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg = config(Path(tmp))
            cfg.exports_file.parent.mkdir()
            cfg.exports_file.write_text("/data *(rw)\n")
            host = FakeHost()
            with self.assertRaises(local_sno.SnoError):
                local_sno.LocalSno(cfg, host, local_sno.load_lock()).ensure_nfs()
            self.assertFalse(cfg.nfs_dir.exists())  # refused before any change
            self.assertEqual(host.calls, [])


class ReviewFixesTest(unittest.TestCase):
    def test_owner_requires_the_exact_metadata_element(self):
        forged = (f"<domain><name>x</name><description>{local_sno.OWNER_NS} {local_sno.OWNER_TAG}</description>"
                  "</domain>")
        self.assertFalse(local_sno.is_owned_xml(forged))
        self.assertFalse(local_sno.is_owned_xml("not xml"))
        self.assertTrue(local_sno.is_owned_xml(local_sno.render_domain_xml(local_sno.Config())))

    def test_dhcp_pool_stays_inside_small_subnets(self):
        import ipaddress
        cfg = local_sno.Config(subnet="192.168.150.0/25", node_ip="192.168.150.10")
        cfg.validate()
        start, end = cfg.dhcp_range
        net = ipaddress.ip_network(cfg.subnet)
        self.assertTrue(start in net and end in net and start <= end)
        root = ET.fromstring(local_sno.render_network_xml(cfg))
        self.assertEqual(root.find("ip/dhcp/range").get("end"), str(end))
        with self.assertRaises(local_sno.SnoError):
            local_sno.Config(subnet="192.168.150.0/29", node_ip="192.168.150.2").validate()
        with self.assertRaises(local_sno.SnoError):
            local_sno.Config(node_ip="192.168.150.150").validate()  # inside the pool

    def test_nfs_class_has_no_path_pattern(self):
        items = local_sno.nfs_provisioner_manifests(local_sno.Config(), local_sno.load_lock())
        sc = next(i for i in items if i["kind"] == "StorageClass")
        self.assertNotIn("pathPattern", sc["parameters"])

    def test_preexisting_firewall_rule_is_not_claimed(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg = config(Path(tmp))
            host = FakeHost({"firewall-cmd --zone=libvirt --query-rich-rule": (0, "yes"),
                             "firewall-cmd --permanent --zone=libvirt --query-rich-rule": (1, "no")})
            sno = local_sno.LocalSno(cfg, host, local_sno.load_lock())
            sno.ensure_firewall()
            self.assertEqual(sno.created()["firewall_rules"],
                             [{"zone": "libvirt", "rule": cfg.nfs_rule, "scope": "permanent"}])

    def test_unrecorded_disk_refused_without_owned_vm(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg = config(Path(tmp))
            cfg.images_dir.mkdir()
            cfg.root_disk.write_text("")
            host = FakeHost({"virsh -c qemu:///system list": (0, ""), "virsh -c qemu:///system net-list": (0, ""),
                             "firewall-cmd": (1, "")})
            sno = local_sno.LocalSno(cfg, host, local_sno.load_lock())
            labels = [label for label, _ in sno.down_plan()]
            self.assertNotIn(f"delete {cfg.root_disk}", labels)
            self.assertEqual(sno.kept, [f"{cfg.root_disk} (not created by local-sno)"])

    def test_disks_of_the_owned_vm_are_removable(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg = config(Path(tmp))
            cfg.images_dir.mkdir()
            cfg.root_disk.write_text("")
            host = FakeHost({"virsh -c qemu:///system list": (0, "ai-sdlc-sno\n"),
                             "virsh -c qemu:///system dumpxml": (0, local_sno.render_domain_xml(cfg)),
                             "virsh -c qemu:///system net-list": (0, ""), "firewall-cmd": (1, "")})
            labels = [label for label, _ in local_sno.LocalSno(cfg, host, local_sno.load_lock()).down_plan()]
            self.assertIn(f"delete {cfg.root_disk}", labels)

    def test_reused_ssh_key_is_not_deleted(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg = config(Path(tmp))
            cfg.state_dir.mkdir()
            cfg.ssh_key.write_text("existing")  # reused: never recorded in files
            host = FakeHost({"virsh -c qemu:///system list": (0, ""), "virsh -c qemu:///system net-list": (0, ""),
                             "firewall-cmd": (1, "")})
            labels = [label for label, _ in local_sno.LocalSno(cfg, host, local_sno.load_lock()).down_plan()]
            self.assertNotIn(f"delete {cfg.ssh_key}", labels)

    def test_non_empty_images_dir_is_kept_and_down_continues(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg = config(Path(tmp))
            cfg.images_dir.mkdir()
            (cfg.images_dir / "other.img").write_text("")
            sno = local_sno.LocalSno(cfg, FakeHost(), local_sno.load_lock())
            sno.remove_images_dir()
            self.assertTrue(cfg.images_dir.exists())

    def test_stream_deadline_applies_to_a_silent_process(self):
        with tempfile.TemporaryDirectory() as tmp:
            sno = local_sno.LocalSno(config(Path(tmp)), FakeHost(), local_sno.load_lock())
            started = local_sno.time.monotonic()
            with self.assertRaises(local_sno.SnoError):
                sno.stream([sys.executable, "-c", "import time; time.sleep(30)"], timeout=0.5)
            self.assertLess(local_sno.time.monotonic() - started, 10)

    def test_plan_rejected_for_verify_and_status(self):
        for command in ("verify", "status"):
            with self.subTest(command=command), mock.patch("sys.stderr", new=io.StringIO()):
                self.assertEqual(local_sno.main([command, "--plan"]), 2)

    def test_eject_failure_keeps_the_iso(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg = config(Path(tmp))
            cfg.images_dir.mkdir()
            cfg.iso.write_text("iso")
            host = FakeHost({"virsh -c qemu:///system dumpxml": (0, local_sno.render_domain_xml(cfg))})
            with self.assertRaises(local_sno.SnoError):
                local_sno.LocalSno(cfg, host, local_sno.load_lock()).finish_install()
            self.assertTrue(cfg.iso.exists())


class ReviewRoundTwoTest(unittest.TestCase):
    def test_failed_dumpxml_keeps_the_iso(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg = config(Path(tmp))
            cfg.images_dir.mkdir()
            cfg.iso.write_text("iso")
            for answer in ((1, ""), (0, "<domain")):
                host = FakeHost({"virsh -c qemu:///system dumpxml": answer})
                with self.subTest(answer=answer), self.assertRaises(local_sno.SnoError):
                    local_sno.LocalSno(cfg, host, local_sno.load_lock()).finish_install()
                self.assertTrue(cfg.iso.exists())

    def test_dhcp_range_of_a_large_subnet_is_computed(self):
        cfg = local_sno.Config(subnet="10.0.0.0/8", node_ip="10.0.0.10")
        self.assertEqual(tuple(map(str, cfg.dhcp_range)), ("10.0.0.100", "10.0.0.199"))

    def test_unowned_disk_is_not_reused(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg = config(Path(tmp))
            cfg.images_dir.mkdir()
            cfg.root_disk.write_text("")
            host = FakeHost({"virsh -c qemu:///system list": (0, "")})
            with self.assertRaises(local_sno.SnoError):
                local_sno.LocalSno(cfg, host, local_sno.load_lock()).ensure_vm()
            self.assertFalse(any("define" in " ".join(c[0]) for c in host.calls))

    def test_unowned_installer_dir_credentials_or_iso_are_not_replaced(self):
        for target in ("install_dir", "kubeconfig", "iso"):
            with self.subTest(target=target), tempfile.TemporaryDirectory() as tmp:
                cfg = config(Path(tmp), pull_secret=Path(tmp) / "ps")
                cfg.state_dir.mkdir()
                cfg.images_dir.mkdir()
                path = getattr(cfg, target)
                path.mkdir() if target == "install_dir" else path.write_text("existing")
                host = FakeHost({"virsh -c qemu:///system list": (0, "")})
                with self.assertRaises(local_sno.SnoError):
                    local_sno.LocalSno(cfg, host, local_sno.load_lock()).create_iso()
                self.assertTrue(path.exists())

    def test_down_continues_after_keeping_a_non_empty_images_dir(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg = config(Path(tmp))
            cfg.images_dir.mkdir()
            (cfg.images_dir / "other.img").write_text("")
            cfg.state_dir.mkdir()
            cfg.kubeconfig.write_text("k")
            cfg.state_file.write_text(json.dumps({"created": {"images_dir": str(cfg.images_dir),
                                                              "kubeconfig": str(cfg.kubeconfig)}}))
            host = FakeHost({"virsh -c qemu:///system list": (0, ""), "virsh -c qemu:///system net-list": (0, ""),
                             "firewall-cmd": (1, "")})
            with redirect_stdout(io.StringIO()):
                local_sno.LocalSno(cfg, host, local_sno.load_lock()).down(plan=False, confirm=cfg.vm)
            self.assertTrue(cfg.images_dir.exists())
            self.assertFalse(cfg.kubeconfig.exists())
            self.assertFalse(cfg.state_file.exists())


class AuditRoundTest(unittest.TestCase):
    """Codex audit of 7d40605a: failed lookups are not absence, cleanup needs
    exact identity, and refusals write nothing."""

    def mutating(self, host):
        return [c[0] for c in host.calls if c[1]]

    def test_failed_inventory_aborts_down_before_any_change(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg = config(Path(tmp))
            cfg.images_dir.mkdir()
            cfg.root_disk.write_text("disk")
            cfg.state_dir.mkdir()
            cfg.state_file.write_text(json.dumps({"created": {"files": [str(cfg.root_disk)]}}))
            for failing in ("virsh -c qemu:///system list", "virsh -c qemu:///system net-list"):
                answers = {"virsh -c qemu:///system list": (0, ""), "virsh -c qemu:///system net-list": (0, ""),
                           "firewall-cmd": (1, "")}
                answers[failing] = (1, "")
                host = FakeHost(answers)
                with self.subTest(failing=failing), redirect_stdout(io.StringIO()), \
                        self.assertRaises(local_sno.SnoError):
                    local_sno.LocalSno(cfg, host, local_sno.load_lock()).down(plan=False, confirm=cfg.vm)
                self.assertTrue(cfg.root_disk.exists())
                self.assertEqual(self.mutating(host), [])

    def test_disk_kept_while_the_domain_is_still_listed(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg = config(Path(tmp))
            cfg.images_dir.mkdir()
            cfg.root_disk.write_text("disk")
            host = FakeHost({"virsh -c qemu:///system list": (0, "ai-sdlc-sno\n")})
            with self.assertRaises(local_sno.SnoError):
                local_sno.LocalSno(cfg, host, local_sno.load_lock()).unlink_detached(cfg.root_disk)
            self.assertTrue(cfg.root_disk.exists())

    def test_finish_install_refuses_unrecorded_iso_and_installer_dir(self):
        for target in ("iso", "install_dir"):
            with self.subTest(target=target), tempfile.TemporaryDirectory() as tmp:
                cfg = config(Path(tmp))
                cfg.images_dir.mkdir()
                cfg.state_dir.mkdir()
                path = getattr(cfg, target)
                path.mkdir() if target == "install_dir" else path.write_text("x")
                host = FakeHost({"virsh -c qemu:///system dumpxml": (0, "<domain><devices/></domain>")})
                with self.assertRaises(local_sno.SnoError):
                    local_sno.LocalSno(cfg, host, local_sno.load_lock()).finish_install()
                self.assertTrue(path.exists())
                self.assertEqual(self.mutating(host), [])

    def test_finish_install_retires_records(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg = config(Path(tmp))
            cfg.images_dir.mkdir()
            cfg.state_dir.mkdir()
            cfg.iso.write_text("x")
            cfg.install_dir.mkdir()
            cfg.state_file.write_text(json.dumps({"created": {"iso": str(cfg.iso), "install_dir": str(cfg.install_dir)}}))
            host = FakeHost({"virsh -c qemu:///system dumpxml": (0, "<domain><devices/></domain>")})
            sno = local_sno.LocalSno(cfg, host, local_sno.load_lock())
            sno.finish_install()
            self.assertFalse(cfg.iso.exists() or cfg.install_dir.exists())
            self.assertNotIn("iso", sno.created())
            self.assertNotIn("install_dir", sno.created())

    def test_failed_export_listing_keeps_nfs_server(self):
        with tempfile.TemporaryDirectory() as tmp:
            host = FakeHost({"exportfs -s": (1, "")})
            with self.assertRaises(local_sno.SnoError):
                local_sno.LocalSno(config(Path(tmp)), host, local_sno.load_lock()).stop_nfs_server()
            self.assertEqual(self.mutating(host), [])

    def test_down_removes_the_recorded_rule_not_the_current_default(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg = config(Path(tmp))
            custom = 'rule family="ipv4" source address="192.168.160.0/24" service name="nfs" accept'
            cfg.state_dir.mkdir()
            cfg.state_file.write_text(json.dumps({"created": {"firewall_rules": [
                {"zone": "libvirt", "rule": custom, "scope": "runtime"}]}}))
            host = FakeHost({"virsh -c qemu:///system list": (0, ""), "virsh -c qemu:///system net-list": (0, ""),
                             "firewall-cmd": (0, "yes")})
            with redirect_stdout(io.StringIO()):
                local_sno.LocalSno(cfg, host, local_sno.load_lock()).down(plan=False, confirm=cfg.vm)
            removals = [c for c in self.mutating(host) if c[0] == "firewall-cmd"]
            self.assertEqual(removals, [["firewall-cmd", "--zone=libvirt", f"--remove-rich-rule={custom}"]])

    def test_option_drift_refused_before_any_change(self):
        with tempfile.TemporaryDirectory() as tmp:
            recorded = config(Path(tmp), subnet="192.168.160.0/24", node_ip="192.168.160.10")
            sno = local_sno.LocalSno(recorded, FakeHost(), local_sno.load_lock())
            sno.cfg.state_dir.mkdir()
            sno.remember_identity()
            host = FakeHost({"virsh -c qemu:///system list": (0, ""), "virsh -c qemu:///system net-list": (0, "")})
            drifted = local_sno.LocalSno(config(Path(tmp)), host, local_sno.load_lock())
            for action in (lambda: drifted.down(plan=True, confirm=None), lambda: drifted.up()):
                with redirect_stdout(io.StringIO()), self.assertRaises(local_sno.SnoError) as caught:
                    action()
                self.assertIn("subnet", str(caught.exception))
            self.assertEqual(host.calls, [])

    def test_main_down_with_unavailable_libvirt_writes_nothing(self):
        with tempfile.TemporaryDirectory() as tmp:
            host = FakeHost({"virsh": (1, "")})
            cfg = config(Path(tmp))
            with mock.patch.object(local_sno, "Host", return_value=host), \
                    mock.patch.object(local_sno, "Config", return_value=cfg), \
                    mock.patch("sys.stderr", new=io.StringIO()) as err, redirect_stdout(io.StringIO()):
                self.assertEqual(local_sno.main(["down", "--confirm", "ai-sdlc-sno"]), 1)
            self.assertIn("cannot list libvirt", err.getvalue())
            self.assertEqual(self.mutating(host), [])


class AuditRoundTwoTest(unittest.TestCase):
    """Codex audit of 24742862: retire ownership per removal; firewall queries
    need a definitive yes/no."""

    def mutating(self, host):
        return [c[0] for c in host.calls if c[1]]

    def test_late_failure_then_replacement_is_not_removed_on_retry(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg = config(Path(tmp))
            cfg.images_dir.mkdir()
            cfg.root_disk.write_text("ours")
            cfg.state_dir.mkdir()
            rule = {"zone": "libvirt", "rule": cfg.nfs_rule, "scope": "runtime"}
            cfg.state_file.write_text(json.dumps({"created": {
                "files": [str(cfg.root_disk)], "firewall_rules": [rule], "nfs_server_enabled": True}}))
            answers = {"virsh -c qemu:///system list": (0, ""), "virsh -c qemu:///system net-list": (0, ""),
                       "firewall-cmd": (0, "yes"), "exportfs -s": (1, "")}
            sno = local_sno.LocalSno(cfg, FakeHost(answers), local_sno.load_lock())
            with redirect_stdout(io.StringIO()), self.assertRaises(local_sno.SnoError):
                sno.down(plan=False, confirm=cfg.vm)  # disk and rule removed, export listing fails
            self.assertFalse(cfg.root_disk.exists())
            created = sno.created()
            self.assertEqual(created.get("files"), [])
            self.assertEqual(created.get("firewall_rules"), [])
            self.assertTrue(created.get("nfs_server_enabled"))  # kept for the retry
            cfg.root_disk.write_text("foreign replacement")
            retry_host = FakeHost(dict(answers, **{"exportfs -s": (0, "")}))
            retry = local_sno.LocalSno(cfg, retry_host, local_sno.load_lock())
            with redirect_stdout(io.StringIO()):
                retry.down(plan=False, confirm=cfg.vm)
            self.assertEqual(cfg.root_disk.read_text(), "foreign replacement")
            self.assertFalse(any("--remove-rich-rule" in " ".join(c) for c in self.mutating(retry_host)))

    def query_failing(self, scope_flag, code=252):
        def answer(argv):
            joined = " ".join(argv)
            if "--query-rich-rule" in joined and (("--permanent" in argv) == (scope_flag == "permanent")):
                return code
            return None
        return answer

    def run_main(self, argv, cfg, host, extra_patches=()):
        patches = [mock.patch.object(local_sno, "Host", return_value=host),
                   mock.patch.object(local_sno, "Config", return_value=cfg), *extra_patches]
        err = io.StringIO()
        with contextlib.ExitStack() as stack:
            for patch in patches:
                stack.enter_context(patch)
            stack.enter_context(mock.patch("sys.stderr", new=err))
            stack.enter_context(redirect_stdout(io.StringIO()))
            code = local_sno.main(argv)
        return code, err.getvalue()

    def test_up_firewall_query_error_in_either_scope_adds_nothing(self):
        for failing in ("runtime", "permanent"):
            with self.subTest(failing=failing), tempfile.TemporaryDirectory() as tmp:
                cfg = config(Path(tmp))
                host = ScriptedHost(self.query_failing(failing), default=(1, ""))
                patches = [mock.patch.object(local_sno.LocalSno, name, lambda self: None)
                           for name in ("preflight", "ensure_tools", "ensure_network", "create_iso", "ensure_vm")]
                patches.append(mock.patch.object(local_sno.LocalSno, "ensure_nfs",
                                                 lambda self: self.ensure_firewall()))
                code, err = self.run_main(["up", "--no-wait"], cfg, host, patches)
                self.assertEqual(code, 1)
                self.assertIn("query failed", err)
                self.assertFalse(any("--add-rich-rule" in " ".join(c) for c in self.mutating(host)))
                self.assertNotIn("firewall_rules", local_sno.LocalSno(cfg, host, local_sno.load_lock()).created())

    def test_down_firewall_query_error_in_either_scope_changes_nothing(self):
        for failing in ("runtime", "permanent"):
            with self.subTest(failing=failing), tempfile.TemporaryDirectory() as tmp:
                cfg = config(Path(tmp))
                cfg.state_dir.mkdir()
                rules = [{"zone": "libvirt", "rule": cfg.nfs_rule, "scope": s} for s in ("runtime", "permanent")]
                cfg.state_file.write_text(json.dumps({"created": {"firewall_rules": rules}}))
                host = ScriptedHost(self.query_failing(failing), default=(0, ""))
                code, err = self.run_main(["down", "--confirm", cfg.vm], cfg, host)
                self.assertEqual(code, 1)
                self.assertIn("query failed", err)
                self.assertEqual(self.mutating(host), [])
                self.assertEqual(json.loads(cfg.state_file.read_text())["created"]["firewall_rules"], rules)


class AuditRoundThreeTest(unittest.TestCase):
    """Codex audit of 2ed0c5d1: absent-at-start records and a failed re-export."""

    def mutating(self, host):
        return [c[0] for c in host.calls if c[1]]

    def test_absent_recorded_paths_are_retired_before_fallible_steps(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg = config(Path(tmp))
            cfg.images_dir.mkdir()
            cfg.state_dir.mkdir()
            cfg.state_file.write_text(json.dumps({"created": {
                "files": [str(cfg.root_disk)], "iso": str(cfg.iso), "nfs_server_enabled": True}}))
            answers = {"virsh -c qemu:///system list": (0, ""), "virsh -c qemu:///system net-list": (0, ""),
                       "firewall-cmd": (1, ""), "exportfs -s": (1, "")}
            sno = local_sno.LocalSno(cfg, FakeHost(answers), local_sno.load_lock())
            with redirect_stdout(io.StringIO()), self.assertRaises(local_sno.SnoError):
                sno.down(plan=False, confirm=cfg.vm)
            self.assertEqual(sno.created().get("files"), [])
            self.assertNotIn("iso", sno.created())
            cfg.root_disk.write_text("foreign")
            cfg.iso.write_text("foreign")
            retry = local_sno.LocalSno(cfg, FakeHost(dict(answers, **{"exportfs -s": (0, "")})),
                                       local_sno.load_lock())
            with redirect_stdout(io.StringIO()):
                self.assertEqual(retry.down(plan=False, confirm=cfg.vm), 0)
            self.assertEqual(cfg.root_disk.read_text(), "foreign")
            self.assertEqual(cfg.iso.read_text(), "foreign")

    def test_plan_mode_does_not_retire_records(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg = config(Path(tmp))
            cfg.state_dir.mkdir()
            data = {"created": {"files": [str(cfg.root_disk)], "iso": str(cfg.iso)}}
            cfg.state_file.write_text(json.dumps(data))
            host = FakeHost({"virsh -c qemu:///system list": (0, ""), "virsh -c qemu:///system net-list": (0, ""),
                             "firewall-cmd": (1, "")})
            with redirect_stdout(io.StringIO()):
                local_sno.LocalSno(cfg, host, local_sno.load_lock()).down(plan=True, confirm=None)
            self.assertEqual(json.loads(cfg.state_file.read_text()), data)

    def test_failed_reexport_is_retried_before_the_share_is_removed(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg = config(Path(tmp))
            cfg.state_dir.mkdir()
            cfg.state_file.write_text(json.dumps({"created": {"exports_file": str(cfg.exports_file),
                                                              "nfs_dir": str(cfg.nfs_dir)}}))
            cfg.exports_file.parent.mkdir()
            cfg.exports_file.write_text(local_sno.render_exports(cfg))
            cfg.nfs_dir.mkdir()
            (cfg.nfs_dir / local_sno.NFS_MARKER).write_text("x")
            base = {"virsh -c qemu:///system list": (0, ""), "virsh -c qemu:///system net-list": (0, ""),
                    "firewall-cmd": (1, "")}
            first = FakeHost(dict(base, **{"exportfs -ra": (1, "")}))
            sno = local_sno.LocalSno(cfg, first, local_sno.load_lock())
            with redirect_stdout(io.StringIO()), self.assertRaises(local_sno.SnoError):
                sno.down(plan=False, confirm=cfg.vm)
            self.assertFalse(cfg.exports_file.exists())
            self.assertTrue(cfg.nfs_dir.exists())
            self.assertTrue(sno.created().get("exports_reload_pending"))
            # Retry: the reload runs first; the share is removed only once it is no longer listed.
            still_listed = FakeHost(dict(base, **{"exportfs -s": (0, f"{cfg.nfs_dir}  192.168.150.0/24(rw)\n")}))
            with redirect_stdout(io.StringIO()), self.assertRaises(local_sno.SnoError):
                local_sno.LocalSno(cfg, still_listed, local_sno.load_lock()).down(plan=False, confirm=cfg.vm)
            self.assertEqual([c for c in still_listed.calls if c[1]][0][0], ["exportfs", "-ra"])
            self.assertTrue(cfg.nfs_dir.exists())
            cleared = FakeHost(dict(base, **{"exportfs -s": (0, "")}))
            with redirect_stdout(io.StringIO()):
                local_sno.LocalSno(cfg, cleared, local_sno.load_lock()).down(plan=False, confirm=cfg.vm)
            self.assertFalse(cfg.nfs_dir.exists())
            self.assertFalse(cfg.state_file.exists())


class AuditRoundFourTest(unittest.TestCase):
    """Codex audit of 22318e89: key halves tracked independently; exports that
    overlap the share by path components."""

    BASE = {"virsh -c qemu:///system list": (0, ""), "virsh -c qemu:///system net-list": (0, ""),
            "firewall-cmd": (1, "")}

    def test_missing_key_half_is_retired_and_a_foreign_file_survives_retry(self):
        for missing in ("private", "public"):
            with self.subTest(missing=missing), tempfile.TemporaryDirectory() as tmp:
                cfg = config(Path(tmp))
                cfg.state_dir.mkdir()
                public = Path(str(cfg.ssh_key) + ".pub")
                present, absent = (public, cfg.ssh_key) if missing == "private" else (cfg.ssh_key, public)
                present.write_text("ours")
                cfg.state_file.write_text(json.dumps({"created": {
                    "files": [str(cfg.ssh_key), str(public)], "nfs_server_enabled": True}}))
                sno = local_sno.LocalSno(cfg, FakeHost(dict(self.BASE, **{"exportfs -s": (1, "")})),
                                         local_sno.load_lock())
                with redirect_stdout(io.StringIO()), self.assertRaises(local_sno.SnoError):
                    sno.down(plan=False, confirm=cfg.vm)
                absent.write_text("foreign")
                retry = local_sno.LocalSno(cfg, FakeHost(dict(self.BASE, **{"exportfs -s": (0, "")})),
                                           local_sno.load_lock())
                with redirect_stdout(io.StringIO()):
                    retry.down(plan=False, confirm=cfg.vm)
                self.assertEqual(absent.read_text(), "foreign")
                self.assertFalse(present.exists())

    def test_failure_between_key_unlinks_keeps_the_rest_tracked(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg = config(Path(tmp))
            cfg.state_dir.mkdir()
            public = Path(str(cfg.ssh_key) + ".pub")
            cfg.ssh_key.write_text("k")
            public.write_text("p")
            cfg.state_file.write_text(json.dumps({"created": {"files": [str(cfg.ssh_key), str(public)]}}))
            sno = local_sno.LocalSno(cfg, FakeHost(self.BASE), local_sno.load_lock())
            steps = sno.down_plan()
            next(action for label, action in steps if label == f"delete {cfg.ssh_key}")()
            self.assertEqual(sno.created()["files"], [str(public)])

    def test_share_kept_while_a_nested_export_is_listed(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "synthetic"
            share = root / "nfs"
            for directory in (share / "volume", root / "nfs-other", root / "nf", root / "nfs x"):
                directory.mkdir(parents=True)
            cases = {f"{share}/volume client(rw)": [f"{share}/volume"],
                     f"{share} client(rw)": [str(share)],
                     f"{root}/nfs-other client(rw)\n{root}/nf client(rw)": [],
                     f"{root}/nfs\\040x client(rw)": [],
                     f"{root} client(rw)": []}
            for listing, expected in cases.items():
                with self.subTest(listing=listing):
                    self.assertEqual(local_sno.exported_within(listing, share), expected)
            for uncertain in ("garbled-line", f"{root}/does-not-exist client(rw)"):
                with self.subTest(uncertain=uncertain), self.assertRaises(local_sno.SnoError):
                    local_sno.exported_within(uncertain, share)

    def test_down_keeps_the_share_with_a_nested_export(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg = config(Path(tmp))
            cfg.nfs_dir.mkdir()
            (cfg.nfs_dir / local_sno.NFS_MARKER).write_text("x")
            nested = f"{cfg.nfs_dir}/volume 192.168.150.0/24(rw)\n{cfg.nfs_dir}-sibling *(ro)\n"
            host = FakeHost(dict(self.BASE, **{"exportfs -s": (0, nested)}))
            with mock.patch.object(local_sno.shutil, "rmtree") as rmtree, redirect_stdout(io.StringIO()), \
                    self.assertRaises(local_sno.SnoError):
                local_sno.LocalSno(cfg, host, local_sno.load_lock()).down(plan=False, confirm=cfg.vm)
            rmtree.assert_not_called()
            self.assertTrue(cfg.nfs_dir.exists())


class AuditRoundFiveTest(unittest.TestCase):
    """Codex audit of 17f57b55: a symlinked parent gives the share two spellings."""

    def test_canonical_spelling_of_a_nested_export_keeps_the_share(self):
        with tempfile.TemporaryDirectory() as tmp:
            real_parent = Path(tmp) / "var-srv"
            real_parent.mkdir()
            link_parent = Path(tmp) / "srv"
            link_parent.symlink_to(real_parent)
            cfg = config(Path(tmp), nfs_dir=link_parent / "ai-sdlc-sno-nfs")
            cfg.nfs_dir.mkdir()
            (cfg.nfs_dir / local_sno.NFS_MARKER).write_text("x")
            (cfg.nfs_dir / "volume").mkdir()
            canonical = real_parent / "ai-sdlc-sno-nfs" / "volume"
            self.assertTrue(canonical.samefile(cfg.nfs_dir / "volume"))
            for listed in (cfg.nfs_dir / "volume", canonical):
                with self.subTest(listed=str(listed)):
                    host = FakeHost({"virsh -c qemu:///system list": (0, ""),
                                     "virsh -c qemu:///system net-list": (0, ""), "firewall-cmd": (1, ""),
                                     "exportfs -s": (0, f"{listed} *(ro)\n")})
                    with mock.patch.object(local_sno.shutil, "rmtree") as rmtree, \
                            redirect_stdout(io.StringIO()), self.assertRaises(local_sno.SnoError):
                        local_sno.LocalSno(cfg, host, local_sno.load_lock()).down(plan=False, confirm=cfg.vm)
                    rmtree.assert_not_called()

    def test_unresolvable_share_fails_closed(self):
        with tempfile.TemporaryDirectory() as tmp:
            with self.assertRaises(local_sno.SnoError):
                local_sno.exported_within("", Path(tmp) / "missing")


class AuditRoundSixTest(unittest.TestCase):
    """Codex audit of e41f657e: an I/O error while resolving an export alias
    must keep the share (strict resolution)."""

    def test_io_error_on_an_export_alias_keeps_the_share(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg = config(Path(tmp))
            cfg.nfs_dir.mkdir()
            (cfg.nfs_dir / local_sno.NFS_MARKER).write_text("x")
            (cfg.nfs_dir / "volume").mkdir()
            alias = Path(tmp) / "alias"
            alias.symlink_to(cfg.nfs_dir)
            self.assertTrue((alias / "volume").samefile(cfg.nfs_dir / "volume"))
            real_lstat = local_sno.os.lstat

            def failing_lstat(path, *args, **kwargs):
                if os.fspath(path) == str(alias):
                    raise OSError(errno.EIO, "injected I/O error", str(path))
                return real_lstat(path, *args, **kwargs)

            host = FakeHost({"virsh -c qemu:///system list": (0, ""), "virsh -c qemu:///system net-list": (0, ""),
                             "firewall-cmd": (1, ""), "exportfs -s": (0, f"{alias}/volume *(ro)\n")})
            err = io.StringIO()
            with mock.patch.object(local_sno.shutil, "rmtree") as rmtree, \
                    mock.patch.object(local_sno.os, "lstat", failing_lstat), \
                    mock.patch.object(local_sno, "Host", return_value=host), \
                    mock.patch.object(local_sno, "Config", return_value=cfg), \
                    mock.patch("sys.stderr", new=err), redirect_stdout(io.StringIO()):
                self.assertEqual(local_sno.main(["down", "--confirm", cfg.vm]), 1)
            rmtree.assert_not_called()
            self.assertIn(f"cannot resolve exported path {alias}/volume", err.getvalue())
            self.assertTrue(cfg.nfs_dir.exists())


class CodeRabbitRoundThreeTest(unittest.TestCase):
    def test_commands_run_with_a_fixed_locale(self):
        completed = subprocess.CompletedProcess(["virsh"], 0, "", "")
        with mock.patch.object(local_sno.subprocess, "run", return_value=completed) as run, \
                mock.patch.dict(os.environ, {"LANG": "es_ES.UTF-8", "LC_ALL": "es_ES.UTF-8"}):
            local_sno.Host().probe(["virsh", "version"])
            local_sno.Host().run(["virsh", "net-info", "x"], env={"KUBECONFIG": "k", "LC_ALL": "es_ES.UTF-8"})
        for call in run.call_args_list:
            self.assertEqual((call.kwargs["env"]["LC_ALL"], call.kwargs["env"]["LANG"]), ("C", "C"))
        self.assertEqual(run.call_args_list[1].kwargs["env"]["KUBECONFIG"], "k")

    def test_cached_binary_is_rechecked_against_its_pinned_digest(self):
        with tempfile.TemporaryDirectory() as tmp:
            lock = local_sno.load_lock()
            sno = local_sno.LocalSno(config(Path(tmp)), FakeHost(), lock)
            entry = dict(lock["tools"]["oc"])
            tdir = sno.tool_dir()
            tdir.mkdir(parents=True)
            (tdir / "oc").write_bytes(b"original")
            self.assertFalse(sno.cached_tool_ok("oc", entry))
            entry["binarySha256"] = local_sno.file_sha256(tdir / "oc")
            self.assertTrue(sno.cached_tool_ok("oc", entry))
            (tdir / "oc").write_bytes(b"tampered")
            self.assertFalse(sno.cached_tool_ok("oc", entry))
            (tdir / "oc").unlink()
            self.assertFalse(sno.cached_tool_ok("oc", entry))


class HandoffTest(unittest.TestCase):
    """Architecture review of #1595: the openshift up hand-off as code, openshift
    up's OLM helpers, the invoking user's kubeconfig, the lock entry format."""

    EXAMPLE = local_sno.REPO_DIR / "examples" / "openshift-local-sno.json"

    def test_example_is_a_valid_openshift_up_config_matching_the_fragment(self):
        example = json.loads(self.EXAMPLE.read_text())
        local_sno.openshift_up.validate(example)
        fragment = local_sno.openshift_up_fragment(
            local_sno.Config(), Path("/home/someone/.kube/ai-sdlc-sno.kubeconfig"), "admin")
        self.assertEqual(Path(example["kubeconfig"]).name, Path(fragment["kubeconfig"]).name)
        self.assertEqual(example["kubeconfig"], "~/.kube/ai-sdlc-sno.kubeconfig")
        for key in ("cluster", "context", "storage"):
            self.assertEqual(example[key], fragment[key], key)
        self.assertEqual(example["storage"], {"storageClass": "lvms-vg1", "sharedStorageClass": "nfs-rwx"})
        self.assertEqual(example["operators"]["sandbox"]["mode"], fragment["operators"]["sandbox"]["mode"])
        self.assertEqual(example["install"]["runtimeClass"], fragment["install"]["runtimeClass"])
        # Only the fragment differs from the generic OpenShift example.
        generic = json.loads((local_sno.REPO_DIR / "examples" / "openshift-beta.json").read_text())
        differing = {key for key in set(example) | set(generic) if example.get(key) != generic.get(key)}
        self.assertLessEqual(differing, set(fragment))

    def test_fragment_merged_into_the_generic_example_validates(self):
        generic = json.loads((local_sno.REPO_DIR / "examples" / "openshift-beta.json").read_text())
        fragment = local_sno.openshift_up_fragment(local_sno.Config(), Path("/root/k"), "admin")
        merged = dict(generic, cluster=fragment["cluster"], kubeconfig=fragment["kubeconfig"],
                      context=fragment["context"], storage=fragment["storage"])
        merged["operators"] = dict(generic["operators"], sandbox=dict(generic["operators"]["sandbox"],
                                                                     **fragment["operators"]["sandbox"]))
        merged["install"] = dict(generic["install"], **fragment["install"])
        local_sno.openshift_up.validate(merged)

    def test_subscription_uses_openshift_up_options_and_pins_the_csv(self):
        lock = local_sno.load_lock()
        spec = local_sno.lvms_operator_manifests(lock)[2]["spec"]
        self.assertEqual(spec["startingCSV"], lock["operators"]["lvms"]["startingCSV"])
        self.assertRegex(spec["startingCSV"], r"^lvms-operator\.v4\.21\.\d+$")
        self.assertEqual(spec["installPlanApproval"], "Automatic")
        manual = json.loads(json.dumps(lock))
        manual["operators"]["lvms"]["installPlanApproval"] = "Manual"
        self.assertEqual(local_sno.lvms_operator_manifests(manual)[2]["spec"]["installPlanApproval"], "Manual")

    def test_lock_refuses_bad_subscription_options_and_tool_entries(self):
        def broken(mutate):
            data = json.loads(local_sno.LOCK_PATH.read_text())
            mutate(data)
            with tempfile.NamedTemporaryFile("w", suffix=".json") as handle:
                json.dump(data, handle)
                handle.flush()
                with self.assertRaises(local_sno.SnoError):
                    local_sno.load_lock(Path(handle.name))

        broken(lambda d: d["operators"]["lvms"].update(startingCSV="other-operator.v1.0.0"))
        broken(lambda d: d["operators"]["lvms"].update(installPlanApproval="Sometimes"))
        broken(lambda d: d["tools"]["oc"].pop("binarySha256"))
        broken(lambda d: d["tools"]["oc"].update(member="kubectl"))
        broken(lambda d: d["tools"]["oc"].update(version="4.21.46"))
        broken(lambda d: d["tools"].pop("openshift-install"))
        broken(lambda d: d.update(schema="ai-sdlc.local-sno-lock/v1"))

    def test_ensure_tools_checks_archive_and_binary_digests(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            payload = tmp / "payload" / "oc"
            payload.parent.mkdir()
            payload.write_bytes(b"oc-binary")
            archive = tmp / "oc.tar.gz"
            import tarfile
            with tarfile.open(archive, "w:gz") as tar:
                tar.add(payload, arcname="oc")
            lock = local_sno.load_lock()
            lock = json.loads(json.dumps(lock))
            lock["tools"] = {"oc": dict(lock["tools"]["oc"], sha256=local_sno.file_sha256(archive),
                                        binarySha256=local_sno.file_sha256(payload))}

            def fake_download(url, target):
                target.write_bytes(archive.read_bytes())
                return local_sno.file_sha256(target)

            sno = local_sno.LocalSno(config(tmp), FakeHost(dry_run=True), lock)
            sno.host.dry_run = False
            sno.lock["openshift"]["releaseImage"] = ""
            with mock.patch.object(local_sno, "download", side_effect=fake_download):
                sno.ensure_tools()
                self.assertEqual(sno.tool("oc").read_bytes(), b"oc-binary")
                self.assertTrue(os.access(sno.tool("oc"), os.X_OK))
                sno.tool("oc").unlink()
                lock["tools"]["oc"]["binarySha256"] = "0" * 64
                with self.assertRaisesRegex(local_sno.SnoError, "binarySha256"):
                    sno.ensure_tools()
                self.assertFalse(sno.tool("oc").exists())

    def test_wait_reuses_openshift_up_wait_csv_without_approving(self):
        with tempfile.TemporaryDirectory() as tmp:
            host = FakeHost({"/": (0, "admin\n")})
            sno = local_sno.LocalSno(config(Path(tmp)), host, local_sno.load_lock())
            subscription = local_sno.lvms_operator_manifests(sno.lock)[2]
            with mock.patch.object(local_sno.openshift_up, "wait_csv", return_value="CSV phase Succeeded") as wait:
                sno.wait_csv(subscription, 1200)
            cluster, passed, seconds = wait.call_args.args
            self.assertIs(passed, subscription)
            self.assertEqual(seconds, 1200)
            self.assertIsNone(wait.call_args.kwargs["owner"])
            self.assertEqual(cluster.kubectl[:5], [str(sno.tool("oc")), "--kubeconfig", str(sno.cfg.kubeconfig),
                                                   "--context", "admin"])
            with mock.patch.object(local_sno.openshift_up, "wait_csv", side_effect=ValueError("CSV failed")):
                with self.assertRaisesRegex(local_sno.SnoError, "CSV failed"):
                    sno.wait_csv(subscription, 1200)

    def account(self, home: Path, uid: int = 4242):
        return mock.Mock(pw_uid=uid, pw_dir=str(home))

    def user_setup(self, tmp: Path, fail_runuser: bool = False):
        cfg = config(tmp)
        cfg.state_dir.mkdir()
        local_sno.write_private(cfg.kubeconfig, "apiVersion: v1\n")
        host = LocalUserHost(fail_runuser)
        sno = local_sno.LocalSno(cfg, host, local_sno.load_lock())
        patcher = mock.patch.object(local_sno.pwd, "getpwnam", return_value=self.account(tmp / "home"))
        patcher.start()
        self.addCleanup(patcher.stop)
        return sno, host, tmp / "home" / ".kube" / "ai-sdlc-sno.kubeconfig"

    def test_user_copy_is_created_as_the_user_reused_and_never_deleted(self):
        with tempfile.TemporaryDirectory() as tmp:
            sno, host, target = self.user_setup(Path(tmp))
            self.assertEqual(sno.handoff_kubeconfig("dev"), target)
            self.assertEqual(host.runuser[-1][:5], ["runuser", "-u", "dev", "--", sys.executable])
            self.assertEqual(target.read_text(), "apiVersion: v1\n")
            self.assertEqual(target.stat().st_mode & 0o777, 0o600)
            self.assertEqual(target.parent.stat().st_mode & 0o777, 0o700)
            self.assertEqual(sorted(p.name for p in target.parent.iterdir()), [target.name])
            self.assertEqual(sno.created()["user_kubeconfigs"], {str(target): "dev"})
            # A rerun reuses it without running anything as the user, even if
            # the user replaced it (local-sno never overwrites it).
            target.unlink()
            target.write_text("the user's own edit\n")
            calls = len(host.runuser)
            self.assertEqual(sno.handoff_kubeconfig("dev"), target)
            self.assertEqual(len(host.runuser), calls)
            self.assertEqual(target.read_text(), "the user's own edit\n")
            # down never deletes it: no step, a kept note naming it.
            steps = sno.down_plan()
            self.assertFalse(any(str(target) in label for label, _ in steps))
            notes = [note for note in sno.kept if str(target) in note]
            self.assertEqual(len(notes), 1)
            # Only the historical creation is known: no ownership, credential or
            # unconditional deletion claim about what is there now.
            self.assertIn("not verified", notes[0])
            self.assertIn("if it is still this cluster's kubeconfig", notes[0])
            self.assertNotIn("delete it yourself", notes[0])
            reuse = [line for line in host.lines if "NOT verified" in line]
            self.assertEqual(len(reuse), 1)
            self.assertNotIn("0600", reuse[0])
            # Both use and removal require confirming the file first.
            self.assertIn("confirm it is this cluster's kubeconfig before using it or removing it", reuse[0])
            self.assertNotIn("or remove it for", reuse[0])
            for _, action in steps:
                action()
            self.assertEqual(target.read_text(), "the user's own edit\n")

    def test_failed_first_write_leaves_no_claim_and_a_foreign_file_is_refused(self):
        with tempfile.TemporaryDirectory() as tmp:
            sno, host, target = self.user_setup(Path(tmp), fail_runuser=True)
            with self.assertRaisesRegex(local_sno.SnoError, "nothing was written"):
                sno.handoff_kubeconfig("dev")
            self.assertNotIn("user_kubeconfigs", sno.created())
            target.parent.mkdir(parents=True)
            target.write_text("the user's own file\n")
            host.fail_runuser = False
            calls = len(host.runuser)
            with self.assertRaisesRegex(local_sno.SnoError, "not created by local-sno"):
                sno.handoff_kubeconfig("dev")
            self.assertEqual(len(host.runuser), calls)
            self.assertEqual(target.read_text(), "the user's own file\n")
            self.assertEqual(sno.kept, [])
            sno.down_plan()
            self.assertEqual(sno.kept, [])

    def test_create_is_no_clobber_when_a_file_or_link_appears_during_the_write(self):
        for kind in ("file", "link"):
            with self.subTest(kind=kind), tempfile.TemporaryDirectory() as tmp:
                sno, host, target = self.user_setup(Path(tmp))
                victim = Path(tmp) / "victim"
                victim.write_text("precious\n")
                real_run = host.run

                def racing_run(argv, **kwargs):
                    # The file appears after local-sno's check, before the link.
                    if list(argv[:2]) == ["runuser", "-u"] and not os.path.lexists(target):
                        target.parent.mkdir(parents=True, exist_ok=True)
                        target.write_text("raced\n") if kind == "file" else target.symlink_to(victim)
                    return real_run(argv, **kwargs)

                host.run = racing_run
                with self.assertRaisesRegex(local_sno.SnoError, "appeared during the write"):
                    sno.handoff_kubeconfig("dev")
                self.assertEqual(victim.read_text(), "precious\n")
                if kind == "file":
                    self.assertEqual(target.read_text(), "raced\n")
                else:
                    self.assertTrue(target.is_symlink())
                self.assertEqual(sorted(p.name for p in target.parent.iterdir()), [target.name])
                self.assertNotIn("user_kubeconfigs", sno.created())

    def test_foreign_user_kubeconfig_is_refused_and_root_gets_the_state_copy(self):
        with tempfile.TemporaryDirectory() as tmp:
            sno, host, target = self.user_setup(Path(tmp))
            target.parent.mkdir(parents=True)
            target.write_text("someone else's\n")
            with self.assertRaisesRegex(local_sno.SnoError, "not created by local-sno"):
                sno.handoff_kubeconfig("dev")
            with mock.patch.object(local_sno.pwd, "getpwnam", return_value=self.account(Path(tmp) / "root", uid=0)):
                self.assertEqual(sno.handoff_kubeconfig("root"), sno.cfg.kubeconfig)
            self.assertEqual(sno.handoff_kubeconfig(None), sno.cfg.kubeconfig)
            self.assertEqual(host.runuser, [])
            with mock.patch.dict(os.environ, {"SUDO_USER": "root"}):
                self.assertIsNone(local_sno.invoking_user())
            with mock.patch.dict(os.environ, {"SUDO_USER": "dev"}):
                self.assertEqual(local_sno.invoking_user(), "dev")

    def test_manual_approval_requires_the_pinned_csv(self):
        with tempfile.TemporaryDirectory() as tmp:
            lock = json.loads(json.dumps(local_sno.load_lock()))
            lock["operators"]["lvms"]["installPlanApproval"] = "Manual"
            sno = local_sno.LocalSno(config(Path(tmp)), FakeHost({"/": (0, "admin\n")}), lock)
            subscription = local_sno.lvms_operator_manifests(lock)[2]
            newer = {"status": {"installedCSV": "lvms-operator.v4.21.9"}}
            with mock.patch.object(local_sno.openshift_up, "wait_csv", return_value="Succeeded"), \
                    mock.patch.object(local_sno.openshift_up.Cluster, "get", return_value=newer):
                with self.assertRaisesRegex(local_sno.SnoError, "not the pinned lvms-operator.v4.21.2"):
                    sno.wait_csv(subscription, 60)
            pinned = {"status": {"installedCSV": "lvms-operator.v4.21.2"}}
            with mock.patch.object(local_sno.openshift_up, "wait_csv", return_value="Succeeded"), \
                    mock.patch.object(local_sno.openshift_up.Cluster, "get", return_value=pinned):
                sno.wait_csv(subscription, 60)

    def test_handoff_cluster_name_passes_openshift_up_rules_before_provisioning(self):
        self.assertEqual(local_sno.Config().handoff_cluster, "ai-sdlc-sno")
        longest = "a" * 32
        local_sno.Config(name=longest).validate()
        local_sno.openshift_up.validate(dict(json.loads(self.EXAMPLE.read_text()),
                                             cluster=local_sno.Config(name=longest).handoff_cluster))
        for name in ("a" * 33, "1cluster"):
            with self.subTest(name=name):
                with self.assertRaisesRegex(local_sno.SnoError, "openshift up cluster"):
                    local_sno.Config(name=name).validate()
                with self.assertRaises(ValueError):
                    local_sno.openshift_up.validate(dict(json.loads(self.EXAMPLE.read_text()),
                                                         cluster=local_sno.Config(name=name).handoff_cluster))
        # main() validates before any command runs: nothing is provisioned.
        with mock.patch.object(local_sno.LocalSno, "up") as up, redirect_stdout(io.StringIO()), \
                contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(local_sno.main(["up", "--name", "a" * 33]), 1)
        up.assert_not_called()

    def test_status_warns_that_a_recorded_copy_is_unverified_and_writes_nothing(self):
        with tempfile.TemporaryDirectory() as tmp:
            sno, host, target = self.user_setup(Path(tmp))
            sno.handoff_kubeconfig("dev")
            target.unlink()
            target.write_text("the user's replacement\n")
            state_before = sno.cfg.state_file.read_bytes()
            calls = len(host.runuser)
            out, err = io.StringIO(), io.StringIO()
            with redirect_stdout(out), contextlib.redirect_stderr(err), \
                    mock.patch.dict(os.environ, {"SUDO_USER": "dev"}), \
                    mock.patch.object(local_sno.socket, "gethostbyname", side_effect=OSError):
                self.assertEqual(sno.status(), 0)
            report = json.loads(out.getvalue())
            self.assertEqual(report["openshiftUp"]["kubeconfig"], str(target))
            self.assertEqual(report["openshiftUpKubeconfig"]["verified"], False)
            self.assertIn("NOT verified", report["openshiftUpKubeconfig"]["warning"])
            self.assertIn("confirm it is this cluster's kubeconfig before using it or removing it",
                          report["openshiftUpKubeconfig"]["warning"])
            self.assertIn("NOT verified", err.getvalue())
            self.assertEqual(sno.cfg.state_file.read_bytes(), state_before)
            self.assertEqual(len(host.runuser), calls)
            self.assertEqual(target.read_text(), "the user's replacement\n")

    def test_status_prints_the_openshift_up_fragment(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg = config(Path(tmp))
            host = FakeHost({"virsh -c qemu:///system list": (0, ""), "virsh -c qemu:///system net-list": (0, "")})
            sno = local_sno.LocalSno(cfg, host, local_sno.load_lock())
            out = io.StringIO()
            with redirect_stdout(out), mock.patch.dict(os.environ, {"SUDO_USER": ""}), \
                    mock.patch.object(local_sno.socket, "gethostbyname", side_effect=OSError):
                self.assertEqual(sno.status(), 0)
            fragment = json.loads(out.getvalue())["openshiftUp"]
            self.assertEqual(fragment, local_sno.openshift_up_fragment(cfg, cfg.kubeconfig, "admin"))


class LocalUserHost(FakeHost):
    """Runs `runuser -u USER -- CMD` as the current user (the USER_COPY script
    for real); fail_runuser makes those calls fail like a crashed write."""

    def __init__(self, fail_runuser=False):
        super().__init__()
        self.fail_runuser = fail_runuser
        self.runuser = []

    def run(self, argv, *, input_text=None, check=True, capture=True, env=None, mutate=True, timeout=None):
        if list(argv[:2]) != ["runuser", "-u"]:
            return super().run(argv, input_text=input_text, check=check, capture=capture, env=env, mutate=mutate)
        self.runuser.append(list(argv))
        if self.fail_runuser:
            return subprocess.CompletedProcess(list(argv), 1, "", "runuser: failure")
        return subprocess.run(list(argv[4:]), input=input_text, text=True, capture_output=True, check=False)


class ScriptedHost(FakeHost):
    """FakeHost whose answers come from a function (None falls back to default)."""

    def __init__(self, script, default=(0, "")):
        super().__init__()
        self.script = script
        self.default = default

    def run(self, argv, *, input_text=None, check=True, capture=True, env=None, mutate=True, timeout=None):
        self.calls.append((list(argv), mutate))
        code = self.script(list(argv))
        if code is None:
            joined = " ".join(argv)
            if joined.startswith("virsh -c qemu:///system list") or joined.startswith("virsh -c qemu:///system net-list"):
                code, out = 0, ""
            else:
                code, out = self.default
        else:
            out = ""
        return subprocess.CompletedProcess(list(argv), code, out, "")


class PlanTest(unittest.TestCase):
    def test_up_plan_mutates_nothing(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg = config(Path(tmp), pull_secret=Path(tmp) / "ps")
            host = FakeHost({"virsh -c qemu:///system list": (0, ""), "virsh -c qemu:///system net-list": (0, ""),
                             "firewall-cmd": (1, ""), "systemctl is-enabled": (1, "disabled")}, dry_run=True)
            sno = local_sno.LocalSno(cfg, host, local_sno.load_lock())
            sno.ensure_tools()
            sno.ensure_network()
            sno.ensure_nfs()
            sno.create_iso()
            sno.ensure_vm()
            self.assertFalse(cfg.nfs_dir.exists())
            self.assertFalse(cfg.exports_file.exists())
            self.assertFalse(cfg.state_dir.exists())
            self.assertFalse(cfg.images_dir.exists())
            planned = "\n".join(host.lines)
            for expected in ("net-define", "net-start", "systemctl enable --now nfs-server", "--add-rich-rule",
                             "agent create image", "qemu-img create", " define ", " start ai-sdlc-sno"):
                self.assertIn(expected, planned)

    def test_existing_foreign_network_refused(self):
        with tempfile.TemporaryDirectory() as tmp:
            host = FakeHost({"virsh -c qemu:///system net-list": (0, "ai-sdlc-sno\n"),
                             "virsh -c qemu:///system net-info": (0, "Active: yes"),
                             "virsh -c qemu:///system net-dumpxml": (0, "<network><name>ai-sdlc-sno</name></network>")})
            with self.assertRaises(local_sno.SnoError):
                local_sno.LocalSno(config(Path(tmp)), host, local_sno.load_lock()).ensure_network()

    def test_low_memory_stops(self):
        with mock.patch.object(local_sno, "mem_available_kib", return_value=2 * 1024 * 1024):
            with self.assertRaises(local_sno.SnoError):
                local_sno.check_memory("test")


if __name__ == "__main__":
    unittest.main()
