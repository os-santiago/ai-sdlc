# OpenShift beta run with Kata, 2026-12-15 and 2026-12-16

**Status:** maintainer-reported. One cluster, one target repository, one
model endpoint. These are observations of individual issues, not a
delivery rate. A three-issue battery on `main` at `314762a5` ran on
2026-12-16 and is recorded below.

The "State" notes in [OpenShift](../operations/openshift.md#status) and
[OpenShift operator credential](../operations/openshift-operator-credential.md)
list which parts ran live. Where they differ from this record, this record is
the newer observation, limited to the setup below.

## Setup

| Item | Value |
|---|---|
| Cluster | OpenShift 4.21.45, disposable |
| Sandbox | OpenShift sandboxed containers operator 1.14.0 (Kata), RuntimeClass `kata` |
| CI | OpenShift Pipelines 1.24.4 |
| Installation | `./install.sh openshift up`: a fresh `down` and `up` at ai-sdlc commit `b7b8a8d2` on 2026-12-15, then upgraded with `up` to `72685c8f` and, for the battery, to `314762a5` |
| Installer identity | The [operator credential](../operations/openshift-operator-credential.md), bootstrapped from a valid administrator kubeconfig (no password handled) |
| Model endpoint | The project's development [remote model bridge](../operations/remote-model-bridge.md), not a team endpoint as in [bring your own model endpoint](../operations/bring-your-own-model.md) |
| Target repository | [os-santiago/quarkus-super-heroes](https://github.com/os-santiago/quarkus-super-heroes), a Quarkus multi-module Maven project |
| Verification | `mvn verify` for `rest-villains` and `rest-heroes`, integration tests included, offline in Kata |

## Issues, 2026-12-15

All times in this section are 2026-12-15, UTC.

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
| 22:02:04 | Pull request #86 merged, with the required CI green |
| about 22:05 | Built, released, deployed and production-verified |

After the delivery, production answered 400 for `javascript:` and `data:`
picture values.

The merged commit title ends in `[skip release]`. ai-sdlc puts that marker
in every merge commit title it writes (see
[merge transport](../operations/merge-transport.md)) so that a target
repository's own release workflow does not also release the change. It does
not stop the factory's own production stage: the build, release and
deployment in the table happened after the merge.

### #87: already satisfied, correctly not changed

**Correction, 2026-12-16.** #87 duplicated a change that was already in
`main`: issue #76 (pull request #79, merged 2026-12-14) had added
`maxLength: 2048` and `pattern: '^https?://[!-~]+$'` to the `picture`
property in `rest-heroes/src/main/resources/openapi/openapi.yml`, from which
`rest-heroes` generates its request DTOs with Bean Validation, plus
`HeroPictureValidationTests` expecting 400. The no-change stops were
therefore correct, and the run-2 refusals were the correct gate decisions:
the generator's candidates added nothing because the behaviour already
existed. The issue
was closed as a duplicate of #76.

Picture validation in `rest-heroes`, on `72685c8f`:

1. **Run 1.** Blocked at admission: the issue used `## Expected` instead of
   `## Acceptance criteria`. Admission feedback was off, so no comment was
   posted. After the edit, the generator finished without proposing a change.
2. **Run 2, attempt 1.** `refused-no-test-change` (7m20s).
3. **Run 2, attempt 2.** `refused-no-failing-test` (7m13s), terminal after
   the single repair.

[#1317](https://github.com/os-santiago/ai-sdlc/issues/1317) and
[#1318](https://github.com/os-santiago/ai-sdlc/pull/1318) analysed that run
and found a separate fail-open in the fail-to-pass counting, which
decide/v10 fixed.

## Battery, 2026-12-16

All three issues were labelled `ai-sdlc:shadow` at 03:49:28Z on `314762a5`
(decide/v10). The factory runs one lane per repository at a time, so the
issues ran one after another. Times are UTC.

| Issue | Change | Lane | Outcome |
|---|---|---|---|
| #87 | `rest-heroes` picture URL validation (third run) | 03:50:02 to 03:55:02 | No change proposed, which was correct: the requirement was already delivered by #76 (see the correction above). The lane stopped with no comment on the issue; [#1328](https://github.com/os-santiago/ai-sdlc/pull/1328) then named that stop and added the author comment ([#1327](https://github.com/os-santiago/ai-sdlc/issues/1327)). |
| #88 | `rest-heroes` `otherName` at most 255 characters | 03:55:13 to 04:21:20 (26 min) | Delivered on the first verification attempt. Pull request #90 merged at 04:18:46. |
| #89 | `rest-villains` `otherName` at most 255 characters | 04:24:17 to 04:51:13 (27 min) | Delivered on the first verification attempt. Pull request #91 merged at 04:48:37. |

After each delivery, a create request with a 256-character `otherName` got
`400` ("size must be between 0 and 255") from production. The request is
rejected, so it created no data. `GET /api/heroes/random` and
`GET /api/villains/random` answered `200`.

## Observations

- On 2026-12-15, each verification attempt took about 7.2 to 7.4 minutes in Kata, for
  this repository's suite only (two modules with their integration tests).
- Across both days, six issues ran: four were delivered (#82, #83, #88,
  #89), #75 was refused for scope and split into #82 and #83, and #87 turned
  out to duplicate the already-delivered #76, so its no-change outcomes were
  correct.
- No delivery rate is stated: six issues on one repository are not a rate.
  See the [release plan](../releases/release-plan.md#alpha--beta) for what a
  gate measurement needs.
- A later run of #87 on `248a4d28` (after
  [#1328](https://github.com/os-santiago/ai-sdlc/pull/1328)) stopped as
  `generation-no-change` and posted the stop comment, which already suggests
  closing the issue if the change exists.
