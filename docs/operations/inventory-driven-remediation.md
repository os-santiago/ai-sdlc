# Inventory-driven remediation (simulated Lightwell feed, Ortelius, AI-SDLC intake)

Status: **demo integration; the Lightwell side is simulated.** AI-SDLC has no
access to the Lightwell (Red Hat/IBM) API or its export format. A small
simulated advisory service stands in for it and serves standard artifacts only
(CSAF 2.0 VEX, a ROLIE feed, OSV 1.6). Say so when you present the demo.

The Ortelius client follows the Ortelius v12 source (`ortelius/ortelius` at
`5df74bad`, 2026-12-16: `graphql/modules/*/type.go`, `model/api.go`,
`restapi/router.go`). It also follows the behaviour observed on a demo install
of v12.0.556, which is listed [below](#ortelius-behaviours-this-integration-relies-on).
The tools themselves are tested against an in-process fake that models those
behaviours. They have not run against that install yet.

The chain answers one question with standard artifacts: *a vendor published
an advisory; is the affected version running in production, and who owns
it?* Only the components that answer yes enter the
[vulnerability intake](../architecture/vulnerability-intake.md), and from
there the autonomous flow.

```mermaid
flowchart LR
  LW["Lightwell advisory feed<br/>(SIMULATED)<br/>CSAF 2.0 VEX + ROLIE, OSV 1.6"]
  OR["Ortelius<br/>releases + CycloneDX SBOMs,<br/>endpoints + environments,<br/>OSV matching"]
  TR["remediation trigger<br/>(deterministic CronJob)"]
  MAP[["reviewed mapping<br/>release → repository,<br/>module, project manifest"]]
  IN["vulnerability intake<br/>(--provider lightwell)"]
  GH["GitHub issue<br/>(de-duplicated)"]
  FA["AI-SDLC factory<br/>PR → verify → review → merge"]
  PR["production<br/>(delivery controller)"]

  LW -- "1 poll feed (bearer token)" --> TR
  TR -- "2 GraphQL: endpoints,<br/>releases, vulnerabilities" --> OR
  MAP -. "3 owner" .-> TR
  TR -- "4 exposed + mapped + fix exists:<br/>the evaluated CSAF snapshot (--report)" --> IN
  IN --> GH --> FA --> PR
  PR -- "5 new SBOM: POST /releases,<br/>deployment: POST /sync" --> OR
  OR -. "6 next run: no exposure<br/>(lifecycle: remediated)" .-> TR
```

Step 5 is built separately (epic "Delivery: SBOM per delivered image and
inventory publication"). Every delivered image already carries its SBOM in
the delivery registry, in each registry mode
([The delivered SBOM](#the-delivered-sbom)). Until the controller publishes
it, publish production's current SBOM with
[`tools/inventory_publish.py`](#publish-what-production-runs).

## Install the demo stack as code

One command recreates the stack the demo uses (the simulated feed, Ortelius,
the trigger and the data) on a fresh cluster. Everything comes from this
repository; nothing is edited by hand. TPA/Trustify as the inventory is the
next stage ([#1574](https://github.com/os-santiago/ai-sdlc/issues/1574)).

```bash
# Plan (read-only; --output writes every rendered manifest for review):
deploy/inventory-remediation/install.sh plan --platform openshift \
  --intake-login <actorLogin of ai-sdlc-github-client> --output /tmp/inventory-remediation
# Apply (idempotent; re-run it until the initial OSV load has finished):
deploy/inventory-remediation/install.sh apply --platform openshift \
  --intake-login <actorLogin of ai-sdlc-github-client> --osv-wait-minutes 60 --seed my-seed.json
deploy/inventory-remediation/install.sh status --platform openshift
deploy/inventory-remediation/install.sh uninstall --platform openshift
```

**Prerequisites.**

- A cluster where AI-SDLC is installed: the trigger runs in `ai-sdlc-runtime`
  next to the installer-managed `ai-sdlc-github-client` (and, for `create`,
  `ai-sdlc-publication-client`) Secrets. The installer only checks that they
  exist.
- Rights to create namespaces, Secrets, workloads and NetworkPolicies, and a
  default StorageClass (ArangoDB claims 20 Gi).
- The cluster's service and pod networks, so the OSV loader cannot reach
  them. On OpenShift they are read from `network.config.openshift.io/cluster`;
  if that read is forbidden or incomplete, the run stops until you pass them
  with `--cluster-network` (repeatable). On Kubernetes `--cluster-network`
  is required. Add any other network with `--exclude-cidr`.
- Egress from the cluster to `www.googleapis.com` on 443 for the OSV data.
- For the feed: on OpenShift, an ingress certificate that the trigger's Python
  image trusts (a publicly trusted default certificate). On Kubernetes, there
  is no Route: front Service `lightwell-sim/lightwell-sim` (port 8080) with an
  Ingress or Gateway of your own that has such a certificate. Pass its origin
  as `--feed-origin`, and its controller namespace as `--ingress-namespace`.
- `python3` and the repository installer's pinned tools. The wrapper runs
  `./install.sh tools`, which downloads kubectl 1.35.8 and verifies it.

**What `apply` does, in order:**

| Component | Effect |
| --- | --- |
| `lightwell-sim` | `deploy/inventory-remediation/lightwell-sim/<platform>`, which wraps the example. `LIGHTWELL_SIM_PUBLIC_URL` is set to the origin. On OpenShift that is the host of an existing Route `lightwell-sim`; for a new Route it is `https://lightwell-sim-lightwell-sim.<ingress domain>`, from `ingresses.config.openshift.io/cluster`, and the run stops if the admitted Route has another host. One bearer token is generated for `lightwell-sim-token` and for the trigger's `remediation-trigger-lightwell`. Both Secrets carry the same non-secret label `ai-sdlc.io/lightwell-token-generation`. The pair is kept only when both exist with the same generation; otherwise both are written again. `--rotate-token` needs both components. |
| `ortelius` | Creates the namespace, then generates the four Secrets when they are absent: `arangodb`, `token-encryption`, `ortelius-admin-bootstrap` and `ortelius-admin`. Once Ortelius is initialized (the ArangoDB claim, StatefulSet or rotation Job exists), a missing Secret stops the run: new values would not match the database or the rotated admin account. Restore the Secret, or start over: `uninstall`, then delete the retained data by hand (see Uninstall). Then it applies `deploy/inventory-remediation/ortelius/base` with the platform component (each Job is applied on its own after the rest; a Job left by an earlier revision cannot take a changed pod template: the run stops and names that Job to delete, keeping the Secrets and the ArangoDB claim) and waits for ArangoDB, the API and the frontend. Two Jobs follow: `ortelius-db-init` writes the lazy CVE edge marker and marks the OSV ecosystems that are irrelevant and huge, so Maven loads in about 25 minutes instead of many hours; `ortelius-db-init` reads its connection, root password included, from the `arangosh.conf` key of Secret `arangodb`, mounted as a file, so the password never enters a process argv. `ortelius-admin-rotate` rotates the admin password away from the bootstrap value. It refuses equal values, and succeeds only once the final password logs in and the bootstrap password gets the explicit invalid-login response (HTTP 401). Any other answer (429, 5xx) fails the Job, which retries. Then the installer restarts the API once (annotation `ai-sdlc.io/bootstrap-log-purged`), because the backend prints the bootstrap password to its log on first start and has no option to stop that. Until the restart, that pod log holds a password that is already revoked. A log collector may keep the line, still revoked. Then the initial OSV load Job runs. The incremental CronJob is added only after that Job completes (`--osv-wait-minutes` polls the Job's `Failed` and `Complete` conditions in one read, bounded by the time left: a failed Job stops the run at once with recovery steps, no read starts after the deadline, and a Job still running then, or seen complete only after it, is left for a later `apply`), so two loaders never write at once. |
| `trigger` | When `--ortelius-url` names the in-cluster Service (`ortelius.ortelius`, `.svc` or `.svc.<--cluster-domain>`, default `cluster.local`, in any case, with or without a trailing dot), a `--trigger-namespace` that NetworkPolicy `api-ingress` does not admit stops the run before any write. On OpenShift without `lightwell-sim` in the same run, Route `lightwell-sim` must exist; its host is the feed origin, and a different `--feed-origin` stops the run. Applies the code and configuration ConfigMaps server-side, with the same field manager as `create-configmaps.sh`. The configuration holds `--trigger-mapping` (the example by default), its policy and its project manifests. Then the CronJob goes in through the [overlays and components](#remediation-trigger), with `--trigger-mode plan|dry-run|create`, `--enable-schedule` (otherwise it stays suspended) and `--ortelius-login`. |
| `seed` | Publishes each release of the `--seed` file ([example](../../deploy/inventory-remediation/seed.example.json): name, version, commit, image digest, repository, endpoint, environment, and the SBOM path). The SBOM is generated and normalized as in [Publish what production runs](#publish-what-production-runs). Publication goes through a temporary `kubectl port-forward` to the API, with `tools/inventory_publish.py`. That tool checks for the release first, so a repeated seed changes nothing. |

**Pins.** [`versions.lock.json`](../../deploy/inventory-remediation/versions.lock.json)
lists every image by digest and the Ortelius chart by version, URL and
SHA-256. A test fails on any image a manifest uses that is not in the lock.
The Ortelius manifests are committed:
`tools/inventory_remediation_render.py` renders the verified chart with
[`values.yaml`](../../deploy/inventory-remediation/ortelius/values.yaml) and
post-processes the result. Its docstring lists each change and the reason
for it. CI re-renders and fails when the committed files differ, so a
reviewer and a GitOps tool see exactly what runs.

**Ownership.** Before any write, every run renders everything and checks
each object it would write, Secrets included. If one exists without the
label `ai-sdlc.io/installed-by=inventory-remediation`, the run stops and
names it. The installer never adopts a hand-made install. Missing namespaces
are created with `kubectl create`, so an existing one is never taken over.

**Credentials.** Generated values reach the API server on stdin, through
`kubectl create`/`replace`. They are never sent with `kubectl apply`, which
would copy them into an annotation. They never appear in argv, output or a
file. When a Secret write fails, kubectl's output is not shown, because it
may echo the submitted document. GitHub credentials are referenced by name
only. `status` reads no Secret.

**Uninstall** deletes only objects that carry the installer's label and the
component's label: the trigger's objects in `ai-sdlc-runtime`, and the
objects in `ortelius` and `lightwell-sim`. Namespaces are retained, with
anything else in them. Uninstall never deletes a PersistentVolumeClaim,
whatever flags are given: the ArangoDB claim `arangodata-arangodb-0`, and
the four Ortelius Secrets it depends on (label
`ai-sdlc.io/retain-with-data`), are always retained. A later `apply` reuses
them. Like any StatefulSet `volumeClaimTemplate`, ArangoDB mounts whatever
claim of that name exists, as it is, so a retained claim is reused. Uninstall
prints the commands that delete the data. The installer never runs them. To
start over with empty data, check the claim first, then run them yourself:

```bash
kubectl -n ortelius get pvc arangodata-arangodb-0 -o yaml
kubectl -n ortelius delete pvc arangodata-arangodb-0
kubectl -n ortelius delete secret -l ai-sdlc.io/installed-by=inventory-remediation,ai-sdlc.io/retain-with-data=true
```

Installer-driven, opt-in data deletion is not part of this release.

**Platforms.** OpenShift: no fixed identity, because restricted-v2 assigns it;
DNS goes to `openshift-dns` on 5353. On both platforms, the OSV loader's
egress exceptions gain the cluster's service and pod networks when they lie
outside the private ranges. Kubernetes: the Ortelius, ArangoDB and Python
images declare a root user, so the platform component sets the non-root
identity 65532 and sends DNS to kube-dns.

**Not verified yet.** The installer, renderings and Jobs are tested offline
(below). They reproduce the stack of the 2026-12-20 OpenShift demo, which
was assembled by hand, but no live run of this installer is recorded yet.
The kubernetes platform (fixed UID 65532 for ArangoDB and Ortelius) has not
run on a cluster. The OSV skip list and the run budget come from the
observed load of 2026-12-20.

## Components

| Path | Role |
| --- | --- |
| [`examples/integrations/lightwell-sim/`](../../examples/integrations/lightwell-sim/) | The SIMULATED Lightwell advisory service. One stdlib-only Python file, the advisory catalog, a Containerfile, and Kubernetes/OpenShift manifests (Deployment, Service, Route, NetworkPolicy, Namespace, kustomization). |
| [`tools/remediation_trigger.py`](../../tools/remediation_trigger.py) | The trigger. It polls the feed, queries Ortelius, applies the reviewed mapping, decides, runs the intake, and writes a JSON decision log. Standard library and the intake's own modules only. |
| [`tools/inventory_publish.py`](../../tools/inventory_publish.py) | Publishes a delivered version, its CycloneDX SBOM and its deployment to Ortelius. |
| [`tools/ortelius_client.py`](../../tools/ortelius_client.py) | A bounded Ortelius v12 client: best-effort cookie login, `releases/exists`, `releases`, `sync`, GraphQL. |
| [`examples/integrations/remediation-trigger/`](../../examples/integrations/remediation-trigger/) | The example mapping, the intake policy, the CronJob and NetworkPolicy, and a ConfigMap script. |
| [`deploy/inventory-remediation/`](../../deploy/inventory-remediation/) | The demo stack as code: `install.sh`, the version lock, the trigger overlays and components, the lightwell-sim platform overlays, the rendered Ortelius manifests with their Jobs, and the seed example. The implementation is [`tools/inventory_remediation_install.py`](../../tools/inventory_remediation_install.py). |

## The demo advisory

The catalog entry `LW-2026-0001` is simulated. It restates a **real** public
advisory, which the catalog cites as `upstream`:

| | |
| --- | --- |
| Upstream | [GHSA-ccrj-gw8r-854m](https://github.com/advisories/GHSA-ccrj-gw8r-854m), CVE-2026-118259. GitHub-reviewed 2026-10-28; also in [OSV](https://osv.dev/vulnerability/GHSA-ccrj-gw8r-854m). |
| Summary | OpenTelemetry Java: quadratic CPU consumption in W3C `tracestate` parsing (denial of service), CWE-1333. |
| Package | `pkg:maven/io.opentelemetry/opentelemetry-api`, affected `<= 1.66.0`, fixed in **1.67.0**. |
| Severity | CVSS 3.1 `AV:N/AC:L/PR:N/UI:N/S:U/C:N/I:N/A:L` = 5.3, **medium**. |
| Simulated statuses | `known_affected`: 1.57.0; `fixed`: 1.67.0. Remediation `vendor_fix` "Upgrade to 1.67.0." |

The `known_affected` version is the one production runs: `otel-example-quarkus`
does not declare `opentelemetry-api`, and its `quarkus-bom` 3.33.5 import
resolves it to 1.57.0. It must match exactly. The intake covers a BOM-managed
finding only when the BOM manages the stated version: "quarkus-bom manages
1.57.0, not the installed 1.62.0" keeps the finding on the per-package path,
and then no advised override is armed. 1.57.0 lies inside the upstream range
(`<= 1.66.0`), and the CSAF document stays valid against the official schema.

Because the advisory is real and in OSV, Ortelius matches it natively on any
SBOM that contains an affected `opentelemetry-api`, 1.57.0 included. Ortelius
cannot ingest a custom advisory, so a Lightwell-only id would never show up
there.

The advisory is **medium**, and no 3.x release of `quarkus-bom` manages
1.67.0. The fix is therefore an advised override: the intake imports
`io.opentelemetry:opentelemetry-bom` 1.67.0 ahead of `quarkus-bom` in the root
`pom.xml` (see
[advised dependency overrides](../architecture/vulnerability-intake.md#advised-dependency-overrides)).
The example policy
[`remediation-trigger/lightwell-policy.json`](../../examples/integrations/remediation-trigger/lightwell-policy.json)
enables it, for `lightwell/csaf-vex` only:

- `platformUpgrade.enabled`, which the override analysis needs;
- `advisedOverride` with `minSeverity: medium`;
- `dependencyTrigger` at `medium`. The default for both is `high`.

The project contract
[`otel-example-quarkus.project.json`](../../examples/otel-example-quarkus.project.json)
lets the factory deliver that change. It lists `pom.xml` in
`dependencies.keyGlobs` and not in `harnessGlobs`, so a key file may carry the
override, and it publishes `pom.xml`. Its delivery module also selects a merge
that changes `pom.xml`. With these three files, the intake files one issue,
`fix(deps): import opentelemetry-bom 1.67.0 ahead of quarkus-bom`, **unarmed**.

The override is not deliverable on this repository. `quarkus-bom` manages
`io.quarkus:quarkus-opentelemetry`, which uses OpenTelemetry internals that
changed in 1.67.0. In the live run of 2026-12-20 the armed override was
generated twice, and both verifications failed with `Failed to start quarkus`
(`NoSuchMethodError` on `ExporterBuilderUtil.validateEndpoint(String)`). The
intake now refuses to arm an override while a platform BOM manages an artifact
built against the family, unless `advisedOverride.compatible` records that
platform release and family version as known compatible (see
[platform compatibility](../architecture/vulnerability-intake.md#advised-dependency-overrides)).
The refusal is in the plan warnings, the `overrides` entry of the trigger's
decision log, and the issue body.

## Simulated Lightwell service

| Route | Token | Content |
| --- | --- | --- |
| `GET /.well-known/csaf/provider-metadata.json` | no | CSAF 2.0 provider metadata (role `csaf_publisher`) pointing at the ROLIE feed |
| `GET /csaf/v2/vex/feed.json` | yes | ROLIE feed: one entry per advisory, `content.src` = the CSAF document, plus a `hash` link |
| `GET /csaf/v2/advisories/<id>.json` | yes | CSAF 2.0 VEX (`csaf_vex`) document; the file name follows CSAF 5.1 (`lw-2026-0001.json`); ids match case-insensitively |
| `GET /csaf/v2/advisories/<id>.json.sha256` | yes | `<sha256>  <file name>` |
| `GET /osv/v1/vulns/<id>` | yes | The same advisory as an OSV 1.6.0 record (aliases: the GHSA and CVE) |
| `GET /healthz` | no | `ok` |

- **Documents.** All of them are built once at startup from the catalog, so
  identical input gives identical bytes.
- **SIMULATED labels.** Every CSAF document says `SIMULATED` in its title,
  publisher, distribution text and a `legal_disclaimer` note. The OSV record
  says it in its summary and `database_specific.simulated`.
- **Validation.** The tests validate the documents against the official
  OASIS CSAF 2.0 and provider-metadata schemas (with the FIRST CVSS schemas),
  and the OSV record against OSV 1.6.0.
- **Token.** Bearer token from a mounted file, compared in constant time and
  re-read when the file changes, so a rotated Secret applies without a
  restart. Without a readable token file, the server refuses to start.
- **Access log.** It records the request line and status only, never headers.
- **Methods.** Other methods get 405. The server writes nothing and needs no
  egress.

**Catalog** (`ai-sdlc.lightwell-sim-catalog/v1`,
[`catalog.json`](../../examples/integrations/lightwell-sim/catalog.json)):

- It must declare `"simulated": true`.
- Each advisory needs:
  - an id `LW-YYYY-NNNN`
  - the real `upstream` GHSA and CVE, with an https URL and publication date
  - a CWE
  - a CVSS 3.1 vector, score and matching rating
  - one Maven base purl
  - the `knownAffected` and `fixed` versions
  - the OSV `affectedRange`
  - a `vendor_fix` remediation
- An invalid catalog stops the server.
- Optional `products` (parent products with Maven purls) add CSAF
  `default_component_of` relationships. The intake uses a parent product's
  artifactId to locate `<module>/pom.xml`.

**Deploy.** Use the [as-code install](#install-the-demo-stack-as-code)
(`deploy/inventory-remediation/install.sh apply --components lightwell-sim ...`):
it derives the public origin, generates the token in the cluster and needs no
edit. The manual steps below show what it does, for reference:

```bash
NS=lightwell-sim
oc apply -f examples/integrations/lightwell-sim/deploy/namespace.yaml
examples/integrations/lightwell-sim/deploy/create-token-secret.sh "$NS" ~/.config/ai-sdlc/lightwell-sim.token
# Set LIGHTWELL_SIM_PUBLIC_URL in deploy/deployment.yaml to the Route origin, for example
# https://lightwell-sim-lightwell-sim.apps.<cluster-domain>, then:
oc apply -k examples/integrations/lightwell-sim
oc -n "$NS" get route lightwell-sim -o jsonpath='{.spec.host}'
```

- **Token file.** The script fills a missing token file with a random token
  (mode 0600) and never prints it. Pass the same file to the intake and the
  trigger as `--lightwell-token-file`.
- **Image.** The manifests run the code and the catalog from ConfigMaps on
  the pinned `gcr.io/distroless/python3-debian12:nonroot` base, so no image
  build or registry is needed. The [Containerfile](../../examples/integrations/lightwell-sim/Containerfile)
  builds the same thing as a single image.
- **Pod.** Restricted Pod Security: non-root (OpenShift assigns the UID),
  read-only root filesystem, no capabilities, no service account token.
- **TLS.** The Route terminates TLS at the edge and refuses plain HTTP.
- **Network.** The NetworkPolicy admits only the OpenShift router and allows
  no egress.

**Local run:**

```bash
python3 examples/integrations/lightwell-sim/lightwell_sim.py --catalog examples/integrations/lightwell-sim/catalog.json \
  --token-file TOKEN_FILE --public-url https://lightwell.test --listen 127.0.0.1:8080
```

## Publish what production runs

Ortelius only knows what is published to it. Until the delivery controller
publishes every delivered image, an operator publishes the current production
version once. Generate the SBOM from the delivered image (CycloneDX 1.5, so
that every component carries a purl), then publish it:

### The delivered SBOM

Each delivered image already has its SBOM in the delivery registry. The
image pipeline's `normalize` step corrected its coordinates, and its subject
is the image digest ([Delivery SBOM](tekton-ci.md#delivery-sbom)). The image
run's `sbom` result names the referrer, and `sbom-sha256` names the
document. Publishing that document sends Ortelius the exact inventory that
was delivered, so prefer it over a new scan. The controller does not publish
it yet; an operator fetches it and runs the same `inventory_publish.py`
command as below with `--sbom sbom.cdx.json`. Fetching depends on the
delivery registry mode:

| Mode | Where the SBOM is | Fetch it |
| --- | --- | --- |
| `zot` (default) | an OCI 1.1 referrer of the image; zot answers the referrers API | from inside the cluster, or after `kubectl -n ai-sdlc-delivery port-forward svc/registry 5000:5000`: `oras pull --plain-http -o . 127.0.0.1:5000/<module>@sha256:<referrer digest>` |
| `internal` (OpenShift) | the same referrer; the integrated registry has no referrers API, so the attach step indexes it under the tag `<module>:sha256-<image hex>` with the image's platform ([details](tekton-ci.md#sbom-on-the-openshift-integrated-registry)) | through the registry's default route, logged in with `oc whoami -t` on standard input: `oras pull -o . <route>/<namespace>/<module>@sha256:<referrer digest>` ([commands](tekton-ci.md#delivery-sbom)) |
| `external` | the same referrer, through the registry's referrers API or oras's tag scheme | with the operator's own pull credential: `oras pull -o . <registry>/<module>@sha256:<referrer digest>` |

The referrer digest comes from the `sbom` result. Without it, run `oras
discover --artifact-type application/vnd.cyclonedx+json
<registry>/<module>@sha256:<image digest>`, which lists the same digest in
every mode. Before publishing, check that `sha256sum sbom.cdx.json` equals
the `sbom-sha256` result. A delivery that stopped as `image-push-failed`
before the fix for #1583 has no SBOM, and its image never reached
production: publish nothing for it
([re-deliver it](tekton-ci.md#re-deliver-a-merge-stopped-at-image-push-failed)).
For an image delivered before #1534, generate the SBOM as shown below.

### Generate and publish

The Ortelius API has no Route (see [Security](#security)). From a workstation,
reach it through `kubectl -n ortelius port-forward svc/ortelius 3000:8080`.
The client accepts plain `http://` only for loopback and in-cluster Service
names.

syft guesses the groupId of a jar without `pom.properties` (every
OpenTelemetry and gRPC jar), and Ortelius matches on purl, so correct the
coordinates from the Quarkus fast-jar file names with the same program the
Tekton `normalize` step runs
([Maven coordinates](tekton-ci.md#maven-coordinates)). It refuses a document
that is not complete JSON and writes nothing then. The commands are chained
with `&&` after removing any earlier output, so a failed scan or a refusal
stops the run: the publisher never sends an SBOM left over from another image
with this image's digest. The publisher also binds the SBOM to the image: the
pinned syft (v1.58.0) writes the digest of the scanned reference as the
subject (`metadata.component.version`; verified on a registry image scanned
by index digest and by platform manifest digest), and a subject that is a
`sha256:` digest other than `--image-digest` is refused before any request.
A subject without a digest (a directory scan) is accepted, except with
`--replace-sbom`:

```bash
rm -f sbom.raw.json sbom.cdx.json &&
SYFT_JAVA_USE_NETWORK=false SYFT_CHECK_FOR_APP_UPDATE=false \
  syft registry.example/ns/otel-example-quarkus@sha256:<digest> -o cyclonedx-json@1.5=sbom.raw.json &&
python3 -I tools/sbom_quarkus_coordinates.py sbom.raw.json sbom.cdx.json &&
python3 tools/inventory_publish.py --ortelius-url http://127.0.0.1:3000 \
  --ortelius-user publisher --ortelius-password-file ~/.config/ai-sdlc/ortelius.password \
  --sbom sbom.cdx.json --name os-santiago/otel-example-quarkus --version 1.0.3 \
  --commit <40-hex merge sha> --image-digest sha256:<digest> --repository os-santiago/otel-example-quarkus \
  --endpoint ai-sdlc-kind/otel-prod --environment production [--dry-run]
```

- **Calls.**
  1. `GET /api/v1/releases/exists?contentsha=<image digest>`. A 200
     `{"exists": true}` means the release is already published, so the POST
     is skipped: re-posting an identical release wipes its SBOM and CVE links.
     Only that answer and a 404 `{"exists": false}` count, with `exists` the
     sole field. Any other status or body stops the run before any write,
     with exit code 1. Examples: a 207, a 200 with a `null` body, a 404 that
     also carries an `error` field or a duplicate `exists` key, or a body
     shorter than its `Content-Length`.
  2. `POST /api/v1/releases` only on that 404. It carries the release with the
     inline SBOM; `org` is the part of `--name` before the slash;
     `projecttype: docker`, `gitcommit`, `dockersha`, `giturl`.
  3. `POST /api/v1/sync`: endpoint `<cluster>/<namespace>`,
     `endpoint_type: cluster`, environment. The release entry repeats
     `projecttype`, `gitcommit` and `dockersha`. Without them Ortelius silently
     creates a second, SBOM-less copy of the release.
- **Responses.** Every Ortelius answer the client decodes passes the same
  checks first. Those are an accepted status (or the lookup's 404), the
  size bound, and a length equal to the declared `Content-Length`. A
  `Content-Length` that is present must be exactly one header (repeated
  headers are refused even when identical) holding ASCII decimal digits after
  trimming spaces and tabs; leading zeros are allowed, while empty, blank,
  signed or hexadecimal values are refused. The lookup also refuses a missing
  `Content-Length`: Ortelius v12 sends both lookup answers through Fiber's
  `c.JSON` on fasthttp, which writes a sized, unchunked body
  (`restapi/modules/releases/handlers.go` `CheckReleaseExists`), so an
  answer without one did not come from it. The body
  must also be strict JSON: no duplicate object key (the last one would win
  silently), no `NaN`/`Infinity` or number overflowing to infinity, and no
  trailing data. The stored SBOM content read for `--replace-sbom` is decoded
  the same way.
- **Checks.** Inputs are checked before any request: CycloneDX 1.4–1.6, at
  least one purl, a 40-hex commit, a `sha256:` digest. `--dry-run` sends
  nothing.
- **Ingest before sync.** The sync is sent only after the release ingest
  answers `success: true` and, when it carries an `errors` counter, that
  counter is the integer `0`. Any other answer stops the run before the sync,
  so a deployment is never recorded without its SBOM. That includes
  `success: false`, a missing or non-boolean `success`, an `errors` counter
  that is a bool, float or string, and a non-object or non-JSON body.
- **Exit codes.** It exits 2 on invalid input (nothing sent) and 1 when
  Ortelius reports an error. That includes a sync answered with 207 and a
  per-release error. `--replace-sbom` exits 3 when it refuses (nothing
  written).
- **Releases published before the correction.** The existence check is by
  image digest. A release whose SBOM was published with syft's guessed
  coordinates keeps that SBOM: publishing the corrected file for the same
  digest skips the ingest (the output says so) and changes nothing that
  Ortelius matches. Replace it in place with `--replace-sbom` (below). Until
  then, treat a no-exposure answer for that release as unverified for jars
  without `pom.properties`.

After a successful delivery, publish the new version and sync it to the same
endpoint. Ortelius marks the old version's lifecycle record
superseded/remediated (`dashboardMTTR`), and the trigger's next run finds no
exposure.

### Replace the SBOM of a published release

Ortelius v12 handles a re-posted release by its SBOM's SHA-256 (over the raw
`sbom.content` bytes): a **different** SBOM replaces the release's SBOM link
and rebuilds its CVE links (`restapi/modules/releases/handlers.go`, steps
3–6), while the **identical** SBOM deletes them. `--replace-sbom` therefore
reads before it writes, and posts only when every check passes:

1. `GET /api/v1/releases/exists?contentsha=<image digest>` answers 200
   `{"exists": true}`.
2. `release(name, version) { name version git_commit docker_sha sbom { contentsha content } }`
   returns exactly that `name` and `version`, with `docker_sha` equal to
   `--image-digest`, `git_commit` equal to `--commit`, and a stored SBOM
   whose content is a CycloneDX document with a component list.
3. The new SBOM's subject is exactly `--image-digest`.
4. The new SBOM differs from the stored one: its ingest SHA-256 differs from
   `contentsha`, and its document differs once `serialNumber` and
   `metadata.timestamp` (which change on every syft run) are set aside.

A missing release (publish it without `--replace-sbom`), another digest or
commit, an identical SBOM, or a stored release without an SBOM is refused
with exit code 3; a stored commit or digest that is null counts as another
release. A failed or malformed read exits 1. That covers:
- an answer for another name or version;
- a missing `name`, `version`, `git_commit`, `docker_sha` or `sbom` field;
- a non-string identity field;
- stored content that is not a CycloneDX document with a component list
  (`{}` included);
- a stored SBOM whose answer exceeds the 128 MiB bound of this read (a
  publishable SBOM is at most 32 MiB; the JSON string escaping grows it).

Both stop before the POST, so nothing is written. The replacement sends no
sync, since the deployment is already recorded, so `--endpoint` is refused.

After the POST, the tool reads the release back with the same checks and exits
1 unless it still names this release, digest and commit and its stored
`contentsha` is the new one; the output's `replace` block then names the
previous and the new SBOM SHA-256 with `verified: true`. Ortelius v12 has no
conditional write, so two replacements of the same release can both pass the
read, and the later post, now identical, wipes the SBOM. That cannot be
excluded from the client, only detected: run one replacement per release at a
time, and treat an exit 1 after the POST as a release to inspect.

Regenerate, correct and replace in one chain, so that a failed scan or a
refusal stops the run:

```bash
rm -f sbom.raw.json sbom.cdx.json &&
SYFT_JAVA_USE_NETWORK=false SYFT_CHECK_FOR_APP_UPDATE=false \
  syft registry.example/ns/otel-example-quarkus@sha256:<digest> -o cyclonedx-json@1.5=sbom.raw.json &&
python3 -I tools/sbom_quarkus_coordinates.py sbom.raw.json sbom.cdx.json &&
python3 tools/inventory_publish.py --ortelius-url http://127.0.0.1:3000 \
  --ortelius-user publisher --ortelius-password-file ~/.config/ai-sdlc/ortelius.password \
  --sbom sbom.cdx.json --name os-santiago/otel-example-quarkus --version 1.0.3 \
  --commit <40-hex merge sha> --image-digest sha256:<digest> --repository os-santiago/otel-example-quarkus \
  --replace-sbom [--dry-run]
```

Use the same `--name`, `--version`, `--commit` and `--image-digest` as the
original publication. Check the result with
`release(name, version) { vulnerabilities { cve_id full_purl } }` after the
CVE links are rebuilt.

## Remediation trigger

**Decision rules.** The trigger is a deterministic join; no model is involved.

1. **Advisories.** It reads the ROLIE feed with the bearer token. Every entry
   must point to an https:// document on the feed's own host, so the token
   goes nowhere else. Each document is parsed by the intake's own
   `parse_csaf_vex`. The advisory ids are its CVE and GHSA. Its packages are
   the `known_affected` Maven purls and versions, with their fixed versions.
2. **Exposure.** It logs in to Ortelius, which is best effort (see
   [Security](#security)). It then enumerates releases from two sources:
   - `syncedEndpoints`;
   - `affectedReleases` once per severity (`CRITICAL`, `HIGH`, `MEDIUM`,
     `LOW`), because it returns nothing without one.

   It reads each release with
   `release(name, version) { vulnerabilities { … } synced_endpoints { endpoint_name environment } git_url docker_sha … }`.
   A matching release synced to no endpoint is logged as `ignored` (not
   deployed). A release is **exposed** in either case:
   - one of its vulnerabilities carries an advisory id (`cve_id` or an alias)
     on the advisory's package;
   - its SBOM holds the advisory's package at a `known_affected` version.

   A release on the fixed version does not match.

   **Incomplete inventory fails the run.** A GraphQL answer without the
   requested field, a list or row of the wrong shape, a row without a release
   name and version, or an enumerated release that `release()` does not
   resolve stops the run with exit 1 and no intake. So does a `release()`
   answer for another name or version than the one requested. Every field
   the match and the scope read is checked in every row, including the last:
   each vulnerability needs a `cve_id` string; `aliases` and `fixed_in` must
   be lists of strings; `package`, `affected_version`, `full_purl` and
   `severity_rating` must be strings; a `full_purl` must be a valid package
   URL, checked against the whole purl-spec grammar (type; non-empty,
   percent-encoded namespace and name segments, with a namespace for Maven;
   optional non-empty version; `key=value` qualifiers with valid, unique keys;
   optional subpath). Namespace, name and subpath segments are checked after
   one percent-decoding, so `%2e%2e` counts as `..`: no segment may be empty,
   `.` or `..`, or contain `/` (`%2F`). When `full_purl` is null a
   non-null `package` must be one too, because it then stands in for
   `full_purl`, base and version;
   each synced endpoint needs an `endpoint_name` and an `environment` field.
   Nulls are accepted for every field except `cve_id` and `endpoint_name`.
   An endpoint with a null environment is out of scope. Deciding on part of the
   inventory could log `no-exposure` for a deployed release. Empty lists, and
   explicit `null` lists, are complete answers meaning "none".
3. **Scope.** Exposures in environments outside the mapping's `environments`
   (default `production`, `staging`) are logged as `ignored`.
4. **Ownership.** The release name must be listed in the reviewed mapping.
   Otherwise the decision is `refused`: the repository is never guessed from a
   name. If Ortelius records a git URL for the release that names another
   repository, or that is not a recognised GitHub repository URL, the decision
   is also `refused`. Only the canonical `owner/name` is logged (as
   `inventoryEvidence.repository`); the recorded URL is not, because an
   authenticated remote carries credentials in its userinfo.
5. **Severity and fix.** An advisory below the trigger's floor is skipped.
   The floor is the mapping's `minSeverity` or `--min-severity`, default
   `medium`. An advisory without a fixed version is skipped too. The intake
   then applies its own policy. Its `dependencyTrigger.minSeverity` defaults
   to `high`, so the demo policy sets it to `medium` for `lightwell/csaf-vex`:
   the real advisory is medium.
6. **De-duplication.** With a GitHub read credential, the trigger computes the
   advisory's findings the way the intake does: repository index,
   `parse_csaf_vex`, deterministic triage. It skips the repository when the
   intake account (`--intake-login`) already filed every one of them, open or
   closed. The intake checks the markers again itself. One exception
   applies: an open issue that the intake filed unarmed does not count, when
   an enabled policy path may arm its finding now (`vuln_issues.may_arm`). The
   intake then runs and
   [re-plans that issue in place](../architecture/vulnerability-intake.md#issue-creation)
   instead of skipping it. When that issue also carries findings the
   advisory does not hold (a Dependabot issue that grouped two packages), the
   intake [splits it](../architecture/vulnerability-intake.md#issue-creation)
   instead. The trigger applies the intake's own coverage rule
   (`vuln_issues.replan_scope`), and its `deduplication` note names the issue
   and says which of the two the intake may do.
7. **Handoff.** One intake run per advisory and mapped repository. The trigger
   reads each advisory document once and hands the intake that exact snapshot,
   written to a private temporary directory (mode 0700, file 0600):

   ```
   vulnerability_intake.py run --repository R --provider lightwell --report <advisory-snapshot> \
     --project-manifest P --policy POL --intake-login L --dry-run|--create
   ```

   The intake never fetches the advisory URL again, so a revision published
   between the trigger's decision and the handoff cannot change what is
   filed, and the feed token is not passed to the intake.

**Mapping** (`ai-sdlc.remediation-trigger-mapping/v1`,
[example](../../examples/integrations/remediation-trigger/mapping.json)):

- `environments`, `minSeverity` (the trigger's floor, default `medium`), and
  optionally `org` (the Ortelius org filter).
- A default `policy`.
- `components[]`, each with:
  - `release`: the Ortelius name `<org>/<component>`
  - `repository`
  - `module`
  - `projectManifest`
  - optionally `policy`
- Paths are relative to the mapping file.
- Every project manifest must be an `ai-sdlc.project/v1` contract whose
  `repository` equals the mapping's.
- A duplicated release, an invalid path or an invalid policy refuses the whole
  mapping.

**Modes:**

| Mode | Effect |
| --- | --- |
| `plan` (default) | Decide and log the intake command it would run; nothing runs. |
| `dry-run` | Run the intake with `--dry-run`. It reads only and records the planned issues. |
| `create` | Run the intake with `--create`. Requires `--intake-login` and `--issues-token-file`. The intake files new issues and re-plans unarmed ones it filed earlier. |

**Local run:**

```bash
python3 tools/remediation_trigger.py run \
  --feed-url https://lightwell-sim.apps.example/csaf/v2/vex/feed.json \
  --lightwell-token-file ~/.config/ai-sdlc/lightwell-sim.token \
  --ortelius-url http://127.0.0.1:3000 --ortelius-user remediation-trigger \
  --ortelius-password-file ~/.config/ai-sdlc/ortelius.password \
  --mapping examples/integrations/remediation-trigger/mapping.json --gh --intake-login "$(gh api user -q .login)" \
  --mode plan --decision-log /tmp/decisions.json
```

For a local run, copy `examples/otel-example-quarkus.project.json` next to
the mapping, or point `projectManifest` at it.

**Decision log** (`ai-sdlc.remediation-decision-log/v1`). The trigger writes
it to stdout, or to `--decision-log`. It prints one line per decision on
stderr. Below is an excerpt from the test fixture: four endpoints, one in
`dev`, and one unmapped release.

```json
{
 "mode": "plan", "simulatedAdvisorySource": true,
 "inventory": {"source": "ortelius", "authenticated": true, "environments": ["production", "staging"],
               "endpoints": 4, "endpointsInScope": 3},
 "advisories": [{
   "id": "LW-2026-0001", "ids": ["CVE-2026-118259", "GHSA-ccrj-gw8r-854m"], "severity": "medium",
   "packages": [{"name": "io.opentelemetry:opentelemetry-api", "affected": ["1.57.0"], "fixed": ["1.67.0"]}],
   "exposures": [
    {"release": "os-santiago/legacy-app", "version": "2.0.0", "endpoint": "ai-sdlc-kind/legacy-prod",
     "environment": "production", "matchedBy": "advisory id CVE-2026-118259"},
    {"release": "os-santiago/otel-example-quarkus", "version": "1.0.3", "endpoint": "ai-sdlc-kind/otel-prod",
     "environment": "production", "matchedBy": "advisory id CVE-2026-118259"}],
   "ignored": [{"release": "os-santiago/otel-example-quarkus", "endpoint": "ai-sdlc-kind/otel-dev",
                "reason": "environment dev is not in scope"}],
   "decisions": [
    {"decision": "refused", "reason": "release os-santiago/legacy-app is not in the reviewed mapping; the repository is never guessed from a release name"},
    {"decision": "would-run-intake", "repository": "os-santiago/otel-example-quarkus",
     "reason": "LW-2026-0001 (CVE-2026-118259, GHSA-ccrj-gw8r-854m, medium) is deployed in ai-sdlc-kind/otel-prod (production); fix: io.opentelemetry:opentelemetry-api 1.57.0 -> 1.67.0",
     "inventoryEvidence": {"os-santiago/otel-example-quarkus@1.0.3": {"git_commit": "ae00455c…", "docker_sha": "sha256:abab…",
                                                                      "repository": "os-santiago/otel-example-quarkus"}},
     "command": ["python3", "-B", ".../vulnerability_intake.py", "run", "--repository", "os-santiago/otel-example-quarkus",
                 "--provider", "lightwell", "--report", "<advisory-snapshot>", "…"]}]}],
 "summary": {"advisories": 1, "exposedAdvisories": 1, "decisions": {"refused": 1, "would-run-intake": 1}}
}
```

Other decisions are:

- `no-exposure`: nothing in scope carries the advisory. Ortelius's OSV data
  can lag, so the next run re-evaluates.
- `skip`: no fixed version, or already filed (`#N (state)`).
- `intake-ran`: the intake exited 0. The log records its planned issues and,
  in `create`, the created issue numbers.
- `intake-failed` and `error`: the trigger exits 1.
- An incomplete inventory writes no decision log: the trigger exits 1 with
  `incomplete inventory: …` on stderr and runs no intake.

**CronJob** ([example](../../examples/integrations/remediation-trigger/cronjob.yaml)):

- **Schedule.** Every 5 minutes, `concurrencyPolicy: Forbid`. It is created
  **suspended** and in `--mode plan`.
- **Image and pod.** The intake's pinned Python image, read-only root
  filesystem, no service account token. The code comes from a ConfigMap of
  the reviewed tools, created by
  [`create-configmaps.sh`](../../examples/integrations/remediation-trigger/create-configmaps.sh),
  which also creates the configuration ConfigMap (mapping, policy, project
  manifests).
- **Credentials.** The Lightwell token and the Ortelius password come from
  two Secrets, each created from a file (commands in the manifest header).
  The GitHub credentials are the installer-managed `credential.json` Secrets,
  mounted by reference, so nobody reads or copies them. `ai-sdlc-github-client`
  is for reads. `ai-sdlc-publication-client` is for `create`; its volume and
  mount stay commented out until you switch to `create`, so plan and dry-run
  never mount an issues credential. Both Secrets exist in `ai-sdlc-runtime`
  only, so the example runs there. Each document is scoped to the installation's
  repository, so the mapping may list only that repository. `--intake-login`
  must be the document's account (`actorLogin`). The trigger refuses either
  mismatch before its first request, and builds its GitHub client from the
  credential it validated, without reading the file again. A Secret made
  from plain token files still works, for another namespace or repository.
- **ConfigMaps.** The script applies them server-side (`kubectl apply
  --server-side --field-manager=ai-sdlc-remediation-trigger`). The code
  ConfigMap, about 360 KB, is larger than the 262,144-byte
  `last-applied-configuration` annotation of a client-side apply. A field
  that another manager owns, for example from an earlier client-side apply
  or a manual edit, makes the apply fail with a conflict. To take those keys
  over, run `create-configmaps.sh --take-over NS`. This explicit opt-in adds
  `--force-conflicts`, so review what the other manager set first.
- **Network.** The NetworkPolicy allows only DNS, port 443 (the feed Route and
  GitHub), and the Ortelius API Service (`http://ortelius.ortelius.svc:8080`) in the `ortelius` namespace.

Review a decision log (`kubectl logs`) before switching to `dry-run`, then to
`create`.

**Overlays and components** ([`deploy/inventory-remediation/trigger/`](../../deploy/inventory-remediation/trigger/)).
The example is also a Kustomize base, so no install edits it by hand:

| Path | Effect |
| --- | --- |
| `base` | The example, with the per-install values (`feed-url`, `intake-login`, `ortelius-url`, `mode`, `ortelius-user`) read from the `remediation-trigger-params` ConfigMap and expanded into the arguments (`$(FEED_URL)`). No Ortelius login: it is not a security boundary, and the demo install has no dedicated user. |
| `kubernetes` | kind and vanilla Kubernetes: the base as is (fixed non-root identity 65532, DNS on 53/5353). |
| `openshift` | No `runAsUser`, `runAsGroup` or `fsGroup` (restricted-v2 assigns them), and DNS egress to the `dns-default` pods in `openshift-dns` on 5353. |
| `components/ortelius-login` | Adds `--ortelius-user`/`--ortelius-password-file` and mounts Secret `remediation-trigger-ortelius`. |
| `components/dry-run-mode` | `--mode dry-run`. |
| `components/create-mode` | `--mode create`, plus `--issues-token-file` and the `ai-sdlc-publication-client` mount. Plan and dry-run never mount it. |

Every patch that removes or replaces an indexed argument, volume or egress
rule tests the whole entry first (JSON patch `test`), so a change of the
example breaks the build instead of patching the wrong entry. Each mode
component also creates the `remediation-trigger-mode` ConfigMap, so
combining `dry-run-mode` and `create-mode` (in either order) fails the build
instead of mixing their effects. Render one with a small overlay of your
own, for example:

```yaml
# kustomization.yaml next to a checkout of this repository
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
namespace: ai-sdlc-runtime
resources:
  - ai-sdlc/deploy/inventory-remediation/trigger/openshift
components:
  - ai-sdlc/deploy/inventory-remediation/trigger/components/dry-run-mode
configMapGenerator:
  - name: remediation-trigger-params
    behavior: merge
    literals:
      - feed-url=https://lightwell-sim-lightwell-sim.apps.<cluster-domain>/csaf/v2/vex/feed.json
      - intake-login=<the actorLogin of ai-sdlc-github-client>
```

The code and configuration ConfigMaps and the Lightwell token Secret are still
created as described above.

## Security

- **Credentials.** All credentials are files:
  - The Lightwell token goes only to the feed host. Redirects are refused.
    The intake never receives it: it reads the trigger's advisory snapshot.
  - The Ortelius password goes only in the login body to the Ortelius origin.
    The session cookie stays in memory.
  - The GitHub credentials are passed to the intake by path. Each is a plain
    token file or an installer-managed `credential.json` document (`version`
    1, `mode` `gh-cli`, host `github.com`, one `repository`, `actorID`,
    `actorLogin`, `token`), validated as the Go runtime validates it. A
    document is used only for its own repository. The issues credential
    must belong to the intake account.

  None appears in the decision log, on stdout or stderr, or in an error
  message. Errors name the host, path and HTTP status only. The tests assert
  all of this over every recorded request and output.
- **Ortelius URL.** It must be `https://`. Plain `http://` is accepted only
  for in-cluster Service names (`*.svc`, `*.svc.cluster.local`) and for
  loopback (a port-forward).
- **Ortelius login is not a security boundary.** Ortelius v12 signs its JWT
  with a key hard-coded in the upstream source, with no override. Anonymous
  callers can read GraphQL across all orgs and can write releases, SBOMs,
  syncs and metadata. **Network isolation is the only control:**
  - Give the API no Route.
  - Use a NetworkPolicy that admits the API port only from the publisher and
    trigger namespaces. The demo install admits `ai-sdlc-runtime`,
    `ai-sdlc-ci` and `ai-sdlc-vuln-intake`; run the trigger CronJob in one of
    them (the installer refuses any other `--trigger-namespace` with the
    in-cluster Ortelius URL).

  The tools still log in with a dedicated local user, as a best effort for
  attribution. Raise this as a real gap in any production discussion.
- **Bounds.** Feed, advisory and Ortelius responses are size- and
  time-bounded: at most 200 feed entries and 500 releases. The intake run is
  limited to 900 seconds.
- **Untrusted text.** Provider and server text written to the decision log is
  reduced to one bounded line of safe characters.

## Ortelius behaviours this integration relies on

Observed on a demo install of v12.0.556:

| Behaviour | Consequence here |
| --- | --- |
| `affectedReleases` returns nothing unless `severity:` is passed | The trigger queries every severity. |
| `POST /sync` whose release lacks `gitcommit`/`dockersha` creates a second, SBOM-less release with the same name and version | `inventory_publish.py` repeats `projecttype`, `gitcommit` and `dockersha` in the sync. |
| Posting an identical release again deletes its SBOM and CVE links | `inventory_publish.py` calls `GET /releases/exists?contentsha=` first and posts only on a 404. |
| Posting a release again with a different SBOM replaces its SBOM link and rebuilds its CVE links | `inventory_publish.py --replace-sbom` reads the stored release and SBOM first and posts only when the SBOM differs. |
| A release posted after the OSV load matches CVEs only when `LAZY_CVE_EDGES=true` is set on the **API** (the chart sets it only on the loader) and the `metadata/lazy_cve_edges` marker is ready | An install concern: without it every exposure query is empty and the trigger reports `no-exposure`. |
| JWT key hard-coded upstream; anonymous GraphQL reads and writes | Login is best effort; network isolation is the control. |

## Known limits

- **Arming.** The demo catalog names no parent product. The intake maps the
  finding to the root `pom.xml` because the contract declares the root as its
  only module and the repository index proves it is the only Maven manifest
  ([single-module repositories](vulnerability-intake-lightwell-demo.md#single-module-repositories-root-pomxml)).
  It plans the advised override only under the example policy and contract
  above, with the `known_affected` version that the BOM really manages, and
  arms it only with a compatibility entry for the platform release
  (`advisedOverride.compatible`), which the example policy does not have. An
  issue filed unarmed before that is re-planned in place on the next `create`
  run only when the report still holds the same findings, with the same
  fingerprints as the issue's markers. A policy change (for example enabling
  `advisedOverride`) keeps the fingerprints, so it can allow a re-plan. A
  catalog change of the `known_affected` version (for example 1.62.0 to
  1.57.0) changes the finding's installed version and so its fingerprint: the
  old issue is left untouched and a new issue may be filed for the new
  fingerprint. A re-plan also requires the issue to stay open,
  unarmed and authored by the intake account, unedited since the listing, and
  with a label history that only the intake account wrote and that never held
  the trigger label. A closed issue stays closed. An unarmed issue that also
  carries findings the report does not hold (for example
  `opentelemetry-api` and `vertx-core` from one Dependabot run, with a
  Lightwell report that holds only `opentelemetry-api`) cannot be updated in
  place without dropping the other finding. Under the same checks, the
  intake splits it: it rewrites the issue without the armed finding's marker
  (it stays unarmed and keeps `vertx-core`), then files the armed issue. Any
  refusal is a warning in the plan and in the decision log.
- **Lookup.** Ortelius has no query by purl or CVE. The trigger reads every
  deployed or affected release on each run, which suits demo-scale
  inventories (bounded to 500 releases). `affectedReleases` reports only each
  release name's latest version. Deployed versions come from
  `syncedEndpoints`, so an older version still running in production is not
  missed.
- **Advisory data.** Ortelius matches only OSV data. Until its `osvdev-job`
  has loaded the Maven ecosystem, the decision is `no-exposure`.
- **Not run here.** The tools' own tests use no live Ortelius, cluster or
  OpenShift Route. The demo stack was run live on OpenShift on 2026-12-20,
  from manifests assembled by hand; the [as-code install](#install-the-demo-stack-as-code)
  that replaces them is rendered and tested offline (`kubectl kustomize` with
  the pinned kubectl, restricted-v2 emulation), and has no recorded live run yet.

## Validation

CI job `inventory-remediation / test`
(`.github/workflows/inventory-remediation.yml`) runs:

- `tools/test_inventory_remediation_overlay.py` and
  `tools/test_inventory_remediation_install.py`, with the pinned kubectl
  and Helm (a missing tool fails the job instead of skipping):
  - the trigger overlays and components: the expanded arguments parse with
    the trigger's parser, the OpenShift rendering passes restricted-v2, only
    `create` mounts the issues credential, and the guarded patches refuse a
    changed example
  - the installer against a recording kubectl that models labels: a
    read-only plan, an idempotent apply (Secrets created once, on stdin
    only), ordering, the initial-load-then-CronJob sequence, and preflight
    refusals. Also: refusal of unowned objects before any write; uninstall
    with unrelated objects added before and after the install (namespaces,
    data and credentials retained); no PVC delete from uninstall under any
    flags, `--delete-data` rejected as unknown, and a retained claim reused
    as it is by a later apply; refusal of missing credentials on an
    initialized stack; token generation pairing; Route-derived origins and
    origin port validation; required network discovery; suppressed kubectl
    output on Secret writes; the one-time API restart after the admin
    rotation; seed validation; and restricted-v2 plus digest pinning of every
    rendering on both platforms
  - `admin_rotate.py` against a fake login API: equal or empty values are
    refused, and success needs the bootstrap password rejected
  - the committed Ortelius render, re-rendered from the hash-verified
    pinned chart

- `examples/integrations/lightwell-sim/test_lightwell_sim.py`:
  - routes, auth, token rotation, 401/404/405/414
  - CSAF 5.1 file names, the hash file
  - the SIMULATED labels and the upstream facts
  - the intake's own fetch and parser on the served document
  - the official CSAF 2.0, provider-metadata and OSV 1.6 schemas, which CI
    requires (`LIGHTWELL_SIM_REQUIRE_SCHEMAS=1`). They are vendored unmodified
    in `examples/integrations/lightwell-sim/schemas/` (terms in its `NOTICE`),
    pinned by SHA-256 in `schemas.lock.json` and read offline: the module
    refuses outbound connections, and a copy that does not match its pin fails
    instead of being fetched (#1797). The scheduled
    `vendored-schemas-upstream` workflow compares the pins with upstream
  - a subset of the CSAF mandatory tests
  - catalog refusals
  - manifest security properties
- `tools/test_remediation_trigger.py`:
  - the real simulated service and a fake Ortelius
  - plan, dry-run and create modes, including one dry run through the real
    intake
  - environment scope, unmapped and mismatched releases, remediated versions
  - de-duplication by the intake account and not by others, and a re-plan
    run for an open unarmed issue that the policy may now arm, or a split run
    when that issue also carries findings the advisory does not hold, with
    the matching `deduplication` note
  - the shipped catalog, policy and contract, through the real intake
    (offline, with recorded Quarkus and OpenTelemetry BOMs): one advised
    override from 1.57.0 to 1.67.0, filed unarmed because `quarkus-bom`
    manages `quarkus-opentelemetry`, armed with a compatibility entry, and
    unarmed with the old 1.62.0 or a contract that protects `pom.xml`
  - installer-managed `credential.json` documents: accepted by path, refused
    for another repository or account before any request
  - credential confinement per host
  - mapping refusals
  - the CronJob, including the credential Secrets mounted by reference, and
    the ConfigMap script against the modules actually imported, applied
    server-side, with `--force-conflicts` only under `--take-over`
- `tools/test_inventory_publish.py`:
  - payloads and call order, the existence check before the POST, and the
    content SHA fields in the sync
  - a re-publication that skips the POST, so the SBOM is not wiped and no
    duplicate is created
  - an SBOM whose subject is another image digest, refused before any request
  - `--replace-sbom` against a fake that hashes the raw `sbom.content` bytes
    and models the wipe: a different SBOM replaced; refused for an identical
    SBOM, the same inventory with only volatile fields changed, a missing
    release, another digest or commit, an unbound subject, and a stored
    release without an SBOM; any read error fails closed before the POST,
    with the complete request trace asserted (exists answers other than 200
    `{"exists": true}` / 404 `{"exists": false}` as the sole field, truncated
    bodies, an empty, blank, non-decimal or missing lookup `Content-Length`,
    duplicate keys, trailing data, NaN, malformed identity fields,
    another name or version, stored content `{}` or not CycloneDX); a
    read-back naming another release, digest or commit exits 1; a stored SBOM above the general
    8 MiB response bound is read; a concurrent replacement that wipes the SBOM
    is reported by the read-back
  - dry run, and no request on invalid input
  - login failure, and ingest failure before sync
