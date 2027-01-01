# Capability matrix

What ai-sdlc does today, how general each capability is, and what remains
unproven. "Generic" means it works for a repository without code changes.
Every candidate must pass behaviour verification, so "Generic" for planning or
generation does not mean a new issue can complete the loop yet.
Milestones refer to the [roadmap](roadmap.md). Last reviewed 2026-11-21 (alpha).

| Stage / capability | Status | Notes |
|---|---|---|
| Issue intake (authorized label event) | Generic | Authorized actor IDs are configured per installation. |
| Admission (reviewable criteria, proposed revision) | Generic | Rejects unreviewable criteria and proposes a ready revision. |
| Planning and work items | Generic | |
| Generation through a model service | Generic | The bundled agent CLI (Codex) by default, or one OpenAI-compatible endpoint selected at installation (`--model-upstream`): plain HTTP to a private address, or HTTPS to a DNS name on port 443 with an optional bearer token (`--model-credential-file`); `./install.sh local` then needs no Codex login (the prepared Konflux path still does). A host relay covers other services. The Anthropic adapter exists but is not selectable at installation. A startup benchmark derives timeouts. The generator's workspace cannot build or run the repository's tests; the default budget (24 steps, 600 s, selectable at installation up to 1,800 s, and up to 32 steps with an OpenAI-compatible endpoint) is still exhausted in a share of runs. Each answer is limited to 4,096 tokens by default; with an OpenAI-compatible endpoint the installation can select up to 8,192, enough to rewrite most publishable files in one answer (about 26 KB of source code). |
| Behaviour verification | Generic (alpha) | `repository-tests/v1`: the repository's own test command runs on the base, cross (base plus the new tests) and candidate trees in offline gVisor pods, with the toolchain image pinned by the project manifest. A JUnit report gives per-test evidence; without one the decision is *weak* and the reviewer judges it. The two reference repositories keep their embedded oracles. |
| Independent review | Generic | Read-only reviewer bound by a guarded answer contract. |
| Bounded repair after review | Generic (opt-in) | One repair attempt from the original authority. |
| Publication (pull request) | Generic (alpha) | Allowed paths and limits from the project manifest; the authority policy binds the manifest's digest. |
| Gated merge | Generic (alpha) | Required checks, strict checks, resolved threads and zero approvals from the manifest's merge section; the installer creates the native rule. Base branch `main` only. |
| Signed build | **Project-specific** | Tekton PipelineRun with a fixed script for the reference project. Single-use build slots, and only one is provisioned by default (M3, [design](architecture/build-slot-provisioning.md)). |
| Provenance verification | Generic mechanism, project-bound policy | Tekton Chains signature and attestation in the managed registry. The policy names the reference compiler (M3). |
| Promotion, deployment, health, production record | **Project-specific** | Deploys the reference console application only (M3). |
| Generic delivery (build, release, deploy, production verification) | Generic (alpha) | Opt-in delivery controller (`--delivery`) for a project manifest's `delivery` section. It builds each changed module with the `ai-sdlc-maven-image` Tekton pipeline (Maven modules on a pinned runtime base), verifies the image in the pinned in-cluster registry, patches the module's Deployment conditionally, verifies the rollout by pod image digest, runs HTTP smoke checks and rolls back once. The release record is **unsigned**, and there is no provenance or promotion policy. One delivery at a time; plain-HTTP registry. Tested with fakes and a real journal; the live end-to-end run is still pending ([delivery controller](operations/delivery-controller.md)). |
| Installation (maintenance mode) | Generic | `./install.sh local` on kind, Linux amd64. |
| Installation (delivery) | One command for the inner loop | `./install.sh local … --project-manifest … --model-upstream …` (first run creates the merge rule and asks for its ID). The outer loop still needs separate reviewed transitions (M2, M3). |
| Upgrades | Bespoke per change | Closed, journaled transitions. The closest to generic is `release-refresh` (images only). Existing installations cannot yet apply migration 0038 (the tools fail closed) (M2). |
| Approval windows | Expire (12 to 24 h) | Renewal needs reviewed documents and a newer publication (M2). |
| Retry after a fail-closed stop | Partial | Inner loop: removing and re-adding the trigger label plans a new work item with a fresh execution. Outer loop: build and provenance are one attempt per merge (M2). |
| Operator visibility | Limited | Several components log "stopped safely" without a reason (M2). |
| Platforms | kind on Linux amd64; OpenShift inner loop (preview) | Build slots use node tmpfs mounts through the container runtime, the registry is a managed local one, and installation needs host access. On OpenShift Local, one issue was delivered end to end with `install.sh local --platform openshift`, but without a kernel sandbox (`crun`); Kata is not yet evaluated (M5). Remote clusters are not validated. |

## Proven so far

- A repository that is not a reference project went from one authorized issue
  label to a merged pull request, using only a reviewed project manifest: its
  own tests verified the change offline and an independent review approved it
  ([evidence](evidence/2026-11-21-generic-inner-loop-e2e.md)).
- On a reference project, a single issue event drove the loop through a merge
  and a signed build; provenance and deployment have not yet completed in one
  run ([evidence](evidence/2026-11-20-issue-only-e2e.md)).
- Every observed stop was fail-closed, with retained evidence.

## Not yet proven

- Success rate, cost and lead time over a corpus of issues (M4; the alpha
  evaluation battery is in progress).
- Repositories with dependencies or builds beyond a small module.
- OpenShift (M5) and remote clusters.
- Repeated, continuous operation over many issues.
- A complete run through provenance, deployment and a production record.
