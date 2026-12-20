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
| `5801f55…:tools/test_vulnerability_intake.py:generic-api-key:801` | `generic-api-key` | `tools/test_vulnerability_intake.py` | `false-positive` | Token-shaped `gho_FIXTURE…` string in the installer-managed `credential.json` tests (PR #1544, issue #1542); never a credential. Current sources build it from parts so no detector matches; exact historical fingerprint only. |
| `5801f55…:tools/test_vulnerability_intake.py:generic-api-key:842` | `generic-api-key` | `tools/test_vulnerability_intake.py` | `false-positive` | Same fixture in the intake credential-scope test; exact historical fingerprint only. |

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

Production code is never excluded. An alert in shipped code needs either a real
fix or a human dismissal with a written reason; agents do not dismiss alerts and
do not reshape code only to avoid a query. Adding a path to `paths-ignore`
requires that the path is test-only (not imported by shipped code), named
exactly rather than by a broad glob where practical, and a reviewed change to
this section.
