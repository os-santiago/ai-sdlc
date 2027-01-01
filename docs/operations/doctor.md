# Installation doctor

`./install.sh doctor` inspects an existing local installation and prints one
JSON report of checks, each with a stable reason code and, when the check is
not `ok`, a remedy. It is the first slice of the read-only doctor proposed in
[#435](https://github.com/os-santiago/ai-sdlc/issues/435) (epic
[#1048](https://github.com/os-santiago/ai-sdlc/issues/1048), item A10).

```bash
./install.sh doctor --cluster ai-sdlc-quarkus
./install.sh doctor --cluster ai-sdlc-quarkus \
  --project-manifest examples/quarkus-super-heroes-rest-villains.project.json
```

The exit status is `1` when any check fails, or when the installation could
not be inspected at all (`inspected: false`, see below). Otherwise it is `0`,
so the command works as a gate in scripts and CI. Warnings never change the
exit status.

## Read-only by construction

The doctor never changes the host or the cluster, and never reads a
credential:

- Every command it runs passes a guard (`tools/install_doctor.py`,
  `readonly`). The guard admits only these commands:
  - `kubectl get` with the doctor's own kubeconfig and context;
  - three pinned `kubectl logs` commands. The first is `logs -n ai-sdlc-runtime
    --tail=300 --timestamps deployment/ai-sdlc-intake`; the intake logs only
    bounded scan steps, never a URL, credential or issue content
    ([intake-cursor](#intake-cursor)). The second is `logs -n ai-sdlc-runtime
    --tail=1000 --timestamps deployment/ai-sdlc-worker`; the worker logs one
    bounded line per repository readiness attempt
    ([repository-readiness](#repository-readiness)). The third is `logs -n
    ai-sdlc-runtime pod/<ai-sdlc-...> -c model-gateway --limit-bytes=65536`,
    the beginning of a restarted gateway's current log, read only to find
    its passed-benchmark event ([model-upstream](#model-upstream)). No other
    workload, container, namespace, size or `--follow` is admitted;
  - `kind get clusters` and `kind get nodes --name <cluster>`;
  - `docker` or `podman` `info` and `stats`;
  - `docker` or `podman` `inspect --format '{{json .NetworkSettings.Networks}}'
    <node>`, only for this cluster's own kind node containers: the read the
    installer recorded their addresses with ([node-addresses](#node-addresses));
  - exactly two `exec` commands, only in this cluster's own kind node
    containers (`<cluster>-control-plane`, `<cluster>-worker[N]`):
    `getent hosts api.github.com`, and `curl -sS -o /dev/null -w %{http_code}
    --max-time 10 https://api.github.com/zen`. Both are read-only: one name
    lookup, and one unauthenticated HTTPS request whose body is discarded.
    No other command, option, container or URL is admitted
    ([cluster-egress](#cluster-egress)).

  It refuses everything else before it runs. That includes any argument
  containing `secret` (case-insensitive), `--raw`, a second `--kubeconfig` or
  `--context`, any option that selects another server or identity, `kind get
  kubeconfig`, and a recorded container runtime other than `docker` or
  `podman`. Tests check the guard and every command a full diagnosis issues.
- It reads the pinned tools from the installer cache by digest and never
  downloads them; it uses the kubeconfig `./install.sh local` exported and
  never exports it again.
- Dependency caches are reported by claim name, label and phase only.
- Failed commands are reported as `check-error` without their command line.

It cannot advance a delivery stage and has no resume, approve or dispatch
capability.

The one exception to "commands only" is opt-in. With
`--probe-model-upstream`, the doctor sends one bounded completion request from
the host to the model upstream that the gateways use (see
[model-upstream](#model-upstream)). That request goes to the model service, never
to the cluster. Its only credential is a `--model-credential-file` that you pass.

## Report

```json
{
  "version": "ai-sdlc.doctor/v1",
  "cluster": "ai-sdlc-quarkus",
  "inspected": true,
  "healthy": true,
  "summary": {"ok": 19, "warn": 0, "fail": 0},
  "checks": [
    {"id": "nodes", "status": "ok", "reason": "nodes-ready", "detail": {"nodes": 3}, "remedy": null}
  ]
}
```

`healthy` is true only when `inspected` is true and no check failed.
`inspected` is false when the installation's platform is not one the doctor
inspects: the cluster checks are then `not-checked`, and the report is never
healthy. `status` is `ok`, `warn` or `fail`. `detail` is a string or an object for
people. Scripts should match on `id` and `reason`, which are stable.

## Checks and reason codes

The checks run in this order. When `kind-cluster` is not `ok`, the cluster
checks after it are reported as `warn` with reason `not-checked`. An
installation report that is unreadable or names another cluster fails
`installation-record`, and no later check uses it.

| Check | Reads | `ok` | `warn` | `fail` |
| --- | --- | --- | --- | --- |
| `installation-record` | `installation.json` in the installer state directory | `installation-recorded` | | `installation-record-missing`, `installation-record-invalid` |
| `host-tools` | pinned kind, helm and kubectl in the tool cache, by SHA-256 | `tools-pinned` | | `tool-missing`, `tool-digest-mismatch`, `platform-unsupported` |
| `container-runtime` | the recorded provider, `<provider> info` | `container-runtime-ready` | | `container-runtime-missing`, `container-runtime-unavailable`, `container-runtime-unrecognized` |
| `host-resources` | host memory, CPUs and disk, the node containers' memory, against the recorded planning peak | `host-resources-fit`, `host-resources-no-estimate` | `host-memory-short`, `host-disk-low`, `host-cpus-short`, `host-memory-not-observed` | |
| `verification-repair` | only with `--project-manifest`, on every platform: the manifest's `verification.result.junitPath` | `verification-repair-test-report` | `verification-repair-no-test-report`: verification repair is disabled, and a candidate whose test fails ends the flow as `no-test-report` ([verification repair](verification-repair.md)) | |
| `kind-cluster` | `kind get clusters`, the `kube-system` UID against `ownership.json` | `cluster-owned` | `platform-not-supported` | `cluster-missing`, `kubeconfig-missing`, `cluster-unreachable`, `cluster-ownership-mismatch`, `cluster-not-inspectable` |
| `nodes` | node `Ready` conditions | `nodes-ready` | | `nodes-not-ready` |
| `node-addresses` | each kind node container's address on the kind network (`<provider> inspect`), against `nodeResources.nodeAddresses` in `installation.json` | `node-addresses-match` | `node-addresses-changed` (nothing depends on them), `node-addresses-not-recorded` | `node-addresses-changed` (the local model service allowlist or the production link depends on them) |
| `cluster-egress` | from each kind node container: `getent hosts api.github.com` and one bounded HTTPS request to `https://api.github.com/zen` | `egress-ok` | `egress-not-checked` | `egress-dns-failed`, `egress-blocked` |
| `runtime-workloads` | Deployments and StatefulSets in `ai-sdlc-runtime` | `runtime-workloads-available` | | `runtime-workloads-unavailable`, `runtime-not-installed` |
| `runtime-images` | the six component Deployments against the recorded image lock digests | `image-digests-match` | `image-lock-not-recorded` | `image-digest-drift` |
| `model-upstream` | the `model-gateway` containers' configuration (plain env values in the worker and verifier Deployments) and their state in `kubectl get pods`; with `--probe-model-upstream`, one request from the host | `model-gateway-running`, `model-gateway-recovered`, `model-upstream-reachable`, `model-gateway-not-installed` | `model-gateway-restarted`, `model-upstream-credential-unavailable`, `model-upstream-private-ca`, `model-upstream-ambiguous`, `model-upstream-not-configured` | `model-upstream-unavailable`, `model-benchmark-failed`, `model-gateway-not-ready`, `model-upstream-target-mismatch`, `model-upstream-target-unsafe` |
| `flow-console` | its Deployment and ready EndpointSlice endpoints, when installed | `console-serving`, `console-not-enabled` | | `console-missing`, `console-not-ready`, `console-no-endpoints` |
| `tekton-ci` | the Tekton controllers, hardened flags, pipelines and tasks (the same observation as `status --tekton-ci`), when installed | `tekton-ready`, `tekton-not-enabled` | | `tekton-not-ready` |
| `repository-manager` | the in-cluster Nexus Deployment and the consumer contract ConfigMap name, when configured | `repository-manager-ready`, `repository-manager-not-enabled` | | `repository-manager-missing`, `repository-manager-not-ready`, `repository-manager-contract-missing` |
| `dependency-caches` | `deps-<key>` claims in `ai-sdlc-verifiers`: name, `ai-sdlc.io/dependency-state` label and phase | `dependency-cache-sealed`, `dependency-cache-not-enabled` | `dependency-cache-unsealed`, `dependency-cache-none-sealed` | |
| `delivery` | workloads in the delivery namespace, when the delivery station is installed | `production-workloads-available`, `delivery-not-enabled` | `production-not-deployed` | `production-workloads-unavailable`, `delivery-namespace-unknown` |
| `production-url` | the console's configured production link; otherwise the installer's derivation rule ([A6](project-manifest-installation.md#delivery)) | `production-url-configured`, `production-url-not-applicable` | `production-url-derivable`, `production-url-unset`, `production-url-no-node-port`, `production-url-not-kind` | |
| `intake-cursor` | the newest 300 lines of the intake's log (`kubectl logs`), when the intake runs | `intake-scanning`, `intake-inactive` | `intake-backing-off`, `intake-log-unavailable`, `intake-not-installed` | |
| `repository-readiness` | the newest 1000 lines of the worker's log (`kubectl logs`), when the worker runs | `repository-ready`, `repository-readiness-unknown`, `worker-inactive` | `repository-readiness-retrying`, `repository-readiness-error`, `worker-log-unavailable`, `worker-not-installed` | `repository-not-ready`, `repository-readiness-error-held` |

Any check whose read-only command fails reports `fail` with reason
`check-error`.

`host-resources` compares the host now with the planning peak `local`
recorded (see [kind node resources](kind-node-resources.md#host-resource-budget)),
crediting the memory the cluster uses now, as a reinstall does. It only warns.

### model-upstream

This check answers whether the model gateways can call the configured model
(issue [#1103](https://github.com/os-santiago/ai-sdlc/issues/1103)). It
reports the adapter, the upstream `url` and `model`, and every `model-gateway`
container that is not ready or has restarted. For each one it gives the
waiting reason, the restarts, and the last termination reason, exit code and
message:

- `model-upstream-unavailable`: a gateway exited because its startup benchmark
  could not call the model. The message names the upstream class, for example
  `model unavailable (upstream HTTP 502)` for a retired model. The doctor also
  recognizes an older gateway image's `model-benchmark-failed` log events
  (`FallbackToLogsOnError`).
- `model-benchmark-failed`: the model answers but fails the benchmark (too
  slow for the installation ceiling, or no valid tool call).
- `model-gateway-not-ready`: the gateway is not ready for another reason (for
  example `ImagePullBackOff`), or fewer pods report a gateway container than
  the Deployments want (a `Pending` pod has not started it; `gatewayPods`).
- `model-gateway-restarted` (warning): the gateway runs again after an earlier
  exit. It may still be benchmarking. With `--probe-model-upstream` and a
  reachable model, the check is `ok` (`model-upstream-reachable`), and the
  earlier restarts stay in the detail.
- `model-gateway-recovered` (ok): every gateway that restarted started again
  after its last exit, and the beginning of its current log holds the
  `model-benchmark` event it writes once its startup benchmark passed, for
  example after the model upstream was fixed. The gateway container has no
  readiness probe, so a running container alone is not enough; without that
  event, or with a later `model-benchmark-recheck-failed` event, the check
  stays `model-gateway-restarted`. Only these events are looked for; nothing
  from the log is reported. The earlier terminations stay in
  the detail.
- `model-gateway-running`: every gateway container runs without restarts.
  The gateways have no Kubernetes readiness probe, so a running gateway may
  still be benchmarking. Rerun the doctor after a few minutes, or add
  `--probe-model-upstream`.

With `--probe-model-upstream`, the doctor also sends the installer's preflight
request (see
[model upstream availability](model-gateway-adapters.md#model-upstream-availability))
from the host, and records the result as `hostProbe`. An unavailable answer
fails with `model-upstream-unavailable`. A reachable one gives
`model-upstream-reachable`. If the gateways mount a credential, the probe needs
`--model-credential-file`. Without it the probe is skipped with
`model-upstream-credential-unavailable`, because the doctor never reads the
Secret.
If the installation recorded a
[private CA bundle](bring-your-own-model.md#private-ca-internal-endpoints)
(`modelUpstreamCA` in `installation.json`), or any gateway declares one, the
probe is skipped with `model-upstream-private-ca` before the credential file
is read: the doctor does not
read the bundle, so a host probe would not test the gateways' trust. Their
startup benchmark checks the endpoint from the cluster. The doctor inspects
kind installations only: on OpenShift, where a private CA endpoint is the
usual case, it reports `platform-not-supported` and none of the
`model-upstream` checks run. Use `./install.sh status` and the gateways'
termination messages there.

The probe target comes from the live Deployment, which anyone able to patch it
could redirect. The doctor therefore probes only the reviewed endpoint forms
(HTTPS to a DNS name on 443, or plain HTTP to a private address). Any other
target fails with `model-upstream-target-unsafe` and is never contacted. It
sends your credential only when the url and model also equal the ones the
installation recorded (`modelUpstreamProbe` in `installation.json`). Otherwise
it fails with `model-upstream-target-mismatch` and sends nothing. An
installation made before this check records no target, so rerun
`./install.sh local` before probing with a credential. When the host reaches the upstream but the gateways do not, the remedy
points to the document's `cidr` and `port` (the gateway egress rule).

```bash
./install.sh doctor --cluster ai-sdlc-quarkus --probe-model-upstream
```

`production-url-derivable` means the console was installed without a link
that the installer can now derive: rerun `./install.sh local` with the same
options to configure it. The production-url check needs `--project-manifest`
to tell a derivable link from a missing node port.

### node-addresses

This check answers whether the kind nodes still have the addresses the
installation recorded (issue
[#1129](https://github.com/os-santiago/ai-sdlc/issues/1129)). A kind node
container that is stopped or paused and started again can come back with a
new address on the kind network. Things the installer configured for the old
addresses then go stale: the local model service admits clients by address
(`allowedClients`, see [local model bridge](../quickstart.md#local-model-bridge)),
and the console's production link is derived from the control-plane address.

`./install.sh local` records each node's address under
`nodeResources.nodeAddresses`. The doctor lists the nodes with `kind get
nodes` and reads each address with the pinned `inspect`.

- `node-addresses-changed`: a node's address differs from the recorded one, or
  a node was added or is gone. `detail.changed` names each node with its
  `recorded` and `current` address, and `detail.affected` names what depends
  on the old addresses: `model-bridge-allowlist` (the installation updated a
  local model service, `modelBridge` in `installation.json`) and
  `production-url` (the console's link points at an old address). The check
  fails when something is affected, otherwise it only warns.
- `node-addresses-not-recorded` (warning): the installation predates the
  record. Rerun `./install.sh local` with the same options.
- `node-addresses-match`: every node has its recorded address. A single node
  recorded without an address (not on the kind network) is not compared.

The remedy: rerun `./install.sh local` with the same options, or
`./install.sh quickstart --config` with the same file. Either reconciles the
runtime and records the new addresses; with `--bridge-config` it also adds
them to the local model service. Otherwise add them to `allowedClients`
yourself. See
[local evaluation troubleshooting](local-evaluation-troubleshooting.md#kind-node-addresses-changed).

### cluster-egress

This check answers whether the cluster itself can reach GitHub (issue
[#1108](https://github.com/os-santiago/ai-sdlc/issues/1108)). The host can be
online while the kind nodes have no egress at all. On a podman host this
happens when a firewalld reload, for example on a VPN connect, drops
netavark's forwarding rules for the kind network. The intake then logs
`intake scan incomplete at list-dns` or `list-transport` on every scan, and no
issue is picked up.

For each node container, the doctor resolves `api.github.com` and then sends
one HTTPS request. Any HTTP status counts as egress, even a rate limit.

- `egress-dns-failed`: at least one node could not resolve the name (the
  `dnsFailed` nodes). That node is not sent the HTTPS request.
- `egress-blocked`: the name resolves, but no HTTPS answer came back within 10
  seconds (the `blocked` nodes).
- `egress-not-checked` (warning): kind listed no node container.

Both failures name the restore command in their remedy:
`sudo podman network reload <node containers>`. They also describe the lasting
fix: put the kind network's bridge in a firewalld zone. On Docker, restart the
daemon. See
[local evaluation troubleshooting](local-evaluation-troubleshooting.md#cluster-lost-egress-after-a-firewall-or-vpn-change).

### intake-cursor

After a failed scan, the intake retries with exponential backoff: 1, 2, 4, 8
and 16 minutes, then every 32 minutes. A GitHub `Retry-After` can make the
wait longer. Each incomplete scan logs one bounded line:

```text
intake scan incomplete at list-dns; cursor retained (failures 6, next scan in 32m0s)
```

The first complete scan after failures logs `intake scan complete; backoff
cleared`. The doctor reads the newest 300 log lines of the intake Deployment.
It never execs into the pod and never reads the database.

- `intake-backing-off` (warning): the newest incomplete scan has no complete
  scan after it. The detail gives the `step` and `lastIncompleteScanAt` and,
  when the intake logged them, the `failures` and `nextScanIn`. The step says
  why the scan stopped. `list-dns` and `list-transport` mean the cluster has
  no egress (see `cluster-egress`), `list-bound` means a response exceeded a
  size or page bound, `list-invalid-response` means a response did not decode
  or validate, and `list-status-<class>` means GitHub refused the request.
  Once you have fixed the cause, the remedy's
  [reset-backoff](intake-backoff.md) command makes the next scan due now. Use
  it instead of waiting out the backoff.
- `intake-scanning`: no incomplete scan since the newest complete one. A pod
  restart starts a new log, so this check sees only the current pod.
- `intake-inactive`: the intake is scaled to zero (maintenance).

### repository-readiness

Before issues are dispatched, the worker checks that the repository's base
revision builds and passes its tests in the sandbox, offline, with the CI
dependency cache (see [repository readiness](repository-readiness.md)). Each
attempt logs one bounded line:

```text
repository readiness example/app <base revision>: repository-not-ready attempt=1/3 cause=baseline-red failingTests=1 flakyTests=2 flaky=FooTest#bar,BazTest#qux
```

The doctor reads the newest 1000 log lines of the worker Deployment and
reports the newest readiness line. It never execs into the pod and never
reads the database. The detail gives the `repository`, `baseRevision`,
`attempt`, `attempts` and `checkedAt`.

- `repository-ready`: the newest attempt found the base revision ready.
- `repository-ready-flaky-tests` (warning): the base revision is ready, but
  some tests passed and failed on the same base code. The detail adds
  `flakyTests` and `flakyTestCount`; the remedy is to fix or quarantine
  them. Issues are not held on them. Verification discards a flaky test that
  fails on the base code in its own runs, but one that fails only in a
  candidate's runs can still refuse that candidate.
- `repository-not-ready` (failure): issues are held. The detail adds the
  `cause`, `failingTests` and, when the worker named them, `flakyTests` (the
  test names) and `flakyTestCount`. The remedy depends on the cause:
  - `baseline-red`: fix the failing build, build check or tests on the base branch;
  - `cache-incomplete`: refill the CI dependency cache (rerun the install or
    the fill, see [dependency cache](dependency-cache.md)); right after an
    install the intake re-checks it by itself every 30 minutes, at most 4
    times;
  - `verification-unrunnable`: make the build run offline in the sandbox.

  Each remedy ends with the `recheck-readiness` command, bound to this
  installation's kubeconfig and context:
  `kubectl ... exec deploy/ai-sdlc-intake -- /component recheck-readiness
  --actor <you> --note "<why the cause is fixed>"`.
- `repository-readiness-retrying` (warning): an attempt hit an
  infrastructure error and is retried with backoff (`cause=infrastructure`).
  When the line carries `effective=<cause>` (detail `heldUnder`), the base
  revision's earlier not-ready cause still holds issues while it retries.
- `repository-readiness-error` (warning): all three attempts failed for an
  infrastructure reason and the base revision had no earlier not-ready
  cause. The intake then records issues with a warning (fail open). Check
  Tekton CI (the `tekton-ci` check), then re-check.
- `repository-readiness-error-held` (failure): all three attempts of a
  re-check failed for an infrastructure reason, and the base revision's
  earlier not-ready cause (`effective=<cause>`, detail `heldUnder`) still
  holds issues; nothing proceeds. Fix that cause and Tekton CI (the
  `tekton-ci` check), then re-check. A `cache-incomplete` cause is also
  re-checked automatically by time, within its bound.
- `repository-readiness-unknown`: no readiness attempt in the tail.
  Readiness does not apply to a manifest without a `maven-build-test` tool,
  or no attempt has run yet. A pod restart starts a new log, so this check
  sees only the current worker pod.
- `worker-inactive`: the worker is scaled to zero.

After a successful `./install.sh local` with Tekton CI, the installer runs the
same check, through the same guard, and prints one `Repository readiness:`
line. It also records the result under `repositoryReadiness` (`status`,
`reason`, `detail`, `remedy`) in the installation report. The result never
fails the install; a read error is a `check-error` warning. Right after an
install the result is usually `repository-readiness-unknown`: readiness runs
with the first eligible issue or within 30 minutes, so run `./install.sh
doctor` later.

## Scope and limits

- Only kind installations are inspected. Konflux and OpenShift installations
  report `platform-not-supported` with `inspected: false`, and exit 1. Use
  `./install.sh status` for them.
- Quarantined delivery modules are not reported: they live in the runtime
  database and need an exec into the delivery controller
  (`delivery-controller list-quarantines`), which the doctor does not do.
- The intake cursor is read from the intake's log, not from the database, so
  it covers the current intake pod only. The repository readiness result is
  read from the worker's log the same way.
- Not part of this slice (still open in #435): database migrations, GitHub App
  scopes, metrics and support bundles. Issue-correlated status is covered by
  `status --issue` below; model connectivity is covered by `model-upstream`,
  and cluster egress to GitHub by `cluster-egress`.

## Issue status

`./install.sh status --issue N` (or `./install.sh issue-status`) traces a
single issue through the delivery chain, read-only, from the same journals
the runtime writes. Like the doctor it has no stage-advance, resume, approve
or dispatch capability: its only cluster calls are `get` and one fixed
`exec ai-sdlc-postgres-0 psql` invocation whose statements always run inside
`BEGIN READ ONLY` (`tools/issue_status.py`).

```bash
./install.sh status --provider podman --issue 435 --repository os-santiago/ai-sdlc
./install.sh issue-status --provider podman --issue 435
```

The status traces the latest intake revision for `repository#issue` through
`revision → admission → plan → execution → verification → review →
publication → merge → release → deployment`, keyed by the revision's
`correlation_id`. Stages that do not exist yet report `unavailable`; stages
that exist but are sealed by row-level security for the observation role
report `observation-denied` instead of failing the whole report. When the
installation has a recorded authority scope, the observation is bound to it:
a mismatched `--repository` is refused.

### Stable reason codes

`none`, `in-progress`, `unavailable`, `issue-not-observed`,
`observation-denied`, `awaiting-human`, `dependency-blocked`,
`authority-denied`, `credentials-missing`, `rate-limited`,
`budget-exhausted`, `evidence-failed`, `changes-requested`, `expired`,
`rejected`, `uncertain`, `stopped`.

The required distinctions map directly: blocked work items →
`dependency-blocked`; `authority-revoked` stops and rejected admissions →
`authority-denied`; absent credential Secret names → `credentials-missing`;
HTTP 429 responses in the model ledger → `rate-limited`; stopped/exhausted
model budgets or the 16-attempt execution bound → `budget-exhausted`;
failed verification, review, publication, merge or executor evidence →
`evidence-failed`.

### Metrics

`intakeLagSeconds`, `queueAgeSeconds`, `retryCounts` (intake, execution,
verification, review), `activeWork` (queued/claimed/running) and
`terminalFailures` per bounded stage key — fixed-name aggregates only, so
label cardinality cannot grow with cluster content.

### Read-only and redaction contract

Every generated statement runs inside `BEGIN READ ONLY` and selects only
statuses, enum-constrained reasons, timestamps, counts and digests — never
payloads, receipts, proofs, credentials, issue prose, model transcripts or
source content. `tools/test_issue_status.py` asserts the fixed exec argv,
the `BEGIN READ ONLY` envelope on every query, rejection of injection-shaped
scopes before SQL construction, and that every emitted reason code comes
from the bounded set.
