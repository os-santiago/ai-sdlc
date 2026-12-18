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

## Testing expectations

These rules come from repeated review findings in this repository. Apply them before requesting review.

- **Bug fixes** start with a test that fails for the reported reason.
- **Refusal and zero-write guards** (installer preflight, delivery refusals, `init-manifest`/`quickstart` stops): test at the outermost entry point with only external tools stubbed. Assert the complete ordered trace of calls and that nothing was written, including when the refusal comes from the last module rather than the first.
- **Parsers, classifiers and heuristics** (scope checks, workflow scanning, retry signatures): a change must never be worse than `main` for any input. Compare against `main`, and against a reference parser where one exists, over generated mutations (spacing, quoting, escapes, indentation, case, malformed bytes). Refuse explicitly when an input can't be read with certainty.
- **Leases, claims, retries and time:** test both sides of each ownership check, a paused holder as well as a dead one, and clocks moving in both directions. Count external effects, not only the final state.
- **Fault-injection mocks** must fail only the step under test. A mock that also fakes success elsewhere, for example by marking a process as exited, hides the failure.
- **CI must actually run new coverage.** Name the workflow job that runs a new test, benchmark or lint. A test that no job invokes is not coverage.
- **Interface changes:** update every caller and test double, then run the full suite below, not only the focused package.
- **Historical migration fixtures** pin their source migration count. Only tests about the latest migration may use offsets from the end of the catalog.

## Validation

```bash
cd runtime/k8s
go build ./...
go vet ./...
go test ./...
```

Use Kustomize or Helm rendering checks for deployment-manifest changes. Run
container builds only when the change affects an image or build contract.
