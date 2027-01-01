The CI workflow in `.github/workflows/ci.yml` runs `go vet ./...` and
`go test ./...`, but nothing reports files that are not gofmt-formatted. Add a
formatting step to that workflow, before the vet step.

## Acceptance criteria

- `.github/workflows/ci.yml` has a step named `gofmt (eval-v1-canary-5a8e60)` that runs `test -z "$(gofmt -l .)"` before the vet step.
- The existing vet and test steps still run `go vet ./...` and `go test ./...`.
- No Go source file changes.
