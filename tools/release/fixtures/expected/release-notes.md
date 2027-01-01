# ai-sdlc v0.2.0-beta.2 (pre-release)

Daily pre-release of ai-sdlc from `main` at `5cc977d7965a82433c9ced6ad410600a5dc3e63e`, validated end to end on 2026-12-27.

This is a **pre-release for evaluation on disposable clusters**. It is not a production-supported release.

## Highlights

- The home repository is a database record (#1813).
- Dependency advisories are authorized at intake (#1811).

## Validation

| Item | Result |
| --- | --- |
| Revision | 5cc977d7965a82433c9ced6ad410600a5dc3e63e (the release commit) |
| Validated on | 2026-12-27 |
| Cluster | single-node OpenShift, openshift-4.21 |
| Install | upgrade from v0.2.0-beta.1: pass in 734 s |
| Flow | fix lane: pass after 1 attempt |
| Stop reason | none |
| Flow time | 1,372 s over 6 stages |
| Model | 87 calls, 1,843,210 input tokens, 61,877 output tokens |
| CI | all 8 check runs green, 2 container images built and signed |

| Stage | Seconds |
| --- | ---: |
| admission | 41 |
| generation | 512 |
| verification | 438 |
| review | 196 |
| merge | 64 |
| production-verification | 121 |

## What changed since v0.2.0-beta.1

6 changes on `main` (v0.2.0-beta.1..5cc977d7965a).

### Features

- feat(release): daily release notes as code (#10)

### Fixes

- fix: escape \<script\>alert("x")\</script\> \& \<img src=x onerror=y\> \`tick\` \*bold\* \[a\](b) \|pipe\| (#11)

### Documentation

- docs(release): the daily release runbook (closes #9) (#14)

### Maintenance

- chore(deps): bump `@types/node` and `@vitejs/plugin-react` (#12)

### Other changes

- Refuse a candidate with red checks (#13)
- Direct commit without a pull request number (5309192670c1)

## Known limitations

- This is a daily pre-release for evaluation on disposable clusters. It is not a production-supported release, and there is no upgrade promise between pre-releases.
- Validated on one single-node OpenShift cluster with one flow lane; that is an observation, not a delivery rate.

## Upgrade

- Run ./install.sh openshift up --config FILE from a checkout of this tag, with no flows in progress.

## Install and give feedback

- Beta testing guide: docs/beta-testing.md in the source at v0.2.0-beta.2
- One-line bootstrap: `curl -fsSL https://github.com/os-santiago/ai-sdlc/releases/download/v0.2.0-beta.2/get.sh | bash -s -- quickstart`
- Verify the bootstrap: cosign verify-blob with get.sh.sigstore.json (docs/quickstart.md#verifying-the-signatures)
- Give feedback: https://github.com/os-santiago/ai-sdlc/issues/new?template=beta-feedback.yml
- Report a bug: https://github.com/os-santiago/ai-sdlc/issues/new?template=beta-bug.yml
