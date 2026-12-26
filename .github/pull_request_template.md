## Summary

<!-- What changes, and why. Link the issue: "Closes #N". -->

## Validation

<!-- Commands run and their results. Name the CI job that runs any new test. -->

## Adversarial checklist

<!-- Required before code for installer, rotation, disconnect, gates, migrations,
credentials, delivery and dependency-disposition changes (AGENTS.md).
Delete this section and the next one for other changes. -->

- Entry points of the input:
- Writers of the state:
- Paths to the same end state:
- Forgeable inputs, and by whom:

## Per-phase invariants

| Phase | Effect of a crash here | Irreversible? | Way out (resume / rollback / abandon) |
| --- | --- | --- | --- |
|  |  |  |  |

## Before the independent audit

- [ ] CI finished, the CodeRabbit review covers the head commit, 0 unresolved threads
- [ ] `python3 tools/pre_audit_check.py` passes (after `git fetch origin main`)
