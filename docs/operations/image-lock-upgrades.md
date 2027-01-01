# Reviewed image-lock upgrades

The installer consumes immutable image digests from Git. A newer source checkout
alone does not change the installed images. Prepare the next lock from an exact,
successful `containers` publication on `main`:

```bash
python3 tools/install_images.py --run RUN_ID --revision FULL_COMMIT_SHA --output /tmp/reviewed-ai-sdlc-images
```

To find the run and revision automatically (from the checkout, a release tag or
a main commit) with the same verification, use `tools/install_images_auto.py`
or `./install.sh local --images auto`; see
[automatic image lock](../installation.md#automatic-image-lock).

Use Python 3 on Linux and an authenticated `gh` CLI with read access to the
repository's Actions artifacts. Both identifiers are explicit: the tool never
selects an implicit latest build or accepts PR/build-branch artifacts. The output
directory must be new. The command reads GitHub, the registry and the Sigstore
transparency log, and writes local files only.

Before writing anything, it verifies each image's keyless signature (see
[Signature verification](#signature-verification)).

The resolver requires all nine component identity artifacts from the same
successful push run, exact source revision, repository, workflow and platform.
It verifies each downloaded ZIP against GitHub's reported SHA-256 and size,
accepts one bounded JSON entry, rejects duplicate fields and checks all identity
fields. GitHub responses have a 1 MiB file limit, 30-second request limit and
180-second overall work limit. Missing, duplicate, expired or mismatched
artifacts fail before an installer lock is written.

With `--include-console` the resolver also requires the
`console-image-flow-console` artifact of the same run, verifies its signature
with the others, and writes `console-images.json` beside the lock for
`./install.sh local --flow-console`. The image lock itself is unchanged.

With `--include-toolchain` the resolver also requires the toolchain image
artifacts of the same run (`toolchain-image-playwright-java`), verifies their
signatures with the others, and writes `toolchain-images.json`
(`ai-sdlc.toolchain-images/v1`: the revision and each image as
`quay.io/os-santiago/ai-sdlc@sha256:...`). Toolchain images run no ai-sdlc
code. A project manifest references one as its `verification.image`; the
installer does not read this file, and the image lock is unchanged. See
[the Playwright Java toolchain image](project-manifest-installation.md#the-factory-playwright-java-toolchain-image).

### Signature verification

Before it writes any file, the resolver verifies the keyless signature of every
resolved image digest (all nine, or up to sixteen with the `--include-*`
options). On a push to `main`, the `images` job of `containers.yml` builds and
pushes each image, records its digest, and generates a CycloneDX SBOM of that
digest. It uploads the SBOM with its SHA-256 and size. The separate `sign` job
is the only job that can request an OIDC token, and it runs no third-party
action. It checks each SBOM's digest and size, then uses a checksum-pinned
cosign to sign each digest and attest the SBOM to it. A GitHub OIDC token yields
a short-lived Fulcio certificate, and the signature is recorded in the Rekor
transparency log. No long-lived signing key exists. Tags are never signed or
verified.

The digest that `sign` signs comes from the `images` job's artifact in the same
workflow run. The signature therefore attests "built and published by this
workflow on `main` for this revision". It is not an independent measurement
of the build.

For each image the resolver runs the pinned cosign with:

| Flag | Value |
|---|---|
| `--certificate-identity` | `https://github.com/os-santiago/ai-sdlc/.github/workflows/containers.yml@refs/heads/main` |
| `--certificate-oidc-issuer` | `https://token.actions.githubusercontent.com` |
| `--certificate-github-workflow-repository` | `os-santiago/ai-sdlc` |
| `--certificate-github-workflow-ref` | `refs/heads/main` |
| `--certificate-github-workflow-trigger` | `push` |
| `--certificate-github-workflow-sha` | the requested revision |

The image is addressed only as `quay.io/os-santiago/ai-sdlc@sha256:...`. A
signature from another workflow, branch, trigger or revision does not verify.
cosign 3.1.6 is pinned with its SHA-256 in
[`install-tools.lock.json`](../../tools/install-tools.lock.json). The resolver
fetches it into the same checksum-verified cache as `./install.sh tools`. It is
never taken from `PATH`. Installation commands fetch only kind, helm and
kubectl. `./install.sh tools` fetches all four.

### The cosign pin

The lock is the repository's only cosign version: the `containers`, `chart` and
`release-bootstrap` workflows download the same URL and check the same SHA-256,
and `security-log-sign` requests the same release from `sigstore/cosign-installer`
(`test_install_images.py` fails on any other cosign pin in a workflow). The pin
must stay at or above 3.1.6. Earlier releases are affected by
[GHSA-fx35-mq7g-6g98](https://github.com/sigstore/cosign/security/advisories/GHSA-fx35-mq7g-6g98)
(high, fixed in 3.1.3 and 2.6.5): `verify-blob` and `verify-blob-attestation`
accept a legacy JSON bundle whose `cert` field holds a bare public key and then
skip the `--certificate-identity` and `--certificate-oidc-issuer` checks. It
does not affect `cosign verify` of images, but it affects the `verify-blob`
check in `release-bootstrap`, the adopter checks in the quickstart and
[security-log.md](../security-log.md), and the bootstrap check of
`sigstore/cosign-installer` v4.1.2, which bootstraps with 3.0.6 (v4.1.4 uses 3.1.5).
Earlier releases are also affected by the 2026-12-03 advisories fixed in
3.1.6. One of them applies to the resolver directly:
[GHSA-8984-84r5-8mvx](https://github.com/sigstore/cosign/security/advisories/GHSA-8984-84r5-8mvx)
(`cosign verify` reported an image as signed when the trusted signer had
attached only an attestation, such as the SBOM attestation `containers.yml`
adds; the workflow signs before it attests, so a published digest is not
expected to carry an attestation without a signature). The others are
[GHSA-m887-h3mp-ww97](https://github.com/sigstore/cosign/security/advisories/GHSA-m887-h3mp-ww97),
[GHSA-vv3j-mww7-7h5p](https://github.com/sigstore/cosign/security/advisories/GHSA-vv3j-mww7-7h5p)
and [GHSA-2x42-5f92-cm4x](https://github.com/sigstore/cosign/security/advisories/GHSA-2x42-5f92-cm4x).

To move the pin, take the SHA-256 of `cosign-linux-amd64` from the release's
`cosign_checksums.txt` and check the binary's own Sigstore bundle with the
currently pinned cosign before committing it:

```bash
V=v3.1.6
base=https://github.com/sigstore/cosign/releases/download/$V
curl -fsSLO "$base/cosign-linux-amd64" -O "$base/cosign-linux-amd64.sigstore.json" -O "$base/cosign_checksums.txt"
grep ' cosign-linux-amd64$' cosign_checksums.txt && sha256sum cosign-linux-amd64
cosign verify-blob cosign-linux-amd64 --bundle cosign-linux-amd64.sigstore.json \
  --certificate-identity keyless@projectsigstore.iam.gserviceaccount.com \
  --certificate-oidc-issuer https://accounts.google.com
```

Then update the lock (`version`, `url`, `sha256` and `binarySha256`, which are
equal for this single binary), the `COSIGN_URL`/`COSIGN_SHA256` of each
workflow, `cosign-release` in `security-log-sign.yml`, and `COSIGN_*` in
`tools/install_bootstrap_release.py`. Before merging, run the resolver once
against a recent signed `main` publication with the new binary, because cosign
changes can alter verification or the `no signatures found` message that
`ImageUnsigned` depends on.

Observed on 2026-12-09 when moving from 3.0.6 to 3.1.6 (#1136): the 3.1.6
binary matched `cosign_checksums.txt` and its bundle verified with both 3.0.6
and 3.1.6 under the Sigstore release identity above. The resolver with 3.1.6
verified all nine images of a `main` publication signed by the 3.0.6 workflow
(`legacyAccepted: false`), `cosign verify-attestation --type cyclonedx`
verified an SBOM attestation, and an image published before the signing
cutover still failed with `no signatures found`. Every flag the workflows and
the resolver pass (`sign --yes`, `attest --yes --type --predicate`,
`sign-blob --yes --bundle`, `login --username --password-stdin`, and the
`verify` certificate options) is present and not deprecated in 3.1.6.

Verification fails closed. The first failure stops the resolver before it
writes any file, and names the error and component:

| Error | Meaning |
|---|---|
| `ImageUnsigned` | The registry holds no signature for the digest. cosign has no machine-readable status for this, so it is recognized from cosign's `no signatures found` message. Any other failure, including a changed message, is reported as `ImageSignatureRejected`, which is never treated as legacy. |
| `ImageSignatureRejected` | A signature exists but does not match the expected identity, or verification could not complete (registry, Rekor or trust root unreachable). |
| `ImageVerificationUnavailable` | A kind of `ImageSignatureRejected`: cosign kept failing on a transient network error (DNS lookup, connection refused or reset, timeout, 502/503/504, too many requests) while reaching the registry, Rekor or the trust root. Such a failure is verified again after 2, 5, 10 and 20 seconds, within 180 seconds for the image and the overall deadline, and only with at least 10 seconds left for the attempt. A message that also names a mismatch cause (for example `none of the expected identities`) is a plain `ImageSignatureRejected` and is never retried, nor is any other failure; cosign's `no matching signatures:` prefix alone is not a cause, since it also precedes a failed signature download. |
| `ImageVerificationTimeout` | One attempt took more than 90 seconds, one image with its retries more than 180 seconds, or all images more than 900 seconds. |
| `UnsignedLegacyNotEligible` | `--allow-unsigned-legacy` was passed for a revision that contains the signing cutover sentinel. |

`evidence.json` records the expected identity and issuer and, per component,
`verified` or `unsigned-legacy`.

#### Publications from before signing

Images published before the `sign` job existed are unsigned. The cutover is
marked by a sentinel file versioned with the workflow,
[`.github/image-signing-cutover`](../../.github/image-signing-cutover). A
revision that contains it publishes signed images. A unit test fails if
`containers.yml` signs and the sentinel is missing. The resolver reads the
sentinel from the exact commit's Git tree through the GitHub API
(`git/commits/<sha>`, then the root tree, then `.github`). The response must
name the same commit, and truncated trees are rejected, so no branch or tag
name can stand in for the revision.

By default, the resolver refuses unsigned images. An operator may pass
`--allow-unsigned-legacy` deliberately. If the revision contains the sentinel,
the flag is refused (`UnsignedLegacyNotEligible`). Every revision from the
cutover onward must therefore verify, and stripping signatures from the
registry cannot downgrade a signed publication. For an older revision, each
image is still checked. An unsigned image is recorded as `unsigned-legacy`; a
signature that exists but does not verify is still rejected. Prefer a signed
publication; the flag exists only to keep reviewed older locks reproducible.

The upgrade tools resolve publications through the same library and always
verify signatures (`resolve()` has no default for `verify`). They apply the
same cutover without a flag: a revision with the sentinel must verify, and an
older one may be unsigned but never carry an invalid signature. They target
explicit, reviewed revisions, most of which predate signing.

Not yet covered: the resolver does not check the SBOM attestation, and
installation from an already-committed lock does not verify signatures.

`images.lock.json` contains the six installed services and migrator, in the
installer's existing schema. `evidence.json` also records the model-mailbox image and the optional verifier
image. Verification mode requires the latter from the exact same publication.
Review the generated lock and evidence in a focused PR, retaining the workflow
URL and source revision. Commit the reviewed lock to
`runtime/k8s/deploy/local/images.lock.json` and its public publication record.

### Third-party tool images of the Tekton CI catalog

The CI catalog's own tool images are not part of this lock. Each is pinned by
digest in its Task, and `tools/tekton_ci_install.py` (`ci_manifests`) refuses
any `image:` without one. The image pipeline's tools are:

| Step of `oci-image-append` | Image | Pin |
|---|---|---|
| `layer` | the catalog's Maven image (GNU tar) | digest, shared with the Maven tasks |
| `push` | `gcr.io/go-containerregistry/crane` (debug, BusyBox shell) | digest |
| `sbom` | `ghcr.io/anchore/syft:v1.58.0-debug-nonroot` | tag and multi-arch index digest |
| `normalize` | the catalog's Python image (Python standard library only) | digest, shared with `dependency-overlay-claim` |
| `attach` | `ghcr.io/oras-project/oras:v1.5.0` | tag and multi-arch index digest |

GitHub Actions does not use this image. The `sbom` workflow and the
`containers` images job install Syft with `tools/ci_install_syft.py`, the only
Syft pin in `.github` (a release asset with its SHA-256, checked by
`tools/check_syft_pins.py`). Its docstring describes how to move that pin.
The CI pin and the Tekton pin are versioned separately.

To move the syft or oras pin, take the index digest of the new release tag
(`skopeo inspect --format '{{.Digest}}' docker://ghcr.io/anchore/syft:<v>-debug-nonroot`),
replace tag and digest in `task-oci-image-append.yaml`, and check before
merging:

- syft: run the `sbom` and `normalize` steps' scripts over an OCI layout of a
  delivered Quarkus image twice (the [delivery SBOM](tekton-ci.md#delivery-sbom)
  section lists the environment). The two documents must be identical,
  CycloneDX 1.5 with the image as `metadata.component`, with `pkg:maven` and
  `pkg:rpm` counts close to the previous version's. The
  `ai-sdlc:maven:coordinates` counts the normalize step logs (from Quarkus
  fast-jar names, left as syft inferred them) must be close too: the
  correction depends on syft's property names (`syft:package:foundBy`,
  `syft:location:0:path`, `syft:metadata:virtualPath`,
  `syft:metadata:-:groupID`). syft changes its
  catalogers between releases, so a changed count is a review item, not
  noise. Read the release notes for new network lookups and turn them off in
  the step's environment.
- oras: `oras attach --help`, `discover --help` and `manifest fetch --help`
  still list every flag the step and `tools/delivery_registry.py` pass
  (`--artifact-type`, `--annotation`, `--format go-template`, `--template`,
  `--no-tty`, `--plain-http`, `--insecure`, `--registry-config`,
  `login --password-stdin`), and an attach to an OCI layout (`--oci-layout`)
  twice gives the same referrer digest.
- `python3 -m unittest discover -s tools -p test_tekton_ci_pipeline.py` and
  `-p test_delivery_registry_install.py` pass.

## Plan a transition before changing an installation

The single entrypoint can compare two explicit, successful `containers` push
publications on `main` without accessing the cluster:

```bash
./install.sh upgrade-plan \
  --source-run SOURCE_RUN_ID --source-revision FULL_SOURCE_COMMIT_SHA \
  --target-run TARGET_RUN_ID --target-revision FULL_TARGET_COMMIT_SHA
```

Run it from a checkout containing both exact commits. Missing Git objects fail;
the planner does not fetch or change the checkout. Git, Python 3 on Linux and
an authenticated `gh` CLI are required. It resolves all twelve image identities
through the existing publication verifier, then reads migration SQL directly
from immutable Git objects with replacement refs and legacy grafts disabled. Modified working
files cannot alter the plan. Source must be an ancestor of target, or the same
commit. Removed or edited migrations, or new files inserted before the original
ordered prefix, reject the plan. Symlinks, nested paths, oversized SQL and
noncanonical migration names also reject.

The JSON report lists both revisions, publication URLs, image identities,
changed components, and pending migration filenames and SHA-256 values.
`pendingMigrations` means absent from the **source code catalog**, not observed
absent from a database. Identical catalogs produce an empty list; that does not
prove an installation is current. The planner never runs migrations, reads
cluster credentials, scales controllers, changes policies or advances delivery work.

This is the first preflight gate for [runtime upgrades (#441)](https://github.com/os-santiago/ai-sdlc/issues/441),
not an upgrade command. `upgradeAuthorized` and `rollbackAuthorized` remain
false. `unverifiedGates` records the remaining installation identity, database,
configuration/consumer compatibility, draining/containment, restored backup,
artifact trust and rollout/recovery checks. Filename/hash continuity cannot
prove that an appended SQL file is nondestructive or reversible. Existing
`schema_migrations` rows attest filenames only, not hashes of historical SQL or
current schema integrity. Publication identity is not a provenance attestation.

An active installation with history must retain that history and use a validated
upgrade procedure. Do not substitute the empty-bootstrap preparation or
initial activation commands for that procedure.

## Apply and verify the desired state

Keep the installation's existing repository, environment and profile. For the
Homedir pilot, first commit the reviewed lock at the path already named by its
configuration. Then the scope remains shadow intake in its dedicated kind cluster:

```bash
./install.sh plan --config examples/homedir.local-install.json
./install.sh local --config examples/homedir.local-install.json
python3 tools/verify_shadow_intake.py --cluster ai-sdlc-homedir --provider podman --repository os-santiago/homedir --issue 1576 --expected needs-human --timeout 20
```

For an already authorized candidate installation, preserve its candidate profile:

```bash
./install.sh plan --config examples/homedir-candidate.local-install.json
./install.sh local --config examples/homedir-candidate.local-install.json --github-auth gh-cli --codex-auth-file /private/path/auth.json
```

The current lock publishes source `aae96016600e634645f0cbb7fdda446d95279200`
from [containers run 43743992582](https://github.com/os-santiago/ai-sdlc/actions/runs/43743992582).
It includes bounded model handoff diagnostics and the inactive independent
verification foundation. Candidate mode still grants no verifier dispatch,
forge publication, merge, release or promotion capability.

Do not combine that configuration with a different `--images` override: the
installer deliberately rejects conflicting declarations. To test a separate lock,
review a separate configuration file that explicitly names it.

Before an existing database upgrade, retain a private recovery copy and verify
restoration against a disposable database. Do not commit database dumps or
Secrets. Check the migrated version list, rollout readiness and retained signed
intake evidence. New per-issue observations must be written by intake itself;
never manufacture them through SQL. For a disposable restore database, wait
for TCP readiness (`pg_isready -h 127.0.0.1 -U USER -d DATABASE`) before
restoring globals and data. The PostgreSQL image temporarily serves a local
socket while initializing; socket readiness can precede database creation. Reapply the same installer inputs to verify
convergence and preserve both attempted runs' logs.

Migration scripts currently track applied filenames; they do not attest hashes
of previously executed SQL. Downgrading images does not reverse a database
migration. Recovery needs a reviewed compatible image/schema combination and
a tested backup, not an assumed automatic Helm rollback.

## Observe migration tracking without changing history

The migrator exposes two administrative observation operations:

- `describe-migrations` emits the ordered filename/SHA-256 catalog compiled into
  that exact binary. It has no database dependency.
- `inspect-upgrade-migrations` accepts one private JSON document on stdin with
  exactly `databaseURL`, `database`, and `sourceCatalog`. The source catalog must
  be the unchanged prefix of the binary's embedded target catalog. Independently
  bind it to the reviewed original source/publication before observation; a
  caller-supplied catalog alone is not source evidence. Older binaries without
  the descriptor require catalog extraction from their exact reviewed Git
  objects; do not claim that those binaries emitted it.

The second operation takes a bounded read-only snapshot of a primary database
using the existing administrative identity. It checks the database name and
unfiltered reader authority, holds an access-share lock on the regular tracking
relation, and compares recorded filenames with the expected prefix. It permits
existing work without reading or changing delivery payloads. No migration,
role provisioning, retry, drain, schema repair or delivery transition occurs.
Do not put the connection in command-line arguments or logs. The installation
must independently bind this connection to its original database resources.

Reports use `ai-sdlc.upgrade-migration-observation/v1` and distinguish:

| State | Observation |
| --- | --- |
| `source-recorded` | Recorded filenames exactly match the supplied source prefix. |
| `partial-migration-recorded` | A strict intermediate prefix is recorded. Earlier files may have committed before a later failure. |
| `target-recorded` | Recorded filenames match the full embedded target catalog. |

Missing, extra, renamed or out-of-order tracking entries reject. A source equal
to target yields `source-recorded` with no remaining migrations. None of these
states proves installed image identity, readiness, historical SQL hashes, schema
integrity or compatible consumers. The report explicitly marks schema/hash
verification, producer exclusion, upgrade/rollback authorization and workflow
evidence false. Concurrent producers are not excluded by a read-only snapshot;
an observation cannot authorize a later migration.

The regression matrix applies real N-1 to N migrations in disposable PostgreSQL
with original pending/completed work and outbox contents retained. An injected
failure in the second pending file proves that the first committed migration
remains recorded while the failed file's DDL and tracking insert roll back.
This tests per-file recovery behavior, not a live installation upgrade. Runtime
owned draining, verified backup restoration, bounded rollout and compatible
rollback still require their own implementation and real validation under
[issue #441](https://github.com/os-santiago/ai-sdlc/issues/441).

## Hold database write exclusion during an administrative pause

The migrator's `hold-upgrade-fence` operation is an installation-only streaming
protocol. It is not a workflow endpoint, an upgrade executor or a Kubernetes
drain receipt. The supported initial profile is explicit: source schema 0033 or
0034, preserved work before candidate production, no downstream delivery history,
no claimed execution, unacknowledged executor effect, active model budget/call or
incomplete cleanup. A stopped execution with an uncertain failure reason and
confirmed cleanup can remain in history. Queued work, admissions and completed
records in the supported aggregates are retained. Unsupported histories reject
without deleting or resetting them; broader support requires additional proof.

The original primary database and administrative role are checked **before** any
lock. One bounded transaction takes the same advisory lock as `Migrate`, then
SHARE locks on every table in the reviewed source inventory. A fresh READ
COMMITTED inspection follows all locks. This is an administrative read/write
transaction that changes no workflow rows, not a read-only observation. A busy
or unsupported history causes immediate release so the original controllers can
continue reconciliation. Never wait for cleanup while holding its write locks.

Send exactly one private JSON line containing `databaseURL`, `database` and the
publication-bound `sourceCatalog`. The connection must be bound independently
to the installation's original database resources and never placed in arguments
or logs. The initial JSON response has version `ai-sdlc.upgrade-fence/v1`, state
`held`, an original `nonce`, and `expiresAt` in Unix milliseconds. Subsequent
lines contain exactly `operation` (`check` or `release`) and that same `nonce`.
Checks do not extend the original deadline. There are at most 256 commands, a
120-second database fence and a 125-second total protocol deadline. EOF, malformed
frames, wrong nonce, deadline, blocked output or lost database custody aborts the
session. No automatic reacquisition occurs. `released` is emitted only after the
original transaction's rollback acknowledges releasing its locks.

While the original session remains held, an installer must independently:

1. Validate its exact source configuration and original Kubernetes identities.
2. Confirm the absence of execution/cleanup resources; SQL exclusion alone does
   not attest Kubernetes containment.
3. Bracket each pause operation with a successful `check`, using its original
   finite transition deadline and aborting on lost custody.
4. Observe disappearance of the original producer Pods and execution resources.
   Zero desired replicas or a failed readiness check is insufficient.
5. Release the original fence only after that observation. Never start migration
   Jobs while the fence is held, and never infer that a failed/ambiguous pause
   succeeded. Preserve the transition for explicit reconciliation.

The protocol always reports `workflowRowsWritten=false` and
`upgradeAuthorized=false`. It does not validate a backup, artifact trust,
configuration compatibility or rollout recovery. Its real PostgreSQL regression
suite proves writer/migrator/replica exclusion, preserved rows, fresh state after
lock waits, backend-loss cancellation and bounded private I/O. Kubernetes pause
integration and the remaining upgrade gates are still required before live use.

## Trust and evidence limits

This resolver trusts the authenticated GitHub API and the reviewed main-branch
publication workflow. Artifact integrity and matching metadata do not prove
that Quay still serves the image, validate a signature, establish trusted-builder
provenance, or demonstrate a deployment. Actual installer pulls and observed
runtime image identities are separate evidence. Konflux/Conforma verification
remains required by the enterprise promotion roadmap; this helper grants no
SLSA level and does not replace that gate.

The helper does not enable AI-SDLC execution, modify issue eligibility, dispatch
work, create releases or advance business state. Installation readiness and a
successful shadow upgrade remain separate from issue-to-production delivery.

## Pause an original pre-candidate runtime

`./install.sh runtime-upgrade pause` is a bounded administrative operation for a
complete initial activation whose retained history has not reached candidate
creation. Select the original cluster and exact successful publications:

```bash
./install.sh runtime-upgrade pause --cluster ORIGINAL_CLUSTER --provider podman \
  --source-run SOURCE_RUN_ID --source-revision FULL_SOURCE_COMMIT_SHA \
  --target-run TARGET_RUN_ID --target-revision FULL_TARGET_COMMIT_SHA
./install.sh runtime-upgrade status --cluster ORIGINAL_CLUSTER --provider podman
```

The target publication must include `describe-migrations` and
`hold-upgrade-fence`. Its migrator acts only as an administrative helper; this
command keeps the original installed component images and does not migrate the
database. The current helper supports source catalogs 33 and 34 only. It rejects
candidate/downstream history, live execution claims, incomplete cleanup,
unacknowledged execution effects and active model calls or budgets.

The installer verifies the original activation, resource UIDs, database Pod,
private credential custody and unchanged chart. With the original database
session holding bounded write exclusion, it freezes both policies, pauses issue
intake and scales the original producer Deployments to zero through Helm. It
retains the original policy expiry and authority. Completion requires the
original producer Pods and execution resources to be absent, the fence release
to be acknowledged, helper cleanup to finish and the paused installation to be
observed again. No workflow rows or delivery-stage receipts are created.

A separate private `runtime-upgrade-pause.json` records intent before the Helm
send. A lost response or partial operation stays incomplete; invoking the command
again does not replay an uncertain send. Preserve that record and original
installation for reviewed recovery. After a completed pause, invoking `pause`
again only reobserves the result and repairs its installation snapshot if needed.
`status` is read-only. This operation does not provide resume, migration,
backup/restore, rollback or an end-to-end delivery result. Those gates remain
required before installing new runtime images.

## Restore-verify a private backup of the paused runtime

After the original pause has completed, the same entrypoint can capture and
restore-verify a bounded backup:

```bash
./install.sh runtime-upgrade backup --cluster ORIGINAL_CLUSTER --provider podman
./install.sh runtime-upgrade backup-status --cluster ORIGINAL_CLUSTER --provider podman
```

The command uses the original recorded pause plan. It rechecks the paused
controllers, database Pod and credentials, then holds the reviewed SQL fence
while exporting the `ai_sdlc` database and global roles. It writes an exclusive
private directory and mode-0600 files; each archive is limited to 4 MiB for this
local pilot. Existing or partial archives are never overwritten or adopted.

A fresh owned PostgreSQL container uses the original immutable database image,
no network, ephemeral data storage and read-only archive mounts. Restoration
must succeed without ignored errors. The verifier compares every public table's
row count and ordered row hashes, role attributes/password hashes, memberships,
role settings and the complete schema dump, including ownership, privileges,
functions and row-level security. Only the bootstrap grantor of built-in role
memberships is canonicalized between fresh clusters. A deterministic restrict
key makes the schema comparison repeatable; that SQL is only hashed and discarded,
never executed. The archive and globals used for restoration retain their normal
format. See PostgreSQL's [pg_dump](https://www.postgresql.org/docs/17/app-pgdump.html)
and [pg_dumpall](https://www.postgresql.org/docs/17/app-pg-dumpall.html) documentation.

Completion requires removing the original restore container and rechecking that
the paused source still matches the captured backup. The private record is
`runtime-upgrade-backup.json`; archives stay under `runtime-upgrade-backup/` for
recovery review. A missing container acknowledgement or incomplete capture stays
incomplete and is not automatically replayed. Preserve the original intent.

`backup-status` is read-only and reports restoration of the recorded backup at
`verifiedAt`; it does not assert that later database changes match it. A future
upgrade must revalidate the current source against that proof. Neither command
migrates or restores into the installed database, reactivates producers, grants
rollback authority or validates autonomous delivery. This bounded local backup
is not a replacement for an enterprise retention or disaster-recovery service.

## Validate the diagnostic migration on a disposable database

Before implementing an installed-runtime transition, validate the published
33-to-34 diagnostic migration against the previous published migrator:

```bash
python3 tools/validate_upgrade_migration.py --provider podman \
  --source-run SOURCE_RUN_ID --source-revision FULL_SOURCE_COMMIT_SHA \
  --target-run TARGET_RUN_ID --target-revision FULL_TARGET_COMMIT_SHA \
  --output NEW_PRIVATE_EVIDENCE_DIRECTORY
```

This harness authenticates both publications, initializes an owned ephemeral
PostgreSQL database with the source migrator, retains fixture work and outbox
history, restores its backup into a separate database, and runs the target
migrator. It compares the original rows, migration tracker, schema definitions,
role identities and semantic ACL inventory, including types, default privileges,
tablespaces, languages, foreign objects, large objects and parameter ACLs. ACL
ordering is ignored; owners, grantors, grantees, privilege types, grant options
and the distinction between default and explicit ACLs are retained. All original
component credentials must authenticate with SCRAM, and an incorrect password
must fail. Negative controls verify detection of changed table, type and default ACLs,
and changed role authority.
Only the worker receives the reviewed diagnostic privileges.

Each migrator uses a persisted creation intent and original container ID before
starting SQL. Component credentials travel through bounded private stdin; the
database URL is inherited by environment name. Missing acknowledgements and
incomplete intents cannot trigger an automatic replay or adoption by name.
The sanitized report distinguishes this disposable compatibility proof from
installed-runtime validation and autonomous E2E delivery. No production CLI,
runtime migration, restart or rollback authority is provided by this harness.


## Apply the bounded diagnostic runtime transition

After a completed pause and verified backup, the same installer can apply the
reviewed additive `0033` → `0034` diagnostic bridge:

```bash
./install.sh runtime-upgrade diagnostic --cluster ORIGINAL_CLUSTER --provider podman
./install.sh runtime-upgrade diagnostic-status --cluster ORIGINAL_CLUSTER --provider podman
```

This command uses the exact publications from the original pause plan. It
requires contained failed work only, stopped execution requests, and no pending
authenticated deliveries or inbox results. A pending queue is a refusal, not a
request to consume or delete rows. The old unsigned outbox cannot authorize work.
The current database must still match the restored backup before migration.

The published migrator runs once with the original role credentials. Afterwards,
the shared compatibility verifier requires unchanged historical rows, tracker
entries, schema, role identities and ACLs, plus the worker-only diagnostic
privilege boundary. The new diagnostic table must be empty. A missing migration
acknowledgement cannot cause a retry. Its original deadline covers container
creation, custody checks and SQL execution; owned cleanup remains available after
expiry.

The installation then changes only the worker image and its two gateway
consumers: `worker/worker`, `worker/model-gateway` and
`verifier/model-gateway`. The verifier's main image, executor/reviewer placement,
release images, credentials, trust and approval expiry remain original. The
private record explicitly identifies the source publication and two selected
target artifacts; this is not a uniform installation of the target publication.
All resource identities and unrelated rendered fields must remain unchanged.

The installer stages the image delta with producers paused, starts downstream
components with frozen policies, checks the original release prerequisites, and
arms downstream components while intake remains stopped. It opens intake only
after the preceding phase is completely observed. The last Helm change is only
the intake replica count. There are no application issues, stage requests,
candidates or release receipts generated by this administrative operation.

`diagnostic-runtime-upgrade.json` retains each intent before effects. A lost
Helm acknowledgement permits observing an already-complete target; it never
replays an uncertain send. Preserve any partial or unknown state for recovery
review. `diagnostic-status` observes the recorded phase without repairing it.

To recover the original component selection while the original approval window
and retained-history proof still hold:

```bash
./install.sh runtime-upgrade recover-original --cluster ORIGINAL_CLUSTER --provider podman
```

Recovery rejects unresolved helper cleanup and incomplete target observations.
It acquires the reviewed SQL fence, returns the original controller templates to
a fully paused state, verifies original resource identities and history, then
reactivates the original components with intake last. The additive schema and
all history are retained; this is not a database downgrade or restoration over
live data. New work, candidate creation, changed history, unknown partial states
or expired approval require their own recovery procedure and cannot be silently
adopted. The original activation and backup custody records remain unchanged.

For the disposable phase fixture, add `--exercise-transition` to
`tools/validate_upgrade_pause.py`. It uses inert Helm producers to test actual
pause/reactivation, lost-ack observation without replay, fenced recovery and
intake ordering. Combine that result with the published PostgreSQL migration
harness and exact chart-render checks. These fixtures do not prove the installed
CLI or autonomous issue-to-production delivery; verify those in their respective
environments before claiming success.

## Apply the reviewed generator tool budget

For an already completed tool-budget transition whose test-environment approvals
need a new finite window, use the separate [explicit reapproval procedure](approval-window.md).
It cannot renew an incomplete upgrade or an existing workflow request.

An installation that completed the diagnostic bridge can adopt the calibrated
generator profile through the same entrypoint:

```bash
./install.sh runtime-upgrade tool-budget --cluster ORIGINAL_CLUSTER --provider podman
./install.sh runtime-upgrade tool-budget-status --cluster ORIGINAL_CLUSTER --provider podman
```

This closed transition changes only the generator's SCC tool-step limit from 16
to 24. It preserves 16 provider calls, the recorded generation time (600 seconds
unless the installation selected up to 900 with `--generation-seconds`), the
recorded requested output tokens per response (4,096 unless the installation
selected up to 8,192 with `--generation-answer-tokens`), every byte quota, reviewer profile, image, placement, credential and
original trust expiry. The chart derives new configuration checksums for its
controllers; no checksum is ignored during observation. Restoring the single
candidate configuration value must reproduce the original active render exactly.

The source must be the complete recorded diagnostic activation, on catalog 34,
with contained failed work, stopped execution requests and no pending
authenticated deliveries. A database write fence protects the pause. The
source's unchanged schema, roles, ACLs and original migration records must match
the prior diagnostic proof. The additive diagnostic table must also retain its
reviewed columns, constraints, indexes, triggers and exact enabled/forced row
security policy. Existing authority drift is rejected rather than adopted.
The initial full snapshot is a preserved preliminary observation: the active
poller can still refresh its cursor and per-issue observation. Immediately before
the first pause, under the write fence, all other table hashes and both polling
table cardinalities must match. Polling identities must match the unchanged
issue heads and revision payloads. Only then is a separate `fencedSourceProof`
saved together with the first pause intent. The original snapshot, nonce and
deadline remain unchanged. This capture is unavailable after any pause, backup,
recovery or Helm transition intent. Every subsequent comparison includes the
complete polling tables without exceptions.

The installer rechecks original database authority while that fence is held,
before persisting a Helm intent or sending a change. It then creates a new
private backup, restores it into an isolated PostgreSQL container, compares it
and confirms cleanup. Existing failed attempts and diagnostic rows are retained.
This operation performs no SQL migration, workflow retry or application delivery.

After backup verification, the installer stages the profile with producers
stopped, starts downstream controllers with frozen policies, checks original
release prerequisites and retained data, then opens intake last. Work requested
afterward must enter through issues and satisfy the original authority policies.
The operation has its own bounded administrative deadline; it does not renew
the source trust or any execution allocation.

`tool-budget-upgrade.json` and `tool-budget-backup/` are separate from the
original diagnostic, pause and backup records. Partial backup or pause outcomes
are not overwritten or replayed. A missing Helm acknowledgement permits observing
an already-converged target, never sending the same uncertain transition again.
The status command only observes. Preserve these records when a command stops.

For a completed observed phase with unchanged retained history and resolved
helper cleanup, recover only the original 16-tool profile with:

```bash
./install.sh runtime-upgrade recover-tool-budget --cluster ORIGINAL_CLUSTER --provider podman
```

Recovery uses the original write fence, identities and intake-last sequence.
It does not restore over the database, remove diagnostics or revert software
delivery. New work, changed history, expired trust or an unresolved partial
Kubernetes state require a separately reviewed recovery procedure.

The disposable migration harness accepts `--exercise-tool-budget-history` to
test restoration of two failed attempts and a retained exit 22 diagnostic.
The disposable Helm harness accepts `--exercise-tool-budget-transition` to test
the new phase ordering, lost acknowledgements and original-profile recovery on
catalog 34. These are isolated component proofs; they do not establish that the
installed CLI or autonomous delivery has succeeded.
