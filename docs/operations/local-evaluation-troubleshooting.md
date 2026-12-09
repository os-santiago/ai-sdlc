# Local evaluation troubleshooting

Problems seen on local evaluation hosts (kind on podman or Docker), how the
doctor detects them, and how to restore the cluster. None of these commands
changes the installation itself.

## Cluster lost egress after a firewall or VPN change

**Symptom.** A labelled issue is never picked up. The intake logs this on
every scan:

```text
intake scan incomplete at list-dns; cursor retained (failures 3, next scan in 4m0s)
```

The step can also be `list-transport`. The host itself reaches GitHub without
trouble.

**Cause.** The host lost the kind network's forwarding rules, while the host's
own traffic still works. On a podman host, netavark installs the NAT and
forwarding rules for the `kind` network when the containers start. A
firewalld reload deletes them, and so does anything that triggers one, for
example connecting a VPN or changing a firewalld zone. If the network's bridge
(for example `podman1`) is in no firewalld zone, the reloaded rule set also
rejects forwarding from it to the uplink. The kind nodes then have no internet
egress: DNS fails, and so do direct connections to IP addresses. Pods in the
cluster fail in the same way. This was observed live on 2026-12-09
([#1108](https://github.com/os-santiago/ai-sdlc/issues/1108)).

**Detect.** Run the doctor (read-only):

```bash
./install.sh doctor --cluster ai-sdlc-quarkus
```

- `cluster-egress` fails with `egress-dns-failed` or `egress-blocked` and
  lists the node containers ([details](doctor.md#cluster-egress)).
- `intake-cursor` warns `intake-backing-off` with the step, the failure count
  and the time to the next scan ([details](doctor.md#intake-cursor)).

**Restore.** Reload the kind network's rules for its containers (podman,
rootful):

```bash
sudo podman network reload ai-sdlc-quarkus-control-plane ai-sdlc-quarkus-worker ai-sdlc-quarkus-worker2
# or every container: sudo podman network reload --all
```

Rerun the doctor until `cluster-egress` reports `egress-ok`. Then make the
intake scan now instead of waiting out its backoff, which can be up to 32
minutes ([reset the backoff](intake-backoff.md#reset-the-backoff)):

```bash
# Select the installation's own cluster: the installer does not change your
# default kubectl context (the doctor's remedy prints this command filled in).
cluster=ai-sdlc-quarkus
kubectl --kubeconfig "${XDG_STATE_HOME:-$HOME/.local/state}/ai-sdlc/$cluster/kubeconfig" --context "kind-$cluster" \
  -n ai-sdlc-runtime exec deploy/ai-sdlc-intake -- /component reset-backoff \
  --actor <operator> --note "kind egress restored with podman network reload"
```

On Docker, restarting the daemon (`sudo systemctl restart docker`) recreates
its forwarding rules.

**Keep it from coming back.** Put the kind network's bridge in a firewalld
zone, so that a reload keeps forwarding it:

```bash
bridge=$(sudo podman network inspect kind --format '{{.NetworkInterface}}')
sudo firewall-cmd --permanent --zone=trusted --add-interface="$bridge"
sudo firewall-cmd --reload
sudo podman network reload --all
```

Choose the zone your host policy allows. `trusted` accepts all traffic from
the bridge. A narrower zone must still allow forwarding and masquerading for
the kind subnet.

**Optional: reload after every firewalld reload.** A systemd unit can run the
podman reload after firewalld starts or reloads. Treat the example below as an
idea to adapt, not a supported part of the installer:

```ini
# /etc/systemd/system/kind-network-reload.service
[Unit]
Description=Restore podman network rules after firewalld (re)loads
After=firewalld.service
PartOf=firewalld.service

[Service]
Type=oneshot
ExecStart=/usr/bin/podman network reload --all

[Install]
WantedBy=firewalld.service
```

`PartOf=` makes the unit restart when firewalld restarts. A
`firewall-cmd --reload` does not restart the service. To cover VPN connects,
run the same command from a NetworkManager dispatcher script (for example on
`vpn-up`) or from a periodic timer. Recent netavark packages also ship
`netavark-firewalld-reload.service`, which watches for firewalld reloads and
re-adds the rules (Fedora installs it disabled). Check
`systemctl list-unit-files 'netavark*'`, and if it is there, enable it with
`sudo systemctl enable --now netavark-firewalld-reload.service`.
