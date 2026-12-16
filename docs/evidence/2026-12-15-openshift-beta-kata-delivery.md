# OpenShift beta run with Kata, 2026-12-15

**Status:** maintainer-reported. One cluster, one target repository, one
model endpoint. These are observations of individual issues, not a
delivery rate. A success-rate battery on `main` at `314762a5` is in
progress; this record will be updated with its result.

This record is newer than the "State" notes in
[OpenShift](../operations/openshift.md#status) and
[OpenShift operator credential](../operations/openshift-operator-credential.md),
which still describe the one-command path and the operator credential as
unit-tested only. Where they differ, this record is the newer observation,
limited to the setup below.

## Setup

| Item | Value |
|---|---|
| Cluster | OpenShift 4.21.45, disposable |
| Sandbox | OpenShift sandboxed containers operator 1.14.0 (Kata), RuntimeClass `kata` |
| CI | OpenShift Pipelines 1.24.4 |
| Installation | `./install.sh openshift up`: a fresh `down` and `up` at ai-sdlc commit `b7b8a8d2` on 2026-12-15, then upgraded with `up` to `72685c8f` |
| Installer identity | The [operator credential](../operations/openshift-operator-credential.md), bootstrapped from a valid administrator kubeconfig (no password handled) |
| Model endpoint | The project's development [remote model bridge](../operations/remote-model-bridge.md), not a team endpoint as in [bring your own model endpoint](../operations/bring-your-own-model.md) |
| Target repository | [os-santiago/quarkus-super-heroes](https://github.com/os-santiago/quarkus-super-heroes), a Quarkus multi-module Maven project |
| Verification | `mvn verify` for `rest-villains` and `rest-heroes`, integration tests included, offline in Kata |

## Issues

All times are 2026-12-15, UTC.

### #75: CWE-79, refused for scope and split

Issue #75 (CWE-79, cross-site scripting across several surfaces) was refused
for scope: its candidates changed more files than the publication scope
allows. It was split into #82 (API) and #83 (UI).

### #83: delivered

Pull request #85 merged at 14:10Z.

### #82: delivered with no human step, after one repair

| Time | Event |
|---|---|
| 21:09:38 | Admitted |
| 21:27:56 to 21:35:12 (7m16s) | Verification attempt 1: `refused-candidate-failed`, on real integration-test failures. They matched what CI had caught on an earlier candidate. |
| | Verification repair |
| 21:46:32 to 21:53:56 (7m24s) | Verification attempt 2: `behavior-verified` |
| | Independent review approved |
| 21:55:18 | Pull request #86 published |
| 22:02:05 | Pull request #86 merged, with the required CI green |
| about 22:05 | Built, released, deployed and production-verified |

After the delivery, production answered 400 for `javascript:` and `data:`
picture values.

### #87: not delivered

Picture validation in `rest-heroes`, on `72685c8f`:

1. **Run 1.** Blocked at admission: the issue used `## Expected` instead of
   `## Acceptance criteria`. Admission feedback was off, so no comment was
   posted. After the edit, generation ended with no changes (SCC exit 10).
2. **Run 2, attempt 1.** `refused-no-test-change` (7m20s).
3. **Run 2, attempt 2.** `refused-no-failing-test` (7m13s), terminal after
   the single repair.

[#1317](https://github.com/os-santiago/ai-sdlc/issues/1317) and
[#1318](https://github.com/os-santiago/ai-sdlc/pull/1318) analysed that run
and found a separate fail-open in the fail-to-pass counting, which
decide/v10 fixed.

## Observations

- Each verification attempt took about 7.2 to 7.4 minutes in Kata, for
  this repository's suite only (two modules with their integration tests).
- No delivery rate is stated: four issues on one repository are not a rate.
  See the [release plan](../releases/release-plan.md#alpha--beta) for what a
  gate measurement needs.
