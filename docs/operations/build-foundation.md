# Prepare persistent closed-build infrastructure

`install.sh build-foundation` prepares administrative infrastructure on an existing
installer-owned Konflux kind cluster with a frozen AI-SDLC runtime. It never
creates an issue, signs a workflow request, writes workflow database state,
activates delivery, or releases software. Each storage slot is single-use.

Use a reviewed main container publication that contains the production migrator
observers/compiler, artifact-builder and build-controller. Resolve all identities
from the same successful publication:

```sh
python3 tools/install_images.py --include-build --run RUN_ID \
  --revision FULL_REVIEWED_MAIN_SHA --output ./reviewed-images
```

The normal `images.lock.json` remains compatible with existing installations.
`build-images.json` additionally records the exact published publisher image and
controller digest; `evidence.json` binds artifact IDs, archive digests, workflow
origin and source revision. The identical `images.evidence.json` sibling is consumed
by execution installation without a manual rename. Select the reviewed
`build-images.json` file directly; its revision must match the runtime image lock. Do not use
illustrative or locally retagged image digests.

```sh
./install.sh build-foundation plan --cluster ai-sdlc-konflux-reviewed \
  --images ./reviewed-images/images.lock.json \
  --build-images ./reviewed-images/build-images.json
./install.sh build-foundation local --cluster ai-sdlc-konflux-reviewed \
  --images ./reviewed-images/images.lock.json \
  --build-images ./reviewed-images/build-images.json
```

The explicit `--publisher-image` and `--controller-digest` pair remains supported.
Do not combine it with `--build-images`. Selecting image identities does not
approve platform trust or activate delivery.

The first local call creates only the finite desired foundation:

- A restricted `ai-sdlc-builds` namespace, dedicated service accounts, network
  policies, resource defaults and explicit immutable optional CA bundle objects.
- One original PVC/PV with `Retain` reclamation and a root-owned dedicated 4 GiB,
  32,768-inode tmpfs on the original kind node. The normal published migrator
  initializes custody and a UID/GID 1000 workspace. Its executable is extracted
  from the pinned image and hash-checked after copying to that node.
- An immutable copy of the installed Konflux registry client credential, mounted
  only in the publisher workload. No credentials are printed or stored in public
  manifests. The controller remains part of the credential trust boundary through
  its read-only dependency check.
- Native validating/mutating admission definitions compiled by the production
  migrator from the actual original slot and observed API/registry targets.

The declarative foundation manifest is
[`build-foundation.json`](../../runtime/k8s/deploy/konflux/build-foundation.json).
The runtime workloads remain managed by the main Helm chart. Root node
initialization is an explicit administrative installation operation; no runtime
component receives that permission.

## Review trust separately

The installer writes `build-trust-candidate.json` under the cluster's private
state directory and returns `awaiting-trust-review`. Compare the controller,
network implementation, configuration and complete mutating admission inventory
against the reviewed platform installation. Observation alone is not approval.
After the independent administrative review, save the accepted public document
as a separate immutable review artifact, then repeat the same command with
`--approved-trust /path/to/reviewed-build-trust.json`.

The approval is loaded before effects. Aliases and hardlinks to mutable installer
outputs are rejected. A changed current inventory is denied, never automatically
learned. Once approved, an immutable `build-trust` ConfigMap and a public
`build-desired.json` bundle bind the exact profile, original slot and image
revision. Use that bundle with the
[build runtime installation](build-runtime-install.md). Foundation preparation
alone does not prove controller readiness or issue-to-production E2E.

The administrative profile observer validates original storage custody, endpoint
inventory, admission rules, dependencies and approved platform trust. It does not
probe workload connectivity from the installer's network identity. Reports set
`networkReadinessValidated: false`. The build controller still requires successful
TCP probes from its own Pod before each build and publish effect; this gate has
no installer option to disable it. A successful observation cannot authorize a
build or substitute for runtime network validation.

An observer correction can be selected explicitly without recreating an original
foundation. Preserve `--images`, `--build-images` and the separately approved trust
from initial creation, and add `--observer-images NEW_REVIEWED/images.lock.json`
to the same `plan` or `local` command. Only the three read-only admission, trust
and profile observers use the new migrator image. Node initialization and the
admission policy compiler retain their original image; the publisher, controller,
storage slot, resource UIDs and bundle creation revision remain unchanged.
The private record stores the observer's revision and digest separately. Repeat
the explicit observer input on reapply; silently returning to a different default
observer is rejected. A drifted foundation or changed trust is still rejected.

## Reapply, status and recovery

The cluster's installation lock excludes concurrent administrative reconciles.
A durable create intent precedes each API POST. Reapply requires the same desired
body, ownership nonce and original UID. A lost create reply may be reconciled only
to that exact resource; absence, deletion, replacement or drift is rejected without
another create. Node ID, Kubernetes UID and boot identity are checked before
mutating steps. Mount identity is retained; a missing mount is never recreated.
Complete custody initialization preserves existing data and does not make a
previously used slot reusable.

`build-foundation status` accepts the same image/scope arguments, checks recorded
resource UIDs, nonces and effective desired state plus cluster/node identity, and
reports the **recorded preparation status**. It explicitly does not certify full
current profile readiness. Preserve the reviewed image lock for repeat commands.

State is mode 0600 under `~/.local/state/ai-sdlc/CLUSTER/build-foundation.json`;
API/registry credentials are never written into it. Interrupted or partial setup
retains its original evidence for diagnosis. There is no automatic teardown,
forced finalizer removal, resource adoption, storage erasure or repair. Once build
is enabled, foundation mutation is refused, even if authority is subsequently
frozen. A containment-preserving upgrade/reclamation procedure remains required.
This first implementation supports one node and one bounded slot, with tmpfs loss
on node reboot; it is a test-platform capability, not HA or production durability.

The revision that upgrades the Kubernetes client libraries to 0.37 (#1382)
changes the `ai-sdlc-build-pods` admission policy: it also refuses
`schedulingGroup`, `workloadRef` and a non-empty `evictionResponders` on build
Pods. The build transport compares the installed policy with its own exact
definition, and reapply neither replaces it (a changed desired state is
refused) nor recompiles it with the new image. An existing closed-build
installation therefore fails closed (the build transport refuses) after this
upgrade until the foundation is rebuilt from this revision, as every revision
upgrade of a closed-build installation requires. Helm and `openshift up` do
not install this policy; OpenShift installations are unaffected.

The revision that upgrades them to 0.38 (#1714) changes the policy the same
way: it also refuses a build container or init container with
`hostCgroupNamespace: true` (Kubernetes 1.38, feature gate
`CgroupNamespacesSupport`), which would share the node's cgroup namespace.
An existing closed-build installation fails closed after this upgrade until
the foundation is rebuilt from this revision. `podNetwork` (1.38) stays
admitted: `Isolated` only narrows a build Pod's networking.

## Validation

The isolated node test uses a published migrator inside an offline disposable
container. It proves initialization, data-preserving reapply, mount-ID rejection,
absence quarantine and extractor cleanup. The real Kubernetes journal fixture
proves lost-ACK recovery to an original UID, drift rejection and no recreation
following deletion. Both are explicitly administrative fixtures; they do not
simulate or claim autonomous delivery.

A separate API round-trip check exercises the same seven declarative resources,
namespace and PVC/PV through the normal durable resource journal. It waits for
PVC binding, then reapplies all ten objects and checks original UIDs. No Pod or
host mount is created; the PV points at an unused fixture path. Cleanup recovers
only original nonce/UID identities and deletes with UID preconditions.

```sh
python3 tools/verify_build_foundation_resources.py \
  --cluster ai-sdlc-konflux-reviewed --output /tmp/build-foundation-resources
```

Use a new output directory and an existing installer-owned cluster. The installer
workflow also executes this check on its disposable kind installation and retains
the sanitized report and ownership journal as artifacts, including after failure. This
checks API defaulting and durable ownership, not storage custody, native admission
policy readiness, persistent complete installation or autonomous delivery.
