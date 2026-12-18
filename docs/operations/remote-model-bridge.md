# Expose the local model service to a remote cluster

Development and evaluation only (issue #1142, OpenShift beta epic #1141).
Teams adopting ai-sdlc connect their own endpoint instead:
[Bring your own model endpoint](bring-your-own-model.md).

The [local model service](../../tools/local_model_service/README.md) serves an
OpenAI-compatible API on your workstation and answers each call with a local
agent CLI (Claude Code). A kind cluster on the same host reaches it on the kind
bridge. A remote cluster, for example a disposable OpenShift cluster on the
internet, cannot. This guide publishes the service on a public DNS name with
TLS so the cluster's model gateways can call it, and then removes everything
again.

```
OpenShift cluster          internet          home router             workstation
model gateways  --HTTPS 443 + token-->  public IP  --TCP 443-->  Caddy :443 (ACME, IP allowlist)
(openai adapter)                       port forward              --> 127.0.0.1:18091 service --> claude -p --> provider
```

The installer accepts this endpoint as is: an HTTPS upstream is one fully
qualified DNS name on port 443 with a publicly trusted certificate, and the
bearer token travels in the installer-owned Secret
([HTTPS model services](model-gateway-adapters.md#https-model-services)).

## Read this first: cost and abuse

- **Every completion is billed to you.** The service runs the agent CLI with
  your provider credentials (an API key, Vertex, or a subscription). Anyone
  who holds the token and can reach the endpoint spends your quota or money.
  A Claude subscription is a personal plan: check your provider's terms
  before serving it to a cluster, and prefer an API key or a cloud account
  with a budget.
- **Set a provider-side limit before you start**: a spend limit on the API
  key, or a budget alert on the cloud project. The service's own limits
  (below) bound the rate, not the bill.
- **Keep the window short.** Expose the service for the evaluation, rotate the
  token afterwards and follow [Teardown](#teardown).
- **What protects the endpoint**, in order: the bearer token (required; 256
  random bits by default), the cluster egress allowlist in Caddy, the
  service's limits (2 concurrent completions, 60 completions per minute in
  the generated configuration,
  256 KiB per request), and the CLI's isolation (no native tools, no files,
  no session: a caller can obtain completions, never host access).
- **Never** forward the service's own port (18091) on the router, bind the
  service to `0.0.0.0`, or run it without a token. The service refuses to
  start without `tokenFile` on loopback or on any address that is not one
  private, non-loopback address: a reverse proxy or tunnel makes every
  internet caller look like `127.0.0.1`.

## What you need

- A workstation that stays on during the evaluation, with the agent CLI
  working (`claude -p "hi"` answers) and this repository checked out.
- Access to the home router's administration page (port forwarding, DHCP
  reservation), or a tunnel account if you have none ([CGNAT or no router
  access](#cgnat-or-no-router-access-use-a-tunnel)).
- A DNS name you control or a free dynamic DNS name.
- Caddy 2.7 or later (`dnf install caddy` on Fedora), or `cloudflared` /
  Tailscale for the tunnel alternative.
- The cluster's egress addresses (step 7).

### Beside the kind bridge service

The remote deployment has its own names, so it never replaces the kind bridge
service of [local evaluation](local-evaluation-automation.md) (the unit
`ai-sdlc-local-maas.service`, `/etc/ai-sdlc-local-maas/config.json` and port
18090, whose `allowedClients` the allowlist role updates). Both can run side
by side:

| | kind bridge (`local-bridge`) | remote cluster (`remote-bridge`) |
|---|---|---|
| Listen address | the kind bridge, for example `10.89.0.1:18090` | `127.0.0.1:18091` |
| Access | token and/or node allowlist | token only |
| Unit | `ai-sdlc-local-maas.service` | `ai-sdlc-remote-maas.service` (and `ai-sdlc-remote-caddy.service`) |
| Configuration | `/etc/ai-sdlc-local-maas/` | `/etc/ai-sdlc-remote-maas/`, `/etc/ai-sdlc-remote-caddy/` |
| Generated files | `local-model-service.json`, `local-model-service.token` | `remote-model-service.json`, `remote-model-service.token` |

Never point the allowlist role or `--bridge-config` at the remote
configuration, and never follow this guide's teardown with the kind bridge
names.

Templates live in [`tools/local_model_service/deploy/`](../../tools/local_model_service/deploy/):
`Caddyfile` (with the optional `acme-email.caddy.example`), `cloudflared.yml`,
`ai-sdlc-remote-maas.service`, `ai-sdlc-remote-caddy.service`,
`remote-service.example.json`, and the optional DuckDNS updater
(`duckdns-update.sh`, `ai-sdlc-duckdns.service`, `ai-sdlc-duckdns.timer`).
Nothing in the repository changes your host; you install each file yourself.

## 1. Generate the upstream, the token and the service configuration

Pick the public name first (step 3); the files embed it.

```bash
./install.sh model-upstream remote-bridge \
  --url https://model.example.net/v1/chat/completions \
  --output-dir ~/.config/ai-sdlc/remote-model
# With your own token instead of a generated one (one line, 32+ printable characters):
#   --token-file ~/.config/ai-sdlc/remote-model.token
# For Vertex: --pass-env CLAUDE_CODE_USE_VERTEX --pass-env ANTHROPIC_VERTEX_PROJECT_ID \
#   --pass-env CLOUD_ML_REGION --pass-env GOOGLE_APPLICATION_CREDENTIALS
```

It writes, and prints the paths of (never the token):

| File | Mode | Content |
|---|---|---|
| `model-upstream.json` | 0644 | `https://model.example.net/v1/chat/completions`, `cidr: ""`, port 443, the bridge windows, `credentialSecret: ai-sdlc-model-upstream-credential` |
| `remote-model-service.token` | 0600 | the bearer token; `--model-credential-file` for the installer and `tokenFile` for the service |
| `remote-model-service.json` | 0600 | the service on `127.0.0.1:18091`, token only, `rateLimitPerMinute: 60` |

`--bridge-port` changes the loopback port. A short `--token-file`, an `http://`
URL, a port other than 443, an IP literal or a name without a dot are refused.

Run again on the same `--output-dir`, the command refuses to overwrite the
set. To change only the service configuration (another `--bridge-port`,
`--binary`, `--cli-model` or `--pass-env`), keeping the upstream and the
token, add `--regenerate-service-config`: it rewrites
`remote-model-service.json` from the flags (edits you made to it are
replaced; flags you omit take their defaults), validates the new file before
it replaces the old one, and copies `--token-file` into the set if you pass
one. `--force` replaces every file, with a new token unless you pass
`--token-file`.
To generate a token yourself:

```bash
umask 077; python3 -c 'import secrets; print(secrets.token_urlsafe(32))' > ~/.config/ai-sdlc/remote-model.token
```

## 2. Start the service on loopback

Foreground, to try it:

```bash
python3 tools/local_model_service/agent_cli_openai_service.py \
  --config ~/.config/ai-sdlc/remote-model/remote-model-service.json
ss -ltn 'sport = :18091'      # must show 127.0.0.1:18091, nothing else
```

As a hardened unit, see the header of
[`ai-sdlc-remote-maas.service`](../../tools/local_model_service/deploy/ai-sdlc-remote-maas.service):
a transient user (`DynamicUser`) without access to home directories, the token
as a systemd credential, provider settings from a root-only environment file,
`ProtectSystem=strict` and `NoNewPrivileges`. Start from
[`remote-service.example.json`](../../tools/local_model_service/deploy/remote-service.example.json),
whose `tokenFile` is the credential path. The binary must be readable by any
user (for example `/usr/local/bin/claude`), and the checkout must be in
`/opt/ai-sdlc`, because the service imports `runtime/k8s/tools` from it.

The service logs one line per refused request (`request-refused` with
`unauthorized` or `rate-limited` and the client address) and one line per
completion with sizes and shapes only. It never logs a header, the token or a
prompt.

## 3. A DNS name for your public address

1. Find the public address: `curl -s https://api.ipify.org`.
2. Check that you are not behind CGNAT (step 4) before going further.
3. Create the name:
   - **Dynamic DNS** (most home connections change address): use the router's
     built-in DDNS client (DuckDNS, No-IP, Dynu and others), the
     [optional DuckDNS updater](#optional-duckdns-updater) on the workstation,
     or `ddclient` for a domain you host (for example on Cloudflare DNS).
     The result is a name such as `ai-sdlc-model.duckdns.org`.
   - **A static address**: an `A` record in your own zone.
4. Publish an `A` record only. Add `AAAA` only if you also forward and
   firewall IPv6 deliberately; a cluster that prefers IPv6 fails otherwise.
5. Verify: `dig +short model.example.net A` prints the public address.

The installer needs a lowercase fully qualified name with at least two labels;
the URL path is exactly `/v1/chat/completions`.

## 4. Detect CGNAT

Port forwarding works only if the router holds your public address.

1. Read the router's WAN (internet) address on its status page.
2. Compare it with `curl -s https://api.ipify.org`.
3. You are behind carrier-grade NAT, or a second NAT, when:
   - the WAN address is in `100.64.0.0/10` (CGNAT) or in a private range
     (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`: a second router in
     front of yours), or
   - the two addresses differ, or
   - `traceroute -n -m 4 1.1.1.1` shows private or `100.64.x.x` hops after
     your router.

Behind CGNAT, inbound connections never reach you: use a tunnel
([below](#cgnat-or-no-router-access-use-a-tunnel)). The same applies when the
provider blocks inbound 80/443 on residential lines, or when you cannot
change the router.

## 5. Router: reserve the address and forward TCP 443

On the router's administration page:

1. **DHCP reservation**: give the workstation a fixed LAN address, for
   example `192.168.1.20` (find it with `ip -4 addr show`).
2. **Port forward** (often under NAT, Virtual servers or Port forwarding):
   - external TCP **443** to `192.168.1.20` port **443** (required);
   - external TCP **80** to `192.168.1.20` port **80** only if you want ACME
     HTTP-01 as a fallback. Caddy validates with TLS-ALPN-01 on 443 by
     default, so 443 alone is enough; with DNS-01 you need neither for the
     certificate.
3. Forward nothing else: never 18091, never a DMZ host, and turn off UPnP
   for the workstation if the router offers it.

Many routers do not support hairpin NAT: from inside your LAN the public
name may not connect. Test from outside (step 9).

## 6. Firewall (firewalld)

The service listens on loopback, so it needs no rule. Open only what Caddy
serves, in the zone of the LAN interface. Runtime rules (without
`--permanent`) disappear at reboot, which suits a disposable evaluation:

```bash
sudo firewall-cmd --get-active-zones                     # for example FedoraWorkstation: wlp0s20f3
ZONE=FedoraWorkstation
sudo firewall-cmd --zone="$ZONE" --add-service=https     # TCP 443
sudo firewall-cmd --zone="$ZONE" --add-service=http      # TCP 80, only for HTTP-01
sudo firewall-cmd --zone="$ZONE" --list-services
# To keep them across reboots: sudo firewall-cmd --runtime-to-permanent
```

Restrict callers in Caddy (step 7), not in firewalld: a firewall source
restriction also blocks the certificate authority's TLS-ALPN-01 and HTTP-01
validation. If you use DNS-01, you may restrict at the firewall as well:

```bash
sudo firewall-cmd --zone="$ZONE" --remove-service=https
sudo firewall-cmd --zone="$ZONE" --add-rich-rule='rule family="ipv4" source address="203.0.113.10/32" service name="https" accept'
```

The Fedora Workstation zone admits TCP and UDP 1025-65535 from the LAN by
default; that is one more reason the service must stay on loopback.

## 7. Restrict to the cluster's egress addresses

Find the addresses the model gateways leave from. They run in the runtime
namespace (`ai-sdlc-runtime`), and an OpenShift `EgressIP` may give that
namespace (or selected pods) other addresses than the rest of the cluster, so
measure there, not in `default`:

```bash
oc get egressip -o wide                       # any rule selecting ai-sdlc-runtime fixes its addresses
oc run egress-probe -n ai-sdlc-runtime --rm -i --restart=Never \
  --image=registry.access.redhat.com/ubi9/ubi-minimal -- curl -s https://api.ipify.org
```

The runtime's NetworkPolicies may block an unlabeled probe pod; then use the
`EgressIP` addresses, or the cluster's NAT gateway addresses when no rule
selects the namespace. Before the first installation the namespace does not
exist yet: measure from any namespace not selected by an `EgressIP` rule, and
check the gateways after installing (403 in Caddy's access log means a missing
address).

Without an `EgressIP` rule, egress is usually translated per node (SNAT to
the node's address, or to the NAT gateway of its zone), so one probe shows
only the address of the node it ran on. Measure from **every** node that can
run the gateways, pinning one probe per node: on one OpenShift beta cluster,
6 nodes left through 4 distinct addresses, and an allowlist built from a
single probe admitted the gateways only on some nodes (a 403 that comes and
goes as pods are rescheduled).

```bash
: > egress-by-node.txt
i=0 failed=0
for node in $(oc get nodes -o jsonpath='{.items[*].metadata.name}'); do
  i=$((i + 1))
  # --quiet: without it, --rm prints 'pod "..." deleted' on stdout.
  address=$(oc run "egress-probe-$i" -n ai-sdlc-runtime --rm -i --quiet --restart=Never \
    --overrides="{\"apiVersion\": \"v1\", \"spec\": {\"nodeName\": \"$node\"}}" \
    --image=registry.access.redhat.com/ubi9/ubi-minimal -- curl -s --max-time 15 https://api.ipify.org) || address=
  if [[ "$address" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]]; then
    echo "$node $address" | tee -a egress-by-node.txt
  else
    echo "$node: no address measured; rerun the probe for this node" >&2
    failed=1
  fi
done
# Only a complete measurement becomes the CLUSTER_EGRESS value.
[ "$failed" -eq 0 ] && awk '{print $2 "/32"}' egress-by-node.txt | sort -u | tr '\n' ' '
```

Add every distinct address. A cloud cluster may also leave through several
NAT gateway addresses (one per zone), which the cloud console lists; repeat
the loop a few times. OpenShift `EgressIP` can pin a namespace to known
addresses, which makes the list short and stable. A new node (scaling,
replacement) or a recreated cluster usually brings new addresses: repeat
this step, and read a 403 in Caddy's access log as a missing address.

Write them to Caddy's environment. The Caddyfile has no default for
`CLUSTER_EGRESS`: left empty, Caddy still starts but answers 403 to every
client, so it never opens by accident. Set `0.0.0.0/0 ::/0` only to rely on
the token alone:

```bash
# /etc/ai-sdlc-remote-caddy/caddy.env
MODEL_HOST=model.example.net
CLUSTER_EGRESS=203.0.113.10/32 203.0.113.11/32 203.0.113.12/32 203.0.113.13/32
MODEL_SERVICE_PORT=18091
# Only with acme-email.caddy installed (step 8): the ACME account contact.
#ACME_EMAIL=you@example.net
```

Add the address you test from (step 9), and the installer host's public
address while you install (step 9), temporarily; then remove them.

### Automated: `./install.sh openshift up` with `modelBridge`

When this kit runs on the installer host itself, the one-command OpenShift
install ([quick start](openshift.md#quick-start-one-command)) can do this step
and the temporary installer-host admission of step 9 for you. It is off
unless the configuration names it:

```json
"modelBridge": {"mode": "local-caddy"}
```

The defaults are `envFile: /etc/ai-sdlc-remote-caddy/caddy.env`,
`service: ai-sdlc-remote-caddy`, `admitInstallerHost: true`,
`releaseInstallerHost: true`, `additionalCIDRs: []`, `allowlist: merge`,
`egressEchoURL: https://api.ipify.org`, `probeSeconds: 180` and
`probeImage`: `registry.access.redhat.com/ubi9/ubi-minimal` 9.9 pinned by
digest (`@sha256:969c614c…`; it has `/bin/sh` and `curl`). With the block,
`up`:

1. Before any change, checks that the environment file is readable and
   writable, that the unit is loaded, and that `install.modelUpstream` is the
   HTTPS endpoint. With `admitInstallerHost`, it also reads the host's public
   address from `egressEchoURL`.
2. After the operators and before the installer, runs as the configured
   (administrator) identity. It creates a temporary namespace of its own,
   `ai-sdlc-egress-probe-<id>` and labelled as up's, so a concurrent
   `status` never deletes its pods. It also removes owned probe namespaces
   that an interrupted run left behind more than six hours ago. Six hours is
   well above the longest session (about 1 h 45 min with `probeSeconds: 900`:
   the measurement, the lock wait, the restarts and every verification
   round), so this age-based cleanup never removes the namespace of an `up`
   or `status` still running. `down` removes the same stale namespaces, and
   never a recent one, even with `--remove-operators`. A fresh
   namespace gets its `default` ServiceAccount and its SCC UID range
   (`openshift.io/sa.scc.uid-range`) from controllers a moment after it is
   created, and admission refuses a pod created before then. So up waits up
   to 60 seconds for both, and creates a pod again (up to 5 times, with
   backoff) when admission still refuses it for one of those reasons. Then
   it starts one short-lived pod on each schedulable node, pinned with
   `nodeName`. Each pod reads that node's egress address from
   `egressEchoURL`. The pods require `restricted-v2` through
   `openshift.io/required-scc` (OpenShift 4.14 or later): non-root with no
   fixed UID, every capability dropped, `RuntimeDefault` seccomp and a
   read-only root. Every node must answer within `probeSeconds`, a window
   that starts before the first pod is created: pod creation (with its
   retries), the image pull and the answer all count against it, and a pod
   created late gets only the time left as its `activeDeadlineSeconds`.
   Deleting the pods afterwards is cleanup, outside the window. Otherwise
   up stops with `model-bridge-egress-incomplete` and leaves the file as it
   was, the same rule as the loop above.
3. Updates `CLUSTER_EGRESS` under an exclusive lock
   (`.caddy.env.ai-sdlc-up.lock` beside the file), so two concurrent runs
   never lose each other's entries. This cluster's entries become the
   measured `/32` addresses, plus `additionalCIDRs`, plus the installer host
   while up installs. A node that exists but is cordoned, tainted or
   NotReady cannot be measured: it keeps the address recorded when it was
   last measured, and the report lists it under `skippedNodes` (`kept: null`
   when it was never measured; rerun up once it is schedulable).
   - With `allowlist: merge` (the default), up replaces only the entries it
     added for this cluster. A comment line just above `CLUSTER_EGRESS`
     (`# ai-sdlc-up managed CLUSTER_EGRESS entries (do not edit): {...}`)
     records them per cluster identity, together with each node's last
     address. Entries up did not add, such as another cluster's or an
     address you added by hand, stay, and the report lists them as
     `keptForeign`. An entry that was already in the file before up needed
     it stays yours: up never removes it. Merge is the default because the
     bridge often serves more than one client (a second cluster, a kind
     evaluation, a test address), and a run for one cluster must not cut
     the others off. Its cost is that up never removes an old address it
     did not add itself.
   - With `allowlist: exact`, the value becomes exactly this cluster's
     entries. This removes foreign entries and requires a single client.
     Another recorded owner blocks the change. Use merge for shared bridges
     or [retire destroyed clusters](openshift.md#beta-cluster-rotation) first.

   The comment line and the value change in one atomic replace, so they
   never disagree. A damaged managed comment blocks updates until repaired.
   When the file changes, up writes a temporary
   file beside it with the same mode, owner and SELinux label (copied when
   SELinux is present), syncs it, renames it over the file and syncs the
   directory. The previous file is kept as `caddy.env.ai-sdlc-up.bak`. A
   replace rather than an in-place write means a reader never sees half a
   file. When `envFile` is a symbolic link, up writes its target and keeps
   the link; the backup, the lock and the pending marker sit beside the
   target. When the `CLUSTER_EGRESS` set changed, it runs
   `systemctl restart ai-sdlc-remote-caddy` and waits until the unit is
   active. A change to the comment line alone needs no restart, and when
   nothing changed nothing is written. A marker file
   (`caddy.env.ai-sdlc-up.pending`) exists from just before the write until
   the restart succeeds. If a run stops in between, the next run restarts
   the unit even though the file already holds the set.
4. Checks from every node, again with probe pods, that
   `GET <upstream>/v1/models` answers 401: admitted, token required. The
   probe sends no credential and never reads the token file. After a few
   rounds, further apart each time, a 403 stops up with
   `model-bridge-egress-refused`. Any other code stops it with
   `model-bridge-upstream-unavailable`. A `502` or another HTTP code came
   from Caddy, which admitted the node, so check the model service behind
   it. `000` means no HTTP answer at all (TLS, DNS or connection failure
   between the nodes and the bridge), so admission could not be checked:
   check that the nodes reach the bridge. Then up deletes the namespace. If
   only that deletion fails, the allowlist stays in place and the report
   carries `probeCleanup` (`model-bridge-probe-cleanup-incomplete`); the
   namespace is removed later as a stale one.
5. After a successful installer run, measures every node again. It then
   removes the installer host address when up added it and no node (now),
   `additionalCIDRs`, other cluster or foreign entry needs it. When the set
   changed, it restarts Caddy and repeats the 401 check. This step is best
   effort: the installation is already complete, so a failure here
   (measurement, restart or check) puts the previous file back, keeps the
   host admitted, and becomes the `model-bridge-release-incomplete` warning
   in `warnings` and `modelBridgeRelease` with its remedy, not a failed up.
   Rerun `up` to remove the address, or remove it by hand. A failed up also
   keeps the host admitted for the rerun. If putting the previous file back
   fails too, the warning carries `restored: false` and says that admission
   is not confirmed: compare the file with its `.bak` copy. `released` is
   true only when no entry still covers the host address: an
   `additionalCIDRs` or foreign network that contains it keeps it admitted
   (`released: false`, `entryRemoved: true`, and a note naming the network).
   When the release succeeded but the probe namespace could not be deleted,
   `released` stays true and the namespace failure is reported apart as
   `model-bridge-probe-cleanup-incomplete`.

`./install.sh openshift status` takes the same measurement, but only reads
the file. It is not read-only on the cluster: like up, it creates the
temporary probe namespace and one pod per schedulable node, reads their
logs, deletes them, and removes stale probe namespaces. So `status` with
`modelBridge` needs the same configured (administrator) kubeconfig as up:
list nodes and `egressips.k8s.ovn.org`, create, get and delete namespaces,
create, list and delete pods, and get pod logs. Run it without
`modelBridge` in the configuration for a read-only check. It reads the file
before and after the measurement; when a concurrent up rewrote it, or its
pending-activation marker came or went, meanwhile, it measures once more,
then reports `model-bridge-egress-inconsistent` instead of comparing the
probes with the wrong list. A marker left by an interrupted up is reported
the same way: rerun up. It reports `model-bridge-egress-drift` with the `observed` node
addresses, the `allowed` entries, the `missing` ones (refused with 403), the
`stale` ones that up would remove (by up's own rule: an entry another
cluster's record still holds is never stale), and the `keptForeign` ones it
keeps. A
missing address makes the installation not ready. So do a 403
(`model-bridge-egress-refused`) and any other code than 401
(`model-bridge-upstream-unavailable`) from a node. This is how a cluster
restart that brings new node addresses shows up. Run
`./install.sh openshift bridge-sync` (below) or rerun `up` to correct it.

Limits:

- It requires the bridge on the installer host, and `up` run as root, for the
  environment file and `systemctl`. On a remote bridge host, use the manual
  loop above.
- The pods measure the nodes' own egress from a namespace no `EgressIP`
  selects. When the cluster has an `EgressIP`, up refuses: put its addresses
  in `CLUSTER_EGRESS` (or `additionalCIDRs`) and leave `modelBridge` out.
  Pinning `ai-sdlc-runtime` with an `EgressIP` is still the recommended,
  stable setup on clusters that support it.
- The nodes must reach `egressEchoURL` and pull `probeImage`. On a
  restricted network, set both to reachable equivalents.
- Probes run when `up`, `bridge-sync` or `status` runs. Between runs, a
  changed address still shows up only as 403s in Caddy's access log, unless
  the [bridge-sync timer](#keep-it-matched-bridge-sync) runs it.
- A cordoned, tainted or NotReady node keeps its last measured address,
  which may no longer be its egress. Rerun `up` once it is schedulable again.

#### Keep it matched: `bridge-sync`

A cluster that stops and starts again (a demo cluster that stops itself
after some hours, for example) often comes back with new node egress
addresses. Caddy then answers 403, the model gateways crash-loop, and
`status` reports `model-bridge-egress-drift`. Rerunning the whole `up`
corrects it, but it also revisits every operator and runs the installer.
`bridge-sync` runs only the allowlist step (2 to 4 above):

```bash
sudo ./install.sh openshift bridge-sync --config openshift-beta.json
```

- It runs as the configured administrator, needs root for the environment
  file and `systemctl`, and uses the pinned `kubectl` and `helm` from the
  tool cache (`./install.sh tools`); it downloads nothing.
- It refuses, before any change, without the `modelBridge` block, or when
  this workstation has no installer record of this cluster (another or a
  recreated cluster): it only corrects the allowlist of an installation
  `up` recorded.
- It measures every node with the same probe pods, rewrites
  `CLUSTER_EGRESS` under the same lock only when it differs, restarts Caddy
  only when the set changed, and checks 401 from every node. An incomplete
  measurement, a 403 or another code fails it with the same reasons as `up`,
  and an incomplete measurement leaves the file unchanged.
- The installer host is admitted only where a successful `up` keeps it
  (`admitInstallerHost` without `releaseInstallerHost`). With the defaults,
  an entry `up` added for the host is removed, so the list ends as `up`
  leaves it.
- It prints a JSON report (`modelBridge`: the nodes, `before` drift,
  `changed`, `allowed`, `verification`). It exits 0 on success and 1 with
  `Installation failed: <reason>` otherwise.
- `up`, `down` and `bridge-sync` of one cluster name never overlap: each
  holds a lock beside the cluster's installer state
  (`~/.local/state/ai-sdlc/.<cluster>.openshift-session.lock`). `up` and
  `down` wait for a running session; `bridge-sync` does not wait: it prints
  `skipped` and exits 0. So the timer never removes the installer host
  address that a running `up` admitted for its installer run. `down --plan`
  is read-only and does not wait; `down --forget-state` waits too. The lock
  is per cluster name, not per bridge: with `allowlist: exact`, which keeps
  only one cluster's entries, use one cluster per bridge. A timer run
  refuses to overwrite another owner's record.

To correct the drift without anyone running a command, install the
optional timer. It runs `bridge-sync` five minutes after boot and every 15
minutes, as root (the user that ran `up`, whose installer state it reads).
While the cluster is stopped, each run fails and the next one tries again.
Each run starts one short-lived pod per node, twice (the measurement and
the 401 check), and restarts Caddy only when an address changed. The unit
header has the same steps:

```bash
install -d -m 0700 /etc/ai-sdlc-bridge-sync
printf 'AI_SDLC_CHECKOUT=/opt/ai-sdlc\nAI_SDLC_OPENSHIFT_CONFIG=/root/openshift-beta.json\n' \
  | install -m 0600 /dev/stdin /etc/ai-sdlc-bridge-sync/bridge-sync.env
install -m 0644 tools/local_model_service/deploy/ai-sdlc-bridge-sync.{service,timer} /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now ai-sdlc-bridge-sync.timer
systemctl start ai-sdlc-bridge-sync.service && journalctl -u ai-sdlc-bridge-sync -n 20
```

Use absolute paths in the environment file. The unit runs `./install.sh`
from that checkout as root, so the checkout must be owned by root and
writable by no other user. It sets `HOME=/root` and assumes the default
state and cache directories (`~/.local/state`, `~/.cache`) of the root
user that ran `up`. Disable the timer
(`systemctl disable --now ai-sdlc-bridge-sync.timer`) before `down`, or
when the cluster is gone, so it stops probing a cluster that no longer
exists.

## 8. TLS front end: Caddy

[`Caddyfile`](../../tools/local_model_service/deploy/Caddyfile) terminates TLS
on 443 with a certificate obtained and renewed automatically through ACME for
`MODEL_HOST`, and:

- answers 403 to any client outside `CLUSTER_EGRESS` (matched on the direct
  peer address, never on `X-Forwarded-For`);
- forwards only `/v1/chat/completions` and `/v1/models` to
  `127.0.0.1:MODEL_SERVICE_PORT`, and answers 404 to every other path;
- refuses request bodies over 256 KiB (the service's own bound; 128 KiB
  before #1015, see [Request size limit](#request-size-limit));
- disables the admin API, bounds header and body read times, and allows a
  completion up to about 10 minutes;
- writes an access log to the journal without request or response headers,
  so `Authorization` is never logged.

The ACME account email is optional: Let's Encrypt issues certificates
without one, and Caddy refuses an `email` option without a value, so the
Caddyfile imports it from `acme-email.caddy` beside it only if that file
exists. To receive expiry notices, install the example and set `ACME_EMAIL`
in `caddy.env`:

```bash
sudo install -m 0644 tools/local_model_service/deploy/acme-email.caddy.example \
  /etc/ai-sdlc-remote-caddy/acme-email.caddy
```

The unit runs `caddy validate` before it starts Caddy, so a configuration
error stops the start with the reason in `journalctl -u ai-sdlc-remote-caddy`.

Install it with the hardened unit
[`ai-sdlc-remote-caddy.service`](../../tools/local_model_service/deploy/ai-sdlc-remote-caddy.service)
(`DynamicUser`, only `CAP_NET_BIND_SERVICE`, `ProtectSystem=strict`,
`NoNewPrivileges`; certificates in `/var/lib/ai-sdlc-remote-caddy`). Disable
the distribution's own `caddy.service` first if it is enabled. Then:

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now ai-sdlc-remote-caddy.service
journalctl -u ai-sdlc-remote-caddy -f        # "certificate obtained successfully"
```

### Request size limit

The runtime's model gateway sends at most 144 KiB per upstream request
(`MAX_UPSTREAM_REQUEST_BYTES`: the mailbox's 128 KiB request bound plus the
adapter's bounded framing, see
[upstream request limits](model-gateway-adapters.md#upstream-request-limits)).
The kit accepts 256 KiB at both layers: Caddy's `request_body max_size
256KiB` and the service's `MAX_REQUEST_BYTES`, which a test pins to each
other. The 112 KiB margin also covers a gateway older than #1015, whose
ASCII-escaped encoding made bodies larger than their mailbox request
(about 6% on the OpenShift beta).

**Upgrade note (issue #1015).** Before #1015 both layers allowed 128 KiB, the
same bound as the mailbox request, so a request near it (a long generation
whose conversation holds non-ASCII build output) was refused by Caddy with an
immediate `400`, and the generation stopped on a failed model call. An
existing bridge keeps the old limit until its operator updates the checkout
the service runs from (`/opt/ai-sdlc` in the unit), reinstalls the Caddyfile
from it and restarts both units:

```bash
sudo install -m 0644 tools/local_model_service/deploy/Caddyfile /etc/ai-sdlc-remote-caddy/Caddyfile
sudo systemctl restart ai-sdlc-remote-caddy.service   # caddy validate runs first
sudo systemctl restart ai-sdlc-remote-maas.service    # reads MAX_REQUEST_BYTES from the checkout
```

If the installed Caddyfile is a local copy with other edits, change only its
`max_size` to `256KiB`. Until both are updated, an upgraded gateway still
recovers: it reads a bare `400` for a body over 128 KiB as a size refusal and
retries the call once with earlier tool results compacted.

## 9. Test from outside

From a network outside your LAN (a phone hotspot, a cloud shell, or the
cluster), with the token file copied there privately. The token is read into
the request without appearing on a command line:

```bash
URL=https://model.example.net
TOKEN_FILE=~/.config/ai-sdlc/remote-model/remote-model-service.token
auth() { printf 'Authorization: Bearer %s' "$(cat "$TOKEN_FILE")"; }

curl -s -o /dev/null -w '%{http_code}\n' "$URL/v1/models"                   # 401: token required
curl -s -o /dev/null -w '%{http_code}\n' "$URL/admin"                       # 404: path refused by Caddy
curl -s -H @<(auth) "$URL/v1/models"                                         # 200: {"object": "list", ...}
curl -s -H @<(auth) -H 'Content-Type: application/json' "$URL/v1/chat/completions" \
  -d '{"model": "claude-sonnet", "max_tokens": 64, "messages": [{"role": "user", "content": "Say hello."}]}'
```

From an address outside `CLUSTER_EGRESS`, every request gets 403. Check the
certificate with `curl -sv "$URL/v1/models" 2>&1 | grep -E 'issuer|expire'`.
Then probe from the installer host:
`./install.sh doctor --cluster my-openshift --probe-model-upstream --model-credential-file "$TOKEN_FILE"`
on an existing installation, or let `./install.sh local` probe it before it
changes anything. Both probes come from the installer host, not the cluster,
so Caddy answers them 403 unless that host's public address is in
`CLUSTER_EGRESS`, and the installation stops although the cluster would be
admitted. While you install, admit the host temporarily:

```bash
curl -s https://api.ipify.org          # on the installer host: its public address, e.g. 198.51.100.7
# /etc/ai-sdlc-remote-caddy/caddy.env: append " 198.51.100.7/32" to CLUSTER_EGRESS, then
sudo systemctl restart ai-sdlc-remote-caddy
```

Remove it (and restart Caddy again) once the installation and any `doctor`
probe are done. `./install.sh openshift up` with `modelBridge` does both for
you ([automated](#automated-installsh-openshift-up-with-modelbridge)). When
the installer host is the workstation itself behind the same router, its public address is the router's, which the probe reaches only
with hairpin NAT; then pass `--skip-model-probe` to `local` and check from
outside (above) instead.

## 10. Install on the cluster

Pass the generated files to the OpenShift installation
([OpenShift](openshift.md#install)):

```bash
./install.sh local --platform openshift --kubeconfig ~/.kube/config --context admin \
  --cluster my-openshift ... \
  --model-upstream ~/.config/ai-sdlc/remote-model/model-upstream.json \
  --model-credential-file ~/.config/ai-sdlc/remote-model/remote-model-service.token
```

The token is stored only in the installer-owned Secret
`ai-sdlc-model-upstream-credential` and sent only by the gateways; the
chart's existing public TCP 443 egress rule applies (`cidr` empty).

Quickstart can generate the same files into its working directory:

```bash
./install.sh quickstart ... --profile delivery --model-preset remote-bridge \
  --model-url https://model.example.net/v1/chat/completions \
  --model-credential-file ~/.config/ai-sdlc/remote-model.token   # optional: your token
```

Run it with `--plan-only` first: that writes the files (and, without
`--model-credential-file`, a new token) and stops before anything is
installed. Start the service with the `remote-model-service.json` it writes
beside the upstream, check it from outside (step 9), then rerun without
`--plan-only`. A first run that installs at once would probe the endpoint
before the service uses the new token, and stop.

A rerun reuses the complete set it wrote: the service configuration is kept,
including your edits, and a note lists every service setting passed to the
rerun that differs from it and was therefore ignored, with the
`./install.sh model-upstream remote-bridge ... --regenerate-service-config`
command that rewrites it (step 1). The kept configuration is validated
first: if it fails, the rerun stops before anything in the set changes. Then,
with `--model-credential-file`, a token that differs from the set's is copied
into it, and quickstart prints a `Model service:` line saying so (paths only,
never the token), but quickstart never replaces the token already installed
in the cluster: restart the service and follow
[Token rotation](#token-rotation) to refresh the cluster credential.
Quickstart prints every such note of the preset as a `Model service:` line.

## Token rotation

Rotate after the evaluation, after anyone else saw the token, and before
reusing the endpoint for another cluster:

1. Write a new token: `umask 077; python3 -c 'import secrets; print(secrets.token_urlsafe(32))' > NEW`.
2. Replace the service's `tokenFile` with it (for the unit:
   `/etc/ai-sdlc-remote-maas/token`) and restart the service; it reads the
   token only at start. The old token stops working at once.
3. Update the cluster: `./install.sh local ... --model-credential-file NEW
   --refresh-model-credential`, which replaces the Secret and rolls the
   gateways. Calls fail with 401 between steps 2 and 3. A quickstart rerun
   does not do this step: it never passes `--refresh-model-credential`.
4. Replace every other copy, so a later run does not bring the old token
   back: the generated `remote-model-service.token`, and with quickstart the
   file you pass as `--model-credential-file` (or, without one, the
   `remote-model-service.token` in its working directory's `model/`
   directory). Copy with `install -m 0600 NEW DESTINATION`.

## Optional: DuckDNS updater

If your public address changes and the router has no DuckDNS client, the
workstation can keep a `NAME.duckdns.org` `A` record current itself. The kit
in [`tools/local_model_service/deploy/`](../../tools/local_model_service/deploy/)
is a oneshot unit started every 5 minutes by a timer:

- [`duckdns-update.sh`](../../tools/local_model_service/deploy/duckdns-update.sh)
  asks DuckDNS to point the name at the address the request comes from
  (IPv4 only, matching the `A`-record-only advice of step 3), and logs only
  the domain and DuckDNS's `OK`/`KO` answer;
- [`ai-sdlc-duckdns.service`](../../tools/local_model_service/deploy/ai-sdlc-duckdns.service)
  runs it as a transient user (`DynamicUser`) with `ProtectSystem=strict`,
  no capabilities and only outbound network, and hands it the account token
  as a systemd credential (`LoadCredential`), never as an environment
  variable or argument; the script passes it to `curl` on standard input, so
  it never appears in a process list or the journal;
- [`ai-sdlc-duckdns.timer`](../../tools/local_model_service/deploy/ai-sdlc-duckdns.timer)
  runs the update one minute after boot and every 5 minutes.

Create the subdomain and copy the account token on duckdns.org, then, as
root (the header of the unit has the same steps):

```bash
install -D -m 0755 tools/local_model_service/deploy/duckdns-update.sh /usr/local/libexec/ai-sdlc-duckdns-update
install -d -m 0700 /etc/ai-sdlc-duckdns
install -m 0600 /path/to/duckdns.token /etc/ai-sdlc-duckdns/token      # one line, the token only
echo 'DUCKDNS_DOMAIN=ai-sdlc-model' | install -m 0644 /dev/stdin /etc/ai-sdlc-duckdns/duckdns.env
install -m 0644 tools/local_model_service/deploy/ai-sdlc-duckdns.{service,timer} /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now ai-sdlc-duckdns.timer
systemctl start ai-sdlc-duckdns.service && journalctl -u ai-sdlc-duckdns -n 5   # "ai-sdlc-model updated (OK)"
dig +short ai-sdlc-model.duckdns.org A
```

Write the token file without putting the token on a command line (for
example paste it into an editor, or `install -m 0600 /dev/stdin ...` and
paste). `DUCKDNS_DOMAIN` is the subdomain without `.duckdns.org`. `KO` in
the journal means DuckDNS refused the domain or the token. With the name
updated from the workstation, you do not need the router's DDNS client; run
only one of them.

## CGNAT or no router access: use a tunnel

A tunnel makes an outbound connection from the workstation and needs no
inbound port, router change or firewall rule. Both options below give a
publicly trusted certificate on 443 that the installer accepts. The service
still runs on loopback with its token; Caddy is not needed.

**Cloudflare Tunnel** ([`cloudflared.yml`](../../tools/local_model_service/deploy/cloudflared.yml)):
needs a domain on Cloudflare DNS. Create the tunnel, route the name to it and
run `cloudflared` with the template, which forwards only the two API paths.
Restrict callers with a Cloudflare WAF rule on the cluster egress addresses.
Cloudflare answers 524 when an origin sends no response within about 100
seconds on most plans, and the service answers a completion only when it is
complete: long completions fail through this tunnel.

**Tailscale Funnel**: publishes a local port on
`https://MACHINE.TAILNET.ts.net` (a fully qualified name with a Let's Encrypt
certificate) and works behind CGNAT. Enable Funnel for the node in the
tailnet policy, then:

```bash
tailscale funnel --bg 18091          # https://MACHINE.TAILNET.ts.net/ -> 127.0.0.1:18091
tailscale funnel status
```

Use `https://MACHINE.TAILNET.ts.net/v1/chat/completions` as `--url`. Funnel
cannot restrict source addresses, so the token and the service limits are the
only controls. The service answers 401 to any caller without the token,
whatever the path, and 404 to an authorized request for any other path. Option
names vary between versions: check `tailscale funnel --help`.

## Teardown

1. Stop the front end: `sudo systemctl disable --now ai-sdlc-remote-caddy`
   (or stop `cloudflared` and delete the tunnel and its DNS route, or
   `tailscale funnel reset`).
2. Stop the service: `sudo systemctl disable --now ai-sdlc-remote-maas` (or
   Ctrl-C the foreground process).
3. Remove the router's port forwards (443 and 80) and, if you no longer need
   it, the DHCP reservation.
4. Close the firewall: `sudo firewall-cmd --zone="$ZONE" --remove-service=https
   --remove-service=http` (add `--permanent` too if you made them permanent),
   and remove any rich rule you added.
5. Delete or point away the DNS record (or the DDNS name). With the DuckDNS
   updater: `sudo systemctl disable --now ai-sdlc-duckdns.timer`, then
   remove `/etc/systemd/system/ai-sdlc-duckdns.{service,timer}`,
   `/usr/local/libexec/ai-sdlc-duckdns-update` and `/etc/ai-sdlc-duckdns`
   (the token), run `sudo systemctl daemon-reload`, and delete the
   subdomain on duckdns.org.
6. Rotate or delete the token: remove `remote-model-service.token` and
   `/etc/ai-sdlc-remote-maas/token`; uninstall the cluster or rerun it with
   another upstream.
7. Remove the state and the units if you are done. With `DynamicUser`,
   systemd keeps Caddy's state (certificates and the ACME account key) in
   `/var/lib/private/ai-sdlc-remote-caddy` behind a link: clear it through
   systemd while the unit still exists, then remove the files:

   ```bash
   sudo systemctl clean --what=state ai-sdlc-remote-caddy.service
   sudo rm /etc/systemd/system/ai-sdlc-remote-{maas,caddy}.service
   sudo rm -r /etc/ai-sdlc-remote-maas /etc/ai-sdlc-remote-caddy
   sudo systemctl daemon-reload
   ls /var/lib/private/ai-sdlc-remote-caddy /var/lib/ai-sdlc-remote-caddy   # both gone
   ```
8. Check: `ss -ltn` shows nothing on 443 or 18091, and the outside test of
   step 9 no longer connects.

## Troubleshooting

| Symptom | Cause and remedy |
|---|---|
| The service exits with `tokenFile is required ...` | It listens on loopback, on every interface or on a public address without a token. Use the generated configuration, which sets `tokenFile`. |
| `caddy validate` fails with `wrong argument count ... after 'email'` | An older Caddyfile with `email {$ACME_EMAIL}` and `ACME_EMAIL` empty. Use the current Caddyfile, which imports the email only from an optional `acme-email.caddy`. |
| 403 on some calls only, varying over time | Per-node SNAT: a gateway on a node whose egress address is missing from `CLUSTER_EGRESS`. Measure every node (step 7). |
| Caddy cannot obtain a certificate | The name does not resolve to your public address yet, TCP 443 is not forwarded, or a firewall source rule blocks validation. Check `dig`, the forward and step 6; or use DNS-01. |
| Timeout from outside, works on the LAN | Port forward missing, CGNAT (step 4), or the provider blocks inbound 443: use a tunnel. |
| Works from outside, not from inside the LAN | The router has no hairpin NAT. Test from outside. |
| 403 from Caddy | The caller is not in `CLUSTER_EGRESS`: recheck the cluster egress addresses (step 7). |
| 401 | Missing or wrong token: the cluster's Secret and the service's `tokenFile` differ (see [Token rotation](#token-rotation)). |
| 429 with `Retry-After` | The rate limit (`rateLimitPerMinute`): the gateways made more completions in the last minute than allowed. Behind Caddy all callers share one address, so the limit applies to the whole service. |
| 429 without `Retry-After` | Both concurrency slots are in use (`local model service busy`); retry when a completion finishes. |
| 502 | The agent CLI failed or returned no valid turn; see the service journal. |
| 524 through Cloudflare | The completion took longer than Cloudflare's origin timeout: use Caddy or Tailscale Funnel. |
