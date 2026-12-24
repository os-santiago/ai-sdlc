# ADR-0007: Supply-chain exposure ports, with Trusted Profile Analyzer as the correlation engine

- **Status**: Accepted (design). Nothing in this record is implemented yet;
  the [migration plan](#migration-plan) lists the work, tracked in the
  epic named under [Tracking](#tracking). That work is planned for a later
  stage (label `next-stage`): the current scope is the functional
  end-to-end flow. The TPA facts below come from a
  spike on Trustify 0.4.21 ([what the TPA spike found](#what-the-tpa-spike-found)).
- **Date**: 2026-12-20
- **Deciders**: Sergio Canales (maintainer), "Option A", 2026-12-20. The
  two-level impact requirement was added the same day.
- **Supersedes**: the inventory parts of epic
  [#1533](https://github.com/os-santiago/ai-sdlc/issues/1533) (design PRs 5
  and 7: an `Inventory` port with Dependency-Track first and Ortelius next).
  Its SBOM generation and attachment slices (#1534, #1543) stand unchanged.

ADR numbering continues the series ADR-0001 to ADR-0006. Those records were
removed with the GitHub Actions flow (#412), but the runtime code still cites
them. New architecture decisions live in `docs/architecture/`, next to the
designs they govern.

## Context

AI-SDLC answers one question with standard artifacts: *a vendor published an
advisory; what does it affect, where does that run, and what fixes it?* Today
the answer comes from one product.
[Inventory-driven remediation](../operations/inventory-driven-remediation.md)
uses Ortelius v12 as both the SBOM correlation engine and the deployment
inventory. The coupling is direct:

| Code | Coupling to Ortelius |
| --- | --- |
| `tools/ortelius_client.py` | The only HTTP client: cookie login, `releases/exists`, `releases`, `sync`, GraphQL. Pinned to the behaviour of v12.0.556. |
| `tools/remediation_trigger.py` | Imports `ortelius_client`. `inventory()` and `_inventory()` enumerate `syncedEndpoints` once and `affectedReleases` once per severity, read `release(name, version)`, and validate Ortelius's GraphQL row shapes. `exposures()` matches on Ortelius's `vulnerabilities` rows. `evaluate()` writes `inventory.source: "ortelius"` and takes deployment truth from Ortelius sync records. For its inventory backend, the CLI takes `--ortelius-*` flags only. |
| `tools/inventory_publish.py` | Builds Ortelius release and sync payloads. Works around Ortelius write behaviours: an identical re-post wipes the SBOM; a sync without `gitcommit`/`dockersha` duplicates the release. |
| `tools/fake_ortelius.py`, `tools/test_*` | Model the Ortelius behaviours the code relies on. |
| `examples/integrations/remediation-trigger/` | CronJob and NetworkPolicy address the Ortelius Service. |

That coupling has known limits, recorded in the operations document:

- Ortelius matches only OSV data. It cannot ingest a CSAF advisory, so an
  advisory id that only one vendor publishes never matches.
- It has no query by purl or CVE. The trigger reads every release on each
  run, bounded to 500.
- Its login is not a security boundary: anonymous callers can read and write.
  Deployment records stored there can be forged by anything that can reach
  the API.
- Its deployment records are *pushed*. They go stale, and they miss every
  deployment that AI-SDLC did not make.

Three external components are now in scope. Each evolves on its own release
cycle:

- **Red Hat Trusted Profile Analyzer (TPA 2.x, upstream
  [Trustify](https://github.com/guacsec/trustify))**, the priority. It
  ingests CycloneDX and SPDX SBOMs and CSAF/VEX, OSV and CVE advisories,
  Red Hat CSAF included, and correlates them.
- **Konflux**, the build and release plane. Its SBOM tool
  [Mobster](https://github.com/konflux-ci/mobster) uploads SBOMs to TPA
  (`mobster upload tpa`).
- **Ortelius**, used today.

Customers asked for impact analysis at two levels:

1. **Component.** Which component, meaning its source repository and its
   release (image digest), an advisory affects.
2. **Instances.** Where *every* instance of that component runs: cluster,
   namespace, workload, environment. From that follow the impact and the plan
   to redeploy all of them.

Instance truth is not something AI-SDLC can own. AI-SDLC knows what its
delivery controller promoted. Customers also run images that other
pipelines, GitOps tools or people deployed. Observed runtime state is the
reliable source. Pushed records, AI-SDLC's own included, can only add to it.

The [strategic principles](strategic-principles.md) apply. P1 calls for
independent components behind versioned contracts. P4 calls for a trusted
supply chain whose verification produces evidence and never grants
authority. P5 calls for portability across Kubernetes and OpenShift.

## Decision

**Option A.** AI-SDLC owns the **exposure model** and the ports. External
products plug in as pinned adapters, each replaceable on its own:

- **TPA is the SBOM and vulnerability correlation engine.** It holds the
  SBOMs and advisories and answers which SBOMs contain an affected package.
- **Instance truth comes from observed sources** through an
  [instance source port](#port-3-instance-source). The first adapter is a
  read-only Kubernetes API observer. RHACS, Argo CD / OpenShift GitOps,
  Ortelius and AI-SDLC's own promotion records are further sources. No
  single source is the truth: AI-SDLC merges them and reports coverage.
- **Konflux stays in the build and release plane.** Mobster may upload
  Konflux-built SBOMs to TPA directly. AI-SDLC's own Tekton CI uploads
  through the AI-SDLC correlation adapter. Both paths converge on the same
  TPA, idempotently.
- **Ortelius becomes one optional adapter**, for correlation and for pushed
  deployment records. It is no longer a hard dependency. It stays useful for
  portfolio views and for stacks without Red Hat products.

Principles of the design:

1. **Depend on standards, not product APIs.** Data crosses the ports only in
   standard forms: CycloneDX 1.4 to 1.6 and SPDX 2.3 SBOMs; CSAF 2.0 with
   VEX; OSV 1.6; package URLs (purl) and
   [vers](https://github.com/package-url/purl-spec/blob/main/VERSION-RANGE-SPEC.rst)
   ranges; in-toto and SLSA provenance; OCI 1.1 referrers; image digests.
   Product-specific shapes stay inside their adapter.
2. **The core decides; adapters report.** Every decision is a deterministic
   join in AI-SDLC: exposure, scope, ownership, severity and the redeploy
   plan. No model is involved. An adapter answer can add an exposure, never
   remove one. There are two exceptions, both deterministic and both logged
   with their evidence. The core may drop a match ruled out by a VEX
   statement in the advisory snapshot (exact product and version). It may
   also drop a match whose purl qualifiers, checked against the stored SBOM,
   are incompatible with the advisory's (see
   [Risks and mitigations](#risks-and-mitigations)).
3. **Fail closed on incomplete knowledge.** "No exposure" and "no
   instances" are answers only when every consulted source answered
   completely and covers the scope asked about.
4. **Pinned adapters, recorded behaviours.** Each adapter pins a product
   version and has contract tests that record the product behaviours it
   relies on, as the Ortelius section of the operations document does for
   v12.0.556. Upgrading a product touches only its adapter and those tests.

### The exposure chain

The model links six things, each with a standard identity:

```mermaid
flowchart LR
  ADV["Advisory<br/>CSAF 2.0 / VEX, OSV<br/>(CVE, GHSA, vendor id)"]
  PKG["Affected package<br/>purl + vers range,<br/>VEX status, fixed version"]
  REL["Release<br/>image digest + SBOM<br/>(CycloneDX / SPDX)"]
  CMP["Component<br/>repository + commit<br/>(SLSA provenance)"]
  INS["Instances<br/>cluster, namespace, workload,<br/>environment, observed-at"]
  PLAN["Redeploy plan<br/>waves dev → stage → prod,<br/>counts, owners, executor"]
  ADV --> PKG --> REL --> CMP --> INS --> PLAN
```

| Link | Source of truth | Port |
| --- | --- | --- |
| advisory → package | the advisory document, parsed by the core's advisory normalizer (see [Port 2](#port-2-advisory-source)) | Advisory source |
| package → release | the correlation adapter (TPA), cross-checked by the core's reference matcher on the stored SBOM | Exposure inventory |
| release → component | verified provenance (a SLSA attestation from Konflux, or the AI-SDLC delivery release record); the image revision label only as unverified evidence | Exposure inventory (component resolver) |
| component → instances | instance sources (Kubernetes observer first) | Instance source |
| instances → plan | the core, from the reviewed environment order and ownership mapping | Exposure inventory |

### Architecture

```mermaid
flowchart TB
  subgraph sources["Advisory sources"]
    CSAF["CSAF provider<br/>(ROLIE / provider-metadata):<br/>Red Hat, Lightwell (simulated)"]
    OSV["OSV"]
  end
  subgraph build["Build and release plane"]
    KFX["Konflux<br/>(Mobster, Tekton Chains)"]
    CI["AI-SDLC Tekton CI<br/>(syft SBOM referrer)"]
  end
  subgraph core["AI-SDLC core (owns the exposure model)"]
    AP[["Advisory source port"]]
    EP[["Exposure inventory port"]]
    IP[["Instance source port"]]
    REF["reference matcher<br/>+ VEX application"]
    RES["component resolver<br/>(provenance)"]
    TRG["remediation trigger<br/>+ redeploy planner"]
  end
  subgraph corr["Correlation adapters (one active)"]
    TPA["TPA / Trustify adapter"]
    ORC["Ortelius adapter (optional)"]
  end
  subgraph inst["Instance source adapters (any number)"]
    K8S["Kubernetes observer<br/>(read-only, multi-cluster)"]
    ACS["RHACS (evaluation)"]
    ARGO["Argo CD / OpenShift GitOps"]
    ORI["Ortelius sync records"]
    PRM["AI-SDLC promotion records"]
  end
  CSAF --> AP
  OSV --> AP
  KFX -- "mobster upload tpa" --> TPA
  CI -- "publish_release" --> EP
  AP --> TRG
  EP --> TPA
  EP -.-> ORC
  EP --> REF
  EP --> RES
  IP --> K8S
  IP -.-> ACS
  IP -.-> ARGO
  IP -.-> ORI
  IP --> PRM
  TRG --> EP
  TRG --> IP
  TRG -- "exposed, owned, fix exists" --> INTAKE["vulnerability intake"]
  TRG -- "impact report" --> CONSOLE["flow console + decision log"]
```

## Alternatives considered

**B: TPA and Ortelius together.** TPA would correlate, and Ortelius would
hold deployment records and dashboards. Rejected:

- two products would sit in the critical path, with two upgrade cycles and
  two SBOM copies to keep consistent;
- deployment truth would live in a product whose API accepts anonymous
  writes;
- Ortelius's records are pushed, so they still miss deployments AI-SDLC did
  not make, which is the second customer question.

Option A keeps this combination available: Ortelius can be configured as an
instance source next to TPA.

**C: Ortelius only (the status quo).** Rejected:

- OSV-only matching, so vendor CSAF advisories and Red Hat CSAF are not
  correlated;
- no query by purl or advisory, so every run scans the inventory, bounded to
  500 releases;
- the authentication gap;
- pushed deployment records only;
- not aligned with the Red Hat supply-chain products the target customers
  run.

**Others.** Dependency-Track was the first inventory sink planned in #1533.
It stays possible as a correlation adapter behind the same port and is not
built now. Owning a vulnerability database or matcher in AI-SDLC was rejected
too. The core keeps only a reference matcher for exact versions and for
cross-checks; it does not replace the correlation engine.

## Port 1: Exposure inventory

The AI-SDLC side of the model. Its operations are product-neutral, and
contract schemas are versioned (`ai-sdlc.exposure-*/v1`). A correlation
adapter implements `publish_release` and the correlation half of the
queries. The core composes the rest from the component resolver and the
instance source port.

### Operations

| Operation | Input | Output |
| --- | --- | --- |
| `publish_release` | `release`: component name (`owner/repo[/module]`), version, image digest (`sha256:`; index and platform digests when both exist), commit (40 hex), repository. `sbom`: the document bytes, format (CycloneDX 1.4–1.6 or SPDX 2.3), SHA-256, subject digest. Optional `provenance`: an OCI referrer of a SLSA/in-toto attestation. | `status` `created`, `already-present`, `resumed` or `replaced`; the adapter's reference; the SBOM SHA-256 it holds. `already-present` means a **verified binding** (see [Publication](#publication-is-a-resumable-journaled-operation)), not only that the content exists. |
| `record_promotion` | A promotion event from AI-SDLC: image digest, environment, cluster, namespace, workload, event id (delivery run and effect), kind (`deployed`, `rolled-back`, `retired`), time | `recorded` or `already-recorded` |
| `affected_components` | `advisory`: ids (CVE, GHSA, vendor ids), packages (purl, vers range or exact versions, VEX statuses, fixed versions), severity. Optional component filter. | Level 1 answer (below) |
| `affected_instances` | an `affected_components` answer, or an advisory; environments in scope | Level 2 answer (below) |
| `plan_redeploy` | an advisory; the fixed release per component (digest and version) | Redeploy plan (below) |

**Level 1 answer: affected components.** For each component: repository,
commit, release version, image digest, matched purl, and `matchedBy`
(`advisory-id`, `package-version`, `package-range`). Also how the component
was resolved: `provenance-verified`, `release-record` or `label-unverified`.
Plus `asOf` and the correlation adapter with its pinned product version.
Also `complete`, and when it is `false`, the `gaps`: the releases, packages or
capabilities left unchecked. Finally, any `suppressed` matches, with the VEX
statement or qualifier check that removed them.

**Level 2 answer: affected instances.** Per environment, the instances:
cluster, namespace, workload kind and name, container, running digest,
replica count, the sources that saw it (`observed`, `declared` or
`pushed`), and `observedAt`. Also a `coverage` block per environment: which
observed sources cover which clusters and namespaces, their last complete
read, their freshness, and the gaps (see
[Observed coverage](#observed-coverage)). An instance
that only a pushed record names, in a namespace an observer covers and did
not see, is listed as `recorded-not-observed` (likely stale). It is not
dropped.

**Redeploy plan.** Ordered **waves**, one per environment in the reviewed
promotion order (for example `dev → stage → prod`). Each wave holds the
instances to move from the exposed digest to the fixed digest, the instance
count, the owners (from the reviewed mapping, then namespace or GitOps
project metadata), the executor (the AI-SDLC delivery controller, an Argo CD
Application, or `manual`) and the gates that executor applies. The plan
also lists blockers: coverage gaps, unowned instances, instances whose
executor is unknown, and an unresolved clearance of the target release (fail-closed
rule 5). **The plan is a document. The planner never deploys.**
Each wave is executed by the component that owns promotion for that
environment, through its own authority (P1).

### Error semantics

Every operation returns a result or exactly one typed error.

A query that read part of its scope returns a **partial result**: `complete`
is `false`, the matches found are included, and `gaps` names the uncovered
scope. The `incomplete` error is only for a query that produced no usable
result.

Errors carry only host, path, status and a bounded reason; never
credentials or response bodies.

| Error | Meaning | Caller behaviour | Trigger exit |
| --- | --- | --- | --- |
| `invalid-input` | Input fails the core's checks (schema, digest, purl, SBOM subject) | Nothing was sent | 2 |
| `refused` | A precondition failed: a replacement of an identical SBOM, a deployment without an accepted SBOM, a fixed release that is itself exposed | Nothing was written | 3 |
| `unavailable` | Network, timeout, 5xx or rate limit | Retried with bounded backoff (outbox); never treated as "none" | 1 |
| `contract-violation` | The product answered outside its recorded behaviour (shape, status, missing field, another identity) | Fail closed; a signal to review the adapter pin | 1 |
| `incomplete` | Nothing in scope could be read completely enough to give a usable result (a partial result is returned with `complete: false` instead) | No negative decision for that scope | 1 |

### Idempotency

- `publish_release` is keyed by (image digest, SBOM SHA-256). The same key
  returns `already-present` without a write. This also covers Ortelius, where
  an identical re-post wipes the SBOM. A different SBOM for the same digest is
  `refused` unless replacement is requested explicitly. A replacement is then
  read back and verified, as `inventory_publish.py --replace-sbom` does today.
  On TPA, content lookup uses `GET /api/v2/sbom/sha256:<hex>`. A byte-identical
  re-upload returns the same server id, but ignores the labels sent with it,
  so labels are always set with `PATCH`. A content hit alone is not
  `already-present`: see the next section.
- `record_promotion` is keyed by event id. A repeat returns
  `already-recorded`.

### Publication is a resumable, journaled operation

Content presence is not a committed binding. A crash between an upload and
its label `PATCH` leaves a content-hash hit without the identity labels. A
retry that stopped at "content exists" would skip the label repair and the
verification. So `publish_release` is a journaled sequence in AI-SDLC's
database. Each step is recorded before and after its remote effect, and a
retry resumes from the last completed step:

1. **upload**: send the content, or find it by content hash;
2. **reserve**: durably record an in-flight reservation of (release,
   adapter document), with a lease, under the document's lock (see
   [Document retirement](#document-retirement-is-serialized-against-reservations)).
   It is refused when the document is `retiring` or `deleted`;
3. **bind**: set the release-identity labels (digest, component, version)
   with `PATCH`;
4. **verify**: read the SBOM back by content hash. Check its subject digest
   and that every identity label holds the expected value;
5. **commit**: under the same document lock, check that the reservation is
   still held and the document is not `retiring` or `deleted`. Then, in one
   transaction, record the verified binding (adapter reference, content
   SHA-256, digest) as the release's current binding and release the
   reservation.

`already-present` is returned only when step 5 is already recorded and a
fresh read still verifies. A content hit without a committed binding resumes
at step 2 and returns `resumed`. A publisher whose reservation lease expired,
or whose commit check fails, starts again at step 1. After a deletion, that
re-upload yields a new document. It never commits a binding it verified
under a lost reservation. A binding that no longer verifies, for
example because labels were removed out of band, is re-bound and
re-verified, never trusted.

**Replacement** of a release's SBOM (for example after a coordinate
correction) on a product without a replace operation:

1. publish the new SBOM through steps 1–5 above, as a *candidate* binding;
2. commit the candidate as the current binding, in one AI-SDLC transaction
   that keeps the old binding as `superseded`;
3. remove from the old SBOM only the identity labels that no other
   committed or superseded binding, and no live reservation, needs. The binding of record lives in
   AI-SDLC's journal, and labels are only a locator. Each binding verifies
   the labels it needs, so a shared document keeps the labels of every
   binding that still references it;
4. delete the old SBOM only through
   [document retirement](#document-retirement-is-serialized-against-reservations),
   after a retention window during which the replacement can be rolled
   back.

The old SBOM is never touched before the new binding is verified and
committed. Rollback within the retention window restores the old binding,
re-binding its labels if needed. A shared document, such as a Konflux SBOM
that another release also references, is never deleted by one release's
replacement.

#### Document retirement is serialized against reservations

Each adapter document has a row in AI-SDLC's database, and its lock
serializes three things: reservations (step 2), commits (step 5) and
retirement. Retirement of a document (removing labels, deleting it) works
like this:

1. under the document's lock, check that no committed or superseded
   binding and no live reservation references it, then mark it `retiring`.
   From then on, reservations and commits for it are refused;
2. perform the remote label removal or delete;
3. mark it `deleted`.

**Crash recovery:**

- A `retiring` document resumes at step 2 and stays closed to reservations
  until it is `deleted`.
- An expired reservation is released only after its lease, and the
  publisher that held it must start again.
- A crashed publisher therefore cannot commit against a document that
  retirement has since closed. Retirement cannot delete a document that a
  live reservation or a binding still references.

**Invariant:** no committed binding ever points to a `retiring` or `deleted`
document.

**Interruption tests.** For each operation, the contract tests interrupt
after every remote mutation: after upload, after reserve, after bind, after
verify, after commit, after unbinding the old SBOM, after delete. One test
pauses a publisher after **verify** while retirement of the same document
runs, then resumes the publisher. It asserts two outcomes: retirement
either waits for, or is refused by, the reservation; or the publisher's
commit is refused and it restarts. A committed binding to a deleted
document never occurs. They then retry, and
assert that the operation converges to exactly one verified, committed
binding, and that no release is left without a verified SBOM at any point.
The Ortelius adapter keeps its own guarded sequence
(`inventory_publish.py`, including `--replace-sbom` from #1546) and gets the
same interruption tests.
- Queries have no effects. Two queries over the same snapshot give the same
  answer, sorted deterministically.

### Fail-closed rules

1. A deployment is never recorded in a product before that product accepted
   the release's SBOM (carried over from `inventory_publish.py`).
2. `affected_components` returns a partial result (`complete: false`, with
   `gaps`), never a bare empty list, in three cases:
   - the correlation adapter answered only in part;
   - a release in scope has no SBOM in the adapter;
   - the adapter lacks a capability the advisory needs and the core cannot
     compensate (see [capabilities](#adapter-capabilities)).

   So does an advisory that names a package the core's normalizer cannot
   read. The trigger exits 1 for a partial result, and no `no-exposure`
   decision is written for that advisory.
3. The matches a partial result carries are still reported, in the same
   decision log entry that records the gaps. An incomplete answer can add
   work, never hide it. A match is handed off to the intake only for a
   package ecosystem the intake can remediate (Maven today). Any other match
   is recorded as `exposed-unsupported` in the decision log and the impact
   report, for a human owner. It is never dropped and never counted as
   clear.
4. `affected_instances` reports "no instances in environment E" only with
   **complete, fresh, observed coverage** of every namespace mapped to E (see
   [Observed coverage](#observed-coverage)). Pushed and declared sources can
   add instances; they can never satisfy coverage. Otherwise E is reported
   as `unobserved` or with its gaps, and no negative answer is given for it.
5. `plan_redeploy` plans a wave only after an **affirmative, complete
   clearance** of the target release for that advisory: an accepted and
   verified SBOM binding, a resolved component, and an `affected_components`
   answer for that digest with `complete: true` and no remaining match
   after VEX and qualifier processing. Zero matches with `complete: false`
   do not clear: an unsupported package, a timed-out check or a missing
   capability leave the clearance `unresolved`. An `unresolved` clearance
   blocks every wave of that plan, with the reason. A target that is itself
   exposed is refused.
6. Product labels come in two kinds:
   - **Release-identity labels** that AI-SDLC writes at publication (image
     digest, component, version) may be read to locate an SBOM. The SBOM
     found is then verified against its content SHA-256 and its subject
     digest.
   - **Mirrors** are labels or records AI-SDLC writes into a product only
     for people using that product's console. An example is a TPA
     `env=production` label. Mirrors are written fail-open and never read
     by AI-SDLC.

   **Pushed evidence** is different from a mirror. Ortelius sync records
   and AI-SDLC promotion records are read through an instance source of kind
   `pushed`. They can add instances and history, never clear (rule 4).
7. **Legacy compatibility mode is outside these guarantees.** Today's
   trigger writes `no-exposure` when no release synced to an in-scope
   environment in Ortelius carries the advisory
   (`tools/remediation_trigger.py`, `evaluate()`). That is a statement about
   a pushed inventory, not about what runs. Migration steps 1 and 2 keep it
   unchanged, byte for byte, as **legacy mode**, and the documentation says
   so. The v1 guarantees of this record (rules 2–5, observed coverage)
   apply only in **v1 mode**, which requires an observed instance source.
   The default switch (step 7) is gated on an end-to-end test of this case:
   an empty pushed inventory, a vulnerable workload deployed by hand, and
   then:
   - with no observer, v1 mode reports `unobserved` and writes no
     `no-exposure`;
   - with the Kubernetes observer, it reports the workload as exposed.

### Adapter capabilities

Each correlation adapter declares capabilities, and its contract tests
prove them. The core compensates for a missing capability or reports
`incomplete`. It never assumes a capability.

The TPA column records what the spike observed on **upstream Trustify
0.4.21**; it is not a claim about the TPA 2.2 product build (see
[what the TPA spike found](#what-the-tpa-spike-found)). The "known issue"
marks refer to Red Hat's TPA 2.2 release notes.

| Capability | Upstream Trustify 0.4.21 (observed) | Ortelius v12.0.556 | Core compensation when false |
| --- | --- | --- | --- |
| `advisory-ingest` (custom CSAF) | yes | no (OSV only) | the reference matcher checks stored SBOMs against the advisory's exact versions |
| `query-by-package` | yes (`sbom/by-package`, exact stored purl, qualifiers included) | no | a bounded enumeration (today's behaviour) |
| `vex-not-affected-suppression` | **no** (known issue, confirmed) | no | the core applies VEX statements itself |
| `vex-product-scope` | **no**: product-scoped statements are flattened to the component purl | no | the core scopes VEX statements by product itself |
| `purl-qualifier-match` | **no** (known issue, confirmed for `analyze` and `purl`) | not recorded | the core re-checks each match against the SBOM's full purl |
| `digest-identified-advisories` | exact digest statuses only; ranges over digests over-match. Red Hat documents failures to match for digest-identified images (known issue). | not recorded | the core never relies on digest ranges and matches image advisories by exact digest |
| `fixed-status-in-analyze` | **no**: `analyze` omits `fixed` and `not_affected` purls | not recorded | per-purl statuses are read with `GET /api/v2/purl/{purl}` |
| `sbom-replace` | **no** | yes (guarded, #1546) | upload the new SBOM, move its labels, delete the old one |
| `cvss-v4` | not exercised; Red Hat documents it as unsupported (known issue) | not recorded | severity always comes from the core's own parse of the advisory |

## Port 2: Advisory source

| Operation | Input | Output |
| --- | --- | --- |
| `list` | cursor, bounds | entries: id, document URL, hash link, `updated`; `complete` (false when a bound truncated the listing) |
| `fetch` | an entry | an immutable **snapshot**: raw bytes, SHA-256, format (`csaf-2.0`, `osv-1.6`), and the normalized advisory (below) |

**Ingestion is separate from evaluation.**

- **Ingestion** discovers and stores snapshots. Entries are ordered by
  (`updated`, id). The cursor is the (`updated`, id) of the last entry whose
  snapshot was **durably stored**. Each run re-scans the cursor's whole tie
  group, meaning every entry with the cursor's `updated`, using keyset
  pages by (`updated`, id). It skips entries already stored, by (id,
  document SHA-256), and those skips do not count toward the run's bound.
  That catches a late entry with the same `updated` and a lower id. It also
  keeps making progress through a tie group larger than the bound, because
  only new entries consume the bound. A tie group that exceeds a separate
  hard read limit is reported as a gap (`tie-group-too-large`); the run is
  never silently stuck on it. A listing truncated by a bound is
  `complete: false`, and the cursor advances only through stored entries. A
  revised document under the same id is a new snapshot.
- **Evaluation** runs over every **active** snapshot on every run, as
  today's trigger re-evaluates each advisory against a fresh inventory. A
  snapshot stays active until a newer snapshot of the same id replaces it,
  it is withdrawn, or a retention period ends. A partial evaluation is not
  final: the snapshot is re-evaluated on the next run. An earlier
  `no-exposure` is likewise re-evaluated when releases or instances change.
  De-duplicating downloads therefore never stops an advisory from being
  re-evaluated.

**The advisory normalizer** is new core code. Today's
`vuln_parsers.parse_csaf_vex` is not enough for this port, for two reasons.
It resolves Maven purls only (`_csaf_package`), and it emits observations
for affected products only, dropping `known_not_affected` statements. The
normalizer must:

- read every purl type (Maven, npm, PyPI, RPM, OCI and others), keeping
  qualifiers;
- keep every product status: `known_affected`, `first_affected`,
  `last_affected`, `fixed`, `first_fixed`, `recommended`,
  `known_not_affected` with its justification, and `under_investigation`.
  These are the statuses `vuln_parsers.CSAF_STATUSES` already recognizes.
  Each keeps its product scope, meaning the `default_component_of`
  relationships;
- keep fixed versions, the CVSS v3.1 and v4 vectors, and the rating.

A package the normalizer cannot read is listed in the advisory's
`unsupported` set. Any exposure answer for that advisory is then partial
(`complete: false`), never silently narrower. The intake keeps using its own
parser for the issues it files. A matched package outside the ecosystems the
intake supports is recorded as `exposed-unsupported` (fail-closed rule 3).

Rules carried over from today's trigger:

- The snapshot is read once and handed to the intake by file. The intake
  never fetches the URL again.
- Every feed and document URL must be `https://`. Each document must sit on
  the feed's own host, with no redirects; the hash is verified when
  published.
- A document that fails parsing is an `error` decision for that advisory
  alone, as today.

Adapters:

- a generic CSAF 2.0 provider adapter (provider-metadata and ROLIE). It
  serves Red Hat's CSAF feed and the simulated Lightwell feed without
  product code;
- an OSV adapter.

Getting advisories *into* the correlation engine is the correlation
adapter's job (`ingest_advisory`, where `advisory-ingest` holds). TPA's own
importers load Red Hat CSAF and OSV natively. The adapter uploads only
advisories TPA would not otherwise see, such as a vendor feed.

## Port 3: Instance source

Instances are **observed, not assumed**. An instance source adapter reports
what runs, with the time it saw it.

| Operation | Input | Output |
| --- | --- | --- |
| `coverage` | none | the clusters and namespaces the source can see, its kind (`observed`, `declared` or `pushed`), its freshness bound, its pinned product version |
| `images` | optionally clusters or namespaces | every distinct running image digest in the covered namespaces, with its workload count; plus `complete` per covered namespace |
| `instances` | a set of image digests (index and platform digests), optionally clusters or namespaces | for each: cluster, namespace, workload kind and name, container, running digest, ready and desired replicas, the source's environment hint, `observedAt`; plus `complete` per covered namespace |
| `desired` (optional; `declared` sources) | the same | the desired digest per workload and environment, and the executor that reconciles it (an Argo CD Application, for example) |

**Uninventoried images.** On every run the core compares `images` with the
published releases. A running digest that maps to no release with an
accepted SBOM is reported as `uninventoried`. Its environment's exposure
answer is then partial: AI-SDLC cannot say that image is unaffected.

**Merging.** The core merges records by **workload identity**: cluster,
namespace, workload kind and name, container. Each record keeps its digests
separately: the observed running digest, or digests during a rollout, and
the desired digest. A workload that runs the exposed digest A while GitOps
wants the fixed digest B is one workload, `converging`, and keeps its
executor:

- An `observed` source decides what runs now.
- A `declared` source (GitOps) contributes the desired digest and the
  executor.
- A `pushed` source (AI-SDLC promotion records, Ortelius sync records) is
  **evidence**: it contributes history, owners and possible instances. Where
  no observer covers its namespace, it contributes presence, marked
  `pushed-only`. It never satisfies coverage and never clears.

#### Observed coverage

A namespace mapped to an environment is **covered** only when all of these
hold:

- an `observed` source lists the namespace in `coverage`;
- that source's latest `images` **and** `instances` reads for the namespace
  both succeeded with `complete: true`, within its freshness bound;
- every container the source saw there has a resolved image digest (see
  [Digests](#digests)).

An environment is covered when every mapped namespace is covered. Pushed
and declared sources never count toward coverage. An environment covered
only by them, or by nothing, is `unobserved`. An empty answer from a pushed
source therefore means nothing about what runs.

**Environments.** A reviewed environment map assigns cluster and namespace
pairs to environments and orders the environments into promotion waves. A
source's hint (an `ai-sdlc.io/environment` label, an Argo CD destination)
may fill a gap only when the map allows it. An instance in no mapped
environment is reported as `unmapped`, never ignored silently.

#### Digests

Kubernetes does not guarantee the format of a container's `imageID`: it is
whatever the container runtime reports
([ContainerStatus](https://kubernetes.io/docs/reference/kubernetes-api/core/pod-v1/#ContainerStatus)).
Depending on the runtime and how the image was pulled, it may be:

- a repository digest (`repo@sha256:…`);
- an image configuration ID;
- something else.

The observer therefore resolves each container's manifest digest with
**runtime-specific rules, each verified by its contract tests** (containerd
and CRI-O first):

1. take a repository digest from `status.containerStatuses[].imageID` when
   the runtime's recorded format carries one;
2. otherwise, when the recorded format is an image configuration ID, map it
   to a release only through the configuration digests the resolver records
   at publication. Each published platform manifest names its configuration
   digest, so the mapping is exact. An ID that matches no release, or more
   than one, leaves the container `unresolved`;
3. otherwise the container is `unresolved`.

Only runtime evidence tied to the running container counts.
`spec.containers[].image` is never used as observed truth, even when it is
pinned by digest. Kubernetes allows updating that field on a live pod
([Pod update and replacement](https://kubernetes.io/docs/concepts/workloads/pods/#pod-update-and-replacement)),
so the spec can already request a fixed image B while the vulnerable image A
still runs. The spec may be reported next to the observed digest as the
*requested* image, never in its place.

**Transition test.** A container runs image A, and its `imageID` is a
configuration ID. The spec has been updated to B, pinned by digest. The
result must be one of two:
- A is reported, when A's configuration digest is recorded;
- the container is `unresolved`, so its namespace is a coverage gap.

B is never counted as observed, and no negative decision is made for that
environment.

A tag is never resolved against the registry at observation time, because
the tag may have moved since the pull. An `unresolved` or ambiguous
container makes its namespace a coverage gap. That holds even when no
digest could be enumerated for it, so an unknown image can never produce a
clean answer.

An SBOM subject or provenance may name the index digest, while a resolved
container digest may be the platform manifest digest. The resolver records
both for every published release, from the registry's index manifest, so
either one resolves to the release.

Adapters, in priority order:

1. **Kubernetes observer** (first). It is read-only (`get`, `list`, `watch`
   on pods and their owners), multi-cluster through configured
   ServiceAccount kubeconfigs, and cloud native on any conformant
   Kubernetes or OpenShift (P5). Its credentials are mounted Secrets read by
   reference; nothing decodes or copies them.
2. **AI-SDLC promotion records** (`pushed`). These are the delivery
   controller's journal of verified rollouts and rollbacks. They give the
   history and the executor for environments AI-SDLC promotes.
3. **RHACS** (evaluation). Central sees deployments and their images across
   every secured cluster.
   [`ListDeployments`](https://github.com/stackrox/stackrox/blob/master/proto/api/v1/deployment_service.proto)
   (`GET /v1/deployments`) takes a search query.
   [`VulnMgmtExportWorkloads`](https://github.com/stackrox/stackrox/blob/master/proto/api/v1/vuln_mgmt_service.proto)
   (`GET /v1/export/vuln-mgmt/workloads`) streams each deployment with its
   images and `live_pods`. The query fields AI-SDLC needs (image digest,
   cluster, namespace) and their behaviour on a pinned RHACS version are what
   the evaluation must record.
4. **Argo CD / OpenShift GitOps** (`declared`). `Application` resources give
   the desired image per environment and are the natural executor for
   redeploy waves in GitOps-managed environments.
5. **Ortelius** (`pushed`). Sync records and the portfolio view, for
   installations that already run it.

## Adapter responsibilities

An adapter:

- maps the port's standard inputs to one product's API and back, and
  validates every product answer against its recorded behaviour. The current
  `ortelius_client` strictness carries over: strict JSON, exact
  `Content-Length`, bounded sizes, no redirects, typed fields;
- turns product errors into the port's error types. A shape it does not
  know is a `contract-violation`, never an empty result;
- declares its capabilities and pinned product version, and reports both in
  every answer and in the decision log;
- keeps its credential to its own origin: file-mounted, never logged, never
  passed to the intake;
- holds no decision logic: no scope, severity, ownership or plan rules.

An adapter does not:

- talk to another adapter;
- write to a product the operation did not name;
- cache answers across runs as truth.

## Versioning and contract-test policy

1. **Pin.** Each adapter declares one supported product version range and
   the source revision its behaviour was read from. Example: Ortelius
   v12.0.556, source `5df74bad`. The TPA adapter's first pin is upstream
   Trustify 0.4.21, the maintenance line believed to align with TPA 2.2. The adapter gates on
   `GET /.well-known/trustify` `version` against an allowlist, fails closed
   on an unknown minor version, and validates the responses it uses against
   that version's `/openapi.json`. Whether 0.4.21 is the exact build inside
   the TPA 2.2 product images is not verified yet.
2. **Recorded behaviours.** Each adapter has a behaviour table in its
   operations document: the behaviour, how it was observed, and its
   consequence. That includes the known issues the core compensates for.
3. **Fakes.** An in-process fake per product implements exactly those
   behaviours, including the bad ones (Ortelius's SBOM wipe, TPA's missing
   VEX suppression). Unit tests run against the fake.
4. **Port conformance suite.** One shared test suite runs against every
   adapter's fake. It covers idempotency keys, every error type,
   incomplete-answer handling, the capability declarations, and credential
   confinement. A new adapter passes it before it can be selected.
5. **Live contract job.** A pinned product (a container image by digest, or
   a disposable install) runs the same suite outside the default CI path. It
   runs on demand and before any pin change.
6. **Known-issue canaries.** For each known issue, a live test asserts the
   product still behaves as recorded. When an upgrade fixes the issue, the
   canary fails on purpose. The behaviour table and the capability are then
   updated in that adapter's change, and the core compensation can be
   retired later.
7. **Upgrade scope.** Upgrading a product changes its pin, its adapter, its
   fake, its behaviour table and its contract tests. A change outside those
   paths needs a port version bump (`/v2`). Port versions are kept side by
   side until every adapter moves.

## Deployment and instance ownership

This record replaces the framing "AI-SDLC owns the deployment inventory".

- **AI-SDLC owns the exposure model and the ports:** the advisory snapshot,
  the release, SBOM and provenance binding, the merge of instance sources,
  the environment map, and the decisions and plans. These live in AI-SDLC's
  database and decision logs, under its own roles.
- **Instance truth comes from observed sources.** AI-SDLC's promotion records
  are one pushed source among several. They are authoritative for what
  AI-SDLC did, not for what runs.
- **Correlation truth comes from the correlation engine** (TPA), checked by
  the core's reference matcher.
- **Mirrors are optional and fail-open.** Example: TPA SBOM labels naming an
  environment (`labels.env=production`, queryable as
  `q=labels:env=production`, useful to people working in the TPA console).
  AI-SDLC never reads them.
- **Pushed evidence is not a mirror.** Ortelius sync records and AI-SDLC
  promotion records are read as `pushed` instance sources. They can add
  instances, never satisfy coverage (fail-closed rules 4 and 6).
- **Release-identity labels** (digest, component, version) locate an SBOM.
  The SBOM found is then verified, and only a committed binding counts
  ([Publication](#publication-is-a-resumable-journaled-operation)).

## How Konflux and Mobster fit

- **Konflux-built images.** Konflux builds the image, Tekton Chains signs
  the SLSA provenance, and Mobster generates the SBOM (syft plus Hermeto)
  and may upload it to TPA with `mobster upload tpa` in the release
  pipeline. AI-SDLC does not upload it again. When it promotes such an
  image, the component resolver verifies the provenance attestation (#455:
  digest, source, builder, Conforma policy). `publish_release` then finds
  the content by its SHA-256 (`GET /api/v2/sbom/sha256:<hex>`) or by the
  `digest` label, never through a digest version range. It resumes at
  **reserve**, then **bind**: it adds any missing identity labels with `PATCH`, verifies them
  and commits the binding
  ([Publication](#publication-is-a-resumable-journaled-operation)).
  Mobster's labelling on upload is to be checked in #1562. A document that
  Konflux uploaded is shared and is never deleted by an AI-SDLC
  replacement.
- **AI-SDLC-built images.** The `oci-image-append` task already attaches a
  CycloneDX 1.5 SBOM as an OCI referrer of the pushed digest (#1534, #1543).
  The upload to TPA goes through `publish_release` with the TPA adapter. It
  runs from the verified referrer after the release stage, outside the
  candidate-writable sandbox, so build workloads never hold a TPA
  credential.
- **Shared format.** Both paths deliver CycloneDX or SPDX documents that
  carry purls and name the image digest as subject. TPA receives the same
  shape from either.
- **Mobster as an implementation detail.** The TPA adapter may call a
  pinned Mobster for uploads, or call the TPA API directly. Child issue (b)
  decides that, and the port does not change either way.

## Migration plan

Each step ships behind a configuration switch and can be rolled back by
flipping it. The child issues are listed under [Tracking](#tracking).

| Step | Change | Behaviour change | Exit check |
| --- | --- | --- | --- |
| 1 | Define the three ports. Move `ortelius_client` behind an Ortelius correlation adapter and an Ortelius instance source (`pushed`). The trigger and the publisher call the ports. | None: this is **legacy mode** (fail-closed rule 7). Decision logs are byte-identical on the existing fixtures. | Every existing test passes unchanged; the port conformance suite passes against the Ortelius fake |
| 2 | Instance source port: Kubernetes observer with runtime-specific digest resolution, AI-SDLC promotion records, the environment map, observed coverage | Opt-in **v1 mode** (`--instance-sources`). With Ortelius only, still legacy mode and step 1's output. | Shadow mode logs observed-versus-Ortelius differences without changing decisions |
| 3 | Component resolver: AI-SDLC release records, then SLSA attestations | Level 1 answers name the repository and commit with their resolution grade | A tampered or mismatched attestation yields `label-unverified`, never `provenance-verified` |
| 4 | Advisory normalizer (every purl type, every VEX status with product scope). TPA correlation adapter, pinned, with the core compensations. | Opt-in (`--correlation tpa`) | Conformance suite and the 13 recorded behaviours (including the known-issue canaries) pass against the pinned Trustify |
| 5 | SBOM publication from the AI-SDLC Tekton CI through the port, as the journaled operation; Konflux interop documented | Opt-in | Interrupted after each remote mutation, a retry converges to one verified, committed binding; `already-present` only for a committed binding |
| 6 | Redeploy planner with affirmative clearance, the impact report in the flow console and decision log, Argo CD declared source | Report only; nothing executes | Plans are deterministic; an unresolved clearance blocks every wave; every gap is listed |
| 7 | Defaults: v1 mode with TPA correlation and the Kubernetes observer. Ortelius optional, as pushed evidence. | Default switch, documented in the upgrade notes | The legacy-mode cutover test (fail-closed rule 7) passes, and the demo v3 run is recorded |

## What the TPA spike found

A spike installed upstream Trustify 0.4.21 (server image
`ghcr.io/guacsec/trustd:0.4.21`, the 0.4.x maintenance line aligned with TPA
2.2) in one namespace of a disposable OpenShift cluster, with
authentication disabled. It loaded the demo's normalized production SBOM,
the OSV record of GHSA-ccrj-gw8r-854m, the simulated Lightwell CSAF and
crafted CSAF variants. Its findings, in short:

- **Matching works** by SBOM (`GET /api/v2/sbom/{id}/advisory`), by purl list
  (`POST /api/v2/vulnerability/analyze`) and by purl
  (`GET /api/v2/purl/{purl}`). It works only on normalized purls.
- **Exposure is two steps**, since 0.4.21 has no single "advisory to exposed
  SBOMs" call:
  1. advisory or CVE to affected purls;
  2. `GET /api/v2/sbom/by-package?purl=…` for the SBOMs that hold each one.

  Step 2 may add a label filter (`&q=labels:…`), but the core does not
  filter by environment there. It joins the complete SBOM set with observed
  instances (fail-closed rule 6). Step 2 also needs the purls exactly as
  stored, so the core expands each advisory purl to its stored variants
  first (see the qualifier row under
  [Risks and mitigations](#risks-and-mitigations)).
- **Uploads:**
  - server ids are server-generated;
  - a byte-identical re-upload returns the same id but ignores its labels;
  - `GET /api/v2/sbom/sha256:<hex>` is the idempotency key;
  - labels are set with `PATCH` (merge) or `PUT` (replace);
  - there is no replace operation;
  - `DELETE` answers 200, then 404.
- **API surface:** `/api/v2` only (`/api/v1` answers 404). OpenAPI 3.1 is at
  `/openapi.json`, and the version at `/.well-known/trustify`.
- **Known issues:** confirmed as listed under
  [Risks and mitigations](#risks-and-mitigations). The spike also found
  that product-scoped VEX is flattened, that `analyze` omits `fixed` purls,
  and that `GET /api/v2/purl` returns duplicate status rows.

The spike defined **13 contract-test behaviours** for the TPA adapter:

1. the version gate;
2. upload and the content-hash lookup;
3. label semantics;
4. the positive match;
5. the negative match, which also guards normalization;
6. identifier mapping;
7. VEX non-suppression;
8. product-scope flattening;
9. digest handling;
10. qualifiers;
11. replace and delete;
12. duplicate status rows;
13. the payload limit.

They are recorded in #1566 and become the TPA fake's behaviours and the live
contract job's canaries in #1559.

## Risks and mitigations

TPA 2.2 known issues, from the
[TPA release notes, known issues](https://docs.redhat.com/en/documentation/red_hat_trusted_profile_analyzer/2/html/release_notes/known-issues):

The first column is Red Hat's statement for the TPA 2.2 product. The second
is what the spike observed on upstream Trustify 0.4.21, which is not
verified to be the product build.

| Known issue (Red Hat, TPA 2.2) | Observed on upstream Trustify 0.4.21 | Effect on this design | Mitigation |
| --- | --- | --- | --- |
| CSAF VEX ingestion does not suppress vulnerabilities for `known_not_affected` product statuses (upstream discussion: [trustify#2636](https://github.com/guacsec/trustify/issues/2636)) | Confirmed at component and product level. `GET /api/v2/purl/{purl}` shows `not_affected` next to `affected`; the SBOM advisory view and `analyze` still report `affected`. Product-scoped statements are also flattened to the component purl, so they over-match across products. | False positives, including across products | **VEX policy lives in AI-SDLC.** The core applies VEX from the advisory snapshot, through the new normalizer, which keeps `known_not_affected` and the product scope. It suppresses a match only when the snapshot's statement names the exact product and version. Every suppression is logged with the statement. Any doubt keeps the exposure. |
| Package correlation ignores purl qualifiers | Confirmed for `analyze` and `purl`. `sbom/by-package` needs the exact stored purl, qualifiers included. The production SBOM had no qualified purls. | False positives across classifier, architecture, distribution or registry variants | The core re-checks each match against the full purl in the stored SBOM, and drops only matches the qualifiers rule out (logged). Reverse queries send purls exactly as stored. Because the advisory may name a package without the qualifiers the SBOM stores (for example `?arch=x86_64`), the core keeps a **purl variant index**: base purl (type, namespace, name) to every exact purl stored in a bound SBOM. It is built at **bind** from the SBOM content AI-SDLC holds, or for a document uploaded elsewhere (Konflux), from its component list read once from the adapter. The core expands advisory purls through the index before the reverse query. A release in scope whose SBOM is not indexed makes the answer partial (`complete: false`), never negative. SBOM normalization adds the product CPE to `metadata.component`, the documented workaround. |
| Advisory matching fails for container images identified by `sha256` digest: digests are taken as ordered versions | Exact `pkg:oci` digest statuses match only that digest. A range over digests (`vers:generic/<sha256:…`) matched every digest. | Both directions: false negatives (documented) and false positives from any range or "fixed in" semantics over digests (observed) | Exposure is computed on the packages inside the SBOM. Image identity is joined in the core by exact digest. The digest is carried as a `digest` label. Only exact statuses are used for `pkg:oci`, never ranges. |
| No CVSS v4 (also: with several advisories, the first CVSS score is used rather than the highest) | Not exercised by the spike | Missing or understated severity | Severity always comes from the core's own parse of the advisory snapshot, never from TPA. The normalizer reads v4 vectors. |

Other risks:

- **Two sources of correlation truth disagree** (TPA against the reference
  matcher). The union is reported, and every disagreement is logged with
  both answers. Disagreements are an input to the adapter's behaviour
  table.
- **Stale or partial instance data.** Freshness bounds, per-environment
  coverage, `recorded-not-observed` and `pushed-only` markers, and no
  negative answer without full coverage.
- **Index versus platform digests, and runtime image IDs.** The resolver
  records both digests. Image IDs are resolved with per-runtime rules, and an
  unresolved container is a coverage gap. An uninventoried running digest is
  reported, never ignored.
- **Legacy mode answers look like v1 answers.** Until the default switch,
  the legacy `no-exposure` decision describes Ortelius's pushed inventory
  only. The operations documentation says so, and step 7 is gated on the
  cutover test.
- **Un-normalized SBOMs do not match.** syft's guessed Maven groupId
  (`pkg:maven/io.opentelemetry.api/...`) got zero matches. Normalization
  (`tools/sbom_quarkus_coordinates.py` today) stays mandatory before upload.
  The contract tests keep a negative case that guards it.
- **SBOM size.** The Trustify server rejects payloads above 2 MiB by
  default. Larger SBOMs need the server limit raised. Until then the adapter
  reports `invalid-input`, never a silent skip.
- **Credential spread.** Each adapter adds one credential: the TPA OIDC
  client, kubeconfigs, the RHACS token. Each is file-mounted, host-confined,
  read-only where the product allows it (Kubernetes `get`/`list`/`watch`,
  the RHACS Analyst role), excluded from logs and never passed to the
  intake.
- **Scale.** Instance listing is bounded per cluster, and the TPA queries
  use `query-by-package` rather than enumeration. Bounds and truncation are
  reported as `incomplete`, never as completeness.
- **Identifier mapping.** TPA keys vulnerabilities by CVE. A GHSA id is an
  advisory identifier, and `/api/v2/vulnerability/GHSA-…` answers 404. The
  adapter maps between GHSA and CVE from the advisory snapshot's aliases.
- **Authentication was not exercised.** The spike ran with authentication
  disabled. The OIDC client-credentials flow and its scopes
  (`create:document`, `read:document`, `update:document`,
  `delete:document`) are verified in #1559 before any shared install.
- **Ortelius remains insecure by design** (anonymous writes). As an optional
  adapter it stays behind network isolation, and its records are `pushed`
  evidence only.

## Consequences

Positive:

- Each product upgrades on its own schedule; the blast radius is one
  adapter.
- Both customer questions get one deterministic answer: the affected
  components, then every instance per environment with a redeploy plan.
- Instance truth covers deployments AI-SDLC did not make.
- Vendor CSAF and Red Hat CSAF are correlated, not only OSV.

Negative:

- More moving parts: three ports, a conformance suite, live contract jobs
  per pinned product.
- The core carries compensation logic for TPA's known issues until upstream
  fixes land. The canaries tell us when.
- Fail-closed coverage rules will report gaps that a single-product view
  hid. Operators must map environments and grant read access to every
  cluster they want covered.

## Tracking

Epic [#1557](https://github.com/os-santiago/ai-sdlc/issues/1557), with these
children:

| Issue | Scope | Migration step |
| --- | --- | --- |
| #1558 | Ports; Ortelius behind an adapter, no behaviour change | 1 |
| #1560 | Instance source port, Kubernetes observer, promotion records, environment map | 2 |
| #1561 | Component resolver from provenance | 3 |
| #1566 | TPA spike findings | before 4 |
| #1559 | TPA correlation adapter and core compensations | 4 |
| #1562 | SBOM publication through the port; Konflux/Mobster interop | 5 |
| #1565 | Redeploy planner and impact report | 6 |
| #1564 | Argo CD / OpenShift GitOps declared source | 6 |
| #1563 | RHACS evaluation | parallel |
| #1567 | Demo v3 | 7 |

Related: #1533 (delivery SBOM), #1546 (SBOM replacement),
#1531 (advised overrides), #455 (Konflux provenance gate).
