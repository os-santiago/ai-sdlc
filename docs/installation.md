# Install AI-SDLC with Helm

The supported first installation target is **Linux amd64 + local kind**.

The optional [local Konflux environment](operations/konflux-local.md) uses
`./install.sh supply-chain` and a separate owned kind cluster. Its prerequisites
and readiness evidence are independent of the AI-SDLC runtime installation.
The same chart renders Kubernetes resources; installing into an existing
remote cluster is a separate, not yet validated onboarding path (#434).
Installing the published chart without this installer is in progress (B6):
[Helm chart installation](operations/helm-chart-install.md) lists what only
the installer produces today, how the chart is published and signed, and how
to verify it; the [Secret contract](operations/helm-chart-secret-contract.md)
lists every Secret the chart consumes.
The installer needs Python 3.11+, Git, Internet access and a working Docker
or Podman installation. Allow at least 4 CPUs, 6 GiB available RAM and
15 GiB free disk for kind, PostgreSQL and image downloads. These are initial
planning allowances, not measured production sizing. Native Windows
(including Git Bash) is not an installer host: it reports
`platform-unsupported` there before doing anything; enter through a WSL2
distribution (not yet validated) or a Linux amd64 host
([quickstart prerequisites](quickstart.md#prerequisites)).

The installer checks Linux inotify limits before creating a cluster. If it
reports a low limit, run `sudo ./install.sh host --configure-host` once and
retry the installation as your normal user. This explicit command raises
limits to the committed minima in
[`host-prerequisites.json`](../runtime/k8s/deploy/local/host-prerequisites.json),
following the [kind inotify guidance](https://kind.sigs.k8s.io/docs/user/known-issues/#pod-errors-due-to-too-many-open-files).
It preserves higher limits observed before configuration, verifies the result, and affects only the current
boot. Use your host configuration manager for persistence across reboots.
`./install.sh host` only checks; the installer never invokes sudo itself.
Serialize this explicit host change with other host configuration writers.
Linux sysctl writes do not provide an atomic maximum operation, so the installer
cannot prevent an uncoordinated administrator from racing its read and write.
The instance minimum is 1024. Concurrent kind clusters share the host's user
quota: an exhausted quota can prevent kube-proxy from starting and leave DNS or
webhooks timing out even when the open-file descriptor limit is high. This is a
minimum, not a guarantee for an arbitrary number of clusters; monitor host usage
and manage additional capacity explicitly when needed.

```bash
git clone https://github.com/os-santiago/ai-sdlc.git
cd ai-sdlc
./install.sh plan
./install.sh local
./install.sh status
```

The same `install.sh` can be downloaded and executed outside a checkout. It
clones this repository into `~/.local/share/ai-sdlc/source` before delegating
to the installer. `AI_SDLC_SOURCE_DIR` selects a different checkout location;
`AI_SDLC_INSTALL_REF` selects a reviewed commit/tag for a new clone. When a
checkout already exists, a different requested revision fails explicitly:
review and update that checkout rather than silently replacing local work.

Use `--provider podman` or `--provider docker` to select the container
runtime explicitly. `--cluster ai-sdlc-dev` creates a separate named
installation; the installer records and verifies the cluster's `kube-system`
UID and refuses to adopt an unrelated or externally recreated cluster.
Rootless runtime support depends on host configuration; the installer never
changes host privileges or silently retries as root. See the
[kind rootless prerequisites](https://kind.sigs.k8s.io/docs/user/rootless/).

The script downloads pinned kind, kubectl and Helm clients into the user's
cache and verifies archive **and extracted binary** SHA-256 values from
[`install-tools.lock.json`](../tools/install-tools.lock.json). It creates a
loopback-bound Kubernetes API and uses a dedicated kubeconfig in
`~/.local/state/ai-sdlc/<cluster>/kubeconfig`. It does not change the default
kubeconfig/context. `XDG_CACHE_HOME` and `XDG_STATE_HOME` are supported.

## Declarative local installations

Use a reviewed JSON configuration to preserve the same target across commands:

```bash
./install.sh plan --config examples/homedir.local-install.json
./install.sh local --config examples/homedir.local-install.json --github-auth gh-cli
./install.sh status --config examples/homedir.local-install.json
```

The [Homedir example](../examples/homedir.local-install.json) creates a separate
`ai-sdlc-homedir` kind cluster, scopes authority to `os-santiago/homedir`, and
selects shadow mode. `ai-sdlc-production` names the future production-test
environment inside that cluster; this does not deploy Homedir or target its
public production system. Credential import remains an explicit CLI choice.
Reapply the same `local --config` command to reconcile the installation.

The [v1 schema](../spec/local-install.schema.json) requires `apiVersion`, `kind`,
`cluster`, `provider`, `repository`, `environment`, `profile` and `images`.
Only local kind, maintenance/shadow and Docker/Podman/auto are supported.
Copy and review the example to select Docker or another target. The installer
rejects unknown fields, duplicate JSON keys, non-string values, unsupported
versions and files over 16 KiB before invoking tools. Credential fields and
active delivery modes are not accepted. Image-lock paths resolve relative to
the configuration file, regardless of the caller's current directory.

CLI scope options must match the file when both are supplied; conflicting
values fail before credential access or cluster mutation. Without `--config`,
existing CLI defaults still apply. `--timeout`, credential import/refresh and
explicit host setup remain operational flags, never implicit config actions.
`status` and `credentials` use the configured target without changing its mode.
Plans and installation reports include repository, environment and a SHA-256
of canonical configuration JSON. Image digests are recorded separately: the
configuration digest alone does not pin the contents of the referenced lock.
This is the local subset of #424; remote configuration and execution budgets
are still pending. See the [enterprise pilot](enterprise-pilot.md).

## What is installed

| Resource | Purpose |
| --- | --- |
| Six Deployments, one container each | Issue intake, admission, orchestration, worker with SCC, release decisions, relay |
| Six internal ClusterIP Services | Stable component DNS; no external delivery endpoint |
| PostgreSQL StatefulSet + PVC | Durable state and outbox, retained when the StatefulSet is removed |
| ConfigMaps | Runtime settings, frozen shadow authority policy, contract and pinned ADEV profile |
| Migration Job | Schema setup and component-role reconciliation, using the bootstrap credential |
| ServiceAccount, security contexts, NetworkPolicy | Kubernetes workload boundaries |
| Per-component Secret references | Distinct database passwords and signing identities stay out of Git and Helm values |

The ADEV profile is copied from `scanalesespinoza/adev` revision
`340f705718001ee45067e6220d64ece31fab30cd`,
`implementation/profiles/ai-sdlc.yaml`. Its digest is computed from the
packaged file and passed to the worker. Future policy updates must be
reviewed Git changes; issues cannot replace this bundle.

The local bootstrap database password is randomly generated once and sent to the
Kubernetes API over stdin. Subsequent runs reuse the existing Secret. The
password never appears in command arguments, Git, rendered chart output or
Helm values. Preserve the Secret together with PostgreSQL data; backup and
restore automation remains #442. The Quay publication robot is **not** an
installation credential: the image repository is public, so local pulls
need no publisher token.

## Component identities

### Optional local GitHub client

For an explicitly selected local account, the same installer can import the
credential of an authenticated GitHub CLI session:

```bash
gh auth login --hostname github.com
./install.sh credentials --github-auth gh-cli --provider podman
```

This command requires an existing installer-owned cluster and matching authority
repository. `./install.sh local --github-auth gh-cli` also configures it after
installation. `plan --github-auth gh-cli` reports intent without accessing `gh`
or creating credentials. The default remains `none`; there is no automatic
fallback from a GitHub App to a user credential.

[`gh auth token`](https://cli.github.com/manual/gh_auth_token) retrieves the active
credential; it does not create a PAT or narrow its existing GitHub permissions.
The installer verifies account identity, repository access and the account's
write role using bounded read-only GitHub API requests, then sends the credential
to the owned `ai-sdlc-github-client` Secret over stdin. It never prints the token,
places it in command arguments, or stores it in Git or Helm values. Reapplication
revalidates and preserves that Secret. To import the current CLI credential again,
use `credentials --github-auth gh-cli --refresh-github-credential`; replacement
preserves the Secret UID and checks concurrent changes. The account's write role
does not prove that the token grants every required API permission: the report
explicitly sets `writeCapabilitiesVerified: false`. Actual PR, merge and release
operations must check their authoritative responses and fail closed on denial.

The Secret is reserved for trusted GitHub operations. The maintenance profile
does not mount it in any workload. The shadow profile mounts it only in the
deterministic intake service; the worker and generated Jobs never receive it.
Credential validation establishes access only, not a completed
autonomous delivery cycle. GitHub App runtime integration remains tracked in #425.

### Internal component credentials

Chart 0.3 separates the bootstrap database credential from every service.
A bounded migration Job owns schema and role setup. Each service receives only
its own database LOGIN and Ed25519 identity, and refuses startup if the mounted
policy, signing key, database identity or required migration is missing.
Readiness checks those dependencies again after startup.

The installer generates eight distinct database passwords and eight signing
identities through the pinned migrator image. Private helper output is captured
with container logging disabled; Secrets are created over stdin. Only public
verification keys enter Helm values and the authority ConfigMap. No private
keys or passwords are written to Git, Helm release values or command arguments.

Reapplication preserves existing credentials and policy. New Secrets carry the
installer's cluster UID; a conflicting owner, key, scope or credential map
stops setup before those resources are changed. The default scope is
`os-santiago/ai-sdlc` and the test environment `ai-sdlc-production`; use
`--repository` and `--environment` to select another scope on first install.
These flags do not silently rewrite an existing authority policy.

Keep the component Secrets, the migrator credential map, authority ConfigMap
and database together when preparing a backup. Losing a signing Secret requires
restoration or a reviewed key rotation; reinstalling does not manufacture a new
key under an existing trusted public key.

## Shadow intake

For the optional executor containment prerequisite, use
`./install.sh sandbox --config examples/homedir.local-install.json` after
installation. It installs a pinned offline gVisor RuntimeClass inside the owned
kind node and runs adversarial conformance checks; it does not enable delivery.
See [offline executor runtime](security/offline-executor-runtime.md).

The opt-in [shadow profile](../runtime/k8s/deploy/local/profiles/shadow.json)
connects GitHub issues to signed admission and durable plans. Its authority
ceiling remains `shadow`: there is no model invocation, artifact execution,
PR, merge, release or deployment. The default profile remains maintenance.

```bash
./install.sh plan --profile shadow
./install.sh local --profile shadow --github-auth gh-cli --provider podman
./install.sh status --provider podman
```

`plan` never reads a GitHub credential. Installation requires an explicitly
imported credential or the explicit `--github-auth gh-cli` import option. The
actor allowlist resolves the numeric account ID from that validated credential;
issue text cannot authorize a different actor. The reviewed
[intake policy](../runtime/k8s/deploy/local/intake-policy.json) selects the
`ai-sdlc:shadow` label, `main` base branch, polling interval and page bound.
The profile's strict contract requires an explicit acceptance-criteria section,
bounded criteria and a body of at least 120 characters. Unknown or malformed
shadow contract fields reject startup rather than falling back to defaults.

Create a normal GitHub issue and apply `ai-sdlc:shadow` using the authorized
account. Intake reads GitHub itself; do not POST events to internal services.
Issue closure or removal of authorization records a withdrawal. Reopening or
reverting content records a new monotonic generation; delayed old events cannot
replace newer admission or plan state. Accepted plans remain blocked because
this profile grants no execution authority. GitHub reads are snapshots; later
execution/release integration must revalidate current eligibility before effects.

Observe the resulting signed deliveries and database state without submitting
tasks or changing workflow state:

```bash
python3 tools/verify_shadow_intake.py --provider podman --issue <number>
```

Use `--minimum-generation 2 --expected rejected` to observe a subsequent
withdrawal, or increase the generation for reopening. This observer verifies
only the shadow path and requires that no execution/release records exist.
For a policy stop, select `--expected needs-human`, `needs-clarification` or
`requires-decomposition`. These outcomes require two signed deliveries and
receipts with zero plans; a successful observation does not approve the issue.
It does not claim autonomous delivery.

Shadow adds public IPv4 HTTPS egress only for intake, excluding private,
loopback and link-local ranges. Standard NetworkPolicy cannot restrict DNS
names: the client fixes `api.github.com`, verifies TLS and rejects redirects.
Sites requiring a network-level hostname allowlist need an approved egress
proxy or CNI-specific policy. Other components receive no public HTTPS rule.

Full scans restart in creation order so concurrent edits cannot permanently
exclude an old issue through an update-time cursor. A scan exceeding 90 seconds
or the configured page bound reports incomplete coverage and retains its last
complete-scan watermark. Larger repositories may require future continuation
support; this release does not claim coverage of an unvisited suffix.

Reapply with the same `--profile shadow` selection to preserve this desired
state. `./install.sh local --profile maintenance` freezes authority and returns
all services to observation without deleting issue history, credentials or data.
The installer only configures infrastructure; it does not manufacture issue
events or complete a workflow stage.

The table below addresses a separate installation named `ai-sdlc-dev`; the
commands above, which omit `--cluster`, address the default `ai-sdlc`. Keep the
same `--cluster` name and `--provider` when switching profiles and checking the
result: the name selects the installation, `--provider` the container runtime
it was created with (`auto` prefers Docker when both are installed), and
`--profile` its authority:

| Step | Maintenance | Shadow |
| --- | --- | --- |
| Apply | `./install.sh local --cluster ai-sdlc-dev --provider podman --profile maintenance` | `./install.sh local --cluster ai-sdlc-dev --provider podman --profile shadow --github-auth gh-cli` |
| Check | `./install.sh status --cluster ai-sdlc-dev --provider podman` | `./install.sh status --cluster ai-sdlc-dev --provider podman` |

Under `shadow` an accepted issue produces a signed, blocked plan: the profile
grants no execution authority, so nothing is merged, released or deployed and
no release is delivered. `status` reports the named cluster's state under
either profile without changing its mode.

## Git-managed desired state

The source of truth is the chart plus committed
[`local/values.yaml`](../runtime/k8s/deploy/local/values.yaml),
[`local/kind.yaml`](../runtime/k8s/deploy/local/kind.yaml) and
`local/images.lock.json`. Checkout a reviewed revision before installing.
Every runtime image is pinned to its Quay digest; the lock is validated
before any cluster mutation. `plan` validates/renders configuration and
reports intended images without creating a cluster or changing Kubernetes.
It may populate the verified client-tool cache.

Run `./install.sh local` again to reconcile the committed desired state.
The installer waits for kind networking and storage before starting application
setup. Each Helm revision runs a new bounded migration Job. Readiness polling
allows recovery after an earlier infrastructure outage without rotating keys
or deleting the database. `--timeout` bounds each wait operation, not the total
installer duration; an unsuccessful wait still exits nonzero.
Helm owns workload updates, and a config checksum rolls Deployments when
their configuration changes. This first version provides **explicit
reconciliation**, not continuous drift correction. No Flux or Argo CD is
installed. Argo CD can be considered when unattended reconciliation becomes
a requirement; its source would remain this same chart and values.

Persistent state and unrelated cluster resources must survive reapplication.
The installer does not implement automatic database rollback, production
backup or destructive uninstall. Helm history/rollback is available for
compatible manifests; database downgrade safety is not implied (#441).

## Automatic image lock

`./install.sh local` (and `plan`) accept `--images auto`: the installer finds
and verifies the image lock of its own checkout, so you never pass a workflow
run ID, a commit SHA or a lock path by hand:

```bash
./install.sh local --cluster my-eval --repository OWNER/REPO --images auto --flow-console ...
```

The same resolver is a command of its own when you want the lock first, or the
images of a release instead of the checkout:

```bash
python3 tools/install_images_auto.py --include-console              # this checkout
python3 tools/install_images_auto.py --tag latest --include-console # newest v* release
python3 tools/install_images_auto.py --tag v0.1.0-alpha.2           # one release
python3 tools/install_images_auto.py --revision FULL_COMMIT_SHA     # one main commit
```

It prints the lock path and the publication it came from. How it decides:

1. **Revision.** The checkout's `HEAD` commit (default), the commit of a
   release tag (annotated tags are followed; `latest` is the newest
   non-draft release whose tag starts with `v`), or the given full SHA.
2. **Publication.** The successful `containers` push run on `main` of that
   commit. A `main` commit without a run of its own (it changed no
   `runtime/k8s/**`, `tools/**`, `install.sh` or `containers.yml`, the
   workflow's path filter) uses the nearest earlier publication whose Git
   objects at those paths are identical, so it installs images built from
   exactly the same inputs. The lock then records that publication's commit
   as its tag.
3. **Verification.** That run is resolved by
   [`tools/install_images.py`](operations/image-lock-upgrades.md) itself:
   the same identity checks as `--run RUN_ID --revision SHA`, and strict
   keyless signature verification of every image (the unsigned-legacy
   exception is never used). The files written are the same, plus
   `resolution.json` (requested commit or tag, image commit, run, match).
4. **Cache.** The verified set is stored per requested commit and image set
   under `$XDG_STATE_HOME/ai-sdlc/_image-locks/<commit>-<core|console|...>`
   (default `~/.local/state`), in a private directory. A re-run validates
   the cached set (lock, pins and evidence must agree and record every
   signature as verified) and reads no network; `--refresh` resolves it
   again. `--output DIR` writes the set to another directory instead.

**Cache trust model.** The cache is trusted as same-user state: a reused set
is checked for completeness and self-consistency, but its signatures are
**not** re-verified with cosign (only `--refresh` verifies them again). The
resolver therefore checks the default cache location before any network
read. The state base (`$XDG_STATE_HOME`, default `~/.local/state`; created
with its parents when missing; it may be a symbolic link) must be owned by
you or root and not writable by others. Group-writable is accepted, because
with a private user group and umask 002 it is the norm. `ai-sdlc/` and
`_image-locks/` below it must be real directories owned by you. They are
created with mode 0700, and if one is group- or other-writable it is
tightened to 0700, with a notice. Anything owned by another user, a
foreign-writable base, or a symbolic link below the base is refused. Each resolution
stages its files in a private directory of its own, so concurrent runs never
share a partial set, and a freshly written set is validated like a cached one
before its path is returned. For the checkout's own commit, the container
inputs compared in step 2 are read from the local Git checkout, not from the
GitHub API. Only a full commit SHA (or the checkout default) is reused from
the cache without network access: `--tag vX.Y.Z` and `--tag latest` always
call the GitHub API to resolve the tag to a commit first, and `latest` is the
newest non-draft `v*` release in the API's creation order, prereleases
included. `--images ./auto` also selects the resolver (the path normalizes to
`auto`); pass an absolute path to use a lock file named `auto`.

It refuses by name and writes nothing when it cannot produce a verified lock:

| Refusal | Meaning |
|---|---|
| `InstallerRevisionUnknown` | The installer is not a Git checkout; pass `--tag` or `--revision` |
| `TagNotFound` | The tag does not exist, is not a `v*` tag, or names no commit |
| `RevisionNotOnMain` | The commit is not on `main` (local or branch work publishes no signed images) |
| `RunPending` | The commit's `containers` run has not completed; retry later |
| `NoSignedRun` | The run failed, or no publication built from the same inputs exists |
| `GitHubAuthenticationRequired` | Run `gh auth login`: GitHub serves workflow artifacts only to authenticated clients, even for this public repository |
| `VerificationFailed` | The publication or an image signature did not verify |
| `CachedLockInvalid` | An existing set is incomplete or altered; remove it or pass `--refresh` |

An authenticated `gh` CLI is used when available; otherwise the lookup runs
anonymously against the public API and stops at the artifact download with
`GitHubAuthenticationRequired`. `cosign` comes from the installer's pinned,
checksum-verified tool cache. In a configuration file, `images` stays a lock
path; `auto` applies to the command-line option. Library callers use
`install_images_auto.resolve_image_lock(revision=None, include_console=False,
output_dir=None, *, include_delivery=False, refresh=False)`, which returns the
lock path or raises one of the refusals above.

## Installation readiness versus autonomous delivery

The default profile installs **maintenance mode**. Helm readiness means the six
services have valid component identities and database permissions, and the migration Job completed. It does not mean an issue was delivered.
HTTP mutation routes return `503 runtime_in_maintenance`; relay delivery and
generative execution are disabled. The chart rejects `runtime.mode=active`
until isolated execution and authoritative publication are implemented.
No model/API/GitHub write credentials are mounted in this mode.

The pinned kind node image includes kindnet with
[NetworkPolicy enforcement](https://github.com/kubernetes-sigs/kind/blob/69b56db7/images/kindnetd/cmd/kindnetd/main.go).
Each local apply verifies that capability with disposable positive and negative
connectivity tests instead of assuming a CNI's feature set. The probes establish
baseline connectivity, egress denial, selective egress, unrestricted egress
again, ingress denial and restored connectivity, then remove the temporary
namespace using an atomic UID precondition. An API/exec error is a failure,
never evidence of a blocked connection. Installation succeeds only after these
tests pass. No additional network controller is installed.

These probes do not submit runtime tasks or modify workflow state. A process
interrupted during testing can leave an `ai-sdlc-netcheck-*` namespace; inspect
its ownership label before removing it. The probe Pods run under the restricted
Pod Security policy without runtime credentials or service-account tokens.

Existing clusters must provide their own compatible network plugin:
[NetworkPolicy requires enforcement support](https://kubernetes.io/docs/concepts/services-networking/network-policies/).
The conformance test proves network behavior at installation time; it does not
prove future generated-workload isolation, application authentication or
continuous enforcement. Those additional boundaries remain #421/#422.

Independent verification, PR/merge/release and
production promotion remain tracked under #153. The experimental CodexCLI
wrapper is not installed or authenticated by this infrastructure installer.
Do not submit synthetic tasks to internal endpoints to claim E2E success.

## Image construction and promotion

GitHub Actions [`containers.yml`](../.github/workflows/containers.yml) builds
all seven component Containerfiles on pull requests, without publishing or
receiving Quay secrets. Pushes to `main` and trusted `build/**` branches,
or manual dispatch on those branches, publish to:

```text
quay.io/os-santiago/ai-sdlc:<component>-<full-git-sha>
```

The initial platform is `linux/amd64`. BuildKit produces SBOM/provenance
attestations and a per-component image identity artifact. On pushes to `main`,
the build job also generates a CycloneDX SBOM of each pushed digest. A separate
`sign` job, the only one that can request an OIDC token, signs each digest
keyless with cosign (Fulcio and Rekor) and attests the SBOM to it. `tools/install_images.py` verifies those signatures before writing
an image lock ([automatically](#automatic-image-lock) with `--images auto`); see [reviewed image-lock upgrades](operations/image-lock-upgrades.md#signature-verification). Publication uses
repository secrets `QUAY_ROBOT_USERNAME` and `QUAY_ROBOT_TOKEN`, configured
with `gh secret set`; their values must never be written into this chart.
Do not allow untrusted collaborators to push publishing branches or edit
publication workflows.

Publication does not change deployed state. Promote a verified build by
updating `local/images.lock.json` in a reviewed PR with the six service digests and migrator artifact
digest, then reapply the installer. The workflow does not ingest issues,
invoke SCC for work, merge PRs or advance AI-SDLC delivery stages.

## Validation and troubleshooting

```bash
./install.sh tools
python3 -m unittest discover -s tools -p test_install.py -v
AI_SDLC_TEST_HELM=<verified-helm-path> python3 -m unittest discover -s tools -p test_helm.py -v
./install.sh local --provider podman
python3 tools/verify_local_install.py --provider podman
./install.sh status --provider podman
./install.sh doctor --provider podman
./install.sh status --provider podman --issue <number>
```

`./install.sh quickstart` runs the prerequisite checks, `plan`, `local` and
the doctor for a first evaluation installation from a few answers;
`./install.sh console --cluster <name>` port-forwards its flow console and
`./install.sh uninstall --cluster <name>` removes an installer-owned kind
cluster and its local state (a dry run until `--yes`). See
[Quickstart in one command](quickstart.md).

`./install.sh doctor --cluster <name>` checks an existing installation
read-only and prints a JSON report with a stable reason code and a remedy per
check; it exits nonzero when a check fails. See
[Installation doctor](operations/doctor.md).

`./install.sh status --issue <number>` traces an issue's admission, plan,
attempt, publication, merge and release/deployment evidence read-only, with
stable reason codes; missing stages are explicitly `unavailable`. See
[issue status](operations/doctor.md#issue-status).

`test_helm.py` needs the pinned Python packages in
[`quality-requirements.txt`](../tools/quality-requirements.txt). CI uses Docker
for its kind installation and repeat-apply check. Both paths exercise the
same entrypoint and manifests. The verifier compares all component and database Secret identities
and content, authority policy, PVC/volume identity and applied migration count before and after
reapplication. It also checks the six Deployment digests, readiness and the
worker's actual UID. It never submits a work item or advances delivery.

Observed on 2026-11-14: fresh kind/Podman installation and repeat application
passed on Linux amd64, with five ready services plus PostgreSQL, preserved
credentials/storage/migrations and worker UID 1000. The selected images come
from source revision `5fd38f90dc7a55f5e210c5bf729eae2b96ffc24a`, published by
[Actions run 43646059156](https://github.com/os-santiago/ai-sdlc/actions/runs/43646059156).
[Docker/kind CI run 43646250244](https://github.com/os-santiago/ai-sdlc/actions/runs/43646250244)
also passed fresh installation and repeat application. These are installation
results in maintenance mode, not autonomous delivery or production evidence.

Observed on 2026-11-15: chart 0.3 with source images `b445938` passed local
kind/Podman recovery and reapplication, preserving all 18 Secrets, authority,
PVC and migrations, with five ready services and worker UID 1000. Read-only
database inspection confirmed eight distinct managed LOGINs without elevated
role flags. [Docker/kind run 43657544998](https://github.com/os-santiago/ai-sdlc/actions/runs/43657544998)
passed fresh installation and reapplication. The local test exposed exhausted
host inotify limits and stale Deployment failure conditions; committed host
preflight, dependency waits and bounded Helm readiness polling address those
observed failures. This evidence still concerns maintenance installation only.

The first local trial exposed a non-numeric worker image user rejected by
Kubernetes; this was corrected before the pinned build above. Database/DNS
startup ordering now causes Kubernetes startup retries rather than silently
running without persistence. Initial pod restarts while PostgreSQL becomes
ready are expected. The installer has a finite wait timeout; Kubernetes may
continue retrying pods after the installer exits with failure.

- **Missing tool/runtime:** install Python/Git and Docker or Podman. The
  installer downloads the Kubernetes clients itself.
- **Existing cluster without ownership record:** choose another `--cluster`;
  do not delete someone else's cluster or fabricate ownership metadata.
- **Image digest missing:** finish a successful publication and commit its
  seven digests. The installer does not fall back to mutable development tags.
- **ImagePullBackOff:** check registry connectivity and whether the committed
  digest exists. Never put the publishing robot token in the image values.
- **Database startup failure:** inspect PVC/storage and the database Secret;
  components refuse to silently switch to stateless operation.
- **Helm timeout:** the installer prints the containers that are not ready,
  with their waiting and termination reasons, read from
  `kubectl get pods`. Resolve the cause and rerun. A failed install exits nonzero
  and keeps its diagnostic state instead of deleting the cluster or data.
- **Model upstream unavailable (`model-upstream-unavailable`):** with
  `--model-upstream`, `./install.sh local` probes the model service from
  the host before any cluster change. It refuses when the upstream does not
  answer, for example HTTP 502 from a retired model; a timeout or a lost
  connection is attempted again within the same 30-second window, up to 3
  attempts, and the refusal lists each attempt. A rollout whose model
  gateways fail their startup benchmark is named the same way. Fix the
  upstream or select another model. On a host that cannot reach an upstream
  the cluster can, pass `--skip-model-probe`. See
  [model upstream availability](operations/model-gateway-adapters.md#model-upstream-availability)
  and the doctor's [`model-upstream`](operations/doctor.md#model-upstream) check.

Chart 0.2 changes the previous single-pod layout to separate Deployments and
Services. Existing 0.1 adopters must review a rendered diff and preserve
database credentials/PVCs; the new installer is tested as a fresh local
installation, not an automatic migration of existing production clusters.

Chart 0.3 requires its matching image lock, including the migrator digest.
An upgrade from 0.2 retains the bootstrap database Secret and PVC, creates
separate service identities and applies the additive signed-delivery migration.
Do not combine a 0.3 chart with older service images: older binaries do not use
the new identity/readiness boundary. Migration and role provisioning are
installation operations; they do not enqueue issues or advance delivery state.

The administrative `prepare` command also requires PyYAML. Install the pinned installer validation dependencies in a Python virtual environment with `python3 -m pip install -r tools/quality-requirements.txt` before using it. Ordinary installation does not require this additional parser.
