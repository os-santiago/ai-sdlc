# Delivery roadmap: autonomous coverage

This document extends the [v1 roadmap](roadmap.md) with the long-term delivery
target, an honest assessment of where ai-sdlc stands against it, and the
phases that lead there. The v1 milestones (M0 to M5) and the v1.1 outer loop
(M3) remain the foundation; the phases below build on them.

## Target

1. **Software development:** ai-sdlc delivers, as a fully autonomous flow, at
   least **90%** of the software development cases found in the main business
   scenarios of the market, weighted by how often each case occurs.
2. **Vulnerability remediation:** ai-sdlc gives **100%** of the vulnerabilities
   it receives a correct, evidenced terminal disposition, without human
   intervention.

"Fully autonomous" means from an authorized request to a verified change in
production, with every gate decided by policy as code and every step
auditable. Human approval remains where a declared policy requires it; it is
never an unplanned manual step.

### What 100% remediation means

Fixing every vulnerability is not possible: some have no upstream fix. The
target is therefore that every intake reaches exactly one of these terminal
dispositions, autonomously and with evidence:

| Disposition | Evidence |
|---|---|
| Fixed and in production | Merged change, verification result, deployment and production record |
| Not affected (VEX `not_affected`) | A verifiable justification: component not present, vulnerable code not reachable, or not exploitable in this configuration |
| Mitigated | The applied mitigation and how it was verified |
| Escalated | Why no autonomous disposition is possible (for example, no fix exists and no mitigation applies) |

## Where we stand (2026-12-24)

**Coverage against the target has not been measured yet.** There is no
catalog of market scenarios and no battery that runs it, so no coverage
percentage can be claimed. What has been demonstrated is that the autonomous
flow works end to end in bounded scenarios:

| Evidence | Result |
|---|---|
| [Evaluation batteries 41 to 46](evidence/2026-11-26-claude-cli-agent-experiment.md) (2026-11-27, two sample repositories) | 57 of 58 issues delivered within two attempts, 49 of 58 on the first attempt |
| Reference API and UI changes (2026-12-05, quarkus-super-heroes [#23](https://github.com/os-santiago/quarkus-super-heroes/issues/23) and [#21](https://github.com/os-santiago/quarkus-super-heroes/issues/21)) | Delivered to production unattended |
| Reference endpoint with persistence and tests (2026-12-07, [#27](https://github.com/os-santiago/quarkus-super-heroes/issues/27)) | Delivered |
| Simulated vendor advisory, CSAF/VEX ([vulnerability intake](architecture/vulnerability-intake.md), 2026-12-07, [#31](https://github.com/os-santiago/quarkus-super-heroes/issues/31)) | Fix merged 23 minutes after the intake filed the issue; main-branch pipeline green about 30 minutes after it |
| Adoption scenarios (2026-12-08, [#33](https://github.com/os-santiago/quarkus-super-heroes/issues/33) and [#35](https://github.com/os-santiago/quarkus-super-heroes/issues/35)) | A bug fix and a dependency upgrade delivered |
| Single-node OpenShift, first run with engine telemetry (2026-12-24, [#120](https://github.com/os-santiago/quarkus-super-heroes/issues/120)) | Delivered, after at least one generation was lost to the environment ([#1703](https://github.com/os-santiago/ai-sdlc/issues/1703)) |
| [Vulnerability-remediation battery 1](evidence/2026-12-24-vulnerability-remediation-battery-1.md) (2026-12-24, four seeded cases: code CWE, Maven dependency, not affected, already fixed) | 0 of 4 correct dispositions. The two change cases were lost at verification when the verifier's own import bound expired ([#1731](https://github.com/os-santiago/ai-sdlc/issues/1731), fixed in [#1737](https://github.com/os-santiago/ai-sdlc/pull/1737)). The two no-change cases made no change but ended as generation failures ([#1732](https://github.com/os-santiago/ai-sdlc/issues/1732)) |

On a five-stage scale, ai-sdlc is between stages 2 and 3:

1. Prototype: done.
2. Autonomy demonstrated in bounded scenarios: done.
3. Autonomy measured and reliable: starting. Engine telemetry (run metrics,
   evaluation report, factory efficiency panel) has landed; the recurring
   regression battery is not running yet.
4. Broad scenario and technology coverage: not started.
5. Fully autonomous, policy-governed delivery: not started.

### What we have learned

1. **Reliability, not code generation, is the current bottleneck.** Recent
   failures came from the environment, not from the model's ability to solve
   the task:
   - model provider throttling (HTTP 429 and 502);
   - a worker that read its service account token once per generation, so
     the token expired mid-run and a passing build result was lost
     ([#1703](https://github.com/os-santiago/ai-sdlc/issues/1703));
   - model service addresses that drift outside an egress allowlist
     ([#1264](https://github.com/os-santiago/ai-sdlc/issues/1264));
   - a model availability probe that failed on one slow response
     ([#1696](https://github.com/os-santiago/ai-sdlc/issues/1696));
   - CI jobs running at their time limit
     ([#1708](https://github.com/os-santiago/ai-sdlc/issues/1708)).
2. **First-attempt yield lags final delivery.** Repairs
   recover the change, but each lost generation costs time and tokens.
3. **Cost was not measurable until now, and the first measurement is
   incomplete.** Engine self-reported usage is well below the gateway's counts
   ([#1704](https://github.com/os-santiago/ai-sdlc/issues/1704)), and attempts
   stopped by the launcher were invisible until
   [#1702](https://github.com/os-santiago/ai-sdlc/issues/1702).
4. **Deterministic mechanisms beat generative ones where both apply.** Pins,
   lock files and structured editors (for example, the Maven update path) are
   more reliable than a model edit. Generative AI is reserved for changes that
   need it.
5. **Delivery has been single-repository.** The first sequential repository
   rotation steps have landed
   ([epic #1639](https://github.com/os-santiago/ai-sdlc/issues/1639));
   parallel multi-repository delivery is still ahead.

## Phases

**Priority: vulnerability remediation first.** Security needs are the
strongest driver for adoption, so remediation scenarios lead every phase:

- the Phase A catalog and battery start with the vulnerability classes, and
  development scenarios are added after them;
- Phase B reliability work is ordered by its impact on remediation runs;
- Phase C starts as soon as its first class has a seeded battery case. It
  does not wait for Phase A to finish the development catalog.

Phases A and B run in parallel and come first otherwise: without a catalog
and a battery no coverage can be claimed, and today the failures come from
the environment. Phase D follows Phase C.

### Phase A: Measure

- **Scenario catalog** with three axes, each cell backed by real reference
  repositories:
  - business scenario: CRUD services, integrations, reporting, workflows and
    business rules, public APIs, user interfaces;
  - change type: feature, bug fix, refactor, schema migration, API contract
    change, infrastructure as code, dependency upgrade;
  - technology: Java (Quarkus and Spring), Go, Node and TypeScript, Python.
- **Vulnerability class catalog first,** with seeded cases for every class in
  Phase C, so the battery measures remediation from its first run.
- **Recurring regression battery** on the single-node OpenShift test bed,
  built on the evaluation kit (M4)
  ([#1645](https://github.com/os-santiago/ai-sdlc/issues/1645), which
  supersedes [#1622](https://github.com/os-santiago/ai-sdlc/issues/1622), then
  [#1624](https://github.com/os-santiago/ai-sdlc/issues/1624)). It reports per
  cell:
  - autonomous delivery rate;
  - first-attempt delivery rate;
  - lead time from request to production;
  - cost per delivered change.

**Exit criterion:** a measured baseline, first for every vulnerability class
and then per development catalog cell, published as an evidence record.

### Phase B: Reliability floor

- Close the known environment failures: token freshness
  ([#1703](https://github.com/os-santiago/ai-sdlc/issues/1703)), the CI time
  budget ([#1708](https://github.com/os-santiago/ai-sdlc/issues/1708)), and
  complete engine telemetry
  ([#1704](https://github.com/os-santiago/ai-sdlc/issues/1704),
  [#1709](https://github.com/os-santiago/ai-sdlc/issues/1709)).
- Tolerate model provider throttling: bounded backoff, queueing, or a
  configured fallback model.
- Model egress that does not depend on resolved addresses staying stable.

**Exit criterion:** across the battery, zero generations lost to the
environment, and at least 80% first-attempt delivery.

### Phase C: Vulnerability remediation at 100%

Deterministic paths first, generative AI only where a code change is needed.

| Vulnerability class | Approach | Status |
|---|---|---|
| Direct dependency with a fixed version (Maven, npm, Go, pip) | Deterministic update and lock refresh | Maven path in progress; others not started |
| Transitive dependency | Deterministic override or parent bump | Not started |
| Container base image | Tag and digest pins with a lint ([#1699](https://github.com/os-santiago/ai-sdlc/issues/1699)) | Pinning in place; automated refresh partly in place |
| Fix requires code changes (breaking API) | Generative change with verification and review | Not started |
| No fix available | VEX `not_affected` with justification, or mitigation, or escalation | Not started |

Intake sources: CSAF and VEX advisories (in place), GitHub security advisories
and Dependabot alerts, and supply-chain exposure ports
([ADR-0007 proposal](https://github.com/os-santiago/ai-sdlc/pull/1556)).

**Exit criterion:** 100% correct terminal dispositions over the seeded
vulnerability catalog, with measured time to disposition per class.

### Phase D: Development coverage toward 90%

- Expand in the order the Phase A baseline shows, largest weighted gaps first.
- Parallel multi-repository delivery.
- Decomposition of large requests into several reviewed changes.
- Database schema migrations and API contract changes as first-class change
  types.

**Exit criterion:** at least 90% autonomous delivery over the catalog, weighted
by the market frequency of each cell.

### Phase E: Fully autonomous, policy-governed delivery

- Merge and deployment decided by declared policy, with every decision
  recorded and auditable.
- Human approval only where a policy requires it, never as an unplanned step.
- The boundary between autonomous and human-approved actions is designed and
  documented, not assumed.

**Exit criterion:** at least 90% of catalog deliveries complete with no human
intervention, with full traceability from request to production.

## Tracking

Each phase is tracked as an epic with its exit criterion. Status per
capability stays in the [capability matrix](capabilities.md); measured results
are published under [evidence](evidence/).
