# Local Single Node OpenShift (libvirt, agent-based)

`deploy/local-sno/install.sh` brings up a full Single Node OpenShift (SNO) in a
libvirt/KVM virtual machine on a Linux workstation, from this repository alone
(#1593). It is a local OpenShift test bed for ai-sdlc: real OpenShift admission
(SCCs, restricted-v2), OVN-Kubernetes, the OperatorHub catalog, and a node
with nested virtualization for sandboxed runtimes. It is not OpenShift Local
(CRC): it runs the regular agent-based installer, so the cluster behaves like
the beta clusters, with the same release stream.

```bash
sudo deploy/local-sno/install.sh up --plan --pull-secret ~/Downloads/pull-secret.txt   # read-only preview
sudo deploy/local-sno/install.sh up --pull-secret ~/Downloads/pull-secret.txt          # 60-90 min
sudo deploy/local-sno/install.sh status                                                # JSON summary
sudo deploy/local-sno/install.sh verify                                                # acceptance checks
sudo deploy/local-sno/install.sh handoff                                               # kubeconfig copy + openshift up fragment
sudo deploy/local-sno/install.sh down --plan                                           # what down removes
sudo deploy/local-sno/install.sh down                                                  # asks for the VM name
```

The script is `tools/local_sno.py` (Python standard library only; it imports
`tools/openshift_up.py` for the OLM helpers and the configuration schema of
the hand-off); its unit tests are `tools/test_local_sno.py` and run in the
`local-sno` workflow.

This is cluster provisioning only. ai-sdlc is installed on the SNO with the
same `./install.sh openshift up` as on any OpenShift cluster; only the
configuration fragment described in
[Installing ai-sdlc on the SNO](#installing-ai-sdlc-on-the-sno) differs.

## Prerequisites

- Linux host with KVM, libvirt 10.1 or newer (`virsh`, system URI
  `qemu:///system`; 10.1 added `<domain register='yes'>`), an active
  systemd-resolved (libvirt registers the cluster domain with it), `qemu-img`,
  firewalld, `nfs-utils`, `ssh-keygen`; run as root. `up` checks the libvirt
  version and systemd-resolved before it changes anything.
- Nested virtualization enabled (`/sys/module/kvm_amd/parameters/nested` or
  `kvm_intel` equal to `1`/`Y`) if the node must expose `/dev/kvm`.
- Free resources for the default size: 12 vCPU, 32 GiB memory (plus 3 GiB host
  headroom, checked before the VM starts), 200 GiB root disk and a 120 GiB LVM
  Storage disk (both thin qcow2). OpenShift's SNO minimum is 8 vCPU, 16 GiB and
  120 GiB; smaller values are refused. Use `--vcpus`/`--memory-mib` for
  another size at creation; an existing VM can be resized later with
  `virsh setmaxmem`/`setmem` and `setvcpus --config` while it is shut down,
  then started again.
- A Red Hat pull secret file. It is read by the script and written only into
  the installer's working directory (mode 0700), never printed or logged.

## What `up` does

Every step inspects the current state first, so `up` can be rerun after an
interruption; an existing object without the local-sno ownership marker is
refused rather than reused.

1. **Pinned tools.** Downloads `openshift-install` and `oc` for the version in
   `deploy/local-sno/versions.lock.json` from `mirror.openshift.com`, verifies
   the archive's SHA-256 and the extracted binary's `binarySha256` against the
   lock (the entry format of `tools/install-tools.lock.json`), and checks that
   the installer embeds the pinned release image digest. A cached binary is
   reused only while it still has the pinned `binarySha256`; otherwise the
   archive is downloaded and verified again. Binaries are cached under
   `/root/.cache/ai-sdlc/local-sno/<version>/`.
2. **Network.** Defines and autostarts the libvirt NAT network `ai-sdlc-sno`
   (bridge `virbr-aisdlc`, `192.168.150.0/24`) with:
   - a DHCP reservation of `192.168.150.10` for the VM's MAC address
     (`52:54:00:a1:5d:10`), which is also the agent rendezvous IP;
   - dnsmasq host records for `api.ai-sdlc.sno.lab`, `api-int.ai-sdlc.sno.lab`
     and the node name, and a wildcard `*.apps.ai-sdlc.sno.lab`;
   - `<domain name='ai-sdlc.sno.lab' localOnly='yes' register='yes'/>`: libvirt
     registers that domain with systemd-resolved on the bridge link, so the host
     resolves cluster names through the network's dnsmasq **for that domain
     only**. VPN split DNS and every other name are untouched, and no resolver
     drop-in file is written; the registration disappears with the network.
3. **RWX share.** Creates `/srv/ai-sdlc-sno-nfs` (owned by `nobody`, with an
   ownership marker file), writes `/etc/exports.d/ai-sdlc-local-sno.exports`
   exporting it to `192.168.150.0/24` only with `all_squash` (no remote root on
   the host; any pod UID can write), enables `nfs-server` if it was not enabled
   (recorded, so `down` disables it again), and adds one firewalld rich rule to
   the **libvirt** zone, runtime and permanent:
   `rule family="ipv4" source address="192.168.150.0/24" service name="nfs" accept`.
   No reload is performed (a reload would drop other zones' runtime-only
   rules), no other zone is changed, and LAN or VPN clients cannot reach it.
4. **Agent ISO.** Writes `install-config.yaml` (one control-plane replica,
   zero workers, `platform: none`, machine network `192.168.150.0/24`, OVN-K
   with the default cluster/service networks) and `agent-config.yaml`
   (rendezvous IP, host MAC, root device `/dev/vda`) into
   `/root/.config/ai-sdlc/local-sno/install/` (0700), then runs
   `openshift-install agent create image`. The installer consumes both files;
   any copy left behind is deleted. The kubeconfig and kubeadmin password are
   copied to `/root/.config/ai-sdlc/local-sno/kubeconfig` and
   `kubeadmin-password` (0600). A dedicated SSH key for the `core` user is kept
   next to them. DHCP is used, so `nmstatectl` is not needed.
5. **VM.** Creates the two qcow2 disks under
   `/var/lib/libvirt/images/ai-sdlc-sno/`, defines the domain `ai-sdlc-sno`
   (q35, `host-passthrough` CPU so nested virtualization reaches the node,
   virtio disk/NIC, VNC on 127.0.0.1 only, boot order disk then CD-ROM so the
   empty disk falls through to the ISO once) and starts it.
6. **Install.** Runs `openshift-install agent wait-for install-complete`.
   Installer lines that mention a password are redacted from the output.
7. **Clean-up of installer credentials.** Ejects and deletes the ISO and
   deletes the installer directory: both embed the pull secret.
8. **Storage.** Installs the LVM Storage operator (`lvms-operator`,
   `stable-4.21`, `redhat-operators`, `startingCSV` pinned in the lock, for
   example `lvms-operator.v4.21.2`) and an `LVMCluster` on the second disk
   (`/dev/disk/by-id/virtio-aisdlc-lvms`, thin pool, xfs). Its class
   `lvms-vg1` is the **default RWO** StorageClass. Then the
   nfs-subdir-external-provisioner (image pinned by digest) in
   `ai-sdlc-nfs-provisioner`, providing the **RWX** class `nfs-rwx` for
   ai-sdlc's `sharedStorageClass`. Each volume gets its own directory named
   after the unique PV (no `pathPattern`), so claims never share a directory.

`--no-wait` returns after the VM starts; rerun `up` to resume at the wait.

### Operator subscription (OLM)

`operators.lvms` in the lock takes the same Subscription options as
`openshift up`'s `operators.*`: `installPlanApproval` (`Automatic` or
`Manual`) and `startingCSV`, checked by `openshift up`'s own rule (the CSV must
belong to `lvms-operator`). The wait is `openshift up`'s `wait_csv`: it stops on
`ResolutionFailed` or a `Failed` CSV, prints a pending InstallPlan with the
exact approve command, and reports a pending upgrade. local-sno never approves
an InstallPlan (openshift up approves only Subscriptions it created, and this
one it did not create).

The lock pins `startingCSV`, so a new cluster always starts from the same LVMS
build. The default approval is `Automatic`, the same as `openshift up`'s
default: OLM then applies later `stable-4.21` z-stream updates of LVMS. To
freeze LVMS at the pinned CSV, set `installPlanApproval` to `Manual` before
`up`. Then approve the first InstallPlan yourself while `up` waits. `up`
prints the `oc patch installplan ...` command. With `Manual`, `up` also checks
that the installed CSV is exactly the pinned `startingCSV`, because the wait
alone accepts any CSV that succeeded. Approve later upgrades in the same
way.

### Storage choice

- **RWO:** LVM Storage is Red Hat's supported local-storage operator for
  single-node clusters: dynamic thin provisioning, snapshots and resize on a
  dedicated disk, with no extra node footprint.
- **RWX:** a single node has no in-cluster shared storage that is both light and
  supported: OpenShift Data Foundation needs far more CPU and memory than this
  VM can spare, and LVMS is block/RWO only. A host NFS export over the private
  libvirt network is the smallest dependable RWX option. The provisioner mounts
  the share through a static PV/PVC because restricted-v2 forbids inline `nfs`
  volumes, so no extra SCC is granted; it runs non-root under restricted-v2.
  Workload PVs are NFSv4.2 mounts made by the kubelet. `all_squash` maps every
  client user to `nobody`, which suits OpenShift's random UIDs and keeps host
  files out of reach of remote root.

## Corporate (VPN) names inside the cluster

Pods resolve through CoreDNS, which forwards to the node's resolver, which is
the network's dnsmasq at `192.168.150.1`. dnsmasq answers the cluster domain
itself and forwards every other name to the host's `/etc/resolv.conf`, which on
a systemd-resolved host is the stub `127.0.0.53`; resolved routes VPN domains to
the VPN DNS server. Traffic leaves through libvirt's NAT and follows the host's
routing, VPN routes included. No DNS operator change is needed. `verify` checks
this end to end: a pod runs `curl` against the probe URL (default
`https://models.corp.redhat.com/oai/v1/models`) without any credential. HTTP
status codes (such as 401) or a TLS verification failure (internal CA, curl
exit 60) both prove resolution and connectivity; exit 6 (DNS) or 7/28
(connection) do not.

Overlap note: the cluster network `10.128.0.0/14` and service network
`172.30.0.0/16` are internal to the node. A VPN service inside those ranges
would be unreachable from pods; change the networks in `render_install_config`
if that happens.

## Access

- API: `https://api.ai-sdlc.sno.lab:6443`;
  console: `https://console-openshift-console.apps.ai-sdlc.sno.lab`.
- `export KUBECONFIG=/root/.config/ai-sdlc/local-sno/kubeconfig` and use the
  cached `oc` (`/root/.cache/ai-sdlc/local-sno/<version>/oc`).
- Under `sudo`, the copy created for the caller (0600 when created): `~/.kube/ai-sdlc-sno.kubeconfig`
  ([kubeconfig for the operator user](#kubeconfig-for-the-operator-user)).
- `kubeadmin` password file: `/root/.config/ai-sdlc/local-sno/kubeadmin-password`.
- Node shell for debugging: `ssh -i /root/.config/ai-sdlc/local-sno/id_ed25519 core@192.168.150.10`.
- The network autostarts with libvirt; the VM does not. After a host reboot,
  rerun `up` (it only starts the existing VM and re-checks every step).
- `status` prints VM and network state, DNS answers, cluster version,
  operators that are not Available or are Degraded, StorageClasses, and the
  `openshift up` configuration fragment (`openshiftUp`). When it names a
  kubeconfig copy recorded earlier, `openshiftUpKubeconfig` and a warning
  on stderr say that the file is unverified.

## Installing ai-sdlc on the SNO

`./install.sh openshift up` is the same path as on any OpenShift cluster. Only
this fragment of its configuration is specific to the SNO:

```json
{
  "cluster": "ai-sdlc-sno",
  "kubeconfig": "~/.kube/ai-sdlc-sno.kubeconfig",
  "context": "admin",
  "storage": {"storageClass": "lvms-vg1", "sharedStorageClass": "nfs-rwx"},
  "operators": {"sandbox": {"mode": "kata"}},
  "install": {"runtimeClass": "kata"}
}
```

- `examples/openshift-local-sno.json` is a complete configuration:
  `examples/openshift-beta.json` with this fragment applied. A unit test
  validates it with `openshift up`'s own validator. The test also checks that
  it differs from the generic example only in these keys.
- `status` prints the fragment as `openshiftUp`. `handoff` prints it too and
  writes the kubeconfig copy that the fragment names.
- **Sandbox.** The node has `/dev/kvm` (the VM has a `host-passthrough` CPU
  and the host has nested KVM). So the fragment selects Kata
  (`operators.sandbox.mode: kata`, `install.runtimeClass: kata`). On a single
  node, `openshift up` gives the KataConfig no pool selector, and the
  operator installs Kata on the `master` pool. The rollout reboots the only
  node, so the API is down for a few minutes. `openshift up` waits through
  that outage within `timeouts.kataSeconds`. It also retries a KataConfig
  create while the operator's webhook is not yet serving
  ([sandbox runtime](openshift.md#sandbox-runtime)). Kata has not yet been
  exercised on this SNO. If it cannot be installed, use
  `"mode": "crun", "acknowledgeNoKernelSandbox": true` with a non-kata
  `runtimeClass`, on a throwaway cluster only, as the
  [OpenShift guide](openshift.md) says.

### Kubeconfig for the operator user

`up` writes the installer's kubeconfig to
`/root/.config/ai-sdlc/local-sno/kubeconfig` (0600, root). `openshift up`
normally runs as the operator's own user. There are two ways to give it the
kubeconfig:

- **Recommended.** When run under `sudo`, `up` and `handoff` also write a
  0600 copy to `~/.kube/ai-sdlc-sno.kubeconfig`, owned by the `sudo` caller
  (`handoff --user NAME` names a user explicitly). The copy is created by a
  process running as that user (`runuser`), so a link planted in that home
  can reach only files the user could already write. Creation is
  no-clobber: a private temporary file is hard-linked into place, so a file
  that appears at the path first is never overwritten.

  local-sno never overwrites, refreshes or deletes a file in a user's home.
  It cannot prove that a file there is still the one it created: an inode
  can be reused, and a digest or marker can be copied. Instead:
  - A rerun leaves the file at the path where local-sno once created it, and
    the fragment names that path. The kubeconfig does not change during the
    cluster's life. local-sno does not verify the file again: it reports
    that path as unverified. Before you use the file or remove it (for
    example, to get a fresh copy), confirm that it is still this cluster's
    kubeconfig. Otherwise, leave it alone.
  - Any other existing file at that path is refused.
  - `down` lists the path. Remove the file only after you confirm that it is
    still this cluster's (now obsolete) kubeconfig.

  `handoff` changes only this host file. It never touches the VM or the
  cluster.
- **Alternative.** Run `sudo ./install.sh openshift up --config ...` with
  `"kubeconfig": "/root/.config/ai-sdlc/local-sno/kubeconfig"`. Everything
  that `openshift up` writes then belongs to root (its state goes to root's
  home, and `gh` and the model credentials are read from root's
  environment). That is why the copy is preferred.

Least privilege: the kubeconfig carries the installer's `system:admin`
client certificate (cluster-admin), and the copy is created readable only by its
owner. `openshift up` needs cluster-admin only for its bootstrap tier.
With `installerIdentity.mode: serviceaccount` (the example's setting), it
mints a short-lived token for a dedicated installer ServiceAccount and uses
that token for the rest of the install. Delete the copy when the cluster is
no longer used from that account (`down` lists it).

## Verify

`verify` creates a fresh namespace `local-sno-verify-<timestamp>` (create, never
adopt) with one RWO PVC (default class) and one RWX PVC (`nfs-rwx`), runs a
non-root probe pod that writes to both and probes the URL, prints the result,
and deletes only that namespace. It then
runs `oc debug node/<node>` (read-only commands) to check that `/dev/kvm`
exists on the node.

## Remove

`down --plan` lists what would be removed and changes nothing. `down` lists the
same, asks for the VM name (or takes `--confirm ai-sdlc-sno`) and removes only
objects `up` created:

- the libvirt domain (after checking its exact ownership metadata element), its
  disks (recorded as created, or referenced by that domain), the ISO and the
  images directory (kept, with a note, if it holds anything else);
- the libvirt network (ownership metadata checked), which also removes its
  split-DNS registration;
- the firewalld rich rule, only in the scopes (runtime, permanent) `up` added;
  a rule that existed before is kept;
- the exports file and the NFS directory (marker checked) with all RWX data;
- `nfs-server` is disabled only if `up` enabled it and no other export remains;
- the kubeconfig, kubeadmin password, SSH key and installer directory when the
  state file records that `up` created them (a pre-existing SSH key is reused
  and kept), and the state file.

The verified binary cache is kept, and so are the user kubeconfig copies
that `up` and `handoff` created. `down` lists each path as unverified;
remove the file only after you confirm it is still this cluster's kubeconfig
(see
[kubeconfig for the operator user](#kubeconfig-for-the-operator-user)). Objects with the same names but without the
ownership marker are refused, never removed. Absence is never inferred from a
failed lookup: if listing libvirt domains or networks, the domain state, or the
NFS exports fails, `down` stops before or at that step and keeps everything
after it. A disk is deleted only after a fresh listing shows the domain is gone.
Firewall rules are removed by their recorded zone, rule text and scope, not by
the current options. A rule query that answers neither yes nor no stops `down`
during planning, before any change, and stops `up` before it adds any rule
(both scopes are queried first; changes from earlier `up` steps, such as the
network or the NFS export, stay and are reused by the next run). Each removal retires its own record as soon as it
succeeds, and a confirmed `down` first drops records of paths that are already
gone, so after a partial `down` a new file at such a path is reported as kept,
never deleted, on the retry. A failed re-export after the exports file is
removed is remembered and retried first, and the share is deleted only once
`exportfs -s` lists neither it nor any export below it (compared by path
components, both as listed and after resolving symlinks; unexpected listing lines or an unresolvable path stop the removal). The two halves of the
SSH key are tracked and retired separately.

The state file also records the installation's identity (names, subnet, node
address, paths). `up` and `down` with different values are refused before any
change, so a changed `--subnet` cannot make them act on other objects.

## Options

`--name`, `--base-domain`, `--network`, `--bridge`, `--subnet`, `--node-ip`,
`--node-mac`, `--vm`, `--vcpus`, `--memory-mib`, `--disk-gib`,
`--lvms-disk-gib`, `--pull-secret` (or `LOCAL_SNO_PULL_SECRET`), `--probe-url`,
`--no-wait`, `--plan` (`up` and `down` only; refused elsewhere), `--confirm`,
`--user` (`handoff`).
Use the same values for every command. `--name` must start with a
lower-case letter and have at most 32 characters: `<name>-sno` is the
`cluster` of the `openshift up` configuration, which `openshift up` limits to
36 characters. The DHCP pool is `.100`-`.199` of a
`/24` (derived inside smaller subnets, at least `/28`); the node IP must be
outside it.

## Upgrading the pinned version

Update `deploy/local-sno/versions.lock.json` with the version, the release
image digest from `release.txt`, the `sha256sum.txt` values of the two
tarballs from `https://mirror.openshift.com/pub/openshift-v4/x86_64/clients/ocp/<version>/`,
and the `binarySha256` of `openshift-install` and `oc` inside them
(`sha256sum` of the extracted files). Set `operators.lvms.startingCSV` to the
head of the LVMS channel
(`oc get packagemanifest lvms-operator -n openshift-marketplace`).

The lock reuses existing entry formats. Each `tools` entry has the shape of an
entry in `tools/install-tools.lock.json`. `operators.lvms` uses
`openshift up`'s Subscription option names. `images` maps names to digest
references, as `deploy/inventory-remediation/versions.lock.json` does. Only
the top-level grouping is specific to local-sno. A single tool lock cannot
hold a release image digest or an OLM pin, so the grouping keeps the whole
cluster pin in one file next to its deployment.
Prefer the head of `stable-4.21`/`fast-4.21`; `candidate` builds are not GA.
An existing cluster is upgraded with `oc adm upgrade`, not by rerunning `up`.
