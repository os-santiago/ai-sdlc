# Secret-scan baseline — gitleaks full-history triage (issue #125)

One-time baseline of `gitleaks git .` over the full history of
`os-santiago/ai-sdlc`, run at the introduction of the `secret-scan`
workflow (2026-10-17, gitleaks v8.30.1, 234 commits scanned). Four
findings, all triaged below; their fingerprints live in the repo-root
`.gitleaksignore`, which gitleaks auto-loads on every scan.

## Semantics

- **`false-positive`** — matched a detector shape but is not a real
  credential (test fixtures, doc examples, hash chains).
- **`historical-revoked`** — was a real credential but is verifiably
  rotated/revoked; kept in history with the fingerprint suppressed.
- **anything else** — a *verified* finding. The `secret-scan` job fails
  closed on it: PR/push scans cover only the incoming commits, the weekly
  Sunday sweep re-scans all history.

A finding's fingerprint embeds the commit SHA (`<commit>:<file>:<rule>:<line>`).
Re-committing a suppressed secret in a NEW commit yields a NEW
fingerprint and fails the gate — suppression never excuses recurrence.

## Findings

| Fingerprint | Rule | File | Status | Notes |
|---|---|---|---|---|
| `24ef86b…:scripts/injection_defense.test.js:private-key:123` | `private-key` | `scripts/injection_defense.test.js` | `false-positive` | Synthetic PEM fixture (`MIIabc123` body) asserting the secret-redaction test path — never a real key |
| `bffb602…:scripts/injection_defense.test.js:private-key:123` | `private-key` | `scripts/injection_defense.test.js` | `false-positive` | Same fixture, re-landed by PR #302 after the file moved |
| `bfdeee1…:scripts/risk-classifier.test.js:generic-api-key:125` | `generic-api-key` | `scripts/risk-classifier.test.js` | `false-positive` | Test fixture string literal next to a `PRIVATE KEY` marker — feeds the risk classifier, not a provider |
| `e54412b…:scripts/risk-classifier.test.js:generic-api-key:125` | `generic-api-key` | `scripts/risk-classifier.test.js` | `false-positive` | Same fixture in the pre-merge commit of the same change |
| `c035a7a…:runtime/k8s/internal/intake/poller.go:generic-api-key:239` | `generic-api-key` | `runtime/k8s/internal/intake/poller.go` | `false-positive` | PostgreSQL UPSERT assigns `EXCLUDED.content_key` to a digest column; no credential or literal key. Rewritten as a row assignment for subsequent commits; exact historical fingerprint only. |
| `e230101…:tools/verify_build_admission.py:generic-api-key:93` | `generic-api-key` | `tools/verify_build_admission.py` | `false-positive` | Synthetic Basic identity in an isolated nonexecuting admission fixture; never a real registry account. Current fixture generates a fresh random unusable identity; only this historical fingerprint is suppressed. |
| `04fa20f…:runtime/k8s/internal/modelbroker/provider_timeout_test.go:generic-api-key:16` | `generic-api-key` | `runtime/k8s/internal/modelbroker/provider_timeout_test.go` | `false-positive` | Synthetic hex bearer for an `httptest`/loopback provider-timeout fixture; never a credential. Current fixtures use a generated low-entropy token; exact historical fingerprint only. |
| `75b6e27…:runtime/k8s/internal/modelbroker/provider_timeout_test.go:generic-api-key:43` | `generic-api-key` | `runtime/k8s/internal/modelbroker/provider_timeout_test.go` | `false-positive` | Same synthetic loopback bearer in the gateway-profile fixture; exact historical fingerprint only. |
| `75b6e27…:runtime/k8s/internal/execution/gateway_profile_test.go:generic-api-key:15` | `generic-api-key` | `runtime/k8s/internal/execution/gateway_profile_test.go` | `false-positive` | Same synthetic loopback bearer in the worker profile-adoption fixture; exact historical fingerprint only. |
| `164eb32…:runtime/k8s/internal/secretscan/scan_test.go:generic-api-key:103` | `generic-api-key` | `runtime/k8s/internal/secretscan/scan_test.go` | `false-positive` | AWS's published documentation example secret key (ends in `EXAMPLEKEY`), used to prove the candidate secret scanner ignores vendor examples; never a credential. Current sources split it further so no detector matches; exact historical fingerprint only. |
| `7efa63c…:tools/test_helm_chart_backup.py:generic-api-key:404` | `generic-api-key` | `tools/test_helm_chart_backup.py` | `false-positive` | Synthetic `Fixture-Secret-…` marker the backup script tests search for in argv and output; never a credential. Current sources build it from parts so no detector matches; exact historical fingerprint only. |
| `7efa63c…:tools/test_helm_chart_backup.py:generic-api-key:429` | `generic-api-key` | `tools/test_helm_chart_backup.py` | `false-positive` | Synthetic `Fixture-Secret-…` marker the backup script tests search for in argv and output; never a credential. Current sources build it from parts so no detector matches; exact historical fingerprint only. |
| `61e3fef…:tools/test_dependency_cache_install.py:generic-api-key:19` | `generic-api-key` | `tools/test_dependency_cache_install.py` | `false-positive` | The pinned sha256 dependency-key test vector shared with the Go tests (a digest of synthetic file contents), assigned to a constant named `GO_KEY`; never a credential. Renamed so no detector matches; exact historical fingerprint only. |
| `6755891…:tools/test_dependency_cache_install.py:generic-api-key:72` | `generic-api-key` | `tools/test_dependency_cache_install.py` | `false-positive` | The pinned sha256 dependency-overlay-key test vector shared with the Go tests (a digest of two synthetic keys), inline in an assertion on a variable named `key`; never a credential. Moved to the constant `GO_OVERLAY_VECTOR` so no detector matches; exact historical fingerprint only. |
| `e543fb9…:tools/test_install_model_probe.py:jwt:186` | `jwt` | `tools/test_install_model_probe.py` | `false-positive` | Synthetic JWT (a sample header and payload with a fake signature) in the model probe redaction test (PR #1105); never a real token. Current sources build it from parts. |
| `e543fb9…:tools/test_install_model_probe.py:stripe-access-token:190` | `stripe-access-token` | `tools/test_install_model_probe.py` | `false-positive` | Synthetic Stripe-shaped `sk_live_` string in the same redaction test; never a real key. Current sources build it from parts. |
| `fc08a21…:tools/test_openshift_operator_credential_install.py:openshift-user-token:1033` | `openshift-user-token` | `tools/test_openshift_operator_credential_install.py` | `false-positive` | The pinned OAuthAccessToken object name (`sha256~` and the unpadded base64url SHA-256 of a dummy token) in the `oauth_token_name` known-answer test (PR #1320); a digest of a fixture, never a token. Current sources split it so no detector matches. |
| `fb0185a…:tools/test_openshift_console_route_prerequisites_install.py:generic-api-key:28` | `generic-api-key` | `tools/test_openshift_console_route_prerequisites_install.py` | `false-positive` | Synthetic base64 marker (`operator-owned`) standing for an existing cookie Secret's data, which the tests assert is never read, reported or replaced; never a credential. Current sources build it at run time so no detector matches; exact historical fingerprint only. |
| `7e54da1…:runtime/k8s/internal/apifloor/generate_test.go:generic-api-key:38` | `generic-api-key` | `runtime/k8s/internal/apifloor/generate_test.go` | `false-positive` | A comment naming the opt-in environment variable of the floor regeneration check, set to `1` (PR #1428); never a credential. Renamed so no detector matches; exact historical fingerprint only. |

(Fingerprints abbreviated for readability; `.gitleaksignore` carries the
full 40-char commit SHAs.)

## Procedure — triaging a new finding

1. `secret-scan` fails and annotates each finding (`::warning`, secret
   redacted). Reproduce locally:
   `bash tools/gitleaks.sh git . --redact --report-format json --report-path /tmp/report.json`
2. If the secret is **live**: rotate/revoke it first — suppression is not
   remediation. Then decide whether history rewriting is warranted.
3. If `false-positive` or `historical-revoked`: append the fingerprint
   from the report to `.gitleaksignore` and add a row to the table above
   in the same commit.
4. Never add a live credential's fingerprint to `.gitleaksignore`.

## CodeQL scope and alert policy

CodeQL (`.github/workflows/codeql.yml`) reads `.github/codeql/codeql-config.yml`,
which excludes test-only code: `test_*.py`, `*_test.py`, `conftest.py`,
the Ansible evaluation `tests/` tree, the flow-console web
`src/test/` tree and `*.test.js`/`*.test.ts`. Go tests are never compiled by
the extraction build.

Why: tests and fake services deliberately store and print fake credentials
(for example a password file for an in-process fake server inside a temporary
directory). CodeQL's clear-text storage and logging queries flagged each of
these, and every one needed a manual dismissal. Alerts #23, #29, #46 and #47
were all of this kind.

What this costs: excluded paths lose every CodeQL query, not only the
credential ones, so a test that, for example, prints a runtime environment
credential is no longer flagged by dataflow analysis.

What still covers tests: they remain in scope for gitleaks, which scans
incoming commits on pull requests and on pushes to `main`, and the full history on its
schedule, and fails the job on any unsuppressed finding or scanner error (the
suppressed fingerprints are listed above). gitleaks only detects literal secret
shapes; it does not see credentials that exist only at runtime.

The fixture files `.github/codeql/fixtures/secret-ref/*.py` are excluded for
the opposite reason: it deliberately logs, stores and hashes sensitive values, and the
codeql (python) job analyses it on its own (see below) and fails unless those
alerts are reported.

Production code is never excluded. An alert in shipped code needs either a real
fix or a human dismissal with a written reason; agents do not dismiss alerts and
do not reshape code only to avoid a query. Adding a path to `paths-ignore`
requires that the path is test-only (not imported by shipped code), named
exactly rather than by a broad glob where practical, and a reviewed change to
this section.

### Secret names versus values (issue #1827)

CodeQL's sensitive-data queries (`py/clear-text-logging-sensitive-data`,
`py/clear-text-storage-sensitive-data`, `*/weak-sensitive-data-hashing`)
find their sources by **identifier name**. A variable such as `SIM_SECRET`
that holds a Secret's *name* is classified as a secret *value*, and every
line that prints it is reported. Alerts #41-#43, #48 and #56 were of this
kind. Alert #24 (Go) was too: its only source is the rule label constant
`secretscan.RuleGoogleAPIKey = "google-api-key"`, which reaches
`authority.Digest()` as part of the redaction placeholder
`[redacted:google-api-key]` in an already redacted review request.

Models-as-data barriers cannot address this in CodeQL 2.27.7. A barrier takes
effect only for queries that consult its kind ("The barrier kind must match
the kind used in the query where the barrier should take effect", CodeQL docs,
*Customizing library models for Go/Python*). None of these queries consults
any kind: `go-all` 9.0.1 and `python-all` 7.2.11 give them no models-as-data
barrier.

What the repository does instead:

- Python installer code carries Secret names as `tools/secret_ref.SecretRef`
  and renders `ref.name`. In CodeQL 2.27.7, taint on an object does not flow
  to an attribute read, so a name read this way from a variable named like a
  secret is not reported. A value *stored into* an attribute of an object is
  still tracked; the fixture below checks both.
- What a SecretRef can hold is closed at run time: its constructor accepts
  only names in the reviewed `DECLARED` list, `.scoped(repository)` appends
  the first 16 hex characters of the SHA-256 of a validated owner/name, and
  `name` is recomputed from those validated parts on every read. So an
  instance built any other way (`ref.__class__(v)`, `type(ref)(v)`,
  `object.__new__` with `object.__setattr__`, copy, pickle) yields a declared
  name or raises. It cannot be subclassed. `tools/test_secret_ref.py`
  exercises each route.
- `tools/check_secret_ref.py` (actionlint job) parses every shipped Python
  file. It refuses any construction other than one string literal, and any
  assignment, deletion or `setattr` on the secret_ref module or on a class
  reached through an instance (monkeypatching `DECLARED`, `_derive` or
  `name`). Its named residuals fall into two groups:
  - Construction through an instance or reflection: harmless, because the
    runtime closure refuses whatever they pass.
  - Monkeypatching through a plain alias, `sys.modules`, `vars()` or a class
    held in a variable: not harmless; review covers it.
- `tools/check_codeql_fixture.py` runs `.github/codeql/fixtures/secret-ref/`
  in the codeql (python) job, with the same CLI and query packs as the
  analysis. Each line marked `codeql-expect` must be reported: real passwords
  and secrets that are logged, stored or hashed, including a value next to a
  `SecretRef` name and a value stored in another object's attribute, plus the
  plain-string name that shows the false positive. Lines marked
  `codeql-residual` may or may not be reported: these are routes CodeQL does
  not see, each closed at run time as above. Every other line must not be
  reported. A CodeQL upgrade that changes either half fails the job.
- Enforcement: `codeql (python)` and `actionlint / lint` are required checks
  on main, and the fixture and lint steps fail their jobs.
  `tools/test_check_secret_ref_wiring.py` pins both steps (no step removal,
  `if:`, `continue-on-error` or `|| true`). Review of those jobs covers its
  named residual: an earlier step that changes what the pinned step runs.
- Go has no equivalent here. The alert-24 source is a rule label that flows by
  string concatenation, and no type changes that without reshaping code to
  avoid the query.

Triage before any dismissal:

1. Download the SARIF of the analysis
   (`gh api -H 'Accept: application/sarif+json' repos/OWNER/REPO/code-scanning/analyses/ID`).
2. Read every code flow from its source node to its sink.
3. If a credential value reaches the sink, fix the code.
4. Otherwise, write the evidence in the pull request: the source node, the
   path, and why it is a name, not a value.
5. The owner decides on the dismissal and writes its reason.
