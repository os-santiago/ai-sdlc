# In-cluster Tekton CI and task catalog

The local kind installation can install Tekton Pipelines and a reviewed
catalog of deterministic CI tasks: check out one immutable commit, build and
test a Maven module offline with test services as sidecars, fill the shared
Maven cache from trusted inputs, and update an npm lockfile with scripts
disabled. The same tasks back pull-request CI, which can become a required
check, and the results ai-sdlc requests before or during generation
([architecture](../architecture/tekton-task-integration.md)).

What it does **not** establish yet: a GitHub check for a pull request, any
change to the merge gate, runtime wiring of the adapter, or delivery for a
repository that uses this CI. See [gate integration](#gate-integration-stage-3-design)
and the architecture stages.

## Install

Use the same entry point and cluster as the [local installation](../installation.md):

```bash
./install.sh plan  --tekton-ci            # offline: validates the desired state
./install.sh local --provider podman --tekton-ci
./install.sh status --tekton-ci           # fresh readiness; nonzero unless ready
```

`--tekton-ci` combines with any profile and is accepted only by `plan`, `local`
and `status` on the kind and OpenShift platforms. The Konflux platform already
runs Tekton through its operator and is not supported. On OpenShift the
OpenShift Pipelines operator provides Tekton: the installer applies only the
catalog's OpenShift rendering, after a read-only preflight of the operator
([openshift.md](openshift.md#tekton-ci-on-openshift)). Tekton is installed after the runtime is ready, so a Tekton failure
leaves the runtime intact and the owned Tekton state in place to reapply. The
installation report gains a `tektonCI` section only when the option is given.

### Desired state

Everything lives in `runtime/k8s/deploy/tekton-ci/`:

- `upstream.lock.json`: the Tekton Pipelines release (v1.15.5, the current
  long-term-support line), the release manifest URL, its SHA-256, size and a
  size bound, and the eight controller, webhook and helper images, each pinned
  by digest. The required namespaces, CRDs and Deployments form the inventory.
  When bumping the release, check that the controller still writes a Task's
  labels to the TaskRun before the status that stores `status.taskSpec`, in
  the same reconcile: `ai-sdlc-ci-taskrun-task-labels` refuses that status
  otherwise, and no TaskRun would start. Verify with a smoke run of any
  catalog pipeline (its TaskRuns carry `tekton.dev/task` and the fetch pods
  `ai-sdlc.io/ci-egress`). OpenShift Pipelines brings its own controller,
  so check the same after an operator upgrade.
- `configuration.json`: reviewed overrides of upstream ConfigMaps. Only keys
  that already exist upstream can be set.
- `ci/`: the CI namespace, ServiceAccount, Maven cache claim, NetworkPolicies,
  admission policies, the catalog Tasks and Pipelines (including the `-browser`
  variants).
- `projects/quarkus-super-heroes.json`: the module and npm-directory catalog
  the operator run tool uses. ai-sdlc components read the same information
  from the project manifest's `tekton` section instead.

### What the installer does

1. Downloads the release manifest once (bounded by `maxBytes`, two-minute
   timeout) into `${XDG_CACHE_HOME:-~/.cache}/ai-sdlc/tekton/`, and verifies
   size, SHA-256, that every Tekton image reference equals the locked set, and
   that every container image is pinned by digest. A cached copy is reused
   only when it verifies.
2. Refuses to adopt any existing namespace or cluster-scoped object it would
   apply (the Tekton and `ai-sdlc-ci` namespaces, CRDs, ClusterRoles and their
   bindings, webhook configurations, the CI admission policy) that does not
   carry this installation's `ai-sdlc.io/cluster-uid` annotation. A Tekton
   installed by anything else is never modified.
3. Converts the manifest with kubectl's own parser (the installer is
   standard-library Python), checks that every object stays in the locked
   namespaces, that Deployment images equal the lock, applies the reviewed
   configuration, marks every object with the cluster UID and the
   `ai-sdlc.io/tekton-ci: owned` label, and applies it with server-side apply
   under the `ai-sdlc-tekton-ci` field manager. Conflicts are never forced.
4. Waits for the CRDs to be established and the four Deployments to roll out,
   bounded by `--timeout`.
5. Creates the CI namespace, then server-side dry-runs the CI definitions until
   Tekton's webhook admits them (at most 30 attempts, 4 seconds apart; the
   webhook can serve before its certificate is trusted), then applies them.
6. Observes readiness: every required Deployment at its current generation
   with all replicas updated, ready and available; the hardened feature flags
   in place; every catalog Pipeline and Task present.

Re-running `local --tekton-ci` reconciles the same desired state. Omitting the
option later uninstalls nothing: deleting Tekton's CRDs deletes every run and
its history, so removal is a deliberate operator action
(`kubectl delete namespace ai-sdlc-ci` and the upstream release manifest).

### Tekton hardening

| Setting | Value | Why |
| --- | --- | --- |
| `set-security-context`, `set-security-context-read-only-root-filesystem` | `true` | Tekton's injected init and helper containers satisfy restricted Pod Security and run read-only. |
| `disable-inline-spec` | `pipeline,pipelinerun,taskrun` | Runs can reference only installed, reviewed Tasks and Pipelines. |
| remote resolvers (`git`, `http`, `hub`, `bundles`, `cluster`) | disabled | No run can fetch an unreviewed definition. |
| `enable-api-fields` | `stable` | No alpha or beta behavior. |
| `enable-kubernetes-sidecar` | `false` | Classic sidecars: the catalog's service sidecars exit at once when not selected or when stopped, and Tekton counts a terminated classic sidecar as ready (#1172). |
| `disable-creds-init` | `true` | No credential initialization; the CI carries no credentials. |
| `coschedule` | `disabled` | No affinity-assistant pods: they would hold CI pod quota (see the node limits) and deadlock concurrent runs. A task can still bind both the source and cache claims. Without an assistant, Tekton does not keep a run's pods on one node, so on a multi-node cluster the source and cache volumes must be reachable from any node (ReadWriteMany storage); node-local storage such as local-path works only on a single-node cluster, or on a local kind cluster with `--workers`, where every task pod runs on the one CI worker. With `--shared-storage` the caches are ReadWriteMany and runs spread over the workers, each following its own node-local source claim. |
| `send-cloudevents-for-runs` | `false` | No event sink is configured. |

## The catalog

Tasks and Pipelines in namespace `ai-sdlc-ci`. Each pipeline but the
dependency overlay and cache ones starts with `source-checkout` and publishes
`commit` and `summary`; `ai-sdlc-maven-image` also publishes `image`.
`ai-sdlc-maven-dependency-overlay` checks out nothing: its inputs are release
coordinates, and it publishes `summary` and `claim`.
`ai-sdlc-maven-dependency-cache` prepares its work claim before the checkout
and publishes `claim`.

| Pipeline | Task | Network | Candidate code |
| --- | --- | --- | --- |
| `ai-sdlc-maven-build-test` | `maven-build-test` | none | yes (offline) |
| `ai-sdlc-maven-dependencies` | `maven-dependencies` | DNS + public HTTPS | trusted base-branch head only |
| `ai-sdlc-npm-lock-update` | `npm-lock-update` | DNS + public HTTPS | no (`--ignore-scripts`) |
| `ai-sdlc-dependency-audit` | `dependency-audit` | DNS + public HTTPS | no (npm audit on copies; osv-scanner parses POMs) |
| `ai-sdlc-maven-image` | `maven-build-test` (`-DskipTests -DskipITs`), then `oci-image-append` | none, then the delivery registry only (TCP 5000, no DNS) | yes in the build (offline, sandboxed); the append task runs none |
| `ai-sdlc-maven-build-test-browser` | `maven-build-test`, maven step in the pinned Playwright Java toolchain image | none | yes (offline) |
| `ai-sdlc-maven-dependencies-browser` | `maven-dependencies`, maven step in the pinned Playwright Java toolchain image | DNS + public HTTPS | trusted base-branch head only |
| `ai-sdlc-maven-dependency-overlay` | `dependency-overlay-claim` (prepare), `maven-dependency-overlay`, `dependency-overlay-claim` (seal) | the API server only (prepare, seal); the repository manager only (resolve) | no: release coordinates only ([candidate overlays](dependency-cache.md#candidate-overlays)) |
| `ai-sdlc-maven-dependency-cache` | `dependency-overlay-claim` (prepare, kind `cache`), `source-checkout`, `maven-dependencies` per module slot (and its browser fill), `dependency-overlay-claim` (seal) | the API server only (prepare, seal); GitHub (checkout); the repository manager only (fills) | trusted base revision only ([automated refresh and seal](dependency-cache.md#automated-refresh-and-seal)) |
| `ai-sdlc-maven-update` | `maven-update` (edit, then `mvn -B verify`) | the repository manager only | trusted base-branch head only, with the planned `pom.xml` edit (cluster administrators) |
| `ai-sdlc-maven-update-browser` | `maven-update`, maven step in the pinned Playwright Java toolchain image | the repository manager only | as `ai-sdlc-maven-update`, for `"browser": true` modules |
| `ai-sdlc-maven-dependency-disposition` | `maven-dependency-disposition` (`dependency:list` and `dependency:tree`, then the embedded disposition check) | the repository manager only | trusted base-branch head only: Maven's dependency goals and the build extensions they load, no tests (cluster administrators) |

**Browser variants (`-browser`).** A module whose tests drive a browser (the
Playwright `UIResourceTests` of quarkus-super-heroes) runs in the `-browser`
pipelines. They use the same tasks with the same sandbox, user, read-only
root, resources, volumes and network as their plain pipelines. The only
difference is the maven step's image: the Tasks take a `step-image` parameter
that defaults to the Maven image, and each `-browser` pipeline sets it to the
factory's [Playwright Java toolchain image](project-manifest-installation.md#the-factory-playwright-java-toolchain-image)
`quay.io/os-santiago/ai-sdlc@sha256:fe07d3e8cf9489245d02854c9830a8b9c5c688005669210512911ba37d2be849`
(JDK 25, Maven 3.9.12 and Chromium only in `/ms-playwright`; the signed
publication of `main` `a643b45`, `containers` run 47587693203). It is the
image verification uses for these tests
([browser UI tests](project-manifest-installation.md#optional-browser-ui-tests-playwright),
which also covers matching the Playwright version). The image declares uid
1000, but the step runs as uid 65532 with a read-only root: `/ms-playwright`,
`/opt/maven` and the JDK are root-owned and world-readable, and `HOME` and
`/tmp` are the step's volumes, so the image needs no uid of its own. Before
#991 the pipelines pinned the upstream
`mcr.microsoft.com/playwright/java:v1.61.0-noble`
(`sha256:a23837c4bb84165c2156f64411ae79d7e42ef91c9d8f960691d06c5d43a684f4`,
also Firefox and WebKit, about 1.5 GB compressed). It remains an alternative
for verification, but using it here means changing the reviewed pin below. The maven step always sets
`PLAYWRIGHT_BROWSERS_PATH=/ms-playwright` and
`PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1`: in the browser image, Playwright finds
Chromium there; in the Maven image, a UI test fails rather than downloading a
browser (the cache fill has public HTTPS). The `tmp` volume is 4 GiB, room
for the Playwright driver, which unpacks into `/tmp`, and the Chromium
profile. Playwright launches Chromium with `--no-sandbox` and
`--disable-dev-shm-usage`, so no `/dev/shm` volume or extra privilege is
needed.

The build-test pod resolves names only through loopback. Its `taskRunSpecs`
pod template sets `dnsPolicy: None` with `127.0.0.1` as the only
nameserver, and the run template and fetch tasks keep the cluster resolver.
`ai-sdlc-ci-pipelineruns` admits only these values. The setting matters
when the sandbox has a pod network, as Kata on OpenShift does. The
namespace's default-deny policy drops cluster DNS queries without a reply,
so a UI test page that links a remote image, such as the
quarkus-super-heroes villains table, would wait for resolver timeouts.
Playwright's 30-second navigation timeout would expire before the page's
`load` event. With nothing listening on `127.0.0.1:53`, a lookup fails at
once, as it does under kind's no-network gVisor class
(docs/operations/project-manifest-installation.md, browser UI tests).

The image is pinned by the reviewed Pipelines, never by a run: no pipeline
declares `step-image`, `ai-sdlc-ci-pipelineruns` refuses a run that passes it,
and `ai-sdlc-ci-taskrun-step-images` admits a TaskRun's `step-image` only when
it is one of the two reviewed digests (the Maven image and the Playwright
Java toolchain image). The installer refuses desired state where a Task default, a pipeline
value or that allowlist differs from `MAVEN_IMAGE` and `BROWSER_IMAGE` in
`tools/tekton_ci_install.py`. To switch the browser image, for example to a
newer toolchain publication, change `BROWSER_IMAGE`, both `-browser`
pipelines and the allowlist together, then reinstall the CI. Take the digest
only from a signed `main` publication resolved by
`tools/install_images.py --include-toolchain`. The image is about 0.57 GB
compressed; pre-pull it on the CI worker so the first run does not wait for
the pull.

A module opts in with `"browser": true`: in the operator catalog
(`projects/*.json`, read by `tools/tekton_ci_run.py`) and in the project
manifest's `tekton.modules.<module>` (read by the runtime and the generator's
`build_test` tool). Its `mavenArgs` then select the UI tests too. The cache
fill of an opted-in module runs twice, one after the other (so `--wait` is
required): first `ai-sdlc-maven-dependencies` in the Maven image, then
`ai-sdlc-maven-dependencies-browser` in the Playwright image, and it passes
only when both pass. Each image's Maven binds its own default lifecycle
plugin versions (jar, install, clean; the quarkus modules have no parent POM
that pins them), and the shared cache must serve both offline builds:
`maven-build-test-browser` in the Playwright image (Maven 3.9.12) and
`ai-sdlc-maven-image`, which packages the delivery image in the Maven image.
The plain fill's UI tests fail without a browser, which the fill ignores; the
browser fill runs them with the image's Chromium.

**`ai-sdlc-maven-image`** builds the runtime image of one Quarkus module for
the production delivery demo ([production-delivery.md](production-delivery.md)).
`maven-build-test` packages offline under the sandbox (verify with tests
skipped, dependencies only from the read-only cache), then
**`oci-image-append`** refuses a build whose summary has a Maven exit code
other than 0 or whose `target/quarkus-app` holds anything but regular files and
directories, tars `lib/`, `*.jar`, `app/` and `quarkus/` under `/deployments`
(owner and group 185, normalized modes without setuid, setgid or sticky bits, mtime 0, sorted, so the same output
gives the same layer) with the catalog's pinned Maven image (GNU tar; BusyBox
tar cannot set owners), and appends it with pinned `crane mutate --append` onto
the runtime base pinned by digest, labelled
`org.opencontainers.image.revision=<commit>` and
`org.opencontainers.image.source`. It pushes `<module>:<commit>`, reads the
tag and the revision label back, and returns
`image=registry.ai-sdlc-delivery.svc.cluster.local:5000/<module>@sha256:...`.
Parameters: `repository`, `revision`, `module` (one lowercase segment, the
image name), `path` (the module directory `maven-build-test` builds and the
append task reads: `"."` for a root module or a relative directory without
dot segments that no symbolic link leaves; equal to `module` for a module
directory named like its image), `base-image` (a delivery registry image
pinned by digest) and `registry-address` (the registry Service cluster IP and
port). Both the module directory and its `target/quarkus-app` must be real
directories inside the checkout. Every component of the path, from the
checkout root, is checked: a symbolic link anywhere on it (for example a
`target` that points at another module's build output) or a component name
with a control character or newline is refused. Then the exact physical path
(read without losing trailing newlines) must equal the expected one, and
nothing is packaged. `maven-build-test` and `maven-dependencies` apply the
same check to the module directory before Maven starts. Directory names with
control characters are refused even when legitimate.

`path` is a required parameter, added with root-module delivery. Rollout:

- Reinstall the catalog (`./install.sh local ... --tekton-ci`) and the
  delivery controller from the same revision. A controller or
  `tools/tekton_ci_run.py` from before `path` creates image runs without it,
  and Tekton refuses them against the new pipeline (a missing parameter
  without a default); the old caller fails, it never builds another
  directory. Update `tools/tekton_ci_run.py` with the checkout.
- PipelineRuns created before the reinstall keep the pipeline and task
  specifications Tekton resolved when they started, so a run in progress
  finishes with the old shape. To avoid mixing shapes in one delivery,
  reinstall while no `ai-sdlc-maven-image` run is pending
  (`kubectl -n ai-sdlc-ci get pipelineruns -l ai-sdlc.io/pipeline=ai-sdlc-maven-image`).
  A delivery whose image run failed on the missing parameter fails at its
  image build; deliver again (or rerun the production role) after the
  reinstall.
- Rolling back to a release before `path` reinstalls the old catalog and
  controller together; manifests must drop `delivery.modules[].path` first. No container
engine runs: buildah and kaniko need privileges that restricted Pod Security
refuses, and `Dockerfile.jvm` installs packages. The base comes from the
production Ansible role. Only cluster administrators and the
[delivery controller](delivery-controller.md)'s service account may create
these runs (admission; the chart further limits the controller to its
repository, modules and base image); the push credential (`ai-sdlc-registry-push`, a Docker config
Secret written by that role) is mounted read-only into the push and attach
steps alone. After the push, the task inventories the image and attaches a
CycloneDX SBOM to it ([Delivery SBOM](#delivery-sbom)).
Manual run:

```bash
python3 tools/tekton_ci_run.py maven-image --cluster ai-sdlc-quarkus \
  --project runtime/k8s/deploy/tekton-ci/projects/quarkus-super-heroes.json --module rest-villains \
  --base-image registry.ai-sdlc-delivery.svc.cluster.local:5000/superheroes-jvm-base@sha256:<digest> \
  --registry-address 10.96.200.50:5000 --wait 1800   # --revision defaults to the base-branch head
```

`--module` names the catalog module, which is its directory; `--image` names
the image (default: the module). A single-module repository, whose catalog
module is the root `"."`, needs it:

```bash
python3 tools/tekton_ci_run.py maven-image --cluster ai-sdlc-quarkus \
  --project runtime/k8s/deploy/tekton-ci/projects/otel-example-quarkus.json --module . \
  --image otel-example-quarkus \
  --base-image registry.ai-sdlc-delivery.svc.cluster.local:5000/superheroes-jvm-base@sha256:<digest> \
  --registry-address 10.96.200.50:5000 --wait 1800
```

Measured 2026-12-02 on the quarkus cluster: rest-villains and rest-heroes at
fork main each built and pushed in about 65 s, from the existing verify cache,
with no missing dependency.

#### Delivery SBOM

Every image `oci-image-append` pushes gets a CycloneDX 1.5 JSON SBOM of
exactly that digest, stored next to it in the delivery registry as an OCI 1.1
referrer. It is the first slice of the delivery inventory epic (#1533: SBOM per
delivered image and inventory publication). The delivery controller does not
read the SBOM yet; a later slice verifies it at the release stage.

1. **push** (crane, push credential): after the digest, tag and label checks,
   `crane pull --format=oci <registry>/<module>@<digest> /work/oci` copies the
   pushed image, by digest, into an OCI layout on the task's `work` emptyDir.
2. **sbom** (pinned `ghcr.io/anchore/syft:<version>-debug-nonroot`, no
   credential, no volume beyond the task's `home` and `work`): `syft scan
   oci-dir:/work/oci` with the image as the document's subject
   (`metadata.component`: `name` is `<registry>/<module>`, `version` the image
   digest). Every network lookup syft offers is off (`SYFT_JAVA_USE_NETWORK`,
   the Go, JavaScript and Python remote license searches, the update check),
   and the pod has no DNS anyway. The file catalogers are off
   (`SYFT_FILE_METADATA_SELECTION=none`), so the document lists packages, not
   files: the fast-jar's Maven jars with their resolved versions
   (`pkg:maven/...`, from each jar's `pom.properties`), the base's RPMs
   (`pkg:rpm/...`, the JDK included) and its operating system. A jar built
   without `pom.properties` (Gradle-built OpenTelemetry and gRPC jars, for
   example) gives syft no groupId, and syft guesses one
   (`pkg:maven/io.opentelemetry.api/opentelemetry-api` instead of
   `pkg:maven/io.opentelemetry/opentelemetry-api`), which hides it from
   purl-matching advisories ([Maven coordinates](#maven-coordinates)).
3. **normalize** (the catalog's pinned Python image, the one
   `dependency-overlay-claim` uses; no credential): runs
   `tools/sbom_quarkus_coordinates.py`, embedded byte for byte (a test keeps
   the copies equal). It decodes syft's document with Python's standard
   `json` module, never by text matching, and refuses anything that is not
   one complete JSON object: truncated, trailing data, a stray character, a
   repeated key, `NaN`, a number that is not finite (`1e400`). It then checks
   the document (CycloneDX 1.5, the expected subject, at least one Maven
   package, meaning a purl `pkg:maven/<groupId>/<artifactId>@<version>` with
   optional `key=value` qualifiers and a subpath, every part non-empty and,
   raw and percent-decoded, free of whitespace and control characters (C0,
   DEL, C1, Unicode spaces and separators) and of lone surrogates, with no
   raw `#`, `?`, `@`, `&` or `=` inside a part (percent-encode them), at
   most 16 MiB)
   and corrects
   the guessed Maven coordinates ([Maven coordinates](#maven-coordinates)).
   syft writes a random `serialNumber` and the scan time; the step replaces
   them with a UUID derived from `<registry>/<module>@<digest>` and the
   commit's committer time (the new `commit-time` result of
   `source-checkout`). The output is canonical,
   `json.dumps(indent=2, ensure_ascii=True)` in syft's key order plus a line
   feed, so the same image and commit time always yield the same bytes,
   whatever syft's own formatting. Any refused document fails the task
   before a digest or result is written.
4. **attach** (pinned `ghcr.io/oras-project/oras:<version>`, push
   credential): checks the SBOM's SHA-256 against the `sbom-sha256` result,
   runs `oras attach --artifact-type application/vnd.cyclonedx+json` with the
   commit time as `org.opencontainers.image.created` (so the referrer's own
   digest is reproducible), then reads it back. `oras discover` must succeed
   (its exit status is checked before its output: a listing that prints the
   digest and then fails is no evidence) and list the referrer exactly. The
   served manifest must hash to the referrer digest and be exactly the
   manifest the pinned oras writes: artifact type
   `application/vnd.cyclonedx+json`, the empty config, the document as its
   one and only layer (media type, digest and size), the pushed image's own
   descriptor as `subject` and the commit time as its creation. That
   descriptor is read before anything is pushed, by oras's own parser
   (`oras manifest fetch --oci-layout`, offline), from the OCI layout the
   push step pulled and syft inventoried: oras verifies each listed manifest
   against its blob, the media type must be the manifest's own, and
   `index.json` must be, through the end of the file, exactly the
   single-entry index crane writes (no extra, duplicate or reformatted
   entry, and no trailing byte, line feeds included: the file is compared
   with `cmp`, not through a command substitution, which drops trailing
   line feeds). Structured data is never read with line counters. Anything else, an extra layer included, fails the step. oras
   uses the registry's referrers API, or the referrers tag scheme
   (`sha256-<hex>`) where the registry lacks it. On the OpenShift
   integrated registry (`--delivery-registry internal`) the step writes that
   index itself ([Integrated registry](#sbom-on-the-openshift-integrated-registry)).
   A failed attach fails the task, so the image run never reports an image
   without its SBOM.

The normalize step also records the image's platform (`os`, `architecture`
and `variant` from its config) in `/work/image.platform`. It reads the
manifest and the config by digest from the pulled layout, checks each blob
against its digest, and decodes them strictly (no repeated key, no
`NaN`). Only lowercase letters and digits are accepted, at most 32 per
word. The file is advisory: an image whose config names no such platform
gets no file, and the SBOM is still produced. Only the integrated
registry's attach needs the file, and it refuses to run without one.

##### SBOM on the OpenShift integrated registry

The integrated registry has no referrers API, and it stores every tagged
manifest as an `Image` object. For an image index, each entry must name an
`os` and an `architecture`. The referrers tag scheme index that oras writes
has no `platform` on its entries, so the registry refuses it with HTTP 500:

```text
CreateImageStreamMapping ... Image.image.openshift.io "sha256:..." is invalid:
[dockerImageManifests[0].architecture: Required value, dockerImageManifests[0].os: Required value]
```

oras then reports `Error response from registry: unknown: unknown error:
map[]`, and the delivery stops as `image-push-failed`. Every OpenShift
delivery with `internal` ended that way from #1534 until the fix for #1583.

Observed on OpenShift 4.21 with the pinned crane and oras, in a scratch
namespace:

- The referrer manifest itself (empty config, `subject` set) is accepted
  (201).
- A manifest pushed by digest alone is served only after a tagged
  manifest names it.
- The same index with `"platform":{"architecture":"amd64","os":"linux"}` on
  its entry is accepted. `oras discover`, automatic or tag scheme, then
  lists the referrer, and the referrer and the document read back byte for
  byte.

With `--delivery-registry internal`, the installer's rewrite of the Task
(`tools/delivery_registry.py`) therefore changes only the attach step, and
the other modes keep the committed Task:

1. `oras attach --distribution-spec v1.1-referrers-api` pushes the referrer
   and writes no index (the flag tells oras the registry indexes referrers
   itself). The arguments are otherwise the same, so the manifest and its
   digest are the same.
2. The step rebuilds the referrer's exact bytes (the same head, image
   descriptor and tail as the read-back below) and checks that they hash to
   the digest oras reported. It refuses an `image.platform` that is not two
   or three plain words, or whose value read by the shell is not the whole
   file byte for byte (`cmp`; a command substitution drops trailing line
   feeds and NUL bytes).
3. It pushes the OCI 1.1 referrers tag scheme index under
   `<module>:sha256-<image hex>`: one entry, the referrer's descriptor with
   its `artifactType`, its creation annotation, and the image's own
   platform. It replaces any earlier index of the image, so the tag names
   the SBOM referrer of the latest attach. Re-running the step for the same
   image and document is idempotent (same referrer, same index). The index
   is not merged: any other referrer listed under the same `sha256-<hex>`
   tag (written by another tool into the delivery repository) is dropped
   from it, and that referrer becomes undiscoverable and prunable. Only this
   step writes referrers to the delivery namespace's repositories (Tekton
   Chains stores signatures and attestations under its own `.sig` and
   `.att` tags), so do not share that tag with other tools.
4. The read-back runs unchanged: `oras discover` must list the referrer, and
   the served manifest must be exactly the expected one.

The SBOM therefore stays bound to the image as in the other modes. The
referrer's `subject` is the image digest, its only layer is the document
whose SHA-256 the `sbom-sha256` result carries, and any OCI 1.1 client
discovers it from the image digest through the tag scheme. The step's log
records the mode, for example `Indexed sha256:<referrer> under the
referrers tag sha256-<image hex> (platform linux amd64)`. The
`sha256-<hex>` tag shows up in the ImageStream next to `<commit>`.

Alternatives considered:

- **A cosign attestation in the `sha256-<digest>.att` layout.** It needs a
  signing key in the push Task, and no pinned task image ships cosign.
  Tekton Chains signs TaskRuns and images with its own key, which is a
  separate concern.
- **Skipping the attach where the registry lacks the referrers API.** It
  would leave the integrated registry with an image whose SBOM no reader
  can find from the digest.
- **A separate OCI-artifact registry for SBOMs.** Supported today by
  selecting it as the whole delivery registry (`--delivery-registry
  external`, for example Quay or distribution with the referrers API, or
  zot). Keeping images and SBOMs in different registries would split the
  binding.

An `external` registry that lacks the referrers API and also refuses an
index entry without a platform (another OpenShift registry exposed through
a Route, for example) is not supported. Select `internal` on that cluster
instead.

New results, on the task and the `ai-sdlc-maven-image` pipeline (each well
below the 4 KiB Tekton result bound; the document itself is never a result):

| Result | Value |
|---|---|
| `sbom` | `<registry>/<module>@sha256:<referrer manifest digest>` |
| `sbom-sha256` | `sha256:<hex>` of the document (the referrer's layer) |
| `sbom-components` | the number of top-level components (decimal) |

`tools/tekton_ci_run.py` reports them as `sbom` (`reference`, `sha256`,
`components`) for image runs. To read an SBOM from inside the cluster (zot
allows anonymous reads):

```bash
oras discover --plain-http --artifact-type application/vnd.cyclonedx+json \
  10.96.200.50:5000/rest-villains@sha256:<image digest>
oras pull --plain-http -o . 10.96.200.50:5000/rest-villains@sha256:<referrer digest>
```

On the OpenShift integrated registry, read it through the registry's
default route (`oc registry info --public` prints it when the route is
exposed), as a user who may pull from the delivery namespace. The token
goes to oras on standard input:

```bash
registry="$(oc registry info --public)"
oc whoami -t | oras login "$registry" --username unused --password-stdin
oras discover --artifact-type application/vnd.cyclonedx+json \
  "$registry/ai-sdlc-production/rest-villains@sha256:<image digest>"
oras pull -o . "$registry/ai-sdlc-production/rest-villains@sha256:<referrer digest>"
```

Measured locally on 2026-12-20 with the pinned syft over the public
`quay.io/quarkus-super-heroes/rest-villains:java21-latest-amd64` image (a
Quarkus 3.36 fast-jar on the UBI 10 OpenJDK 21 runtime; the layout was 185 MB):
381 components (253 `pkg:maven`, 127 `pkg:rpm`, 1 operating system), 1.5 MB,
about 4 s and 52 MB of memory; two runs gave identical bytes and the document
passes `cyclonedx validate --input-version v1_5`. Without the file catalogers
off, the same image gives 6216 components (5835 of them files) and 3.9 MB.

##### Maven coordinates

syft takes a jar's groupId from its `META-INF/maven/**/pom.properties`. A jar
built without one (every OpenTelemetry and gRPC jar, for example) gets a
guessed groupId: on `otel-example-quarkus`, 41 of 233 jars came out wrong, so
purl-matching consumers (Ortelius, OSV) missed their advisories (#1541).
Quarkus names every fast-jar library `lib/main/<groupId>.<artifactId>-<version>.jar`
(`lib/boot` alike), and that name carries the real groupId. The `normalize`
step's program (`tools/sbom_quarkus_coordinates.py`) works on the decoded
JSON, so every spelling of the same document (escapes, whitespace) gets the
same decision:

- It touches only components syft's `java-archive-cataloger` found at exactly
  one `/deployments/lib/{main,boot}/*.jar` path, outside any other archive,
  with no `group` and no `pom.properties` evidence (no
  `syft:metadata:-:groupID` or `syft:metadata:-:artifactID` property), and
  whose properties are all exactly `{"name": string, "value": string}`.
  Anything it does not recognize is left as syft wrote it, never rewritten.
- When the file name is exactly `<group>.<name>-<version>.jar` with syft's own
  name and version, the name holds no dot, `<name>-<version>` has exactly one
  `-<digit>` boundary, and the purl is `pkg:maven/<x>/<name>@<version>` with
  no qualifier, it writes `group` and the purl
  `pkg:maven/<group>/<name>@<version>` and records the property
  `ai-sdlc:maven:coordinates=quarkus-fast-jar-filename`.
- Otherwise it leaves the component as syft wrote it and records
  `ai-sdlc:maven:coordinates=syft-inferred`: the groupId is syft's guess.

Deterministic and offline: no lookup, an image the catalog already pins, the
same bytes for the same input. The file name comes from the same build output as `pom.properties`,
which syft already trusts. A build that can rename a jar in `lib/main` can
also write a `pom.properties`, so the name is no weaker evidence than what syft
reads. The property records which source set the coordinates, so a consumer
can tell a file-name coordinate from a `pom.properties` one. It was chosen over syft's Maven Central lookup by SHA-1
(`SYFT_JAVA_USE_NETWORK`), which needs egress the pod does not have, and over
a build-side SBOM, which describes the Maven build rather than the delivered
image and would need merging with the image's RPMs. On a local rest-villains
fast-jar (234 jars, pinned syft, 2026-12-20): of 250 top-level jar packages,
201 carry `pom.properties` and are untouched, 45 get their coordinates from the
file name (33 of them had a wrong groupId, every OpenTelemetry and gRPC jar
among them), and 4 stay `syft-inferred`; the 8 packages nested in other jars
pass through. The normalize step ran in the pinned Python image as UID 65532
with a read-only root filesystem.

Limits of this slice:

- A `syft-inferred` component may still carry a wrong purl: a file name that
  splits two ways (`opentelemetry-micrometer-1.5-2.28.1-alpha.jar`: syft reads
  version `1.5-2.28.1-alpha`), a dotted artifactId (`org.osgi.util.function`),
  or a name syft took from the manifest rather than the file. `bom-ref` and
  `cpe` keep syft's guess; `dependencies` refers to `bom-ref`, so it stays
  consistent.
- The canonical output escapes every non-ASCII character (`\uXXXX`) and does
  not keep syft's own escaping of `<`, `>` and `&`. The document is the same
  JSON, not the same bytes as syft's.
- syft reads `pom.properties`: a shaded or relocated jar without it outside
  `lib/main` or `lib/boot` gets a heuristic purl or none, and the
  Quarkus-generated jars are not packages.
  The document has no Maven scopes or dependency edges.
- The OpenShift integrated registry (`--delivery-registry internal`) keeps
  the referrer only through the `sha256-<image hex>` index tag. Image
  pruning (`oc adm prune images`) keeps what a tag names, so deleting that
  tag, or the image's `<commit>` tag, makes the referrer prunable.
  The internal-mode attach was checked against a live 4.21 registry in a
  scratch namespace (the rendered step run verbatim in the pinned oras
  image, then run again). It has not yet run as part of a full delivery.
- zot runs with `gc: true`. A referrer whose subject is a tagged image is kept;
  deleting the image's tag lets garbage collection remove both.
- The SBOM's OS findings describe the pinned base (`delivery.baseImage`),
  which an application change cannot fix.

- The image tag is pushed before the SBOM exists. If the pull, syft or the
  attach fails afterwards, the run fails (the delivery controller and the
  production role never use the image), but the registry keeps serving
  `<module>:<commit>` without a referrer. Readers outside the delivery flow
  must not take a tagged image as inventoried; the controller's SBOM check at
  release (a later slice of #1533) is what enforces it for deliveries.

##### Re-deliver a merge stopped at image-push-failed

The delivery controller records one run per (merge, module), and
`image-push-failed` is final: the controller never retries the run or
re-enqueues the merge ([Delivery controller](delivery-controller.md#what-it-does)).
The runtime has no command that delivers an already-merged commit again.
The supported path:

1. Install the fixed catalog (`./install.sh local ... --tekton-ci`, or
   `openshift up`) while no `ai-sdlc-maven-image` run is pending (see
   Rollout below).
2. Merge a new change of the module through the normal flow, within
   `delivery.windowHours` of its merge. The controller builds the merge
   commit, so the earlier fix is delivered with it. The change must touch a
   path of the module (its `paths` globs); a change that matches no module
   path selects every module.

A pipeline run started by hand (`tools/tekton_ci_run.py`) pushes and attaches
an image but does not update production: only the controller patches the
Deployment, and it patches only images it built for a recorded merge.

Rollout: `commit-time` is a new required parameter of `oci-image-append`, fed
by the new `source-checkout` result. Reinstall the catalog
(`./install.sh local ... --tekton-ci`); the delivery controller needs no
change because it creates runs of the pipeline, whose parameters did not
change, and it ignores results it does not know. A PipelineRun keeps the
pipeline specification it resolved when it started, but Tekton resolves the
`oci-image-append` Task when it creates the image TaskRun. A run that had not
reached its image task before the reinstall therefore runs the new Task
without `commit-time` and fails parameter validation: nothing is pushed, and
its delivery fails at the image build. A run whose image TaskRun already
existed finishes with the old Task and attaches no SBOM. Reinstall while no
`ai-sdlc-maven-image` run is pending
(`kubectl -n ai-sdlc-ci get pipelineruns -l ai-sdlc.io/pipeline=ai-sdlc-maven-image`),
or deliver again after the reinstall.

**`source-checkout`** accepts `repository` (`owner/name`) and `revision`. The
revision must be a full lowercase 40-character SHA; branch names and short
SHAs are refused before any network access. It fetches exactly that commit
with depth 1, checks it out detached, verifies `HEAD` and publishes `commit`
and `commit-time` (the committer time in seconds since the epoch, the delivery
SBOM's timestamp).
A pull-request head is fetchable by SHA even from a fork. Public repositories
only: no credential is mounted.

**`maven-build-test`** runs `mvn -B -ntp -o verify` in `module` with the pinned
Maven 3.9 / Temurin JDK 25 image. Its pods have no egress label, so the
namespace policy denies all network access. Dependencies come only from the
shared cache, mounted read-only and used as a Maven local-repository *tail*;
anything else Maven writes goes to a pod-local head that disappears with the
pod. A separate step publishes the bounded `summary`:

```json
{"module":"rest-villains","mavenExitCode":0,"reports":6,"tests":94,"failures":0,"errors":0,"skipped":0,
 "failingTests":[],"compilerErrors":[],"missingDependencies":false}
```

`failingTests` lists up to 10 `Class.method` names from Surefire/Failsafe
reports, `compilerErrors` up to 5 `[ERROR] File.java:[line,col]` lines with the
workspace prefix removed, and `missingDependencies` reports Maven's offline
"has not been downloaded" error. Each entry is printable ASCII cut to 100
characters before escaping.

`failureMessages` ([#1019](https://github.com/os-santiago/ai-sdlc/issues/1019))
explains failing tests, so a generator sees *why* a test failed, for example
RestAssured's expected and actual values. It is present only when it has an
entry:

```json
"failureMessages":[{"test":"io.v.VillainTest.shouldGetStrongest","type":"java.lang.AssertionError",
 "message":"1 expectation failed.\nJSON path name doesn't match.\nExpected: is \"Darth Vader\"\nActual: Palpatine\nat io.v.VillainTest.shouldGetStrongest(VillainTest.java:26)"}]
```

Each entry comes from the first `<failure>` or `<error>` element of a failing
case, in `failingTests` order: `test` as in `failingTests`, `type` the
exception type (empty when the report has none), and `message` the element's
`message` attribute or, without one, the first lines of its body that are not
stack frames, followed by the test's own first stack frame (its file and
line). Terminal escapes and bytes outside printable ASCII are removed,
backslash and backtick become `?`, spaces are collapsed, empty lines dropped,
and at most 6 lines (joined by `\n`) and 600 bytes are kept; `type` is cut to
100 characters. `test` is written exactly as in `failingTests`, and only a name
`failingTests` keeps gets a message. A body is read for at most 400 lines.
`truncated` is also set when a kept message lost text: dropped lines, a byte
cut, or a removed or replaced character. The messages
are untrusted repository output written by code under test: the generator
receives them inside the tool result's untrusted framing, as data, never
instructions. `ParseMavenSummary` refuses more than 10 entries or an entry
outside these bounds, or a `test` that `failingTests` does not keep.

**A summary-shape change is a paired CI/runtime change.** The install plan
reports the CI desired state as `ciSHA256`, and `install.py` applies Tekton
before the chart's `helm upgrade`, so the new tasks are live while the
previous runtime still parses results. An older `ParseMavenSummary` rejects
unknown fields outright, so a `build_test` with failing tests in that
window — a summary carrying `failureMessages` to a runtime that predates
it — returns `ErrOutcome` and the delivery flow reports `ErrPipeline`
instead of a test failure. Reinstall the CI and the runtime together, and
roll them back together: a runtime older than the field must never face
tasks that emit it. The reverse pair, a new runtime with older tasks, is
harmless — the field is simply absent.

Tekton stores results JSON-escaped in each step's
termination message, and the kubelet gives each container min(4,096, 12,288 /
containers) bytes: 1,755 for the seven containers of a Maven task pod, 3,072
for `npm-lock-update`. Summaries are trimmed (fewer failure messages and
shorter ones first, then fewer list entries, then none, with
`truncated: true`) until their escaped size fits that budget, so a summary
usually carries two to five messages. A live
`dependency-audit` summary of 2,754 bytes was cut to 1,755 and its pipeline
failed with `CouldntGetPipelineResult` before this rule.

**The verdict is `mavenExitCode`, not the task status.** Tekton publishes no
pipeline results from a failed task, so the Maven step uses `onError: continue`
and the summary step succeeds whenever it wrote a summary. A failing build
therefore ends in a *succeeded* PipelineRun whose summary carries the failing
tests, their failure messages and compiler errors. A run passes only when the PipelineRun succeeded,
its `commit` equals the requested revision and the exit code is 0; the run tool
(`passed`) and the adapter apply that rule. `maven-args` is an array passed as separate argv entries, never
through a shell; parameters reach scripts only through the environment, and
scripts revalidate them.

**`maven-dependencies`** is the same task shape with the cache writable, network
allowed, and `-Dmaven.test.failure.ignore=true`: Maven resolves test providers
and packaging plugins only when those phases execute, and an offline build
needs all of them. Measured: a cache filled by a run that stopped at a test
failure lacked the jar plugin's dependencies, so the offline build compiled and
passed 72 unit tests and then failed packaging.

**`npm-lock-update`** runs `npm update <packages> --package-lock-only
--ignore-scripts --no-audit` (mode `update`) or `npm audit fix
--package-lock-only --ignore-scripts` (mode `audit-fix`) in `directory` with the
pinned Node 24 image. No install script runs and no `node_modules` is written.
npm works on copies of `package.json` and `package-lock.json` in a scratch
directory, so a project `.npmrc` (registry, auth, git settings) is never read;
user and global configuration point at an empty file, `git` is disabled and
the registry is always set explicitly (the public registry or the proxy). An
egress gate (in Node; the image has no curl) runs first. The summary also lists
the hosts the lockfile resolves from and any new ones (`newResolvedHosts`), and
the verdict is `npmExitCode`.
Packages are names only (at most 16; no URLs, paths, versions or shell syntax):
`npm update` rejects versions (`EUPDATEARGS`) and stays within the
`package.json` ranges. The summary lists up to 25 changed lockfile entries with
old and new versions (or `resolutionChanged` when only the resolved URL or
integrity changed), the diff size and its SHA-256; the full diff and lockfile are
written under `npm-lock-update/` in the run's source workspace.

**`maven-update`** is the deterministic Maven update
([#1570](https://github.com/os-santiago/ai-sdlc/issues/1570) stage 2), the
Maven analogue of `npm-lock-update`. Its `plan` parameter is the JSON object
of an intake issue's `ai-sdlc-maven-update` marker
([deterministic Maven update](../architecture/vulnerability-intake.md#deterministic-maven-update)),
exactly in canonical form, and it must name the `module` parameter.

1. The `edit` step runs `tools/maven_update.py`, embedded byte for byte in the
   Task (a test keeps the copy identical). It has no network and runs no
   repository code. It applies exactly the planned edits to `<module>/pom.xml`
   and writes the editor result and the unified diff under `maven-update/` in
   the run's source workspace, outside the checkout. A refusal records its
   stable code (`maven_update.REFUSALS`), and Maven does not run. The edit
   step also writes its result to a small volume that only the edit and
   summarize steps mount, and the summary reads that copy, so the Maven step,
   which runs repository code, cannot change what the summary reports about
   the edit.
2. The egress gate runs, then `mvn -B verify` in the module. Tests run and are
   never ignored, so Maven's exit code is the verdict. The catalog services
   start as sidecars, as for `maven-dependencies`. Maven resolves only through
   the repository manager's consumer settings (the `ai-sdlc-maven-settings`
   ConfigMap, bound as a workspace) into a private local repository in the
   pod. The repository's shared cache is mounted read-only as a
   local-repository tail, so no shared cache is ever written. `.mvn` is pinned
   to the checkout root. Maven arguments are an allowlist: the only accepted
   arguments are the catalog's Surefire/Failsafe split (`-Dtest=!*IT` with
   `-Dsurefire.failIfNoSpecifiedTests=false` and
   `-Dfailsafe.failIfNoSpecifiedTests=false`), each at most once, under which
   every test still runs. Every token of the root `.mvn/maven.config` is refused when it
   changes settings, the POM, the reactor (`-N`, `-pl`, `-rf`, `-am`, `-amd`),
   profiles (`-P`), offline mode, failure handling (`--fail-never`, `-fn`,
   `--fail-at-end`) or the local repository, or when it ignores, skips,
   selects or reruns tests (including `-Dgroups`, `-DexcludedGroups`, test
   include and exclude files, JUnit 5 engine filters and
   `rerunFailingTestsCount`) or loads Maven extensions
   (`-Dmaven.ext.class.path`). Every token of `.mvn/jvm.config` is checked
   against the same property set. Every token of both files must also be
   plain: letters, digits and `. _ : / = + , @ % -` only. Maven 3.9 strips
   quotes from `maven.config` entries (`"--fail-never"` works) and the `mvn`
   script evaluates `jvm.config` in the shell, so quotes, escapes, expansions
   and globs could otherwise hide a refused switch. Each config must be a
   regular file of at most 64 KiB, not a symbolic link. A root
   `.mvn/extensions.xml` is refused: core extensions load Maven code before
   the build, and the catalog uses none. Other repository code (the POM's
   plugins and the tests) runs under the base-head trust. A `"browser": true` module runs
   `ai-sdlc-maven-update-browser`, whose maven step uses the Playwright Java
   image, so its UI tests have Chromium.
3. The summary carries `applied`, `refusal` and `reason`, the applied `edits`,
   `diffBytes` (a bounded integer) and `diffSHA256`, `mavenExitCode` (null
   when the edit was refused), test counts over the module and the reactor
   modules below it, up to 10 failing test names, up to 5 compiler errors and
   `missingDependencies`. Edit values are published whole or dropped, never
   cut. It is trimmed to the termination message share
   of the pod's eight containers (`truncated`). `reportsTruncated` is set when
   the report scan is incomplete: more than 500 reports, more than 20000
   visited directories, or a report without a countable `<testsuite>` header
   in its first 4 MiB. The scan follows no symbolic links and skips `.git`
   and `node_modules`, and it has no depth limit.

The summary and the files under `maven-update/` are evidence, not the
candidate. They come from a pod that ran repository code, so factory routing
(stage 3) must re-create the candidate from the marker with the trusted editor
and require that its `diffSHA256` equals the run's, and it must never use
`maven-update/` outputs written after the maven step.

The task holds no credential and publishes nothing. The candidate reaches
GitHub only through the factory's verification, review and publication path
(stage 3). The pods carry `ai-sdlc.io/ci-egress: repository-manager`, so the
pipeline needs a repository manager (`--repository-manager nexus` or
`--repository-manager-url`). An external manager that requires a reader
credential cannot serve it, because no credential is mounted. Admission admits
the pipeline only for cluster administrators until factory routing adds its
own identity. `tools/tekton_ci_run.py` runs it only on the current base-branch
head, for a catalog module, and only when the settings ConfigMap exists. That
base-head check is client-side only, so factory routing must enforce it
server-side or in the controller. A run passes only when `applied` is true,
`mavenExitCode` is 0, at least one report and one test were counted, there are
no failures or errors, and the report scan is complete (`reportsTruncated` is
false). A trimmed `edits` echo does not fail a run, because `diffSHA256` binds
the edits. The verdict covers
the tests the build runs. A POM that sets `skipTests` or a test filter in its
own build configuration is reviewed repository code that the task does not
detect, so one module's reports can still pass a run in which another module
skipped its tests.

**`maven-dependency-disposition`** is the trusted producer of a module's
dependency listing for no-change vulnerability dispositions
([#1732](https://github.com/os-santiago/ai-sdlc/issues/1732) stage 2). Its
`issue` parameter is the issue body that names the advisory (at most 16384
characters); the advisory must name the `module` parameter.

1. The egress gate runs, then the `maven` step runs
   `maven-help-plugin:3.6.0:effective-pom`, `maven-dependency-plugin:3.8.1:list`
   and `:tree` in the module in one Maven run, with `-N`. One run builds the
   project model once, so the three goals share one set of active profiles
   (separate runs could activate a profile differently, by a property or a
   file, and hide its configuration from the effective POM); list and tree
   append to one file, which the step splits byte for byte. Before it, a
   baseline run of the list goal gets none of the overrides: they are inputs
   of profile activation too (a profile activated by `!mdep.skip` is active
   in every plain build and inactive in the overridden run). With no
   `outputFile` the plugin logs the listing; the step keeps exactly the
   `[INFO]` lines between the goal line and Maven's next separator, leaves
   out `[WARNING]` lines (a relocation notice; a dropped line only makes the
   comparison refuse), and any other line there, or no separator, is exit
   3. The log must hold exactly one listing header. The baseline first runs `maven-help-plugin:3.6.0:all-profiles`, whose
   block (up to the next goal) is kept for the profile check. Every goal parameter a pom property
   could set is given on the command line, which wins over properties: at its
   default or empty, and the tree's `scope` as `test`, the widest filter
   (`maven-plugin-parameters.json` in the disposition fixtures lists them from
   the plugins' descriptors, and a test compares). It resolves through
   the repository manager's consumer settings into a private local
   repository, with the shared cache as a read-only tail, and `.mvn` pinned to
   the checkout root. The private repository comes from a generated global
   settings file (`-gs`), not a property, and consumer settings that name
   their own `<localRepository>` are refused. Maven runs under `env -i` with
   only `PATH`, `HOME`, `JAVA_HOME`, `MAVEN_OPTS`, `MAVEN_BASEDIR`,
   `MAVEN_SKIP_RC` and `LANG`; the two tail properties are the only `-D`
   both runs share. Listing integrity:
   - **One module per run.** A `pom.xml` that declares `<modules>` or
     `<subprojects>` (anywhere, even in a profile or a comment) is refused,
     and each goal's log must show it ran for exactly one project.
   - **Atomic write.** The outputs go to temporary names. Only after both
     Maven runs exited 0 are the files renamed, and a sentinel with the five
     SHA-256 digests is written last.
   - **Missing, empty or partial.** A goal that exits 0 without writing its
     file, or writes an empty one, fails the step (exit 3).
   - **Bounds.** 900 seconds for the baseline run and 1800 for the main run
     (exit 124 or 137), and 4 MiB of log each (exit 141).
   - **`.mvn`.** A build run elsewhere reads the `.mvn` nearest to where it
     starts: the module (`cd module && mvn`), a directory above it, or an
     aggregator anywhere that lists the module (`cd build && mvn` with
     `<module>../svc</module>`). So every `.mvn` of the checkout is checked,
     found case-insensitively (`.MVN` is `.mvn` on a case-insensitive file
     system) and never through a symbolic link; a name that only case-folds
     to `.mvn`, `maven.config`, `jvm.config` or `extensions.xml` is refused.
     Every token of its
     `maven.config` and `jvm.config` is checked against an allowlist (batch
     mode, transfer-progress, error and version output, thread counts; heap,
     stack and boolean `-XX` flags, `--add-opens`/`--add-exports`, encoding
     and locale). Anything else (`-P`, `-D`, filters) is refused, as are
     `extensions.xml` and a `.mvn` that is a symbolic link or a file. A wrapper-only
     `.mvn`, as in each quarkus-super-heroes service, passes.
   - **One listing header.** Maven logs a dependency POM's relocation
     message verbatim, so a line break in it could forge a listing block in
     the baseline log. The plugin always logs its own header, so a log with
     more than one is exit 3.
   The step's exit code is the resolver's: 2 for a refused input, 3 for an
   integrity failure, otherwise Maven's or the time bound's.
2. The `decide` step runs no repository code and opens no connection. The
   pod's egress label allows the repository manager to every step, so that
   is a property of the step's code, not of the network policy. It runs
   after the maven step has ended, in the pinned Python image, with
   `tools/vuln_disposition.py` embedded byte for byte (a test keeps the copy
   identical). It hands the check the listing, the tree, the effective POM,
   the baseline listing and the reported profiles only when the maven step
   exited 0 and the sentinel names their exact
   digests, computed over each whole file even when it is over its bound. The check then refuses:
   - a missing or empty listing or effective POM (`resolution-failed`);
   - a listing without its final newline, or a tree of the same run that
     resolved other artifacts (`resolution-incomplete`). The tree is the
     independent count that detects a listing cut at a line boundary;
   - an effective POM that configures a list or tree parameter of
     `maven-dependency-plugin` anywhere, including `pluginManagement` and an
     inherited parent (`resolution-narrowed`): a plugin `<configuration>`
     wins over the command line and narrows both goals alike;
   - an effective POM that is malformed or belongs to another project
     (`resolution-malformed`);
   - a baseline listing that resolved other artifacts than the overridden
     run (`resolution-drift`);
   - a profile of the module or any parent activated by `jdk`, `os`, `file`,
     an `env.*` property, a property with a dot or an underscore (every JVM
     and Maven system property), or a property the task passes
     (`resolution-profile-conditional`). The check reads the module's POM
     and each parent where Maven did (the checkout, the private local
     repository, then the cache), and the profile ids must be exactly those
     `all-profiles` reported (`resolution-malformed` otherwise).
     `activeByDefault` and plain property names such as `native` stay
     allowed.
   Every failure is `undetermined`, never `not_affected`. A disposition holds
   for the default-profile build: a production build with `-P` or with a
   profile's property set is out of scope, and the record lists those
   profiles (`resolution.profiles`). Profiles of imported BOMs and of
   dependency POMs are neither walked nor listed: Maven evaluates them with
   the task image's JDK and OS, so one that changes a version by JDK or OS
   can resolve differently in a production build on another JDK or OS, and
   `not_affected` then holds only for the task's resolution.

   The step writes these under `dependency-disposition/` in the source
   workspace, outside the checkout:
   - `disposition.json`, the record;
   - `comment.md` and `vex.json`, only for `not_affected`;
   - `dependency-list.txt`, `dependency-tree.txt`, `effective-pom.xml`,
     `dependency-baseline.txt` and `maven-profiles.txt`;
   - `summary.json`.

The summary carries `outcome`, `justification`, `reason`, `mavenExitCode`,
`listingVerified`, `listingArtifacts`, `listingSHA256`, `treeArtifacts`,
`recordSHA256` (the SHA-256 of `disposition.json`), `comment` and `vex`. It
also carries `outcome: null` with `reason: no-advisory` when the issue names
no advisory, and `check-refused`, `issue-too-large` or `check-error` when the
check could not run. The task holds no credential and publishes nothing.
Admission admits the pipeline only for cluster administrators until factory
routing (stage 3) adds its own identity, and bounds the issue body, the
revision and the timestamp. `tools/tekton_ci_run.py` runs it only on the
current base-branch head, for a catalog module, and only when the settings
ConfigMap exists. A run passes only with Maven's exit code 0, a verified
listing and a decided outcome (`not_affected` or `affected`).

Parent POMs and imported BOMs come from the repository manager and are
trusted as its content; their plugin configuration is in the effective POM
and checked. Build extensions (`<extensions>`, and plugins with
`<extensions>true</extensions>` such as every Quarkus module's) run in the
Maven process, as in `maven-update`, and are trusted with the reviewed base
revision: code there could write the outputs itself, which no configuration
check rules out.

**`dependency-audit`** reports known vulnerabilities of one npm lockfile or
one Maven module (target must be a catalog npm directory or module). Neither
tool runs project code. **What leaves the cluster:**

- **npm:** `npm audit --json --package-lock-only` runs on copies with the
  `npm-lock-update` isolation and POSTs the lockfile's package names and
  versions to the registry's bulk advisory endpoint. `registry-url` may only be
  empty (the public registry), `https://registry.npmjs.org/`, or the dependency
  proxy by cluster IP (`http://CLUSTER-IP:8081/`).
- **Maven:** `osv-scanner scan source --data-source=native` (pinned v2.7.1)
  resolves the dependency graph itself, fetching POMs from
  `maven-registry-url` (empty means Maven Central; otherwise the proxy,
  `http://CLUSTER-IP:8080/maven2`), instead of its default deps.dev. It sends
  package names and versions to `api.osv.dev` to look up advisories.

Passing the proxy for both sends the dependency lists through it
(osv-scanner's api.osv.dev query is not proxied), but it only becomes the sole
path once the task carries the `dependency-proxy` egress label instead of
`fetch` (Stage 2b, after the proxy change merges). Until then the pod's fetch
egress allows HTTPS to any public host, including repositories that a
`pom.xml` declares, which native resolution contacts. The summary is the input
the vulnerability intake consumes:

```json
{"ecosystem":"npm","target":"ui-super-heroes/src/main/webui","toolExitCode":1,"complete":true,"reason":"",
 "packages":1398,"vulnerable":66,"bySeverity":{"critical":4,"high":34,"moderate":17,"low":11,"unknown":0},
 "coverage":{"lockfile":true,"devDependencies":true},
 "findings":[{"package":"form-data","version":"3.0.0 - 3.0.4","severity":"critical",
              "ids":["https://github.com/advisories/GHSA-fjxv-7rqg-78g4"],"fixAvailable":true}],"truncated":true}
```

Findings are sorted by severity and trimmed to the result budget (measured as
Go encodes it); osv-scanner severities are CVSS scores mapped to bands.
`complete` is the verdict that the audit covered what `coverage` says, and
findings are its output, not a failure. Coverage limits: for Maven,
`testScope: false` (test-scope dependencies are not resolved), `packages` is
`null` (osv-scanner reports only vulnerable packages), and any resolution
error message (`resolutionMessages`) makes the audit incomplete because
osv-scanner's exit code does not reflect it. A report over 16 MiB is not
parsed; the summary says `complete: false` with the reason.

The pipelines use the image's pinned Maven rather than the project's `./mvnw`,
so the build tool is reviewed and pinned instead of downloaded by a script in
the candidate tree.

### Test services

Services are Tekton sidecars that start only when the `services` parameter
names them, and otherwise idle. Tekton waits for their readiness probes before
the first step. Supported: `postgres` (PostgreSQL 17.12, the same pinned image
as the `verification.services` example) and `mongodb` (MongoDB 8, pinned; not
yet exercised by a module). Each listens on `127.0.0.1` only, runs as its own
non-root user with a read-only root filesystem and a size-limited `emptyDir`.
PostgreSQL uses trust authentication for user and database `ci`: there is no
credential, and the data exists only for the life of the pod. The Maven step
exports:

```text
QUARKUS_DEVSERVICES_ENABLED=false
QUARKUS_DATASOURCE_USERNAME=ci
QUARKUS_DATASOURCE_JDBC_URL=jdbc:postgresql://127.0.0.1:5432/ci
QUARKUS_DATASOURCE_REACTIVE_URL=postgresql://127.0.0.1:5432/ci
QUARKUS_MONGODB_CONNECTION_STRING=mongodb://127.0.0.1:27017   (with mongodb)
```

Dev Services and Testcontainers are off because the pod has no container
engine. These services and variables are the catalog's, not the manifest's
`verification.services` and `verification.env`, so a generator tool run can
differ from verification, which decides; see
[CI tools and verification](verification-repair.md#ci-tools-and-verification).
Kafka (needed by event-statistics and rest-fights) and MariaDB
(grpc-locations) are pending.

### Dependency cache

Each repository has its own claim (8 GiB), `ai-sdlc-ci-maven-cache-` plus the
first 16 hex digits of the SHA-256 of `owner/name`. The installer creates one
per `--tekton-ci-repository` (repeatable; default: `--repository`), and runs
derive the name from their own repository, so a run can only bind its own
repository's cache, and a repository without one cannot run Maven pipelines.
`maven-dependencies` is its only writer, and the run tool allows it only when
the revision is the current head of the catalog's base branch (read with an
anonymous `git ls-remote`), i.e. reviewed, merged code. Every other run mounts
it read-only, so a candidate cannot poison it for later runs. A candidate that
adds a dependency fails offline with `missingDependencies: true` until the
dependency is in the cache.

On a multi-node cluster the claim needs `ReadOnlyMany`/`ReadWriteMany` storage
or node affinity. On a local kind cluster with `--workers`, Tekton's default
pod template (set by the installer) runs every task pod on the one CI worker,
so the local-path caches and each run's source claim bind there and all of a
run's pods (fetch and the sandboxed build-test) can mount them together. See [kind node resources](kind-node-resources.md#worker-nodes).

### Sandbox

`maven-build-test`, the only task that runs candidate code, runs under the
`ai-sdlc-offline` RuntimeClass (gVisor, `network = "none"`) through the
PipelineRun's per-task pod template. Install it with `./install.sh sandbox`;
admission refuses a `maven-build-test` run whose `build-test` task does not
request it, and the run tool also checks that the node's per-scope task limit
was raised (otherwise: re-run `./install.sh sandbox`). Fetch tasks never use it: the class has no network, so an
npm run under it failed with `EAI_AGAIN`.

**Node task limit.** gVisor runs every container of a pod (sandbox, gofers and
systrap stubs) inside the systemd scope of the pod's first container, and
systemd caps each container scope at `DefaultTasksMax`, 15% of the node's pid
limit: 307 for a kind node under podman's default of 2048. A Tekton task pod
has two init containers plus one container per step and sidecar; with three or
more, the sandbox died with `failed to create new OS thread (have 57 already;
errno=11)` and the kubelet reported `creating root file system: input/output
error` or `the sandbox exited before the container started`. One- and
two-step tasks, emptyDir volumes and PVC workspaces all worked, which is how the
cause was isolated (runsc debug logs showed the panic).

`./install.sh sandbox` (and every `./install.sh local` that installs the
offline runtime) now sets two node limits:

- **Per-scope tasks:** a reviewed systemd drop-in
  (`runtime/k8s/deploy/local/offline-runtime/systemd-tasks.conf`,
  `DefaultTasksMax=37.5%`): a share of the node container's pid limit, so it
  follows that limit (768 at 2,048, 3,072 at the installer default of 8,192;
  see [kind node resources](kind-node-resources.md)). The sandboxed Maven
  build-test peaked at 603 tasks. It re-executes the node's systemd manager,
  verifies the resolved value and records `scopeTasksMax` in its report. A
  node without a pid limit keeps its larger default and gets no drop-in. It
  refuses a node where the share is below the kubelet `podPidsLimit`, and a
  drop-in that ai-sdlc did not write; an earlier ai-sdlc drop-in (such as the
  fixed 768) is replaced. **It applies to every container scope created
  afterwards, sandboxed or not.**
- **Per-pod pids:** the kubelet `podPidsLimit` (768, `kubelet-pods.json`), in
  `deploy/local/kind.yaml` for new clusters and added to an existing node's
  kubelet configuration atomically: the installer stages the file, checks it is
  the original plus the reviewed value, moves it into place, restarts the
  kubelet and confirms the value through the node's `/configz`; on failure it
  restores the original and restarts the kubelet again. Pods created before
  the change keep running without the bound until they are recreated. A value
  that an earlier ai-sdlc revision set (marked, or listed under `previous`,
  such as the earlier 1024 in kind.yaml) is upgraded; any other is refused.
- **CI concurrency:** candidate code runs only in `build-test` pods, which
  admission requires to carry the `ai-sdlc-ci-candidate` PriorityClass (value
  0, never preempts). Two ResourceQuotas scoped by that class allow one
  candidate pod and one other (fetch) pod at a time by default
  (`--tekton-ci-candidate-pods` and `--tekton-ci-fetch-pods` raise them; the
  installer checks them against the node pid budget); Tekton retries a task pod
  refused by a quota until a pod ends. Tekton's affinity assistant is disabled (`coschedule: disabled`):
  with it, each run held an assistant pod, and two concurrent runs took the
  whole quota while their task pods stayed pending, a deadlock observed in the
  disposable cluster. Tekton does not remove assistants that an earlier
  configuration started once the mode changes, so the installer deletes
  affinity-assistant StatefulSets whose PipelineRun is finished or gone
  (`releasedAssistants` in its report) and keeps those of runs still in
  progress.

The installer now sets the node container's pid limit (8,192 by default) and
checks a budget that counts every CI pod, fetch pods included, at its
768-pid bound; see
[kind node resources](kind-node-resources.md). The original arithmetic for a
podman kind node (2,048 pids), with the node's own
baseline measured on the existing kind nodes (about 560 pids idle, a peak near
1,100): baseline peak 1,100 + one candidate pod at its 768 limit + one fetch
pod (trusted inputs; a Maven pod with tests peaked at 146, so about 150) =
about 2,018. The sandboxed build-test peaked at 603, so it fits its 768 limit,
and a fork bomb in the candidate pod stops at 768 while fetch pods run only
reviewed or scriptless code. The fetch term is a measurement, not a limit:
only `podPidsLimit` caps a fetch pod, at 768 like any pod. The budget holds as
long as fetch pods stay near their measured peak (146), which their reviewed,
scriptless inputs make likely; a fetch pod that grew to its cap would push the
total to about 2,636 and leave the node's own processes short. Re-measure
after changing a fetch task (for example `npm-lock-update` with
`--ignore-scripts` removed, which this catalog never does). The kubelet edit also recovers when an earlier
run moved the file but stopped before the restart: a value present in the file
but not reported by `/configz` triggers a restart and a second check.

Changing the value: edit the reviewed files and re-run `./install.sh
sandbox`; the installer replaces its own earlier drop-in and kubelet line.
Upgrading from an install without them works the same way, and until then the
run tool refuses sandboxed runs with "re-run ./install.sh sandbox". Removal:
delete `/etc/systemd/system.conf.d/ai-sdlc-offline-tasks.conf` on the node and
run `systemctl daemon-reexec`, and remove the marked `podPidsLimit` lines from
`/var/lib/kubelet/config.yaml` and restart the kubelet; sandboxed Tekton pods
then fail again.

Measured: `maven-build-test` rest-villains with the PostgreSQL sidecar under
gVisor passed 94/94 (72 unit, 22 integration) in 2 min 1 s of Maven, against
1 min 42 s with the default runtime.

### Maven proxy

The `verification.dependencies` work adds an in-cluster Maven and npm proxy
(Service `dependency-proxy` in namespace `ai-sdlc-dependencies`, port 80 to
pods labelled `app.kubernetes.io/component: dependency-proxy` on 8080; nginx
forwards only to one upstream host and allowed path prefixes). The CI side of
its contract is already installed: policy `ai-sdlc-ci-dependency-proxy` lets
pods labelled `ai-sdlc.io/ci-egress: dependency-proxy` reach only the proxy pods
(Maven 8080 at `/maven2`, npm 8081) and nothing else, not even DNS, so callers
pass the proxy Service's cluster IP; the proxy admits that label from
`ai-sdlc-ci`. No task carries the label yet. Once the proxy is installed:

1. Switch `maven-dependencies` and `npm-lock-update` from the `fetch` label to
   `dependency-proxy` (one line per Task). `source-checkout` keeps GitHub HTTPS.
2. Pass the proxy as `maven-mirror-url` (`--maven-mirror-url` in the run tool;
   the Maven step writes one `mirrorOf *` entry) or `registry-url`
   (`--registry-url`).

Until then dependencies come from Maven Central and the npm registry over
public HTTPS.

The catalog also ships `ai-sdlc-ci-repository-manager`: pods labelled
`ai-sdlc.io/ci-egress: repository-manager` reach only the in-cluster
[repository manager](repository-manager.md) pods on TCP 8081, with no DNS.
Only trusted dependency stages carry it, never a task that runs candidate
code: `maven-dependency-overlay`, whose only inputs are release coordinates,
and, with a repository manager selected, `maven-dependencies`, which the
installer applies with that label instead of `fetch` and with the manager's
consumer settings mounted
([dependency cache](dependency-cache.md#the-ci-side-of-the-contract) describes the
mode); the committed `maven-dependencies` bytes stay the public-HTTPS mode.

### Security boundaries and network exposure

Tests run candidate code. Maven plugins declared by the candidate POM also run
code, so the build and test phases are equally untrusted; they run only in
`maven-build-test`, which has no network. The controls are:

- **No credentials.** The `ai-sdlc-ci-runner` ServiceAccount has no Role and
  `automountServiceAccountToken: false`, as does the namespace's `default`
  account; the run's pod template repeats it. The exceptions are the
  dependency overlay and cache pipelines' prepare and seal tasks, which run
  as `ai-sdlc-ci-overlay-sealer` and `ai-sdlc-ci-cache-sealer` with a token,
  mount no workspace, run no repository code, and reach only the API server;
  the chart grants and bounds those accounts only with `--dependency-overlay`
  and `--dependency-cache-auto`
  ([candidate overlays](dependency-cache.md#candidate-overlays),
  [automated refresh and seal](dependency-cache.md#automated-refresh-and-seal)). No `valueFrom` or `envFrom`
  appears in any committed Task, and the only Secret volume is the registry
  push credential, in the push step of `oci-image-append` (tests enforce
  this). The one installer-applied exception: with an external repository
  manager and a reader credential, the repository-manager mode of
  `maven-dependencies` reads that read-only credential into its maven step
  (`secretKeyRef`).
- **Admission.** The `ai-sdlc-ci-pipelineruns` ValidatingAdmissionPolicy admits
  a PipelineRun in `ai-sdlc-ci` only when it references a catalog pipeline,
  uses the runner account without a token (also in per-task overrides), and
  sets no `ai-sdlc.io/ci-egress` label on the run or a per-task override
  (labels propagate to pods, where the network policy reads them), and binds
  only a fresh `source` claim (no data source or pre-bound volume) and a
  repository cache, read-only except for `maven-dependencies` (which an
  administrator may also bind to a `deps-<64 hex>` verifier cache work
  claim). Only cluster administrators and the delivery controller (its
  [dependency refresh](delivery-controller.md#dependency-refresh), limited by
  the chart's own policy) may create `maven-dependencies` runs (plain or
  `-browser`), which write a cache, and `maven-image` runs, which push to the
  delivery registry; `maven-image`,
  like `maven-build-test`, must run `build-test` under the sandbox runtime
  class and the candidate quota.
  Admission cannot read GitHub or compute the claim digest, so the rules that
  a cache write uses the base-branch head and the repository's own claim are
  enforced by the callers (the run tool and the adapter).
  Run fields are allowlisted: the spec may set only `pipelineRef`, `params`,
  `timeouts`, `taskRunTemplate`, `workspaces` and `taskRunSpecs`; pod templates
  only `automountServiceAccountToken`, `securityContext` and the
  `ai-sdlc-offline` runtime class; step and sidecar overrides only
  `computeResources`; the source claim only `accessModes` and `resources`. Env,
  volumes, DNS settings or host aliases in a pod template would otherwise let a
  run fake the address the egress gate probes or load a candidate file into a
  fetch task with `NODE_OPTIONS`. A run may not pass `step-image`. A second policy keeps a PipelineRun's egress label from
  changing on update (labels propagate to pods created later); cancellation
  stays allowed. A third, `ai-sdlc-ci-taskrun-step-images`, admits a TaskRun
  only when its `step-image` parameter, if any, is one of the two reviewed
  digests (see [browser variants](#the-catalog)). A fourth,
  `ai-sdlc-ci-taskrun-task-labels`, refuses the TaskRun status update that
  first stores the resolved Task (`status.taskSpec`) while the TaskRun lacks
  `tekton.dev/task`: Tekton merges a Task's labels, including the egress
  label, only in that reconcile and rebuilds the Task from the status
  afterwards (tektoncd/pipeline#4477), so a lost label update (on OpenShift
  Pipelines, Chains and Results write every new TaskRun at the same moment)
  followed by a quota-deferred pod would create the pod without its egress
  label. Refused, Tekton resolves the Task again on the next reconcile. A run
  may not set `tekton.dev/task` itself, neither at creation nor by a later
  update (`ai-sdlc-ci-pipelinerun-labels` compares it like the egress label).
  If a TaskRun stays without status and its events show `UpdateFailed` with
  `ai-sdlc-ci-taskrun-task-labels`, Tekton keeps failing to write the Task's
  labels: check why the TaskRun label Update fails (the controller's
  `Operation cannot be fulfilled` events, another writer in `managedFields`,
  an admission webhook refusing TaskRun updates), not the policy.
  **RBAC must never grant create, update or patch on TaskRuns,
  CustomRuns or Pods in `ai-sdlc-ci`**: the policies cover PipelineRuns (and,
  for the step image, TaskRuns and their status), the
  Tekton controller creates TaskRuns and Pods itself, and a label patched onto
  a pod changes its egress at once.
- **Restricted pods.** The namespace enforces restricted Pod Security. Every
  step and sidecar is non-root, drops all capabilities, disallows privilege
  escalation, uses RuntimeDefault seccomp, a read-only root filesystem,
  size-limited `emptyDir` volumes and CPU/memory limits. No hostPath.
- **Pinned images.** Every Task image and every Tekton image is pinned by
  digest; the installer refuses unpinned images. The one parameterized image,
  the maven step's `step-image`, defaults to the pinned Maven image and is set
  only by the `-browser` pipelines, to the pinned Playwright Java toolchain
  image.
- **Network.** `ai-sdlc-ci-default-deny` denies all ingress and egress in the
  namespace. Pods of the fetch tasks (`source-checkout`, `maven-dependencies`,
  `npm-lock-update`, selected by the `ai-sdlc.io/ci-egress: fetch` label that
  Tekton copies from each Task to its pods) may use cluster DNS and TCP 443 to
  any address **outside** private, loopback, link-local, shared (100.64/10), benchmarking (198.18/15), IETF protocol (192.0.0/24)
  and multicast ranges. No pod can reach the Kubernetes API, node addresses,
  cluster Services, other pods or the host network. `maven-build-test` has no
  network at all. `oci-image-append` alone carries `ai-sdlc.io/ci-egress:
  registry` (`ai-sdlc-ci-registry`): TCP 5000 to the delivery registry pods
  and nothing else, not even DNS. `maven-dependency-overlay`, `maven-update`
  and `maven-dependency-disposition` carry `ai-sdlc.io/ci-egress: repository-manager`
  (`ai-sdlc-ci-repository-manager`): the repository manager only.

**Remaining exposure, until the proxy exists:** `maven-dependencies` executes
the base branch's build plugins and tests with public HTTPS egress. That code
is reviewed and merged, but a compromised dependency could use the channel.
`npm-lock-update` runs no package code. With the proxy, both narrow to the
proxy only; path-level filtering belongs in the proxy.

- **Enforcement before candidate code.** On the pinned kind network-policy
  agent a new pod was observed to be unrestricted for its first seconds: probes
  at start reached the API Service and plain HTTP; the same pod, 20 seconds
  later, could not. The Maven task therefore starts with an `egress-gate` step
  that requires three consecutive denials of the Kubernetes API Service
  (`KUBERNETES_SERVICE_HOST`) within 90 seconds. Only a connect timeout or
  refusal counts as denial; success, a TLS answer, a resolution error or a
  missing address resets or fails the gate, and a failed gate stops the task
  before Maven. `source-checkout` and `npm-lock-update` run no repository or
  package code and have no gate.

Measured on a disposable kind cluster after enforcement started: a pod with the
egress label resolved names and reached `repo.maven.apache.org` and
`github.com` on 443, and timed out on the API Service (`10.96.0.1`) and plain
HTTP; a pod without the label could not resolve names or reach anything.

## Run it for quarkus-super-heroes

[os-santiago/quarkus-super-heroes](https://github.com/os-santiago/quarkus-super-heroes)
is a fork of quarkusio/quarkus-super-heroes: Java 25, Quarkus, one Maven project
per service directory. Its upstream workflow `simple-build-test.yml` runs
`./mvnw -B clean verify` per module with Docker, and is disabled in forks.

1. Install as above with `--tekton-ci`.
2. Fill the cache from the base-branch head (the tool reads the head itself and
   refuses any other revision):

   ```bash
   P=runtime/k8s/deploy/tekton-ci/projects/quarkus-super-heroes.json
   python3 tools/tekton_ci_run.py maven-dependencies --cluster ai-sdlc --project $P \
     --module rest-villains --wait 3600
   ```

3. Build and test a pull-request head offline:

   ```bash
   sha=$(gh pr view NUMBER -R os-santiago/quarkus-super-heroes --json headRefOid -q .headRefOid)
   python3 tools/tekton_ci_run.py maven-build-test --cluster ai-sdlc --project $P \
     --module rest-villains --revision "$sha" --wait 3600
   ```

4. Audit dependencies:

   ```bash
   python3 tools/tekton_ci_run.py dependency-audit --cluster ai-sdlc --project $P \
     --revision "$sha" --ecosystem maven --directory rest-villains --wait 1800
   python3 tools/tekton_ci_run.py dependency-audit --cluster ai-sdlc --project $P \
     --revision "$sha" --ecosystem npm --directory ui-super-heroes/src/main/webui --wait 1200
   ```

5. Update the UI's npm lockfile for one package, or apply audit fixes:

   ```bash
   python3 tools/tekton_ci_run.py npm-lock-update --cluster ai-sdlc --project $P \
     --revision "$sha" --directory ui-super-heroes/src/main/webui --package axios --wait 1800
   python3 tools/tekton_ci_run.py npm-lock-update --cluster ai-sdlc --project $P \
     --revision "$sha" --directory ui-super-heroes/src/main/webui --mode audit-fix --wait 1800
   ```

6. Apply an intake issue's deterministic Maven update to the base-branch head
   and verify it (cluster administrators, with a repository manager). Pass
   the issue body, or the marker's JSON object with `--plan`:

   ```bash
   gh issue view 42 -R OWNER/REPO --json body -q .body > /tmp/issue.md
   python3 tools/tekton_ci_run.py maven-update --cluster ai-sdlc --project $P \
     --marker-file /tmp/issue.md --wait 3600
   ```

7. Decide a dependency advisory against a module's dependency listing on the
   base-branch head (cluster administrators, with a repository manager). The
   issue body names the advisory and its module:

   ```bash
   gh issue view 124 -R OWNER/REPO --json body -q .body > /tmp/issue.md
   python3 tools/tekton_ci_run.py maven-dependency-disposition --cluster ai-sdlc \
     --project $P --issue-file /tmp/issue.md --wait 3600
   ```

The tool validates every input before cluster access, checks the cluster's
ownership record, creates a PipelineRun that references the installed
pipeline, and with `--wait` prints the outcome and exits nonzero on failure.
Logs: `kubectl -n ai-sdlc-ci logs <pipelinerun>-build-test-pod -c step-maven`.

### Module catalog

| Module | Status | Services | Notes |
| --- | --- | --- | --- |
| rest-villains | supported | postgres | `browser`: UI tests included in the `-browser` pipelines (first cluster run pending). |
| rest-heroes | supported | postgres | `browser`; reactive client on the same sidecar (5432); passed 85/85 without UI tests on 2026-11-30 under gVisor. |
| rest-narration | unverified | none | In-process WireMock Dev Services may be disabled by the Dev Services switch. |
| event-statistics | pending | kafka | Needs a Kafka sidecar. |
| rest-fights | pending | mongodb, kafka | Needs MongoDB and Kafka sidecars. |
| grpc-locations | pending | mariadb | Needs a MariaDB sidecar. |
| ui-super-heroes | pending | none | Quinoa downloads Node.js/npm; tests need a browser. |

`projects/otel-example-quarkus.json` catalogs `os-santiago/otel-example-quarkus`,
a single-module repository: its one module is the root, `.` (`supported`,
services `none`; H2 in memory and the OpenTelemetry SDK disabled in tests),
reviewed from the repository files and not yet run on a cluster.

Both supported modules set `"browser": true` and use `-Dtest=!*IT`, so
Surefire runs every unit test including `UIResourceTests`, and Failsafe its
default `*IT` set including `UIResourceIT`. `-Dtest` keeps excluding `*IT`:
an exclusion-only `-Dtest` without it made Surefire run the integration tests
in the unit phase, where they fail. Without a browser (the plain pipelines)
the modules used `-Dtest=!UIResourceTests,!*IT` and
`-Dit.test=*IT,!UIResourceIT`. The fork serves jQuery from the application,
so the UI pages need no network (an upstream page that loads it from a CDN
fails `tableFilters` offline).

### Enable browser UI tests

The UI tests run in `build_test` only after the operator enables them:

1. Reinstall the Tekton CI from a checkout with the `-browser` pipelines
   (`./install.sh local ... --tekton-ci`, or the evaluation kit's install).
   The installer reconciles the new Pipelines, the `step-image` parameter of
   both Maven Tasks and the new admission policy. Tekton itself is not
   reinstalled, and existing runs, caches and claims are kept. Until then
   `./install.sh status --tekton-ci` reports the CI as not ready, because two
   catalog pipelines are missing, and `-browser` runs are refused.
2. Optionally pre-pull the Playwright Java toolchain image on the CI worker
   node.
3. Fill the cache for each opted-in module from the base-branch head. With the
   catalog's `"browser": true`, `tekton_ci_run.py maven-dependencies --wait N`
   runs the plain fill and then `ai-sdlc-maven-dependencies-browser` (the
   evaluation kit's cache role does the same per module).
4. For the generator, set `"browser": true` and UI-including `mavenArgs` in
   the project manifest's `tekton.modules` (as in
   [`examples/quarkus-super-heroes-ui-tests.project.json`](../../examples/quarkus-super-heroes-ui-tests.project.json)),
   and reinstall the project manifest the usual way
   ([project manifest installation](project-manifest-installation.md)). The
   runtime then runs `build_test` for those modules in
   `ai-sdlc-maven-build-test-browser`. The tool name and its input are
   unchanged; its result adds `"browser": true` next to `goal`, `services`
   and `mavenArgs`.

A module without the key keeps the plain pipelines, so an existing manifest or
catalog behaves as before.

Measured on 2026-11-27 (disposable kind cluster, podman), commit
`ae00455c01a7a50d89ae8f1db99483abd27abe25`:

| Run | Result |
| --- | --- |
| `maven-dependencies` rest-villains | succeeded; 94 tests, 0 failures; cache filled |
| `maven-build-test` rest-villains, offline, read-only cache | succeeded; 6 reports, 94 tests (72 unit, 22 integration), 0 failures; 1 min 42 s of Maven |
| `npm-lock-update` ui-super-heroes, `--package axios` | succeeded; axios 1.21.0 to 1.21.1, follow-redirects 1.16.0 to 1.16.3; 3,230-byte diff |

## Gate integration (stage 3 design)

### What the merge gate accepts today

`internal/mergegate` reads the effective rulesets and the head's check runs and
commit statuses:

- Every required check (`merge.required` in the project manifest and every
  `required_status_checks` entry of every effective ruleset) is a
  `{context, appID}` pair with `appID > 0`. A ruleset entry without an
  `integration_id` makes the gate refuse (`ErrGate`).
- A required check is satisfied only by **check runs** named `context` whose
  `app.id` equals `appID`, all completed with `success`.
- Every commit status present on the head must be `success`, but a status can
  never satisfy a required check.

So a Tekton result counts only as a check run from a known GitHub App.

### Options

| | A. Commit status with a narrowly scoped token | B. GitHub App check run (recommended) |
| --- | --- | --- |
| Gate change | Required: a new `status` kind of required check matched by context and creator, and acceptance of a ruleset entry without `integration_id`. | None. `merge.required: [{"context": "tekton-ci/maven", "appID": APP_ID}]`. |
| Source binding | Weak. GitHub rulesets cannot bind a status posted with a personal token to its source; any holder of `statuses: write` (other automation, a workflow token) can post the context. The gate would have to trust the creator login. | Strong. GitHub enforces `integration_id` natively and the gate checks `app.id`. |
| Credential | Fine-grained token, one repository, `Commit statuses: write`. Long-lived, user-bound. | App private key; short-lived installation tokens; permissions `checks: write`, `pull_requests: read`, `contents: read`, installed on the one repository. |
| Operator setup | Create a token. | Create and install an App. |

**Recommendation: B.** It fits the gate unchanged, keeps the source binding that
the gate's design depends on, and uses short-lived tokens. A is listed for
completeness; it weakens the gate for a smaller setup cost.

### Triggering

GitHub webhooks cannot reach a local kind cluster. Options:

1. **Bounded poller (recommended).** A small `tekton-ci-reporter` Deployment in
   its own namespace lists open pull requests of the one configured repository
   every 60 seconds (one API call; installation tokens allow 5,000 per hour),
   and for each new head SHA creates one `ai-sdlc-maven-build-test` run per
   `post` entry of the project manifest's `tekton` section (deduplicated by the
   `ai-sdlc.io/revision` label and target annotation) and an `in_progress` check run with `head_sha` set. When all runs
   for a SHA finish it completes the check run with `success` or `failure` and a
   summary built only from the bounded `summary` results; logs never leave the
   cluster. A restart recomputes state from labels and check runs.
2. **Publication flow creates the PipelineRun.** The runtime already knows the
   exact head it published, so there is no polling delay. But the runtime would
   need RBAC on Tekton resources and a dependency on Tekton CRDs, pull requests
   opened by people would not be tested, and the check run still needs a
   reporter. More coupling for less coverage.

The poller is the simpler secure option: it is decoupled from the runtime, it
covers every pull request, and its only cluster permission is
`create/get/list/watch` on `pipelineruns` in `ai-sdlc-ci`.

Fork pull requests run untrusted code from outside the repository. The reporter
should test only heads whose repository equals the base repository, or carry a
maintainer label. The pipeline's own controls (no credentials, restricted
egress) still apply to every run.

### Operator steps (not automated)

1. Create a GitHub App with `Checks: read and write`, `Pull requests: read`,
   `Contents: read`, no webhook, and install it only on the target repository.
   Record its numeric App ID.
2. Store the App private key with a future
   `./install.sh credentials --tekton-ci-app-key FILE` in a Secret mounted only
   into the reporter. It is never printed or written elsewhere.
3. Add `{"context": "tekton-ci/maven", "appID": APP_ID}` to the project
   manifest's `merge.required` and the same check, with that `integration_id`,
   to the repository ruleset.

### Stage 3 implementation plan

1. `runtime/k8s/components/tekton-ci-reporter` (Go): App JWT, installation
   token, bounded poller, PipelineRun creation from the catalog, check-run
   create and complete, idempotent on restart. Unit tests with a GitHub
   fixture like `mergegate/github_fixture_test.go`.
2. Installer: `--tekton-ci-reporter` with the App ID and repository, the
   credential command above, the Role and NetworkPolicy (egress to
   `api.github.com` and the API server only).
3. Validation: a pull request on the fork gets `tekton-ci/maven` from the App,
   and the merge gate's collector reports it as satisfied.

## Validation

```bash
python3 -m unittest discover -s tools -p 'test_tekton_ci*.py' -v
```

The tests validate the lock, configuration and pins; refuse corrupt,
oversized or redirected release inputs and foreign ownership; check
server-side apply without forced conflicts and the admission retry bound;
render the Tekton YAML and check its references, security contexts, network
policy and parameter handling; run the clone, Maven and summary scripts
locally against unsafe inputs and synthetic reports; and check PipelineRun
rendering and the run tool's bounds.

Disposable cluster run, 2026-11-27 (kind 0.33, podman, Tekton v1.15.5):

- `./install.sh local --tekton-ci` on a fresh maintenance installation:
  installed, admitted on the first dry run, ready; four further applies
  (after desired-state changes) reconciled without conflicts, and
  `./install.sh status --tekton-ci` reported ready.
- All pods (checkout, build-test with sidecars, dependencies, npm, affinity
  assistant) were admitted under restricted Pod Security.
- Network probes and the egress gate as described
  [above](#security-boundaries-and-network-exposure); the gate passed after 3
  probes in each run.
- The catalog runs in the [module catalog](#module-catalog) table.
- `go test ./internal/tektontasks/` with `AI_SDLC_TEKTON_API` pointing at a
  `kubectl proxy` ran `maven-build-test` through the Go adapter.

The installer does not prune objects removed from the desired state; this
first version has no earlier one to migrate from.
