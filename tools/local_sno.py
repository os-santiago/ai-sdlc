#!/usr/bin/env python3
"""Local Single Node OpenShift (SNO) on a libvirt/KVM workstation, as code (#1593).

    deploy/local-sno/install.sh up|status|verify|handoff|down [--plan] [options]

`up` downloads the pinned OpenShift client and installer (SHA-256 verified),
creates a dedicated libvirt NAT network with DNS records for the cluster, a
host NFS export scoped to that network, builds the agent-based installer ISO
and boots one VM from it, waits for the installation, then installs LVM
Storage (default RWO class) and an NFS subdir provisioner (RWX class).
Every step checks the current state first, so `up` can be rerun.

`status` and `handoff` print the configuration fragment of
`./install.sh openshift up` for this cluster (kubeconfig, context, storage
classes, sandbox); `handoff` also writes a 0600 kubeconfig copy for the sudo
caller. Installing ai-sdlc is then the same `openshift up` as on any cluster.

`down` removes only what `up` created: objects carry an ownership marker
(libvirt metadata, a marker file, a state file) and anything without it is
refused. It requires an explicit confirmation.

Credentials: the pull secret is read from a file and written only into the
installer's 0700 working directory, never printed or logged; the kubeconfig
and kubeadmin password are kept 0600 in the state directory and never
printed. Installer output lines mentioning a password are redacted.

Standard library only; the OLM helpers and the hand-off schema come from the
repository's tools/openshift_up.py. docs/operations/local-sno.md explains every
choice.
"""
from __future__ import annotations

import argparse
import dataclasses
import errno
import hashlib
import ipaddress
import json
import os
import pwd
import queue
import re
import shutil
import socket
import subprocess
import sys
import tarfile
import tempfile
import threading
import time
import urllib.request
from pathlib import Path
from typing import Callable, Sequence
import xml.etree.ElementTree as ET
from xml.sax.saxutils import escape, quoteattr

# The installer's OpenShift path (`./install.sh openshift up`) owns the OLM
# helpers and the configuration schema the hand-off fragment must satisfy;
# local-sno reuses them. `python3 -I` leaves the script directory off sys.path.
sys.path.insert(0, str(Path(__file__).resolve().parent))
import openshift_up  # noqa: E402

REPO_DIR = Path(__file__).resolve().parent.parent
LOCK_PATH = REPO_DIR / "deploy" / "local-sno" / "versions.lock.json"
OWNER_NS = "https://github.com/os-santiago/ai-sdlc/local-sno"
OWNER_TAG = "created-by-ai-sdlc-local-sno"
NFS_MARKER = ".ai-sdlc-local-sno"
EXPORTS_HEADER = "# Managed by ai-sdlc deploy/local-sno (owned export; removed by install.sh down)"
LIBVIRT_URI = "qemu:///system"
LOW_MEMORY_KIB = 3 * 1024 * 1024
REDACTED = "[line redacted by local-sno: it mentions a credential]"
_REDACT_RE = re.compile(r"password|pullsecret|pull-secret|token", re.IGNORECASE)


class SnoError(RuntimeError):
    """A refusal or failed step, reported without credential content."""


@dataclasses.dataclass(frozen=True)
class Config:
    name: str = "ai-sdlc"
    base_domain: str = "sno.lab"
    network: str = "ai-sdlc-sno"
    bridge: str = "virbr-aisdlc"
    subnet: str = "192.168.150.0/24"
    node_ip: str = "192.168.150.10"
    node_mac: str = "52:54:00:a1:5d:10"
    hostname: str = "sno"
    vm: str = "ai-sdlc-sno"
    vcpus: int = 12
    memory_mib: int = 32768
    disk_gib: int = 200
    lvms_disk_gib: int = 120
    images_dir: Path = Path("/var/lib/libvirt/images/ai-sdlc-sno")
    state_dir: Path = Path("/root/.config/ai-sdlc/local-sno")
    cache_dir: Path = Path("/root/.cache/ai-sdlc/local-sno")
    nfs_dir: Path = Path("/srv/ai-sdlc-sno-nfs")
    exports_file: Path = Path("/etc/exports.d/ai-sdlc-local-sno.exports")
    pull_secret: Path | None = None
    firewalld_zone: str = "libvirt"

    @property
    def cluster_domain(self) -> str:
        return f"{self.name}.{self.base_domain}"

    @property
    def gateway(self) -> str:
        return str(next(ipaddress.ip_network(self.subnet).hosts()))

    @property
    def netmask(self) -> str:
        return str(ipaddress.ip_network(self.subnet).netmask)

    @property
    def install_dir(self) -> Path:
        return self.state_dir / "install"

    @property
    def kubeconfig(self) -> Path:
        return self.state_dir / "kubeconfig"

    @property
    def kubeadmin_password(self) -> Path:
        return self.state_dir / "kubeadmin-password"

    @property
    def ssh_key(self) -> Path:
        return self.state_dir / "id_ed25519"

    @property
    def state_file(self) -> Path:
        return self.state_dir / "state.json"

    @property
    def iso(self) -> Path:
        return self.images_dir / "agent.x86_64.iso"

    @property
    def root_disk(self) -> Path:
        return self.images_dir / "root.qcow2"

    @property
    def lvms_disk(self) -> Path:
        return self.images_dir / "lvms.qcow2"

    @property
    def dhcp_range(self) -> tuple[ipaddress.IPv4Address, ipaddress.IPv4Address]:
        """Dynamic pool inside the subnet (.100-.199 of a /24), clear of the
        gateway; the node uses its reservation outside it."""
        net = ipaddress.ip_network(self.subnet)
        count = net.num_addresses - 2  # usable hosts, without building the list
        if count < 14:
            raise SnoError(f"{self.subnet} is too small; use a /28 or larger")
        first = net.network_address + 1
        return first + min(99, count // 2), first + min(198, count - 1)

    @property
    def nfs_rule(self) -> str:
        return f'rule family="ipv4" source address="{self.subnet}" service name="nfs" accept'

    def validate(self) -> None:
        net = ipaddress.ip_network(self.subnet, strict=True)
        node = ipaddress.ip_address(self.node_ip)
        if net.version != 4 or node not in net or node == net.network_address or str(node) == self.gateway:
            raise SnoError(f"node IP {self.node_ip} must be a host address of {self.subnet} other than the gateway")
        if not re.fullmatch(r"[0-9a-f]{2}(:[0-9a-f]{2}){5}", self.node_mac):
            raise SnoError("node MAC must be lower-case colon-separated hex")
        for label, value in (("cluster name", self.name), ("hostname", self.hostname)):
            if not re.fullmatch(r"[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?", value):
                raise SnoError(f"{label} {value!r} is not a DNS label")
        if not re.fullmatch(r"[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?", self.base_domain):
            raise SnoError(f"base domain {self.base_domain!r} is not a DNS name")
        if len(self.bridge) > 15:
            raise SnoError("bridge names are limited to 15 characters")
        for value in (self.network, self.vm):
            if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_.-]*", value):
                raise SnoError(f"libvirt object name {value!r} has unsupported characters")
        start, end = self.dhcp_range
        if start <= node <= end:
            raise SnoError(f"node IP {self.node_ip} falls inside the DHCP pool {start}-{end}")
        if self.vcpus < 8 or self.memory_mib < 16384 or self.disk_gib < 120:
            raise SnoError("Single Node OpenShift needs at least 8 vCPU, 16 GiB memory and 120 GiB disk")


# ---------------------------------------------------------------- rendering

def owner_metadata() -> str:
    return f"<metadata><sno:owner xmlns:sno={quoteattr(OWNER_NS)}>{OWNER_TAG}</sno:owner></metadata>"


def render_network_xml(cfg: Config) -> str:
    """Dedicated NAT network: DHCP reservation by MAC, api/api-int host records,
    wildcard *.apps, and the cluster domain registered with systemd-resolved
    (split DNS for that domain only). Other names go to the host resolver, so
    VPN-only names resolve inside the cluster through the host."""
    d = cfg.cluster_domain
    pool_start, pool_end = cfg.dhcp_range
    return "\n".join([
        "<network xmlns:dnsmasq='http://libvirt.org/schemas/network/dnsmasq/1.0'>",
        f"  <name>{escape(cfg.network)}</name>",
        f"  {owner_metadata()}",
        "  <forward mode='nat'><nat><port start='1024' end='65535'/></nat></forward>",
        f"  <bridge name={quoteattr(cfg.bridge)} stp='on' delay='0'/>",
        f"  <domain name={quoteattr(d)} localOnly='yes' register='yes'/>",
        "  <dns>",
        f"    <host ip={quoteattr(cfg.node_ip)}>",
        f"      <hostname>api.{escape(d)}</hostname>",
        f"      <hostname>api-int.{escape(d)}</hostname>",
        f"      <hostname>{escape(cfg.hostname)}.{escape(d)}</hostname>",
        "    </host>",
        "  </dns>",
        f"  <ip address={quoteattr(cfg.gateway)} netmask={quoteattr(cfg.netmask)}>",
        "    <dhcp>",
        f"      <range start={quoteattr(str(pool_start))} end={quoteattr(str(pool_end))}/>",
        f"      <host mac={quoteattr(cfg.node_mac)} name={quoteattr(cfg.hostname)} ip={quoteattr(cfg.node_ip)}/>",
        "    </dhcp>",
        "  </ip>",
        "  <dnsmasq:options>",
        f"    <dnsmasq:option value={quoteattr(f'address=/apps.{d}/{cfg.node_ip}')}/>",
        "  </dnsmasq:options>",
        "</network>",
        "",
    ])


def render_domain_xml(cfg: Config) -> str:
    """One VM: host-passthrough CPU (nested virtualization for sandboxed
    runtimes), root disk first in boot order so the empty disk falls through
    to the agent ISO once and the installed disk boots afterwards, a second
    disk with a stable serial for LVM Storage."""
    return "\n".join([
        "<domain type='kvm'>",
        f"  <name>{escape(cfg.vm)}</name>",
        f"  {owner_metadata()}",
        f"  <memory unit='MiB'>{cfg.memory_mib}</memory>",
        f"  <vcpu placement='static'>{cfg.vcpus}</vcpu>",
        "  <os><type arch='x86_64' machine='q35'>hvm</type><boot dev='hd'/><boot dev='cdrom'/></os>",
        "  <features><acpi/><apic/></features>",
        "  <cpu mode='host-passthrough' check='none' migratable='on'/>",
        "  <clock offset='utc'/>",
        "  <on_poweroff>destroy</on_poweroff><on_reboot>restart</on_reboot><on_crash>destroy</on_crash>",
        "  <devices>",
        "    <disk type='file' device='disk'>",
        "      <driver name='qemu' type='qcow2' discard='unmap'/>",
        f"      <source file={quoteattr(str(cfg.root_disk))}/>",
        "      <target dev='vda' bus='virtio'/>",
        "      <serial>aisdlc-root</serial>",
        "    </disk>",
        "    <disk type='file' device='disk'>",
        "      <driver name='qemu' type='qcow2' discard='unmap'/>",
        f"      <source file={quoteattr(str(cfg.lvms_disk))}/>",
        "      <target dev='vdb' bus='virtio'/>",
        "      <serial>aisdlc-lvms</serial>",
        "    </disk>",
        "    <disk type='file' device='cdrom'>",
        "      <driver name='qemu' type='raw'/>",
        f"      <source file={quoteattr(str(cfg.iso))}/>",
        "      <target dev='sda' bus='sata'/>",
        "      <readonly/>",
        "    </disk>",
        "    <interface type='network'>",
        f"      <mac address={quoteattr(cfg.node_mac)}/>",
        f"      <source network={quoteattr(cfg.network)}/>",
        "      <model type='virtio'/>",
        "    </interface>",
        "    <serial type='pty'><target port='0'/></serial>",
        "    <console type='pty'><target type='serial' port='0'/></console>",
        "    <graphics type='vnc' autoport='yes' listen='127.0.0.1'/>",
        "    <video><model type='virtio'/></video>",
        "    <rng model='virtio'><backend model='random'>/dev/urandom</backend></rng>",
        "  </devices>",
        "</domain>",
        "",
    ])


def render_install_config(cfg: Config, pull_secret: str, ssh_public_key: str) -> str:
    """JSON is valid YAML for the installer; JSON encoding avoids quoting
    pitfalls with the pull secret."""
    document = {
        "apiVersion": "v1",
        "baseDomain": cfg.base_domain,
        "metadata": {"name": cfg.name},
        "compute": [{"name": "worker", "replicas": 0, "architecture": "amd64", "hyperthreading": "Enabled"}],
        "controlPlane": {"name": "master", "replicas": 1, "architecture": "amd64", "hyperthreading": "Enabled"},
        "networking": {
            "networkType": "OVNKubernetes",
            "machineNetwork": [{"cidr": cfg.subnet}],
            "clusterNetwork": [{"cidr": "10.128.0.0/14", "hostPrefix": 23}],
            "serviceNetwork": ["172.30.0.0/16"],
        },
        "platform": {"none": {}},
        "pullSecret": pull_secret,
        "sshKey": ssh_public_key.strip(),
    }
    return json.dumps(document, indent=2) + "\n"


def render_agent_config(cfg: Config) -> dict:
    return {
        "apiVersion": "v1beta1",
        "kind": "AgentConfig",
        "metadata": {"name": cfg.name},
        "rendezvousIP": cfg.node_ip,
        "hosts": [{
            "hostname": cfg.hostname,
            "role": "master",
            "interfaces": [{"name": "enp1s0", "macAddress": cfg.node_mac}],
            "rootDeviceHints": {"deviceName": "/dev/vda"},
        }],
    }


def render_exports(cfg: Config) -> str:
    # all_squash: every client user maps to nobody, so no remote root on the
    # host filesystem and any pod UID (OpenShift assigns random UIDs) can write.
    return (f"{EXPORTS_HEADER}\n"
            f"{cfg.nfs_dir} {cfg.subnet}(rw,sync,no_subtree_check,all_squash,anonuid=65534,anongid=65534)\n")


def load_lock(path: Path = LOCK_PATH) -> dict:
    """The pins. `tools` entries use the entry shape of tools/install-tools.lock.json
    (version, url, sha256 of the archive, member, binarySha256 of the extracted
    binary); `operators.lvms` uses openshift up's Subscription options
    (installPlanApproval, startingCSV) and is validated by openshift up's own
    rule; `images` maps names to digest references like the
    deploy/inventory-remediation lock."""
    lock = json.loads(path.read_text())
    if lock.get("schema") != "ai-sdlc.local-sno-lock/v2":
        raise SnoError(f"{path}: unexpected lock schema")
    version = lock["openshift"]["version"]
    if set(lock["tools"]) != {"openshift-install", "oc"}:
        raise SnoError(f"{path}: tools must pin exactly openshift-install and oc")
    for name, entry in lock["tools"].items():
        if set(entry) != {"version", "url", "sha256", "member", "binarySha256"}:
            raise SnoError(f"{name}: a tool entry has version, url, sha256, member and binarySha256")
        if not entry["url"].startswith("https://mirror.openshift.com/"):
            raise SnoError(f"{name}: only mirror.openshift.com artifacts are allowed")
        if not all(re.fullmatch(r"[0-9a-f]{64}", entry[key]) for key in ("sha256", "binarySha256")):
            raise SnoError(f"{name}: missing SHA-256")
        if entry["version"] != version or f"/{version}/" not in entry["url"]:
            raise SnoError(f"{name}: URL does not match the pinned version")
        if entry["member"] != name:
            raise SnoError(f"{name}: the archive member must be the binary itself")
    lvms = lock["operators"]["lvms"]
    try:
        openshift_up._subscription_options(lvms, "operators.lvms", lvms["package"])
    except ValueError as error:
        raise SnoError(f"{path}: {error}") from None
    for name, image in lock["images"].items():
        if not re.fullmatch(r"[^@\s]+@sha256:[0-9a-f]{64}", image):
            raise SnoError(f"image {name} must be pinned by digest")
    return lock


FIREWALL_SCOPES = (("runtime", []), ("permanent", ["--permanent"]))
NFS_NAMESPACE = "ai-sdlc-nfs-provisioner"
NFS_STORAGECLASS = "nfs-rwx"
LVMS_STORAGECLASS = "lvms-vg1"
NFS_PROVISIONER = "ai-sdlc.local/nfs-subdir"
LVMS_NAMESPACE = "openshift-storage"


def lvms_operator_manifests(lock: dict) -> list[dict]:
    op = lock["operators"]["lvms"]
    return [
        {"apiVersion": "v1", "kind": "Namespace",
         "metadata": {"name": LVMS_NAMESPACE, "labels": {"openshift.io/cluster-monitoring": "true", OWNER_TAG: "true"}}},
        {"apiVersion": "operators.coreos.com/v1", "kind": "OperatorGroup",
         "metadata": {"name": "openshift-storage-operatorgroup", "namespace": LVMS_NAMESPACE},
         "spec": {"targetNamespaces": [LVMS_NAMESPACE]}},
        {"apiVersion": "operators.coreos.com/v1alpha1", "kind": "Subscription",
         "metadata": {"name": "lvms", "namespace": LVMS_NAMESPACE},
         # openshift up's own options: installPlanApproval (Automatic by default) and startingCSV.
         "spec": {"name": op["package"], "channel": op["channel"], "source": op["source"],
                  "sourceNamespace": "openshift-marketplace", **openshift_up.subscription_options(op)}},
    ]


def lvms_cluster_manifest() -> dict:
    return {
        "apiVersion": "lvm.topolvm.io/v1alpha1", "kind": "LVMCluster",
        "metadata": {"name": "lvmcluster", "namespace": LVMS_NAMESPACE},
        "spec": {"storage": {"deviceClasses": [{
            "name": "vg1",
            "default": True,
            "fstype": "xfs",
            "deviceSelector": {"paths": ["/dev/disk/by-id/virtio-aisdlc-lvms"]},
            "thinPoolConfig": {"name": "thin-pool-1", "sizePercent": 90, "overprovisionRatio": 10},
        }]}},
    }


def nfs_provisioner_manifests(cfg: Config, lock: dict) -> list[dict]:
    """nfs-subdir-external-provisioner under restricted-v2: its root share is
    mounted through a static PV/PVC (restricted-v2 forbids inline nfs volumes),
    so no extra SCC is granted."""
    ns, sa = NFS_NAMESPACE, "nfs-provisioner"
    labels = {"app": "nfs-provisioner", OWNER_TAG: "true"}
    restricted = {"allowPrivilegeEscalation": False, "capabilities": {"drop": ["ALL"]},
                  "runAsNonRoot": True, "seccompProfile": {"type": "RuntimeDefault"}}
    return [
        {"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": ns, "labels": {OWNER_TAG: "true"}}},
        {"apiVersion": "v1", "kind": "ServiceAccount", "metadata": {"name": sa, "namespace": ns}},
        {"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "ClusterRole",
         "metadata": {"name": "ai-sdlc-nfs-provisioner", "labels": {OWNER_TAG: "true"}},
         "rules": [
             {"apiGroups": [""], "resources": ["persistentvolumes"], "verbs": ["get", "list", "watch", "create", "delete"]},
             {"apiGroups": [""], "resources": ["persistentvolumeclaims"], "verbs": ["get", "list", "watch", "update"]},
             {"apiGroups": ["storage.k8s.io"], "resources": ["storageclasses"], "verbs": ["get", "list", "watch"]},
             {"apiGroups": [""], "resources": ["events"], "verbs": ["create", "update", "patch"]},
         ]},
        {"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "ClusterRoleBinding",
         "metadata": {"name": "ai-sdlc-nfs-provisioner", "labels": {OWNER_TAG: "true"}},
         "subjects": [{"kind": "ServiceAccount", "name": sa, "namespace": ns}],
         "roleRef": {"kind": "ClusterRole", "name": "ai-sdlc-nfs-provisioner", "apiGroup": "rbac.authorization.k8s.io"}},
        {"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "Role",
         "metadata": {"name": "leader-election", "namespace": ns},
         "rules": [
             {"apiGroups": [""], "resources": ["endpoints"], "verbs": ["get", "list", "watch", "create", "update", "patch"]},
             {"apiGroups": ["coordination.k8s.io"], "resources": ["leases"], "verbs": ["get", "list", "watch", "create", "update", "patch"]},
         ]},
        {"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "RoleBinding",
         "metadata": {"name": "leader-election", "namespace": ns},
         "subjects": [{"kind": "ServiceAccount", "name": sa, "namespace": ns}],
         "roleRef": {"kind": "Role", "name": "leader-election", "apiGroup": "rbac.authorization.k8s.io"}},
        {"apiVersion": "v1", "kind": "PersistentVolume",
         "metadata": {"name": "ai-sdlc-nfs-provisioner-root", "labels": {OWNER_TAG: "true"}},
         "spec": {"capacity": {"storage": "1Gi"}, "accessModes": ["ReadWriteMany"],
                  "persistentVolumeReclaimPolicy": "Retain", "storageClassName": "",
                  "mountOptions": ["nfsvers=4.2"],
                  "nfs": {"server": cfg.gateway, "path": str(cfg.nfs_dir)},
                  "claimRef": {"namespace": ns, "name": "nfs-root"}}},
        {"apiVersion": "v1", "kind": "PersistentVolumeClaim",
         "metadata": {"name": "nfs-root", "namespace": ns},
         "spec": {"accessModes": ["ReadWriteMany"], "storageClassName": "", "volumeName": "ai-sdlc-nfs-provisioner-root",
                  "resources": {"requests": {"storage": "1Gi"}}}},
        {"apiVersion": "apps/v1", "kind": "Deployment",
         "metadata": {"name": "nfs-provisioner", "namespace": ns, "labels": labels},
         "spec": {"replicas": 1, "strategy": {"type": "Recreate"},
                  "selector": {"matchLabels": {"app": "nfs-provisioner"}},
                  "template": {"metadata": {"labels": labels}, "spec": {
                      "serviceAccountName": sa,
                      "securityContext": {"runAsNonRoot": True, "seccompProfile": {"type": "RuntimeDefault"}},
                      "containers": [{
                          "name": "provisioner",
                          "image": lock["images"]["nfs-subdir-external-provisioner"],
                          "securityContext": restricted,
                          "env": [{"name": "PROVISIONER_NAME", "value": NFS_PROVISIONER},
                                  {"name": "NFS_SERVER", "value": cfg.gateway},
                                  {"name": "NFS_PATH", "value": str(cfg.nfs_dir)}],
                          "resources": {"requests": {"cpu": "10m", "memory": "32Mi"}, "limits": {"memory": "128Mi"}},
                          "volumeMounts": [{"name": "root", "mountPath": "/persistentvolumes"}],
                      }],
                      "volumes": [{"name": "root", "persistentVolumeClaim": {"claimName": "nfs-root"}}],
                  }}}},
        {"apiVersion": "storage.k8s.io/v1", "kind": "StorageClass",
         "metadata": {"name": NFS_STORAGECLASS, "labels": {OWNER_TAG: "true"}},
         "provisioner": NFS_PROVISIONER, "reclaimPolicy": "Delete", "volumeBindingMode": "Immediate",
         "mountOptions": ["nfsvers=4.2"],
         # No pathPattern: the default directory name includes the unique PV
         # name, so two claims can never share (or delete) one directory.
         "parameters": {"archiveOnDelete": "false"}},
    ]


def as_list(items: Sequence[dict]) -> str:
    return json.dumps({"apiVersion": "v1", "kind": "List", "items": list(items)}, indent=1)


def redact(line: str) -> str:
    return REDACTED if _REDACT_RE.search(line) else line


# ------------------------------------------------------------------ runtime

class Host:
    """Thin command runner; tests replace it. Commands never carry secrets."""

    def __init__(self, dry_run: bool = False, log: Callable[[str], None] = print) -> None:
        self.dry_run = dry_run
        self.log = log

    def run(self, argv: Sequence[str], *, input_text: str | None = None, check: bool = True,
            capture: bool = True, env: dict | None = None, mutate: bool = True, timeout: float | None = 600) -> subprocess.CompletedProcess:
        if mutate and self.dry_run:
            self.log("PLAN: " + " ".join(argv))
            return subprocess.CompletedProcess(list(argv), 0, "", "")
        # A fixed locale: virsh and firewall-cmd output is parsed (Active:, shut off,
        # Using library) and translated catalogs would change it.
        run_env = dict(os.environ if env is None else env, LC_ALL="C", LANG="C")
        result = subprocess.run(list(argv), input=input_text, text=True, capture_output=capture,
                                env=run_env, timeout=timeout, check=False)
        if check and result.returncode != 0:
            detail = (result.stderr or "").strip().splitlines()[-3:] if capture else []
            raise SnoError(f"{argv[0]} {argv[1] if len(argv) > 1 else ''} failed ({result.returncode}): "
                           + " | ".join(redact(line) for line in detail))
        return result

    def probe(self, argv: Sequence[str], **kwargs) -> subprocess.CompletedProcess:
        return self.run(argv, check=False, mutate=False, **kwargs)


def virsh(*args: str) -> list[str]:
    return ["virsh", "-c", LIBVIRT_URI, *args]


def mem_available_kib() -> int:
    for line in Path("/proc/meminfo").read_text().splitlines():
        if line.startswith("MemAvailable:"):
            return int(line.split()[1])
    raise SnoError("MemAvailable missing from /proc/meminfo")


def check_memory(stage: str) -> None:
    available = mem_available_kib()
    if available < LOW_MEMORY_KIB:
        raise SnoError(f"host MemAvailable {available // 1024} MiB is below 3 GiB at {stage}; stopping")


def is_owned_xml(xml: str) -> bool:
    """True only when the top-level <metadata> holds our exact owner element."""
    try:
        root = ET.fromstring(xml)
    except ET.ParseError:
        return False
    owners = root.findall(f"metadata/{{{OWNER_NS}}}owner")
    return len(owners) == 1 and (owners[0].text or "").strip() == OWNER_TAG


def referenced_files(xml: str) -> set[str]:
    try:
        root = ET.fromstring(xml)
    except ET.ParseError:
        return set()
    return {source.get("file") for source in root.findall("devices/disk/source") if source.get("file")}


class LocalSno:
    def __init__(self, cfg: Config, host: Host, lock: dict) -> None:
        self.cfg = cfg
        self.kept: list[str] = []
        self.host = host
        self.lock = lock
        self.log = host.log

    # ---- state
    def state(self) -> dict:
        try:
            return json.loads(self.cfg.state_file.read_text())
        except FileNotFoundError:
            return {"created": {}}

    def record(self, key: str, value=True) -> None:
        if self.host.dry_run:
            return
        data = self.state()
        data.setdefault("created", {})[key] = value
        self.cfg.state_dir.mkdir(parents=True, exist_ok=True, mode=0o700)
        write_private(self.cfg.state_file, json.dumps(data, indent=2) + "\n")

    def forget(self, key: str) -> None:
        """Retire a creation record once the object is gone, so a later object at
        the same path is not mistaken for ours."""
        if self.host.dry_run or key not in self.created():
            return
        data = self.state()
        data["created"].pop(key, None)
        write_private(self.cfg.state_file, json.dumps(data, indent=2) + "\n")

    def created(self) -> dict:
        return self.state().get("created", {})

    def record_file(self, path: Path) -> None:
        files = set(self.created().get("files", []))
        files.add(str(path))
        self.record("files", sorted(files))

    def owns_file(self, path: Path, domain_xml: str = "") -> bool:
        """A file is ours when `up` recorded creating it, or when it is a disk of
        the VM whose ownership metadata was verified."""
        return str(path) in self.created().get("files", []) or str(path) in referenced_files(domain_xml)

    def identity(self) -> dict:
        cfg = self.cfg
        return {"name": cfg.name, "base_domain": cfg.base_domain, "network": cfg.network, "bridge": cfg.bridge,
                "subnet": cfg.subnet, "node_ip": cfg.node_ip, "node_mac": cfg.node_mac, "vm": cfg.vm,
                "images_dir": str(cfg.images_dir), "nfs_dir": str(cfg.nfs_dir),
                "exports_file": str(cfg.exports_file), "firewalld_zone": cfg.firewalld_zone}

    def check_identity(self) -> None:
        """The recorded installation's identity must match these options; a
        different subnet or name would make up and down act on other objects."""
        recorded = self.state().get("config")
        if recorded is None:
            return
        drift = sorted(k for k, v in self.identity().items() if recorded.get(k) != v)
        if drift:
            raise SnoError("options differ from the recorded installation (" + ", ".join(drift)
                           + f"); rerun with the values in {self.cfg.state_file}")

    def remember_identity(self) -> None:
        if self.host.dry_run or "config" in self.state():
            return
        data = self.state()
        data["config"] = self.identity()
        self.cfg.state_dir.mkdir(parents=True, exist_ok=True, mode=0o700)
        write_private(self.cfg.state_file, json.dumps(data, indent=2) + "\n")

    # ---- tools
    def tool_dir(self) -> Path:
        return self.cfg.cache_dir / self.lock["openshift"]["version"]

    def tool(self, name: str) -> Path:
        return self.tool_dir() / name

    def ensure_tools(self) -> None:
        """Download each pinned tool archive, check its SHA-256, extract the one
        member and check the binary's pinned SHA-256 (as tools/install.py does
        for install-tools.lock.json). A cached binary is reused only while it
        still has the pinned digest."""
        tdir = self.tool_dir()
        for name, entry in self.lock["tools"].items():
            if self.cached_tool_ok(name, entry):
                continue
            if self.host.dry_run:
                self.log(f"PLAN: download {entry['url']} and verify sha256 {entry['sha256']}")
                continue
            tdir.mkdir(parents=True, exist_ok=True)
            with tempfile.TemporaryDirectory(dir=tdir) as tmp:
                archive = Path(tmp) / "archive.tar.gz"
                self.log(f"downloading {entry['url']}")
                digest = download(entry["url"], archive)
                if digest != entry["sha256"]:
                    raise SnoError(f"{name}: SHA-256 mismatch (got {digest}, pinned {entry['sha256']})")
                extracted = Path(tmp) / name
                with tarfile.open(archive) as tar:
                    member = tar.getmember(entry["member"])
                    if not member.isfile():
                        raise SnoError(f"{name}: {entry['member']} is not a regular file in the archive")
                    with tar.extractfile(member) as source, open(extracted, "wb") as out:
                        shutil.copyfileobj(source, out)
                if file_sha256(extracted) != entry["binarySha256"]:
                    raise SnoError(f"{name}: the extracted binary does not match the pinned binarySha256")
                os.chmod(extracted, 0o755)
                os.replace(extracted, self.tool(name))
        if not self.host.dry_run:
            out = self.host.probe([str(self.tool("openshift-install")), "version"]).stdout
            if self.lock["openshift"]["releaseImage"] not in out:
                raise SnoError("openshift-install does not embed the pinned release image")

    def cached_tool_ok(self, name: str, entry: dict) -> bool:
        path = self.tool(name)
        if not path.is_file():
            return False
        if file_sha256(path) != entry["binarySha256"]:
            self.log(f"cached {name} does not match its pinned binarySha256; downloading again")
            return False
        return True

    def oc(self, *args: str, input_text: str | None = None, check: bool = True, mutate: bool = True,
           timeout: float | None = 300) -> subprocess.CompletedProcess:
        env = dict(os.environ, KUBECONFIG=str(self.cfg.kubeconfig))
        argv = [str(self.tool("oc")), *args]
        if mutate:
            return self.host.run(argv, input_text=input_text, check=check, env=env, timeout=timeout)
        return self.host.run(argv, input_text=input_text, check=check, env=env, mutate=False, timeout=timeout)

    # ---- preflight
    def preflight(self) -> None:
        self.cfg.validate()
        if os.geteuid() != 0:
            raise SnoError("run as root: it manages system libvirt, NFS exports and firewalld")
        for binary in ("virsh", "qemu-img", "firewall-cmd", "exportfs", "ssh-keygen", "systemctl"):
            if shutil.which(binary) is None:
                raise SnoError(f"{binary} not found")
        if not Path("/dev/kvm").exists():
            raise SnoError("/dev/kvm is missing")
        nested = Path("/sys/module/kvm_amd/parameters/nested")
        if not nested.exists():
            nested = Path("/sys/module/kvm_intel/parameters/nested")
        if nested.exists() and nested.read_text().strip() not in ("1", "Y"):
            self.log("WARNING: nested virtualization is off; /dev/kvm will be missing inside the node")
        if self.host.probe(["systemctl", "is-active", "systemd-resolved"]).stdout.strip() != "active":
            raise SnoError("systemd-resolved must be active: libvirt registers the cluster domain with it (split DNS)")
        version = re.search(r"Using library: libvirt (\d+)\.(\d+)", self.host.probe(virsh("version")).stdout)
        if not version or (int(version.group(1)), int(version.group(2))) < (10, 1):
            raise SnoError("libvirt 10.1 or newer is required (<domain register='yes'> split DNS)")
        check_memory("preflight")
        if not self.vm_exists():
            needed = self.cfg.memory_mib * 1024 + LOW_MEMORY_KIB
            if mem_available_kib() < needed:
                raise SnoError(f"MemAvailable is below the VM memory plus 3 GiB headroom ({needed // 1024} MiB)")
            if self.cfg.pull_secret is None or not self.cfg.pull_secret.is_file():
                raise SnoError("--pull-secret FILE is required to create the cluster")
        self.check_subnet_free()

    def check_subnet_free(self) -> None:
        if self.network_exists():
            return
        routes = self.host.probe(["ip", "-4", "route", "show", "table", "main"]).stdout
        target = ipaddress.ip_network(self.cfg.subnet)
        for line in routes.splitlines():
            word = line.split()[0] if line.split() else ""
            if word in ("default",) or "/" not in word:
                continue
            if ipaddress.ip_network(word, strict=False).overlaps(target):
                raise SnoError(f"{self.cfg.subnet} overlaps an existing route ({word}); pick --subnet")

    # ---- libvirt
    def inventory(self, kind: str) -> set[str]:
        """Names from a successful libvirt listing. A failed listing is an error:
        absence is never inferred from a failed lookup."""
        command = virsh("list", "--all", "--name") if kind == "domain" else virsh("net-list", "--all", "--name")
        result = self.host.probe(command)
        if result.returncode != 0:
            raise SnoError(f"cannot list libvirt {kind}s (virsh exit {result.returncode}); nothing was changed")
        return {line.strip() for line in result.stdout.splitlines() if line.strip()}

    def vm_exists(self) -> bool:
        return self.cfg.vm in self.inventory("domain")

    def network_exists(self) -> bool:
        return self.cfg.network in self.inventory("network")

    def unlink_detached(self, path: Path) -> None:
        """Delete a VM disk only once a fresh, successful inventory shows the
        domain is gone."""
        if self.vm_exists():
            raise SnoError(f"{self.cfg.vm} is still defined; {path} is kept")
        path.unlink()

    def assert_owned(self, kind: str, name: str) -> None:
        cmd = virsh("dumpxml" if kind == "domain" else "net-dumpxml", name)
        xml = self.host.probe(cmd).stdout
        if not is_owned_xml(xml):
            raise SnoError(f"libvirt {kind} {name} exists but was not created by local-sno; refusing to touch it")

    def ensure_network(self) -> None:
        if self.network_exists():
            self.assert_owned("network", self.cfg.network)
        else:
            with tempfile.NamedTemporaryFile("w", suffix=".xml", delete=False) as handle:
                handle.write(render_network_xml(self.cfg))
            try:
                self.host.run(virsh("net-define", handle.name))
            finally:
                os.unlink(handle.name)
            self.record("network", self.cfg.network)
        info = self.host.probe(virsh("net-info", self.cfg.network)).stdout
        if self.host.dry_run or not re.search(r"^Active:\s+yes", info, re.MULTILINE):
            self.host.run(virsh("net-start", self.cfg.network))
        self.host.run(virsh("net-autostart", self.cfg.network))

    def ensure_vm(self) -> None:
        if self.vm_exists():
            self.assert_owned("domain", self.cfg.vm)
            state = self.host.probe(virsh("domstate", self.cfg.vm)).stdout.strip()
            if state != "running":
                check_memory("VM start")
                self.host.run(virsh("start", self.cfg.vm))
            return
        self.ensure_images_dir()
        for disk, size in ((self.cfg.root_disk, self.cfg.disk_gib), (self.cfg.lvms_disk, self.cfg.lvms_disk_gib)):
            if disk.exists() and not self.owns_file(disk):
                raise SnoError(f"{disk} exists but was not created by local-sno; refusing to reuse it")
            if not disk.exists():
                self.host.run(["qemu-img", "create", "-q", "-f", "qcow2", str(disk), f"{size}G"])
                self.record_file(disk)
        with tempfile.NamedTemporaryFile("w", suffix=".xml", delete=False) as handle:
            handle.write(render_domain_xml(self.cfg))
        try:
            self.host.run(virsh("define", handle.name))
        finally:
            os.unlink(handle.name)
        self.record("vm", self.cfg.vm)
        check_memory("VM start")
        self.host.run(virsh("start", self.cfg.vm))

    def ensure_images_dir(self) -> None:
        if not self.cfg.images_dir.exists():
            self.make_dir(self.cfg.images_dir, 0o711)
            self.record("images_dir", str(self.cfg.images_dir))

    def make_dir(self, path: Path, mode: int) -> None:
        if self.host.dry_run:
            if not path.exists():
                self.log(f"PLAN: mkdir -m {mode:o} {path}")
            return
        path.mkdir(parents=True, exist_ok=True)
        os.chmod(path, mode)

    # ---- NFS
    def ensure_nfs(self) -> None:
        cfg = self.cfg
        if cfg.nfs_dir.exists() and not (cfg.nfs_dir / NFS_MARKER).exists():
            raise SnoError(f"{cfg.nfs_dir} exists without the local-sno marker; refusing to export it")
        # Every ownership precondition is checked before the first change.
        wanted = render_exports(cfg)
        current = cfg.exports_file.read_text() if cfg.exports_file.exists() else None
        if current is not None and not current.startswith(EXPORTS_HEADER):
            raise SnoError(f"{cfg.exports_file} exists and is not owned by local-sno")
        if not cfg.nfs_dir.exists():
            self.make_dir(cfg.nfs_dir, 0o775)
            if not self.host.dry_run:
                (cfg.nfs_dir / NFS_MARKER).write_text("owned by ai-sdlc deploy/local-sno\n")
                os.chown(cfg.nfs_dir, 65534, 65534)
            self.record("nfs_dir", str(cfg.nfs_dir))
        if current != wanted:
            if self.host.dry_run:
                self.log(f"PLAN: write {cfg.exports_file}: {wanted.splitlines()[1]}")
            else:
                cfg.exports_file.parent.mkdir(parents=True, exist_ok=True)
                cfg.exports_file.write_text(wanted)
                os.chmod(cfg.exports_file, 0o644)
            self.record("exports_file", str(cfg.exports_file))
        if self.host.probe(["systemctl", "is-enabled", "nfs-server"]).stdout.strip() != "enabled":
            self.host.run(["systemctl", "enable", "--now", "nfs-server"])
            self.record("nfs_server_enabled")
        elif self.host.probe(["systemctl", "is-active", "nfs-server"]).stdout.strip() != "active":
            self.host.run(["systemctl", "start", "nfs-server"])
        self.host.run(["exportfs", "-ra"])
        self.ensure_firewall()

    def ensure_firewall(self) -> None:
        """NFSv4 (2049/tcp) from the cluster network only, as a rich rule in the
        libvirt zone (runtime and permanent, no reload, so runtime rules of
        other zones are untouched)."""
        zone, rule = self.cfg.firewalld_zone, self.cfg.nfs_rule
        # Both scopes get a definitive answer before anything is added.
        present = {label: self.rule_present(zone, rule, scope) for label, scope in FIREWALL_SCOPES}
        for label, scope in FIREWALL_SCOPES:
            if not present[label]:
                self.host.run(["firewall-cmd", *scope, f"--zone={zone}", f"--add-rich-rule={rule}"])
                # Only the exact (zone, rule, scope) entries this tool added are
                # removed by `down`; a rule that already existed stays.
                entries = [e for e in self.created().get("firewall_rules", [])
                           if e != {"zone": zone, "rule": rule, "scope": label}]
                entries.append({"zone": zone, "rule": rule, "scope": label})
                self.record("firewall_rules", entries)

    # ---- installer assets
    def ensure_ssh_key(self) -> str:
        public = Path(str(self.cfg.ssh_key) + ".pub")
        if public.exists() and not self.cfg.ssh_key.exists():
            raise SnoError(f"{public} exists without its private key; remove it or restore the pair")
        if not self.cfg.ssh_key.exists():
            self.make_dir(self.cfg.state_dir, 0o700)
            self.host.run(["ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", f"local-sno@{self.cfg.cluster_domain}",
                           "-f", str(self.cfg.ssh_key)])
            # Each half is tracked (and later retired) on its own.
            self.record_file(self.cfg.ssh_key)
            self.record_file(public)
        if self.host.dry_run and not self.cfg.ssh_key.exists():
            return "ssh-ed25519 PLAN"
        return Path(str(self.cfg.ssh_key) + ".pub").read_text()

    def create_iso(self) -> None:
        cfg = self.cfg
        if self.vm_exists():
            return
        if cfg.iso.exists():
            if self.created().get("iso") != str(cfg.iso):
                raise SnoError(f"{cfg.iso} exists but was not created by local-sno; refusing to reuse it")
            return
        created = self.created()
        for path, key in ((cfg.install_dir, "install_dir"), (cfg.kubeconfig, "kubeconfig"),
                          (cfg.kubeadmin_password, "kubeadmin_password")):
            if path.exists() and not created.get(key):
                raise SnoError(f"{path} exists but was not created by local-sno; refusing to replace it")
        ssh_public = self.ensure_ssh_key()
        if self.host.dry_run:
            self.log(f"PLAN: write install-config.yaml and agent-config.yaml into {cfg.install_dir} (0700) "
                     "and run openshift-install agent create image")
            return
        pull_secret = read_pull_secret(cfg.pull_secret)
        if cfg.install_dir.exists():
            shutil.rmtree(cfg.install_dir)
        cfg.install_dir.mkdir(parents=True, mode=0o700)
        os.chmod(cfg.install_dir, 0o700)
        self.record("install_dir", str(cfg.install_dir))
        try:
            write_private(cfg.install_dir / "install-config.yaml", render_install_config(cfg, pull_secret, ssh_public))
            write_private(cfg.install_dir / "agent-config.yaml", json.dumps(render_agent_config(cfg), indent=2) + "\n")
        finally:
            del pull_secret
        try:
            self.stream([str(self.tool("openshift-install")), "agent", "create", "image",
                         "--dir", str(cfg.install_dir), "--log-level", "info"], timeout=1800)
        finally:
            for name in ("install-config.yaml", "agent-config.yaml"):
                (cfg.install_dir / name).unlink(missing_ok=True)
        for source, target in ((cfg.install_dir / "auth" / "kubeconfig", cfg.kubeconfig),
                               (cfg.install_dir / "auth" / "kubeadmin-password", cfg.kubeadmin_password)):
            shutil.copyfile(source, target)
            os.chmod(target, 0o600)
        self.record("kubeconfig", str(cfg.kubeconfig))
        self.record("kubeadmin_password", str(cfg.kubeadmin_password))
        self.ensure_images_dir()
        shutil.move(str(cfg.install_dir / "agent.x86_64.iso"), cfg.iso)
        os.chmod(cfg.iso, 0o600)
        self.record("iso", str(cfg.iso))

    def stream(self, argv: list[str], timeout: float) -> None:
        """Run the installer, echoing its output with credential lines redacted."""
        if self.host.dry_run:
            self.log("PLAN: " + " ".join(argv))
            return
        deadline = time.monotonic() + timeout
        # The agent installer runs `oc` (base ISO extraction, artifacts): the pinned one comes first.
        env = dict(os.environ, PATH=f"{self.tool_dir()}{os.pathsep}{os.environ.get('PATH', '')}")
        process = subprocess.Popen(argv, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, env=env)
        lines: queue.Queue = queue.Queue()

        def pump() -> None:
            assert process.stdout is not None
            for raw in process.stdout:
                lines.put(raw)
            lines.put(None)

        reader = threading.Thread(target=pump, daemon=True)
        reader.start()
        finished_output = False
        while not finished_output or process.poll() is None:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                process.kill()
                process.wait()
                reader.join(timeout=5)
                if process.stdout is not None:
                    process.stdout.close()
                raise SnoError(f"{' '.join(argv[1:4])} exceeded {int(timeout)} s")
            if finished_output:
                try:
                    process.wait(timeout=min(remaining, 5))
                except subprocess.TimeoutExpired:
                    pass
                continue
            try:
                raw = lines.get(timeout=min(remaining, 5))
            except queue.Empty:
                continue
            if raw is None:
                finished_output = True
            else:
                self.log(redact(raw.rstrip("\n")))
        reader.join(timeout=5)
        if process.stdout is not None:
            process.stdout.close()
        if process.returncode != 0:
            raise SnoError(f"{' '.join(argv[1:4])} failed ({process.returncode})")

    # ---- cluster
    def cluster_available(self) -> bool:
        if not self.cfg.kubeconfig.exists():
            return False
        result = self.oc("get", "clusterversion", "version", "-o",
                         "jsonpath={.status.conditions[?(@.type==\"Available\")].status}",
                         check=False, mutate=False, timeout=30)
        return result.returncode == 0 and result.stdout.strip() == "True"

    def wait_install(self) -> None:
        if self.cluster_available():
            return
        if not (self.cfg.install_dir / ".openshift_install_state.json").exists():
            raise SnoError("the installer state is gone and the cluster is not available; run down and up again")
        self.stream([str(self.tool("openshift-install")), "agent", "wait-for", "install-complete",
                     "--dir", str(self.cfg.install_dir), "--log-level", "info"], timeout=3 * 3600)

    def finish_install(self) -> None:
        """After install-complete: eject and delete the ISO (it embeds the pull
        secret) and drop the installer working directory (its state file holds
        the pull secret too). Kubeconfig and password copies stay 0600."""
        cfg = self.cfg
        if self.host.dry_run:
            self.log(f"PLAN: eject and delete {cfg.iso}; delete {cfg.install_dir}")
            return
        created = self.created()
        if cfg.iso.exists() and created.get("iso") != str(cfg.iso):
            raise SnoError(f"{cfg.iso} was not created by local-sno; it is left in place")
        if cfg.install_dir.exists() and created.get("install_dir") != str(cfg.install_dir):
            raise SnoError(f"{cfg.install_dir} was not created by local-sno; it is left in place")
        if cfg.iso.exists():
            if str(cfg.iso) in self.domain_files():
                self.host.run(virsh("change-media", cfg.vm, "sda", "--eject", "--live", "--config"), check=False)
            if str(cfg.iso) in self.domain_files("--inactive"):
                self.host.run(virsh("change-media", cfg.vm, "sda", "--eject", "--config"), check=False)
            for flags in ((), ("--inactive",)):
                if str(cfg.iso) in self.domain_files(*flags):
                    # Deleting it now would leave the persistent definition pointing at
                    # a missing medium; keep the ISO so a rerun can retry the eject.
                    raise SnoError(f"could not eject {cfg.iso} from {cfg.vm}; it is kept, rerun `up` to retry")
            cfg.iso.unlink()
        self.forget("iso")
        if cfg.install_dir.exists():
            shutil.rmtree(cfg.install_dir)
        self.forget("install_dir")

    def domain_files(self, *flags: str) -> set[str]:
        """Files the domain definition references; a failed query or unparsable
        XML is an error, never an empty set."""
        result = self.host.probe(virsh("dumpxml", *flags, self.cfg.vm))
        if result.returncode != 0:
            raise SnoError(f"virsh dumpxml {' '.join(flags)} {self.cfg.vm} failed; the ISO is kept")
        try:
            root = ET.fromstring(result.stdout)
        except ET.ParseError:
            raise SnoError(f"virsh dumpxml {self.cfg.vm} returned unparsable XML; the ISO is kept") from None
        return {src.get("file") for src in root.findall("devices/disk/source") if src.get("file")}

    def apply(self, items: Sequence[dict]) -> None:
        self.oc("apply", "--server-side", "--field-manager=ai-sdlc-local-sno", "-f", "-", input_text=as_list(items))

    def wait_for(self, what: str, probe: Callable[[], bool], timeout: float, interval: float = 10) -> None:
        if self.host.dry_run:
            self.log(f"PLAN: wait for {what}")
            return
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            if probe():
                self.log(f"ready: {what}")
                return
            check_memory(f"waiting for {what}")
            time.sleep(interval)
        raise SnoError(f"timed out waiting for {what}")

    def ensure_storage(self) -> None:
        manifests = lvms_operator_manifests(self.lock)
        self.apply(manifests)
        subscription = manifests[2]
        if subscription["spec"]["installPlanApproval"] == "Manual":
            self.log("operators.lvms.installPlanApproval is Manual: approve the first InstallPlan of "
                     f"{LVMS_NAMESPACE}/lvms yourself (local-sno never approves an InstallPlan); the wait prints "
                     "the command")
        self.wait_csv(subscription, 1200)
        self.wait_for("LVMCluster API", lambda: self.oc("get", "crd", "lvmclusters.lvm.topolvm.io",
                                                         check=False, mutate=False).returncode == 0, 300)
        self.apply([lvms_cluster_manifest()])
        self.wait_for("lvms-vg1 StorageClass", lambda: self.oc("get", "storageclass", "lvms-vg1",
                                                               check=False, mutate=False).returncode == 0, 900)
        self.apply(nfs_provisioner_manifests(self.cfg, self.lock))
        self.wait_for("NFS provisioner rollout", lambda: self.oc(
            "get", "deployment", "nfs-provisioner", "-n", NFS_NAMESPACE, "-o", "jsonpath={.status.availableReplicas}",
            check=False, mutate=False).stdout.strip() == "1", 600)

    def kube_context(self) -> str:
        """The current context of the installer's kubeconfig (a local read)."""
        result = self.host.probe([str(self.tool("oc")), "config", "current-context",
                                  "--kubeconfig", str(self.cfg.kubeconfig)])
        context = result.stdout.strip()
        if result.returncode != 0 or not context:
            raise SnoError(f"cannot read the current context of {self.cfg.kubeconfig}")
        return context

    def wait_csv(self, subscription: dict, seconds: int) -> None:
        """openshift up's Subscription wait (ResolutionFailed, a Failed CSV, a
        pending InstallPlan with its approve command, a pending upgrade). The
        Subscription is not one openshift up created, so nothing is approved."""
        def sleep(interval: float) -> None:
            check_memory("waiting for the LVM Storage operator")
            time.sleep(interval)

        cluster = openshift_up.Cluster({"kubeconfig": str(self.cfg.kubeconfig), "context": self.kube_context()},
                                       {"kubectl": str(self.tool("oc"))}, sleep=sleep)
        report: dict = {}
        try:
            detail = openshift_up.wait_csv(cluster, subscription, seconds, owner=None, report=report)
            spec = subscription["spec"]
            if spec["installPlanApproval"] == "Manual" and spec.get("startingCSV"):
                # A fixed version: wait_csv accepts any Succeeded CSV, so the
                # installed one must be the pinned one.
                meta = subscription["metadata"]
                current = cluster.get(openshift_up.SUBSCRIPTION, meta["name"], meta["namespace"]) or {}
                installed = (current.get("status") or {}).get("installedCSV")
                if installed != spec["startingCSV"]:
                    raise SnoError(f"Subscription {meta['namespace']}/{meta['name']} installed {installed}, not the "
                                   f"pinned {spec['startingCSV']}; review its InstallPlans")
        except ValueError as error:
            raise SnoError(str(error)) from None
        self.log(f"ready: LVM Storage operator ({detail})")

    # ---- hand-off to ./install.sh openshift up
    def handoff_kubeconfig(self, user: str | None) -> Path:
        """The kubeconfig `openshift up` reads. Without a user it is the 0600
        root copy in the state directory. With one (the sudo caller by default)
        a 0600 copy owned by that user goes to ~user/.kube/, written by a
        process running as that user (runuser, USER_COPY), so a link planted in
        the user's home can only redirect the write to files the user can
        already write.

        Ownership is proven, never assumed: the record is `pending` before the
        first write and becomes `written` with the file's device, inode and
        SHA-256 only after it. A new copy is created no-clobber (a hard link of
        a private temporary file), so a file that appears at the path is never
        overwritten; a refresh or a removal happens only while the file is
        still the regular file local-sno wrote, unchanged. Anything else
        (a pending record with a file present, a changed or replaced file, a
        link) is refused, the file is left in place and the record dropped."""
        if not user:
            return self.cfg.kubeconfig
        try:
            account = pwd.getpwnam(user)
        except KeyError:
            raise SnoError(f"no such user: {user}") from None
        if account.pw_uid == 0:
            return self.cfg.kubeconfig
        target = Path(account.pw_dir) / ".kube" / f"{self.cfg.name}-sno.kubeconfig"
        if not self.cfg.kubeconfig.exists():
            raise SnoError(f"{self.cfg.kubeconfig} does not exist yet; run up first")
        record = self.created().get("user_kubeconfigs", {}).get(str(target))
        if record is not None and not (isinstance(record, dict) and record.get("user") == user):
            self.forget_user_kubeconfig(str(target))
            record = None
        written = record is not None and record.get("state") == "written"
        present = os.path.lexists(target)
        if present and not written:
            self.forget_user_kubeconfig(str(target))
            raise SnoError(f"{target} exists and local-sno cannot prove it wrote it; it is left in place "
                           "(remove it yourself to get a fresh copy)")
        if self.host.dry_run:
            self.log(f"PLAN: write a 0600 copy of the kubeconfig to {target} as {user}")
            return target
        content = self.cfg.kubeconfig.read_text()
        if present:
            identity = self.user_copy(user, "replace", target, record, content)
        else:
            # Pending first: an interrupted write leaves an intent, never proof.
            self.set_user_kubeconfig(str(target), {"user": user, "state": "pending"})
            identity = self.user_copy(user, "create", target, None, content)
        if identity is None:
            self.forget_user_kubeconfig(str(target))
            raise SnoError(f"{target} is not the file local-sno wrote (it appeared, changed or was replaced); "
                           "it is left in place")
        self.set_user_kubeconfig(str(target), {"user": user, "state": "written", **identity})
        return target

    def user_copy(self, user: str, mode: str, target: Path, record: dict | None,
                  content: str | None = None) -> dict | None:
        """Run USER_COPY as `user`. Returns the file identity, or None when the
        script refused because the file is not the one recorded (exit 3)."""
        argv = ["runuser", "-u", user, "--", sys.executable, "-I", "-c", USER_COPY, mode, str(target)]
        if record is not None:
            argv += [str(record.get("sha256")), str(record.get("device")), str(record.get("inode"))]
        result = self.host.run(argv, input_text=content if content is not None else "", check=False)
        if result.returncode == 3:
            return None
        if result.returncode != 0:
            raise SnoError(f"writing or removing {target} as {user} failed ({result.returncode})")
        identity = json.loads(result.stdout or "{}")
        if mode != "remove" and not (isinstance(identity, dict) and set(identity) == {"sha256", "device", "inode"}):
            raise SnoError(f"unexpected answer while writing {target} as {user}")
        return identity

    def remove_user_kubeconfig(self, target: str, record: dict) -> None:
        if self.user_copy(record["user"], "remove", Path(target), record) is None:
            self.log(f"kept: {target} (changed or replaced since local-sno wrote it)")
        self.forget_user_kubeconfig(target)

    def set_user_kubeconfig(self, target: str, record: dict) -> None:
        self.record("user_kubeconfigs", dict(self.created().get("user_kubeconfigs", {}), **{target: record}))

    def forget_user_kubeconfig(self, target: str) -> None:
        recorded = dict(self.created().get("user_kubeconfigs", {}))
        if target in recorded:
            recorded.pop(target)
            self.record("user_kubeconfigs", recorded)

    def openshift_up_fragment(self, kubeconfig: Path, context: str) -> dict:
        return openshift_up_fragment(self.cfg, kubeconfig, context)

    def handoff(self, user: str | None) -> int:
        """Write the invoking user's kubeconfig copy (host files only, the VM and
        the cluster are not changed) and print the openshift up fragment."""
        kubeconfig = self.handoff_kubeconfig(user)
        context = "admin" if self.host.dry_run else self.kube_context()
        print(json.dumps(self.openshift_up_fragment(kubeconfig, context), indent=2))
        return 0

    # ---- commands
    def up(self, wait: bool = True) -> None:
        self.check_identity()
        self.preflight()
        self.remember_identity()
        self.ensure_tools()
        self.ensure_network()
        self.ensure_nfs()
        self.create_iso()
        self.ensure_vm()
        if not wait:
            self.log("VM started; rerun `up` (or `openshift-install agent wait-for install-complete`) to continue")
            return
        if self.host.dry_run:
            self.log("PLAN: openshift-install agent wait-for install-complete; then LVM Storage and the NFS RWX class")
            return
        self.wait_install()
        self.finish_install()
        self.ensure_storage()
        self.log(f"cluster ready: https://api.{self.cfg.cluster_domain}:6443 "
                 f"console https://console-openshift-console.apps.{self.cfg.cluster_domain}")
        self.log(f"KUBECONFIG={self.cfg.kubeconfig} (kubeadmin password file: {self.cfg.kubeadmin_password})")
        user = invoking_user()
        if user:
            try:
                self.log(f"kubeconfig copy for {user}: {self.handoff_kubeconfig(user)} (0600)")
            except SnoError as error:
                self.log(f"WARNING: no kubeconfig copy for {user}: {error}")
        self.log("install ai-sdlc with `./install.sh openshift up --config FILE`; `install.sh handoff` prints the "
                 "fragment that config needs (examples/openshift-local-sno.json is a complete one)")

    def status(self) -> int:
        cfg = self.cfg
        report: dict = {"vm": None, "network": None, "dns": {}, "cluster": None}
        if self.vm_exists():
            report["vm"] = self.host.probe(virsh("domstate", cfg.vm)).stdout.strip()
        if self.network_exists():
            info = self.host.probe(virsh("net-info", cfg.network)).stdout
            report["network"] = "active" if re.search(r"^Active:\s+yes", info, re.MULTILINE) else "inactive"
        for name in (f"api.{cfg.cluster_domain}", f"console-openshift-console.apps.{cfg.cluster_domain}"):
            try:
                report["dns"][name] = socket.gethostbyname(name)
            except OSError:
                report["dns"][name] = None
        report["nfs_export"] = str(cfg.nfs_dir) in self.host.probe(["exportfs", "-v"]).stdout
        if cfg.kubeconfig.exists() and self.tool("oc").exists():
            cv = self.oc("get", "clusterversion", "version", "-o", "json", check=False, mutate=False, timeout=30)
            if cv.returncode == 0:
                data = json.loads(cv.stdout)
                conditions = {c["type"]: c["status"] for c in data["status"].get("conditions", [])}
                report["cluster"] = {"version": data["status"].get("desired", {}).get("version"),
                                     "available": conditions.get("Available"),
                                     "progressing": conditions.get("Progressing")}
                co = json.loads(self.oc("get", "clusteroperators", "-o", "json", mutate=False).stdout)
                bad = []
                for item in co["items"]:
                    conds = {c["type"]: c["status"] for c in item["status"].get("conditions", [])}
                    if conds.get("Available") != "True" or conds.get("Degraded") != "False":
                        bad.append(item["metadata"]["name"])
                report["cluster"]["operators"] = {"total": len(co["items"]), "not_ready": bad}
                scs = json.loads(self.oc("get", "storageclass", "-o", "json", mutate=False).stdout)
                report["cluster"]["storageclasses"] = {
                    sc["metadata"]["name"]: {
                        "default": sc["metadata"].get("annotations", {}).get(
                            "storageclass.kubernetes.io/is-default-class") == "true",
                        "provisioner": sc["provisioner"]} for sc in scs["items"]}
            else:
                report["cluster"] = "unreachable"
        report["access"] = {"api": f"https://api.{cfg.cluster_domain}:6443",
                            "console": f"https://console-openshift-console.apps.{cfg.cluster_domain}",
                            "kubeconfig": str(cfg.kubeconfig), "kubeadmin_password_file": str(cfg.kubeadmin_password),
                            "ssh": f"ssh -i {cfg.ssh_key} core@{cfg.node_ip}"}
        # The configuration fragment of `./install.sh openshift up` for this
        # cluster (status writes nothing: `handoff` writes the user's copy).
        user = invoking_user()
        kubeconfig = cfg.kubeconfig
        recorded = self.created().get("user_kubeconfigs", {})
        copies = [path for path, entry in recorded.items()
                  if user and isinstance(entry, dict) and entry.get("user") == user and entry.get("state") == "written"]
        if copies:
            kubeconfig = Path(copies[0])
        context = None
        if cfg.kubeconfig.exists() and self.tool("oc").exists():
            try:
                context = self.kube_context()
            except SnoError:
                context = None
        report["openshiftUp"] = self.openshift_up_fragment(kubeconfig, context or "admin")
        print(json.dumps(report, indent=2))
        return 0

    def verify(self, probe_url: str) -> int:
        """Acceptance checks: storage classes bind and mount (RWO and RWX), a pod
        reaches the probe URL without credentials, and /dev/kvm exists on the
        node (read-only debug pod)."""
        results: dict = {}
        # A fresh namespace per run: `create` fails rather than adopting an existing
        # one, and only that namespace is deleted afterwards.
        ns = f"local-sno-verify-{time.strftime('%Y%m%d%H%M%S')}"
        image = self.lock["images"]["probe"]
        self.oc("create", "-f", "-", input_text=json.dumps(
            {"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": ns, "labels": {OWNER_TAG: "true"}}}))
        try:
            pvcs = [{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": {"name": name, "namespace": ns},
                     "spec": {"accessModes": [mode], "resources": {"requests": {"storage": "1Gi"}},
                              **({"storageClassName": sc} if sc else {})}}
                    for name, mode, sc in (("rwo", "ReadWriteOnce", None), ("rwx", "ReadWriteMany", NFS_STORAGECLASS))]
            curl = ("set -u; out=$(curl -sS -o /dev/null -w '%{http_code}' --max-time 20 \"$PROBE_URL\" 2>/tmp/err); "
                    "rc=$?; echo \"probe curl_exit=$rc http_code=$out error=$(head -c 160 /tmp/err)\"; "
                    "date > /rwo/ok && date > /rwx/ok && echo storage-write=ok")
            pod = {"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "probe", "namespace": ns},
                   "spec": {"restartPolicy": "Never",
                            "securityContext": {"runAsNonRoot": True, "seccompProfile": {"type": "RuntimeDefault"}},
                            "containers": [{"name": "probe", "image": image, "command": ["/bin/sh", "-c", curl],
                                            "env": [{"name": "PROBE_URL", "value": probe_url}],
                                            "securityContext": {"allowPrivilegeEscalation": False,
                                                                "capabilities": {"drop": ["ALL"]}},
                                            "volumeMounts": [{"name": "rwo", "mountPath": "/rwo"},
                                                             {"name": "rwx", "mountPath": "/rwx"}]}],
                            "volumes": [{"name": "rwo", "persistentVolumeClaim": {"claimName": "rwo"}},
                                        {"name": "rwx", "persistentVolumeClaim": {"claimName": "rwx"}}]}}
            self.apply(pvcs + [pod])
            self.wait_for("probe pod completion", lambda: self.oc(
                "get", "pod", "probe", "-n", ns, "-o", "jsonpath={.status.phase}", check=False,
                mutate=False).stdout.strip() in ("Succeeded", "Failed"), 600, 5)
            logs = self.oc("logs", "probe", "-n", ns, mutate=False).stdout
            results["pod_log"] = [redact(line) for line in logs.splitlines()]
            match = re.search(r"curl_exit=(\d+) http_code=(\d+)", logs)
            if match:
                code, http = int(match.group(1)), match.group(2)
                # 0 with any HTTP status, or a TLS verification failure (60), proves
                # DNS resolution and a TCP/TLS connection to the endpoint.
                results["model_endpoint_reachable"] = code in (0, 35, 51, 58, 60) and (code != 0 or http != "000")
                results["model_endpoint"] = {"curl_exit": code, "http_code": http}
            results["storage_rwo_rwx_write"] = "storage-write=ok" in logs
            phases = self.oc("get", "pvc", "-n", ns, "-o",
                             "jsonpath={range .items[*]}{.metadata.name}={.status.phase}/{.spec.storageClassName} {end}",
                             mutate=False).stdout.split()
            results["pvcs"] = phases
        finally:
            self.oc("delete", "namespace", ns, "--ignore-not-found", "--wait=false", check=False)
        node = self.oc("get", "nodes", "-o", "jsonpath={.items[0].metadata.name}", mutate=False).stdout.strip()
        kvm = self.oc("debug", f"node/{node}", "--quiet", "--", "chroot", "/host", "/bin/sh", "-c",
                      "test -c /dev/kvm && echo kvm=present || echo kvm=absent; grep -c -E 'svm|vmx' /proc/cpuinfo",
                      check=False, mutate=False, timeout=300)
        results["node_dev_kvm"] = "kvm=present" in kvm.stdout
        results["node_debug_output"] = [redact(line) for line in kvm.stdout.splitlines()[-3:]]
        print(json.dumps(results, indent=2))
        ok = results.get("model_endpoint_reachable") and results.get("storage_rwo_rwx_write") and results["node_dev_kvm"]
        return 0 if ok else 1

    def down_plan(self) -> list[tuple[str, Callable[[], None]]]:
        """Ordered removal steps. Each step retires its own creation record right
        after it succeeds, so a later failure never leaves a removed path marked
        as owned (a replacement at that path is then refused on retry)."""
        cfg, steps = self.cfg, []
        self.kept = []
        state = self.created()
        domain_xml = ""
        if self.vm_exists():
            self.assert_owned("domain", cfg.vm)
            domain_xml = self.host.probe(virsh("dumpxml", "--inactive", cfg.vm)).stdout
            steps.append((f"destroy and undefine libvirt domain {cfg.vm}", self.retiring(self.remove_vm, "vm")))
        for path in (cfg.root_disk, cfg.lvms_disk):
            if path.exists():
                if not self.owns_file(path, domain_xml):
                    self.kept.append(f"{path} (not created by local-sno)")
                    continue
                steps.append((f"delete {path}", self.retiring(lambda p=path: self.unlink_detached(p), file=path)))
        if cfg.iso.exists():
            if state.get("iso") != str(cfg.iso):
                self.kept.append(f"{cfg.iso} (not created by local-sno)")
            else:
                steps.append((f"delete {cfg.iso}", self.retiring(lambda: self.unlink_detached(cfg.iso), "iso")))
        if cfg.images_dir.exists() and state.get("images_dir"):
            steps.append((f"remove directory {cfg.images_dir} (kept if anything else is in it)",
                          self.retiring(self.remove_images_dir, "images_dir")))
        if self.network_exists():
            self.assert_owned("network", cfg.network)
            steps.append((f"destroy and undefine libvirt network {cfg.network} (also drops its split-DNS registration)",
                          self.retiring(self.remove_network, "network")))
        scopes = dict(FIREWALL_SCOPES)
        for entry in state.get("firewall_rules", []):
            zone, rule, label = entry["zone"], entry["rule"], entry["scope"]
            scope = scopes[label]
            if self.rule_present(zone, rule, scope):
                steps.append((f"remove {label} firewalld rich rule from zone {zone}: {rule}", self.retiring(
                    lambda s=scope, z=zone, r=rule: self.host.run(
                        ["firewall-cmd", *s, f"--zone={z}", f"--remove-rich-rule={r}"]), rule=entry)))
            else:
                steps.append((f"forget the {label} firewalld rule record (already absent)",
                              self.retiring(lambda: None, rule=entry)))
        if cfg.exports_file.exists():
            if not cfg.exports_file.read_text().startswith(EXPORTS_HEADER):
                raise SnoError(f"{cfg.exports_file} is not owned by local-sno; refusing")
            steps.append((f"delete {cfg.exports_file} and re-export", self.remove_exports))
        elif state.get("exports_reload_pending"):
            steps.append(("re-export (a previous down removed the exports file but the reload failed)",
                          self.reload_exports))
        if cfg.nfs_dir.exists():
            if not (cfg.nfs_dir / NFS_MARKER).exists():
                raise SnoError(f"{cfg.nfs_dir} has no local-sno marker; refusing")
            steps.append((f"delete {cfg.nfs_dir} and every RWX volume in it (once it is no longer exported)",
                          self.retiring(self.remove_share, "nfs_dir")))
        if state.get("nfs_server_enabled"):
            steps.append(("disable and stop nfs-server (local-sno enabled it) unless other exports remain",
                          self.retiring(self.stop_nfs_server, "nfs_server_enabled")))
        for path, key in ((cfg.kubeconfig, "kubeconfig"), (cfg.kubeadmin_password, "kubeadmin_password")):
            if path.exists() and state.get(key):
                steps.append((f"delete {path}", self.retiring(lambda p=path: p.unlink(), key)))
        for target, entry in sorted(state.get("user_kubeconfigs", {}).items()):
            written = isinstance(entry, dict) and entry.get("state") == "written" and isinstance(entry.get("user"), str)
            if written and os.path.lexists(target):
                steps.append((f"delete the kubeconfig copy {target} as {entry['user']} if it is unchanged",
                              lambda t=target, e=entry: self.remove_user_kubeconfig(t, e)))
                continue
            if os.path.lexists(target):
                self.kept.append(f"{target} (an interrupted or unproven write; local-sno cannot prove it wrote it)")
            steps.append((f"forget the kubeconfig copy record {target}",
                          lambda t=target: self.forget_user_kubeconfig(t)))
        for path in (cfg.ssh_key, Path(str(cfg.ssh_key) + ".pub")):
            if path.exists() and str(path) in state.get("files", []):  # a reused key is never recorded
                steps.append((f"delete {path}", self.retiring(lambda p=path: p.unlink(), file=path)))
        if cfg.install_dir.exists() and state.get("install_dir"):
            steps.append((f"delete installer directory {cfg.install_dir}",
                          self.retiring(lambda: shutil.rmtree(cfg.install_dir), "install_dir")))
        if cfg.state_file.exists():
            steps.append((f"delete {cfg.state_file}", lambda: cfg.state_file.unlink()))
        return steps

    def retiring(self, action: Callable[[], object], key: str | None = None, *, file: Path | None = None,
                 rule: dict | None = None) -> Callable[[], None]:
        def step() -> None:
            action()
            if key:
                self.forget(key)
            if file is not None:
                self.record("files", [f for f in self.created().get("files", []) if f != str(file)])
            if rule is not None:
                self.record("firewall_rules", [e for e in self.created().get("firewall_rules", []) if e != rule])
        return step

    def remove_exports(self) -> None:
        # The pending flag survives a failed reload, so a retry reloads even
        # though the file is already gone.
        self.record("exports_reload_pending")
        self.cfg.exports_file.unlink()
        self.forget("exports_file")
        self.reload_exports()

    def reload_exports(self) -> None:
        self.host.run(["exportfs", "-ra"])
        self.forget("exports_reload_pending")

    def remove_share(self) -> None:
        listing = self.host.probe(["exportfs", "-s"])
        if listing.returncode != 0:
            raise SnoError("cannot list NFS exports; the share is kept")
        overlapping = exported_within(listing.stdout, self.cfg.nfs_dir)
        if overlapping:
            raise SnoError(f"{', '.join(overlapping)} is still exported; {self.cfg.nfs_dir} is kept")
        shutil.rmtree(self.cfg.nfs_dir)

    def retire_absent(self) -> None:
        """On a confirmed down, drop records of paths that are already gone, so a
        file created there later is never mistaken for ours."""
        created = self.created()
        files = [f for f in created.get("files", []) if Path(f).exists()]
        if files != created.get("files", files):
            self.record("files", files)
        for key in ("iso", "install_dir", "kubeconfig", "kubeadmin_password", "images_dir", "nfs_dir",
                    "exports_file"):
            value = created.get(key)
            if isinstance(value, str) and not Path(value).exists():
                self.forget(key)

    def remove_network(self) -> None:
        info = self.host.probe(virsh("net-info", self.cfg.network))
        if info.returncode != 0:
            raise SnoError(f"cannot read the state of network {self.cfg.network}; nothing more is removed")
        if re.search(r"^Active:\s+yes", info.stdout, re.MULTILINE):
            self.host.run(virsh("net-destroy", self.cfg.network))
        self.host.run(virsh("net-undefine", self.cfg.network))

    def rule_present(self, zone: str, rule: str, scope: Sequence[str]) -> bool:
        """firewall-cmd --query-rich-rule answers 0 (yes) or 1 (no); anything
        else is an error and stops before any change."""
        result = self.host.probe(["firewall-cmd", *scope, f"--zone={zone}", f"--query-rich-rule={rule}"])
        if result.returncode not in (0, 1):
            label = "permanent" if scope else "runtime"
            raise SnoError(f"firewall-cmd {label} query failed (exit {result.returncode}); nothing was changed")
        return result.returncode == 0

    def remove_vm(self) -> None:
        state = self.host.probe(virsh("domstate", self.cfg.vm))
        if state.returncode != 0:
            raise SnoError(f"cannot read the state of {self.cfg.vm}; nothing more is removed")
        if state.stdout.strip() != "shut off":
            self.host.run(virsh("destroy", self.cfg.vm))
        self.host.run(virsh("undefine", self.cfg.vm))

    def remove_images_dir(self) -> None:
        try:
            self.cfg.images_dir.rmdir()
        except OSError as error:
            if error.errno not in (errno.ENOTEMPTY, errno.EEXIST):
                raise
            self.log(f"kept {self.cfg.images_dir}: it holds files local-sno did not create")

    def stop_nfs_server(self) -> None:
        listing = self.host.probe(["exportfs", "-s"])
        if listing.returncode != 0:
            raise SnoError("cannot list NFS exports; nfs-server is left running (rerun down to retry)")
        if listing.stdout.strip():
            self.log("nfs-server kept: other exports remain")
            return
        self.host.run(["systemctl", "disable", "--now", "nfs-server"])

    def down(self, plan: bool, confirm: str | None) -> int:
        self.check_identity()
        steps = self.down_plan()
        if not steps:
            print("nothing owned by local-sno is present")
            for note in self.kept:
                print(f"kept: {note}")
            return 0
        print("local-sno down would remove:" if plan else "local-sno down removes:")
        for label, _ in steps:
            print(f"  - {label}")
        print(f"kept: binary cache {self.cfg.cache_dir} (verified downloads)")
        for note in self.kept:
            print(f"kept: {note}")
        if plan:
            return 0
        if confirm is None:
            if not sys.stdin.isatty():
                raise SnoError(f"non-interactive down needs --confirm {self.cfg.vm}")
            confirm = input(f"type the VM name ({self.cfg.vm}) to confirm: ").strip()
        if confirm != self.cfg.vm:
            raise SnoError("confirmation does not match; nothing removed")
        if self.cfg.state_file.exists():
            self.retire_absent()
        for label, action in steps:
            self.log(f"removing: {label}")
            action()
        return 0


def exported_within(listing: str, share: Path) -> list[str]:
    """Exports (from `exportfs -s`) equal to or below `share`, compared by path
    components. A line that does not start with an absolute path makes the
    listing uncertain, which is an error (fail closed)."""
    found = []
    share_parts = Path(share).parts
    try:
        # Symlinked parents give one directory two spellings: compare both the
        # listed and the resolved forms.
        share_real = Path(share).resolve(strict=True).parts
    except (OSError, RuntimeError):
        raise SnoError(f"cannot resolve {share}; the share is kept") from None
    for line in listing.splitlines():
        if not line.strip():
            continue
        token = line.split()[0]
        if not token.startswith("/"):
            raise SnoError("unexpected `exportfs -s` output; the share is kept")
        # exportfs escapes spaces and other characters as \ooo octal sequences.
        path = re.sub(r"\\([0-7]{3})", lambda m: chr(int(m.group(1), 8)), token)
        try:
            # strict: a non-strict resolve hides I/O errors on a symlink and
            # would fall back to the lexical form.
            real = Path(path).resolve(strict=True).parts
        except (OSError, RuntimeError):
            raise SnoError(f"cannot resolve exported path {path}; the share is kept") from None
        if Path(path).parts[:len(share_parts)] == share_parts or real[:len(share_real)] == share_real:
            found.append(path)
    return found


# Runs as the target user (runuser): `create TARGET` writes stdin 0600 into a
# new file, no-clobber (a hard link of a private temporary file; ~/.kube is
# created 0700 if missing); `replace|remove TARGET SHA256 DEVICE INODE` act only
# while TARGET is still that regular file with that content. Prints the new
# identity as JSON. Exit 3: refused, the file is not the recorded one.
USER_COPY = """
import errno, hashlib, json, os, stat, sys, tempfile
mode, target = sys.argv[1], sys.argv[2]
def identity(path):
    try:
        fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    except OSError:
        return None
    with os.fdopen(fd, 'rb') as handle:
        info = os.fstat(handle.fileno())
        if not stat.S_ISREG(info.st_mode):
            return None
        return {'sha256': hashlib.sha256(handle.read()).hexdigest(), 'device': info.st_dev, 'inode': info.st_ino}
def refuse(reason):
    print(target + ': ' + reason, file=sys.stderr)
    sys.exit(3)
if mode in ('replace', 'remove'):
    expected = {'sha256': sys.argv[3], 'device': int(sys.argv[4]), 'inode': int(sys.argv[5])}
    if identity(target) != expected:
        refuse('not the file local-sno wrote')
    if mode == 'remove':
        os.unlink(target)
        print('{}')
        sys.exit(0)
directory = os.path.dirname(target)
os.makedirs(directory, mode=0o700, exist_ok=True)
fd, tmp = tempfile.mkstemp(dir=directory, prefix='.ai-sdlc-sno-')
try:
    with os.fdopen(fd, 'w') as out:
        out.write(sys.stdin.read())
    os.chmod(tmp, 0o600)
    if mode == 'create':
        try:
            os.link(tmp, target)
        except FileExistsError:
            refuse('appeared before the write')
    else:
        os.replace(tmp, target)
finally:
    if os.path.lexists(tmp):
        os.unlink(tmp)
print(json.dumps(identity(target)))
"""


def invoking_user() -> str | None:
    """The user behind sudo (SUDO_USER), or None when run directly as root."""
    user = os.environ.get("SUDO_USER")
    return user if user and user != "root" else None


def openshift_up_fragment(cfg: Config, kubeconfig: Path, context: str) -> dict:
    """What differs in an `./install.sh openshift up` configuration for this
    cluster: the rest is the same as on any OpenShift cluster. The node runs
    KVM with nested virtualization (host-passthrough CPU), so the sandbox is
    Kata; on a single node openshift up gives the KataConfig no pool selector
    (the operator installs on the master pool)."""
    return {
        "cluster": f"{cfg.name}-sno",
        "kubeconfig": str(kubeconfig),
        "context": context,
        "storage": {"storageClass": LVMS_STORAGECLASS, "sharedStorageClass": NFS_STORAGECLASS},
        "operators": {"sandbox": {"mode": "kata"}},
        "install": {"runtimeClass": "kata"},
    }


def write_private(path: Path, content: str) -> None:
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w") as handle:
        handle.write(content)
    os.chmod(path, 0o600)


def read_pull_secret(path: Path | None) -> str:
    """Return the pull secret as compact JSON; errors never include content."""
    if path is None:
        raise SnoError("--pull-secret FILE is required")
    try:
        data = json.loads(path.read_text())
    except (OSError, ValueError):
        raise SnoError(f"{path} is not a readable JSON pull secret") from None
    if not isinstance(data, dict) or not isinstance(data.get("auths"), dict) or not data["auths"]:
        raise SnoError(f"{path} has no auths entries")
    return json.dumps(data, separators=(",", ":"))


def file_sha256(path: Path) -> str:
    digest = hashlib.sha256()
    with open(path, "rb") as handle:
        while chunk := handle.read(1 << 20):
            digest.update(chunk)
    return digest.hexdigest()


def download(url: str, target: Path) -> str:
    digest = hashlib.sha256()
    request = urllib.request.Request(url, headers={"User-Agent": "ai-sdlc-local-sno"})
    with urllib.request.urlopen(request, timeout=120) as response, open(target, "wb") as out:
        while chunk := response.read(1 << 20):
            digest.update(chunk)
            out.write(chunk)
    return digest.hexdigest()


def parse_args(argv: Sequence[str]) -> argparse.Namespace:
    defaults = Config()
    parser = argparse.ArgumentParser(prog="deploy/local-sno/install.sh", description=__doc__.split("\n\n")[0])
    parser.add_argument("command", choices=["up", "status", "verify", "down", "handoff"])
    parser.add_argument("--plan", action="store_true", help="print what would change and change nothing")
    parser.add_argument("--no-wait", action="store_true", help="up: return after the VM boots")
    parser.add_argument("--confirm", help="down: the VM name, for non-interactive confirmation")
    parser.add_argument("--user", default=None,
                        help="handoff: write the kubeconfig copy for this user (default: the sudo caller)")
    parser.add_argument("--pull-secret", type=Path, default=os.environ.get("LOCAL_SNO_PULL_SECRET"),
                        help="pull secret file (read, never printed); env LOCAL_SNO_PULL_SECRET")
    parser.add_argument("--probe-url", default="https://models.corp.redhat.com/oai/v1/models",
                        help="verify: URL a pod must reach (no credentials are sent)")
    for field in ("name", "base_domain", "network", "bridge", "subnet", "node_ip", "node_mac", "vm"):
        parser.add_argument("--" + field.replace("_", "-"), default=getattr(defaults, field))
    for field in ("vcpus", "memory_mib", "disk_gib", "lvms_disk_gib"):
        parser.add_argument("--" + field.replace("_", "-"), type=int, default=getattr(defaults, field))
    return parser.parse_args(argv)


def main(argv: Sequence[str] | None = None) -> int:
    args = parse_args(sys.argv[1:] if argv is None else argv)
    cfg = Config(name=args.name, base_domain=args.base_domain, network=args.network, bridge=args.bridge,
                 subnet=args.subnet, node_ip=args.node_ip, node_mac=args.node_mac, vm=args.vm, vcpus=args.vcpus,
                 memory_mib=args.memory_mib, disk_gib=args.disk_gib, lvms_disk_gib=args.lvms_disk_gib,
                 pull_secret=Path(args.pull_secret) if args.pull_secret else None)
    sno = LocalSno(cfg, Host(dry_run=args.plan and args.command == "up",
                             log=lambda m: print(m, flush=True)), load_lock())
    if args.plan and args.command not in ("up", "down"):
        print(f"local-sno: --plan is only supported by up and down; {args.command} is read-only or verifies live",
              file=sys.stderr)
        return 2
    try:
        cfg.validate()
        if args.command == "up":
            sno.up(wait=not args.no_wait)
            return 0
        if args.command == "status":
            return sno.status()
        if args.command == "verify":
            return sno.verify(args.probe_url)
        if args.command == "handoff":
            return sno.handoff(args.user or invoking_user())
        return sno.down(plan=args.plan, confirm=args.confirm)
    except SnoError as error:
        print(f"local-sno: {error}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
