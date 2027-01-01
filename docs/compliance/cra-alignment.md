# EU CRA alignment — requirement → control → implementation status

Maps the European Cyber Resilience Act (Regulation (EU) 2024/2847)
requirement areas to the security controls this repository actually ships or
specifies, with an honest implementation status for each (issue #97; epic
#89 "EU CRA alignment").

> **Disclaimer.** This is engineering posture documentation, **not legal
> advice**. Whether an organisation distributing AI-SDLC acts as a
> *manufacturer* under the CRA or as an *open-source software steward*
> (Article 24) is a determination that requires legal counsel and depends on
> the context of distribution. Nothing here asserts a compliance verdict;
> the matrix records where engineering controls exist, where they are only
> specified, and where the obligation is left to the deploying operator.

## Status vocabulary

| Status | Meaning |
| --- | --- |
| `implemented` | The control exists and runs in this repository today. |
| `implemented (opt-in)` | The control exists and is tested, but runs only when an operator enables it — read the stated condition. |
| `specified` | The normative contract exists under `spec/`; no wired implementation in the active `runtime/k8s/` surface. |
| `retired` | The implementation shipped in the removed GitHub Actions runtime; preserved under the `deprecated-github-actions-runtime-2026-11-14` tag. |
| `operator responsibility` | A duty of the deploying organisation, not a software control; the repository provides evidence or documentation only. |
| `not implemented` | Documented gap — no control exists. |

## Requirement → control → implementation status

### Annex I, Part I — security requirements for products with digital elements

| CRA requirement (paraphrased) | Repository control | Status |
| --- | --- | --- |
| Designed, developed and produced without known exploitable vulnerabilities; secure by default | Deterministic checks as required PR checks: `gitleaks` (`.github/workflows/secret-scan.yml`), `codeql (javascript)` + Go/Python analyses (`codeql.yml`), `govulncheck` on `runtime/k8s` (`govulncheck.yml`), `sbom` (`sbom.yml`), `contract` (`quality.yml`). Kubernetes deployment defaults: non-root containers, per-component service accounts, least privilege, explicit NetworkPolicies. | `implemented` for repository self-checks and runtime deployment defaults |
| Security made available through updates, including automatic updates where feasible | `dependabot.yml`: weekly grouped `gomod`, `github-actions` and `docker` update PRs; base images pinned as `tag@digest` with digest refresh through reviewed PRs. Runtime upgrade path documented in `docs/operations/runtime-upgrades.md`. | `implemented` |
| Protection against unauthorised access; least privilege | Separate authority per component: dedicated Ed25519 signing identity and database role per component (`spec/component-authority.md`); repository writes only through the release manager's scoped GitHub credential; reviewer is read-only ([security overview](../security-overview.md)). | `implemented` |
| Confidentiality of processed data | Model provider credential held only by the model gateway sidecar; executor and reviewer pods are offline and reach the model only through a mailbox sidecar ([security overview](../security-overview.md), `docs/security/offline-model-mailbox.md`). | `implemented` |
| Integrity of data, commands and configuration | Signed execution requests between components (`spec/component-authority.md`, `docs/security/signed-execution-requests.md`); journaled effects before consequential actions with reconciliation receipts (`docs/operations/publication-journal.md`, `docs/operations/publication-reconciliation.md`). | `implemented` |
| Minimised processing of data | Issue text and candidate content treated as untrusted data, never authority (`spec/injection-defense.md`); bounded prompts and tool budgets. | `implemented` |
| Resilience against denial of service; bounded behaviour | Component behaviour bounded by timeouts, retry caps and explicit escalation paths (AGENTS.md working rules; `spec/kill-switch.md`); fixed workload resources and bounded deadlines on executor/verification pods (`docs/security/fixed-workload-resources.md`). | `implemented` |
| Limited attack surface | Executor/verification pods in a configured sandbox RuntimeClass (pinned gVisor handler, `network=none` on kind) with no unsandboxed fallback (`docs/security/offline-executor-runtime.md`); no service-account tokens or host namespaces on workload pods. | `implemented` |
| Recording and monitoring of relevant activity | Journal-backed run history surfaced read-only through the flow console (`docs/operations/flow-console.md`); runtime metrics (`docs/operations/metrics.md`); hash-chained security event log CLI `scripts/security-log.js` (issue #106). | `implemented` (flow console, metrics, log format); see audit-trail row below for the log's operational status |
| Mitigation of impact of incidents | Kill-switch contract (`spec/kill-switch.md`); escalation paths (`needs-human`); backup and restore (`docs/operations/backup-and-restore.md`). | `implemented` (controls); incident-reporting automation `not implemented` — Annex A |

### Annex I, Part II — vulnerability handling requirements

| CRA requirement (paraphrased) | Repository control | Status |
| --- | --- | --- |
| Identify and document vulnerabilities in components | Vulnerability intake pipeline: deterministic parsers for SARIF 2.1.0, GitHub code scanning, Dependabot alerts and CSAF 2.0 VEX into `ai-sdlc.vulnerability-finding/v1`, with fingerprint de-duplication (`tools/vuln_*.py`, `runtime/k8s/deploy/vulnerability-intake/`, `docs/architecture/vulnerability-intake.md`). Weekly scheduled `govulncheck` and `codeql` sweeps catch new advisories against unchanged code. | `implemented (opt-in)` — parsers, schema, triage and Tekton pipeline are tested; the installer applies the pipeline only with `--vulnerability-intake` (which requires `--tekton-ci` and operator-created Secrets); the Lightwell provider is simulated (`docs/operations/vulnerability-intake-lightwell-demo.md`) |
| Remediate vulnerabilities without delay | Vuln-feed → issue flow: triaged findings render de-duplicated, AI-SDLC-ready GitHub issues that enter the autonomous delivery flow (`tools/vuln_issues.py`, Tekton `pipeline-vulnerability-intake`). Dependency updates arrive as reviewed dependabot PRs. | `implemented (opt-in)` for the intake→issue chain (same condition); `implemented` for dependabot updates |
| Regular security testing | Scheduled sweeps: `codeql` weekly, `govulncheck` weekly (Mondays), `secret-scan` full history weekly; every PR runs the diff-scoped gates. | `implemented` |
| Deterministic supply-chain security gate before merge | `security` contract section in `spec/ai-sdlc.schema.json` and the Security Gate floor fields and severity matrix in `spec/org-policy.md` (issues #90, #107; epic #87): `ai-sdlc-security` as a required check, org floors that repos may tighten but never loosen, trusted controller-supplied ruleset `tools/gitleaks-gate.toml`, example org baseline `examples/org-baseline.ai-sdlc.yaml`. The reusable `ai-sdlc-security` stage shipped in the retired GitHub Actions runtime (issue #91). | `specified` (contract, floors, severity matrix, baseline ruleset); `retired` reference implementation; this repository's own PRs are covered by the per-scanner checks above |
| Coordinated vulnerability disclosure policy | `SECURITY.md`: private vulnerability reporting via GitHub Security tab; identifies the active runtime surface (`runtime/k8s/`) and the deprecated tag for historical findings. | `implemented` |
| SBOM available for components | `sbom.yml`: CycloneDX JSON of `runtime/k8s` on every PR and push to `main`, uploaded as a run artifact (14-day retention); `containers.yml` generates a CycloneDX SBOM of each pushed image digest and `cosign attest`es it to that digest. Release-asset attachment (`security.sbom.attach_to: release`) is contract surface, not shipped. | `implemented` for PR artifact and image attestation; `specified` for release-asset attachment |
| Secure product distribution / provenance | Published component images built with `provenance: mode=max`, signed keyless by digest with cosign through Sigstore (Fulcio + Rekor), SBOM attested to the same digest (`containers.yml`); `release-bootstrap.yml` signs `get.sh` and `SHA256SUMS` keyless on published releases with the documented `cosign verify-blob` identity. Runtime-side closed-build provenance is designed in `docs/architecture/closed-build-provenance.md`. | `implemented` (image signing + provenance + release bootstrap signing) |
| Share information on vulnerabilities; report to authorities | No automation exists. The runbook shape in Annex A defines the intended manual procedure. | `not implemented` — Annex A |

### Articles 13–14 — manufacturer obligations and incident reporting

| CRA requirement (paraphrased) | Repository control | Status |
| --- | --- | --- |
| Single reporting platform — 24 h early warning of an actively exploited vulnerability, 72 h vulnerability notification, final report | No notification automation exists in the repository. Annex A documents the runbook shape (deadline arithmetic, required content, evidence to preserve). | `not implemented` — Annex A |
| 24 h early warning and 72 h notification of a severe incident affecting security of the product | Same — Annex A runbook shape only. | `not implemented` — Annex A |
| Auditable record of vulnerability reports and handling actions | `SECURITY_LOG.md` format: append-only, hash-chained security event log with optional Ed25519 per-event signatures and periodic `seal` attestations, recorded via `scripts/security-log.js` (issue #106); integrity enforced by `security-log-validate.yml` and pinned weekly by `security-log-sign.yml` (cosign bundles on the `security-log-signatures` release). PR history with required checks, git history and the runtime publication journal carry the rest of the trail. | `implemented` (format, CLI, integrity checks — the log file itself is operational, recorded by the operator, and no `SECURITY_LOG.md` is committed yet, so the validate and sign workflows currently skip; the Kubernetes runtime does not append automatically) |
| Steward obligations (Article 24): security policy, vuln-handling cooperation | Disclosure policy (`SECURITY.md`), disclosure-event log types (`vulnerability-report`, `disclosure-action`), and this matrix provide the policy/evidence surface; the steward-vs-manufacturer determination itself requires counsel. | `implemented` (policy + audit surface); legal determination is `operator responsibility` |

## Audit trail surfaces (evidence inventory)

| Surface | What it proves |
| --- | --- |
| `SECURITY_LOG.md` + `scripts/security-log.js` | Hash-chained, optionally signed record of security-relevant events (`vulnerability-report`, `disclosure-action`, `sanitization-block`, `kill-switch-*`, `escalation`, `policy-override`); `security-log-validate.yml` recomputes the chain on every change, `security-log-sign.yml` pins the tip weekly with Sigstore keyless signing |
| Pull request history | Required checks (`contract`, `gitleaks`, `sbom`, `codeql (javascript)`) complete on the PR revision; changes land through reviewed PRs — `docs/quality-checks.md` |
| Runtime publication journal | Every consequential effect journaled before execution with receipts and named reconciliation exceptions — `docs/operations/publication-journal.md` |
| Rekor transparency log | Every image-digest signature, SBOM attestation and release-bootstrap signature is recorded publicly; offline `cosign verify-blob` commands are documented in the workflow headers |

## Annex A — incident-reporting runbook shape

**Status: documented runbook shape only — NOT implemented as automation.**
No workflow, Tekton task, runtime component or tooling in this repository
detects, times or files a notification to a reporting platform. The steps
below are the intended manual procedure; deadlines are computed from the
moment the manufacturer/operator becomes *aware*.

### A.1 Trigger

Either of:

1. **Actively exploited vulnerability** — evidence a vulnerability in the
   product is being exploited in the wild.
2. **Severe incident** — an incident having a negative impact on the
   security of the product (unauthorised access, integrity loss, credential
   exposure, supply-chain compromise of the build or publication path).

### A.2 Deadlines (CRA Article 14)

| Report | Deadline from awareness | Content shape |
| --- | --- | --- |
| Early warning | **24 h** | Member-State designated CSIRT + ENISA platform where applicable: indicate the product, the suspected cause, the nature of the exploit or incident, whether it is suspected to originate in a third country |
| Vulnerability / incident notification | **72 h** | General information: product and nature of the vulnerability or incident, severity and impact, indicators of compromise, information about any malicious actor exploiting it, details of the vulnerability, any corrective or mitigating measures taken |
| Final report (vulnerability) | within **14 days** of a corrective measure | Description of the vulnerability, its severity and impact, the malicious actor involved where known, details of the corrective measure applied |
| Final report (incident) | within **1 month** of the notification | Type and root cause, mitigation applied, cross-border impact where applicable |

### A.3 Runbook steps

1. **Record awareness time.** File a `vulnerability-report` event in
   `SECURITY_LOG.md` (`node scripts/security-log.js log --type
   vulnerability-report ...`) timestamping when awareness began — this is
   the anchor for every deadline above.
2. **Assign the reporting owner.** A named human owns the clock; the
   runtime files no report.
3. **Preserve evidence.** Freeze the relevant PRs, issue, workflow-run IDs,
   image digests (signed — verify with the documented `cosign verify-blob`
   identity) and `SECURITY_LOG.md` state; add a `seal` attestation.
4. **Draft early warning (< 24 h).** Content per A.2; send through the
   designated single reporting platform / CSIRT channel.
5. **Draft notification (< 72 h).** Enrich with severity, IoCs, corrective
   measures; reference the early-warning ticket.
6. **Track remediation.** Deliver fixes through the normal flow (vuln →
   issue → PR → merge under required checks).
7. **Final report.** After the corrective measure ships, file the final
   report inside the statutory window and log a `disclosure-action` event.

### A.4 Gaps to close before relying on this runbook

- No automated awareness/deadline timer or reminder exists.
- No integration with an EU reporting platform or CSIRT endpoint exists.
- The `SECURITY_LOG.md` event format is the designated record surface, but
  nothing writes `vulnerability-report` events automatically — the operator
  records them.

---

*Engineering posture documentation, not legal advice. Stewardship vs
manufacturer status, member-state CSIRT selection and report content are
determinations for counsel and the deploying organisation.*
