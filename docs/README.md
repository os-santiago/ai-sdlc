# Documentation

Start here:

- **[Beta testing guide](beta-testing.md)**: the entry point for community
  testers of the `v0.2.0-beta.1` pre-release on OpenShift with Kata:
  prerequisites, the first delivery path, a good first issue, what to
  expect (with the [OpenShift beta run evidence](evidence/2026-12-15-openshift-beta-kata-delivery.md)), the
  flow console and factory API, how to report results, known limitations and
  uninstall.
- **[Quickstart in one command](quickstart.md)**: the primary way to try
  AI-SDLC. A pinned, verified one-line bootstrap (`get.sh`), then
  `./install.sh quickstart` checks the host, writes a reviewed configuration,
  plans, installs, records the merge rule ID and prints the next steps;
  `./install.sh console` and `./install.sh uninstall` reach and remove an
  installation. With prerequisites, prompts, estimated timings and
  troubleshooting.
- [Bring your own repository](bring-your-own-repository.md): generate and
  review a project manifest for your repository, make its verification run
  what the required CI check runs, fill the dependency cache, and the scope
  limits, with two measured public examples.
- [Sample target](sample-target.md): `./install.sh sample-target` copies a
  small sample repository with its manifest and label, and
  `./install.sh first-issue` prints (or with `--yes` files) a ready first issue.
- **[Regression watch](development/regression-watch.md)**: how progress is
  measured. A fixed regression battery on the M4 evaluation kit runs weekly and
  before every release, the regression rule, the scope freeze and the release
  exit criteria.
- [Strategic principles](architecture/strategic-principles.md): the five
  architectural commitments every component and change is judged against, and
  the [principles audit and development plan](architecture/principles-audit-2026-11-24.md).
- [Installation modes](architecture/installation-modes.md): how kind, OpenShift,
  quickstart and the side stacks share one installer base, where they diverge
  today, the migration plan of epic #1597 and the contract tests that keep the
  modes coherent.
- [Capability matrix](capabilities.md): what is generic, project-specific or not
  yet proven.
- [Roadmap](roadmap.md): the path to an adoptable v1.
- [Delivery roadmap](delivery-roadmap.md): the autonomous coverage target, where ai-sdlc stands, and the phases toward it.
- [Release plan](releases/release-plan.md): where AI-SDLC stands and the exit
  criteria for Beta, Release Candidate and General Availability.
- [Daily pre-release](operations/daily-release.md): versioning, the candidate
  rule, the validation gate, what blocks a release, and how to write the notes
  and summary deck with `tools/release/daily_release.py` and publish.
- [Latest end-to-end evidence](evidence/2026-11-20-issue-only-e2e.md).
- [Evaluation harness](operations/evaluation-harness.md): delivery rates per
  repository and model path, with 95% intervals and the Beta gate check.
- [Evaluate](evaluate.md) (draft): `./install.sh eval` runs the corpus on
  fresh per-run repositories and clusters and writes the joined report, from
  one configuration file.
- [Runtime upgrades and installation details](operations/runtime-upgrades.md).
- [Quickstart timed run](operations/quickstart-timed-run.md): the A14
  checklist for timing the quickstart on a clean machine (not yet run).
- [Bring your own model endpoint](operations/bring-your-own-model.md): the
  required model step. What a team's endpoint must offer (OpenAI-compatible,
  HTTPS on 443 with a public certificate, bearer token), supported providers,
  credential rotation, egress, size and time limits, and troubleshooting.
- [Expose the local model service to a remote cluster](operations/remote-model-bridge.md):
  publish the agent-CLI model service on a public HTTPS name for a remote
  (OpenShift) cluster, with router, firewall, CGNAT, rotation and teardown steps.
- [Local Single Node OpenShift](operations/local-sno.md): a full SNO in a
  libvirt/KVM VM through the agent-based installer, with split DNS, LVM
  Storage (RWO), a scoped NFS RWX class and owned-only teardown.
- [Installation doctor](operations/doctor.md): `./install.sh doctor`, a
  read-only JSON health report of a local installation with stable reason codes.
- [Local evaluation troubleshooting](operations/local-evaluation-troubleshooting.md):
  a kind cluster that lost egress after a firewall or VPN change, how the doctor
  detects it and how to restore it.
- [Intake backoff](operations/intake-backoff.md): why an incomplete intake scan
  waits before the next one, the named failure steps, and the audited
  `reset-backoff`.
- [One lane per repository](operations/repository-lanes.md): why intake holds
  a second eligible issue of a repository until the earlier lane is terminal,
  how a hold shows in logs, the flow console and metrics, and how to release
  or turn it off.
- [Repository readiness](operations/repository-readiness.md): why intake holds
  an eligible issue while the repository's base revision is red, missing
  cached dependencies or unrunnable in the sandbox (known-flaky tests are
  reported, never held on), the fail-open rule, the re-check and the
  upgrade order.
- [Runtime metrics](operations/metrics.md): queue depth, safe stops, model
  calls and deliveries, and how to scrape them.
- [Try it](try-it.md) ([detailed](try-it-detailed.md)): label one issue and
  watch it become a merged pull request in the flow console. The detailed
  guide also keeps the manual, multi-step installation (advanced).
- [Dependency proxy and cache](operations/dependency-cache.md): the in-cluster
  Maven and npm proxy, proxy-only dependency tasks and the read-only cache
  offline verification mounts.
- [Repository manager](operations/repository-manager.md): optional in-cluster
  Nexus Repository CE, or an existing Nexus or Artifactory, as the single
  controlled Maven egress, and its consumer contract.
- [Generation step trace](operations/generation-step-trace.md): a bounded,
  content-free record of what each generation did with its tool steps.
- [Engine telemetry](operations/engine-telemetry.md): the coding engine's
  self-reported run summary per attempt, how it is judged, stored and shown,
  and why it never decides.
- [Flow console](operations/flow-console.md): a read-only web timeline of the
  autonomous flow, derived from the journal, and its event contract.
- [Flow archive](operations/flow-archive.md): an operator-side, append-only
  archive of every flow event across installations, and its deterministic
  cross-run report.
- [Database backup and restore](operations/backup-and-restore.md): the
  opt-in scheduled backup, checking a backup, and restoring it.
- [Storage classes](operations/storage.md): every claim the platform creates,
  selecting its class (`--storage-class`, `--shared-storage-class`), and the
  scheduling consequences without ReadWriteMany storage.
- [Large repositories](operations/large-repositories.md): the workspace size
  bounds, where a repository's size matters, and its memory and storage cost.
- [Tekton CI](operations/tekton-ci.md): opt-in, pinned Tekton Pipelines and a
  reviewed Maven pipeline (`--tekton-ci`), with the design for reporting its
  result as a required check.
- [Vulnerability intake](architecture/vulnerability-intake.md): reports from
  any scanner become de-duplicated, AI-SDLC-ready issues through Tekton tasks
  and a validated triage stage.
- [Lightwell intake demo](operations/vulnerability-intake-lightwell-demo.md):
  the simulated Lightwell provider (CSAF 2.0 VEX) filing an armed dependency
  upgrade for the factory to deliver.
- [Inventory-driven remediation](operations/inventory-driven-remediation.md):
  a simulated Lightwell advisory feed (CSAF 2.0, ROLIE, OSV), Ortelius as the
  deployment and SBOM inventory, and a deterministic trigger that hands only
  deployed, owned components to the intake.
- [ADR-0007: Supply-chain exposure ports](architecture/supply-chain-exposure-ports.md):
  Trusted Profile Analyzer as the SBOM and advisory correlation engine,
  instance truth from observed sources, Ortelius as an optional adapter, and
  the two-level impact analysis (affected components, then every instance
  with a redeploy plan).
- [CRA alignment matrix](compliance/cra-alignment.md): EU CRA requirements
  mapped to real repository controls with honest implementation status, plus
  the incident-reporting runbook shape.

Current operational documentation lives with the Kubernetes/OpenShift runtime:

- [Installation](installation.md) — one entrypoint, local kind, Helm desired
  state, Quay images and the maintenance-mode boundary.
- [Enterprise pilot](enterprise-pilot.md) — Homedir validation, iteration gates,
  Konflux integration and Fullsend comparison.

- [runtime/k8s/README.md](../runtime/k8s/README.md) — components, tests,
  images, and deployment surfaces.
- [DEPRECATION.md](../DEPRECATION.md) — GitHub Actions retirement and the
  preserved historical tag.

The former GitHub Actions orchestration documentation was removed with that
implementation. Repository [quality checks](quality-checks.md) and [security log](security-log.md)
remain supported through GitHub Actions.
