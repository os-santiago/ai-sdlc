# OpenShift admission profile (M5, in progress)

This page records what the runtime needs on OpenShift and what has been
validated so far, on a local OpenShift 5.0 cluster (Red Hat OpenShift Local,
CRI-O, OVN-Kubernetes). It is not yet a supported installation path.

## Quick start: one command

For the disposable beta cluster (epic #1141), one reviewed file describes the
whole stack and one command stands it up or tears it down, so the cluster can
be recreated whenever needed:

```bash
cp examples/openshift-beta.json ocp.json   # edit: kubeconfig, context, repository, credential paths
./install.sh openshift up     --config ocp.json --plan   # offline: every step, nothing read or changed
./install.sh openshift up     --config ocp.json          # operators, sandbox, registry check, installer
./install.sh openshift status --config ocp.json          # read-only, per layer
./install.sh openshift down   --config ocp.json          # lists, then asks for the cluster name
```

`down` also takes `--remove-operators` to remove the operators that up
created, `--yes` to skip the typed confirmation, `--plan` to list what it
would delete and stop, and `--forget-state` for a cluster that is already gone.

The example selects `install.images: auto`, the verified signed image lock of
your checkout's commit ([automatic image lock](../installation.md#automatic-image-lock)).
It needs a release tag's commit or a `main` commit whose signed `containers`
run exists, and network access. It includes the console and delivery pins that
`install.flowConsole` and `install.delivery` need; the committed lock alone
lacks them. To use a reviewed lock instead, run
`tools/install_images.py --include-console --include-delivery` and set
`install.images` to the resulting `images.lock.json`. `console-images.json`
and `delivery-images.json` must sit beside it.

**State: unit-tested only.** `tools/test_openshift_up_install.py` covers it against a
mocked cluster: a fresh up, an idempotent rerun, an operator timeout, down with
and without `--remove-operators`, status, configuration validation and the
offline plan. The derived installer flags were also checked against the real
`./install.sh plan --platform openshift`. Nothing here has been run against a
live OpenShift cluster yet. In particular, the OLM channels, Kata on the
beta's nodes and the teardown of the operators are unverified.

The file (`spec/openshift-beta.schema.json`) holds no secret. It names the
kubeconfig, the model upstream document, the model credential file, the Codex
authentication file and the project manifest by path only. Relative paths
resolve against the file's directory. `install.timeout` uses the installer's
grammar, seconds or minutes (`20m`). A kubeconfig that references
certificate, key or token files by relative path is refused: the installer
copies the kubeconfig into its state directory, where those paths would not
resolve. Every structural and cross-field error is refused before anything runs, and up then validates the derived flags with the
installer's own offline `plan` before the first change. Unknown fields are
refused.

`up` runs these steps in order. Each step is idempotent: an object that already
exists is never replaced or adopted, so a rerun creates only what is missing.

1. **OpenShift Pipelines** (with `install.tektonCI`, or with
   `operators.pipelines.install: true` even without Tekton CI). up subscribes
   to nothing if it finds any trace of an existing installation: a
   Subscription of the `openshift-pipelines-operator-rh` package under any
   name in any namespace, TektonConfig `config`, an operator CSV, or a ready
   Tekton. It then waits for that installation instead. Otherwise it creates
   the Subscription in `openshift-operators` (`operators.pipelines.channel`,
   `latest` by default) and records on it that no TektonConfig existed
   before. It then waits, within
   `timeouts.operatorSeconds` (900 by default), for the CSV to reach
   `Succeeded`, for TektonConfig `config` to be `Ready`, and for the Tekton
   CRDs and deployments (`openshift_pipelines_gaps`). A Tekton older than the
   supported minimum is refused, with a hint to change the channel. With
   `operators.pipelines.install: false`, a missing operator is refused instead.
2. **Sandbox runtime** (`operators.sandbox.mode`):
   - `kata`: the sandboxed containers Namespace, OperatorGroup, Subscription
     and a KataConfig. If a Subscription of the `sandboxed-containers-operator`
     package already exists under any name, up creates none of the first three
     and only waits for that installation. Then up creates the KataConfig, then a wait for RuntimeClass `kata` within
     `timeouts.kataSeconds` (3600 by default; the MachineConfig rollout reboots
     the nodes). This mode requires `install.runtimeClass: kata`.
   - `crun`: the evaluation-only RuntimeClass with the `crun` handler, named
     after `install.runtimeClass`. It gives no kernel sandbox, so it requires
     `acknowledgeNoKernelSandbox: true`.
   - `existing` (the default): RuntimeClass `install.runtimeClass` must
     already exist.
3. **Image registry** (with `install.deliveryRegistry.mode: internal`): the
   read-only `internal_preflight`. With `configureImageRegistry: true` (off by
   default), up first sets `spec.disableRedirect: true` when the registry's
   storage redirects blob reads. That patch is cluster-wide, and down does not
   revert it.
4. **The installer**: `./install.sh local --platform openshift` with the flags
   the file derives (profile, runtime class, review, publication, merge,
   `--github-auth`, model and manifest paths, `--tekton-ci`,
   `--configure-openshift-pipelines`, delivery and delivery registry,
   vulnerability intake, flow console, timeout). Its preflights and guardrails
   all apply unchanged.
5. **Summary**: the console Route URL if one exists, otherwise
   `./install.sh console --cluster NAME`, plus the next steps. The chart's
   console Route is not on `main` yet, so up has a hook for it but does not
   configure it.

Every object that up creates carries the label `ai-sdlc.io/openshift-up=owned`
and the annotations `ai-sdlc.io/cluster-uid` (the cluster's kube-system UID),
`ai-sdlc.io/created-by=openshift-up` and `ai-sdlc.io/openshift-up-cluster`
(the configuration's `cluster` name). `down --remove-operators` matches all
of them, so one configuration never removes what another configuration
created.

Every kubectl request runs with `--request-timeout 30s`, and `helm list` has
a 60-second limit, so each wait stays within its timeout. Only NotFound, or a
resource type that the cluster does not serve yet (an operator's CRD before
its operator is installed), counts as absent. Any other read error, such as
forbidden, unreachable or timed out, stops the command. That way up never
creates a duplicate, and down never mistakes a failed read for a completed
deletion.

One OpenShift cluster holds one installation (the namespaces are fixed). up and
down refuse a configuration in these cases:
- its `cluster` name has kind or Konflux state;
- another local OpenShift record names the same cluster UID under another
  cluster name;
- for up, the cluster already has the `ai-sdlc` release or the
  `ai-sdlc-runtime` namespace but this workstation has no installer record
  for that cluster name.

The release and namespaces therefore belong to the only record of that cluster.

`status` is read-only, including the local state. It does not run the
installer's `status`, which rewrites the saved kubeconfig. It reports `ready`
only when the installer record matches, the RuntimeClass exists, every
workload the configuration installs is present with all replicas ready
(PostgreSQL, the components, plus the verifier, console and delivery
controller as configured), and, with Tekton CI, the catalog is ready. A
console Route is reported only when it targets the `ai-sdlc-flow-console`
Service.

`down` first checks that the live cluster is the one in the installer's
ownership record (cluster UID and context). If the UID matches but the context
name differs, it names the recorded context: set `context` back to that name.
`--forget-state` is only for a cluster that no longer exists. It then lists what it will delete
and asks you to type the cluster name, unless you pass `--yes`. `--plan` lists
and stops. It deletes:

- the Helm release `ai-sdlc`;
- the namespaces and cluster-scoped objects (admission policies, priority
  classes, RBAC, RuntimeClasses) annotated with this cluster's UID, the
  namespaces Helm kept (`helm.sh/resource-policy: keep`), and
  `ai-sdlc-runtime`. **Deleting `ai-sdlc-runtime` destroys everything in it,
  including the database backup PersistentVolumeClaim that Helm keeps:** the
  installation's backups are lost. The plan and the prompt say so;
- with `--remove-operators` only, what this configuration's up created, in
  this order:
  1. The KataConfig. **This reverts and reboots every worker node of the
     selected pools**, one at a time; the plan and the prompt warn about it,
     and down waits for it within `timeouts.kataSeconds`.
  2. TektonConfig `config`, only when up created the Pipelines Subscription,
     recorded that no TektonConfig existed before, and no other Subscription
     of the package exists. down waits for the original object (its UID) to
     go while the operator still runs, so the operator's finalizer removes
     the Tekton components.
  3. Each owned Subscription, then its CSV. The CSV is kept if another
     Subscription of the same package exists. down records each CSV before it
     deletes the Subscription, so a retry after an interruption still removes
     the CSV. It then waits for the CSV to go, which stops the operator.
  4. After the operator has stopped, down watches TektonConfig `config` for
     60 seconds. A copy that the operator recreated before it stopped is
     deleted. If its finalizer holds it with no operator left, down
     reports it under `leftovers`; remove that finalizer by hand.
  5. The OperatorGroup, the crun RuntimeClass and the operator Namespace.
     The OperatorGroup and the Namespace are kept while another Subscription
     or CSV in that namespace uses them (`keptInUse`).

  OLM leaves the operators' CRDs, and possibly the `openshift-pipelines`
  namespace, in place;
- finally, the local installer state of that cluster name.

It never deletes:

- the production namespace;
- operators or objects that up did not create;
- the TektonConfig feature-flag patch;
- the registry patch;
- GitHub state.

For a cluster that is already destroyed, `down --forget-state` removes only the
local state, so that `up` can record the new cluster.

kubectl and helm always run with the file's kubeconfig and context.
`tools/openshift_up.py` itself never gets a Secret: it lists the Helm release
with `helm list` only. Helm still reads its release-storage Secrets internally
for `list` and `uninstall`; nothing from them is printed. The installer that up
runs handles its own Secrets as before.

## What OpenShift changes

Every ai-sdlc workload runs as the fixed non-root UID and GID 1000, with
`fsGroup: 1000` where it needs a writable volume. OpenShift's default SCC,
`restricted-v2`, rejects these: it assigns a UID and fsGroup from the
namespace's range instead.

The standard `nonroot-v2` SCC accepts them unchanged. Admission then adds
fields that the runtime did not compile. These were measured on a pod admitted
under `nonroot-v2`:

| Added by | Field |
|---|---|
| SCC admission | `openshift.io/scc`, `seccomp.security.alpha.kubernetes.io/pod` and `security.openshift.io/validated-scc-subject-type` annotations |
| SCC admission | `spec.securityContext.seLinuxOptions.level`, the namespace's MCS level (for example `s0:c26,c5`) |
| ServiceAccount admission | one `imagePullSecrets` entry, `default-dockercfg-<5 chars>` |
| Admission, for pods that request memory | a `node.kubernetes.io/memory-pressure` toleration (`Exists`, `NoSchedule`) |
| OVN-Kubernetes and Multus, after scheduling | `k8s.ovn.org/pod-networks` and `k8s.v1.cni.cncf.io/network-status` annotations |

The pod transports compare each pod with its compiled template exactly, so
these additions would stop every execution, verification and review.

## The profile

Set `openshift.enabled: true` in the chart values. Then:

- The chart binds the `system:openshift:scc:nonroot-v2` ClusterRole, which
  grants nothing else, to two kinds of subject:
  - the component ServiceAccounts of the release namespace;
  - the `default` ServiceAccount, which workload pods run as without a token,
    in the executors, verifiers, reviewers and browser namespaces when they
    are enabled.
- The runtime configuration sets `AI_SDLC_PLATFORM=openshift`. The pod
  transports then remove only the additions in the table above, and only in
  their exact formats, before the comparison:
  - the SCC annotation must name `nonroot-v2` or `restricted-v2`;
  - the seccomp annotation must be `runtime/default`;
  - the SELinux options may carry only an MCS level;
  - there may be at most one pull secret, and it must be the default
    ServiceAccount's;
  - the network annotations are accepted only once the pod is scheduled;
  - one memory-pressure toleration, in exactly the admitted form, may be added.
- Container image identity: containerd reports the pinned digest in a
  container's `imageID`. CRI-O reports there the platform manifest it resolved
  from a pinned image index, and the exact pinned reference in `image`. Under
  the profile, the transports also accept that CRI-O form: `image` must equal
  the compiled pin exactly, and `imageID` must be a well-formed digest.

  Any other difference still fails closed, including a pod admitted under a
  privileged SCC.
- The catalog PipelineRuns the controllers create in `ai-sdlc-ci` (tool,
  delivery image and dependency refresh, dependency cache fill and overlay
  runs) drop the fixed catalog UID, GID and fsGroup (65532) from their pod
  template and keep only `runAsNonRoot: true` and the `RuntimeDefault`
  seccomp profile. The `restricted-v2` SCC then assigns the UID and the
  fsGroup from the namespace range, so the run's volumes stay writable.
  Catalog runs are still rejected on OpenShift until the catalog's OpenShift
  rendering (#1145) drops the step-level UIDs (65532, and 999 for service
  sidecars). Do not work around this by granting `nonroot-v2` or `anyuid` to
  the `ai-sdlc-ci` service accounts: those SCCs assign no fsGroup, so the run's
  workspaces would not be writable.
- The chart's DNS egress rules target the `dns-default` pods in
  `openshift-dns` on port 5353. Network policy matches the pod port behind the
  Service's port 53, so the Kubernetes rule (`kube-system`, port 53) would block
  every name lookup, including the database.

Without the value, nothing changes on other Kubernetes distributions.

## Sandbox runtime

Executor, reviewer and verification pods use the configured sandbox
RuntimeClass, `ai-sdlc-offline` by default
([per-platform classes](../security/offline-executor-runtime.md#sandbox-runtimeclass-per-platform)).
On kind its handler is gVisor (`runsc`) under containerd, with networking
disabled. On OpenShift, select the installed class with `--runtime-class`, for
example `kata` for OpenShift sandboxed containers.

On CRI-O, the same pinned `runsc` release was registered as a runtime handler
and failed in three ways:

1. **SELinux label:** gVisor rejects the SELinux process label that CRI-O adds.
2. **Namespace paths:** gVisor cannot join the UTS and IPC namespaces that
   CRI-O pins (`/var/run/utsns/...`).
3. **Exit status and output:** with both removed by a wrapper, and with infra
   containers enabled, the sandbox starts and the containers run to
   completion. However, conmon receives neither their output nor their exit
   status ("process is still alive but not a direct child").

gVisor under CRI-O is therefore not a working sandbox on OpenShift today. The
supported sandbox runtime there is OpenShift sandboxed containers (Kata). The
next M5 step is to evaluate it as the sandbox class (`--runtime-class kata`),
together with the namespace's deny-all NetworkPolicy.

OpenShift sandboxed containers 1.13 was tried on OpenShift Local 5.0. The
host has nested virtualization (AMD), and the operator installed. However,
the `KataConfig` failed at the MachineConfig step: the node could not install
the `kata-containers` RHCOS extension (`Packages not found: 9pfs, cloud-init,
gvisor-tap-vsock-gvforwarder, hyperv-daemons`). OpenShift Local's trimmed
RHCOS image does not carry the extensions content. Deleting the `KataConfig`
returned the pool to its previous configuration. Evaluating Kata therefore
needs an OpenShift cluster with the full RHCOS extensions, on bare metal or
with nested virtualization.

For a local compatibility evaluation only, the RuntimeClass can point to the
default `crun` handler. That keeps the SCC, Pod Security admission, the
read-only root filesystem, the dropped capabilities and the deny-all
NetworkPolicy, but removes the gVisor kernel boundary. Do not run untrusted
generations that way outside a disposable cluster.

## Install

The administrator prepares the cluster:

- a default StorageClass;
- the sandbox RuntimeClass (see above): its name is passed with
  `--runtime-class NAME`, and defaults to `ai-sdlc-offline`;
- a kubeconfig context allowed to create namespaces, RBAC and workloads.

The installing host still needs Docker or Podman, which generate the
installation's identities locally, and the other local installer
prerequisites.

Then the installer targets that context instead of creating a kind cluster:

```bash
./install.sh local --platform openshift --kubeconfig ~/.kube/config --context admin \
  --cluster my-openshift --repository OWNER/REPO --environment ai-sdlc-production \
  --profile verification --independent-review --publication --merge --review-repair \
  --github-auth gh-cli --codex-auth-file ~/.codex/auth.json \
  --model-upstream upstream.json --project-manifest manifest.json \
  --runtime-class kata
```

On first install the installer records the cluster's UID and the context in
its state directory, and it refuses a different cluster or context for that
`--cluster` name later. Use a `--cluster` name of its own: the installer
refuses a state directory that belongs to a kind or Konflux installation, and
it records nothing for a cluster without the OpenShift security API. Before any change it checks three things: the
OpenShift security API, a default StorageClass, and the selected RuntimeClass
when the profile runs generations. It never installs a node runtime. The
worker and the verifier repeat the RuntimeClass check before they become ready
and before each claim. The installer sets the quota headroom for the class's
pod overhead (Kata declares one) from the class itself, and a later reinstall
must repeat `--runtime-class` to keep a non-default class (the installer
refuses to switch back to `ai-sdlc-offline` implicitly). An
[installation configuration](../installation.md) can record the class as
`runtimeClass` instead, so `./install.sh local --config FILE --platform
openshift --kubeconfig ... --context ...` keeps it on every run; the file
leaves out `platform`, which accepts only `kind` and `konflux`, and a
conflicting `--runtime-class` is refused. It renders the chart with
`openshift.enabled=true`.

The model endpoint must be reachable from the cluster's pods, either at a
literal private address or over HTTPS on a public DNS name on 443
([two endpoint forms](model-gateway-adapters.md#two-endpoint-forms)). On
OpenShift Local with user-mode networking, pods reach the host's addresses
through the VM's network proxy, and the host sees the connection as coming
from its own address. For a cluster on the internet that should use the
agent-CLI model service on your workstation, see
[Expose the local model service to a remote cluster](remote-model-bridge.md).

## Delivery registry

The delivery station pushes release images to a delivery registry, and
production pulls them from it. One option selects that registry: the chart's
`delivery.registryMode` value, or the installer's `--delivery-registry` flag.
`tools/delivery_registry.py` holds the model.

The installer supports `internal` and `external` through both `plan` and
`local`. On OpenShift both modes are available; on kind only `external`. The
delivery controller reads both (#1147). Before any change, `local` with
`internal` reads the integrated registry's operator configuration, and
refuses object storage whose blob redirects are still on (see the
`disableRedirect` prerequisite below). This has not been run on a cluster
yet: it is covered by unit tests only.

| Mode | Images | Push | Pull | TLS |
|---|---|---|---|---|
| `zot` (default) | `registry.ai-sdlc-delivery.svc.cluster.local:5000/<module>` | the generated `ai-sdlc-registry-push` Secret ([production-delivery.md](production-delivery.md)) | anonymous | plain HTTP, as before |
| `internal` | `image-registry.openshift-image-registry.svc:5000/<delivery namespace>/<module>` | the dedicated `ai-sdlc-delivery-pusher` ServiceAccount in `ai-sdlc-ci`, which the chart creates. RoleBinding `ai-sdlc-delivery-image-builder` grants it `system:image-builder` in the delivery namespace. Only the push step of the push Task mounts its token | RoleBinding `ai-sdlc-delivery-image-puller` grants `system:image-puller` to `system:serviceaccounts:<delivery namespace>` and to the delivery controller | verified against the namespace's `openshift-service-ca.crt` |
| `external` | `<host[:port][/path]>/<module>` | a `kubernetes.io/dockerconfigjson` Secret that the operator creates in `ai-sdlc-ci`, named with `--delivery-registry-push-secret` | the operator's pull configuration in production | verified against the public roots, unless `--delivery-registry-insecure` is given (this requires an explicit port) |

Chart values (with `openshift.enabled: true`). The project manifest's
`delivery.registry` must equal `registry`:

```yaml
delivery:
  enabled: true
  # internal
  registryMode: internal
  registry: image-registry.openshift-image-registry.svc:5000/ai-sdlc-production
---
delivery:
  enabled: true
  # external
  registryMode: external
  registry: registry.example.net/delivery
  registryPushSecret: delivery-push
  registryEgressCIDRs: [203.0.113.0/24]
```

The installer equivalent of the external values is `--delivery-registry
external --delivery-registry-host registry.example.net/delivery
--delivery-registry-push-secret delivery-push --delivery-registry-egress-cidr
203.0.113.0/24`. `plan` and `local` accept it on kind and OpenShift. On
OpenShift they also accept `--delivery-registry internal` (use `local` in
place of `plan` to install):

```bash
./install.sh plan --platform openshift --kubeconfig ~/.kube/config --context admin \
  --repository OWNER/REPO --environment ai-sdlc-production --profile verification \
  --independent-review --publication --merge --project-manifest manifest.json \
  --tekton-ci --runtime-class kata --delivery --delivery-registry internal
```

For `internal`, the operator creates the pusher's token Secret once. The
cluster fills in the token, so nobody handles its value:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: ai-sdlc-delivery-pusher-token
  namespace: ai-sdlc-ci
  annotations:
    kubernetes.io/service-account.name: ai-sdlc-delivery-pusher
type: kubernetes.io/service-account-token
```

Only the push step mounts the token. crane's docker config, which holds the
token after login, lives on a memory-backed emptyDir that only the push step
mounts, so the token never reaches the node's disk.

To rotate the token, delete the Secret and apply the manifest again. The
cluster issues a new token and invalidates the old one, and the next push
mounts the new token. Push runs that are already in progress fail and are
retried by the next delivery. A short-lived TokenRequest token, projected
into the pod, would replace this long-lived Secret. That needs the push
TaskRun to run as the pusher ServiceAccount, rather than as the runner, which
is not the case today.

- **Validation.**
  - The project manifest's `delivery.registry` must equal the selected
    registry. For `internal` and `external`, its `baseImage` must also be an
    image of that registry. The installer and the chart both check this.
  - Both refuse options that belong to another mode.
  - `internal` requires `--platform openshift` (chart: `openshift.enabled`).
  - `external` requires a host, a push Secret name and at least one egress
    network (prefix 1 to 32; the installer also requires canonical form). The
    port must be 1 to 65535. The host must not name the zot or the integrated
    registry in any DNS form, nor `localhost`. A numeric host must be a
    routable IPv4 address.
- **Credentials.**
  - The installer and the chart reference push Secrets by name only. They
    never read, create or print them.
  - The CI runner gets no registry grant in any mode. It runs candidate
    builds and tests, and with such a grant any CI step could overwrite
    production images. For the same reason, Tekton's credential
    initialization stays disabled (`disable-creds-init`).
  - The delivery controller holds no push credential in any mode. It reads
    image facts (tag digest, revision label) from the selected registry
    only, and refuses any other host or repository prefix:
    - `zot`: plain HTTP, anonymous, as before.
    - `internal`: TLS verified only against the runtime namespace's
      `openshift-service-ca.crt` bundle (the chart mounts it as the
      `registry-ca` volume), authenticated with the controller's own
      projected ServiceAccount token, which `ai-sdlc-delivery-image-puller`
      authorizes. The token is read on every inspection, and is sent only
      over TLS and only to the registry host. Plain HTTP, a token realm on
      another host and redirects elsewhere are refused.
      **Prerequisite:** the integrated registry must serve blobs itself.
      With object storage (S3, GCS, Azure), its default
      `spec.disableRedirect: false` makes it answer blob reads with a
      redirect to a presigned storage URL. The controller never follows
      that redirect, and its egress reaches only the registry pods, so every
      delivery would stop as `registry-unavailable`. The controller then
      logs `delivery-registry-redirect-refused` with this hint (never the
      URL). Turn the redirect off once per cluster:

      ```bash
      oc patch configs.imageregistry.operator.openshift.io/cluster --type merge \
        -p '{"spec":{"disableRedirect":true}}'
      ```

      Clusters whose registry uses PVC or other non-object storage need no
      change.
      The registry must also exist: on bare-metal installs its operator
      starts with `managementState: Removed`. The installer's read-only
      preflight refuses that state and the redirect case before any change.
    - `external`: TLS verified against the system roots, anonymous (no
      pull credential). Plain HTTP is never a fallback. Only an explicit
      `registryInsecure` admits plain HTTP or an unverified certificate.
      A registry that serves blobs from a CDN or object storage on other
      hosts redirects the controller's and the push step's blob requests
      there: include those networks in `registryEgressCIDRs`, or the
      reads stop as `registry-unavailable`.
- **What the chart renders.**
  - The image prefix that the deployment admission policy enforces.
  - The admitted `registry-address` parameter, which is the registry host
    for `internal` and `external`.
  - The controller's registry egress.
  - For `internal`, the pusher ServiceAccount and the RoleBindings above.
- **Wired into the Tekton CI install.** For the CI catalog,
  `delivery_registry.catalog()` (with `push_task()` and `network_policy()`)
  builds the mode's `oci-image-append` Task: registry prefix, the pusher
  token or the external Secret mounted only into the push step, and TLS. It
  also builds the `ai-sdlc-ci-registry` egress: DNS plus the integrated
  registry pods, or the external networks. The Tekton CI install applies this
  rewrite when it receives an `internal` or `external` selection
  (`tekton_ci_install.delivery_catalog`, unit-tested on both platforms):
  `local` passes the selection to it.
- **Default unchanged.** With `zot`, which is the default or can be given
  explicitly, the installer adds no values, and the chart render and the CI
  catalog are byte-identical to an installation without the option
  (`tools/test_delivery_registry_install.py`).
- **Not supported yet.**
  - External registries signed by a private CA.
  - An `internal` registry that redirects blob reads to object storage
    (the default with S3, GCS or Azure storage): set `disableRedirect`
    as described above.
  - External registries that require a credential to read: the controller
    reads them anonymously, so such a delivery stops as
    `registry-unavailable`.
  - Live runs. The installer supports `internal` and `external`, through
    `plan` and `local`, on OpenShift (`internal` and `external`) and kind
    (`external`). The delivery controller supports both modes (#1147), and
    the Tekton CI install applies `catalog()`. None of this has been run on
    a cluster yet: it is covered by unit tests only.
  - `tools/tekton_ci_run.py maven-image` still accepts only the zot base
    image and an IPv4 `registry-address`.

## OLM prerequisites

The installer never installs operators or changes nodes. With `--tekton-ci`,
`./install.sh plan --platform openshift` prints what the administrator
installs beforehand, under `openshiftPrerequisites`. `plan` stays offline and
reads nothing from the cluster:

- `pipelinesOperator`: the OpenShift Pipelines Subscription
  (`openshift-pipelines-operator-rh` in `openshift-operators`, channel
  `latest`, `redhat-operators`) and the exact TektonConfig patch for the
  reviewed feature flags (see below).
- `sandbox.kata`: OpenShift sandboxed containers (Namespace, OperatorGroup,
  Subscription `sandboxed-containers-operator`, channel `stable`, and a
  `KataConfig`). The KataConfig creates RuntimeClass `kata`; select it with
  `--runtime-class kata`. Kata needs nodes that can run it (bare metal or
  nested virtualization).
- `sandbox.crunFallback`: a RuntimeClass with handler `crun`. It is named
  after `--runtime-class` (`ai-sdlc-offline` by default), the class that the
  rendered admission policy admits. With `--runtime-class kata` it is named
  `ai-sdlc-offline` instead, because `kata` belongs to the KataConfig. The
  policy rendered for `kata` does not admit that class, so to use it, plan
  and install again with `--runtime-class ai-sdlc-offline`
  (`runtimeClassOption`). This is for evaluation only: crun gives no kernel
  sandbox, so candidate code shares the node kernel.

The channel and catalog names are the Red Hat defaults and have not been
checked on a cluster yet. Confirm them with `oc get packagemanifest` before
applying.

## Tekton CI on OpenShift

`./install.sh plan|local --platform openshift --tekton-ci` installs the outer
loop's Tekton CI catalog ([tekton-ci.md](tekton-ci.md)) into the Tekton that
the OpenShift Pipelines operator provides (epic #1141, items O9 and O10).
`--vulnerability-intake` adds the vulnerability intake. The kind path is
unchanged, byte for byte: the kind plan output and the manifests the kind
install applies were compared against the previous revision, and
`KindApplyUnchangedTests` and `test_kind_plan_gains_no_openshift_output`
cover them.

```bash
./install.sh local --platform openshift --kubeconfig ~/.kube/config --context admin \
  --cluster my-openshift --repository OWNER/REPO --environment ai-sdlc-production \
  --profile verification --independent-review --publication --merge \
  --github-auth gh-cli --model-upstream upstream.json --project-manifest manifest.json \
  --runtime-class kata --tekton-ci \
  [--tekton-ci-node-selector KEY=VALUE] [--tekton-ci-pipelines-operator-user USER] \
  [--configure-openshift-pipelines] \
  [--vulnerability-intake --vulnerability-intake-login BOT]
```

On OpenShift:

- The installer never downloads or applies the upstream Tekton release, and
  writes nothing to `openshift-pipelines`.
- Read-only preflights run before any change and stop on the first gap, in
  this order:
  1. the intake namespace (with `--vulnerability-intake`);
  2. the OpenShift checks above;
  3. the catalog's RuntimeClass (`--runtime-class`, checked in every
     profile) and at least one node matching `--tekton-ci-node-selector`;
  4. the OpenShift Pipelines preflight (see below).

  `--configure-openshift-pipelines` patches the TektonConfig after the
  first three checks and before the fourth.
- The installer applies only the catalog rendered for OpenShift (described
  below), with the selected `--runtime-class`, `--tekton-ci-node-selector`
  and `--tekton-ci-pipelines-operator-user`, the repository manager rewrite
  when one is selected, and `delivery_registry.catalog()` for an `internal`
  or `external` delivery registry. It keeps the kind path's ownership
  checks, server dry-run admission gate and readiness check.
- `status --platform openshift --tekton-ci` reports the preflight gaps and
  the catalog's presence.
- `--runtime-class` is accepted with `--tekton-ci` on OpenShift in any
  profile, because the catalog admits it for build-test pods.

The preflight (`tekton_ci_install.openshift_pipelines_preflight`) checks four
things in `openshift-pipelines`:

- the locked Tekton CRDs are established, and the Task, Pipeline,
  PipelineRun and TaskRun CRDs serve `tekton.dev/v1`;
- `tekton-pipelines-controller`, `tekton-pipelines-webhook` and
  `tekton-pipelines-remote-resolvers` are ready;
- the `pipelines-info` ConfigMap reports Tekton Pipelines v0.65 or later.
  The operator writes any key into `feature-flags`, but only a Tekton release
  that knows `set-security-context-read-only-root-filesystem` honours it.
  That flag was added in August 2024 (tektoncd/pipeline#8186), and v0.65 is
  the first LTS release after it. This is a conservative floor. Which
  OpenShift Pipelines release ships v0.65 (believed to be 1.17) has not been
  checked on a cluster;
- the `feature-flags` ConfigMap holds the reviewed values of
  `runtime/k8s/deploy/tekton-ci/configuration.json`:

  | Key | Value |
  |---|---|
  | `coschedule` | `disabled` |
  | `disable-creds-init` | `true` |
  | `disable-inline-spec` | `pipeline,pipelinerun,taskrun` |
  | `enable-api-fields` | `stable` |
  | `send-cloudevents-for-runs` | `false` |
  | `set-security-context` | `true` |
  | `set-security-context-read-only-root-filesystem` | `true` |

- the `resolvers-feature-flags` ConfigMap sets `enable-bundles-resolver`,
  `enable-cluster-resolver`, `enable-git-resolver`, `enable-http-resolver` and
  `enable-hub-resolver` to `false`.

The administrator sets these through the operator's `TektonConfig`. The
preflight names every gap it finds and changes nothing. When the gaps are in
the configuration, the error message includes the exact command that closes
them. `plan` prints the same command under
`openshiftPrerequisites.pipelinesOperator.tektonConfigCommand`. It is a merge
patch of `spec.pipeline.options.configMaps` (the field exists from OpenShift
Pipelines 1.11; the version check above requires Tekton v0.65, about 1.17,
as the supported minimum) that sets exactly the keys above:

```bash
oc --kubeconfig KUBECONFIG --context CONTEXT patch tektonconfig.operator.tekton.dev config --type merge \
  -p '{"spec":{"pipeline":{"options":{"configMaps":{"feature-flags":{"data":{...}},"resolvers-feature-flags":{"data":{...}}}}}}}'
```

The printed command carries the installation's `--kubeconfig` and
`--context` values (placeholders where they are unknown).

**The patch is cluster-wide.** Every Tekton user of the cluster gets it:

- inline specifications are refused, which breaks Pipelines-as-Code and any
  other inline PipelineRun or TaskRun;
- the cluster, bundles, git, http and hub resolvers are disabled;
- credential initialization is disabled, so git and registry credentials
  from ServiceAccount-annotated Secrets are no longer mounted;
- the root filesystem of every TaskRun container is read-only, which breaks
  tasks that write outside their volumes.

Apply it only on a cluster dedicated to ai-sdlc, such as the disposable beta
cluster. The printed patch, the `plan` output (`tektonConfigWarning`) and the
option's help text all say so.

With `--configure-openshift-pipelines` (`local` only, off by default), the
installer applies that patch itself, then waits for the operator to
reconcile it before the preflight runs. This happens after every other
preflight and before any change to the installation's own resources. The
step is idempotent: when the configuration already holds the keys, it patches
nothing. It never installs the operator or creates the TektonConfig: a
missing or unready operator, or a missing `config` TektonConfig, is refused
before any change. The patch is not rolled back if the reconcile wait times
out or a later installation step fails. To revert it, remove the keys from
the TektonConfig by hand.

To review the rendering offline:

```bash
python3 tools/tekton_ci_install.py plan   --platform openshift --runtime-class kata
python3 tools/tekton_ci_install.py render --platform openshift --runtime-class kata
python3 tools/vulnerability_intake_install.py render --platform openshift \
  --repository OWNER/REPO --intake-login BOT > intake.yaml
```

`--vulnerability-intake` (with `--tekton-ci` and `--vulnerability-intake-login`,
on kind or OpenShift) renders the intake for `--repository` and the platform.
`plan` reports the digest of the rendering. Before any change, `local` checks
that `ai-sdlc-vuln-intake` is absent or was created by this installation, and
reads the scheduler's API egress: the cluster's `kubernetes` Service and
endpoint addresses. After Tekton CI it applies the intake under its own field
manager. The installer creates the namespace, so create the Secrets in it
afterwards: a namespace created by hand is refused. The CronJob starts
suspended. Unsuspend it with `kubectl patch` once the Secrets exist; a later
`local` keeps whatever suspend value it finds. The API addresses are read only
at install time: if the control plane's addresses change, run `local` again
to refresh the egress policy. Triage stays
rule-based: model triage and policy documents remain options of the render
command. The operator still creates the `vulnerability-intake-github-read`
and `vulnerability-intake-issues` Secrets
([vulnerability-intake.md](../architecture/vulnerability-intake.md)). The
installer never creates or reads them.

Compared with kind, the OpenShift rendering changes only the following:

- **Pod identity:** fixed `runAsUser` and `runAsGroup` values are removed, so
  `restricted-v2` assigns the namespace's UID and fsGroup. The intake's
  scheduled runs also set no UID or fsGroup. `runAsNonRoot`, dropped
  capabilities, the `RuntimeDefault` seccomp profile and
  `allowPrivilegeEscalation: false` stay as committed.
- **DNS egress:** the fetch rule and the intake's GitHub rule target the
  `dns-default` pods in `openshift-dns` on port 5353.
- **CI admission policy:**
  - It admits and requires the selected sandbox class (`--runtime-class`,
    for example `kata`) where kind uses `ai-sdlc-offline`.
  - The run template may carry only the configured node selector
    (`--node-selector KEY=VALUE`, none by default, because a sandbox class
    places its pods through its own scheduling) and no tolerations.
  - `system:cluster-admins` counts as an administrator group. The CEL
    rules see only group membership: a user who is cluster-admin through a
    ClusterRoleBinding, but not a member of that group, is not treated as
    an administrator. Such a user can't run the administrator-only
    pipelines or write other ConfigMaps in `ai-sdlc-ci`.
  - The ConfigMap policies let each publisher write and delete only its own
    bundle:

    | ConfigMap | Publishers |
    |---|---|
    | `openshift-service-ca.crt` | the kube-controller-manager's service CA publisher, and the service CA operator (`openshift-service-ca:service-ca`) |
    | `config-service-cabundle` | the OpenShift Pipelines operator, and the service CA operator |
    | `config-trusted-cabundle` | the OpenShift Pipelines operator, and the Cluster Network Operator (`openshift-network-operator:cluster-network-operator`) |

    The operator is `--pipelines-operator-user`, by default
    `system:serviceaccount:openshift-operators:openshift-pipelines-operator`.

  These identities are the platform defaults and have not yet been observed
  on a cluster; confirm them on the beta cluster. A Go test compiles the rendered policy with the API
  server's CEL environment and checks its verdicts
  (`runtime/k8s/internal/tektontasks/openshift_admission_cel_test.go`).

Every rewrite expects an exact number of matches in the committed manifests
and refuses anything else. A manifest change that the rewrite does not
understand therefore fails the rendering instead of passing through to
OpenShift.

The CI run client `tools/tekton_ci_run.py` takes `--platform openshift`.
Its runs then set no fixed UID, GID or fsGroup, the build-test pod takes
`--runtime-class` (the installation's class, such as `kata`), and the kind
node checks are skipped. The controllers' Tekton runs omit the fixed
identity under `AI_SDLC_PLATFORM=openshift` (#1143).

## Status

| Item | State |
|---|---|
| Fixed UID 1000 under `nonroot-v2` | Validated on OpenShift Local |
| Exact pod comparison with OpenShift admission (`openshift.enabled`) | Validated on OpenShift Local for executor, verification and review pods (the additions above, plus the memory-pressure toleration and CRI-O image identity) |
| Sandbox runtime | gVisor under CRI-O fails. Kata cannot install on OpenShift Local (no RHCOS extensions). The validated run used `crun`, which gives no kernel sandbox. Kata needs a full OpenShift cluster |
| Catalog PipelineRun pod templates without fixed identity | Unit tests and the catalog and chart admission policies (CEL); not yet run on a cluster |
| Outer-loop console rollout (`console_rollout.go`) | Not covered: it compares the production pods without the profile |
| Installer path (`install.sh local --platform openshift`) | Shadow and full verification profiles installed on OpenShift Local |
| Tekton CI catalog and vulnerability intake | Applied by `./install.sh local --platform openshift --tekton-ci [--vulnerability-intake]` after the OpenShift Pipelines preflight (#1141 O9/O10). Covered by unit tests with a mocked `kubectl` only: preflight gaps, the TektonConfig patch, the applied catalog, and no upstream download. The rendered admission policy is checked with CEL. Not yet run against a cluster, and the OLM prerequisites and TektonConfig `options` patch are unverified there |
| End-to-end delivery on OpenShift | One issue went from label to merged pull request in 6.5 minutes on OpenShift Local ([evidence](../evidence/2026-11-22-evaluation-batteries-2-3-openshift.md)) |
