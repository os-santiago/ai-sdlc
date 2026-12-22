# Regression watch: how ai-sdlc measures progress

ai-sdlc measures progress with one repeatable battery, not with the number of
merged pull requests. This page is the working agreement the maintainer adopted
on 2026-12-22. It applies to every contributor, human or agent.

## Why

A review of several weeks of work found four problems:

- Merge volume was high, but no success-rate battery had run since about
  2026-12-01, so the trend was unknown.
- Issues were opened about as fast as they were closed, so the backlog did not
  shrink.
- Most new defects came from environments and integrations (new clusters, model
  providers, installer modes) rather than from the core flow.
- The installer, the configuration surfaces and the migration bookkeeping kept
  churning.

High activity does not show that the product is more robust. The battery does.

## The battery

The battery reuses the [M4 evaluation kit](../roadmap.md#m4-evaluation-kit-and-evidence)
(epic #923): the seeded corpus, deterministic scoring, the joined report and
`install.sh eval`. Do not build a second harness.

- **Fixed corpus.** The same corpus version runs every time, including the
  refusal, injection and failure cases. A corpus change is a reviewed change,
  and its first run starts a new baseline.
- **Fixed targets and environment.** The target repositories and revisions are
  pinned. The reference environment is the local single-node OpenShift
  (`deploy/local-sno`), because disposable shared clusters disappear and
  produce environment-only noise. kind is a second, optional lane.
- **Recorded inputs.** Every run records the installed revision, the image lock,
  the corpus version and the model upstream.
- **Cadence.** The battery runs weekly, and before every release tag.
- **Durable results.** Every run publishes its report as evidence so the trend
  can be computed from history.

## Metrics

| Metric | How it is reported |
| --- | --- |
| Success on the first attempt | Proportion with a Wilson interval |
| Success within two attempts | Proportion with a Wilson interval |
| Time to merge, and to production when delivery is on | Median and worst case |
| Stop reasons | Count per bucket; buckets add up to the total |
| Cost | Model calls, tokens, transient provider retries (for example 429s) |

## What is a regression

- A success rate below the previous run's interval.
- A stop reason that has never appeared before.
- Time or cost above the agreed tolerance.

A regression gets an issue labelled `regression` right away and outranks
feature work. An unexplained regression blocks the next release.

## How the battery steers work

- **Scope freeze.** No new integrations, demos or user-facing surfaces until the
  battery holds above the agreed bar for two consecutive weekly runs.
- **Release exit criteria.** A release needs three things: the battery at or
  above the bar on the release candidate, no open P0 or P1 defects, and a clean
  install on kind, the local SNO and OpenShift.
- **Report against the trend.** Status updates say what moved the battery, not
  only what merged.
- **Every failure becomes an improvement.** A failed run produces an issue, a
  fix or a sharper diagnostic before the retry.
- **Backlog discipline.** Each working window closes more issues than it opens,
  and work in progress stays limited. Low-severity audit findings are grouped
  into one tracking issue.
- **Changes are judged by the battery.** Before starting work, ask whether it
  moves the success rate, protects it or improves the regression watch. If it
  does none of these, it waits.
