# Repository quality checks

GitHub Actions validates this repository. AI-SDLC execution lives only in
`runtime/k8s/`; the QA workflows do not implement issues or merge PRs.

| Workflow | Evidence |
| --- | --- |
| `quality.yml` | `contract`: portable schema examples, rejection tests, Go build/vet and PostgreSQL tests; security-log tamper/signature tests; Codex wrapper protocol tests |
| `secret-scan.yml` | `gitleaks`: incoming commits on PR/push, full history weekly |
| `codeql.yml` | Go runtime, JavaScript security log and Python wrapper static analysis, SARIF in Code scanning |
| `sbom.yml` | `sbom`: CycloneDX inventory of Go dependencies, retained 14 days. Syft comes from `tools/ci_install_syft.py`: a checksum-pinned release asset, with a bounded retry of 403, 408, 429, 5xx, connection errors and bodies shorter than their Content-Length, all within a 240 s deadline |
| `actionlint.yml` | Workflow syntax, expressions and shell checks, plus the CI lints in `tools/check_*.py`. `check_syft_pins.py` parses workflows and actions with PyYAML and refuses a workflow or action step that runs Syft without a covering `tools/ci_install_syft.py` step, any Syft download or second pin in the repository's scripts, and a Syft run in a shell, make or task script, a Dockerfile, or a Python process call. Residual: Python that builds a Syft command at run time is not recognized |
| `security-log-validate.yml` | Integrity of `SECURITY_LOG.md` when present |
| `security-log-sign.yml` | Weekly signature evidence for the log when present, not a software release |

Required checks retain their existing names: `contract`, `gitleaks`, `sbom`,
`codeql (javascript)` and the CodeQL App's `CodeQL`. They must complete on the
PR revision; do not substitute manually posted statuses. PR quality checks
run on all target branches to support stacked changes and on forks with read
permissions. No model credentials or runtime App keys are used.

## Reproduce locally

From the repository root, with Python 3, Node.js 22, Go (version in
`runtime/k8s/go.mod`), Bash, curl and shellcheck:

```bash
python3 -m venv /tmp/ai-sdlc-quality-venv
source /tmp/ai-sdlc-quality-venv/bin/activate
python3 -m pip install -r tools/quality-requirements.txt
bash tools/test-contracts.sh
node --test scripts/security-log.test.js
python3 -m unittest discover -s runtime/k8s/tools -p 'test_*.py' -v
bash tools/actionlint.sh
bash tools/gitleaks.sh git . --redact
cd runtime/k8s
go build ./...
go vet ./...
go test ./...
```

To include persistence tests, provision a **fresh disposable PostgreSQL 17
database**, export `AI_SDLC_TEST_DATABASE_URL`, then run `go test -p 1 ./...`
from `runtime/k8s`. Use a new database on every invocation: fixtures share
stable IDs and are not designed for concurrent package execution or reuse.
CI provisions a fresh service for every run. Without the variable, database
tests skip; a green local unit run alone is not persistence evidence.

`Migrate` records migration file names only. When a database is reused anyway
(for example across SQL mutation checks), the shared fixture
(`internal/testsupport`) keeps the embedded migration catalog digest as the
database comment and recreates the `public` schema when the catalog differs,
so a changed migration is applied. Tests that open the database without that
fixture do not do this: for them, use a new database after changing a
migration.

CodeQL and SBOM evidence are produced by the SHA-pinned actions. Download the
SBOM from the run's artifacts and review the Code scanning results before
merging. Security-log signing publishes only log attestations and does not
grant the QA jobs release, deployment, or AI-SDLC orchestration permissions.
