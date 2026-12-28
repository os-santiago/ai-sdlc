# Installation modes: one shared base, thin per-install overlays

- Epic: [#1597](https://github.com/os-santiago/ai-sdlc/issues/1597).
- Assessed against `origin/main` at `d25f3913` (2026-12-21). File and line citations refer to that revision.
- In-flight PRs #1595 (local SNO) and #1596 (model upstream private CA) are cited from their diffs at that date.
- The contract tests of step 1 (section 6) are in
  [`tools/test_install_modes_contract.py`](../../tools/test_install_modes_contract.py).

Principle under test: *the installation modes share the manifests and code. Only what is peculiar to each
platform is customised, so one fundamental change reaches every mode.*

## 0. Executive summary

The core is in better shape than the number of entry points suggests. One installer
(`tools/install.py`, the `plan|local` commands) and one runtime Helm chart
(`runtime/k8s/deploy/helm/ai-sdlc-k8s-runtime`) serve kind and OpenShift. `openshift up` wraps
`install.py local --platform openshift` (`tools/openshift_up.py:3501-3504`, `:1524-1588`). The Ansible
evaluation `cluster` role also wraps `./install.sh local` through a generic flag map
(`deploy/ansible/local-evaluation/roles/cluster/tasks/main.yml:22-30`). Divergence builds up around
that core in five places:

1. **Config surfaces.** Four representations describe the same installation: CLI flags,
   `spec/local-install.schema.json`, the `install` section of `spec/openshift-beta.schema.json`, and
   quickstart.json. Each covers a different subset, under different names and nesting. Some features
   cannot be reached from the OpenShift config, and the local config cannot target OpenShift at all.
2. **Rendering mechanisms.** The same platform peculiarity (DNS egress, SCC-assigned identities,
   sandbox RuntimeClass) is implemented four ways:
   - Helm conditionals in the runtime chart;
   - Python text and regex rewrites for the Tekton CI catalog and vulnerability intake;
   - Kustomize platform overlays for the demo stack;
   - Jinja templates plus per-platform task files in the Ansible production role.

   A legacy Kustomize runtime tree was also documented as an "equivalent" surface (resolved in step 3:
   deleted).
3. **Provisioning mixed into installation.** On kind, `install.py local` creates the cluster, sizes the
   nodes, installs the gVisor runtime into the nodes and creates the RWX class. On OpenShift, the
   matching prerequisites (OLM operators, KataConfig) live in `openshift up`. Nothing presents a single
   "install onto any cluster" path, and `--kubeconfig` exists only for `--platform openshift`.
4. **Per-mode feature gaps with no platform reason:**
   - doctor and uninstall work on kind only;
   - the least-privilege installer identity exists on OpenShift only;
   - the production bootstrap runs automatically on OpenShift and manually on kind;
   - the external repository manager cannot be set from the OpenShift config;
   - defaults differ by entry point.
5. **Satellite stacks.** The vulnerability intake model triage, the production role and the demo stack
   each re-implement a shared concern. Respectively: the model upstream grammar and credential, storage
   class and registry, and platform naming, kubeconfig targeting and ownership marking.

Recommended structure:
- One `Installation` schema, generated from a single option registry, with platform sections.
- Helm as the only rendering path for everything ai-sdlc owns: the runtime chart plus thin
  `platforms/<p>.yaml` values overlays, and the Tekton CI catalog and intake moved into charts.
- A `PlatformAdapter` interface in the installer.
- Cluster provisioning (kind create, local SNO, OpenShift operator prerequisites) moved out of
  `install`, handing over a *target* (kubeconfig, context, platform, storage classes, RuntimeClass).

The first three steps add contract tests and an option registry and retire dead surfaces. They are
low risk and behaviour-preserving.

---

## 1. Inventory

### 1.1 Entry points

| # | Entry point | What it renders or applies | Config it reads | Code path |
|---|---|---|---|---|
| E1 | `./install.sh` (`install.sh:1-33`) | Bootstraps a checkout, then `exec python3 tools/install.py` | env `AI_SDLC_INSTALL_REF`, `AI_SDLC_SOURCE_DIR` | `tools/install.py:984-1052` dispatches the subcommands |
| E2 | `install.sh plan \| local [--platform kind]` | `plan` validates the options and prints a preview (a `helm template` of the runtime chart with the same value files) and returns before touching any cluster (`install.py:1623`, `:1698`). Only `local` creates the kind cluster (`runtime/k8s/deploy/local/kind.yaml`, `install.py:1774`), installs the gVisor runtime (`deploy/local/offline-runtime/*`, `install.py:1935`), then runs `helm upgrade --install` of the runtime chart with `deploy/local/values.yaml` + `profiles/<profile>.json` + the image lock + generated values (`install.py:2155-2165`). Optionally (`local`): Tekton CI, vulnerability intake, repository manager, dependency proxy, delivery, console | CLI flags (about 100, `install.py:1055-1149`) or `--config` = `spec/local-install.schema.json` (`tools/install_config.py`) | `install.py:_main` |
| E3 | `install.sh plan \| local --platform openshift` | The same chart and value files, plus the platform values overlay `deploy/local/platforms/openshift.yaml` (until step 4, `--set openshift.enabled=true`), on an existing cluster (`openshift_install.connect`, `install.py:1751-1753`). The Tekton CI catalog is rewritten for OpenShift (`tekton_ci_install.openshift_ci_files`, `:749-828`) | CLI flags only: `install_config.py:47` refuses `platform: openshift` | `install.py` + `tools/openshift_install.py` |
| E4 | `install.sh plan \| local --platform konflux` | The frozen Saferus supply-chain runtime | CLI or local-install config (`konflux`) | `install.py` + `konflux_runtime_install`, `build_runtime_install` |
| E5 | `install.sh openshift up\|down\|status\|bridge-sync\|credentials` | OLM Subscriptions (Pipelines, sandboxed containers, KataConfig or a crun class), admin Group, installer ServiceAccount and roles, console Route prerequisites, production base image seed. Then it runs **E3** with derived flags, then the Ansible production role (`openshift_up.py:1-60`, `up()` `:3866`) | `spec/openshift-beta.schema.json` (`examples/openshift-beta.json`), hand-mapped to flags in `installer_args` (`openshift_up.py:1524-1588`) | `tools/openshift_up.py` (4958 lines), `openshift_installer_identity.py`, `openshift_bridge_egress.py`, `openshift_operator_credential.py` |
| E6 | `install.sh quickstart` | Writes quickstart.json, install.json (local-install format) and a manifest copy, then runs plan, local and doctor. **kind only** | `quickstart.json` (a third schema) plus flags | `tools/install_quickstart.py:1-25` |
| E7 | `install.sh doctor` | Read-only checks. **kind only**: it fails with `cluster-name-other-platform` on an OpenShift or Konflux state (`install_doctor.py:520-523`) | installation state | `tools/install_doctor.py` |
| E8 | `install.sh console` | Port-forward on kind; prints the Route URL on OpenShift | installation state | `tools/install_console.py` |
| E9 | `install.sh uninstall` | Deletes the owned **kind** cluster only (`install_uninstall.py:1-11`). OpenShift uses `openshift down` | state | `tools/install_uninstall.py` |
| E10 | `install.sh model-upstream` | Writes a model upstream document and credential (presets: anthropic, openai-compatible, local-bridge, remote-bridge) | flags | `tools/install_model_presets.py` |
| E11 | `install.sh host` | Raises the host's inotify limits (`install.py:1432`) | — | `install.py` |
| E12 | `install.sh init-manifest`, `sample-target`, `first-issue` | Project manifest and onboarding helpers | flags | `install_init_manifest.py`, `install_sample_target.py` |
| E13 | `install.sh eval` + Ansible `deploy/ansible/local-evaluation/*.yml` | `cluster` role → `./install.sh local` with `ai_sdlc_install_flags` (a flag map) (`roles/cluster/tasks/main.yml:22-30`, `defaults/main.yml:1-30`). Evaluation batteries | Ansible vars + `spec/evaluation.schema.json` | `tools/evaluation/kit.py`, roles |
| E14 | Ansible `production.yml` / `production-seed.yml` (role `production`) | Production namespace, zot registry (Jinja `registry.yaml.j2`), push credential, containerd mapping on the kind node, base image, modules + PostgreSQL. On OpenShift: integrated registry and Routes (`roles/production/tasks/main.yml:18-63`) | Ansible vars (`roles/production/defaults/main.yml`), `ai_sdlc_production_platform: kind\|openshift` | Run manually on kind. Run by `openshift up` on OpenShift (`openshift_up.py:891-892`, `:1312-1330`) |
| E15 | `deploy/inventory-remediation/install.sh plan\|apply\|status\|uninstall --platform kubernetes\|openshift` (demo stack) | Kustomize: lightwell-sim, Ortelius (pinned chart rendered into a base), trigger, seed | flags (`inventory_remediation_install.py:964-1000`) | `tools/inventory_remediation_install.py`, which resolves kubectl via `./install.sh tools` |
| E16 | `tools/vulnerability_intake_install.py` (standalone, and from E2/E3 with `--vulnerability-intake`) | Static YAML in `runtime/k8s/deploy/vulnerability-intake/` + generated ConfigMaps and NetworkPolicies, rewritten for OpenShift (`:80-96`) | flags | same |
| E17 | Helm charts | `ai-sdlc-k8s-runtime` (the product). `ai-sdlc-registry` (zot; used by managed_registry/supply_chain/Konflux). `ai-sdlc-konflux-local` | values | `helm` via install.py |
| E18 | **Removed in step 3.** Kustomize `runtime/k8s/deploy/kustomize/{base,overlays/development,production,openshift}` | A legacy parallel rendering of the runtime. No installer uses it. Only `test_workload_hardening.py:34` renders it | none | `make render-k8s/render-openshift`; README calls it "equivalent" (`runtime/k8s/README.md:181-195`) and "legacy, not the supported installation path" (`:245-247`) |
| E19 | Tekton CI catalog `runtime/k8s/deploy/tekton-ci/` | Raw YAML. On kind: plus the upstream Tekton release (`upstream.lock.json`). On OpenShift: text-rewritten (`tekton_ci_install.py:688-828`) | installer flags | `tools/tekton_ci_install.py` |
| E20 | CRC / OpenShift Local | No dedicated path: E3 with the crun RuntimeClass (`docs/beta-testing.md:52`, `docs/capabilities.md:30`) | — | E3 |
| E21 | **PR #1595** `deploy/local-sno/install.sh up\|status\|verify\|down` | libvirt network, VM, agent-based installer, LVMS operator + LVMCluster, NFS share + nfs-subdir provisioner (Python dicts) | flags + `deploy/local-sno/versions.lock.json` | `tools/local_sno.py` (1452 lines) |

### 1.2 Configuration schemas and representations

| Representation | Covers | Platform field | Notes |
|---|---|---|---|
| CLI flags (`install.py:1055-1149`, `console_route_options.add_arguments`) | Everything (canonical) | `--platform kind\|konflux\|openshift` | Validation is spread over about 300 lines of `if args.command not in ...` |
| `spec/local-install.schema.json` (`LocalInstallation`, v1) | 25 fields: scope, review/publication/merge/delivery, repairs, generation budget, runtimeClass | `kind\|konflux` only (`:72`, `install_config.py:47`) | No modelUpstream, tektonCI, flowConsole, storage, repository manager or console |
| `spec/openshift-beta.schema.json` `install.*` | About 45 fields + `storage`, `console.route`, `production`, `modelBridge`, `operators`, `admins`, `installerIdentity` | implicit openshift | Translated to flags by hand (`openshift_up.py:220-247`, `:1524-1588`) |
| quickstart.json | Answers; produces install.json + flags (model preset, bridge config, workers, flow console) | implicit kind | `install_quickstart.py:896`, `:1151` |
| Ansible `ai_sdlc_install_flags` | Arbitrary flag map | via flags | The most generic surface. A good model for the target |

---

## 2. Findings: duplication and divergence

Severity: **H** = a fundamental change will miss a mode, or a user-visible gap. **M** = maintenance
cost or confusing behaviour. **L** = cosmetic.

### 2.1 Configuration

**F1 (H): Four config representations, with no parity contract.**
- `install_config.py:30-47` and `spec/local-install.schema.json:72` accept only `kind|konflux`, so an
  OpenShift installation cannot use `--config`.
- The OpenShift `install` section is a second, hand-maintained list (`openshift_up.py:220-247`
  `PATH_FIELDS`, `BOOLEAN_FLAGS`, `INTEGER_FLAGS`, `INSTALL_FIELDS`) plus hand-written translation
  (`:1524-1588`, `:1496-1522`).
- The only coherence test checks the schema against `INSTALL_FIELDS`
  (`tools/test_openshift_up_install.py:634`), not against the installer's options.

**F2 (H): Installer options that `openshift-beta.json` cannot express, with no platform reason.**
Resolved on OpenShift by step 2 (section 6.2); the LocalInstallation and quickstart gaps remain until
step 8.
Computed by diffing the `add_argument` flags in `install.py` with the flags `openshift_up.py` can emit.
Missing, among others:
- `--repository-manager-url` and `--repository-manager-credential-file`: an existing enterprise
  Nexus/Artifactory, `install.py:1108-1109`. The OpenShift schema's `repositoryManager.mode` allows only
  `nexus`. This is the option an enterprise OpenShift user is most likely to need;
- `--tekton-ci-candidate-pods`, `--tekton-ci-fetch-pods`, `--tekton-ci-repository` (`:1131-1133`);
- `--dependency-overlay-size`, `--dependency-overlay-wait`, `--dependency-cache-auto-size`,
  `--dependency-cache-auto-wait` (`:1113-1117`);
- `--delivery-approval-timeout-hours` (`:1097`);
- `--tekton-ci-pipelines-operator-user` (`:1124`), even though it is an OpenShift-only flag;
- `--delivery-images`, `--console-images` (`:1103`, `:1139`).

The rest of the unreachable set is legitimately kind-only or Konflux-only (`--workers`, `--node-*`,
`--shared-storage`, `--resource-check`, `--bridge-config`, `--provider`, `--build-*`, `--release-*`).

**F3 (M): The same meaning under different shapes.**
- External review repair: local `externalReviewRepair: bool` + `externalReviewActors[]` +
  `externalReviewResolveNotApplicable` (`local-install.schema.json:99-118`) versus OpenShift
  `install.externalReviewRepair: {actors, resolveNotApplicable}` (`openshift-beta.schema.json:587`).
- Storage: OpenShift top-level `storage.{storageClass, sharedStorageClass}`
  (`openshift-beta.schema.json:880-890`) versus flags `--storage-class` and `--shared-storage-class`.
  On kind the same intent is `--shared-storage` (provisioning, `install.py:1134`).
- Repository manager: flag `--repository-manager nexus --repository-manager-accept-terms` versus
  `repositoryManager: {mode, acceptTerms}`.
- Platform names: installer `kind|openshift`, demo stack `kubernetes|openshift`
  (`inventory_remediation_install.py:49`), production role `ai_sdlc_production_platform: kind|openshift`.
  These are three vocabularies.

**F4 (M): Defaults depend on the entry point.** **Named in step 5:** each option now has one default in
the option registry, and the remaining entry-point differences are named, justified registry entries
that the code derives from and T4 checks (section 6.4). No effective default changed.
- Dependency cache warm is "off by default (`./install.sh openshift up` enables it)"
  (`install.py:1118`).
- `admissionFeedback` is on by default whenever `publication` is set in openshift-beta and quickstart
  (`openshift_up.py:229-233` `BOOLEAN_DEFAULTS`), and off in raw `local`.

The same desired state therefore yields different installations depending on which front door was used.

### 2.2 Rendering

**F5 (H): A legacy runtime rendering is still presented as equivalent.** **Resolved in step 3:** the
tree and the Makefile `render-k8s`/`render-openshift` targets are deleted, `runtime/k8s/README.md` names
the Helm chart as the one surface, and the hardening test covers the chart renderings only (the chart was
already in it). No installer, workflow, release asset, Ansible role or demo stack referenced the tree.
- `runtime/k8s/deploy/kustomize/` (base and 3 overlays) duplicates the runtime with an older component
  model.
- `overlays/production/kustomization.yaml` pins all-zero digests, and `overlays/openshift` swaps images
  to ImageStream `:latest` with BuildConfigs, which contradicts the digest-pinned image lock.
- `runtime/k8s/README.md:181` says "Three equivalent surfaces, pick one", while `:245-247` says it is
  legacy and not supported. `test_workload_hardening.py:34` keeps it in the hardening test surface.

**F6 (H): One platform peculiarity, four implementations.**
- OpenShift DNS egress (openshift-dns on 5353 instead of kube-dns on 53):
  - Helm helper `openshiftDNSEgress` (`templates/_helpers.tpl:126-133`), used in about 12 templates;
  - Python regex rewrite of committed kind YAML (`tools/openshift_manifests.py:1-48`, `openshift_dns`),
    used by `tekton_ci_install.py:785` and `vulnerability_intake_install.py:96`;
  - Kustomize per-platform files (`deploy/inventory-remediation/ortelius/platform/{kubernetes,openshift}/dns.yaml`)
    and a JSON patch (`deploy/inventory-remediation/trigger/openshift/kustomization.yaml`);
  - the Ansible production role templates (`roles/production/templates/module.yaml.j2`);
  - a Python dict for the delivery push Task egress (`tools/delivery_registry.py`, `network_policy`), found by
    the T5 characterisation test.
- SCC-assigned identities (no fixed runAsUser or fsGroup):
  - the chart, through `openshift.enabled` conditionals (`backup.yaml:72`, `delivery.yaml:456`,
    `console.yaml:101`, `dependencies.yaml:303`, ...);
  - text deletion with a line count (`openshift_manifests.without_fixed_identities`, `:92-120`).
- Sandbox RuntimeClass: chart values (`runtimeClass`, `install.py:1543`) versus CEL string replacement
  in the CI admission policy (`tekton_ci_install.py:787-795`).

A fix to the DNS rule, for example on a cluster with a custom DNS operator, has to be made in four
idioms and seven files.

**F7 (M): The chart's platform switch is a `--set`, not a values overlay.**
`install.py:1456-1458` and `:2159-2163` each assemble the same `-f` list, followed by
`--set openshift.enabled=true`. The base values file says "Committed desired state for a local kind
installation" (`runtime/k8s/deploy/local/values.yaml:1`) but is also used for OpenShift. The peculiar
part has no file of its own to review. **Resolved in step 4:** `install.chart_value_files` assembles the
one `-f` list, with the platform values overlay `runtime/k8s/deploy/local/platforms/<platform>.yaml`
in place of the `--set` (section 6.3).

**F8 (L): A dead OpenShift knob.** `openshift.route` (an admission-controller Route,
`templates/route.yaml:1-21`) is never set by the installer or by `openshift up`. It coexists with
`console.route`, which is the real exposure. **Resolved in step 3:** `templates/route.yaml` and the value
are deleted. Releases up to v0.2.0-beta.1 wrote `openshift.route.enabled: false` in
`deploy/local/values.yaml`, which Helm keeps as a supplied value and the upgrade tools re-render with the
current chart. The schema therefore keeps `openshift.route` as a deprecated, optional, ignored key whose
`enabled` must be `false`, and `tools/test_helm.py` renders the released fragment to prove the output is
unchanged. No release ever enabled it, and `runtime/k8s/README.md` records the removal.

### 2.3 Platform concerns re-implemented per mode

**F9 (H): Three model upstream grammars and credentials.**
- Gateways: `candidate_install.apply_model_upstream` with `model_upstream_runtime_upgrade.validate_upstream`.
  HTTPS to a DNS name or HTTP to a private literal. Credential Secret `ai-sdlc-model-upstream-credential`.
- Vulnerability intake model triage: its own validation that *requires a literal address and a /32*
  (`vulnerability_intake_install.py:112-126`). Credential in a separate operator Secret
  `vulnerability-intake-model` (`:202`). It cannot use the HTTPS DNS endpoint that the gateways (and
  #1596's private CA) target.
- `model_upstream_runtime_upgrade.py:361-385` is a second writer of `modelGateway` values (legacy
  prepared Konflux path).

**F10 (M): Model bridge allowlisting, two mechanisms for one concern.** The concern is admitting
cluster egress addresses into the model service allowlist.
- kind: `install_model_bridge.py` (`allowedClients` in the local service config, `--bridge-config`).
- OpenShift: `openshift_bridge_egress.py` (1278 lines; Caddy `CLUSTER_EGRESS`, egress-echo probe pods).

The topologies differ legitimately: host bridge versus public TLS front end. The "discover egress, then
reconcile the allowlist, then verify 401" pipeline is the same and could share one interface.

**F11 (H): Cluster targeting is tied to OpenShift.**
`openshift_install.validate_options` refuses `--kubeconfig/--context` unless `--platform openshift`
(`openshift_install.py:24-35`). As a result:
- a vanilla or managed Kubernetes cluster (EKS/AKS/GKE) cannot be targeted;
- kind installs are reached through kind's own kubeconfig;
- the installer's "existing cluster" logic (ownership record, cluster UID) lives in an OpenShift module.

Three ownership markers exist (`ownership.json`, `konflux-ownership.json`, `openshift-ownership.json`,
`openshift_install.py:18-21`).

**F12 (H): Provisioning is mixed into `install` on kind and lives outside it on OpenShift.**
- On kind, `install.py local` creates the cluster (`:1747-1774`), sets node pid, memory and cpu limits
  (`kind_nodes`, `--node-*`), installs gVisor into node containerd (`deploy/local/offline-runtime/*`,
  `:1935`), creates the RWX class (`--shared-storage`), and raises host inotify limits
  (`--configure-host`).
- On OpenShift, the equivalent prerequisites (Pipelines operator, sandboxed containers/KataConfig, crun
  class, admin Group) are done by `openshift up` *before* the installer (`openshift_up.py:3866-3960`).
  `install.py --platform openshift` only preflights them (`install.py:1949-1980`).
- Tekton itself is installed by `install.py` on kind (upstream release) and by OLM on OpenShift.

**F13 (M): The least-privilege installer identity exists on OpenShift only.**
`openshift_installer_identity.py` (1012 lines) creates a dedicated ServiceAccount with TokenRequest
tokens and least-privilege roles, so Helm and the installer do not run as cluster-admin. Nothing about
this is OpenShift-specific: ServiceAccount, TokenRequest and RBAC are core Kubernetes. kind and generic
clusters run the installer as admin.

**F14 (H): Doctor and uninstall exist for one mode each.**
- doctor works only on kind (`install_doctor.py:520-523`); OpenShift has `openshift up status`, a
  different output.
- `uninstall` is kind-only (`install_uninstall.py:1-11`); OpenShift uses `openshift down`.
- Consequence: #1596 extends the doctor's gateway check for the CA bundle (PR diff,
  `tools/install_doctor.py` hunk `@@ -478`), but that check can never run on OpenShift, which is the
  platform #1594 was written for (private CA over VPN from local SNO).

**F15 (M): The production bootstrap is a separate, platform-forked stack.**
- Rendering: Ansible + Jinja (`roles/production/templates/*.j2`), with platform branches
  `kind.yml` / `openshift.yml` (`roles/production/tasks/main.yml:18-63`).
- It runs automatically under `openshift up` (`openshift_up.py:1312-1330`) but must be run by hand on
  kind. Even `openshift up --plan` notes "the installer does not run the production role"
  (`openshift_up.py:1881`).
- Storage class: `ai_sdlc_production_database_storage_class: "{{ 'standard' if kind else '' }}"`
  (`roles/production/defaults/main.yml:67`) ignores the installation's `--storage-class`. Only
  `openshift up` overrides it.
- The zot registry is defined twice with the same digest pin: as a Helm chart
  (`runtime/k8s/deploy/helm/ai-sdlc-registry/values.yaml:5`) and as a Jinja template
  (`roles/production/templates/registry.yaml.j2`, `defaults/main.yml:21`).
- The production Namespace labels are duplicated in Python (`install.py:80-94`
  `PRODUCTION_NAMESPACE_LABELS`) and Jinja (`namespace.yaml.j2`). A test keeps them equal
  (`test_delivery_install.py:573`), which is a symptom rather than a fix.
- Two base-image scripts: `files/base-image.sh` (56 lines) and `files/openshift-base-image.sh`
  (128 lines).
- The OpenShift PostgreSQL image is pinned only in Ansible defaults (`defaults/main.yml:142`), outside
  the image lock.

**F16 (M): The demo stack is off the shared rails.**
`deploy/inventory-remediation`:
- its own platform vocabulary (`kubernetes`);
- no `--kubeconfig/--context`: it uses the ambient context, unlike the installer, which never uses
  `~/.kube/config` (`inventory_remediation_install.py:964-1000`);
- no storage class option (the ArangoDB PVC takes the cluster default);
- its own ownership label `ai-sdlc.io/installed-by` instead of the installer's cluster-UID annotation
  (`:52`);
- no link to the installation state. Its Kustomize base and overlays split is clean and close to what
  the target should look like.

**F17 (L): Two OLM subscription implementations.** `openshift up` has one subscription, InstallPlan and CSV-wait implementation. It defaults to `installPlanApproval: Automatic` and offers opt-in `Manual` and `startingCSV` per operator (`openshift_up.py:134-141`, `:374-386`, `:2650-2935`). #1595 writes its own LVMS Subscription and CSV wait (PR diff, `lvms_operator_manifests`, `csv_ready`), hard-coded to Automatic, with no `startingCSV` option. The policy matches, but the code and the configurability are duplicated.

**F18 (L): Tool and version locks are split per mode.**
- `tools/install-tools.lock.json` (kind, helm, kubectl, cosign);
- `deploy/local-sno/versions.lock.json` (oc, openshift-install; #1595);
- `deploy/inventory-remediation/versions.lock.json`;
- `runtime/k8s/deploy/tekton-ci/upstream.lock.json`;
- `runtime/k8s/deploy/konflux/upstream.lock.json`;
- the image locks.

Separate artifacts are legitimate. Separate lock *formats* (`ai-sdlc.local-sno-lock/v1`,
`ai-sdlc.inventory-remediation-lock/v1`, ...) and separate verification code are not.

### 2.4 Shared concerns that are already done right (keep them)

- GitHub auth (`--github-auth gh-cli`, `configure_publication_client`): one path; openshift-beta maps
  `githubAuth` straight through.
- Images: one runtime image lock (`deploy/local/images.lock.json`) for kind and OpenShift.
- The model probe (`install_model_probe`) and the gateway configuration go through the chart for both
  platforms.
- `storage_options` (`--storage-class`) reaches the chart, Tekton workspaces, CI caches and intake
  claims on both platforms (`storage_options.py:1-20`).
- `openshift up` wraps the same installer and validates its flags through the installer's offline `plan`.
- The Ansible `cluster` role drives `./install.sh local` through a generic flag map.

---

## 3. Classification

| Concern | (a) shared base | (b) legitimate per-platform | (c) accidental divergence to fix |
|---|---|---|---|
| Runtime workloads (chart templates) | **a**: one chart | `openshift.enabled` branches: SCC RoleBindings `nonroot-v2` (`openshift.yaml`), service-CA, oauth-proxy | the switch is `--set` instead of a values overlay (F7, resolved); legacy Kustomize tree (F5, resolved); dead `openshift.route` (F8, resolved) |
| Values and profiles | **a**: `profiles/*.json`, image lock | — | "kind" base file reused for OpenShift (F7, resolved: shared base plus `platforms/<platform>.yaml`) |
| DNS egress | — | **b**: peer and port differ | four implementations (F6) |
| Pod identities (SCC vs fixed UID) | — | **b** | chart conditionals vs text rewriting (F6) |
| Sandbox / RuntimeClass | the selection reaches chart and CI | **b**: `ai-sdlc-offline` (gVisor) vs `kata`/`crun` | gVisor install on kind lives in `install` (provisioning, F12); CEL string replacement (F6) |
| Storage classes | **a**: `--storage-class` | **b**: class names; the kind RWX class is created by provisioning | `--shared-storage` (create) vs `--shared-storage-class` (consume) mixed in one CLI (F3/F12); production role hardcodes `standard` (F15); demo stack ignores it (F16) |
| Network policies (component egress) | **a**: chart | DNS (above), OpenShift ingress policy-group labels for Routes | intake and CI rewritten by regex (F6) |
| Images and locks | **a**: runtime image lock | upstream Tekton on kind only (OLM on OpenShift) | split lock formats (F18); zot digest duplicated, PostgreSQL pinned in Ansible (F15); Kustomize zero digests and `:latest` (F5, resolved) |
| Model upstream + credential | **a**: gateway path | — | intake triage grammar and Secret (F9); runtime-upgrade second writer (F9) |
| Model CA bundle (#1596) | **a**: chart value + installer flag | — | does not reach intake triage; doctor on kind only (F14) |
| Model bridge allowlist | — | **b**: host bridge vs public TLS front end | two pipelines, no shared interface (F10) |
| Console exposure | **a**: chart `console.*` | **b**: port-forward (kind) vs Route + oauth-proxy (OpenShift) | — |
| GitHub auth | **a** | — | — |
| Cluster targeting / ownership | — | — | kubeconfig only on OpenShift; three markers; demo stack uses the ambient context (F11, F16) |
| Installer identity | — | **b**: OpenShift Group semantics for the admin exemption | least-privilege SA on OpenShift only (F13) |
| Tekton | **a**: the catalog | **b**: upstream release vs OLM operator; TektonConfig patch | catalog adapted by text rewrite rather than templating (F6) |
| Cluster provisioning | — | **b**: kind create / local SNO / OLM operators / KataConfig | provisioning inside `install` on kind (F12); duplicated OLM subscribe code (F17) |
| Production bootstrap | — | **b**: integrated registry and Routes vs zot and NodePort | automatic on OpenShift, manual on kind; Ansible/Jinja instead of chart; storage class; zot duplicated (F15) |
| Doctor / uninstall | — | — | one mode each (F14) |
| Defaults | — | — | per entry point (F4) |
| Config schema | — | **b**: openshift operators, admins, console.route, modelBridge | four representations, missing options, shape mismatch (F1-F3) |
| Demo stack | Kustomize base/overlays pattern | **b**: Route vs ingress | vocabulary, kubeconfig, storage, ownership (F16) |

---

## 4. Target structure

### 4.1 One option registry, one schema

- **One option registry** (`tools/install_options.py`, data only): each option records its CLI flag,
  config path, type and bounds, the commands it applies to (`plan|local|status`), the platforms it is
  valid on (`kind|openshift|kubernetes|konflux`), its default, whether it is a credential path, and its
  docs anchor.
  - `install.py` builds argparse and the per-platform and per-command refusals from it. This replaces
    about 300 lines of `if args.command not in` checks.
  - `openshift_up.installer_args`, `install_config.resolve`, quickstart and the Ansible flag map all
    translate through it.
  - Both JSON schemas are generated from it, or verified against it in a test.
- **One config document** `ai-sdlc.io/install/v2`, `kind: Installation`:
  ```yaml
  target:            # which cluster; produced by provisioning or written by hand
    platform: kind | openshift | kubernetes | konflux   # konflux: the frozen E4 path, kept as is
    kubeconfig: ./kubeconfig   # every platform, kind included
    context: admin
    storage: {storageClass: lvms-vg1, sharedStorageClass: nfs-rwx}
    runtimeClass: kata         # kind provisioning writes ai-sdlc-offline
  install:           # the platform-neutral features: exactly the registry's options
    repository: ...
    profile: verification
    model: {upstream: ..., credentialFile: ..., caFile: ...}
    tektonCI: {...}
    repositoryManager: {mode: nexus | external, url: ..., credentialFile: ...}
    ...
  platform:          # only the peculiar part
    openshift: {operators, admins, installerIdentity, console: {route}, modelBridge, configurePipelines}
    kind: {bridgeConfig}
  production: {bootstrap, exposure, modules}   # the same stage on every platform
  ```
  - `openshift-beta.json` becomes `platform: openshift` of the same document. Keep a v1 reader that
    converts during a deprecation window.
  - `local-install.json` v1 converts to `target.platform` with its own `platform` value: `kind` (the default)
    stays `kind`, and `konflux` (for example `examples/saferus-konflux-frozen.local-install.json`) stays
    `konflux`, so a converted document never changes its destination.
  - quickstart writes this document.

### 4.2 One rendering path

Helm for everything ai-sdlc owns:

- Runtime: `ai-sdlc-k8s-runtime` + `runtime/k8s/deploy/values/base.yaml` (today's `local/values.yaml`)
  + `profiles/<profile>.json` + **`platforms/<platform>.yaml`** (`openshift.enabled: true`, DNS peer,
  identity mode, console exposure) + the image lock + generated values. `--set openshift.enabled` goes away.
- **Platform profile values** (one `platform:` block, defined once in a library chart or a shared values
  file): `dns: {namespace, podLabel, port}`, `identities: fixed | assigned`, `runtimeClass`,
  `adminGroups`, `caPublishers`. Every chart reads the same keys. The four DNS and identity
  implementations collapse into one helper.
- Tekton CI catalog → chart `ai-sdlc-tekton-ci` (the YAML moves to templates and the CEL lists become
  values), replacing `openshift_ci_files` text rewrites. The vulnerability intake → chart
  `ai-sdlc-vuln-intake` (or a subchart). `openshift_manifests.py` is deleted at the end.
- Production baseline → chart `ai-sdlc-production` (namespace, modules, PostgreSQL), reusing
  `ai-sdlc-registry` for zot. Ansible keeps only host-side work (podman base-image build and seed).
- Demo stack: may stay Kustomize, because it is an example integration bundling a third-party chart.
  It must take `--kubeconfig/--context`, `--platform kind|openshift|kubernetes`, the storage class and
  the same ownership annotation, and read its DNS and identity fragments from the same platform profile
  (generated `platform/<p>/dns.yaml`).
- Delete `runtime/k8s/deploy/kustomize/` and fix the README (done in step 3).

### 4.3 Thin platform adapters in the installer

```python
class PlatformAdapter(Protocol):
    name: str                                   # kind | openshift | kubernetes
    def connect(self, target) -> Cluster        # kubeconfig/context, ownership record (one marker format)
    def identity(self, cluster) -> Session      # installer SA via TokenRequest on every platform
    def preflight(self, cluster, options)       # RuntimeClass, storage classes, Tekton present, ...
    def values(self, options) -> dict           # = platforms/<name>.yaml + derived (DNS, identities)
    def tekton(self, cluster, options)          # kind: upstream release; openshift: OLM preflight + patch
    def exposure(self, cluster) -> URLs         # console / production URLs (port-forward vs Route)
    def doctor_checks(self) -> list[Check]      # doctor on every platform
    def uninstall(self, cluster, plan)          # the same verb; kind deletes nothing cluster-level
```

`install.py` becomes `parse(registry) → adapter = ADAPTERS[target.platform] → connect → preflight →
render(values base + platform) → apply → stations (tekton, intake, delivery, production) → report`.
`openshift_install.py`, `kind_nodes.py` (install-time parts) and the OpenShift branches in
`tekton_ci_install.py` move behind the adapters.

### 4.4 Provisioning separated from installation

| Provisioner | Owns | Hands over |
|---|---|---|
| `./install.sh cluster kind up` (extracted from `install.py local`) | kind create, workers, `--node-*`, gVisor in node containerd + RuntimeClass `ai-sdlc-offline`, the RWX class `ai-sdlc-shared` (`--shared-storage`), host inotify, the production node containerd mapping | `target` {platform kind, kubeconfig, context, runtimeClass ai-sdlc-offline, sharedStorageClass ai-sdlc-shared} |
| `deploy/local-sno` (#1595) | VM, network, SNO, LVMS, NFS RWX | `target` {platform openshift, kubeconfig, context, storageClass lvms-vg1, sharedStorageClass nfs-rwx} |
| `./install.sh openshift prepare` (extracted from `openshift up`) | OLM Pipelines and sandboxed containers, KataConfig/crun, admin Group, installer SA + roles, integrated registry patch, console route prerequisites | `target` + `platform.openshift` completion |
| beta clusters | external | `target` |

Then `./install.sh install --config installation.json` is the same command on every cluster.
`openshift up` remains as convenience sugar (`prepare && install && production`), and
`quickstart` as (`cluster kind up && install`).

---

## 5. Migration plan

These are small, independently mergeable steps, ordered by value and risk. Each step keeps current
behaviour unless its description says otherwise.

| # | Step | Value | Risk | Notes |
|---|---|---|---|---|
| 1 | **Contract tests first** (section 6: T1 render-equivalence, T2 option reachability with an explicit allowlist of today's gaps, T4 defaults parity, T5 DNS single-source as a characterisation test) | Freezes coherence, so later steps are mechanical. Exposes F2 and F4 as named allowlist entries | very low (tests only) | The allowlist starts with today's gaps; each later step deletes entries |
| 2 | **Option registry** (`install_options.py`) feeding `openshift_up` `PATH_FIELDS`/`BOOLEAN_FLAGS`/`INTEGER_FLAGS`/`INSTALL_FIELDS` and `install_config` field lists. Schema `install` sections checked against it. Close F2: add `repositoryManager.{mode: external, url, credentialFile}`, `tektonCI.{candidatePods, fetchPods, repositories}`, overlay and cache sizes and waits, `deliveryApproval.timeoutHours` to openshift-beta | Closes the H gap for enterprise OpenShift. Future flags reach every surface | low | argparse generation can come later. Start with registry + test |
| 3 | **Retire dead surfaces:** delete `runtime/k8s/deploy/kustomize/` (move hardening coverage to the chart), fix `runtime/k8s/README.md:181-195`, remove `openshift.route` (`templates/route.yaml`) or document it | Removes a false "equivalent" path and zero-digest and `:latest` manifests | low | Check Makefile `render-k8s/render-openshift` targets |
| 4 | **Platform values overlays:** `values/base.yaml` + `platforms/{kind,openshift}.yaml`, replacing `--set openshift.enabled=true` (`install.py:1458`, `:2163`). Factor the single helm value-file assembly | The peculiar part becomes a reviewable file. T1 compares base+kind against base+openshift | low (render-identical) | T1 proves zero render diff |
| 5 | **Unified defaults:** move warm-cache and admission-feedback defaults into the registry so `local`, quickstart and `openshift up` agree (F4) | Same desired state gives the same install | low (no behaviour change) | Done without a behaviour change: converging would alter running installations on re-run, so the differences stay as named registry entries (section 6.4) |
| 6 | **Generic cluster targeting:** allow `--kubeconfig/--context` for every platform, add `--platform kubernetes` (no OpenShift objects, platform profile `kubernetes`), one ownership-marker format | Unlocks EKS/AKS/GKE and makes kind just a provisioner | medium | Keep the three marker readers for migration |
| 7 | **Doctor and uninstall adapters for OpenShift** (read-only checks: gateways, CA bundle digest, routes, Tekton; uninstall = `openshift down --installation-only`) | Removes F14. #1596 diagnostics become usable where they matter | medium | Reuse `openshift up status` probes |
| 8 | **Installation document v2** (`target` / `install` / `platform` / `production`), with v1 readers for local-install and openshift-beta; quickstart writes v2 | One schema | medium | Generated from the registry |
| 9 | **Extract kind provisioning** (`cluster kind up`): cluster create, node resources, gVisor runtime, shared class. `install` consumes `target` | Clean provisioning/install boundary (F12) | medium-high (largest diff in `install.py`) | Keep `local` as an alias that runs both for one release |
| 10 | **Extract `openshift prepare`** from `openshift up`. `up` = prepare + install + production | Same boundary on OpenShift | medium | Mostly moves code |
| 11 | **Platform profile + Tekton CI and intake charts:** replace `openshift_manifests` and `openshift_ci_files` text rewrites with templated values (one DNS and identity helper) | Removes F6 | medium-high (admission policy CEL is security-critical) | T5 + existing admission tests; golden-file the rendered policy before switching |
| 12 | **Model upstream unification for the intake:** accept the gateway upstream document (HTTPS DNS + CA), or route triage through a model gateway; reuse the installer-owned credential | Removes F9. The private CA works for triage | medium | |
| 13 | **Production stage:** run it from `install` on every platform (`production.bootstrap`). Read the installation's storage class. Reuse the `ai-sdlc-registry` chart for zot. Move the namespace and modules into a chart. Put the PostgreSQL pins in the image lock | Removes F15 | high (demo-critical path) | Do after 9 and 10 |
| 14 | **Installer identity on every platform** (TokenRequest SA + least-privilege roles) | Removes F13 | medium | RBAC set already exists for OpenShift |
| 15 | **Demo stack alignment:** `--kubeconfig/--context`, `--platform kind\|openshift` (with `kubernetes` as an alias), storage class, cluster-UID ownership, platform profile fragments | Removes F16 | low-medium | |
| 16 | **Lock format unification:** one lock schema with groups (tools, charts, images, OLM), one verifier | Removes F18 | low | |

---

## 6. Contract tests that keep modes coherent

- **T1: Render equivalence (chart).**
  - Render `helm template` with base + profile + lock for `platforms/kind.yaml` and for
    `platforms/openshift.yaml`, for each profile × {console, delivery, tekton, repository manager}.
  - Normalise both renderings and diff them per object.
  - Assert that every difference is in an **allowlist**:
    - NetworkPolicy DNS egress peer and port;
    - `securityContext.runAsUser|runAsGroup|fsGroup`;
    - SCC RoleBindings (`openshift.yaml`);
    - console oauth-proxy container, Route, service-ca annotations and volumes;
    - `AI_SDLC_PLATFORM` env;
    - the delivery registry `internal` mode objects;
    - ingress policy-group selectors.
  - Any other difference fails. A new template that forgets the platform profile, or an unintended
    platform-only feature, shows up as an unexplained diff.
  - Empty containers are compared as values, so an OpenShift-only `- {}` rule (allow all) or an empty
    `ingress: []` differs from an absent one.
  - Limit: a diff cannot see a template that hard-codes the same value in both modes. A template that
    pins `runAsUser` identically on kind and OpenShift, bypassing the platform profile, renders no
    difference. A dedicated check covers that case: every `runAsUser`/`runAsGroup` in the OpenShift
    rendering must be a reviewed pin (`OPENSHIFT_PINNED_IDENTITIES`).
- **T2: Option reachability.**
  - For every option in the registry: if it is valid on platform P and is not marked
    `provisioning`/`credential-rotation`/`host`, it must be expressible in the installation document for
    P, and `installer_args(doc)` must emit it.
  - Explicit allowlist entries carry a reason. Today's F2 gaps start as entries and are removed by
    step 2.
- **T3: Schema = registry.** Both JSON schemas' `install` properties (and v2) equal the registry's keys,
  types and bounds. This replaces `test_openshift_up_install.py:634`.
- **T4: Defaults parity.** For a fixed minimal desired state, the effective option set computed via
  `local --config`, quickstart and `openshift up --plan` is identical except for allowlisted
  platform-specific options.
- **T5: Single-source platform rules.** The DNS egress rule, identity stripping and RuntimeClass
  admission rendered by every renderer (runtime chart, CI chart, intake, demo stack, production) for
  OpenShift equal one canonical fragment from the platform profile. During migration, assert that the
  Helm helper output equals the regex rewrite output.
- **T6: Single pin.** Every image digest and tool version appears in exactly one lock. Grep the
  templates, Ansible defaults and Python constants for `@sha256:` outside the locks (catches the zot and
  PostgreSQL duplicates).
- **T7: Provisioning boundary.** Static test: the `install` code path (adapter `connect` onwards) never
  calls `kind create`, never applies OLM `Subscription`/`KataConfig`/`RuntimeClass`, and never writes to
  node containerd. Only provisioners may.
- **T8: Feature-per-platform matrix.** A table test lists each feature (doctor, uninstall, installer
  identity, production bootstrap, CA bundle, external repository manager, shared storage) × platform
  with `supported` or `n/a: <platform reason>`. A missing cell or an "unsupported" entry without a
  reason fails.
- **T9: New chart value rule.** Any new key in `values.schema.json` must be settable through the
  registry, or be marked `derived` with the function that sets it. This prevents chart-only knobs such
  as the removed `openshift.route`.

### 6.1 Step 1 as implemented

`tools/test_install_modes_contract.py` implements T1, T2, T4 and T5 against today's code, before the option
registry and the platform overlays exist. Every allowlist entry carries a one-line reason, and an entry
that no longer matches anything fails, so each later step deletes the entries it resolves.

- **T1** renders the runtime chart through the installer's own `install.py plan`: its value files
  (since step 4 the platform overlay replaces its `--set openshift.enabled=true`) and its preview values. The OpenShift side uses the flags that
  `openshift_up.installer_args` derives from an openshift-beta configuration. The kind side uses the same
  flags without the OpenShift-only ones (`KIND_EQUIVALENT`). The four scenarios are maintenance, delivery,
  delivery with the console Route, and the dependency stations. Differences are compared per object and
  per field (`RENDER_FIELDS`, `OPENSHIFT_ONLY_OBJECTS`); an empty dict or list counts as a field value.
  The OpenShift rendering may pin `runAsUser`/`runAsGroup` only where `OPENSHIFT_PINNED_IDENTITIES` names
  the reason: PostgreSQL (uid 70), the model-gateway sidecar and, as a named gap, the verifier pod.
- **T2** reads the options from `install.py`'s own parser and compares them with what each surface can
  emit:
  - `install_config` for every LocalInstallation field;
  - `installer_args` for every openshift-beta `install`, `console.route` and `storage` field;
  - quickstart's `install.json` plus `cli_options`.

  The fixtures must set every property each schema declares, nested object properties included (for
  example `dependencyCacheWarm.enabled` or `repositoryManager.egressCIDRs`), so a new field is exercised.
  The fixtures are also validated against the JSON schemas with `jsonschema`, which
  `tools/quality-requirements.txt` installs in the installer workflow; without it, that one test skips.
  Today's gaps are named per surface in `UNREACHABLE`.
- **T4** captures the effective option namespace of `install.py` for one desired installation, through
  `local --config`, quickstart (`collect`, `installation`, `cli_options`) and `openshift up`
  (`installer_args`). Since step 5 the only accepted differences are the named entries in
  `install_options.ENTRY_DEFAULTS` (section 6.4); there is no test-side allowlist.
- **T5** extracts the rule from each producer as data and requires them to agree, together with the
  constants of `openshift_admission`. It also scans the repository (tests and prose excluded) for any
  other file that names the OpenShift DNS peer.

T1 and the Helm producer of T5 need `helm`. The installer workflow sets
`AI_SDLC_INSTALL_MODES_REQUIRE_RENDER=1`, so a missing `helm` fails there instead of skipping. The
inventory-remediation and ansible workflows run T5 when the demo stack or the production role changes.

### 6.2 Step 2 as implemented

`tools/install_options.py` is the option registry, as data. Each entry holds one `install.py` option:
its flag, kind (`flag`, `int`, `str`, `path`, `choice`, `list`) and argparse default, and how each
surface expresses it. That is its LocalInstallation field, its openshift-beta path, and its quickstart
answer. For `openshift up` it also records whether the flag is derived mechanically from one `install`
field (`generic`), whether it goes to `local` only and never to the offline plan (`local_only`), and the
integer range up checks.

- **Derived from the registry:** `install_config`'s field-to-option mapping, its optional fields and
  its non-string fields; `openshift_up`'s `PATH_FIELDS`, `BOOLEAN_FLAGS`, `INTEGER_FLAGS`,
  `STRING_FLAGS`, `LIST_FLAGS`, `INTEGER_BOUNDS`, `INSTALL_FIELDS` and `LOCAL_ONLY`. A new generic
  `install` field therefore needs only a registry entry plus its schema property. The nested objects
  (`repositoryManager`, `deliveryRegistry`, `externalReviewRepair`, `dependencyCacheWarm`,
  `vulnerabilityIntake`) keep their hand-written translation, and the registry names the path of each of
  their options.
- **Checked against the registry (T3):** `install.py`'s parser (the same flags, kinds, defaults and
  destinations); both schemas' properties; the integer bounds, size and user grammars against the
  installer modules' constants; and the quickstart answers. T2 also requires that the registry declares
  exactly what each surface reaches.
- **Not generated yet:** argparse (with its help texts) and the JSON schemas. This is the smallest step
  that makes the registry authoritative: a drift in either direction fails a test. Generating them can
  follow without changing the registry's shape.
- **F2 closed on OpenShift:** every installer option without a platform reason is now an openshift-beta
  field. `repositoryManager` takes `mode: external` with `url`, `credentialFile` (local only) and
  `egressCIDRs`. The flat fields are `tektonCICandidatePods`, `tektonCIFetchPods`,
  `tektonCIRepositories`, `tektonCIPipelinesOperatorUser`, `dependencyOverlaySize`,
  `dependencyOverlayWait`, `dependencyCacheAutoSize`, `dependencyCacheAutoWait`,
  `deliveryApprovalTimeoutHours`, `deliveryImages` and `consoleImages`. They are flat because
  `tektonCI`, `dependencyOverlay`, `dependencyCacheAuto` and `deliveryApproval` are already booleans in
  v1; the v2 document (step 8) can nest them. Each one requires the feature it refines (`REFINES`), and
  is checked before anything runs. The installer's offline plan then validates the derived flags.
- **Behaviour:** existing configurations derive the same flags with the same values, and defaults are
  unchanged (step 5 unifies them). The order of the generic switches and paths in the installer argv now
  follows the registry, which is `install.py`'s argparse order. The Nexus EULA notice in the plan is shown
  for `mode: nexus` only.

### 6.3 Step 4 as implemented

- **Overlays:** `runtime/k8s/deploy/local/platforms/{kind,konflux,openshift}.yaml`, one per `--platform`
  choice, next to `values.yaml` and `profiles/`. Only `openshift.yaml` sets a value
  (`openshift.enabled: true`). `kind.yaml` and `konflux.yaml` are empty on purpose, since kind and Konflux
  run the chart defaults. The base keeps its path, `deploy/local/values.yaml`. Moving it to
  `deploy/values/base.yaml` (section 4.2) is a rename that can follow without a render change. The
  other keys section 4.2 plans for the overlay (DNS peer, identity mode, console exposure) are deferred
  to step 11: today they are chart conditionals on `openshift.enabled` and generated values, and they move
  into the overlay with the shared platform profile.
- **One value-file list:** `install.chart_value_files(platform, profile, images)` returns the base, the
  profile, the platform overlay and the image lock, in that order; generated values follow them. Every
  path that renders or installs the runtime chart uses it: `install.py plan` (the preview) and `local`,
  so quickstart and `openshift up`, which run `install.py`, use it too, as do the kind verification
  installers (`verify_publication_install`, `verify_review_install`). The Konflux prepared configuration
  merges the overlay into its recorded `localValues`. The overlay is empty there, so its request digest
  is unchanged. No installer path sets `openshift.enabled` outside the overlay, and
  `install.generated_values` refuses generated values (the plan preview, local's values) that set an
  overlay key.
- **Render-identical:** every T1 scenario, kind and OpenShift, every profile on kind and OpenShift, and
  the Konflux maintenance plan render byte-identical `helm template` output before and after.
- **Recorded installations:** `helm get values` returns the same supplied values for
  `-f platforms/openshift.yaml` as for `--set openshift.enabled=true`, and the empty kind and Konflux
  overlays add nothing. The upgrade and preparation tools re-render from those values alone
  (`bootstrap_prepare`, `runtime_upgrade_pause`, `initial_activation`). A release installed with the old
  `--set` therefore re-renders identically, and upgrading it with the overlay records the same values.
- **Tests:** `PlatformOverlayTests` in `tools/test_install_modes_contract.py` checks:
  - one overlay per platform choice, with exactly the reviewed values;
  - no profile, image lock or generated `local` value sets an overlay key;
  - no installer source sets `openshift.enabled` in code;
  - plan and local pass the shared list, and no `--set`;
  - the regression: for every scenario, the old `--set` recorded-values shape equals the new one, and
    rendering it alone equals the installer's render.

### 6.4 Step 5 as implemented

Each registry entry now carries `value`: the one effective default, which the installer applies when the
option is absent. It is the argparse default where argparse has one. Otherwise the installer module
applies it, and T3 compares the two (`test_each_option_has_one_default_the_installer_applies`).

- **Derived from the registry:** `install.py`'s own defaults (`MAIN_DEFAULTS`: platform, cluster,
  provider, image lock, repository, environment, profile); `openshift_up`'s `BOOLEAN_DEFAULTS`,
  `ENVIRONMENT`, `GITHUB_AUTH` and warm-cache defaults; and quickstart's `DEFAULT_ENVIRONMENT` and
  delivery-profile answers.
- **Named differences:** a front door that defaults differently does so only through
  `install_options.ENTRY_DEFAULTS`, which records the value, the condition and the reason. A platform does
  so only through `PLATFORM_DEFAULTS`. T4 no longer has an allowlist. A difference that no entry explains
  fails, and each entry is checked against what its front door derives.

  | Option | Default | Differs at | Why it stays |
  |---|---|---|---|
  | `--admission-feedback` | off | quickstart (delivery), `openshift up`: on with publication | On a re-run, raw `local` would start commenting and require issue write on the existing publication credential |
  | `--flow-console` | off | quickstart (delivery): on | On a re-run it would add a Deployment, a database role and console image pins |
  | `--github-auth` | `none` | quickstart (delivery): `gh-cli` | A re-run would start reading a host credential it did not use before |
  | `--images` | the committed lock | quickstart: the checkout's signed lock (#1123) | Computed by `checkout_images` |
  | `--dependency-cache-warm-seconds` | off | `openshift up` with `dependencyCacheAuto`: 1800 | A re-run of `local` would request a fill and wait up to 30 minutes it did not before |
  | `--generation-tool-seconds` | 300 | `--platform openshift` with a kata RuntimeClass: 600 | A Kata VM build_test takes 4-5 minutes (#1194) |

- **Schemas:** the optional, non-path, non-switch fields of both schemas declare the registry default as
  their JSON Schema `default` annotation (for openshift-beta, the `openshift up` entry default). The
  openshift-beta bounds, grammars and length caps are the installer's own constants. Generation seconds,
  steps and answer tokens use 600-1800, 24-64 and 4096-8192 instead of 1-100000. CI repositories are
  lowercase (`tekton_ci_install.REPOSITORY`). The Pipelines operator user cap is 339, which is the longest
  user the grammar admits, instead of 253. Values outside these limits were already refused by the
  installer's plan. `openshift up` now refuses them earlier, before anything runs.
- **Pinned:** `openshift_up.LOCAL_ONLY` is tested as an exact set.

### 6.5 Option scope and the rotation variant (#1640)

Each registry entry declares a `scope`: `installation` for what the installation is (cluster, profile,
environment, stations, credentials, budgets), or `repository` for what binds it to the repository it
serves. A repository rotation (epic #1639) keeps every `installation` option and rebinds or drops the
`repository` ones.

- **Shared base:** `install_rotation.rotation_variant(options, target, manifest)` works on registry
  flags. It loads the target's project manifest with `project_install.load`, so the manifest must belong
  to the target. It then binds `--repository` and `--project-manifest` to the target, and sets
  `--tekton-ci-repository` to the target alone when it is configured. Every other `repository` option
  is kept or dropped by one rule in `install_rotation.RULES`, using the installer's own manifest checks:
  - delivery options need a `delivery` section (`project_install.has_delivery`);
  - the dependency overlay needs `verification.dependencies.overlayPath`;
  - the cache fill and its warm run need `verification.dependencies` and `tekton.modules`;
  - the generator tool budget is always kept as configured (#1689): the installer never lets a run change an
    installed budget, so it stays installed for a target whose manifest has no `tekton.tools`, and that target's
    generations are offered no tool (the installer accepts the budget without `tekton.tools` only in a rotation's
    `--rotation-intent` run);
  - the vulnerability intake and external review repair are always dropped.

  A build bundle is refused. The derivation applies nothing; the audited rebind is `repository rotate`
  (#1643).
- **Immutable options (#1689):** `candidate_install.INSTALLED_BOUNDS` (with `RUNTIME_CLASS_BOUND`) is the one
  table of what no installer run changes in an installed execution configuration: the generation steps, time and
  answer-token bounds, the model service, the generator tool budget, the model budget and the sandbox RuntimeClass,
  each with the options that select it and the installer's refusal. `require_unchanged_tool_budget` checks that table.
  A rule that would drop one of its options fails the module check, because each must be in a `keep` rule or be
  `installation`-scoped. `ImmutableOptionContractTests` derives the refusals from the installer guard, so the two
  cannot drift.
- **Thin overlays:** `install_config.rotation_variant(config, target, manifest)` returns the
  LocalInstallation document, and `openshift_up.rotation_variant(config, target, manifest)` returns the
  openshift-beta configuration. The OpenShift overlay changes only the `install` section and removes
  each dropped top-level field whole. It never touches `production.*`, and it does not re-run up's
  production-role cross-checks, because a rotation never runs that role. Its result is the input of
  `installer_args`.
- **Tests:** T3 requires a scope on every entry and freezes the `repository` set. It also requires one
  scope per top-level `install` field, and that each `repository` option is in exactly one rotation rule.
  `RotationVariantParityTests` (T4) rotates one installation through both front doors and compares the
  effective installer options. `tools/test_install_rotation.py` covers the go and python evaluation
  variants.

### 6.6 Repository drain (#1642)

Before a rotation rebinds the installation, the departing repository is drained
([merge controller: repository quiescence and drain](../operations/merge-controller.md#repository-quiescence-and-drain)).

- **Shared base:** `install_repository_drain.drain(values, apply, inspect, repository, ...)` derives the
  drain values from the installation's own chart values (only `runtime.intakePaused` changes, a setting the
  shared chart already has), polls the migrator's `inspect-repository-quiescence` report within a bounded
  timeout, and restores the original values when it times out or fails (`IntakeRestoreFailed` if that
  restore fails too). A permanent refusal (`InspectionDenied`) stops it at once; an unavailable inspection
  (`InspectionUnavailable`) carries one reason class of `REASONS` (#1686), and a timeout names them with counts.
- **Thin overlays:** each front door supplies `apply` (upgrade its runtime release to given values) and
  `inspect` (run the migrator with the database connection on stdin). `repository rotate` (#1643) wires them;
  no chart or schema change is per platform.
- **Tests:** `tools/test_install_repository_drain.py` reads the report classes from the Go source it decodes.

### 6.7 Repository rotate (#1643, #1644)

`./install.sh repository rotate --config LOCAL.json --to OWNER/NAME --project-manifest F` and
`./install.sh openshift repository rotate --config FILE --to OWNER/NAME --project-manifest F` re-point one
installation at another repository, with `--plan` (read-only, deterministic) and then `--confirm <plan digest>`.
`--restore` (instead of `--to` and `--project-manifest`) returns to the recorded home binding byte for byte, or
refuses; a plain `--to <home>` is refused with that pointer. `./install.sh repository status --config LOCAL.json`
and `./install.sh openshift repository status --config FILE` show the bound repository and its history.

- **Shared base:** `tools/install_repository_rotate.py` runs every phase and every refusal. Each phase is recorded
  in the intent file `<state>/repository-rotation.json` before the next starts. An interrupted rotation refuses a
  new one, and every command that changes the installation, until `--resume --confirm <its digest>`. Those
  commands (`install.py` `COMMAND_EFFECTS` WRITES: `local`, `credentials`, `sandbox`, `uninstall`,
  `runtime-upgrade` and the other cluster writers) also hold the same lock (`<state>/repository-rotation.lock`)
  for their whole run, so a rotation and such a command never overlap; `openshift up|down|bridge-sync` refuse an
  interrupted rotation too, before and again inside their session lock. `eval` refuses an interrupted rotation
  before every phase, and its cluster role before it deletes a cluster. A rotation also holds the evaluation
  kit's cluster lock (`<state>/eval-kit.lock`) for its whole run, so an evaluation run (its recreate included)
  and a rotation never overlap; the installer run the kit starts does not take it. A test keeps the table complete over every
  command. Before every phase after phase 3,
  including on `--resume`, the rotation re-verifies that each credential still names the target, the planned
  account and the resourceVersion phase 3 left. Phase 3 re-scopes only a credential of the account the plan
  recorded, at the resourceVersion the snapshot recorded.
  The plan refuses a profile other than `verification` (a project manifest needs it) and a built-in reference home
  (`os-santiago/homedir`, `os-santiago/saferus`, which have no manifest to rotate back to). The local overlay also
  checks the variant against the installer's own contract (`install_config.load`) before any effect; the OpenShift
  overlay checks it against up's validation (without the production role), the model requirement and
  `installer_args`, reading its configuration once.
  Before any effect, the plan also compares the variant with what the installer treats as immutable (#1689). It
  refuses `immutable-option-dropped` when the variant drops, adds or changes such an option compared with the
  configuration. It refuses `installed-bound-differs` when the live execution ConfigMap holds a different value
  than the installer run would select (`candidate_install.installed_bound_differences`). The selected values are
  rendered by the installer's own functions (`budget_config`, `upstream_budget` over the model upstream document,
  `set_tool_budget`) and compared field by field as the installer guard compares them. The options compared are
  the run's effective arguments: the variant's, plus the immutable options passed through as installer arguments
  (a local `-- --model-upstream F`). A model upstream document edited since the installation is therefore refused
  here, not in phase 4. An omitted tool window on a Kata sandbox is checked in the installer's order: the computed
  default's room first, then the recorded window. Phase 0 runs the same check again, and so does every `--resume`
  whose installer run is still to come (phase 0 done, phase 5 not), so a mismatch stops the rotation before phase 3
  re-scopes the credentials. After the installer run, no phase runs the installer again, so a resume is not
  rechecked and an applied rotation is never stranded. Other installer-run refusals (storage class, model credential, image lock) still surface in
  phase 4; the installer has no effect-free preflight mode for them yet, and the storage-class keep refusals are
  not in the table.
  - Phase 0 (validate) changes nothing in the cluster. It checks the target name strictly and against the allowlist:
    the built-in default (the recorded home repository, `<state>/repository-home.json`, written once from the served
    repository, or `<home owner>/ai-sdlc-eval-*`), or an entry of the operator allowlist pinned to the target
    manifest's digest (§6.8). No installer input widens it; only a recorded `repository allowlist` revision does. The
    plan reads the allowlist and records `allowlist {revision, digest, entry}`; phases 0 and 3 read it again and refuse
    `allowlist-changed` once its head digest differs. It refuses a source-reader Secret of another repository and
    re-checks the same gh account against the target: the stored token's account must have write access, and the
    ambient `gh` must be that account. It reconciles the target's ruleset into the target's own receipt
    (`<state>/merge-protection/<owner>__<name>.json`; the first repository keeps `merge-protection.json`) and fills
    `merge.rulesetID` in a private copy of the manifest.
  - Phase 1 (snapshot) writes `<state>/repository-bindings/<owner>__<name>.json`. It holds the policy and its
    digest, the installed project manifest and intake configuration (public documents) with their digests, the
    merge receipt, and credential references (name, resourceVersion, repository, account). It holds no Secret
    value.
  - Phase 2 drains through §6.6. The front door maps the migrator's refusal suffix to a reason class
    (`: maintenance-identity` and `: invalid-request` to `InspectionDenied`), a failed database forward to
    `port-forward-failed` with kubectl's error class, and never shows the migrator's stderr. The plan runs the same
    inspection once, read-only, and refuses with its reason before any effect (#1686). On OpenShift the confirmed
    rotation forwards the database as the installer identity, which holds `pods/portforward` only on
    `ai-sdlc-postgres-0` in `ai-sdlc-runtime`; `InstallerIdentityContractTests` maps every cluster call of a
    rotation, a restore and an abandon to its verb, resource and name and checks the installer's rules grant it.
  - Phase 3 re-scopes both GitHub credentials through `github_client.rescope`, the only path that changes a
    credential's repository. A test keeps the rotation its only caller. It also checks the target's merge receipt.
  - Phases 4 and 5 run the front door's own installer on the variant with the internal `--rotation-intent`.
    `configure_identities` accepts only the change the intent names: the repository from source to target, and the
    project binding to the filled manifest. Keys are kept, and an environment change is refused. Helm keeps intake
    paused. The migrator's `record-repository-connection` then writes the `repository_connections` row from the
    installed policy and intake documents, and the authority ConfigMap gets the `ai-sdlc.io/served-repository`
    annotation.
  - Phase 6 (disconnect, only when the departing repository is not the home one) runs the migrator's
    `disconnect-repository` with the departing binding phase 1 recorded: `store.DisconnectRepository` ends its
    remaining work terminally and records `disconnected`. It is refused while the departing repository is still
    the newest connection (`: served`) or has work in flight again (`: busy`); both stop the rotation resumably.
    Leaving home disconnects nothing.
  - Phase 7 checks the served revision and the rollout, then resumes intake if the drain paused it.
- **Abandon (#1686):** `repository rotate --abandon --confirm <intent digest>` (both front doors) archives an
  interrupted rotation that changed nothing durable: interrupted at validate, snapshot or drain, with only validate
  and snapshot completed. It refuses unless the live installation equals the snapshot (release values and their
  intake setting, policy, intake configuration, credential resourceVersions, intake not scaled down), or, without a
  snapshot, the planned policy. It reads the cluster only (no migrator, no Helm upgrade, no gh; on OpenShift as the
  operator credential, no installer session), writes the intent with what it checked to
  `<state>/repository-rotations-abandoned/<digest>-<attempt start>.json` (one audit record per attempt; an abandon interrupted after writing it finishes on retry; never a restore source) and removes the
  intent, which releases the write block. Phase 0's target ruleset reconciliation and home record stay.
- **Restore (#1644):** the home binding is the file the rotation that left home recorded, checked against that
  rotation's archived intent (`<state>/repository-rotations/<digest>.json`). The policy keeps its keys, environment
  and version from the live one and derives grants, autonomy and freeze from the configuration, and the intake
  configuration follows the repository and the credentials' account. So the plan refuses a configuration or
  installer arguments other than those the installation left home with, keys, environment or version that differ
  from the binding, and an intake configuration it predicts would differ. Before Helm runs, the installer run
  refuses a policy (`Rotation.identities`), intake configuration or project manifest (`Rotation.release`) that is
  not byte-identical to the binding; the project ConfigMap name follows the manifest digest, so it is the same
  name. The home intake cursor for the restored configuration must exist (the migrator's read-only
  `inspect-repository-binding`): the plan checks it, and phase 7 checks it again before intake resumes, so a
  missing cursor never lets intake rescan the home repository from the start (it stays paused, and is paused
  again if the cursor is found missing after intake resumed or on a resumed verify). Phase 7 also
  checks the live bytes, and after intake resumes waits up to 600 s for the home repository's configuration
  strandings to clear; a timeout stops the rotation resumably. A→B→A gives the same policy.json
  digest, intake digest and project ConfigMap name, and B's work is terminal.
- **Status and the early refusal:** a finished rotation writes `<state>/repository-served.json` with the cluster
  UID. A later installer run (any WRITES command, and `openshift up` inside its session lock before prerequisites)
  for another repository is refused before any effect, with `--restore` as the way home. A record of another
  cluster (the cluster was recreated, so its ownership record is gone or names another UID) is ignored with a
  note. Without a record there is no early refusal; `configure_identities`' scope check still refuses another
  repository than the installed policy's, later in the run.
- **The unbound gate (#1757 S5):** the served record is `ai-sdlc.repository-served/v2`
  (`{version, state, repository, planDigest, clusterUID}`, `state` `bound` or `unbound`); a v1 record (no `state`)
  still reads as bound. While the record of the owned cluster says `unbound` (parked on `repository`, serving
  none), every command that would serve a repository again is refused before any effect, with `repository connect
  --to OWNER/NAME --project-manifest F` or `repository connect --restore` as the way out:
  - Refused: every `COMMAND_EFFECTS` WRITES command not in `install.UNBOUND_SAFE` (`local`, `credentials`,
    `sandbox`, `runtime-upgrade` and the other cluster writers; in `local_gate` and in the front gate), `openshift
    up` (before and again inside its session lock), `repository rotate`, and the `eval` kit's cluster (install)
    phase. `runtime_upgrade_pause` refuses itself when run directly.
  - Allowed: every READS command, `uninstall`, `openshift down`, `openshift bridge-sync`, `runtime-upgrade
    status|backup-status` (wherever the options stand: `runtime-upgrade --cluster X status` too), and the installer
    run of a connect: a `--rotation-intent` whose plan says `connect: true` (a rotation intent without it is refused
    while unbound). A test keeps `UNBOUND_SAFE` to named commands.
  - In-cluster layer, which holds when the local state is lost (for example after `openshift down --forget-state`):
    the authority ConfigMap's `ai-sdlc.io/binding-state=unbound` refuses every installer run but a connect's (a
    rotation whose plan says `connect: true`; any other rotation is refused too). It is read:
    - early in `install.py local` (after the ownership check, before any apply) for every WRITES command, and again
      in `configure_identities`;
    - by `repository rotate` in its plan and again at the start of phase 0 (validate), also on `--resume`, before
      its first GitHub write (the ruleset reconciliation, then the credential re-scope in phase 3);
    - by the writers that render the chart outside `install.py local`, before any effect
      (`install_repository_rotate.refuse_unbound_live`): `runtime-upgrade` (every non-status subcommand),
      `initial-runtime`, `prepare`, and konflux `local --configure-prepared`.
    An absent ConfigMap (before the first install) passes; a read error (RBAC, API, an unreadable answer) refuses,
    and so does any value other than `bound` or `unbound`. The installer identity already reads that ConfigMap
    (`InstallerIdentityContractTests`).
  - Limit until S7c: the `connect: true` marker is part of an unkeyed local plan digest, so whoever can write the
    state directory can forge a connect intent that passes both layers (and then meets the ordinary intent binding
    checks). S7 binds the connect to in-cluster and database authority: S7a's database token (§6.10) already
    refuses a rotation's connection record while unbound, and S7c adds the cluster marker and the installer gates.
  - `repository status`, `./install.sh status` and `openshift status` report `bound` and `parkedOn` (the parked
    repository, from the record or, with the annotation alone, from the live policy).
  - `repository disconnect` (S6, below) writes the unbound state, and `repository connect` leaves it (S7). Tests:
    `tools/test_install_unbound_gate.py`.
- **Repository disconnect (#1757 S6):** `./install.sh repository disconnect --config LOCAL.json [--end-home-work]
  [--park-awaiting-merge] [--drain-timeout N] (--plan | --confirm T [--resume] | --abandon --confirm T |
  --rollback --confirm T)` and
  `./install.sh openshift repository disconnect --config FILE ...` (the same base, `tools/install_repository_disconnect.py`,
  through the installer identity's session on OpenShift) leave the served repository and serve none, without a
  reinstall. The plan is read-only and deterministic (no timestamp; its digest is the token). The intent shares the
  rotation's intent file, lock and write block (`plan.operation: disconnect`), so a disconnect and a rotation never
  overlap, every command that changes the installation is refused while one is interrupted (with the disconnect's own
  `--resume` pointer), `repository rotate --resume` refuses a disconnect intent, and `--rotation-intent` never accepts
  one.
  - Refused before any effect: an installation already unbound (the local served record or the authority annotation);
    the vulnerability intake installed for the departing repository (its CronJob is outside the chart, so
    `runtime.unbound` does not stop it; unreadable settings refuse too); the home repository without
    `--end-home-work`; a repository the database's connection records cannot name (`repository-name-unsupported`:
    `store.laneRepository` needs an alphanumeric first character and at most 100 characters per part, stricter than
    `authority.ValidRepository`, for example `owner/.github`); and the rotation plan's refusals that apply
    (platform, build bundle, a built-in reference home, the verification profile, drain bounds, an unavailable
    quiescence inspection, credentials that do not name the served repository and one account); a database that does
    not record the installation bound to the departing repository (`bound`, and its newest connected-or-unbound
    connection record a connected one naming it: `store.UnbindRepository`'s own condition), checked again at validate;
    and a missing intake configuration (the binding inspection and the unbind need it). A disconnect makes no GitHub
    call and re-scopes no credential. validate records the home repository when it is not recorded yet, as a
    rotation's does, so a later connect finds it.
  - Phases: validate (the plan's checks again), snapshot (`phase_snapshot`: the departing binding a restore needs),
    drain (§6.6), unbind-release, unbind-record and verify. unbind-release first checks, with no effect, that the
    repository is still quiescent (one quiescence inspection judged as the drain judges it, so with
    `--park-awaiting-merge` a pull request merged after the drain refuses here) and that the database still records
    it bound. It then annotates the authority ConfigMap
    `ai-sdlc.io/binding-state=unbound` (from here on the in-cluster gate refuses a plain installer run), then upgrades
    the release with the inner (and, with build, outer) policy frozen, `runtime.unbound=true` and intake paused, and
    waits until every Deployment the release scales to zero reports `status.replicas` 0 at its observed generation and
    no Pod of it is left, running or terminating (spec replicas alone are not enough). The intake and producer
    Deployments must be among them. A Pod that outlives the wait (300 s) refuses resumably. unbind-record runs the
    migrator's `unbind-repository` with the live installed (frozen) policy and intake configuration, so `not-frozen`
    checks what is installed; the report must name the departing repository and the live project digest. A generic
    denial (the maintenance try-lock held by another operation) is retried up to three times. On `not-bound` the
    binding inspection is read: a record an interrupted attempt of this intent already committed (unbound, the
    repository and project, actor `repository-disconnect` and this intent's exact reason, which names the plan
    digest's first 16 characters) is recognised (`recovered`), never written twice; any other record, an older or
    foreign unbind included, refuses. `busy` refuses. verify checks the annotation, zero Pods, the vulnerability
    intake again, and the database's newest connection record (this intent's unbound record, at the revision
    unbind-record reported, `bound` false), then writes the served record v2 with state `unbound`.
  - Every `execute()` pass, a `--resume` too, re-reads the cluster identity and the live binding-state annotation:
    before unbind-release the installation must still be bound (unbound since the plan refuses: abandon the intent);
    from unbind-record on it must still be unbound (turned back refuses, before the unbind is recorded).
  - `--abandon --confirm T` applies at validate, snapshot or drain (`install_repository_rotate.abandon`).
  - `--rollback --confirm T` is the way out past the drain, for an intent stopped at unbind-release or unbind-record
    (work in flight again, which can last: merge requests, outbox rows and claimed requests have no age bound and
    their workers are stopped; a database no longer bound; Pods that would not stop) while the database still
    records the installation bound to the departing repository. Every refusal of those two phases names it. It
    applies the snapshot's release values again (the departing policy as recorded, `runtime.unbound` gone, intake as
    before the drain; the result must equal the snapshot's values digest), waits until the runtime Deployments roll
    out, checks that the runtime holds the snapshot's policy, reads the database binding again, and only then removes
    the binding-state annotation and checks it is gone, so the in-cluster gate holds until the runtime serves again.
    The archived intent (`<state>/repository-disconnects-rolled-back/`) is the audit record. Once the unbind is
    recorded (the database is unbound, or the intent reached verify) only `--resume` finishes it, and a connect
    serves again.
  - An unbind attempt can outlive its command: the `unbind-repository` container keeps its database context (20 s,
    `context.WithTimeout` in `runtime/k8s/components/migrator/cmd/repository_unbind.go`) after a killed client. Each
    attempt therefore runs in its own container, named `ai-sdlc-unbind-<plan digest 16>-<attempt>` and labelled
    `ai-sdlc.io/unbind=<plan digest 16>`, and records `unbindAttempts` and `unbindAttemptAt` in the intent before the
    migrator runs. A rollback is refused with no effect while a container with that label exists (`podman ps -a
    --filter label=...`; an unreadable list refuses too), and within 60 s of the newest attempt (the migrator's 20 s
    plus a 40 s margin to pull and start it; a test pins it to the Go timeout; a clock that went back counts as no
    time elapsed). If the database records the unbind anyway by the time the rollout is done (#1770 R-A), the
    rollback keeps the annotation, sends the intent back to unbind-release, applies the frozen, scaled-down release
    again and waits until its Pods are gone (so no bound runtime runs against an unbound database), and refuses;
    `--resume` then finishes on that record only when it is this disconnect's own (actor and reason), never writing
    a second one, and ends any work created since with `disconnect-repository` (which the store admits once
    unbound, and refuses while work is in flight: resume again once it is quiescent).
  - That refusal can last: after a recovered unbind the runtime is at zero, and claimed requests, queued merge
    requests and outbox rows have no age bound, so nothing ends them and the work-ending disconnect stays busy.
    Rollback is closed at that point. Only a connect (S7) or manual database work gets out (#1765).
  - Any other unbound record found there (a foreign or older unbind) stops the resume. The installation is then
    frozen, scaled down and annotated unbound, which is the safe state: keep it. Read the record's actor and reason
    with `./install.sh repository status`. Do not remove the annotation and do not roll back by hand: the database
    serves no repository, so only a connect (S7) serves one again. Keep the intent file until then; it blocks every
    other writer of the installation.
  - A resume that starts at `done` (interrupted after verify was saved) re-checks the cluster and the annotation.
    With the annotation removed by hand it refuses, and reads the database to name the way out: when the newest
    record is this disconnect's unbind, annotate the authority ConfigMap `ai-sdlc.io/binding-state=unbound` again,
    then resume; otherwise (another record followed, or the database cannot be read) do not annotate, and check
    `repository status` first. For S7: a history record whose intent file still exists is unfinished (the archive is
    written before the served record and the intent's removal), and must not be read as finished.
  - Rolling back by hand, when `--rollback` refuses because the release values differ from the snapshot beyond what
    the disconnect changes, or because the snapshot is missing or changed. Keep the intent. Start from the current
    release values (`helm get values ai-sdlc -n ai-sdlc-runtime`): every value but three stays as it is now (images,
    profiles and any change made since are not taken from an old revision). The three:
    - `authority.policyJSON`: the departing policy. From the snapshot (`<state>/repository-bindings/<owner>__<name>
      .json`, `authority.policyJSON`); without a valid snapshot, from the release history: in `helm history ai-sdlc
      -n ai-sdlc-runtime`, find the first revision after the drain's whose values have `runtime.unbound: true` (the
      disconnect's unbound release; a later one is a resume applying the same values) and take
      `authority.policyJSON` from the revision just before it (`helm get values ai-sdlc -n ai-sdlc-runtime
      --revision N-1`, the drain's). Either way its sha256 (of the exact text) must equal the intent's
      `plan.source.policySHA256` (`<state>/repository-rotation.json`); if it does not, stop and keep the annotation.
    - `runtime.unbound`: removed.
    - `runtime.intakePaused`: as before the drain, from the snapshot's `release.intakePaused`, or without one
      `false` exactly when the intent's `completed.drain.pausedByDrain` is true (the drain paused a running intake).

    Then upgrade the release with those values; wait for the runtime Deployments to roll out; check that no
    container labelled `ai-sdlc.io/unbind=<plan digest 16>` exists and that 60 s have passed since the intent's
    `unbindAttemptAt`, if it has one; check that the database still records the repository bound
    (`repository status`); remove the annotation (`kubectl annotate configmap ai-sdlc-authority -n ai-sdlc-runtime
    ai-sdlc.io/binding-state-`); then move the intent file `<state>/repository-rotation.json` aside. Removing the
    annotation earlier would open the in-cluster gate on a stopped runtime.
  - Build releases (`build.enabled`, with `build.outerPolicyJSON` and `build.configJSON`) are out of scope for a
    disconnect (#1770 R-C): the plan refuses a build bundle and the Konflux platform, the only ones that install
    them, so such a release never reaches unbind-release; `--rollback` refuses one too (no values candidate), and
    the manual procedure above does not cover it.
  - `openshift down --forget-state` warns when the local served record says unbound (the cluster stays unbound and
    only that state names what it is parked on). An interrupted disconnect is named in its plan and refused, as any
    interrupted rotation is (#1643): only that state resumes or rolls it back, so it must be resumed, rolled back or
    abandoned first.
  - Known limit, left to S7: the status history scan and the variant check read disconnect intents as rotation
    intents where they read only common fields; S7's connect revisits both.
  - Threat model: the operator who runs it is trusted; the disconnect protects the served repository from stray work
    (an installer run, a rotation, the intake or a producer) after the operator decided to leave it. The in-cluster
    annotation is set before the release changes, the release is frozen as a second barrier, and the database records
    the unbind only after every Pod of the scaled Deployments is gone. Limits: the connect marker S7 adds is still an
    unkeyed local digest (§ unbound gate); the vulnerability intake is refused, not stopped; a writer that holds the
    state directory can edit the local records (the in-cluster annotation and the database stay authoritative).
  - Tests: `tools/test_install_repository_disconnect.py` (happy path, every refusal, a crash before and after each
    phase with resume, the deterministic plan, a Pod stuck terminating, status replicas, the annotation re-read on
    resume, bounded retries and a recovered commit, a foreign unbound record refused, the database checks at plan,
    validate and unbind-release, the gate set before the release changes, rollback from each refusal and its
    refusals, abandon, the front-door parity, and every cluster call of a disconnect, an abandon and a rollback mapped
    to a grant of the installer identity).
- **Intents written before #1644:** their plan names no phases, or (the shape #1678 wrote) names the seven phases
  validate..verify for a rotation whose source is not the home repository (a current plan names the
  disconnect there). They resume with the phases their rotation needs
  now: one leaving an evaluation repository still disconnects it, also when it was interrupted before verify. `repository status` reports the served repository, the recorded home, an interrupted rotation, the
  newest finished rotations, and the database's newest connection records with the served repository's intake
  cursor and strandings; `./install.sh status` and `openshift status` include the local part.
- **Intents written before #1689:** their plan drops `--generation-tool-calls` and `--generation-tool-seconds` for a
  target without `tekton.tools`, so the installer refused phase 4 after phase 3 had re-scoped the credentials, and
  `--abandon` does not apply. Such an intent resumes with its own token: `repository rotate --to B
  --project-manifest F --resume --confirm <its full 64-character plan digest>` (the same inputs and drain flags as
  its plan; `openshift repository rotate --config FILE ...` on OpenShift). An interrupted rotation is never
  re-planned, so its plan and digest stay as confirmed. Before any phase runs, the resume corrects only its
  variant. Every immutable option the plan dropped is restored with the configuration's value (the configuration
  digest is the plan's). The variant document is derived again from the validated manifest, which must be
  unchanged, and must equal the plan with those options restored. The live installation is checked against it.
  The correction is recorded in the intent as `variantCorrection`, with the previous variant digest. The correction
  is deterministic, so a crash part-way is corrected again on the next resume. The fixed derivation gives a new
  plan, and so a new `--confirm` token, for the same inputs: a new rotation is planned again with `--plan`.
- **Home-only options:** the vulnerability intake and external review options are dropped for every target but
  the recorded home; back home (`--restore`) they are kept, so the restored policy is the recorded one.
- **Delivery never crosses repositories without a grant:** `install_rotation.rotation_variant(..., home)` drops
  every delivery option (approval, registry and its push secret, images) for any target other than the recorded
  home, whatever the target manifest declares, unless the target's allowlist delivery grant applies (§6.9, #1757
  S3). Back home, delivery enabled with a manifest that has no delivery section is refused.
  `--production-url` is installation-scoped and travels with `production.*`, which a rotation never touches. It is
  only the console's link.
- **Thin overlays:** the local overlay (`install_repository_rotate.local_adapter`) reads the LocalInstallation
  document. It accepts only the installer arguments the document cannot express (`-- --tekton-ci --github-auth
  gh-cli ...`), and they go into the plan. The OpenShift overlay (`openshift_up.repository_rotate`) reads the
  openshift-beta configuration. It runs `installer_args` of `openshift_up.rotation_variant` through the
  installer-identity session when one is configured, and never runs up's production phase.
- **What keeps running:** the plan's `residual` lists what a dropped option leaves installed. For example, the
  vulnerability intake keeps filing issues in the home repository, and they wait for the return home. External
  review and delivery are chart-rendered, so the upgrade removes them.
- **Tests:** `tools/test_install_repository_rotate.py` (with `tools/test_install_repository_restore.py` for the
  restores) runs every phase against stubbed kubectl, helm, podman and gh. It covers each refusal, the happy path, A→B→A and B→C→A restores, a crash and resume at each phase of a
  rotation and of a restore, a canary sentinel that never reaches an output, argument or state file, and the plan's
  determinism. The migrator's two commands run against a real database in
  `runtime/k8s/components/migrator/cmd/repository_disconnect_test.go`; the live A→B→A run is #1645.
- **Unbound primitives (#1757, stage S4):** the building blocks of a disconnect-only operation, which leaves the
  installation bound to no repository. No installer command creates this state yet: the gate that keeps a plain
  installer run from undoing it is S5, and `repository disconnect` itself is S6. The primitives are:
  - `repository_connections.state` admits `unbound` (migration `0099_repository_connection_unbound.sql`, a
    relaxation the configuration fence admits).
  - `store.UnbindRepository` does everything `DisconnectRepository` does in the same maintenance transaction
    (lock the quiescence tables, stop queued work, fail work items, age stale intents, check quiescence, drop
    strandings), then records one `unbound` row that names the repository and the frozen policy revision. It is
    refused unless the newest `connected`/`unbound` record is a `connected` record naming that repository. It
    replaces "rebind first" for this one case. `DisconnectRepository` reads the same newest record, so once an
    installation is unbound it serves no repository and any repository can be disconnected.
  - The migrator command `unbind-repository` takes the same input as `disconnect-repository` and requires a frozen
    policy. Its refusals end with `: not-frozen`, `: not-bound` or `: busy`. `inspect-repository-binding` also
    reports the installation-wide `bound`.
  - The chart value `runtime.unbound` (default `false`) requires the inner policy, and with build the outer policy,
    to be frozen; otherwise rendering fails. It renders the intake, every delivery Deployment and the delivery
    controller with 0 replicas. PostgreSQL, the flow console and the shared dependency proxy and repository
    manager keep running. The flow console receives `AI_SDLC_FLOW_CONSOLE_BOUND_REPOSITORY` (the policy's
    repository, or empty when unbound) and, only when unbound, `AI_SDLC_FLOW_CONSOLE_UNBOUND=true`. It shows "no
    bound repository" only on that explicit signal; an empty repository alone (an older chart) shows nothing.
  - Connection records keep their write order: each insert's `at` is strictly after every recorded row's, under
    the maintenance advisory lock every writer holds, so a clock step back never hides a newer record.

### 6.8 Repository allowlist (#1757 S1, S2)

The built-in default (the recorded home and the `ai-sdlc-eval-*` rule of its owner) always applies; an empty store
means exactly that default. Beyond it, `repository rotate` admits only repositories of the operator allowlist,
which only `repository allowlist` changes, one recorded revision at a time.

- **Command (S2):** `./install.sh repository allowlist --config LOCAL.json` and
  `./install.sh openshift repository allowlist --config FILE`, the shared base `tools/install_repository_allowlist.py`:
  - `--add OWNER/NAME --project-manifest M [--grant-delivery] --reason TEXT (--plan | --confirm TOKEN)`. The name is
    strict and lowercase, never a built-in reference (`project_install.REFERENCES`) and never already allowed by
    the built-in default. `project_install.load(M, OWNER/NAME)` must accept the manifest; the entry pins its SHA-256
    as loaded (before phase 0 fills the ruleset). The installed credentials' account must have write access to the
    repository (`github_client.inspect` with the stored token) and the ambient `gh` must be that account; the
    revision's actor is `gh:<login>`. `--grant-delivery` needs delivery configured and a `delivery` section in the
    manifest; it records `{environment, optionsSHA256}` (the SHA-256 of the configured delivery options, path options
    by file content). §6.9 describes how a rotation uses it. A second `--add` of a listed repository replaces its pin.
  - `--remove OWNER/NAME --reason TEXT (--plan | --confirm TOKEN)`, never the repository the installation serves.
  - `--show`: the recorded allowlist and the built-in default, read-only.
  - It holds the rotation lock and is refused while a rotation is interrupted. The plan reads the head (revision
    and digest) and the next document; its digest is the `--confirm` token. The change is one
    `record-repository-allowlist` call compared and swapped on that head. A refusal without a reason class (a busy
    maintenance lock) is retried up to 3 times after reading the head again: still the planned head, the same
    record is sent; already the planned document at the planned revision, it was recorded (a lost answer); anything
    else is `allowlist-changed`, with no second write (never recorded over, never rebased onto the new head, so a
    concurrent `--remove` stands). A head that cannot be read again leaves the outcome unknown: check it with
    `--show`. Home is `home_of`, as in `repository rotate`.
- **Phase 0 consumption (S2):** when the source or the target is outside the built-in default, `plan()` reads
  `inspect-repository-allowlist` through the migrator (read-only, as the quiescence probe does), validates the head
  again (its digest is the SHA-256 of its canonical JSON) and binds its `clusterUID` to the live cluster. Named
  refusals, each before any intent exists: `not-allowlisted`, `allowlist-manifest-differs`, `allowlist-unreadable`
  (fail closed, including a migrator that predates the commands) and `allowlist-other-cluster`. Phases 0 and 3
  refuse `allowlist-changed`; recording the planned document again restores the planned digest, and the rotation
  resumes. A rotation between built-in repositories cannot be widened by the allowlist, so it neither reads nor
  rechecks it (the plan records `allowlist: null`), as before #1757. `--restore` returns to the built-in home, so it
  neither reads nor rechecks the allowlist either: a broken or changed allowlist never strands an installation away
  from home.
  `Rotation.allows_scope` admits the plan's entry.
  Repositories are compared case-insensitively.
- **Installer identity:** the command's cluster calls are the rotation's (the cluster UID, the authority ConfigMap,
  the credential Secrets, the database Secret and Pod, and the database forward); `--confirm` runs in the installer
  session on OpenShift, `--plan` and `--show` as the operator credential.

- **Store:** migration `0098_repository_allowlist.sql` adds `repository_allowlist_revisions`, an append-only hash
  chain. Each row is one whole allowlist document with these fields:
  - `revision`: from 1, without gaps.
  - `document`: canonical JSON, public, at most 32 KiB.
  - `digest`: SHA-256 of the document bytes, checked by the database too.
  - `previous_digest`: the head it replaced; 64 zeros for revision 1.
  - `actor`: `gh:<login>`.
  - `reason` and `at`.

  It follows the 0092 pattern: only the maintenance identity reads or writes it, row security is forced, and
  everything is revoked from PUBLIC. No component policy or grant exists. A trigger makes rows immutable, and a
  second trigger admits an insert only as the next revision of the current head.
- **Document** `ai-sdlc.repository-allowlist/v1`: `{clusterUID, entries, version}`, keys sorted, no whitespace
  (`json.dumps(sort_keys=True, separators=(',', ':'))`).
  - At most 64 entries, sorted by repository, no repository twice (case-insensitive).
  - Each entry is `{delivery, manifestSHA256, repository}`. `repository` is an exact `owner/name`; wildcards are
    refused. `delivery` is `null` or `{environment, optionsSHA256}`.
  - A document must arrive in its canonical form byte for byte, so one document has exactly one digest.
- **Migrator commands:** both read the database connection from private stdin.
  - `record-repository-allowlist` takes `{databaseURL, documentJSON, previousDigest, actor, reason}`. It runs in one
    maintenance transaction: it validates the whole chain, then compares and swaps on `previousDigest`. Fixed
    refusals: `: stale-chain` (read the head again) and `: invalid-chain` (stop; nothing is appended).
  - `inspect-repository-allowlist` takes `{databaseURL}` and is read-only. It reports the validated head
    document, its digest and the newest 20 revisions. Fixed refusals: `: invalid-chain` and
    `: maintenance-identity`.
- **Threat model:** the store stops silent widening. An installer flag or an agent run cannot add a repository
  without a recorded, attributed revision that changes the head digest. The chain gives tamper evidence, not
  forgery resistance: an identity that can disable triggers (cluster-admin, the database owner) can rewrite
  it. The actor, reason and time are attribution and are not covered by the digest. A database restore rolls
  the allowlist back. Truncating the table would return the installation to the built-in default (a narrowing,
  never a widening), and since migration 0100 a statement-level BEFORE TRUNCATE trigger refuses it for every
  role, the owner included, unless the trigger is disabled first. A session with
  `session_replication_role=replica` skips it too (the trigger fires only in origin mode). Setting that needs a
  superuser (or an explicit grant of that setting), the same class of identity that can disable triggers, so an
  install mode that runs the maintenance identity as a superuser stays within this threat model (#1765).
- **Threat model of the command (S2):** an installer flag, configuration change or agent run cannot widen the
  rotation allowlist: only a confirmed `repository allowlist` run records a revision, attributed to the gh account
  verified to write the repository, and a rotation is bound to the head digest it was planned against. The ambient
  gh check and the attribution are not authentication against an operator with that account or cluster-admin.
  TRUNCATE is refused by the trigger of migration 0100 (the S1 carry-over), on this chain and on
  `repository_connections`.
- **Tests:** real-database tests are in `runtime/k8s/internal/store/repository_allowlist_test.go` (including the
  TRUNCATE guards read on a freshly migrated database, before any fixture) and
  `runtime/k8s/components/migrator/cmd/repository_allowlist_test.go`. The upgrade fence admits a source
  without 0098 (`RepositoryAllowlistMigrations`). `tools/test_install_repository_allowlist.py` covers the command
  (`AllowlistCommandTests`), the rotation's consumption, refusals and resume (`AllowlistRotationTests`), parity of
  the front doors and the installer identity.

### 6.9 Per-target delivery (#1757 S3)

- **Rule:** a rotation to a target other than the recorded home keeps the configuration's delivery options only
  when all three hold: the target's allowlist entry has a delivery grant whose environment is the live
  environment, the target manifest has a `delivery` section, and `install_rotation.delivery_options_digest` of the
  configuration (path options by file content) is the grant's `optionsSHA256`. The allowlist command records the
  grant with the same function. Without a grant the variant, and so the plan, is exactly the pre-S3 one.
- **Plan:** `deliveryGrant` is absent without a grant (the plan, and its `--confirm` token, are the pre-S3 ones),
  else `{state, reason, environment, optionsSHA256}`. `state` is `kept`, or `not-applied` with the first condition
  that failed (`environment-differs`, `no-delivery-section`, `options-differ`); delivery is then dropped as without
  a grant. A variant that keeps delivery without a kept grant is refused ("never cross repositories without a
  matching allowlist delivery grant").
- **Installable scope:** a kept grant is refused with `delivery-scope-invalid` when the target's delivery section
  cannot be installed with the kept options: the registry they select on this platform
  (`delivery_registry.select`) and the environment namespace must be the ones the manifest names
  (`project_install.delivery_scope`, which `install.py` would otherwise refuse in phase 4, after phase 3 re-scoped
  the credentials). It is checked at the plan, before any intent, and at every grant check.
- **The grant is the entry's, the entry the chain's:** the intent is local state, and anyone who can write the
  state directory can recompute its `planDigest`. `deliveryGrant` only says the grant was applied: the grant used
  is always `plan.allowlist.entry.delivery`, and a `deliveryGrant` that disagrees with it, names the home or
  another repository is refused (`delivery-grant-differs`). Every allowlist recheck (and every grant check) reads
  the database chain again and requires the planned entry, grant included, to be in the head document as recorded
  (`allowlist-changed` otherwise), so a forged entry is refused at the next barrier.
- **Shared namespace:** the target delivers in the environment namespace, where other repositories' production
  runs. A kept grant is refused with `delivery-collision` when any target delivery module (every module, not the
  first) names a module (its image repository is `registry/<name>`), a Deployment, or a NodePort that one of these
  uses:
  - the installed (departing) manifest;
  - the recorded home binding's manifest;
  - each earlier home's binding a set-home left (its recorded binding, and the bindings moved to `bindings/epoch-<n>/`, §6.13);
  - the validated manifest of every finished rotation that kept a grant (A to B granted, B to home, home to C: B's
    production still runs), its digest verified. Phase 0 writes each validated manifest to a path named by its
    digest, so a later rotation to the same target never overwrites an earlier one.

  While a rotation from the home runs (a resume after the installer applied the target), the home binding is the
  one that rotation's snapshot recorded. A record that cannot be verified, and an archived file that is not a
  rotation record, is refused rather than skipped. Abandoned rotations are archived apart and
  installed nothing, so they are not in the set. The target's own earlier deliveries are not collisions.
- **Barriers:** the grant is verified again (options digest, entry in the chain, collisions):
  - in phase 0 before it writes anything;
  - on every resume before the next phase;
  - before phase 3 re-scopes the credentials;
  - before phase 4 runs the installer, which reads the option files then.

  An option file that cannot be read is refused (`delivery-grant-differs`), never passed. The allowlist head itself
  is rechecked as in S2 (`allowlist-changed`).
- **Installer gate:** `install.py local --delivery` for a repository other than the recorded home is admitted only
  under a kept grant:
  - under `--rotation-intent`, the intent's;
  - in a plain run, the newest finished rotation's when it left the cluster serving that repository.

  Without one it is refused (`delivery-not-granted`), and so it is when the home record is missing although a
  rotation ran, or names another home than the archived rotations. The offline half (the grant is the entry's, the
  run's options digest is the grant's) runs in `local_gate`, the point of the writing, unbound and
  other-repository gates: before any change to the cluster or to the installation state. Argument validation,
  pinned tool downloads into the tool cache and the configured model probe run before it, as for those gates. The
  cluster half (the entry is in the chain, no collision) runs once the cluster is known, before any apply. An
  explicit `--delivery-images` pin is read once: the digest Helm applies and the bytes both halves hash against
  the grant are the same read. `configure_identities` also refuses a delivery
  station without a kept grant (`Rotation.allows_delivery`), before any identity write.
- **Threat model:**
  - *What the grant answers:* "the home's delivery settings are safe to reuse for this exact target in this
    environment". Only a confirmed, attributed allowlist revision in the database chain records it, pinned to the
    options digest, so an edited approval setting, registry, push Secret name or explicit images file stops
    applying it. The digest covers the push Secret's name, not its contents: replacing the Secret's data under the
    same name keeps the grant applying.
  - *Prevented:* a forged or edited intent or history record granting delivery, at the next barrier or installer
    gate. A plain installer run configuring delivery for a non-home repository without a still-recorded matching
    grant. Delivery under changed or unreadable option files. A granted target naming a module, Deployment or
    NodePort that any production known to be in the namespace uses.
  - *Not prevented:* the grant is not a second production. The target shares the namespace and the registry push
    credential the operator granted. Collisions are checked against the productions this installation's records
    know of; a workload created in the namespace outside the installer is not seen. Someone who can write the
    database chain (the migrator role) can record a grant, as with any allowlist entry. The implicit
    `delivery-images.json` beside the image lock, used on both platforms when no explicit pin is configured
    (`--delivery-images`, OpenShift `install.deliveryImages`), is installation-scoped and not in the digest; only an
    explicit pin's contents are.
- **Tests:** `tools/test_install_delivery_grant.py` covers:
  - the plan, the refusals and their positive twins;
  - the forged intent and forged history (refused on resume, at the chain and at the installer gate);
  - the plain installer run after an ungranted and a granted rotation;
  - the barriers' order (no credential moved, installer not run) and the installer gate's order (`local_gate`
    before any change to the cluster or the installation state, the cluster half before any apply);
  - the collision history (strict, immutable, readable while a rotation from the home runs), module names and
    every module;
  - the installable scope, and a missing or edited home record;
  - option file contents, unreadable files, and the gate hashing the bytes the installer read;
  - the shared digest.

---

### 6.10 Repository connect: the database fencing token (#1757 S7a)

S7 (design comments v1 to v5 on #1757) adds `repository connect`, the one way out of the unbound state. S7a is
its database half; the installer command is S7c.

- **Token (migration 0101, `repository_connect_plans`):** one row per connect plan: its digest, the parked
  (source) repository, the target, `restore` (exactly when source and target are the same repository), the id
  of the unbound connection row it starts from, its state (`active`, `aborted`, `connected`), the id of the
  connected row it recorded, actor `repository-connect`, and a reason naming the target and the plan digest's
  prefix. Only the maintenance identity writes it, inside `maintenanceTx`; row security is forced with no
  component policy and no PUBLIC grant. A row trigger allows exactly: insert as `active`, naming an `unbound`
  connection row of its source, then one move from `active` to `aborted` or `connected` that changes nothing
  else but the connection id and update time (`connected` requires the connection id of a `connected` row that
  carries the plan's reason). Delete and TRUNCATE are refused for every role, the owner included,
  and at most one plan is `active` (a partial unique index). The ids carry no foreign key, so the TRUNCATE guard
  of `repository_connections` (0100) stays reachable.
- **Writers (store):**
  - `RegisterConnectPlan` (the connect's mark phase, before its cluster marker): admitted only when the newest
    connected-or-unbound row is `unbound` and names the source (case-insensitively), and no other plan is
    active. It records that row's id. A resume of the same plan is idempotent while that row is still the newest;
    an aborted or connected plan never registers again.
  - `AbortConnectPlan` (rollback, abandon, clear-marker): moves the active plan to `aborted`, deciding from what
    its own transaction reads. An aborted plan is returned unchanged; a connected one is refused (forward only).
    An active plan whose unbound row is no longer the newest (a database restored from a backup, E14) is aborted
    too: it can never record, so aborting only narrows, and it would otherwise hold the one active slot forever.
  - `ConnectRepository`: the only writer of a connected row while unbound. In one transaction it requires the
    plan `active` and its unbound row still the newest; the target to be the plan's; for a restore, the frozen
    policy revision, project and intake digests to be the parked row's; and the target to be admitted: an entry
    of the validated allowlist head must pin the request's reviewed manifest digest (`manifestSHA256`, the
    installer's `manifest_digest` of the project manifest as reviewed, before its merge rule is filled; S7c: the
    compiled project digest the policy binds is a different value and is never compared with an entry). With no head entry: a
    repository an entry of **any** revision of the chain once named is refused (`revoked`: a removal is sticky);
    otherwise the parked repository restored is admitted (its binding was checked), and a `--to` target only
    when it is a built-in evaluation repository (`OWNER/ai-sdlc-eval-*`) the installation served before. Once
    a home chain exists (§6.12), that evaluation repository must also be of the head home's owner; before it,
    the store does not know the home, and a home target other than the parked one needs an allowlist entry. It
    then writes the
    connected row and moves the plan to `connected`, naming it. A retry of a connected plan with the same binding
    returns its row (recovered).
  - `RecordRepositoryConnection` (the rotation's record) is refused while the installation is unbound
    (`ErrRepositoryUnbound`).
  - `InspectConnectPlan` reads the plan, the active plan and the newest connected-or-unbound row in one read-only
    maintenance snapshot: the connect's barrier before every effectful phase (design v5 V1). The newest row
    carries its binding (authority revision, project and intake digests), so the connect's content check (V2)
    compares the live installation with the same snapshot.
- **Why it closes the split brain:** a connect that passed its barrier and stalled cannot record after a recovery
  aborted its plan (`plan-aborted`), and a recovery cannot abort a plan that already recorded (`plan-connected`).
  Both decisions run under the maintenance advisory lock, so whichever commits first wins. The cluster marker the
  connect writes (S7c) is advisory only.
- **Migrator operations:** `register-connect-plan`, `abort-connect-plan`, `inspect-connect-plan`,
  `connect-repository`, `policy-revision` and `binding-digests` (docs/operations/merge-controller.md). `connect-repository` derives
  every digest itself from the frozen and unfrozen policies and the intake configuration, and refuses a pair that
  is not one policy frozen and unfrozen (generic JSON objects, every key but `freeze` equal). `policy-revision`
  returns Go's `Policy.Revision()` (which covers `freeze`), and `binding-digests` also Go's
  `intake.Config.Digest()` of an intake configuration, so the installer never re-implements either.
- **Configuration upgrades** may apply 0101 to a source missing it (`store.ConnectPlanMigrations`, with its
  reviewed argument in `upgrade_fence.go`).
- Tests: `internal/store/repository_connect_plans_test.go` (lifecycle, every refusal with its admitted twin, the
  abort/record race in both orders and concurrently, the table guards) and
  `components/migrator/cmd/repository_connect_test.go`.

### 6.11 Repository connect: the installer command (#1757 S7c)

`./install.sh repository connect --config LOCAL.json` (and `./install.sh openshift repository connect --config
FILE`, the same base and installer session) serves a repository again from an unbound installation
(`tools/install_repository_connect.py`).

- **Forms:** `--to OWNER/NAME --project-manifest FILE` (another repository: allowlisted with this reviewed
  manifest, or a built-in evaluation repository the database records served before) or `--restore` (the
  parked repository, byte for byte), each with `--plan` (read-only; prints the plan and its `--confirm` token)
  or `--confirm TOKEN [--resume]`. Recovery: `--abandon`, `--rollback`, `--recover`, `--clear-marker`, each with
  `--confirm`; `--rollback-candidates` is read-only. Publication and merge need `-- --github-auth gh-cli`, as
  for a rotation.
- **Plan (read-only):** refused on konflux, with a build bundle and outside the verification profile. The
  installation must be unbound on every layer (local served record, the authority ConfigMap's
  `binding-state`, the database's newest connected-or-unbound row, `unbound` on the parked repository), and the
  parked binding must equal that row by content: Go's revision of the live frozen policy, the intake digest
  (`binding-digests`) and the project digest. `--to` the parked repository is refused (`parked-repository`:
  use `--restore`); `--to` the home is refused while its home binding is recorded (`home-binding-recorded`:
  restore first, then `repository rotate --restore`). A marker on the cluster refuses (`connect-in-progress`).
  Then the allowlist, delivery grant, credentials' account, source reader and the render pin.
- **Attempt:** the plan names an `attempt`, the first from 0 whose token the database does not hold closed
  (aborted or connected), and its digest covers it. The plan's inputs can repeat after a closed attempt (an
  `--abandon` at mark, a `--clear-marker`, or a later disconnect parking the same binding), and the store never
  registers a digest again, so the same inputs then plan the next attempt. Nothing registers between `--plan`
  and `--confirm`, so both compute the same one; a closed token is never replayed. The plan pins the live Helm
  revision, which every upgrade advances, so a connect then disconnect repeats the inputs only after the release
  history restarts. Known limit (pre-existing): the token is the digest of the plan alone, so byte-identical
  plans computed on two machines share one token, and the store, the marker and the barriers cannot tell the
  two runs apart (the rotation lock is per machine); a per-invocation nonce in the plan would give each run its
  own token (possible future hardening).
- **Home binding:** only a rotation's record selects the home binding (`record_kind`); a disconnect's or a
  connect's record never does, and an unknown operation refuses. A disconnect writes its snapshot to
  `BINDINGS/disconnects/<repository>.<plan16>.json`, never over `BINDINGS/<home>.json`.
- **Render pin (design v4 2.5, v5 N-a/N-b):** the live release runs the checkout's image lock; a recorded
  `installer.chartTreeSHA` (written by every install since S7c over the chart directory and the committed value
  files) equals the checkout's; `helm template` of the live values equals `helm get manifest` once normalized
  (documents sorted, `# Source:` comments dropped, the migrator Job's revision-named name set to the live
  revision: nothing else); `--to`: the chart tree equals the lock commit's and is clean in the checkout;
  `--restore`: the revision before the trailing unbound revisions renders equal too (Helm history is kept to
  `--history-max 50`; a pruned one is `runtime-unverifiable`). The database's applied migrations must be the
  release migrator's whole catalog (`describe-migrations`, `inspect-upgrade-migrations`). Differences are
  `runtime-differs` (the first 20 named), missing evidence `runtime-unverifiable`.
- **Phases:** validate, snapshot (the unbound values and parked documents, locally under
  `BINDINGS/connects/`), mark (`register-connect-plan`, then the create-only marker
  `ai-sdlc.io/connect-plan`, `connect-target`, `connect-heartbeat` at the resourceVersion just read; a
  background heartbeat refreshes it every 60 s), credentials (`--to` re-scopes them from the parked repository
  to the target; `--restore` verifies them), identities and upgrade (the installer under `--rotation-intent`: the
  policy stays frozen, intake paused, and the installer runs the barrier before any apply and before the Helm
  upgrade), record (`connect-repository` with the reviewed manifest digest; forward only from here), verify
  (unfreeze and roll out, resume intake, then remove `binding-state` and the marker last, confirmed). Verify
  saves its step after each; a crash after the removal and before its save resumes (the layer check admits the
  removed annotations at step 2 only on that crash's exact signature, `binding-state` and the marker both
  absent, and only when the token is connected with the intent's connection id and that row is the newest
  served one) and redoes the idempotent removal. A `binding-state=unbound` with the marker absent at step 2 (a
  concurrent disconnect after the removal) is not admitted: the resume refuses `layers-disagree` and leaves it.
- **Barriers (V1):** before mark's marker, credentials, identities, upgrade and record, the token is read again
  (`inspect-connect-plan`): it must be this plan's, active (record also admits connected: a retry) with its
  unbound row still the newest, the marker this plan's and the pin unchanged. Every resume also checks each
  layer against the phase (`EXPECTATIONS`).
- **Recovery:**
  - `--abandon`: an intent stopped at validate, snapshot or mark (its token aborted, its marker removed), or one
    whose token a recovery aborted once the runtime is verified parked by content (V2).
  - `--rollback`: an intent past mark whose token is not connected: the snapshot's values applied (the same
    pinned chart), scaled down, the credentials re-scoped to the parked repository, the token aborted, the marker
    removed (`binding-state` stays).
  - `--recover --confirm D` (intent lost): token D connected and its row the newest, by `repository-connect`
    with D's reason; the allowlist, delivery grant, credentials, render pin and the live policy's Go revision are
    checked, then verify's steps run. The recovery archives the connect as a finished one
    (`HISTORY/<digest>.json`, phase done, the allowlist head entry at recovery time, which may be newer than
    the entry the lost plan was validated against), so delivery after it reads it as after a
    connect that finished: the grant is kept only for a non-home target whose entry grants delivery for the live
    policy's environment while the release delivers, and the installed manifest is recorded under its digest
    for the delivery collision history.
  - `--clear-marker --confirm D` (intent lost, token active or aborted, the database still unbound on its
    source): the marker and the ConfigMap's resourceVersion must stay unchanged for 600 s on this machine's
    monotonic clock (`connect-live` otherwise), then V2: Go's policy revision, the intake digest and the project
    digest equal the row's, the images are the checkout lock's, the migrations the catalog, and the runtime is
    scaled down and frozen, else `runtime-not-parked` (the marker stays). Then the credentials go back to the
    parked repository, the token is aborted and the marker removed.
  - **The clear-marker window:** `--clear-marker` checks the content (V2), re-scopes the credentials, then aborts
    the token. A connect still alive in that gap is bounded three ways:
    - the 600 s heartbeat watch before V2 (a heartbeat refuses `connect-live`);
    - the frozen runtime with intake paused, so no intake or delivery effect;
    - `plan-aborted`, at its next barrier and at `connect-repository`, once the token is aborted.

    A live connect can therefore lose its credentials to the parked repository mid-run. It cannot record a
    connection once the token is aborted. A connect suspended past mark (no heartbeat, so the watch and V2
    pass) that resumes before the abort can still record (its record barrier admits the active token). Then
    the abort finds the token connected, `--clear-marker` refuses and leaves the marker, and the connect
    finishes forward with `--recover --confirm D`. For `--to` the credentials were already moved back to the
    parked repository, so `--recover` refuses until they are scoped to the target again.
  - **The S7b residual (manual):** an intent lost after the installer upgraded the runtime, with the token still
    active, cannot be cleared (V2 refuses: the runtime is bound). List the revisions that bind to the parked
    row with `--rollback-candidates`, `helm rollback ai-sdlc <revision> -n ai-sdlc-runtime` to one that binds,
    wait for the scale-down, then `--clear-marker --confirm D`.
- **Layer agreement:** inside `repository connect` it is implemented. Every pass checks each layer (local served
  record, the authority ConfigMap's annotations, the database) against the phase's expectation (`EXPECTATIONS`)
  and refuses `layers-disagree`. The same check for the other commands (plain install, `openshift up`,
  `repository rotate`, `repository disconnect`) is deferred to #1790.
- **Entry points to "bound" from unbound** (the PR's adversarial checklist, #1782 and #1801):
  - `--recover` is one. It binds only a connect the database already recorded (token D connected, its row the
    newest, by `repository-connect` with D's reason). Before verify's steps run, it re-checks the allowlist,
    the delivery grant, the credentials, the render pin and the live policy's Go revision, so it never makes
    a binding the store did not commit.
  - E9 (`openshift down`, then `up`) adds no path. `down` is allowed while unbound, and `up` meets the same
    unbound gate as any installer run. After a full uninstall, the binding goes with the cluster: a fresh
    install is a new installation, not a connect.
- **Allowlist interplay:** `repository allowlist --remove` refuses a repository a running or interrupted connect
  targets.
- Tests: `tools/test_install_repository_connect.py` (on the rotation tests' stubbed tools).

### 6.12 Repository home: the database home chain (#1757 S8a)

S8 (design v1 to v1.3 on #1757) moves the installation's home repository from the operator's local state
(`repository-home.json`) into the database and adds `repository set-home`. S8a is its database half; the
installer commands are S8b.

- **Chain (migration 0105, `repository_home_revisions`):** append-only and hash-chained, as the allowlist (0098).
  Epoch 1 is the genesis; each later epoch is a `set-home`. A revision names the repository, its kind, the
  set-home plan it completes (none for the genesis), the digest of the configuration's home-only options
  (audit only), the connection row that shows the repository served (none only for a genesis before any
  connection record), the previous revision's digest (64 zeros for the genesis), the actor (`gh:` login) and a
  reason. Its digest is SHA-256 over `ai-sdlc.repository-home/v1` and every column but the time, one value per
  line; a named CHECK (`repository_home_revisions_digest`) recomputes it. Rows are immutable (update, delete and
  TRUNCATE refused for every role) and an insert must extend the head. Every read verifies the whole chain; a
  broken chain refuses every operation and is never read as no chain.
- **Token (`repository_home_plans`):** one row per set-home plan: its digest, the source home (the head's
  repository), the target, the head digest it starts from, the target's connected row, its state (`active`,
  `aborted`, `done`) and, once done, the epoch it recorded. At most one plan is active; a plan moves once, to
  `aborted` or to `done` naming its own revision; delete and TRUNCATE are refused.
- **Exclusion with connect plans (C6):** neither a set-home plan nor a home revision is admitted while a connect
  plan is active, and no connect plan registers while a set-home plan is active (`home-plan-active`), in the
  store and in the triggers both.
- **Writers (store):**
  - `RecordHomeGenesis` (`repository home --init`, and the first S8b command on an installation without a
    chain): needs an empty chain and no active connect plan. G1: no connection record at all and no connection
    id. G2: the connection id is the newest connected-or-unbound row, `connected` and naming the repository
    (case-insensitively). Otherwise `home-unverified`. A built-in evaluation repository is refused
    (`evaluation-home`). Idempotent for the same request; any other genesis is `chain-exists`, for good: the
    genesis is permanent, and only a set-home moves the home.
  - `RegisterHomePlan` (set-home's mark phase): refuses, in order, `no-chain`, `already-home` (the target is the
    head), `evaluation-home` (a built-in evaluation repository is never the home), `connect-plan-active`,
    `other-active`, `not-served` (the newest connected-or-unbound row must be `connected` to the target).
    A resume of the same plan is idempotent; an aborted or done plan never registers again.
  - `AbortHomePlan` (rollback, abandon, clear-marker): moves the active plan to `aborted`, also when the head
    moved since (it can never record); a done plan is refused.
  - `SetRepositoryHome` (set-home's record phase): in one transaction under the maintenance lock, requires the
    plan active, the head still the plan's (`home-changed`), the newest connected row still the plan's
    (`not-served`), an allowlist head entry pinning the target's manifest (`not-allowed`, or `revoked` when a
    revision of the chain once listed it), and no work in flight for the departing home (`home-work`, the
    quiescence classes of `repositoryQuiescence`). It appends the revision and moves the plan to `done`. A retry
    of a done plan with the same options returns its revision.
  - `InspectRepositoryHome` reads `chain` (`none` or `present`), the verified head, a plan, the active plan,
    whether a connect plan is active and the newest served row, in one read-only snapshot.
- **Evaluation class:** once a chain exists, `ConnectRepository` admits a built-in evaluation repository only of
  the head's owner (§6.10), so a set-home moves the class to the new owner at once; a broken chain admits none.
- **Migrator operations:** `inspect-repository-home`, `record-home-genesis`, `register-home-plan`,
  `abort-home-plan` and `set-repository-home` (docs/operations/merge-controller.md). Only a migrator that knows
  0105 answers `chain: none`; an older one refuses the operation, and the installer never reads a refusal as
  `none` (C3).
- **Configuration upgrades** may apply 0105 to a source missing it (`store.HomeMigrations`, with its reviewed
  argument in `upgrade_fence.go`).
- Tests: `internal/store/repository_home_test.go` (genesis G1/G2, the lifecycle, every refusal with its admitted
  twin, the exclusion both ways, the evaluation owner, a broken chain, the table guards) and
  `components/migrator/cmd/repository_home_test.go`.

### 6.13 Repository home: `repository home --init` and `repository set-home` (#1757 S8b)

S8b is the installer half of S8 (design v1 to v1.3 on #1757): the home reader and its local cache, the genesis
command, the set-home operation, its markers and holds. The database half (migration 0105, the store and the
five migrator operations) is S8a (§6.12).

**The home reader.** Once a chain exists, the database head decides the home; the configuration file is only a
cross-check and never moves it. The local file `repository-home.json` becomes a cache
(`ai-sdlc.repository-home/v2`: repository, epoch, head digest), compared case-insensitively. A cache that names
another repository or digest refuses `home-cache-disagrees`; a cache ahead of the head (a database restored from
a backup) refuses `home-rolled-back`. A v1 file is accepted only as the genesis cross-check. "No chain" is read
only from a migrator that knows 0105: an older migrator, any error, an invalid answer or an unreadable cache
refuses `home-unverified` (C3). Readers write nothing; the validate phases of rotate, connect and disconnect
rebuild a missing cache from the head and write v1 only while no chain exists.

**`./install.sh repository home --config LOCAL.json --init --reason TEXT (--plan | --confirm TOKEN)`** records
the genesis (epoch 1). G1: no connection record in the database and no local rotation evidence (served record,
bindings, history, abandoned, closed connect or set-home records; C7). G2: the newest connected record names
the live policy repository, as does a local served record when present. A built-in evaluation repository, a
reference installation, an unbound installation, an active connect plan or a set-home marker refuse. A repeat
of the same genesis only rewrites the cache.

**`./install.sh repository set-home --config LOCAL.json [--end-home-work] (--plan | --confirm TOKEN [--resume])`**
makes the repository the installation serves (connected and allowlisted, its reviewed manifest pinned) the new
home. The configuration must already name it. Phases: validate, snapshot, mark (the `ai-sdlc.io/home-plan`,
`home-target` and `home-heartbeat` annotations on the authority ConfigMap, and the plan registered `active`),
end-home-work (only with `--end-home-work`: the old home's work is ended by the disconnect machinery; this is
irreversible), identities and upgrade (the installer run with the policy frozen, intake paused, the external
review policy held back, and the vulnerability intake CronJob suspended), record (`set-repository-home`: the
next epoch, forward only), and verify (unfreeze, restore the external review policy, resume intake, write the
cache, move the old home's binding to `bindings/epoch-<n>/` when a finished rotation recorded it, then remove the marker
last).

While the marker is present, every installer run and live writer except this set-home's own installer run is
refused `home-plan-active` (C4); rotate, disconnect and `allowlist --remove` refuse it at plan, at validate and on
every execute pass, as does a connect plan, and the store excludes connect and set-home plans both ways (N4, C6).
A done intent whose local close was lost is closed on resume even after a later disconnect or connect (its
binding-state annotation or connect marker is admitted then), and so is a verify resumed from its step 4 once the
marker is already removed: that resume requires only the token done at its epoch and the head the local cache
recorded at step 4, so a later connect and set-home from another workstation (the head moved on) cannot strand the intent;
the served record is written only while this
set-home's connection row is still the newest and bound (`servedUntouched` otherwise).

A delivering set-home checks delivery collisions (§6.9, shared namespace) against the home it leaves too: its
recorded binding (when a rotation recorded one) and every earlier home's binding moved to
`bindings/epoch-<n>/`, an unreadable one refused `delivery-collision`, because those homes' production keeps
running. A moved binding of another (recreated) cluster is skipped, as a served record of another cluster is; a
previous home's binding that an archived rotation recorded, missing and not moved aside, is refused.

**An old home's binding no finished rotation recorded (operator path).** A rotation abandoned after its snapshot
leaves the home's binding file in place, and its record goes to the abandoned archive, not the history. Verify
moves only a binding that a finished rotation recorded (`home_binding` verifies it). It leaves any other binding
where it is and names it in the result (`bindingNotMoved`), so the file never reaches `bindings/epoch-<n>/`, where
it would refuse every later delivering rotation; `--recover` reports it the same way. A delivering set-home in that
state refuses `unverified-home-binding` before any effect. The route that works is a set-home without delivery: it
leaves the file in place and reports it. Delivery is then enabled by a later installer run, and keeping it clear of the
old home's production (if any still runs; the file, `repository-bindings/<owner>__<name>.json` in the state directory,
names its modules) is the operator's responsibility. Moving the file out and planning the delivering set-home
again is not a route: when a finished rotation recorded a binding at that path before the abandoned rotation
overwrote it, the plan then refuses `delivery-collision` (the recorded binding of the previous home is missing).

Exits, each writing exactly one terminal record under `repository-set-homes-closed/`:
- `--abandon --confirm TOKEN`: before any runtime change; refused `use-rollback` once the old home's work was
  ended (C1);
- `--rollback --confirm TOKEN`: past mark and not recorded: the snapshot values return, the plan is aborted, and
  every intake object this run created (journaled by UID, labelled `ai-sdlc.io/home-plan=<digest prefix>`) is
  deleted with a UID precondition (C5, I4). The intake Namespace itself is never deleted, even one this run
  created: a Namespace deletion cascades to everything in it, an operator's own Secrets included, and no
  precondition guards its contents. The result and the closed record name it (`namespaceKept`) with the manual
  command, for the operator to run once it holds nothing of theirs;
- `--recover --confirm TOKEN`: a recorded set-home whose intent is lost is finished forward, and its history
  record written when absent. Only while the installation is bound and the database's newest connection record is
  the one the set-home recorded (a later disconnect or connect is refused, nothing changed), with the home-only
  options the head recorded; a finished set-home (marker gone, cache at the head, its history record present, and
  the served record this cluster's, and its own or that of a rotation archived done on this cluster that was planned
  under this home and ends on it,
  such as a rotation away and back; ordered causally, never by the second-resolution `finishedAt`) is reported
  and nothing is written, a recover that writes the history record after such a rotation keeps its served record
  (`servedUntouched`), and one whose local close was lost (or a recover
  stopped before its served record) gets that close without any runtime change;
- `--clear-marker --confirm TOKEN`: a stale marker with no local intent. It watches the heartbeat, requires the
  runtime parked on the token's connection row (policy revision, project digest, intake digest, no external
  review policy, the intake not paused, no delivery without the allowlist grant; N1), deletes only labelled intake objects of the
  rendered kinds (N2, N2a), keeps and reports the namespace as `--rollback` does, aborts the plan and removes
  the marker last (C2). `--rollback-candidates` lists the
  Helm revisions that bind, read-only.

**Vulnerability intake for a non-genesis home (N3 option 1).** The intake Secrets of a home recorded by a
set-home (epoch > 1) carry a scoped name, `<base>-<first 16 hex of sha256(lowercase repository)>`, so the old
home's Secrets are never read for the new one; a genesis home keeps the fixed names. The database's home chain
decides (the local home cache is only its cross-check), so neither a lost cache nor a lost state directory
falls back to the fixed names; the installer applies the intake after the chart, so the database is there to read. A
resumed set-home run keeps the label of the intake objects its earlier interrupted run created and journals
them again. The installer has no Secret
verb in the intake namespace: the operator creates the scoped Secrets the run's output names
(`kubectl -n ai-sdlc-vuln-intake create secret generic <scoped name> ...`, the same keys as the fixed ones), then
unsuspends the CronJob. A set-home refuses while an intake is installed for the old home
(`vulnerability-intake-installed`): remove it first.

## 7. Impact on the in-flight PRs (2026-12-21)

### #1596: model upstream private CA (`feat/model-upstream-private-ca`)

**Verdict: follows the principle. Mergeable, with small changes recommended.**

It is done the right way:
- one chart value (`modelGateway.upstream.caBundle`, rendered as a ConfigMap mounted only into the model
  gateways, with a rollout checksum);
- one installer flag (`--model-upstream-ca-file`), validated before any effect in the shared `install.py`
  path for kind and OpenShift alike;
- the OpenShift config gets a 1:1 path field (`install.modelUpstreamCaFile`, added to `PATH_FIELDS`).

One change reaches every mode.

Before merge (small):
1. State the scope in the docs, and ideally refuse the combination of `--vulnerability-intake` with a
   model triage upstream and a CA file. The intake triage has its own upstream grammar (literal /32 only,
   `vulnerability_intake_install.py:112-126`) and Secret, so it neither honours the CA nor can reach the
   HTTPS DNS endpoint the CA is for. Track the unification as a follow-up (step 12), rather than letting
   users assume coverage.
2. The doctor change is fine but only runs on kind (`install_doctor.py:520-523`). Since #1594's use
   case is OpenShift (local SNO over VPN), say so in `docs/operations/doctor.md`, or point OpenShift
   users to `openshift up status` and the gateway termination message. Follow-up: step 7.
3. Make sure `model_upstream_runtime_upgrade.py:361-385` (the second writer of `modelGateway`) cannot
   silently drop a recorded `caBundle`. Either refuse when the installation records `modelUpstreamCA`,
   or carry it.

Optional:
- add `--ca-file` passthrough to `install.sh model-upstream` presets (`openai-compatible`) so quickstart
  users get it;
- when the option registry (step 2) lands, the new option should be its first entry, so that T2 and T3
  cover it.

### #1595: local Single Node OpenShift (`feat/local-sno`)

**Verdict: architecturally on the right side, because it is pure cluster provisioning, separate from
the ai-sdlc install, and does not fork the installer. A few coherence gaps should be closed before
merge.**

It changes no chart, installer or config, and its output is meant to be consumed by
`./install.sh openshift up`. That matches the target (section 4.4).

Before merge:
1. **A coded hand-off instead of prose.** Have `status` (or `up` on success) emit the `target` fragment
   an `openshift-beta.json` needs: `kubeconfig`, `context`, `storage.storageClass: lvms-vg1`,
   `storage.sharedStorageClass: nfs-rwx`, and a sandbox choice (kata if nested virtualization is
   available, else crun). Alternatively, commit `examples/openshift-local-sno.json`. Otherwise every
   user re-types the storage class names, which the principle says should be shared (`docs/operations/local-sno.md`
   as added by the PR, lines 200-203).
2. **OLM code reuse.** LVMS is subscribed through a second, hand-written Subscription and CSV wait. `openshift up` already has these, with optional `startingCSV` and Manual approval (`openshift_up.py:134-141`, F17). Reuse those helpers, or at least expose the same `startingCSV` and approval options and pin the LVMS CSV in `versions.lock.json`, so that both tools reproduce the same cluster the same way.
3. **State location and privilege.** The kubeconfig is kept at
   `/root/.config/ai-sdlc/local-sno/kubeconfig` (0600, root). `openshift up` normally runs as the
   operator user, which forces `sudo` for the installer or a manual copy. Either write a copy readable
   by the invoking user (`SUDO_USER`), or document `openshift up` under sudo explicitly. Do not leave it
   as a manual step.
4. **Lock format.** `ai-sdlc.local-sno-lock/v1` adds a fifth lock format and verifier (F18). Acceptable
   now. Note it for step 16, or reuse the `install-tools.lock.json` download and verify helper for
   `oc`/`openshift-install`.

Non-blocking:
- Name the provisioner consistently with the future `cluster <kind|sno> up` verbs (for example a later
  `./install.sh cluster sno up` alias).
- The manifests built as Python dicts are fine for provisioning-only objects, but should not grow into
  ai-sdlc runtime objects.

---

## Appendix: key file references

- Installer: `tools/install.py` (dispatch `:984-1052`, options `:1055-1149`, validation `:1151-1440`,
  helm `:1455-1458` and `:2155-2165`).
- OpenShift wrapper: `tools/openshift_up.py` (doc `:1-60`, mappings `:214-285`, `installer_args`
  `:1524-1588`, `up` `:3866`).
- Config: `tools/install_config.py:17-138`, `spec/local-install.schema.json`,
  `spec/openshift-beta.schema.json`.
- Platform rewrites: `tools/openshift_manifests.py`, `tools/tekton_ci_install.py:688-828`,
  `tools/vulnerability_intake_install.py:80-126`.
- Chart: `runtime/k8s/deploy/helm/ai-sdlc-k8s-runtime/{values.yaml:397-414, templates/_helpers.tpl:126-133, templates/openshift.yaml}` (`templates/route.yaml` removed in step 3).
- Legacy Kustomize: `runtime/k8s/deploy/kustomize/**` (removed in step 3).
- Production role: `deploy/ansible/local-evaluation/roles/production/{defaults/main.yml:21,67,137-142, tasks/main.yml:18-63, templates/*.j2, files/*.sh}`.
- Demo stack: `deploy/inventory-remediation/**`, `tools/inventory_remediation_install.py:49-52,964-1000`.
- Cluster targeting: `tools/openshift_install.py:18-35`.
- Doctor and uninstall: `tools/install_doctor.py:520-523`, `tools/install_uninstall.py:1-11`.
