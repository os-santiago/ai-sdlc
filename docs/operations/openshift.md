# OpenShift admission profile (M5, in progress)

This page records what the runtime needs on OpenShift and what has been
validated so far, on a local OpenShift 5.0 cluster (Red Hat OpenShift Local,
CRI-O, OVN-Kubernetes). It is not yet a supported installation path.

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

## Tekton CI and the vulnerability intake (offline rendering)

The outer loop's Tekton CI catalog ([tekton-ci.md](tekton-ci.md)) and the
vulnerability intake render for OpenShift, but the installer does not apply
them yet: `./install.sh local --platform openshift --tekton-ci` is refused
until the installer wiring lands (epic #1141, items O9 and O10). The kind
rendering is unchanged, byte for byte.

On OpenShift, the OpenShift Pipelines operator provides Tekton. The installer
never downloads or applies the upstream release there. Before the installer
applies the catalog, a read-only preflight
(`tekton_ci_install.openshift_pipelines_preflight`) checks four things in
`openshift-pipelines`:

- the locked Tekton CRDs are established, and the Task, Pipeline,
  PipelineRun and TaskRun CRDs serve `tekton.dev/v1`;
- `tekton-pipelines-controller`, `tekton-pipelines-webhook` and
  `tekton-pipelines-remote-resolvers` are ready;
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
preflight names every gap it finds and changes nothing.

```bash
python3 tools/tekton_ci_install.py plan   --platform openshift --runtime-class kata
python3 tools/tekton_ci_install.py render --platform openshift --runtime-class kata   # review only
python3 tools/vulnerability_intake_install.py render --platform openshift \
  --repository OWNER/REPO --intake-login BOT > intake.yaml
```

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
  on a cluster; confirm them on the beta cluster before the installer
  applies the catalog. A Go test compiles the rendered policy with the API
  server's CEL environment and checks its verdicts
  (`runtime/k8s/internal/tektontasks/openshift_admission_cel_test.go`).

Every rewrite expects an exact number of matches in the committed manifests
and refuses anything else. A manifest change that the rewrite does not
understand therefore fails the rendering instead of passing through to
OpenShift.

The CI run clients (`tools/tekton_ci_run.py` and the controllers' Tekton
runs) still use two kind defaults:

- the kind pod identity (fixed UID, GID and fsGroup);
- the `ai-sdlc-offline` runtime class for build-test.

The OpenShift policy denies their build-test runs until they are wired to
the platform's class. Both need the same change before CI runs on
OpenShift.

## Status

| Item | State |
|---|---|
| Fixed UID 1000 under `nonroot-v2` | Validated on OpenShift Local |
| Exact pod comparison with OpenShift admission (`openshift.enabled`) | Validated on OpenShift Local for executor, verification and review pods (the additions above, plus the memory-pressure toleration and CRI-O image identity) |
| Sandbox runtime | gVisor under CRI-O fails. Kata cannot install on OpenShift Local (no RHCOS extensions). The validated run used `crun`, which gives no kernel sandbox. Kata needs a full OpenShift cluster |
| Catalog PipelineRun pod templates without fixed identity | Unit tests and the catalog and chart admission policies (CEL); not yet run on a cluster |
| Outer-loop console rollout (`console_rollout.go`) | Not covered: it compares the production pods without the profile |
| Installer path (`install.sh local --platform openshift`) | Shadow and full verification profiles installed on OpenShift Local |
| Tekton CI catalog and vulnerability intake | Rendered for OpenShift offline (`--platform openshift`); the rendered admission policy is checked with CEL. The OpenShift Pipelines preflight is implemented but not yet run against a cluster. Not applied by the installer yet (#1141 O9/O10) |
| End-to-end delivery on OpenShift | One issue went from label to merged pull request in 6.5 minutes on OpenShift Local ([evidence](../evidence/2026-11-22-evaluation-batteries-2-3-openshift.md)) |
