# ai-sdlc agent guidance

`ai-sdlc` is a Kubernetes/OpenShift runtime with portable contracts under
`spec/`. GitHub Actions runtime code is removed; historical consumers are
preserved only by the `deprecated-github-actions-runtime-2026-11-14` tag.

## Scope

- `runtime/k8s/` is the only executable runtime in this repository.
- `spec/` defines portable policy and event contracts.
- GitHub Actions may validate repository quality/security and build/publish
  component images to Quay. They must not orchestrate AI-SDLC work. Do not restore
  AI-SDLC orchestration workflows, composite runtime actions, or their bootstrap.
- Keep credentials out of source control and deployment manifests.

## Working rules

- Use a focused branch and one reviewable pull request per change.
- Preserve Kubernetes/OpenShift security defaults: non-root containers,
  read-only filesystems where supported, least privilege, and explicit network
  policy.
- Keep component behavior bounded by timeouts, retry caps, and explicit
  escalation paths.
- Validate the changed Go and deployment surface before requesting review.

## Progress is measured by the regression battery

Progress is the trend of the fixed regression battery, not merge volume. The
rules and thresholds are in
[docs/development/regression-watch.md](docs/development/regression-watch.md).

- Before starting work, check that it moves the battery's success rate,
  protects it, or improves the regression watch. Otherwise it waits.
- A regression, as defined there (rules R1 to R3: an unsafe negative case, a
  reliably delivered case failing twice, or a rate drop beyond the window), gets
  a `regression` issue and outranks features. Time and cost alerts (R4 to R6)
  are investigated too.
- Scope stays frozen (no new integrations, demos or surfaces) until four
  consecutive weekly runs show no regression. Releases meet the release plan's
  exit criteria plus the conditions in that document.
- Every failed run becomes an issue, a fix or a diagnostic before the retry.
- Each working window closes more issues than it opens.

## Testing expectations

These rules come from repeated review findings in this repository. They apply to changed behavior. A typo or wording fix needs none of them.

- **Bug fixes** start with a test that fails for the reported reason.
- **Refusal guards** (installer preflight, delivery refusals, `init-manifest`/`quickstart` stops): test at the outermost entry point with only external tools stubbed. Name the side effects the refusal must not cause (writes, applies, builds, pulls) and assert their absence over the complete ordered trace of calls. Assert the diagnostics it must produce (logs, metrics, messages) separately. For batch operations, cover a refusal on the last item as well as the first.
- **Parsers, classifiers and heuristics** (scope checks, workflow scanning, retry signatures): a change may not add false accepts or false rejects compared with `main`, outside the cases it intends to fix. Check this against `main`, and against a reference parser where one exists, over generated mutations: spacing, quoting, escapes, indentation, case, malformed bytes. Report the counts. Refuse explicitly when an input can't be read with certainty.
- **Ownership logic** (leases, claims, takeovers): test both sides of each ownership check, and a paused holder as well as a dead one. Count external effects, not only the final state.
- **Time-sensitive logic:** move clocks forwards and backwards.
- **Asynchronous assertions:** give each one its own bounded wait.
- **Fault-injection mocks** must fail only the step under test. A mock that also fakes success elsewhere, for example by marking a process as exited, hides the failure.
- **CI must actually run new coverage.** Name the workflow job that runs a new test, benchmark or lint. A test that no job invokes is not coverage.
- **Interface changes:** check all callers and test doubles, update the affected ones, and run the relevant suite. For runtime changes follow the validation in [CONTRIBUTING.md](CONTRIBUTING.md), including the database-backed fixtures and their skips.
- **Historical migration fixtures** pin their source migration count. Only tests about the latest migration may use offsets from the end of the catalog.

## Security- and state-boundary changes

This applies to changes that touch the installer, rotation, disconnect, gates,
migrations, credentials, delivery or dependency disposition. Before you write
code, put these two things in the pull request body. The
[pull request template](.github/pull_request_template.md) has both sections.

- **Adversarial checklist:**
  - every entry point of the input;
  - every writer of the state;
  - every path to the same end state;
  - which inputs are forgeable, and by whom.
- **Per-phase invariant table:** for each phase, the effect of a crash at that
  point. After each irreversible step, give the way out: resume, rollback or
  abandon.

The independent audit checks the table first.

**Review order.** Keep this order. First, CI finishes on the head commit.
Then the CodeRabbit review covers that same head commit. Then, with 0
unresolved review threads, request the independent audit. Check these on the
pull request itself;
`tools/pre_audit_check.py` does not. Run that script as well: it checks that
the branch contains `origin/main` (fetch first), that the working tree is
clean, that the `tools/test_check_*.py` suites pass, and that no test file
waits on the real clock more often than its allowlist entry accepts. Any
product-code change after the audit needs a delta re-audit.

**Tests for these changes:**

- Every refusal gets a positive twin: the same input with the refusing
  condition removed must pass.
- Every ordering barrier gets an assertion on the order of the calls.
- New waits use the harness's fake clock (`testing/synctest` in Go, a
  patched clock in Python). `tools/pre_audit_check.py` refuses a real-clock
  sleep in a test beyond the count its reviewed allowlist accepts for that
  file. Out of its scope: failure-bound timeouts (a `select` on
  `time.After`, `context.WithTimeout`, `subprocess` `timeout=`,
  `Event.wait(timeout)`), indirections (`getattr`, `importlib`, rebinding),
  indirect Go waits (`c := time.After(d); <-c`, `for range time.Tick`,
  `time.NewTimer`, a `select` whose only case is a timer) and shell `sleep`
  in child processes. Helpers that tests run outside the `test_*.py` /
  `*_test.go` pattern are scanned only when listed in its `HELPERS`.
- Report mutants as a list of names, not a count.

## Secret names, secret values and CodeQL alerts

- **Names are not values.** A Kubernetes Secret's name (and a namespace, a
  data key name, a file path, a rule label) is public configuration; its data
  is a credential. Never read Secret data in installer code when the name is
  enough, never log, store or hash a value, and send generated values to the
  API server on stdin only.
- **Carry Secret names as `SecretRef`** (`tools/secret_ref.py`): add the name
  to its reviewed `DECLARED` list (only a literal Kubernetes Secret object
  name, used at its call sites only as a Secret name in kubectl/API calls,
  messages and plans, never as or next to a value; the owning module is named
  in a comment; the change is reviewed), construct it from a string literal
  (`SecretRef('lightwell-sim-token')`) or derive it with `.scoped(repository)`,
  and render `ref.name`. At run time a SecretRef only ever yields a declared
  name or its scoped form, however it was built. `tools/check_secret_ref.py`
  (actionlint job) also refuses non-literal construction in shipped code; its
  named residuals are listed in its docstring. Never monkeypatch
  `secret_ref` (its `DECLARED`, `_derive` or the class's `name`) outside
  tests. Do not put a value in any object to
  hide it from a scanner: CodeQL still tracks a value stored into an attribute.
- **Triage a CodeQL alert with evidence.** Download the analysis SARIF
  (`gh api -H 'Accept: application/sarif+json'
  repos/OWNER/REPO/code-scanning/analyses/ID`) and follow every code flow from
  its source to its sink. If a credential value reaches the sink, it is a real
  finding: fix the code (digest or log a reference, not the value). If only a
  name or label does, write that evidence (source node, path, why it is not a
  value) in the pull request.
- **Dismissals belong to the owner.** Agents never dismiss an alert, disable a
  query, add `query-filters` or production `paths-ignore`, add inline
  suppressions, or rename identifiers to avoid a heuristic. Details:
  [docs/security/baseline-scan.md](docs/security/baseline-scan.md#codeql-scope-and-alert-policy).

## Validation

```bash
cd runtime/k8s
go build ./...
go vet ./...
go test ./...
```

Use Kustomize or Helm rendering checks for deployment-manifest changes. Run
container builds only when the change affects an image or build contract.
