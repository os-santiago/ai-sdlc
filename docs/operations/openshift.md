# OpenShift admission profile (M5, in progress)

This page records what the runtime needs on OpenShift and what has been
validated so far, on a local OpenShift 5.0 cluster (Red Hat OpenShift Local,
CRI-O, OVN-Kubernetes). It is not yet a supported installation path.

## Quick start: one command

For the disposable beta cluster (epic #1141), one reviewed file describes the
whole stack and one command stands it up or tears it down, so the cluster can
be recreated whenever needed. Before reusing the configuration, follow the
[beta cluster rotation checklist](#beta-cluster-rotation).

```bash
cp examples/openshift-beta.json ocp.json   # edit: kubeconfig, context, repository, model endpoint, credential paths
./install.sh openshift up     --config ocp.json --plan   # offline: every step, nothing read or changed
./install.sh openshift up     --config ocp.json          # operators, sandbox, registry check, installer
./install.sh openshift status --config ocp.json          # read-only per layer (modelBridge: probe pods)
./install.sh openshift down   --config ocp.json          # lists, then asks for the cluster name
```

**Log in once.** With an `operatorCredential` block in the file, a cluster
administrator bootstraps a dedicated operator service account once (the
first `up`, or `./install.sh openshift credentials bootstrap --config ocp.json
--admin-user USER --password-stdin`). Every later command authenticates with
its private kubeconfig and renews its bounded token by itself, so an expired
`oc login` token no longer stops `up`, `status` or `down`. This is part of
the install requirements: see
[OpenShift operator credential](openshift-operator-credential.md) for what
to provide, the process, rotation, revocation and troubleshooting. The
example opts in, so **up creates a standing cluster-admin ServiceAccount**
(`ai-sdlc-operator`) whose renewable token lives on the workstation. Remove
the `operatorCredential` block to keep a personal login instead.

**Model endpoint (required).** The candidate and verification profiles
generate code with a model, so `up` refuses a configuration without
`install.modelUpstream` before it changes anything. Point it at your team's
endpoint document, and `install.modelCredentialFile` at its token file:
[Bring your own model endpoint](bring-your-own-model.md). To rotate the
token, run `up --refresh-model-credential`. An endpoint whose certificate
comes from a private (internal) CA also needs `install.modelUpstreamCaFile`
([Private CA](bring-your-own-model.md#private-ca-internal-endpoints)). The remote model bridge and
`modelBridge` below are a development convenience, not the path for teams.

**First issue.** Once `up` reports the console, create the `ai-sdlc:shadow`
label in the repository, file an issue with a **`## Acceptance criteria`
heading and a bullet list** (or another accepted form, listed in the
[issue format](../try-it.md#issue-format)) and add the label as the account
the installation authorized. A heading such as `## Expected`,
`## Requirements` or a bare `## Acceptance` leaves the issue
`needs-clarification`. With
`install.publication`, up turns on
[admission feedback](admission-feedback.md#openshift-beta-and-quickstart-defaults)
(`install.admissionFeedback`, the example sets it), so such an issue gets one
comment, under the publication credential's account, that names the fix. Set
`"admissionFeedback": false` to opt out. An existing file without the field
turns it on at its next up, and a fine-grained publication token then fails
that up at the installer's credential step, after the bootstrap tier
([upgrade impact](admission-feedback.md#openshift-beta-and-quickstart-defaults)).

`down` also takes `--remove-operators` to remove the operators that up
created, `--yes` to skip the typed confirmation, `--plan` to list what it
would delete and stop, and `--forget-state` for a cluster that is already gone.
Helm leaves the chart's namespaces to `down`, which deletes them after the
release (#1262). An installation last upgraded before that change lacks this
in its stored release: its first `down` can stop at a forbidden RoleBinding in
`ai-sdlc-verifiers`. Run `up` once first, or run `down` again.

The example selects `install.images: auto`, the verified signed image lock of
your checkout's commit ([automatic image lock](../installation.md#automatic-image-lock)).
It needs a release tag's commit or a `main` commit whose signed `containers`
run exists, and network access. It includes the console and delivery pins that
`install.flowConsole` and `install.delivery` need; the committed lock alone
lacks them. To use a reviewed lock instead, run
`tools/install_images.py --include-console --include-delivery` and set
`install.images` to the resulting `images.lock.json`. `console-images.json`
and `delivery-images.json` must sit beside it.

**State: unit-tested, with parts verified on the live beta.**
`tools/test_openshift_up_install.py` covers it against a mocked cluster: a
fresh up, an idempotent rerun, an operator timeout, down with and without
`--remove-operators`, status, configuration validation and the offline plan,
the console and production Routes. The derived installer flags, console Route
and storage classes included, are checked against the real
`./install.sh plan --platform openshift` (offline, with the chart render when
the pinned helm is available). On 2026-12-15, two parts ran on a live
OpenShift 4 beta cluster: the console Route and its OAuth flow, partly
([verification state](#verification-state)), and the operator credential's
bootstrap, status and up-as-operator paths
([operator credential](openshift-operator-credential.md)). This page records
no other live verification: treat the OLM channels, Kata on the beta's nodes
and the teardown of the operators as unverified.

Three optional blocks complete the file:

```json
"console": {"route": {
  "group": "ai-sdlc-console",
  "proxyImage": "registry.redhat.io/openshift4/ose-oauth-proxy@sha256:<digest>",
  "oauthCIDRs": ["203.0.113.10/32"]
}},
"production": {"exposure": "route", "appsDomain": "apps.beta.example.net"},
"storage": {"storageClass": "gp3-csi", "sharedStorageClass": "ocs-storagecluster-cephfs"}
```

- `console.route` exposes the flow console through its authenticated Route
  ([flow console route](#flow-console-route)) with the installer's
  `--console-route` flags. It requires `install.flowConsole`. The optional
  fields are `cookieSecret`, `host`, `apiServerCIDRs` and
  `cookieExpireHours`, plus up's own `prepare` and `members`, which never
  reach the installer. up's administrator tier creates the cookie Secret and
  the group once when they are absent, and refuses in its preflight, before
  any change, when it cannot
  ([what up prepares](#what-up-prepares)). Each chart value is checked
  against the chart's schema. `oauthCIDRs` must hold
  the addresses the OAuth host resolves to **inside** the cluster, which can
  differ from what your workstation resolves. up checks them and warns
  ([OAuth host addresses](#oauth-host-addresses)).
- `production` selects how the production role exposes each module
  ([production routes](#production-routes)): `exposure` is `route` (the
  example) or `nodeport`, and `appsDomain` (route only) sets the hosts. With
  `bootstrap`, up seeds the runtime base image before the installer, installs
  the project manifest variant that names it on the same run, and runs that
  role on OpenShift after the installer: one up, no second up and no down
  ([production bootstrap](#production-bootstrap)). Otherwise the
  installer does not run that role, so up prints its variables
  (`ai_sdlc_production_exposure`, `ai_sdlc_production_apps_domain`,
  `ai_sdlc_production_namespace`) for `production.yml`. With `route` and
  `install.flowConsole`, but without `install.productionUrl`, up passes the
  console's `--production-url` from the production Route that a router
  admitted, if that Route has the role's shape
  ([flow console route](#flow-console-route)). With several module Routes
  it requires `linkModule` and otherwise links nothing. On the first up,
  before the role has run, no Route exists yet. With `bootstrap`,
  `appsDomain` and a deterministic module the role deploys (`linkModule`,
  or the project manifest's only delivery module, when it is one of
  `ai_sdlc_production_modules`), up predicts the link instead
  ([production link on the first up](#production-link-on-the-first-up)), so
  the first up links production. Otherwise up reports that and links
  nothing, so rerun up after the role.
- `storage` passes `--storage-class` and `--shared-storage-class`
  ([storage.md](storage.md)). Set them at the first install: claims cannot
  change class.

By default up installs in two tiers: the operators, the sandbox runtime,
the Group below and a dedicated `ai-sdlc-installer` service account as the
configured administrator, then the installer, Helm and the production role
with a short-lived token of that service account, minted per run and kept
in a private temporary kubeconfig
([installer service account](#installer-service-account)).
`installerIdentity.mode: kubeconfig` runs everything with the configured
kubeconfig instead. With `operatorCredential`, the administrator tier runs as
the [operator credential](openshift-operator-credential.md) instead of a
personal login.

With `install.tektonCI`, up also creates the administrator Group the CI
admission policies exempt (`admins.group`, default `ai-sdlc-admins`) and
puts the installing user and any `admins.users` in it. Every member is a CI
administrator. A Group that up did not create needs `admins.adoptExisting`.
`down` removes the Group when up created it
([administrator group](#administrator-group)).

When the model upstream is the [remote model bridge](remote-model-bridge.md)
running on the installer host itself, the optional `modelBridge` block
(`{"mode": "local-caddy"}`; off when absent) keeps Caddy's `CLUSTER_EGRESS`
allowlist matched to the cluster. Before the installer, up measures each
schedulable node's public egress with one short-lived pod per node, in a
temporary namespace it creates and deletes as the configured administrator.
It then admits those addresses, plus the installer host while it installs,
and by default keeps the entries it did not add (another cluster's, an
operator's). It rewrites the environment file under a lock only when it
changed, restarts Caddy, and checks from every node that `/v1/models`
answers 401 and not 403. After a successful install it removes the host
address again, best effort: a failure there is a warning, not a failed up.
`status` reports `model-bridge-egress-drift` when node addresses changed,
for example after a cluster restart, and
`./install.sh openshift bridge-sync --config FILE` corrects it by running
only that step (an optional timer can run it every 15 minutes,
[bridge-sync](remote-model-bridge.md#keep-it-matched-bridge-sync)). This needs root on the installer host
and a cluster without an `EgressIP`. Where an `EgressIP` is available, it
remains the stable choice
([automated allowlist](remote-model-bridge.md#automated-installsh-openshift-up-with-modelbridge)).

The installer options of the documented demo (the kind evaluation's
repository manager, dependency overlay and cache, generator tools and
repairs) are typed `install` fields. Each maps to one installer flag, and
each is omitted from the installer's argv when absent:

```json
"install": {
  "profile": "verification", "tektonCI": true, "projectManifest": "manifest.json",
  "independentReview": true, "publication": true, "merge": true, "githubAuth": "gh-cli",
  "reviewRepair": true, "modelUpstream": "upstream.json", "modelCredentialFile": "model-token.txt",
  "repositoryManager": {"mode": "nexus", "acceptTerms": true},
  "dependencyProxy": "maven",
  "dependencyOverlay": true,
  "dependencyCacheAuto": true,
  "generationSeconds": 1800, "generationSteps": 64, "generationAnswerTokens": 8192,
  "generationToolCalls": 4, "generationToolSeconds": 600,
  "externalReviewRepair": {"actors": ["coderabbitai"]},
  "reviewVerdictReask": true,
  "verificationRepair": true,
  "repairBudget": "per-kind",
  "verificationDependencyMaintenance": true
}
```

- `repositoryManager` passes `--repository-manager nexus` and
  `--repository-manager-accept-terms` ([repository-manager.md](repository-manager.md)).
  `acceptTerms` must be `true`. It accepts the Sonatype Nexus Repository
  Community Edition EULA and its mandatory usage telemetry on your behalf,
  and the plan repeats that. The optional `egressCIDRs` passes
  `--repository-manager-egress-cidr` (public networks only).
- `repositoryManager` with `"mode": "external"` uses an existing Nexus or
  Artifactory Maven group instead of the in-cluster manager:
  `{"mode": "external", "url": "https://nexus.example.com/repository/maven-public/",
  "credentialFile": "nexus-credential.txt", "egressCIDRs": ["10.20.0.0/24"]}`.
  `url` passes `--repository-manager-url` (an `https://` URL ending in `/`,
  without credentials, query or fragment). The optional `credentialFile`
  passes `--repository-manager-credential-file` to `local` only, never to
  the offline plan. It names a file with one `username:password` line,
  relative to this file, that the installer stores in the installer-owned
  Secret `ai-sdlc-repository-manager-credential`. `egressCIDRs` passes
  `--repository-manager-egress-cidr` with the manager's networks; private
  networks are allowed here. It is required with `credentialFile` and with
  `dependencyCacheAuto`. `acceptTerms` applies to `nexus` only. The
  dependency overlay does not take the credential yet, so `dependencyOverlay`
  with `credentialFile` is refused, as the installer refuses it
  ([repository-manager.md](repository-manager.md)).
- `dependencyProxy` (`maven`, `npm` or `maven,npm`), `dependencyOverlay` and
  `dependencyCacheAuto` pass the flags of the same names
  ([dependency-cache.md](dependency-cache.md)). The overlay and the automated
  cache require the verification profile, `tektonCI`, `projectManifest` and
  `repositoryManager`; the installer's plan then checks the manifest's
  `verification.dependencies` (and `overlayPath`) and `tekton.modules`.
- With `dependencyCacheAuto`, up also **warms the dependency cache** (#1184).
  After the install, the installer requests the first fill of the base cache
  for the manifest's base-branch head and waits for its seal, so the first
  issue finds a sealed cache. Without this, the first verification requests
  the fill itself, and the fill can take longer than that verification waits
  (`dependencies-unavailable`). `dependencyCacheWarm` configures it:
  `{"enabled": true, "seconds": 1800, "required": false, "ciSeconds": 3600}` are the defaults.
  `seconds` (60-3600) passes `--dependency-cache-warm-seconds`, and
  `required: true` passes `--dependency-cache-warm-required`. With
  `enabled: false`, nothing is passed and the first verification requests
  the fill. A fill that takes longer than `seconds` keeps running, and up
  still succeeds. The installer's report (`dependencyCacheWarm`) names the
  PipelineRun and says that warming continues in background, unless
  `required` is set, in which case up fails. Then, with its own wait
  (`ciSeconds`, 0-3600, default 3600, `--dependency-cache-warm-ci-seconds`),
  it fills the repository's Tekton CI cache at that revision with the
  reviewed `maven-dependencies` runs. Generator `build_test` tool runs read
  that cache offline (#1192). When the wait ends, it requests the runs that
  remain without waiting for them. If the report's `ciCache.state` is not
  `filled`, rerun up. See
  [dependency-cache.md](dependency-cache.md#warm-at-install).
- `generationToolCalls` (1-8) and `generationToolSeconds` (120-900) pass the
  generator tool budget ([candidate-runtime.md](candidate-runtime.md#generator-tools)).
  They require `tektonCI` and a manifest with `tekton.tools`. With
  `runtimeClass: kata`, an omitted `generationToolSeconds` defaults to 600
  (lowered to what `generationSeconds` leaves after one model call window,
  never below 300) instead of 300 (#1194). A Maven `build_test` with
  database sidecars inside a Kata VM over CephFS caches takes about 4-5
  minutes, and a shorter window cancels every run, which the generator then
  sees as `timeout` results. With a model upstream whose `callSeconds` is
  600 the default stays at 300 unless `generationSeconds` is at least 1200,
  so set `generationToolSeconds` explicitly on Kata (the beta uses 600, as
  above). An explicit value always wins. The default applies only to a first
  installation: a later `up` without `generationToolSeconds` keeps the
  recorded window, and changing it requires a reinstallation, like every
  other budget field.
- `externalReviewRepair` passes `--external-review-repair` with one
  `--external-review-actor` per entry of `actors` (1-8), and
  `resolveNotApplicable: true` passes
  `--external-review-resolve-not-applicable`
  ([external-review-repair.md](external-review-repair.md)). It requires
  `publication`, `merge` and `independentReview`.
- `ciFailureRepair: true` passes `--ci-failure-repair`
  ([ci-failure-repair.md](ci-failure-repair.md)). It requires `publication`,
  `merge` and `independentReview`.
- `verificationDependencyMaintenance` requires the verification profile and
  `independentReview`.
- `repairBudget` (`per-kind` or `shared`) passes `--repair-budget` and
  requires `verificationRepair`
  ([repair budgets](verification-repair.md#repair-budgets)). `per-kind`
  allows one verification repair and one review repair per issue (at most
  three attempts), `shared` one repair of either kind. Absent, a first
  installation gets `per-kind` and a later `up` keeps the recorded budget,
  so an existing installation's generation profile and digest never change
  silently. To switch an existing installation, add the field and run `up`
  again: no `openshift down` or reinstallation is needed. The switch is not
  retroactive: a repair that work already in flight still needs is not
  derived after it (the work stops safely, `stale`), so switch when no work
  is in flight.
- Sizes, waits, quotas and pins keep the installer's defaults when absent.
  Each requires the feature it refines, and its range is checked before
  anything runs:
  - `dependencyOverlaySize` (`1Gi`-`999Gi`, default `2Gi`) and
    `dependencyOverlayWait` (60-1800 seconds, default 1200) require
    `dependencyOverlay`. They pass `--dependency-overlay-size` and
    `--dependency-overlay-wait`.
  - `dependencyCacheAutoSize` (default `8Gi`) and `dependencyCacheAutoWait`
    (60-3600, default 1200) require `dependencyCacheAuto`. They pass
    `--dependency-cache-auto-size` and `--dependency-cache-auto-wait`.
  - `tektonCICandidatePods` and `tektonCIFetchPods` (1-32, default 1) pass
    the Tekton CI pod quotas `--tekton-ci-candidate-pods` and
    `--tekton-ci-fetch-pods`.
  - `tektonCIRepositories` lists the repositories (lowercase `owner/name`,
    1-32, the installer's grammar) that get their own Tekton CI Maven cache (`--tekton-ci-repository`, default:
    `repository`). With `generationToolCalls` it must include `repository`.
  - `tektonCIPipelinesOperatorUser` passes
    `--tekton-ci-pipelines-operator-user` for an OpenShift Pipelines operator
    installed under another service account (default
    `system:serviceaccount:openshift-operators:openshift-pipelines-operator`).
  - The Tekton CI fields require `tektonCI`.
  - `deliveryApprovalTimeoutHours` (1-168, default 24) requires
    `deliveryApproval` and passes `--delivery-approval-timeout-hours`.
  - `deliveryImages` (requires `delivery`) and `consoleImages` (requires
    `flowConsole`) name reviewed image pin files, relative to this file. They
    pass `--delivery-images` and `--console-images`, and by default the pins
    beside the image lock are used.
- The kind evaluation's `--workers` has no field: OpenShift brings its own
  nodes, and the installer refuses `--workers` outside kind.

The file (`spec/openshift-beta.schema.json`) holds no secret. It names the
kubeconfig, the model upstream document, the model credential file, the Codex
authentication file, the repository manager credential file and the project
manifest by path only. Relative paths
resolve against the file's directory. `install.timeout` uses the installer's
grammar, seconds or minutes (`20m`). A kubeconfig that references
certificate, key or token files by relative path is refused: the installer
copies the kubeconfig into its state directory, where those paths would not
resolve. Every structural and cross-field error is refused before anything runs, and up then validates the derived flags with the
installer's own offline `plan` before the first change. Unknown fields are
refused.

`up` runs these steps in order. Each step is idempotent: an object that already
exists is never replaced or adopted, so a rerun creates only what is missing.

1. **OpenShift Pipelines** (with `install.tektonCI`, or with
   `operators.pipelines.install: true` even without Tekton CI). up subscribes
   to nothing if it finds any trace of an existing installation: a
   Subscription of the `openshift-pipelines-operator-rh` package under any
   name in any namespace, TektonConfig `config`, an operator CSV, or a ready
   Tekton. It then waits for that installation instead. Otherwise it creates
   the Subscription in `openshift-operators` (`operators.pipelines.channel`,
   `latest` by default) with `installPlanApproval: Automatic`, or `Manual`
   when opted in (see
   [Operator upgrades](#operator-upgrades-installplan-approval)), and records
   on it that no TektonConfig existed before. It then waits, within
   `timeouts.operatorSeconds` (900 by default), for the CSV to reach
   `Succeeded` (with Manual, approving the Subscription's first InstallPlan
   as described there), for TektonConfig `config` to be `Ready`, and for the Tekton
   CRDs and deployments (`openshift_pipelines_gaps`). A Tekton older than the
   supported minimum is refused, with a hint to change the channel. With
   `operators.pipelines.install: false`, a missing operator is refused instead.

   When TektonConfig `config` does not become `Ready`, the timeout error
   names the failing components: the conditions of TektonConfig `config`
   and TektonAddon `addon` that are not `True`, and up to four
   TektonInstallerSets that are not ready, each with its condition message
   (for example the admission webhook's refusal). Messages are reduced to
   printable characters and cut at 300 characters.

   The #1394 deadlock has a specific shape. TektonConfig is not `Ready`, its
   `pipelineTemplates` addon is on, and a pipelines template
   TektonInstallerSet (`addon-*-pipelinestemplate-*`) has `Ready` `False`
   with a refusal (`enable-api-fields` or `denied the request`), not merely
   "still installing". In that case the error also prints the reviewed
   TektonConfig patch for a cluster administrator, computed from the
   TektonConfig's own addon list
   ([Tekton CI on OpenShift](#tekton-ci-on-openshift)).

   With `install.configureOpenShiftPipelines` and `installerIdentity.mode`
   `serviceaccount`, the administrator has already opted into that patch.
   up therefore resolves exactly that deadlock itself, once, before this
   wait:
   1. It refuses a Tekton older than the supported minimum first.
   2. It applies the patch with the bootstrap tier's function, which is
      refused while the operator's CRDs or deployments are not ready and
      waits for the reconcile. The bootstrap tier then finds nothing left to
      patch.

   up never patches early on a fresh installation whose templates are only
   installing. With `installerIdentity.mode` `kubeconfig`, the installer
   applies the patch after its own preflights (RuntimeClass, node selector,
   registry), so up never patches early there. Apply the printed command,
   then rerun.
2. **Sandbox runtime** (`operators.sandbox.mode`):
   - `kata`: the sandboxed containers Namespace, OperatorGroup, Subscription
     (`operators.sandbox.installPlanApproval`, `Automatic` by default) and a KataConfig. If a Subscription of the `sandboxed-containers-operator`
     package already exists under any name, up creates none of the first three
     and only waits for that installation. A sandboxed containers CSV without
     any Subscription counts as preinstalled: up creates none of the three
     and waits for a CSV in phase `Succeeded`. A preinstalled CSV in phase
     `Failed` while no CSV of the package there has succeeded is refused
     read-only, before the Pipelines step or any other change. The wait
     applies the same rule if that happens while up waits.
     Then up creates the KataConfig with
     a `kataConfigPoolSelector` (`operators.sandbox.poolSelector`, a Kubernetes
     LabelSelector; by default `node-role.kubernetes.io/master` and
     `node-role.kubernetes.io/control-plane` `DoesNotExist`). Without a
     selector the operator labels every worker for RuntimeClass `kata`
     (`node-role.kubernetes.io/kata-oc`), including schedulable control-plane
     nodes that also carry the worker role; those stay in the `master`
     MachineConfigPool, wait in `status.kataNodes.waitingToInstall` forever,
     and kata pods placed there fail with `failed to find runtime handler
     kata`. Before any change, up checks the selector against the nodes: on a
     compact or single-node cluster, where every node is a control-plane
     node, the default would match none, so the KataConfig gets no selector
     (the operator ignores it there and installs on the `master` pool) and
     the report says so; a configured selector that matches no worker is
     refused. up then waits, within `timeouts.kataSeconds` (3600 by default;
     the MachineConfig rollout reboots the nodes), until RuntimeClass `kata`
     exists and every node its `scheduling.nodeSelector` matches is in
     `status.kataNodes.installed`. A finished rollout (no `InProgress`
     condition) that still leaves any node in `waitingToInstall` or
     `failedToInstall` for 120 seconds stops the wait at once, with the
     remedy. This mode requires `install.runtimeClass: kata`.

     The operator's CSV reaches `Succeeded` shortly before its validating
     webhook serves, so a KataConfig create that the API server refuses
     because it cannot call the webhook (`failed calling webhook`) is retried
     for up to 300 seconds; any refusal names the object and shows kubectl's
     error. On single-node OpenShift (one control-plane node, which the
     rollout selects), the rollout reboots the only control-plane node and
     the API server is unreachable for several minutes: up reports the outage
     and keeps waiting through it within `timeouts.kataSeconds`, instead of
     failing on the first unreachable read.

     The OpenShift sandboxed containers 1.13 KataConfig accepts
     `kataConfigPoolSelector` changing after creation (its admission webhook
     checks creation only, and the operator adds or removes the `kata-oc`
     label on the next reconcile). So when a KataConfig up created has
     another selector (for example one created before the pool selector
     existed), up replaces it in place with a JSON patch (a merge patch would
     keep old `matchLabels` keys, which the API then ANDs with the new
     selector) and warns: nodes that join or leave the pool install or remove
     the runtime and reboot one at a time. The selector check and every
     KataConfig refusal below run read-only before up creates any
     Subscription, so a refusal changes nothing. A
     KataConfig up did not create is never changed: when it has nodes in
     `waitingToInstall` or `failedToInstall` and no rollout in progress, up
     refuses before changing anything, and its owner sets
     `spec.kataConfigPoolSelector` to exclude those nodes. A KataConfig up
     created whose selector is already right but still has such nodes is
     refused too (fix `operators.sandbox.poolSelector`, or `./install.sh
     openshift down --config ocp.json --remove-operators` and `up` again).
     `status` reports the KataConfig's `installed`, `waitingToInstall` and
     `failedToInstall` nodes, the nodes a kata pod can land on without the
     runtime (`scheduledWithoutRuntime`) and `problems` (no node with the
     runtime, a RuntimeClass that selects no node, nodes without the runtime
     it can schedule onto, stuck nodes); any problem makes the installation
     not ready.

     Only node labels and the `installed` list decide whether a waiting or
     failed node is stuck (#1184). After an in-place selector change the
     operator removes the `kata-oc` label from the nodes it no longer
     selects, but it can keep them in `waitingToInstall`. A node in that list
     that neither the KataConfig's selector nor the RuntimeClass's
     scheduling label selects any more cannot receive a kata pod. `status`
     lists it under `staleWaiting` and does not count it as a problem, and
     the wait and the refusals in `up` ignore it too. A waiting node that
     keeps the label is still stuck. A KataConfig without a selector selects
     every node, so none of its nodes is stale.
   - `crun`: the evaluation-only RuntimeClass with the `crun` handler, named
     after `install.runtimeClass`. It gives no kernel sandbox, so it requires
     `acknowledgeNoKernelSandbox: true`.
   - `existing` (the default): RuntimeClass `install.runtimeClass` must
     already exist.
3. **Image registry** (with `install.deliveryRegistry.mode: internal`): the
   read-only `internal_preflight`. With `configureImageRegistry: true` (off by
   default), up first sets `spec.disableRedirect: true` when the registry's
   storage redirects blob reads. That patch is cluster-wide, and down does not
   revert it.
4. **The installer**: `./install.sh local --platform openshift` with the flags
   the file derives (profile, runtime class, review, publication, merge,
   `--github-auth`, model and manifest paths, `--tekton-ci`,
   `--configure-openshift-pipelines` (only with `installerIdentity.mode:
   kubeconfig`; with the [installer service account](#installer-service-account)
   the bootstrap tier applies that patch), delivery and delivery registry,
   vulnerability intake, flow console, repository manager, dependency proxy,
   overlay and cache, generator limits and tools, the review and verification
   repairs, storage classes, console Route, timeout, and the derived
   `--production-url`). Its preflights and
   guardrails all apply unchanged.
5. **Summary**: the console's `https://` URL from the Route that a router
   admitted for its current host (the same check as `./install.sh console`).
   If no router has admitted the Route, up names the Route instead. Without a
   Route, up prints `./install.sh console --cluster NAME`. With `production`,
   the summary adds the role's variables, the admitted production Route URLs,
   the console link and the next steps.

Every object that up creates carries the label `ai-sdlc.io/openshift-up=owned`
and the annotations `ai-sdlc.io/cluster-uid` (the cluster's kube-system UID),
`ai-sdlc.io/created-by=openshift-up` and `ai-sdlc.io/openshift-up-cluster`
(the configuration's `cluster` name). `down --remove-operators` matches all
of them, so one configuration never removes what another configuration
created.

Every kubectl request runs with `--request-timeout 30s`, and `helm list` has
a 60-second limit, so each wait stays within its timeout. Only NotFound, or a
resource type that the cluster does not serve yet (an operator's CRD before
its operator is installed), counts as absent. Any other read error, such as
forbidden, unreachable or timed out, stops the command. That way up never
creates a duplicate, and down never mistakes a failed read for a completed
deletion.

One OpenShift cluster holds one installation (the namespaces are fixed). up and
down refuse a configuration in these cases:
- its `cluster` name has kind or Konflux state;
- another local OpenShift record names the same cluster UID under another
  cluster name;
- for up, the cluster already has the `ai-sdlc` release or the
  `ai-sdlc-runtime` namespace but this workstation has no installer record
  for that cluster name.

The release and namespaces therefore belong to the only record of that cluster.

`status` is read-only, including the local state, with one exception: with
`modelBridge`, it creates and deletes a temporary probe namespace and pods
as the configured administrator to measure the node egress
([automated allowlist](remote-model-bridge.md#automated-installsh-openshift-up-with-modelbridge)).
It does not run the
installer's `status`, which rewrites the saved kubeconfig. It reports `ready`
only when the installer record matches, the RuntimeClass exists, every
workload the configuration installs is present with all replicas ready
(PostgreSQL, the components, plus the verifier, console and delivery
controller as configured), and, with Tekton CI, the catalog is ready. A
console Route is reported only when it targets the `ai-sdlc-flow-console`
Service and a router admitted it for its current host (`console.url`). With
`production.exposure: route`, status also lists the admitted production
Routes (`production.routes`) and any that no router has admitted yet.

`down` first checks that the live cluster is the one in the installer's
ownership record (cluster UID and context). If the UID matches but the context
name differs, it names the recorded context: set `context` back to that name.
`--forget-state` is only for a cluster that no longer exists. It then lists what it will delete
and asks you to type the cluster name, unless you pass `--yes`. `--plan` lists
and stops. It deletes:

- the Helm release `ai-sdlc`;
- the namespaces and cluster-scoped objects (admission policies, priority
  classes, RBAC, RuntimeClasses) annotated with this cluster's UID, the
  namespaces Helm kept (`helm.sh/resource-policy: keep`), and
  `ai-sdlc-runtime`. **Deleting `ai-sdlc-runtime` destroys everything in it,
  including the database backup PersistentVolumeClaim that Helm keeps:** the
  installation's backups are lost. The plan and the prompt say so;
- with `--remove-operators` only, what this configuration's up created, in
  this order:
  1. The KataConfig. **This reverts and reboots every worker node of the
     selected pools**, one at a time; the plan and the prompt warn about it,
     and down waits for it within `timeouts.kataSeconds`.
  2. TektonConfig `config`, only when up created the Pipelines Subscription,
     recorded that no TektonConfig existed before, and no other Subscription
     of the package exists. down waits for the original object (its UID) to
     go while the operator still runs, so the operator's finalizer removes
     the Tekton components.
  3. Each owned Subscription, then its CSV. The CSV is kept if another
     Subscription of the same package exists. down records each CSV before it
     deletes the Subscription, so a retry after an interruption still removes
     the CSV. It then waits for the CSV to go, which stops the operator.
  4. After the operator has stopped, down watches TektonConfig `config` for
     60 seconds. A copy that the operator recreated before it stopped is
     deleted. If its finalizer holds it with no operator left, down
     reports it under `leftovers`; remove that finalizer by hand.
  5. The OperatorGroup, the crun RuntimeClass and the operator Namespace.
     The OperatorGroup and the Namespace are kept while another Subscription
     or CSV in that namespace uses them, including a Subscription of the
     sandboxed containers package that up did not create. Those are listed
     under `keptInUse` and never under `deleted.operators`.

  OLM leaves the operators' CRDs, and possibly the `openshift-pipelines`
  namespace, in place;
- finally, the local installer state of that cluster name.

It never deletes:

- the production namespace;
- operators or objects that up did not create;
- the TektonConfig feature-flag patch;
- the registry patch;
- GitHub state.

### Beta cluster rotation

1. Keep the old configuration and installer state until cleanup finishes.
   Run normal `down` before destroying the cluster when possible. If the
   cluster is already gone, use the old file with its original `modelBridge`
   settings on the installer host. Confirm destruction independently first.
2. Preview the local state and the exact bridge networks to remove, then
   confirm the same operation without `--plan`.

   ```bash
   ./install.sh openshift down --config ocp.json --forget-state --plan
   ./install.sh openshift down --config ocp.json --forget-state
   ```

3. Check that cleanup succeeded before reusing the name or addresses.
   Both teardown paths remove the recorded UID from the local Caddy
   allowlist, keep shared and foreign entries and configured
   `additionalCIDRs`, and restart the proxy before forgetting local state.
   If the managed comment is unreadable, both preview and cleanup stop
   before changing the allowlist or forgetting the UID. Restore the complete
   comment from a known-good copy before retrying. The prefix must be intact
   and the JSON must contain the integer `"version": 1`.
   The header's two phrases are reserved in the environment file: any line
   that, ignoring case, spaces and punctuation, contains `ai-sdlc-up managed`
   or `CLUSTER_EGRESS entries (do not edit)` is read as the header. Keep
   them out of your own comments, or cleanup refuses the file.
   After a failed restart, rerun cleanup to finish activation. Without `modelBridge`,
   `--forget-state` only removes local state. A pending CSV record alone
   from an interrupted operators-only teardown can also be forgotten.

During `up`, `model-bridge-stale-owners` lists other owners that cannot be
verified through their saved local contexts or whose UIDs differ. An outage
or missing local record can also cause a warning. Check the UID before using
the suggested command with that owner's file. Cleanup needs the original
installer record and never guesses a UID from a name. If the record is lost,
review the allowlist manually. `up` never prunes another owner.

kubectl and helm always run with the file's kubeconfig and context.
`tools/openshift_up.py` itself never gets a Secret: it lists the Helm release
with `helm list` only. Helm still reads its release-storage Secrets internally
for `list` and `uninstall`; nothing from them is printed. The installer that up
runs handles its own Secrets as before.

### Upgrading with published pull requests

An upgrade that changes the worker or model mailbox image, the review or
execution profile, the verification recipe, the authority or the intake
configuration strands every published pull request of a **running work item**
that still waits for its merge (the issue's current generation, a passed
review, no merge and no terminal merge stop): the merge controller can no
longer merge it, records it stranded and, after a 30-minute settle period,
closes it with a comment; the intake then delivers the issue again as a new
generation (a new model run; see
[stranded publications](merge-controller.md#stranded-publications)). Other open
pull requests on publication branches are out of the merge controller's
reach, and an upgrade changes nothing for them (issue #1674).

With `install.merge` on, `up` over an existing installation, before any
change:

1. lists the open pull requests of `install.repository` on publication
   branches (`ai-sdlc/issue-N-…`) with the operator's `gh` credential,
   read-only;
2. asks the running release manager which of them it would strand. This
   happens only after `up` has proven that the cluster is the one the
   installer state records, and before any change. `up` runs the release
   manager's read-only subcommand
   `/component inspect-stranding-candidates OWNER/REPO` in its container with
   `kubectl exec`, using the credential `up` itself runs with: the operator
   credential when `operatorCredential` is set, otherwise the configured
   administrator kubeconfig. Either must allow `pods/exec` in the runtime
   namespace. The subcommand runs the store's own selection
   (`store.InspectStrandingCandidates`, built from the same SQL as the
   stranding journal) as the release manager's database role, in a read-only
   transaction, and prints only counts and pull request numbers. The
   database credential stays in the pod. `up` reads no Secret, creates no
   object and never echoes the exec's output on failure;
3. splits the list into three groups:
   - **candidates**: publications of running work items. `up` refuses while
     any is open, unless you pass `--accept-stranding`. A publication whose
     merge request is still queued or claimed counts too: if that request
     lapses with nothing sent (the upgrade's own release manager restart
     drops its claim), the merge loop selects the publication again and the
     configuration change strands it;
   - **superseding**: retried publications that the release manager closes
     whatever the upgrade
     ([retried publications](merge-controller.md#retried-publications));
     reported only;
   - **orphaned publications, not affected by this upgrade**: everything else
     (a closed issue, withdrawn work, an older generation of the issue, a
     terminal merge stop). These are reported as a warning and never block.
     See [orphaned publication pull requests](merge-controller.md#orphaned-publication-pull-requests)
     for the cleanup.

```text
Published ai-sdlc pull requests of running work items are still waiting for their merge in OWNER/REPO: #7 (issue #5). ...
or rerun with --accept-stranding to proceed (...). Also: orphaned publications, not affected by this upgrade, are open in OWNER/REPO: #98 (issue #95) ... Nothing was changed
```

Merge or close the candidates first, or acknowledge with
`--accept-stranding`. `up` then proceeds and reports every group in
`strandedPublications` (`candidates`, `superseding`, `orphaned`, `source`)
and as a warning. A rerun that changes neither images nor configuration
strands nothing, but `up` cannot tell that in advance, so it still asks for
the acknowledgement when candidates exist.

**Which pods are executed.** `up` runs the subcommand only in a ready,
running pod that is not terminating and carries the annotation
`ai-sdlc.os-santiago.dev/stranding-inspection: "v1"`. An older release
manager image ignores arguments and would start a second release manager
instead of answering. The annotation comes from the chart, not from the
image: a chart from this release deployed with older release-manager image
digests (an operator override of the image pins) carries the annotation
although the image lacks the subcommand. Do not pin the release-manager
image to a release older than the chart.

The client gives the exec 45 seconds. If it times out, `up` falls back (see
below), but the process in the container may run a little longer: it stops
on its own 20-second deadline (a 10-second bound on its read-only
transaction) and changes nothing.

**Fallback.** If the release manager cannot answer, `up` cannot tell an
orphan from a candidate. This happens when no release manager pod is ready,
when the installed release predates the inspection (no annotation; the first
upgrade from such a release), when the exec is refused or times out, when
the report is malformed, or when `operatorCredential` is configured but not
bootstrapped yet (the refusal then comes before the bootstrap). In that case
`up` treats every open publication pull request as a candidate, as before
#1674. It names the reason in `strandedPublications.fallback`
(`source: fallback`) and in the refusal. Close the orphans by hand, or pass
`--accept-stranding` once. If the GitHub list cannot be read, `up` warns and
proceeds (the installer itself needs the same `gh` credential for merge). A
first install has nothing to strand and is never checked.

### Operator upgrades (InstallPlan approval)

In #1394, OLM upgraded OpenShift Pipelines from 1.24.4 to 1.25.0 on its own.
The 1.25 console pipeline templates use resolver params, which the reviewed
`enable-api-fields: stable` refuses. TektonConfig never became `Ready`, and
every later `up` timed out. The reviewed TektonConfig patch now turns that
addon off ([Tekton CI on OpenShift](#tekton-ci-on-openshift)), which fixes
the main cause whatever the approval mode.

The Subscriptions up creates (OpenShift Pipelines, and sandboxed containers
with `operators.sandbox.mode: kata`) keep `installPlanApproval: Automatic` by
default.

- `operators.pipelines.installPlanApproval` and
  `operators.sandbox.installPlanApproval` (kata only) select `Automatic` (the
  default) or `Manual`.
- `operators.pipelines.startingCSV` and `operators.sandbox.startingCSV`
  (optional) set the Subscription's `spec.startingCSV`, the reviewed CSV
  to install first, such as `openshift-pipelines-operator-rh.v1.24.4`.

**Manual approval is namespace-wide.** OLM generates every InstallPlan of a
namespace as Manual while any Subscription there is Manual. The Pipelines
Subscription lives in `openshift-operators`, the namespace of every globally
installed operator. Manual there means that every other operator in that
namespace, and any added later, also waits for an administrator to approve
its installs and upgrades, including operators ai-sdlc does not own. `plan`
states this under `namespaceWideEffect` when Manual is chosen. `up` prints a
`WARNING` and reports it as `warning` for the Pipelines Subscription, and for
the sandboxed containers Subscription when other Subscriptions share its
namespace.

The recommended protection against unreviewed vendor upgrades on a shared
namespace is:

- a pinned channel (`operators.pipelines.channel`, such as
  `pipelines-1.24`, instead of `latest`);
- `startingCSV`;
- monitoring with `./install.sh openshift status`, which reports
  `installedCSV`, `installPlanApproval`, pending InstallPlans and
  `tektonConfig`.

Choose Manual only with the caveat above, for example on a cluster dedicated
to ai-sdlc.

With Manual:

- **What up approves.** For a Subscription up created (owned, of the
  expected package), with `Manual` approval and no installed CSV yet, up
  approves exactly one InstallPlan: the one that the Subscription's
  `status.installPlanRef` names. It approves it only if the plan's
  `spec.clusterServiceVersionNames` is exactly the expected CSV. The
  expected CSV is `startingCSV` when set, otherwise `status.currentCSV`, the
  channel head that OLM resolved at install time.
  - In a shared namespace, one InstallPlan can also carry other
    Subscriptions' CSVs. up then refuses, approves no InstallPlan, and
    prints the commands to review and approve the plan yourself.
  - The approval is a JSON patch that first tests the plan's CSV list and
    `approved: false`. If OLM has not resolved `currentCSV` yet, up reads
    again on the next poll, within `timeouts.operatorSeconds`. The API server
    reports a failed test only as a generic 422 ("the server rejected our
    request due to an error in our request"), so after any refused approval
    up re-reads the plan. If the re-read finds the plan approved with the
    expected CSV list — the patch landed and only its answer was lost — up
    records the approval as its own. If the plan is gone or carries another
    CSV list, up reads again on the next poll. Otherwise up stops with the
    sanitized error.
- **What up never approves.** Once a CSV is installed, a new InstallPlan is
  an upgrade. up never approves it, and never approves anything for a
  Subscription it did not create. `up` reports a waiting upgrade as
  `upgradePending` (with a notice on standard error). `status` reports it
  under `operators.*.upgradePending` (or `installPending` before the first
  install), with `installPlanApproval` and `startingCSV`.
- **Changing the mode.** An owned Subscription follows an explicitly
  configured `installPlanApproval`, also with `operators.pipelines.install:
  false`. When the configured value differs, up
  changes the Subscription with a merge patch of `spec.installPlanApproval`
  only, which installs and removes nothing, and reports the change. Without
  the key, an existing Subscription keeps its approval. A Subscription up
  did not create is never changed. When up switches an owned Subscription
  from Manual to Automatic before its first install, OLM leaves the first
  InstallPlan it generated as Manual unapproved. So up approves that one
  plan with the same guards (owned, expected package, exactly the expected
  CSV, tested JSON patch). If that run is interrupted before the approval,
  the Subscription is already Automatic and a later up does not approve the
  plan. The same applies when another Subscription of the namespace is
  Manual, so that OLM generates the plan as Manual. In both cases, the
  timeout of `up`'s operator wait names the plan, explains why, and gives
  the approve command. Rerunning with `installPlanApproval: Manual` lets up
  approve exactly the expected CSV.

With Tekton CI, `status` also reports `tektonConfig`: `ready`, the
`pipelineTemplates` addon parameter and, when TektonConfig is not ready, the
failing components and `templatesBlocking`. `tektonConfig` itself does not
change `ready`: a TektonConfig that is not `Ready` blocks the next `up`, not
running PipelineRuns. In the #1394 deadlock, though, `status` (read as the
administrator) finds the
`configuration TektonConfig config addon (pipelineTemplates)` gap. That gap
makes `tektonCI.ready`, and so `ready`, `false`, and reports
`hardenedConfiguration` `false` until the patch is applied.

To review and approve an upgrade under Manual approval:

```bash
oc get subscriptions.operators.coreos.com -A -o wide       # STATE UpgradePending
oc -n openshift-operators get installplans.operators.coreos.com
oc -n openshift-operators get installplan.operators.coreos.com INSTALL_PLAN -o yaml
# Check spec.clusterServiceVersionNames (every CSV the plan installs, possibly
# other operators' too), and read the release notes against the reviewed
# configuration (runtime/k8s/deploy/tekton-ci/configuration.json).
oc -n openshift-operators patch installplan.operators.coreos.com INSTALL_PLAN \
  --type merge -p '{"spec":{"approved":true}}'
```

Then rerun `./install.sh openshift up --config FILE`. While the
Subscription's `status.currentCSV` differs from `installedCSV` and the plan it
refers to is approved, up keeps waiting until `installedCSV` is the new CSV
and that CSV is `Succeeded`, and refuses an InstallPlan in phase `Failed`.
It then waits for TektonConfig `config` to be `Ready`.

## What OpenShift changes

Every ai-sdlc workload runs as the fixed non-root UID and GID 1000, with
`fsGroup: 1000` where it needs a writable volume. OpenShift's default SCC,
`restricted-v2`, rejects these: it assigns a UID and fsGroup from the
namespace's range instead.

The standard `nonroot-v2` SCC accepts them unchanged. Admission then adds
fields that the runtime did not compile. These were measured on a pod admitted
under `nonroot-v2`:

| Added by | Field |
|---|---|
| SCC admission | `openshift.io/scc`, `seccomp.security.alpha.kubernetes.io/pod` and `security.openshift.io/validated-scc-subject-type` annotations |
| SCC admission | `spec.securityContext.seLinuxOptions.level`, the namespace's MCS level (for example `s0:c26,c5`) |
| ServiceAccount admission | one `imagePullSecrets` entry, `default-dockercfg-<5 chars>` |
| Admission, for pods that request memory | a `node.kubernetes.io/memory-pressure` toleration (`Exists`, `NoSchedule`) |
| OVN-Kubernetes and Multus, after scheduling | `k8s.ovn.org/pod-networks` and `k8s.v1.cni.cncf.io/network-status` annotations |

The pod transports compare each pod with its compiled template exactly, so
these additions would stop every execution, verification and review.

OpenShift 4.21 (Kubernetes 1.34) disables the API server's WebSocket stream
translator (feature gate `TranslateStreamCloseWebsocketRequests`), so CRI-O
refuses the WebSocket (`v5.channel.k8s.io`) pod execs the transports open
first. The controller then makes one SPDY (`v4.channel.k8s.io`) attempt for
that exchange, and its API client (one per controller cycle) uses SPDY
directly afterwards, with the same byte limits, deadlines, exit codes and no
retry (issue #1168,
[helper exec protocols](executor-failure-diagnostics.md#helper-exec-protocols)).
`./install.sh local --platform openshift` prints the protocol inferred from
the FeatureGate configuration after its preflight (`{"execProtocol":
{"protocol": "spdy-fallback" | "websocket" | "unknown", ...}}`; a bounded
read, 15 s, and `unknown` when it fails or times out). It is not a probe
exec, is informational and never stops the install.

### Dependency caches and SELinux

The sealed dependency caches (`deps-<key>`, and the candidate overlays
`deps-overlay-<key>`) are filled in `ai-sdlc-ci` and their volumes are then
rebound, read-only, to claims in `ai-sdlc-verifiers`
([dependency-cache.md](dependency-cache.md)). SCC admission gives every pod
its namespace's MCS level (`openshift.io/sa.scc.mcs`; `MustRunAs` in
`pipelines-scc` and `nonroot-v2`). CRI-O labels a read-write volume with the
level of the pod that mounts it, so the fill writes every file as
`container_file_t:s0:<ci categories>`. It never relabels a read-only volume.
Because the namespace allocator gives each namespace different categories, a
verification pod is denied every file of the cache. This happens under runc
and Kata alike, even though the files are world-readable (`0664`, directories
`2775`). Maven then reports
`Non-resolvable import POM: ... (absent)` for the first import it reads from
the tail repository. kind has no SELinux, so the problem never shows there.

Measured on OpenShift 4.21 with CephFS: a `nonroot-v2` pod in
`ai-sdlc-verifiers` (`s0:c30,c0`) got `Permission denied` on `/deps` with
both runtimes. The same pod at the CI level (`s0:c29,c14`) read all 6,964
files, including `io/quarkus/platform/quarkus-bom/3.40.1/quarkus-bom-3.40.1.pom`.

`./install.sh local --platform openshift --profile verification` therefore
gives `ai-sdlc-verifiers` the `openshift.io/sa.scc.mcs` level of `ai-sdlc-ci`.
It does this after the chart and Tekton CI, and before the warm fill, with a
JSON patch that tests the current value first. The report records the change
as `verifierMCS` (`changed`, `level`, `previous`). Pods created afterwards get
the new level, and claims sealed earlier become readable without a refill.
When the levels already match, nothing changes, and without `ai-sdlc-ci`
there is no filled cache to read. With the
[installer service account](#installer-service-account), `./install.sh
openshift up` applies the same alignment in its bootstrap tier, as the
administrator, right after it creates the namespaces (`verifierMCS` in the
prerequisites report). The installer then finds the levels aligned and
changes nothing; its guard policy would deny it the change.

The bootstrap tier also creates `ai-sdlc-ci` and `ai-sdlc-vuln-intake` with
the Pod Security labels of the Namespace the installer later applies
server-side (`enforce`, `enforce-version`, `warn`, `audit`: restricted /
latest), as it already did for production. Created without them, OpenShift's
Pod Security label synchronizer takes `warn` and `audit` first, and the
installer's non-forced server-side apply fails with a field-manager conflict
(#1251). When one of these three namespaces already exists with other Pod
Security values, up sets those keys as the administrator (reported as `pod
security labels aligned`); its other labels stay as they are. Right before
the change up re-reads the namespace; the patch tests its UID and that fresh
`resourceVersion`, so a namespace deleted and recreated meanwhile is not
changed. A namespace labelled `security.openshift.io/scc.podSecurityLabelSync=true`
(forced synchronization, which rewrites `warn` and `audit` over any manager)
is refused with that remedy instead. Production is
not the installation's: there up takes over only `warn` and `audit`, and an
`enforce` level someone set is left alone (the installer's apply then
refuses it with a conflict, as before). With `installerIdentity.mode:
kubeconfig` up prepares no namespaces, so a pre-existing production
namespace without these labels must be labelled by its owner first. The
chart's namespaces set only `enforce`, which the synchronizer never manages.

Other fixes were considered and not chosen, because each needs more privilege:

- an SCC with `seLinuxContext: RunAsAny`, or a fixed level for the
  verifier or the fill pods;
- attaching the sealed claim read-write so that CRI-O relabels it, which
  changes every sealed claim on each mount;
- a relabel pod in `ai-sdlc-verifiers` at seal time.

There is a narrower alternative still to evaluate
([#1202](https://github.com/os-santiago/ai-sdlc/issues/1202)). When the
sealer rebinds a cache to `ai-sdlc-verifiers`, it would set PV
`spec.mountOptions: ["context=\"system_u:object_r:container_ro_file_t:<verifier level>\""]`.
Verification would then see the cache read-only at its own level, and the two
namespaces would keep distinct categories. It depends on CephFS honouring
`context=` (under runc and Kata) and on `mountOptions` being changeable on a
bound PV, neither of which is measured yet.

The trade-off is that pods in the two namespaces share MCS categories. In
`ai-sdlc-ci`, only build-test runs under the sandbox RuntimeClass (Kata). The
checkout, apply, `maven-dependencies` fill and dependency-cache prepare/seal
pods run under runc (`restricted-v2`). They have egress to the repository
manager and run third-party build plugins and tests. For these pods, MCS is
the main barrier after a container escape, not a second one.

**Residual risk, accepted for the beta:** an escaped container in either
namespace can read and write the other namespace's files on the same node.
This covers:

- the fill work claims, which allows cache poisoning before the seal;
- the shared Tekton CI Maven cache;
- build-test workspaces;
- projected ServiceAccount tokens, including the cache and overlay sealers';
- a verification running on the same node, which an escape from CI can
  tamper with.

Before this change, an escape from a verification pod could not reach CI
files, and an escape from CI could not reach verification files.

A cache filled manually into a namespace other than `ai-sdlc-ci`
(`dependency_cache_install.py --namespace`) still carries that namespace's
level.

## The profile

Set `openshift.enabled: true` in the chart values. The installer does so with the
OpenShift platform values overlay, `runtime/k8s/deploy/local/platforms/openshift.yaml`. Then:

- The chart binds the `system:openshift:scc:nonroot-v2` ClusterRole, which
  grants nothing else, to two kinds of subject:
  - the component ServiceAccounts of the release namespace;
  - the `default` ServiceAccount, which workload pods run as without a token,
    in the executors, verifiers, reviewers and browser namespaces when they
    are enabled.
- The runtime configuration sets `AI_SDLC_PLATFORM=openshift`. The pod
  transports then remove only the additions in the table above, and only in
  their exact formats, before the comparison:
  - the SCC annotation must name `nonroot-v2` or `restricted-v2`;
  - the seccomp annotation must be `runtime/default`;
  - the SELinux options may carry only an MCS level;
  - there may be at most one pull secret, and it must be the default
    ServiceAccount's;
  - the network annotations are accepted only once the pod is scheduled;
  - one memory-pressure toleration, in exactly the admitted form, may be added.
- Container image identity: containerd reports the pinned digest in a
  container's `imageID`. CRI-O reports there the platform manifest it resolved
  from a pinned image index, and the exact pinned reference in `image`. Under
  the profile, the transports also accept that CRI-O form: `image` must equal
  the compiled pin exactly, and `imageID` must be a well-formed digest.

  The outer-loop console follows the same rule through its whole chain: the
  rollout observation (`image` equal to the pin, for a candidate and for the
  installed baseline alike, where it replaces `baselineRuntimeDigest`), the
  health check including rollback, and the browser gate, its history and its
  cleanup, which then name the rollout's own CRI-O digest
  (`releasing.ObservedRuntimeDigest`). Off the profile every one of them still
  requires the exact pinned or recorded baseline digest.

  Any other difference still fails closed, including a pod admitted under a
  privileged SCC.
- The catalog PipelineRuns the controllers create in `ai-sdlc-ci` (tool,
  delivery image and dependency refresh, dependency cache fill and overlay
  runs) drop the fixed catalog UID, GID and fsGroup (65532) from their pod
  template and keep only `runAsNonRoot: true` and the `RuntimeDefault`
  seccomp profile. The `restricted-v2` SCC then assigns the UID and the
  fsGroup from the namespace range, so the run's volumes stay writable.
  The catalog's OpenShift rendering (#1145) drops the step-level UIDs as
  well (65532, and 999 for service sidecars); CI checks that none remains
  ([What CI checks](#what-ci-checks)). Do not work around a fixed UID by granting `nonroot-v2` or `anyuid` to
  the `ai-sdlc-ci` service accounts: those SCCs assign no fsGroup, so the run's
  workspaces would not be writable.
- The chart's DNS egress rules target the `dns-default` pods in
  `openshift-dns` on port 5353. Network policy matches the pod port behind the
  Service's port 53, so the Kubernetes rule (`kube-system`, port 53) would block
  every name lookup, including the database.

Without the value, nothing changes on other Kubernetes distributions.

## Sandbox runtime

Executor, reviewer and verification pods use the configured sandbox
RuntimeClass, `ai-sdlc-offline` by default
([per-platform classes](../security/offline-executor-runtime.md#sandbox-runtimeclass-per-platform)).
On kind its handler is gVisor (`runsc`) under containerd, with networking
disabled. On OpenShift, select the installed class with `--runtime-class`, for
example `kata` for OpenShift sandboxed containers.

On CRI-O, the same pinned `runsc` release was registered as a runtime handler
and failed in three ways:

1. **SELinux label:** gVisor rejects the SELinux process label that CRI-O adds.
2. **Namespace paths:** gVisor cannot join the UTS and IPC namespaces that
   CRI-O pins (`/var/run/utsns/...`).
3. **Exit status and output:** with both removed by a wrapper, and with infra
   containers enabled, the sandbox starts and the containers run to
   completion. However, conmon receives neither their output nor their exit
   status ("process is still alive but not a direct child").

gVisor under CRI-O is therefore not a working sandbox on OpenShift today. The
supported sandbox runtime there is OpenShift sandboxed containers (Kata). The
next M5 step is to evaluate it as the sandbox class (`--runtime-class kata`),
together with the namespace's deny-all NetworkPolicy.

OpenShift sandboxed containers 1.13 was tried on OpenShift Local 5.0. The
host has nested virtualization (AMD), and the operator installed. However,
the `KataConfig` failed at the MachineConfig step: the node could not install
the `kata-containers` RHCOS extension (`Packages not found: 9pfs, cloud-init,
gvisor-tap-vsock-gvforwarder, hyperv-daemons`). OpenShift Local's trimmed
RHCOS image does not carry the extensions content. Deleting the `KataConfig`
returned the pool to its previous configuration. Evaluating Kata therefore
needs an OpenShift cluster with the full RHCOS extensions, on bare metal or
with nested virtualization.

For a local compatibility evaluation only, the RuntimeClass can point to the
default `crun` handler. That keeps the SCC, Pod Security admission, the
read-only root filesystem, the dropped capabilities and the deny-all
NetworkPolicy, but removes the gVisor kernel boundary. Do not run untrusted
generations that way outside a disposable cluster.

## Install

The administrator prepares the cluster:

- a default StorageClass, or the class named with `--storage-class`, and
  optionally a ReadWriteMany class for the shared caches
  (`--shared-storage-class`, see [Storage classes](storage.md));
- the sandbox RuntimeClass (see above): its name is passed with
  `--runtime-class NAME`, and defaults to `ai-sdlc-offline`;
- a kubeconfig context allowed to create namespaces, RBAC and workloads.

The installing host still needs Docker or Podman, which generate the
installation's identities locally, and the other local installer
prerequisites.

Then the installer targets that context instead of creating a kind cluster:

```bash
./install.sh local --platform openshift --kubeconfig ~/.kube/config --context admin \
  --cluster my-openshift --repository OWNER/REPO --environment ai-sdlc-production \
  --profile verification --independent-review --publication --merge --review-repair \
  --github-auth gh-cli --codex-auth-file ~/.codex/auth.json \
  --model-upstream upstream.json --project-manifest manifest.json \
  --runtime-class kata
```

On first install the installer records the cluster's UID and the context in
its state directory, and it refuses a different cluster or context for that
`--cluster` name later. Use a `--cluster` name of its own: the installer
refuses a state directory that belongs to a kind or Konflux installation, and
it records nothing for a cluster without the OpenShift security API. Before any change it checks three things: the
OpenShift security API, a default StorageClass, and the selected RuntimeClass
when the profile runs generations. It never installs a node runtime. The
worker and the verifier repeat the RuntimeClass check before they become ready
and before each claim. The installer sets the quota headroom for the class's
pod overhead (Kata declares one) from the class itself, and adds three
ConfigMaps to the executor, verifier and reviewer quotas for the ones the
platform injects into every namespace (`openshift-service-ca.crt`, and OpenShift
Pipelines' `config-service-cabundle` and `config-trusted-cabundle`); without
them a fresh namespace's quota is already full and every verification is
refused (issue #1186). A later reinstall
must repeat `--runtime-class` to keep a non-default class (the installer
refuses to switch back to `ai-sdlc-offline` implicitly). An
[installation configuration](../installation.md) can record the class as
`runtimeClass` instead, so `./install.sh local --config FILE --platform
openshift --kubeconfig ... --context ...` keeps it on every run; the file
leaves out `platform`, which accepts only `kind` and `konflux`, and a
conflicting `--runtime-class` is refused. It renders the chart with the
OpenShift platform values overlay (`runtime/k8s/deploy/local/platforms/openshift.yaml`).

The model endpoint must be reachable from the cluster's pods, either at a
literal private address or over HTTPS on a public DNS name on 443
([two endpoint forms](model-gateway-adapters.md#two-endpoint-forms); a team's
own endpoint: [Bring your own model endpoint](bring-your-own-model.md)). On
OpenShift Local with user-mode networking, pods reach the host's addresses
through the VM's network proxy, and the host sees the connection as coming
from its own address. For a cluster on the internet that should use the
agent-CLI model service on your workstation, see
[Expose the local model service to a remote cluster](remote-model-bridge.md).

## Delivery registry

The delivery station pushes release images to a delivery registry, and
production pulls them from it. One option selects that registry: the chart's
`delivery.registryMode` value, or the installer's `--delivery-registry` flag.
`tools/delivery_registry.py` holds the model.

The installer supports `internal` and `external` through both `plan` and
`local`. On OpenShift both modes are available; on kind only `external`. The
delivery controller reads both (#1147). Before any change, `local` with
`internal` reads the integrated registry's operator configuration, and
refuses object storage whose blob redirects are still on (see the
`disableRedirect` prerequisite below). This has not been run on a cluster
yet: it is covered by unit tests only.

| Mode | Images | Push | Pull | TLS |
|---|---|---|---|---|
| `zot` (default) | `registry.ai-sdlc-delivery.svc.cluster.local:5000/<module>` | the generated `ai-sdlc-registry-push` Secret ([production-delivery.md](production-delivery.md)) | anonymous | plain HTTP, as before |
| `internal` | `image-registry.openshift-image-registry.svc:5000/<delivery namespace>/<module>` | the dedicated `ai-sdlc-delivery-pusher` ServiceAccount in `ai-sdlc-ci`, which the chart creates. RoleBinding `ai-sdlc-delivery-image-builder` grants it `system:image-builder` in the delivery namespace. Only the push and attach steps of the push Task mount its token | RoleBinding `ai-sdlc-delivery-image-puller` grants `system:image-puller` to `system:serviceaccounts:<delivery namespace>` and to the delivery controller | verified against the namespace's `openshift-service-ca.crt` |
| `external` | `<host[:port][/path]>/<module>` | a `kubernetes.io/dockerconfigjson` Secret that the operator creates in `ai-sdlc-ci`, named with `--delivery-registry-push-secret` | the operator's pull configuration in production | verified against the public roots, unless `--delivery-registry-insecure` is given (this requires an explicit port) |

Chart values (with `openshift.enabled: true`). The project manifest's
`delivery.registry` must equal `registry`:

```yaml
delivery:
  enabled: true
  # internal
  registryMode: internal
  registry: image-registry.openshift-image-registry.svc:5000/ai-sdlc-production
---
delivery:
  enabled: true
  # external
  registryMode: external
  registry: registry.example.net/delivery
  registryPushSecret: delivery-push
  registryEgressCIDRs: [203.0.113.0/24]
```

The installer equivalent of the external values is `--delivery-registry
external --delivery-registry-host registry.example.net/delivery
--delivery-registry-push-secret delivery-push --delivery-registry-egress-cidr
203.0.113.0/24`. `plan` and `local` accept it on kind and OpenShift. On
OpenShift they also accept `--delivery-registry internal` (use `local` in
place of `plan` to install):

```bash
./install.sh plan --platform openshift --kubeconfig ~/.kube/config --context admin \
  --repository OWNER/REPO --environment ai-sdlc-production --profile verification \
  --independent-review --publication --merge --project-manifest manifest.json \
  --tekton-ci --runtime-class kata --delivery --delivery-registry internal
```

For `internal`, the chart also creates the pusher's token Secret,
`ai-sdlc-delivery-pusher-token` in `ai-sdlc-ci` (#1207). It renders only the
request: type `kubernetes.io/service-account-token`, annotated with
`kubernetes.io/service-account.name: ai-sdlc-delivery-pusher`, with no data.
The cluster's token controller fills in the token, so nobody handles its
value. A Helm upgrade keeps the filled token (see the
[Secret contract](helm-chart-secret-contract.md#secrets-the-chart-renders)).
Before it starts an image run, the production role checks that the Secret
exists and that its `token` key is present, without reading the value. It
waits up to `ai_sdlc_production_pusher_token_wait_seconds` (60 by default)
for the controller, then refuses with the remedy. A chart that predates this
change does not render the Secret; on such a release, create it with the
same request:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: ai-sdlc-delivery-pusher-token
  namespace: ai-sdlc-ci
  annotations:
    kubernetes.io/service-account.name: ai-sdlc-delivery-pusher
type: kubernetes.io/service-account-token
```

**Upgrading an installation that already has this Secret.** If you created
it by hand before the chart rendered it, the next `helm upgrade` (through
`local` or `openshift up`) refuses to adopt it: Helm reports that the Secret
exists and has invalid ownership metadata. Either delete it first (that
rotates the token, see below), or mark it as the release's own without
touching its data:

```bash
kubectl -n ai-sdlc-ci annotate secret ai-sdlc-delivery-pusher-token \
  meta.helm.sh/release-name=ai-sdlc meta.helm.sh/release-namespace=ai-sdlc-runtime
kubectl -n ai-sdlc-ci label secret ai-sdlc-delivery-pusher-token app.kubernetes.io/managed-by=Helm
```

Only the push step and the attach step, which pushes the image's SBOM as a
referrer ([Delivery SBOM](tekton-ci.md#delivery-sbom)), mount the token. Each
logs its client (crane, oras) in with it on standard input. The docker config
that holds the token after login lives on a memory-backed emptyDir that only
those two steps mount, so the token never reaches the node's disk. The sbom
step between them mounts no credential.

The integrated registry has no referrers API and refuses the referrers
index oras writes, because that index has no platform on its entry. In
this mode the attach step therefore pushes the SBOM referrer alone and
writes the `sha256-<image hex>` index itself, with the image's platform on
the entry. The ImageStream of each module shows that tag next to
`<commit>`. See
[SBOM on the OpenShift integrated registry](tekton-ci.md#sbom-on-the-openshift-integrated-registry).

To rotate the token, delete the Secret and run `helm upgrade` again (the
installer's `local` or `openshift up` does this; on a chart that predates
this change, apply the manifest above instead).
The cluster issues a new token and invalidates the old one, and the next
push mounts the new token. Push runs that are already in progress fail and are
retried by the next delivery. A short-lived TokenRequest token, projected
into the pod, would replace this long-lived Secret. That needs the push
TaskRun to run as the pusher ServiceAccount, rather than as the runner, which
is not the case today.

- **Validation.**
  - The project manifest's `delivery.registry` must equal the selected
    registry. For `internal` and `external`, its `baseImage` must also be an
    image of that registry. The installer and the chart both check this.
  - Both refuse options that belong to another mode.
  - `internal` requires `--platform openshift` (chart: `openshift.enabled`).
  - `external` requires a host, a push Secret name and at least one egress
    network (prefix 1 to 32; the installer also requires canonical form). The
    port must be 1 to 65535. The host must not name the zot or the integrated
    registry in any DNS form, nor `localhost`. A numeric host must be a
    routable IPv4 address.
- **Credentials.**
  - The installer and the chart reference push Secrets by name only. They
    never read or print them. The only one created is the `internal`
    pusher's token Secret, which the chart renders empty and the cluster
    fills; `external` push Secrets are the operator's.
  - The CI runner gets no registry grant in any mode. It runs candidate
    builds and tests, and with such a grant any CI step could overwrite
    production images. For the same reason, Tekton's credential
    initialization stays disabled (`disable-creds-init`).
  - The delivery controller holds no push credential in any mode. It reads
    image facts (tag digest, revision label) from the selected registry
    only, and refuses any other host or repository prefix:
    - `zot`: plain HTTP, anonymous, as before.
    - `internal`: TLS verified only against the runtime namespace's
      `openshift-service-ca.crt` bundle (the chart mounts it as the
      `registry-ca` volume), authenticated with the controller's own
      projected ServiceAccount token, which `ai-sdlc-delivery-image-puller`
      authorizes. The token is read on every inspection, and is sent only
      over TLS and only to the registry host. Plain HTTP, a token realm on
      another host and redirects elsewhere are refused.
      **Prerequisite:** the integrated registry must serve blobs itself.
      With object storage (S3, GCS, Azure), its default
      `spec.disableRedirect: false` makes it answer blob reads with a
      redirect to a presigned storage URL. The controller never follows
      that redirect, and its egress reaches only the registry pods, so every
      delivery would stop as `registry-unavailable`. The controller then
      logs `delivery-registry-redirect-refused` with this hint (never the
      URL). Turn the redirect off once per cluster:

      ```bash
      oc patch configs.imageregistry.operator.openshift.io/cluster --type merge \
        -p '{"spec":{"disableRedirect":true}}'
      ```

      Clusters whose registry uses PVC or other non-object storage need no
      change.
      The registry must also exist: on bare-metal installs its operator
      starts with `managementState: Removed`. The installer's read-only
      preflight refuses that state and the redirect case before any change.
    - `external`: TLS verified against the system roots, anonymous (no
      pull credential). Plain HTTP is never a fallback. Only an explicit
      `registryInsecure` admits plain HTTP or an unverified certificate.
      A registry that serves blobs from a CDN or object storage on other
      hosts redirects the controller's and the push step's blob requests
      there: include those networks in `registryEgressCIDRs`, or the
      reads stop as `registry-unavailable`.
- **What the chart renders.**
  - The image prefix that the deployment admission policy enforces.
  - The admitted `registry-address` parameter, which is the registry host
    for `internal` and `external`.
  - The controller's registry egress.
  - For `internal`, the pusher ServiceAccount and the RoleBindings above.
- **Wired into the Tekton CI install.** For the CI catalog,
  `delivery_registry.catalog()` (with `push_task()` and `network_policy()`)
  builds the mode's `oci-image-append` Task: registry prefix, the pusher
  token or the external Secret mounted only into the push and attach steps,
  and TLS (oras verifies it too; an explicitly insecure external registry
  gets HTTPS without verification, and plain HTTP only when an anonymous
  probe of the image, made before any credential is used, fails with both
  the pinned oras's ordinary error status (1) and exactly its transport
  mismatch for the selected endpoint: an HTTP error, whatever its body says,
  a timeout or signal status even with that text, or a refused connection
  keeps HTTPS). `push_task()` decides credential isolation and the registry
  clients on the rewritten Task, not on its input: only the push and attach
  steps may mount the credential volume and the generated docker config, at
  the reviewed paths (no step template, other step, sidecar, workspace or
  second Secret volume reaches them), and every crane and oras call must be
  one of the reviewed calls, with no flag that turns TLS verification off
  in a verified mode. The generated lines that carry the registry host and
  path are data, never read as a call or a flag, so a registry such as
  `oras.example.org/team` or `registry.example.org/insecure` is accepted. It
  also builds the `ai-sdlc-ci-registry` egress: DNS plus the integrated
  registry pods, or the external networks. The Tekton CI install applies this
  rewrite when it receives an `internal` or `external` selection
  (`tekton_ci_install.delivery_catalog`, unit-tested on both platforms):
  `local` passes the selection to it.
- **Default unchanged.** With `zot`, which is the default or can be given
  explicitly, the installer adds no values, and the chart render and the CI
  catalog are byte-identical to an installation without the option
  (`tools/test_delivery_registry_install.py`).
- **Not supported yet.**
  - External registries signed by a private CA.
  - An `internal` registry that redirects blob reads to object storage
    (the default with S3, GCS or Azure storage): set `disableRedirect`
    as described above.
  - External registries that require a credential to read: the controller
    reads them anonymously, so such a delivery stops as
    `registry-unavailable`.
  - Live runs. The installer supports `internal` and `external`, through
    `plan` and `local`, on OpenShift (`internal` and `external`) and kind
    (`external`). The delivery controller supports both modes (#1147), and
    the Tekton CI install applies `catalog()`. None of this has been run on
    a cluster yet: it is covered by unit tests only.
  - `tools/tekton_ci_run.py maven-image` accepts the zot base image and an
    IPv4 `registry-address`, or, with `--platform openshift
    --delivery-registry internal [--delivery-namespace NS]`, a base image
    under `image-registry.openshift-image-registry.svc:5000/<NS>` and that
    registry's host as `registry-address` (the default). The run then passes
    only with the module's image in that registry. External registries are
    not accepted there yet.

## OLM prerequisites

The installer never installs operators or changes nodes. With `--tekton-ci`,
`./install.sh plan --platform openshift` prints what the administrator
installs beforehand, under `openshiftPrerequisites`. `plan` stays offline and
reads nothing from the cluster:

- `pipelinesOperator`: the OpenShift Pipelines Subscription
  (`openshift-pipelines-operator-rh` in `openshift-operators`, channel
  `latest`, `redhat-operators`) and the exact TektonConfig patch for the
  reviewed feature flags (see below).
- `sandbox.kata`: OpenShift sandboxed containers (Namespace, OperatorGroup,
  Subscription `sandboxed-containers-operator`, channel `stable`, and a
  `KataConfig`). The KataConfig creates RuntimeClass `kata`; select it with
  `--runtime-class kata`. Kata needs nodes that can run it (bare metal or
  nested virtualization).
- `sandbox.crunFallback`: a RuntimeClass with handler `crun`. It is named
  after `--runtime-class` (`ai-sdlc-offline` by default), the class that the
  rendered admission policy admits. With `--runtime-class kata` it is named
  `ai-sdlc-offline` instead, because `kata` belongs to the KataConfig. The
  policy rendered for `kata` does not admit that class, so to use it, plan
  and install again with `--runtime-class ai-sdlc-offline`
  (`runtimeClassOption`). This is for evaluation only: crun gives no kernel
  sandbox, so candidate code shares the node kernel.

The channel and catalog names are the Red Hat defaults and have not been
checked on a cluster yet. Confirm them with `oc get packagemanifest` before
applying.

## Tekton CI on OpenShift

`./install.sh plan|local --platform openshift --tekton-ci` installs the outer
loop's Tekton CI catalog ([tekton-ci.md](tekton-ci.md)) into the Tekton that
the OpenShift Pipelines operator provides (epic #1141, items O9 and O10).
`--vulnerability-intake` adds the vulnerability intake. The kind path is
unchanged, byte for byte: the kind plan output and the manifests the kind
install applies were compared against the previous revision, and
`KindApplyUnchangedTests` and `test_kind_plan_gains_no_openshift_output`
cover them.

```bash
./install.sh local --platform openshift --kubeconfig ~/.kube/config --context admin \
  --cluster my-openshift --repository OWNER/REPO --environment ai-sdlc-production \
  --profile verification --independent-review --publication --merge \
  --github-auth gh-cli --model-upstream upstream.json --project-manifest manifest.json \
  --runtime-class kata --tekton-ci \
  [--tekton-ci-node-selector KEY=VALUE] [--tekton-ci-pipelines-operator-user USER] \
  [--admin-group NAME] [--configure-openshift-pipelines] \
  [--vulnerability-intake --vulnerability-intake-login BOT [--vulnerability-intake-policy POLICY.json]]
```

On OpenShift:

- The installer never downloads or applies the upstream Tekton release, and
  writes nothing to `openshift-pipelines`.
- Read-only preflights run before any change and stop on the first gap, in
  this order:
  1. the intake namespace (with `--vulnerability-intake`);
  2. the OpenShift checks above;
  3. the installing identity is in an administrator group the catalog's
     admission policies exempt ([administrator group](#administrator-group));
  4. the catalog's RuntimeClass (`--runtime-class`, checked in every
     profile) and at least one node matching `--tekton-ci-node-selector`;
  5. the OpenShift Pipelines preflight (see below).

  `--configure-openshift-pipelines` patches the TektonConfig after the
  first four checks and before the fifth.
- The installer applies only the catalog rendered for OpenShift (described
  below), with the selected `--runtime-class`, `--tekton-ci-node-selector`,
  `--tekton-ci-pipelines-operator-user` and `--admin-group`, the repository manager rewrite
  when one is selected, and `delivery_registry.catalog()` for an `internal`
  or `external` delivery registry. It keeps the kind path's ownership
  checks, server dry-run admission gate and readiness check.
- `status --platform openshift --tekton-ci` reports the preflight gaps and
  the catalog's presence.
- `--runtime-class` is accepted with `--tekton-ci` on OpenShift in any
  profile, because the catalog admits it for build-test pods.

The preflight (`tekton_ci_install.openshift_pipelines_preflight`) checks four
things in `openshift-pipelines`:

- the locked Tekton CRDs are established, and the Task, Pipeline,
  PipelineRun and TaskRun CRDs serve `tekton.dev/v1`;
- `tekton-pipelines-controller`, `tekton-pipelines-webhook` and
  `tekton-pipelines-remote-resolvers` are ready;
- the `pipelines-info` ConfigMap reports Tekton Pipelines v0.65 or later.
  The operator writes any key into `feature-flags`, but only a Tekton release
  that knows `set-security-context-read-only-root-filesystem` honours it.
  That flag was added in August 2024 (tektoncd/pipeline#8186), and v0.65 is
  the first LTS release after it. This is a conservative floor. Which
  OpenShift Pipelines release ships v0.65 (believed to be 1.17) has not been
  checked on a cluster;
- the `feature-flags` ConfigMap holds the reviewed values of
  `runtime/k8s/deploy/tekton-ci/configuration.json`:

  | Key | Value |
  |---|---|
  | `coschedule` | `disabled` |
  | `disable-creds-init` | `true` |
  | `disable-inline-spec` | `pipeline,pipelinerun,taskrun` |
  | `enable-api-fields` | `stable` |
  | `enable-kubernetes-sidecar` | `false` |
  | `send-cloudevents-for-runs` | `false` |
  | `set-security-context` | `true` |
  | `set-security-context-read-only-root-filesystem` | `true` |

- the `resolvers-feature-flags` ConfigMap sets `enable-bundles-resolver`,
  `enable-cluster-resolver`, `enable-git-resolver`, `enable-http-resolver` and
  `enable-hub-resolver` to `false`;
- the console pipeline templates addon does not block TektonConfig
  `config`. ai-sdlc does not use the OpenShift console pipeline templates.
  From OpenShift Pipelines 1.25 they use resolver params, which
  `enable-api-fields: stable` refuses. With the addon on, TektonConfig then
  never becomes `Ready` (#1394). The gap
  `configuration TektonConfig config addon (pipelineTemplates)` is named
  only in that case: `pipelineTemplates` is not `false`, TektonConfig is not
  `Ready`, and a pipelines template TektonInstallerSet is refused. An
  installation whose templates install (1.24) keeps its readiness and its
  preflight, and `openshift up status` reports the addon parameter for
  information only. TektonInstallerSets are read on a best-effort basis: the
  installer service account, which holds only `get` on TektonConfig, cannot
  list them and so never sees the gap. `up` handles it as the
  administrator (step 1).

The administrator sets these through the operator's `TektonConfig`. The
preflight names every gap it finds and changes nothing. When the gaps are in
the configuration, the error message includes the exact command that closes
them. `plan` prints the same command under
`openshiftPrerequisites.pipelinesOperator.tektonConfigCommand`. It is a merge
patch of `spec.pipeline.options.configMaps` (the field exists from OpenShift
Pipelines 1.11; the version check above requires Tekton v0.65, about 1.17,
as the supported minimum) that sets exactly the keys above, and of
`spec.addon.params`:

```bash
oc --kubeconfig KUBECONFIG --context CONTEXT patch tektonconfig.operator.tekton.dev config --type merge \
  -p '{"spec":{"addon":{"params":[...,{"name":"pipelineTemplates","value":"false"}]},"pipeline":{"options":{"configMaps":{"feature-flags":{"data":{...}},"resolvers-feature-flags":{"data":{...}}}}}}}'
```

The patch changes only `pipelineTemplates`. `spec.addon.params` is a list
of name/value pairs, and a JSON merge patch replaces a list wholesale. So
the list is computed by read-modify-write
(`tekton_ci_install.openshift_addon_params`): the TektonConfig's current
list, with `pipelineTemplates` set to `false` (or appended), and every other
entry kept exactly as it is. A release's own parameters stay valid that way,
such as `clusterTasks` on OpenShift Pipelines 1.17, whose webhook refuses
unknown names.

When the TektonConfig has no `addon.params`, or cannot be read (offline in
`plan`, for example), the list is the single entry
`{"name":"pipelineTemplates","value":"false"}`, and the operator defaults
the rest. The preflight's printed command, the configure step and up's
early patch all compute the list from the live TektonConfig.

- **After an addon patch,** the configure step also waits, within its
  reconcile checks, for TektonConfig to report `Ready`. The `pipelineTemplates`
  gap clears as soon as `spec` holds `false`, while readiness is the
  operator's observed status. The step reports the result as
  `tektonConfigReady` rather than claiming it. `openshift up`'s readiness
  wait and `status` verify it afterwards.
- **The configure step and up's early patch** carry the read's
  `metadata.resourceVersion` in the merge patch. If the TektonConfig changes
  between the read and the patch, the API server refuses with 409 Conflict,
  and the step fails without changing anything; rerun it.
- **The printed administrator command** embeds the addon list as read when
  it was printed, without a `resourceVersion`. Print it again if the
  TektonConfig changed since.
- **The offline `plan` command** (`tektonConfigCommand`) cannot read the
  TektonConfig, so it writes the single `pipelineTemplates` entry. Applied
  to a TektonConfig with customized addon values, this resets them to the
  operator defaults. Prefer the preflight's printed command, or
  `--configure-openshift-pipelines`.

The printed command carries the installation's `--kubeconfig` and
`--context` values (placeholders where they are unknown).

**The patch is cluster-wide.** Every Tekton user of the cluster gets it:

- inline specifications are refused, which breaks Pipelines-as-Code and any
  other inline PipelineRun or TaskRun;
- the cluster, bundles, git, http and hub resolvers are disabled;
- credential initialization is disabled, so git and registry credentials
  from ServiceAccount-annotated Secrets are no longer mounted;
- the root filesystem of every TaskRun container is read-only, which breaks
  tasks that write outside their volumes;
- the OpenShift console pipeline templates addon is turned off
  (`pipelineTemplates: false`); every other addon param is kept.

Apply it only on a cluster dedicated to ai-sdlc, such as the disposable beta
cluster. The printed patch, the `plan` output (`tektonConfigWarning`) and the
option's help text all say so.

With `--configure-openshift-pipelines` (`local` only, off by default), the
installer applies that patch itself, then waits for the operator to
reconcile it before the preflight runs. This happens after every other
preflight and before any change to the installation's own resources. The
step is idempotent: when the configuration already holds the keys, it patches
nothing. It never installs the operator or creates the TektonConfig: a
missing or unready operator, or a missing `config` TektonConfig, is refused
before any change. The patch is not rolled back if the reconcile wait times
out or a later installation step fails. To revert it, remove the keys from
the TektonConfig by hand. With the
[installer service account](#installer-service-account),
`install.configureOpenShiftPipelines` is applied by `./install.sh openshift
up`'s bootstrap tier with the same function, as the administrator, and the
installer gets no `--configure-openshift-pipelines`: it holds only `get` on
TektonConfig, because a TektonConfig patch could also set
`spec.platforms.openshift.scc.default` and run every `pipeline` service
account's pods privileged.

To review the rendering offline:

```bash
python3 tools/tekton_ci_install.py plan   --platform openshift --runtime-class kata
python3 tools/tekton_ci_install.py render --platform openshift --runtime-class kata
python3 tools/vulnerability_intake_install.py render --platform openshift \
  --repository OWNER/REPO --intake-login BOT > intake.yaml
```

`--vulnerability-intake` (with `--tekton-ci` and `--vulnerability-intake-login`,
on kind or OpenShift) renders the intake for `--repository` and the platform.
`plan` reports the digest of the rendering. Before any change, `local` checks
that `ai-sdlc-vuln-intake` is absent or was created by this installation, and
reads the scheduler's API egress: the cluster's `kubernetes` Service and
endpoint addresses. After Tekton CI it applies the intake under its own field
manager. The installer creates the namespace, so create the Secrets in it
afterwards: a namespace created by hand is refused. The CronJob starts
suspended. Unsuspend it with `kubectl patch` once the Secrets exist; a later
`local` keeps whatever suspend value it finds. The API addresses are read only
at install time: if the control plane's addresses change, run `local` again
to refresh the egress policy. Triage stays
rule-based: model triage remains an option of the render command. The issue
policy is the default one with the login, or the
`ai-sdlc.vulnerability-intake-policy/v1` file of
`--vulnerability-intake-policy` (`install.vulnerabilityIntake.policy` in an up
configuration, relative to that file). It is validated before any change, and
its `intakeLogin` must be unset or equal the login. The operator still creates the `vulnerability-intake-github-read`
and `vulnerability-intake-issues` Secrets
([vulnerability-intake.md](../architecture/vulnerability-intake.md)). The
installer never creates or reads them.

Compared with kind, the OpenShift rendering changes only the following:

- **Pod identity:** fixed `runAsUser` and `runAsGroup` values are removed, so
  `restricted-v2` assigns the namespace's UID and fsGroup. The intake's
  scheduled runs also set no UID or fsGroup. `runAsNonRoot`, dropped
  capabilities, the `RuntimeDefault` seccomp profile and
  `allowPrivilegeEscalation: false` stay as committed.
- **DNS egress:** the fetch rule and the intake's GitHub rule target the
  `dns-default` pods in `openshift-dns` on port 5353.
- **CI admission policy:**
  - It admits and requires the selected sandbox class (`--runtime-class`,
    for example `kata`) where kind uses `ai-sdlc-offline`.
  - The run template may carry only the configured node selector
    (`--node-selector KEY=VALUE`, none by default, because a sandbox class
    places its pods through its own scheduling) and no tolerations.
  - `system:cluster-admins` and any explicitly selected
    [administrator Group](#administrator-group) (`--admin-group`; up selects
    `ai-sdlc-admins`) count as administrator groups, besides kind's `system:masters` and `kubeadm:cluster-admins`.
    The CEL rules see only group membership: a user who is cluster-admin
    through a ClusterRoleBinding, but in none of these groups, is not
    treated as an administrator. Such a user can't run the
    administrator-only pipelines or write other ConfigMaps in `ai-sdlc-ci`,
    so `local` refuses to start for them.
  - The ConfigMap policies let each publisher write and delete only its own
    bundle:

    | ConfigMap | Publishers |
    |---|---|
    | `openshift-service-ca.crt` | the kube-controller-manager's service CA publisher, and the service CA operator (`openshift-service-ca:service-ca`) |
    | `config-service-cabundle` | the OpenShift Pipelines operator, and the service CA operator |
    | `config-trusted-cabundle` | the OpenShift Pipelines operator, and the Cluster Network Operator (`openshift-network-operator:cluster-network-operator`) |

    The operator is `--pipelines-operator-user`, by default
    `system:serviceaccount:openshift-operators:openshift-pipelines-operator`.

  These identities are the platform defaults and have not yet been observed
  on a cluster; confirm them on the beta cluster. A Go test compiles the rendered policy with the API
  server's CEL environment and checks its verdicts
  (`runtime/k8s/internal/tektontasks/openshift_admission_cel_test.go`).

### Sandbox class and sidecars of CI runs

The installation's `--runtime-class`, the class the CI admission policy is
templated with, is used everywhere a sandbox class matters (issue #1172).
Every CI run that executes candidate code uses it:

- generator `build_test` tool PipelineRuns take it from the executor
  placement (`Placement.SandboxRuntimeClass()`);
- the delivery controller's image pipeline gets it through
  `delivery.runtimeClass`, which the installer sets from `--runtime-class`
  when it differs from `ai-sdlc-offline`.

The dependency cache seal check uses it as well, although that check runs no
code: `tools/dependency_cache_install.py seal|refresh --runtime-class kata`
checks that the sealed volume's node can schedule the sandboxed verification
pods of that class.

On kind all three remain `ai-sdlc-offline`, and the kind renders are
unchanged.

Tekton stops a Task's service sidecars (postgres, mongodb) by replacing their
image with its nop image. The upstream nop image has no shell, so the
container exits. The OpenShift Pipelines nop image has a shell, so the
kubelet reruns the sidecar's `script` in it. Each sidecar script therefore
exits 0 when its service is not selected, and also when the service binary is
absent (the nop image). Tekton v1 treats a terminated sidecar as ready
(`SidecarsReady`, with classic sidecars: the reviewed configuration pins
`enable-kubernetes-sidecar: false`, and the preflight requires it), so
the readiness probes only gate a service that actually starts. A catalog test
(`test_sidecar_scripts_have_no_long_running_idle_branch`) refuses any
sidecar script with a long-running idle branch. Before this fix, an idle
`sleep` kept every CI pod Running until `activeDeadlineSeconds`. With the
default `ai-sdlc-ci-fetch-pods` quota of one pod, that stalled the dependency
cache fill chain.

The fetch and candidate pod quotas apply on OpenShift as on kind.
`--tekton-ci-fetch-pods N` and `--tekton-ci-candidate-pods N` (1 to 32)
raise them. The node pid budget check is kind-only and does not apply on
OpenShift.

The OpenShift default stays at one fetch pod (#1184 evaluation). A higher
quota would not shorten a dependency cache fill: `ai-sdlc-maven-dependency-cache`
is a strict chain (`prepare`, `checkout`, then `fill-<n>` and
`fill-<n>-browser` for each module, then `seal`). Each task runs after the
previous one because every fill writes the same work claim, and Maven's local
repository is not safe for concurrent writers. So one fill never runs more
than one pod at a time. A higher quota only lets runs overlap: a fill next to
an overlay fill, a delivery refresh or another catalog run. With
`coschedule: disabled` and ReadWriteOnce block storage (the OpenShift
default classes), overlapping pods that mount the same claim from different
nodes fail with Multi-Attach errors. So raising the default is not safe
without ReadWriteMany storage. The first-fill delay is handled by warming the
cache at install instead ([dependency-cache.md](dependency-cache.md#warm-at-install)).
On a cluster with ReadWriteMany classes (`storage.sharedStorageClass`), you
can raise the quota with the installer flag. `dependency_cache_install.py refresh --wait SECONDS` (60 to 7200,
default 3600) bounds how long it observes each fill: it polls the PipelineRun
every 10 seconds, `SECONDS / 10` times. A fill that has not finished by then
is cancelled and deleted with its pods. The cancellation, the deletion and the
cleanup after a finished fill (each bounded by its own wait) come on top of
`--wait`, so the total time of a fill can exceed it.

### Administrator group

A cluster administrator from an identity provider (OIDC, LDAP, HTPasswd)
is usually cluster-admin through a ClusterRoleBinding. The API server then
reports only `system:authenticated`, `system:authenticated:oauth` and the
user's OpenShift Group objects, never `system:cluster-admins`, and no Group
can be named that (Group names cannot contain `:`). The CI admission
policies would deny that administrator, including the installer's own
writes into `ai-sdlc-ci`, such as the Maven settings ConfigMap (#1170).

The OpenShift rendering can therefore also exempt administrator Group(s).

> **Security: who becomes a CI administrator.** For these admission
> policies, every member of a selected Group is a CI administrator. That
> includes members added later. So the following people and systems can
> grant CI administration:
>
> - anyone who can create or update `groups.user.openshift.io` objects with
>   that name;
> - an identity provider whose group claims sync into Group objects (for
>   example LDAP group sync, or OAuth `mappingMethod` group sync);
> - with external OIDC authentication, anyone who controls a token's groups
>   claim of that name.
>
> Treat write access to the Group like cluster-admin. RBAC still applies:
> the exemption only lifts the ai-sdlc CI policies and grants no API
> permission. The installer and up print this warning
> (`tektonCI.administratorGroupWarning`, and the `admin-group` step's
> `warning`) whenever a Group is selected.

- **Direct installer.** `./install.sh local` exempts no extra Group by
  default, only `system:masters`, `kubeadm:cluster-admins` and
  `system:cluster-admins`.
  - `--admin-group NAME` (repeatable, up to 8, OpenShift with `--tekton-ci`
    only) selects Group(s) explicitly.
  - A name is up to 63 letters, digits, `-`, `_` or `.`, starting and
    ending with a letter or digit. It is checked before it reaches a CEL
    expression.
  - The plan prints every exempt group (`tektonCI.administratorGroups`).
- **Identity preflight.** Before any change, `local` reads the installing
  identity (`kubectl auth whoami`). It refuses, naming the remedy, unless
  one of the identity's groups is exempt. When a `--admin-group` Group
  exists and lists the user but the review does not show it yet (the API
  server's group cache, #1195), `local` retries the review for up to 600
  seconds, every 5 seconds, until three consecutive reviews show it,
  before it refuses:

  ```bash
  # the installation's --kubeconfig and --context, so the Group is created on the same cluster
  oc --kubeconfig KUBECONFIG --context CONTEXT adm groups new ai-sdlc-admins \
    "$(oc --kubeconfig KUBECONFIG --context CONTEXT whoami)"   # then: --admin-group ai-sdlc-admins
  ```

- **`./install.sh openshift up`** handles the Group when `install.tektonCI`
  is set. It is the only path that passes `--admin-group` (its
  `admins.group`, default `ai-sdlc-admins`).
  - **Check first.** Before any change, up checks that the identity can be
    covered.
  - **Create.** Right before the installer, up creates the Group with the
    installing user and any `admins.users`. The Group is labelled and
    annotated as up-owned, like up's other objects.
  - **Wait.** Up then waits up to 600 seconds until three consecutive
    `kubectl auth whoami` reviews, with the kubeconfig and context it
    passes to the installer, report the membership. Each kube-apiserver
    caches a token's groups, so one review that shows the Group does not
    prove the next request sees it (#1195). The wait runs on every up,
    whether the Group was created, gained members, or was already there.
    On a fresh three-node control plane the last instance can need more
    than two minutes to refresh. If the wait times out after some reviews
    already showed the Group, the message says so (rerun up). When no
    review has shown it after 180 seconds, up stops early and points at
    external OIDC and `admins.group`. A review that fails outright keeps its
    own message. The installer's own preflight review
    (`./install.sh local`, kubeconfig identity) waits the same 600 seconds.
  - **Rerun.** Up adds missing members to the Group it owns with a JSON
    patch. The patch carries a `test` of the `resourceVersion` it re-read
    just before, so a concurrent change fails the patch instead of being
    overwritten.
  - **Existing Group up did not create.** Up refuses it and lists its
    members, unless `admins.adoptExisting` is `true`. An adopted Group is
    used unchanged: up adds no member, the report and stderr list its
    current members in a warning, and up still refuses if the installing
    user is not a member.
  - **Teardown.** `down` deletes only a Group this configuration's up
    created. It deletes the Group last, after re-reading its ownership,
    with a `uid` precondition, so a Group recreated since the plan is kept.
  - **Two configurations on one cluster.** Each needs its own
    `admins.group`. Ownership is per configuration (cluster name), so the
    second configuration would see the first one's Group as not created by
    up.

  ```json
  "admins": {"group": "ai-sdlc-admins", "users": ["second-admin"], "adoptExisting": false}
  ```

  User names containing `:` or `/` can't be Group members.
  - **Built-in groups.** If such an identity (`kube:admin`, `system:admin`)
    is in `system:cluster-admins` or `system:masters`, it is already
    covered. Up still creates the Group, without that user, possibly empty.
    The empty Group still matters: adding a member to it is
    admin-equivalent membership control, so keep write access to it as
    narrow as cluster-admin. Up's report adds a note when the Group it
    created is empty.
  - **No built-in group.** Without one of these groups, such an identity
    is refused before any change, unless `kubectl auth whoami` already
    reports it in the configured `admins.group`.

  With external OIDC authentication (no OpenShift OAuth server), the API
  server does not consult Group objects. Up then times out and says so.
  Select a group from the token's groups claim with `admins.group` instead.

Every rewrite expects an exact number of matches in the committed manifests
and refuses anything else. A manifest change that the rewrite does not
understand therefore fails the rendering instead of passing through to
OpenShift.

The CI run client `tools/tekton_ci_run.py` takes `--platform openshift`.
Its runs then set no fixed UID, GID or fsGroup, the build-test pod takes
`--runtime-class` (the installation's class, such as `kata`), and the kind
node checks are skipped. The controllers' Tekton runs omit the fixed
identity under `AI_SDLC_PLATFORM=openshift` (#1143).

## Installer service account

`./install.sh openshift up` splits the installation into two privilege tiers
(#1205), so neither the Helm release nor any later change depends on a
personal token that expires mid-session:

- **Bootstrap**, with the configured `kubeconfig` and `context` (a cluster
  administrator): the OLM Subscriptions and their operators, the KataConfig
  or crun RuntimeClass, the image registry patch, the
  [administrator Group](#administrator-group), the installation's
  namespaces, and the installer identity itself: Namespace
  `ai-sdlc-system`, ServiceAccount `ai-sdlc-installer` (no automounted
  token), ClusterRole `ai-sdlc-installer` with its ClusterRoleBinding,
  ClusterRole `ai-sdlc-installer-namespaced` with a RoleBinding in each
  installation namespace, Roles `ai-sdlc-installer-local` where a namespace
  needs more, and Roles in `openshift-image-registry`, `default` and (with
  Tekton CI) `openshift-pipelines` (see
  [the roles](#roles-of-the-installer-service-account)), and the
  [guard policies](#guard-policies). Then, as the administrator, what the
  installer may not do itself: the TektonConfig patch
  (`install.configureOpenShiftPipelines`) and, on the verification profile,
  the [verifier namespace's MCS level](#dependency-caches-and-selinux). Each
  identity object is labelled and annotated as up-owned. One that exists but that up
  did not create is refused before any change, and so is an existing
  installation namespace that is not this installation's. On a rerun, up
  brings the rules and subjects of the objects it owns to the current
  version (`kubectl replace`, guarded by the `resourceVersion` it read), and
  removes its RoleBinding and Role from a namespace the configuration no
  longer binds it in (the previous production namespace after
  `install.environment` changed).
- **Install, upgrade and teardown**, as
  `system:serviceaccount:ai-sdlc-system:ai-sdlc-installer`. Up mints a token
  with the TokenRequest API (`kubectl create token ai-sdlc-installer -n
  ai-sdlc-system --duration ...`, run as the administrator). It writes the
  token to a file (0600) in a private temporary directory (0700), next to a
  kubeconfig that keeps the configured context's name and cluster (server
  and CA, read with one jsonpath per field so the administrator's
  credentials never reach up) and authenticates with `tokenFile`. The
  installer (`./install.sh local`: Helm, the Tekton CI catalog, every
  namespaced change), the [production bootstrap](#production-bootstrap) and
  `down`'s removal of the release, namespaces and installer-owned
  cluster-scoped objects all run with it. The installer's private copy of
  the kubeconfig in its state directory names the token file, so the
  production role uses the same identity. When up ends, successfully or
  not, the directory is removed and the state copy is the configured
  kubeconfig again.

The token is minted per run and never printed, logged, passed as an
argument or written anywhere else. kubectl and Helm reread a `tokenFile`,
and a refresher thread mints a new token after a third of the lifetime the
server granted (the token's `exp` minus `iat`, decoded in memory: both come
from the server's clock, so a skewed workstation clock does not shift the
cadence, and the API server may grant less than
`installerIdentity.tokenSeconds`; default 3600, 600 to 86400), at least 60
seconds apart, so a phase longer than one token
keeps working. **Each refresh is a TokenRequest by the configured
administrator kubeconfig**: the service account cannot mint its own
tokens. If the administrator's credential expires during the run, refreshes
fail with a warning on stderr (without the token) and the current token
stays valid until its own expiry. A run therefore outlives the
administrator credential by at most one installer token, and up still needs
a valid administrator credential when it starts. The
[operator credential](openshift-operator-credential.md) provides one that
does not expire between runs: a dedicated service account whose bounded
token up renews before it acts.

Before the installer, up checks with `kubectl auth can-i` as the service
account that each of its bindings is in effect: the ClusterRole, the
namespaced role in every installation namespace, each local Role and each
Role outside them (for example `create pods/portforward -n
openshift-image-registry`). After a binding was just created or changed,
every check must pass three consecutive times, because each kube-apiserver
has its own RBAC cache. In the same loop, a server-side dry run as the
service account must be refused by each [guard policy](#guard-policies), by
name, so the installer never runs before its guards are in effect. The
delegation paths have their own dry runs: a ClusterRoleBinding of
`ai-sdlc-installer` and a RoleBinding of `ai-sdlc-installer-namespaced` to
a service account, a Role that grants RoleBinding creation, and a token
Secret of another account (each one RBAC alone would allow).

**Interruptions.** SIGINT, SIGTERM and SIGHUP end up and down through their
cleanup: the private directory is removed and the state kubeconfig copy
restored. A failed restore is reported next to the original error, never
instead of it, and a signal that arrives during the restore is recorded and
reported, never raised in its place. The installer and the production role
run in their own process group: when up ends while they run, the whole group
gets SIGTERM and, 10 seconds later, SIGKILL, so no helm or kubectl
grandchild keeps acting with the installer identity after its token file is
gone. Their standard input is closed (neither prompts). A run killed with SIGKILL cannot clean up, so each up first
restores a state kubeconfig copy that names a removed session token file,
and removes session directories (`$TMPDIR/ai-sdlc-installer-*`) of the same
user whose owner process is gone. A running session's directory is kept. The configured `kubeconfig` cannot be the installer's
own state copy in this mode (up refuses before any change), because the
installer overwrites that copy with the session's kubeconfig.

**Administrator exemption.** OpenShift Group objects apply to OAuth users,
not to service account tokens, whose groups come from the token
(`system:serviceaccounts`, `system:serviceaccounts:ai-sdlc-system`). Adding
the service account to `ai-sdlc-admins` would therefore exempt nothing (and
`admins.users` refuses names with `:`), and exempting the namespace group
would exempt every service account of the namespace. Up passes
`--admin-user system:serviceaccount:ai-sdlc-system:ai-sdlc-installer` to the
installer instead. The OpenShift rendering of the Tekton CI admission
policies then exempts that exact user name wherever it exempts the
administrator groups (`tektonCI.administratorUsers` in the plan), and the
installer's identity preflight accepts it. `--admin-user` takes only
`system:serviceaccount:NAMESPACE:NAME` names, up to 4, checked before they
reach a CEL expression. Up still creates the Group, for the human
administrators.

**Ownership record and status.** After the installer succeeds, up adds
`installedBy` (`{"mode": "serviceaccount", "username": ...}`, or the
configured context and user with `kubeconfig`) to the installer's
`openshift-ownership.json`. The installer compares only the record's
cluster, platform, context and cluster UID, so the field survives reruns.
`status` reports `installerIdentity`: the mode, the recorded `installedBy`
and whether each object is present and up-owned. It only reads, with the
configured kubeconfig, and mints no token.

**Teardown.** `down --plan` lists `identities`: the installer identity for
the Helm release, the cluster-scoped objects and the namespaces, and the
administrator for the operators (`--remove-operators`), the Group and the
installer identity. `down` removes the installer identity last, after the
Group: bindings first (including a RoleBinding left in a namespace an
earlier configuration bound it in), then the roles, the service account,
the guard policies and the `ai-sdlc-system` namespace. The Helm release is
removed with `helm uninstall --wait=legacy`, as the installer's upgrade
waits: Helm 4's default watcher lists and watches each kind cluster-wide
for a release that spans namespaces, which the service account may not.
The installer session ends before the first
administrator step, so no installer token exists while the administrator
removes the identity. When the service account, its ClusterRole or
its binding is missing (for example, an installation made with
`installerIdentity.mode: kubeconfig`), down uses the configured kubeconfig
and says so in `identityNote`.

```json
"installerIdentity": {"mode": "serviceaccount", "tokenSeconds": 3600}
```

`mode: kubeconfig` opts out: everything runs with the configured
kubeconfig, as before, and up creates no installer identity. The `--plan`
output names the identity of every step (`identity`: `admin` or
`installer`), and the installer step's `run` shows `INSTALLER_KUBECONFIG`
for the private kubeconfig.

### Roles of the installer service account

The rules are in `tools/openshift_installer_identity.py`: `RULES`
(ClusterRole `ai-sdlc-installer`, bound cluster-wide), `NAMESPACED_RULES`
(ClusterRole `ai-sdlc-installer-namespaced`, bound by a RoleBinding in each
installation namespace and in production only), `LOCAL_RULES` (Role
`ai-sdlc-installer-local`) and `EXTERNAL_ROLES`. No rule uses a wildcard or
`escalate`. Unit tests check that this table matches them, render the chart
with the OpenShift options (internal, zot and external delivery registry,
console route, generator tools, dependency caches, another production
namespace) and check that:

- every rule of every chart Role is held by the installer in that Role's
  namespace, and every rule of every chart ClusterRole cluster-wide, so the
  API server creates them without `escalate`;
- every ClusterRole a chart binding names is the chart's own or one of
  `BIND_CLUSTER_ROLES`, bound only by a RoleBinding;
- every chart object lands in a namespace the installer is bound in, and
  every cluster-scoped object the chart or the Tekton CI catalog creates is
  named in the grants that change or delete it;
- every rendered object of a kind granted by name (Secrets, Pods,
  LimitRanges, Namespaces) is held by its name for what Helm does to it
  (create, get, update, patch, delete). The chart's
  `ai-sdlc-ci/ai-sdlc-delivery-pusher-token` (#1207) is in the `ai-sdlc-ci`
  Secret grants, which the production role also uses to read it.

**Namespaces.** The installer holds no namespace `create`. Its namespaced
writes are bound only in `ai-sdlc-runtime`, `ai-sdlc-ci`,
`ai-sdlc-executors`, `ai-sdlc-verifiers`, `ai-sdlc-reviewers`,
`ai-sdlc-dependencies`, `ai-sdlc-vuln-intake`, `ai-sdlc-netcheck` and the
production namespace (`install.environment`, with delivery or the
production role). The bootstrap tier creates the absent ones before the
RoleBindings. A RoleBinding needs its namespace, and an installer that
could bind itself in namespaces it creates could bind itself anywhere. The
prepared namespaces carry the cluster UID, so the installer adopts them as
it adopts namespaces it created. The chart's namespaces also carry the Helm
release metadata, so Helm adopts them. Production carries only its labels.
`down` deletes them as before, as the service account (`namespaces`
`delete` only on these names, never production), and their RoleBindings go
with them. The network probe runs in the prepared `ai-sdlc-netcheck`
namespace instead of a namespace of its own, and removes only its own pods
and policies there. It leaves `runAsUser` to the restricted-v2 SCC, which
assigns one from the namespace's range. An installation made earlier with
`kubeconfig` mode may own namespaces outside this list; remove those with
that mode.

**Namespace patches.** The installer keeps `update` and `patch` on its
namespaces (by name). Removing them is not possible without changing how
the installation applies its namespaces: Helm adopts and upgrades the
chart's namespaces, and the installer server-side applies production, the
Tekton CI namespace and the vulnerability intake namespace. Every apply is
a patch request, even when nothing changes, and RBAC cannot limit a patch
to some keys. So the bootstrap tier does every namespace security change
itself (the MCS alignment), and a guard policy denies the installer the
rest.

#### Guard policies

The bootstrap tier creates six ValidatingAdmissionPolicies with their
bindings (`failurePolicy: Fail`, `validationActions: [Deny]`), before any
role or binding of the identity. They match only requests whose user name
is `system:serviceaccount:ai-sdlc-system:ai-sdlc-installer`, so the
administrator, the namespace allocator and the operators are unaffected.
Their names are outside the admission policy names the installer may
change or delete, so it can do neither. They are up-owned like the other
identity objects (drift in their `spec` is replaced on a rerun), and down
removes them after the service account.

- `ai-sdlc-installer-guard-namespaces` (namespace UPDATE): the annotations
  and labels with the prefixes `openshift.io/sa.scc.` (UID range, MCS
  level, supplemental groups), `operator.tekton.dev/scc` (the `pipeline`
  service account's SCC), `security.openshift.io/` (the SCC label sync),
  `openshift.io/node-selector` and `scheduler.alpha.kubernetes.io/node-selector`
  keep their values and are never added or removed. The
  `pod-security.kubernetes.io/` labels may be set only to `restricted`
  (their `-version` labels only to `latest`), never removed, which is what
  the chart and the installer's namespaces declare.
- `ai-sdlc-installer-guard-bindings` (RoleBinding and ClusterRoleBinding
  CREATE and UPDATE): no subject may be the group `system:authenticated`,
  `system:authenticated:oauth`, `system:unauthenticated` or
  `system:serviceaccounts`, or the user `system:anonymous`. The chart binds
  only its service accounts, the console route's group (which cannot
  contain `:`) and the `system:serviceaccounts:NAMESPACE` group of its own
  namespaces.
- `ai-sdlc-installer-guard-clusterroles` (ClusterRole CREATE and UPDATE): no
  label containing `aggregate-to-` (which would add the role's rules to
  `admin`, `edit`, `view` or another aggregated role) and no
  `aggregationRule`.

The other three close delegation: without them the installer could bind
what it holds (its own ClusterRole `ai-sdlc-installer` or
`ai-sdlc-installer-namespaced` above all) to another service account or a
`system:serviceaccounts:NAMESPACE` group, obtain that account's token (a
`kubernetes.io/service-account-token` Secret in `ai-sdlc-runtime`, or a pod
and `pods/exec`) and act as an identity no guard matches.

- `ai-sdlc-installer-guard-role-references` (RoleBinding and
  ClusterRoleBinding CREATE and UPDATE): the role a binding names must be
  one the installer applies, in the namespace it applies it in. A
  ClusterRoleBinding may name only the chart's ClusterRoles
  (`ai-sdlc-sandbox-runtime-class`, `ai-sdlc-ci-cache-sealer`,
  `ai-sdlc-ci-overlay-sealer`); a RoleBinding only the platform ClusterRoles
  `system:openshift:scc:nonroot-v2`, `system:image-builder`,
  `system:image-puller`, or a Role in its namespace: the chart's
  (`ai-sdlc-runtime/ai-sdlc-flow-console-viewer`,
  `ai-sdlc-ci/ai-sdlc-ci-cache-sealer`, `ai-sdlc-ci/ai-sdlc-ci-overlay-sealer`,
  `ai-sdlc-ci/ai-sdlc-delivery-controller`, `ai-sdlc-ci/ai-sdlc-generator-tools`,
  `ai-sdlc-ci/ai-sdlc-verification-controller`,
  `ai-sdlc-executors/execution-controller`, `ai-sdlc-reviewers/review-controller`,
  `ai-sdlc-verifiers/ai-sdlc-ci-cache-sealer`,
  `ai-sdlc-verifiers/ai-sdlc-ci-overlay-sealer`,
  `ai-sdlc-verifiers/verification-controller`,
  `ai-sdlc-verifiers/execution-format` (with `verification.format`), and
  `ai-sdlc-delivery-controller` in production), and the vulnerability
  intake's `ai-sdlc-vuln-intake/vulnerability-intake-scheduler`, which
  `install.vulnerabilityIntake` applies outside the chart. Production's
  name is configurable, so its Role is admitted in any namespace outside
  the installation's; RBAC lets the installer create RoleBindings only in
  the installation's namespaces and production. Never `ai-sdlc-installer`,
  `ai-sdlc-installer-namespaced`, `cluster-admin`, `admin`, `edit`, any
  other role, or a listed Role in another namespace. The allowlist is a
  constant of `tools/openshift_installer_identity.py`; a unit test renders
  the chart for every supported option combination (registry modes, console
  route, generator tools, dependency refresh, another production
  namespace), adds the RBAC the installer applies outside the chart (the
  vulnerability intake; the Tekton CI catalog refuses RBAC kinds), and
  requires the allowlist to equal the roles those bindings name.
- `ai-sdlc-installer-guard-role-rules` (Role and ClusterRole CREATE and
  UPDATE): no rule may grant a wildcard (verb, API group, resource or
  subresource), `create`, `update`, `patch`, `delete` or `deletecollection`
  of namespaces, of any `rbac.authorization.k8s.io` or
  `admissionregistration.k8s.io` resource (with `bind` and `escalate`),
  any verb on Secrets or `serviceaccounts/token`, changes of
  PersistentVolumes, or `impersonate`; and no ClusterRole may grant
  `pods/exec` or `pods/attach` (command execution in every pod of the
  cluster). A resource stands for its subresources too. The only exempt
  rule is the chart's own: `get` and `patch` of PersistentVolumes, exactly,
  in the ClusterRoles `ai-sdlc-ci-cache-sealer` and
  `ai-sdlc-ci-overlay-sealer`. The chart's controller Roles keep their
  namespaced `pods/exec`.
- `ai-sdlc-installer-guard-service-account-tokens` (Secret CREATE and
  UPDATE): the only `kubernetes.io/service-account-token` Secret the
  installer may create or change is the chart's
  `ai-sdlc-ci/ai-sdlc-delivery-pusher-token`, annotated
  `kubernetes.io/service-account.name: ai-sdlc-delivery-pusher`; changing or
  removing that annotation is refused. Other Secret types (Helm's release
  storage, the credentials) are not affected.

No guard limits the service account of the pods the installer creates. A
guard on Pod objects alone would be bypassed by any Deployment, Job,
CronJob, TaskRun or PipelineRun the installer creates (their pods are
created by controllers, under the controllers' identities), the chart's own
workloads must run as the chart's service accounts, and the installer can
run commands in those pods anyway. The only pods the installer creates
itself are the network probe's, as `default` without a mounted token. That
residual is listed below.

The expressions are compiled and evaluated with the API server's CEL in
`runtime/k8s/internal/tektontasks/openshift_installer_guard_cel_test.go`,
against a fixture a unit test keeps equal to the rendering, including the
third audit's paths (a ClusterRoleBinding of `ai-sdlc-installer` and a
RoleBinding of `ai-sdlc-installer-namespaced` to another service account,
a token Secret of another account: all refused; the pusher's token Secret:
admitted), and against every Role, ClusterRole, binding and token Secret
the chart renders (a second fixture the unit test keeps equal to `helm
template`): none is refused.

**Admission policy grants (a documented residual).** Admission policies
never apply to admission policy objects themselves, so no guard can limit
what the installer does with the `create` and the named `update`, `patch`
and `delete` it holds on ValidatingAdmissionPolicies and their bindings. It
needs them because the chart and the Tekton CI catalog render 19 policies
and the installer applies and upgrades them. Moving them to the bootstrap
tier would split the chart's rendering between two identities on every
upgrade, so they stay with the installer, and the residual is accepted: a
token holder could create a policy (or rewrite one of the chart's) that
denies requests cluster-wide with `failurePolicy: Fail`. That is an
availability risk, not an escalation, and an administrator can always
delete such a policy, because policies never apply to policy objects.

| Scope | API groups | Resources | Verbs | Names | Why |
| --- | --- | --- | --- | --- | --- |
| cluster (ClusterRole `ai-sdlc-installer`) | `core` | `namespaces` | get, list, watch | all | the cluster UID, namespace preflights and down's wait |
| cluster (ClusterRole `ai-sdlc-installer`) | `core` | `namespaces` | update, patch | `ai-sdlc-runtime`, `ai-sdlc-ci`, `ai-sdlc-executors`, `ai-sdlc-verifiers`, `ai-sdlc-reviewers`, `ai-sdlc-dependencies`, `ai-sdlc-vuln-intake`, `ai-sdlc-netcheck`, `ai-sdlc-production` | Helm's adoption and server-side applies of the installation's namespaces (every apply is a patch, even unchanged); the guard policy denies changes of security keys (NAMESPACE_GUARD_PREFIXES) |
| cluster (ClusterRole `ai-sdlc-installer`) | `core` | `namespaces` | delete | `ai-sdlc-runtime`, `ai-sdlc-ci`, `ai-sdlc-executors`, `ai-sdlc-verifiers`, `ai-sdlc-reviewers`, `ai-sdlc-dependencies`, `ai-sdlc-vuln-intake`, `ai-sdlc-netcheck` | down deletes the installation's namespaces (never production) |
| cluster (ClusterRole `ai-sdlc-installer`) | `core` | `nodes` | get, list, watch | all | node selection and capacity preflights |
| cluster (ClusterRole `ai-sdlc-installer`) | `core` | `pods` | list | all | the in-cluster repository manager's per-node memory preflight (all namespaces) |
| cluster (ClusterRole `ai-sdlc-installer`) | `core` | `persistentvolumes` | get, list, watch, patch | all | the chart's dependency cache sealer ClusterRoles grant get and patch, so the installer holds them |
| cluster (ClusterRole `ai-sdlc-installer`) | `admissionregistration.k8s.io` | `validatingadmissionpolicies`, `validatingadmissionpolicybindings` | get, list, watch, create | all | the chart's and the Tekton CI catalog's admission policies |
| cluster (ClusterRole `ai-sdlc-installer`) | `admissionregistration.k8s.io` | `validatingadmissionpolicies`, `validatingadmissionpolicybindings` | update, patch, delete | `ai-sdlc-ci-candidate-configmap-deletes`, `ai-sdlc-ci-candidate-configmaps`, `ai-sdlc-ci-pipelinerun-labels`, `ai-sdlc-ci-pipelineruns`, `ai-sdlc-ci-taskrun-step-images`, `ai-sdlc-ci-taskrun-task-labels`, `ai-sdlc-ci-cache-sealer-claims`, `ai-sdlc-ci-cache-sealer-pods`, `ai-sdlc-ci-cache-sealer-runs`, `ai-sdlc-ci-cache-sealer-volumes`, `ai-sdlc-ci-overlay-sealer-claims`, `ai-sdlc-ci-overlay-sealer-pods`, `ai-sdlc-ci-overlay-sealer-runs`, `ai-sdlc-ci-overlay-sealer-volumes`, `ai-sdlc-delivery-controller-deployments`, `ai-sdlc-delivery-controller-pipelineruns`, `ai-sdlc-verifier-dependency-cache-runs`, `ai-sdlc-verifier-dependency-overlay-runs`, `ai-sdlc-verifier-pipelineruns` | only the policies the chart and the catalog render |
| cluster (ClusterRole `ai-sdlc-installer`) | `scheduling.k8s.io` | `priorityclasses` | get, list, watch, create | all | the Tekton CI PriorityClass |
| cluster (ClusterRole `ai-sdlc-installer`) | `scheduling.k8s.io` | `priorityclasses` | update, patch, delete | `ai-sdlc-ci-candidate` | only that PriorityClass |
| cluster (ClusterRole `ai-sdlc-installer`) | `rbac.authorization.k8s.io` | `clusterroles`, `clusterrolebindings` | get, list, watch, create | all | the chart's ClusterRoles and their bindings (create is checked against the rules the installer holds) |
| cluster (ClusterRole `ai-sdlc-installer`) | `rbac.authorization.k8s.io` | `clusterroles`, `clusterrolebindings` | update, patch, delete | `ai-sdlc-sandbox-runtime-class`, `ai-sdlc-ci-cache-sealer`, `ai-sdlc-ci-overlay-sealer` | only the chart's |
| cluster (ClusterRole `ai-sdlc-installer`) | `node.k8s.io` | `runtimeclasses` | get, list, watch | all | the sandbox RuntimeClass preflight (bootstrap creates it) |
| cluster (ClusterRole `ai-sdlc-installer`) | `storage.k8s.io` | `storageclasses` | get, list, watch | all | storage preflight |
| cluster (ClusterRole `ai-sdlc-installer`) | `apiextensions.k8s.io` | `customresourcedefinitions` | get, list, watch | all | Tekton API preflight |
| cluster (ClusterRole `ai-sdlc-installer`) | `operator.tekton.dev` | `tektonconfigs` | get, list, watch | all | the OpenShift Pipelines preflight (the bootstrap tier applies install.configureOpenShiftPipelines) |
| cluster (ClusterRole `ai-sdlc-installer`) | `config.openshift.io` | `featuregates` | get | `cluster` | the exec protocol check |
| cluster (ClusterRole `ai-sdlc-installer`) | `imageregistry.operator.openshift.io` | `configs` | get | `cluster` | the internal delivery registry preflight |
| installation namespaces and production (ClusterRole `ai-sdlc-installer-namespaced`) | `core` | `configmaps`, `services`, `serviceaccounts`, `persistentvolumeclaims`, `resourcequotas` | get, list, watch, create, update, patch, delete | all | chart, Tekton CI catalog and production role objects |
| installation namespaces and production (ClusterRole `ai-sdlc-installer-namespaced`) | `core` | `endpoints` | get, list, watch | all | Helm's readiness wait |
| installation namespaces and production (ClusterRole `ai-sdlc-installer-namespaced`) | `core` | `pods` | get, list, watch, create, delete | all | the network probe and readiness waits; the chart's controller and sealer Roles |
| installation namespaces and production (ClusterRole `ai-sdlc-installer-namespaced`) | `core` | `pods/log` | get | all | probe results; the verification controller's Role |
| installation namespaces and production (ClusterRole `ai-sdlc-installer-namespaced`) | `core` | `pods/exec` | get, create | all | the network probe; the execution, review and verification controllers' Roles grant it |
| installation namespaces and production (ClusterRole `ai-sdlc-installer-namespaced`) | `apps` | `deployments`, `statefulsets` | get, list, watch, create, update, patch, delete | all | the release workloads and the production modules |
| installation namespaces and production (ClusterRole `ai-sdlc-installer-namespaced`) | `apps` | `replicasets` | get, list, watch | all | rollout status; the delivery controller's Role |
| installation namespaces and production (ClusterRole `ai-sdlc-installer-namespaced`) | `batch` | `jobs`, `cronjobs` | get, list, watch, create, update, patch, delete | all | migrator Job, backup and vulnerability intake CronJobs |
| installation namespaces and production (ClusterRole `ai-sdlc-installer-namespaced`) | `networking.k8s.io` | `networkpolicies` | get, list, watch, create, update, patch, delete | all | chart, catalog and production network policies |
| installation namespaces and production (ClusterRole `ai-sdlc-installer-namespaced`) | `rbac.authorization.k8s.io` | `roles`, `rolebindings` | get, list, watch, create, update, patch, delete | all | the chart's Roles and RoleBindings (checked against the rules the installer holds here) |
| installation namespaces and production (ClusterRole `ai-sdlc-installer-namespaced`) | `rbac.authorization.k8s.io` | `clusterroles` | bind | `system:openshift:scc:nonroot-v2`, `system:image-builder`, `system:image-puller` | the chart's RoleBindings to these platform ClusterRoles, only in these namespaces |
| installation namespaces and production (ClusterRole `ai-sdlc-installer-namespaced`) | `route.openshift.io` | `routes` | get, list, watch, create, update, patch, delete | all | console and production Routes |
| installation namespaces and production (ClusterRole `ai-sdlc-installer-namespaced`) | `route.openshift.io` | `routes/custom-host` | create, update, patch | all | Routes with a configured host (console.route.host, production.appsDomain) |
| installation namespaces and production (ClusterRole `ai-sdlc-installer-namespaced`) | `tekton.dev` | `tasks`, `pipelines`, `pipelineruns`, `taskruns` | get, list, watch, create, update, patch, delete | all | the Tekton CI catalog, the dependency cache fill and the base image build |
| installation namespaces and production (ClusterRole `ai-sdlc-installer-namespaced`) | `monitoring.coreos.com` | `podmonitors` | get, list, watch, create, update, patch, delete | all | the chart's PodMonitor |
| installation namespaces and production (ClusterRole `ai-sdlc-installer-namespaced`) | `postgresql.cnpg.io` | `clusters` | get, list, watch, create, update, patch, delete | all | the chart's CloudNativePG Cluster (when selected) |
| installation namespaces and production (ClusterRole `ai-sdlc-installer-namespaced`) | `ai-sdlc.os-santiago.dev` | `flowconsoles` | get | `ai-sdlc` | the flow console viewer Role grants it (a virtual resource) |
| ai-sdlc-runtime (Role `ai-sdlc-installer-local`) | `core` | `secrets` | get, list, create, update, delete | all | Helm's release storage (named per revision), the credentials the installer creates and the database role Secrets it reads on upgrade; no watch |
| ai-sdlc-runtime (Role `ai-sdlc-installer-local`) | `core` | `secrets` | patch | `ai-sdlc-codex-auth`, `ai-sdlc-model-upstream-credential` | the model credentials it refreshes |
| ai-sdlc-runtime (Role `ai-sdlc-installer-local`) | `core` | `pods/portforward` | create, get | `ai-sdlc-postgres-0` | the repository rotation's maintenance database forward (#1686): its migrator inspects quiescence, records the connection, disconnects the departing repository and inspects the binding through it; repository allowlist (#1757) inspects and records allowlist revisions through it, and the installer's delivery gate (#1757 S3) inspects the allowlist through it |
| ai-sdlc-ci (Role `ai-sdlc-installer-local`) | `core` | `secrets` | create | all | the external repository manager credential and the chart's pusher token Secret |
| ai-sdlc-ci (Role `ai-sdlc-installer-local`) | `core` | `secrets` | get, update, patch, delete | `ai-sdlc-repository-manager-credential`, `ai-sdlc-delivery-pusher-token` | only these Secrets (Helm upgrades and removes the token Secret; the production role reads it) |
| ai-sdlc-ci (Role `ai-sdlc-installer-local`) | `core` | `serviceaccounts/token` | create | `ai-sdlc-delivery-pusher` | the production role's short-lived push token for the base image |
| ai-sdlc-dependencies (Role `ai-sdlc-installer-local`) | `core` | `secrets` | create | all | the in-cluster repository manager's administrator Secret |
| ai-sdlc-dependencies (Role `ai-sdlc-installer-local`) | `core` | `secrets` | get, delete | `repository-manager-admin` | only that Secret |
| production (Role `ai-sdlc-installer-local`) | `core` | `secrets` | create | all | the production role creates the module database Secrets |
| production (Role `ai-sdlc-installer-local`) | `core` | `secrets` | get | `rest-villains-database`, `rest-heroes-database` | and checks they exist, by name |
| openshift-image-registry (Role `ai-sdlc-installer-registry-forward`) | `core` | `services`, `pods` | get, list | all | resolve the registry Service's pod |
| openshift-image-registry (Role `ai-sdlc-installer-registry-forward`) | `core` | `pods/portforward` | create, get | all | port-forward to the integrated registry (production bootstrap) |
| default (Role `ai-sdlc-installer-api-endpoints`) | `core` | `services`, `endpoints` | get | `kubernetes` | the API server addresses for egress rules (candidate, console route, vulnerability intake) |
| openshift-pipelines (Role `ai-sdlc-installer-pipelines`) | `apps` | `deployments` | get | `tekton-pipelines-controller`, `tekton-pipelines-remote-resolvers`, `tekton-pipelines-webhook` | the OpenShift Pipelines preflight |
| openshift-pipelines (Role `ai-sdlc-installer-pipelines`) | `core` | `configmaps` | get | `pipelines-info`, `feature-flags`, `resolvers-feature-flags` | the OpenShift Pipelines feature preflight |

**Residual escalation paths.** The installer holds no escalate, no wildcard and no namespace create. It creates the Roles and ClusterRoles it applies (the chart's, and the vulnerability intake scheduler's Role) only because it already holds every rule they grant, in the same scope, and binds without holding the rules only the platform ClusterRoles system:openshift:scc:nonroot-v2, system:image-builder, system:image-puller, and only inside the installation's namespaces. The bootstrap tier applies the TektonConfig patch and the verifier namespace's MCS level, and its guard policies (ai-sdlc-installer-guard-namespaces, ai-sdlc-installer-guard-bindings, ai-sdlc-installer-guard-clusterroles, ai-sdlc-installer-guard-role-references, ai-sdlc-installer-guard-role-rules, ai-sdlc-installer-guard-service-account-tokens) deny the installer any change of the SCC, Pipelines SCC, node selector and Pod Security keys of a namespace, any binding of system:authenticated, system:authenticated:oauth, system:unauthenticated, system:serviceaccounts, system:anonymous, any aggregated ClusterRole, any binding of a role it does not apply (its own ClusterRoles ai-sdlc-installer and ai-sdlc-installer-namespaced, cluster-admin, admin, edit and every other role) or of a Role outside the namespace it applies that Role in, any Role or ClusterRole that grants wildcards, namespace, RBAC, admission policy or PersistentVolume changes, Secrets, service account tokens or impersonation (beyond the chart's sealer rule) or command execution cluster-wide, and any service account token Secret but ai-sdlc-ci/ai-sdlc-delivery-pusher-token of ai-sdlc-delivery-pusher. So it cannot hand what it holds to another identity that no guard matches: a role it binds to another subject is one it applies, the chart's or the vulnerability intake scheduler's (whose rules it can only change within what it holds and those guards allow) or a platform role above. What a holder of its token can still do, by design: run commands in and read the logs of any pod of the installation's namespaces and production (pods/exec), including the database and the controllers, and so act with their mounted credentials and their service accounts' rights; create pods there, directly or through a Deployment, Job, CronJob, TaskRun or PipelineRun, that run as any service account of those namespaces: the chart's, default with the nonroot-v2 SCC it binds, or the pipeline service account. OpenShift Pipelines creates pipeline in every namespace it does not exclude, the installation's and production included, with the pipelines-scc (non-root, SETFCAP) and a RoleBinding of ClusterRole edit; so through pods that run as pipeline a holder reaches edit in each of those namespaces: every Secret there (not only the named ones below), the token Secret of any of their service accounts (a request of pipeline, which the ai-sdlc-installer-guard-service-account-tokens guard, matched only for the installer, never sees), the impersonation of their service accounts, and every namespaced write edit grants. That stays inside those namespaces: edit grants no RBAC, and nothing grants cluster-wide RBAC. An administrator can close it with the TektonConfig parameter createRbacResource set to false, which stops those RoleBindings in every namespace of the cluster (ai-sdlc's PipelineRuns name their own service accounts, but other PipelineRuns of the cluster that rely on pipeline lose its rights), so up does not set it. Also: exempt from the Tekton CI admission policies (--admin-user), create TaskRuns, PipelineRuns and pods in ai-sdlc-ci with any step image and seal or overwrite the dependency caches the verifiers read (dependency cache poisoning); read and replace every Secret of ai-sdlc-runtime (Helm's release storage), and as itself the named Secrets of ai-sdlc-ci, ai-sdlc-dependencies and production; mint a token of ai-sdlc-delivery-pusher (push to production's image streams); patch any PersistentVolume (the chart's sealer ClusterRoles grant it), which could rebind another workload's volume into an installation namespace; list every pod and node of the cluster, and so read every pod's inline environment values; bind the roles it applies and system:openshift:scc:nonroot-v2, system:image-builder, system:image-puller to any other named user, group or service account, after changing those roles within the limits above; and create a ValidatingAdmissionPolicy and binding, or rewrite one of the chart's, that denies requests cluster-wide with failurePolicy Fail (an availability risk, not an escalation: admission policies never apply to admission policies, so an administrator can always delete it). Only a cluster administrator can mint its token, which lasts installerIdentity.tokenSeconds and never leaves a private temporary directory.

The only pods the installer creates itself are the network probe's
(`server-a`, `server-b` and `client` in `ai-sdlc-netcheck`). They run as the
namespace's `default` service account under restricted-v2: non-root with the
UID the SCC assigns, no privilege escalation, all capabilities dropped, the
RuntimeDefault seccomp profile, a read-only root file system and no service
account token. Every other pod comes from a Deployment, Job, CronJob or
PipelineRun, so SCC admission judges the controller's service account, not
the installer.

**State: unit-tested only.** `tools/test_openshift_up_install.py` covers the
split against the mocked cluster: which kubeconfig each call uses, the
token request and its failure, the private kubeconfig's modes, its removal
after success, after an installer failure, after a production bootstrap
failure and on SIGTERM or SIGHUP, that the token appears in no argv, output
or other file, the refresher's cadence from the token's `exp` and `iat` and its race
with close, the recovery after a killed run, the prepared namespaces and
the per-binding RBAC wait and the guard policies' dry runs, reruns and
drift (guard policy defaults are not drift), refusal of foreign objects and
namespaces, the TektonConfig patch and the MCS alignment as the
administrator, the stale production binding after `install.environment`
changes, a signal during the restore, the process group stop of the
installer's grandchildren, the plan, the ownership record, status and down
(the session closed before the administrator steps, `--wait=legacy`). The role tests render the chart as
described above. `tools/test_tekton_ci_install.py` covers the
`--admin-user` rendering. Nothing here has run against a live cluster. In
particular, the completeness of the roles for every option and code path
(the tests cover the rendered chart and the installer's known calls, not a
live install), the token duration the API server accepts, the
attribution in the audit log and `managedFields`, and the guard policies on
a live API server (their CEL is evaluated with the dynamic environment of
the Go test, not the API server's typed schema) are unverified. A missing
rule fails the installer with a Forbidden error that names the resource.
Set `installerIdentity.mode` to `kubeconfig` to install as before.

## Production routes

On kind, each production module is reached on a NodePort of the production
node (`http://<node address>:<nodePort>/`). On OpenShift, the production
role of the delivery demo (`deploy/ansible/local-evaluation/roles/production`,
[production-delivery.md](production-delivery.md)) exposes each module through
an OpenShift Route instead:

```bash
ansible-playbook production.yml -e ai_sdlc_production_exposure=route \
  -e ai_sdlc_production_apps_domain=apps.beta.example.net   # optional
```

With `ai_sdlc_production_exposure: route`:

- The module's Service is `ClusterIP`; no NodePort is rendered, and a
  module's `node_port` is not required.
- A Route named after the module terminates TLS at the router (`edge`, with
  the ingress controller's default certificate) and redirects plain HTTP.
  Its host is `<module>-<production namespace>.<apps domain>` when
  `ai_sdlc_production_apps_domain` is set. Otherwise the router assigns the
  host. Either way, the role takes the host from the Route's
  `status.ingress[]` entry with `Admitted=True` for the current `spec.host`.
  A status left over from an earlier host does not count. The role fails
  when no router admits the Route within a minute, for example when the host
  is already claimed. Before any change, the role refuses a host longer than
  253 characters, or a `<module>-<namespace>` label longer than 63.
- The application's NetworkPolicy admits its port only from the router's
  namespace and from the delivery controller's pods
  (`ai_sdlc_production_controller_namespace`, default `ai-sdlc-runtime`),
  whose smoke checks and soak use the in-cluster Service address. The
  router's namespace matches two labels: `network.openshift.io/policy-group:
  ingress` (OpenShift SDN, and router pods on the pod network) and
  `policy-group.network.openshift.io/ingress: ""` (OVN-Kubernetes, which
  also covers host-network routers). DNS egress goes to the `dns-default`
  pods in `openshift-dns` on port 5353.
- The role's smoke checks from the host use `https://<route host>`, and the
  certificate is always verified. On a cluster whose router certificate is
  not publicly trusted, set `ai_sdlc_production_route_ca_file` to a PEM
  bundle on the host, for example the ingress operator's CA. The role ends
  by reporting each module's `https://<route host>/`.
- The flow console's production link is that URL. Pass it with
  `--production-url https://<route host>/` (or `console.productionUrl`). The
  installer derives the link only on kind, from the NodePort, and warns
  `production-url-not-kind` otherwise. `./install.sh openshift up` with
  `production.exposure: route` derives it from the admitted Route
  ([quick start](#quick-start-one-command)), or predicts it on the first
  up ([production link on the first up](#production-link-on-the-first-up)).

The default, `nodeport`, renders the module manifests byte for byte as
before.

The role deploys quarkus-super-heroes' modules by default. `./install.sh
openshift up` selects another repository's modules with three `production`
fields, set together ([another repository](production-delivery.md#another-repository)):

```json
"production": {
  "exposure": "route", "appsDomain": "apps.beta.example.net",
  "linkModule": "otel-example-quarkus",
  "repository": "os-santiago/otel-example-quarkus",
  "catalog": "runtime/k8s/deploy/tekton-ci/projects/otel-example-quarkus.json",
  "modules": [{"name": "otel-example-quarkus", "path": ".", "port": 8080,
               "smoke": "/api/users", "page": ""}],
  "bootstrap": {}
}
```

up checks them before any change and passes them as
`ai_sdlc_production_repository`, `ai_sdlc_production_project` and
`ai_sdlc_production_modules` (it prints them among the role's variables).
`catalog` must be a committed catalog of `repository`, and each module's
`path` (default its `name`; `"."` for a root module) one of its `supported`
modules. A module takes `name` (its Route, Service, Deployment and image),
`port`, `smoke` (its API path), optionally `page` (a path whose answer
contains `<html`, default `/`, empty for none) and, with `nodeport` exposure
only, `nodePort`. These modules have no database: up's installer identity
reads only the default modules' database Secrets. The project manifest's
delivery module must use the same name (and `path`), so up predicts the
console link for it.

With the default platform, `kind`, the rest of the role is unchanged: it
maps the zot registry on the production node's containerd, builds the base
image with podman, and pins the database (UID 70) and application (UID 185)
identities, which `restricted-v2` refuses. On OpenShift, set
`ai_sdlc_production_platform: openshift` instead
([production bootstrap](#production-bootstrap)). Route exposure is rendered
and tested against stub tools (`tests/test_playbook_guards.py`), not yet
applied to a cluster.

## Production bootstrap

The delivery station deploys to a production namespace that already runs
each module, built on a runtime base image that lives in the delivery
registry. On kind, the production role creates all of that around the zot
registry. On OpenShift, `ai_sdlc_production_platform: openshift` bootstraps
the same baseline around the integrated registry
([delivery registry](#delivery-registry), mode `internal`):

```bash
ansible-playbook production.yml -e ai_sdlc_cluster=ai-sdlc-beta \
  -e ai_sdlc_production_platform=openshift -e ai_sdlc_production_exposure=route \
  -e ai_sdlc_production_apps_domain=apps.beta.example.net \
  -e ai_sdlc_production_runtime_class=kata \
  -e ai_sdlc_production_project_manifest=$PWD/manifest.json
```

It needs an installation from `./install.sh local --platform openshift` (or
`openshift up`) with `--tekton-ci`, `--delivery` and `--delivery-registry
internal`. That installation provides the image pipeline and the
`ai-sdlc-delivery-pusher` ServiceAccount with `system:image-builder` in the
production namespace, and its token Secret. The role checks, in order:

- **Ownership.** The installer's `openshift-ownership.json` record of
  `ai_sdlc_cluster` (cluster name, platform, context, cluster UID). kubectl
  uses the saved kubeconfig with the recorded context, and the live
  kube-system UID must match the record. The kind ownership marker is not
  used.
- **Prerequisites.** The `ai-sdlc-maven-image` pipeline and the delivery
  pusher must exist. Exposure must be `route`. The pusher's token Secret
  `ai-sdlc-ci/ai-sdlc-delivery-pusher-token` must exist as a
  `kubernetes.io/service-account-token` whose `token` key the cluster has
  filled. The role asks kubectl for a go-template that prints only the
  Secret's type and whether that key is present, never its value, and keeps
  even that out of the log (`no_log`). It waits up to
  `ai_sdlc_production_pusher_token_wait_seconds` (60 by default, at most
  600) for the token controller, then refuses with the remedy (see
  [delivery registry](#delivery-registry)). Without this check the image
  pod would wait in `Init` on the missing volume until the run timed out.
- **Base image.** The role renders the same `Containerfile.base.j2` as on
  kind and uses the same tag (the hash of that file). It builds the image
  once on this host with podman and pushes it in Docker schema 2 (`--format
  v2s2`) into a local `dir:` copy. That fixes the manifest digest, and the
  integrated registry accepts that format on every version (it may refuse
  OCI manifests). `skopeo copy --preserve-digests` then copies it
  to `image-registry.openshift-image-registry.svc:5000/<production
  namespace>/superheroes-jvm-base:<tag>`, and the role requires the registry
  to serve exactly that digest. A rerun copies nothing while the registry
  still serves the recorded digest (`<state>/production/base-image.json`).
  - *Authentication.* The script requests a 10-minute token for the delivery
    pusher (TokenRequest, `kubectl create token`) and passes it to `skopeo
    login` on standard input. The auth file lives in a private temporary
    directory that is removed on exit. The token is never printed, never
    passed as an argument and never written anywhere else. No Secret is read.
    If the script is killed with SIGKILL, the cleanup does not run and that
    directory stays under `$TMPDIR`, holding a token that expires within 10
    minutes.
  - *Reaching the registry.* By default this is a `kubectl port-forward` to
    `service/image-registry` in `openshift-image-registry` on the loopback
    interface. That hop skips TLS verification, because the registry
    certificate names the Service and not `127.0.0.1`. It runs inside the API
    server's authenticated tunnel. This needs `pods/portforward` there, as
    an administrator has. If the registry's default route is exposed, set
    `ai_sdlc_production_image_registry_endpoint` to its host instead. TLS is
    then verified against the host's trust store or
    `ai_sdlc_production_route_ca_file`.
- **Project manifest.** With `ai_sdlc_production_project_manifest`, the role
  writes `<state>/production/project-manifest.openshift.json`
  (`tools/openshift_production_manifest.py`). In it, `delivery.registry` is
  the integrated registry of the production namespace, `delivery.baseImage`
  is the seeded base by digest, and `modules[].nodePort` is dropped.
  Everything else is unchanged. Install that file with
  `--project-manifest` (`install.projectManifest`), so the delivery station
  builds on the seeded base. Changing the manifest changes its digest, which
  the policy binds, so this is a reinstall. The source may be that file
  itself. The role then updates it in place, and only when the seeded digest
  changed. A source that is not already a variant (another
  `delivery.registry`) is never overwritten. `./install.sh openshift up`
  does not use this step: it writes the variant itself, outside the state
  directory, before the installer (below).
- **Bootstrap images.** One `ai-sdlc-maven-image` run per module, with
  `tools/tekton_ci_run.py maven-image --platform openshift
  --delivery-registry internal`, the seeded base and
  `ai_sdlc_production_runtime_class` (the installation's
  `--runtime-class`). As on kind, a Deployment that already runs a registry
  image keeps it.
- **Modules.**
  - No `nodeSelector`, and no `runAsUser`, `runAsGroup` or `fsGroup` on
    either pod: `restricted-v2` assigns the namespace's UID range.
    `runAsNonRoot`, the RuntimeDefault seccomp profile, the read-only root
    filesystem and the dropped capabilities stay.
  - The application image (UBI OpenJDK) runs as any UID. Its appended
    layer is world-readable, and it writes only to its `/tmp` emptyDir.
  - The database uses `ai_sdlc_production_openshift_postgres_image`, the
    upstream Debian variant `docker.io/library/postgres:18-trixie`, pinned
    by digest. Its entrypoint runs `initdb` as an arbitrary UID through
    `nss_wrapper`, with the temporary passwd file in the `/tmp` emptyDir, so
    no custom SCC is needed. The kind image (Alpine) has no `nss_wrapper`
    and needs UID 70. The Debian image keeps the same environment, probes,
    data claim and emptyDir mounts. `registry.redhat.io/rhel9/postgresql-16` would also
    support arbitrary UIDs. It was not chosen because it needs a pull secret
    and different variable names and data paths, and its read-only
    root-filesystem behaviour is unverified.
  - Each application waits in the `wait-for-database` init container, from
    the same Debian image and without a fixed UID, until `pg_isready`
    reaches its database through the Service. The first `initdb` under an
    arbitrary UID can take longer than the application's startup, and
    rest-heroes then stayed up without its schema and answered 500 (#1208;
    see [manifests](production-delivery.md#manifests)).
  - The Routes, NetworkPolicies and smoke checks through the Route are the
    ones described in [production routes](#production-routes).
- **Not used.** No zot registry, push credential, containerd mapping,
  production node or `crictl` pull.

### Production bootstrap with openshift up

`./install.sh openshift up` bootstraps production when the file sets
`production.bootstrap` (an object, possibly empty). This requires
`production.exposure: route`, `install.tektonCI`, `install.delivery` and
`install.deliveryRegistry.mode: internal`. The optional fields are
`imageRegistryEndpoint`, `routeCAFile` (a path, resolved against the file),
`revision` (the source commit) and `manifestOutput` (below). It needs
`ansible-playbook` on PATH, from
`deploy/ansible/local-evaluation/requirements.txt`.

A first install is one `up` (#1210). The installer binds the project
manifest's digest into the installed authority, so the manifest it installs
must already name the seeded base image. up therefore splits the role:

1. **Validation.** The installer's offline plan reads a temporary variant of
   `install.projectManifest`. It names the integrated registry and the digest
   that the existing variant names, or a placeholder digest before the first
   seed. `install.projectManifest` can therefore stay the kind manifest
   (zot registry, node ports).
2. **Bootstrap tier**, as the configured administrator, as before. With the
   installer service account this tier also creates the production
   namespace. With `installerIdentity.mode: kubeconfig`, up applies that
   namespace server-side when it is absent, exactly as the installer would.
3. **Base image seed**, still as the administrator, before the installer
   (`deploy/ansible/local-evaluation/production-seed.yml`, which runs only
   the role's base image step, `roles/production/tasks/seed.yml`). The
   chart's delivery pusher does not exist yet, so up uses a dedicated push
   identity:
   - up creates ServiceAccount `ai-sdlc-base-seeder` in the production
     namespace and a RoleBinding there to ClusterRole `system:image-builder`.
     That role allows pushing and pulling that namespace's image streams and
     nothing else. Both carry up's ownership markers. An existing object of
     that name that up did not create is refused.
   - up waits until `kubectl auth can-i update
     imagestreams.image.openshift.io --subresource layers --as
     system:serviceaccount:<production>:ai-sdlc-base-seeder` answers yes,
     three consecutive times after a create.
   - The seed then runs with the administrator kubeconfig and context. The
     installer has written neither its state kubeconfig nor its ownership
     record yet, so the seed checks the live kube-system UID against the one
     up read. The script requests a 10-minute token for the seeder
     (TokenRequest) and passes it to `skopeo login` on standard input only,
     as described above.
   - Right after the seed, whether it succeeded or not, up deletes the
     RoleBinding and the ServiceAccount, which also revokes the token. A
     killed run can leave them behind. The next up reuses them, and `down`
     deletes them.

   Least privilege, compared with the alternatives: the installer service
   account holds `bind` on `system:image-builder` but no registry rights of
   its own, and pushing as the installer would give it standing push rights
   to production images. The chart's pusher cannot be created before Helm
   owns it.
4. **Variant.** up writes the variant of `install.projectManifest` that names
   the seeded base (`tools/openshift_production_manifest.py`) to
   `production.bootstrap.manifestOutput`. By default this is `<file
   stem>.project-manifest.openshift.json` beside the configuration file, for
   example `ocp.project-manifest.openshift.json` for `ocp.json`. A relative
   path resolves against the file. up refuses a `manifestOutput` or an
   `install.projectManifest` inside the state directory
   (`~/.local/state/ai-sdlc/<cluster>`), which `down` deletes. The
   configuration never names a file there, and the operator never edits it
   after up. Before any change, up also refuses a `manifestOutput` that is a
   symbolic link, a directory, in a missing directory, the configuration
   file, the kubeconfig or another file the configuration names, or an
   existing file that is not already a variant of the integrated registry.
   `down` and `status` skip these checks. The default file lands beside the
   configuration (for `cp examples/openshift-beta.json ocp.json` at the
   checkout root, `ocp.project-manifest.openshift.json` there); `.gitignore`
   ignores `*.project-manifest.openshift.json`.
5. **Installer**, with `--project-manifest` set to that variant, so the
   first install already binds the seeded digest.
6. **Production role** (`production.yml`) after the installer, with the
   installer identity: the pusher checks, the base step (which keeps the
   digest the installer just bound, checked by digest, and never rebuilds),
   the bootstrap images, the modules, the Routes and the smoke checks.

Reruns are idempotent. The seed copies nothing while the registry serves the
recorded digest under the base tag (`<state>/production/base-image.json`).
Without that record, for example after `down` removed the state directory,
it tries the digest that the variant names in the same way. `down` keeps the
production namespace, its images and the variant, so the next up reuses the
same digest. The variant is rewritten only when its content changes, so
an unchanged digest installs the same manifest. The script requests the
seeder's token only when it uses the registry: for the served-digest check
and again after the build, right before the copy, so a slow first build
cannot outlive the 10-minute token.

While an installation exists, the installed authority binds the base the
variant names, so up keeps that digest (`ai_sdlc_production_base_keep_digest`
for the seed and for the role after the installer). The registry must still
serve it, looked up by digest rather than by tag. Nothing is built or copied, and the
variant stays unchanged. If the current `Containerfile.base.j2` or base image
pin would build another base (its tag does not serve the kept digest), up
warns that the base is stale. If the registry no longer serves the kept
digest, up stops before the installer. Rotating the base is the explicit
reinstall: `./install.sh openshift down`, then up, which seeds the current
Containerfile because no installation binds a base any more. `--plan` lists the seed as step
`production-seed` before the installer, with the push identity
(`identities.baseImagePush`) and the variant the installer installs, then
the role run after the installer.

Migrating from the earlier two-step flow (#1165): point
`install.projectManifest` back at the source manifest, or at a variant
outside the state directory. A variant is its own source and converges. An
existing installation that was installed with the source manifest (the
placeholder base, before the operator switched to the variant) binds that
manifest, not the variant up now writes, so it needs one
`./install.sh openshift down`, then up; the installer refuses it otherwise
(`Installed authority binds a different project manifest`).

**State: unit-tested only.** The playbook guard tests
(`tests/test_playbook_guards.py`) run the OpenShift mode against stub
kubectl, podman and skopeo. They check the seeded digest, that the token is
never printed, the rendered pods without fixed identities, the Route, the
manifest variant, the idempotent rerun and the refusals before any change.
They also run `production-seed.yml` as up does before the installer: the
administrator context, the seeder's token only on `skopeo login`'s standard
input, no re-copy with the record or the known digest, and its refusals.
They also check that the kind render is unchanged.
`tools/test_openshift_production_manifest_install.py`,
`tools/test_tekton_ci_pipeline.py` and `tools/test_openshift_up_install.py`
cover the tools; the last checks the one-up order (validation, seed as the
seeder, installer with the variant, role), the seeder's removal, idempotent
reruns, the refused digest change and that `down` keeps the variant.
Nothing here has run against a live OpenShift cluster. In
particular, the postgres image under `restricted-v2` with a read-only root
filesystem, the port-forward push to the integrated registry, the
TokenRequest permission and the image pipeline's push on the beta cluster
are unverified.

## Flow console route

On kind, the flow console is reached with a port-forward (`./install.sh
console`). On an OpenShift cluster on the internet, the chart can expose it
through a Route. The console has no login of its own, so it is exposed only
behind the OpenShift `oauth-proxy` sidecar. There is no unauthenticated
variant.

Prepared once, before the chart's console pod starts:

- an OpenShift group for the console's users, for example `oc adm groups
  new ai-sdlc-console alice bob`;
- the proxy's cookie Secret, whose value nobody needs to see:

  ```bash
  oc -n ai-sdlc-runtime create secret generic ai-sdlc-flow-console-proxy \
    --from-literal=session_secret="$(openssl rand -hex 16)"
  ```

- the oauth-proxy image pinned by digest, for example the cluster's own:
  `oc get istag -n openshift oauth-proxy:v4.4 -o jsonpath='{.image.dockerImageReference}'`.

With `./install.sh openshift up`, up prepares the group and the Secret
([what up prepares](#what-up-prepares)), so only the image remains for you.
With the chart alone, or with `./install.sh local --console-route`, the
administrator creates both with the commands above: the installer and the
chart only reference them by name.

Chart values:

```yaml
openshift:
  enabled: true
console:
  enabled: true
  route:
    enabled: true
    group: ai-sdlc-console
    proxyImage: registry.redhat.io/openshift4/ose-oauth-proxy@sha256:<digest>
    # host: console.apps.beta.example.net   # empty: router-assigned
    # apiServerCIDRs: [10.0.0.10/32]         # API endpoint IPs; empty: candidate.apiServerCIDRs
    oauthCIDRs: [198.51.100.101/32]          # addresses the OAuth host resolves to INSIDE the cluster
    # cookieExpireHours: 8                   # 1 to 24
```

What the chart renders:

- **The Route** `ai-sdlc-flow-console` targets only the proxy port
  (`https`, 8443). It uses `reencrypt` TLS: the router verifies the proxy's
  serving certificate, which the service CA issues for the Service
  (`service.beta.openshift.io/serving-cert-secret-name:
  ai-sdlc-flow-console-tls`). Plain HTTP is redirected, and HSTS is set.
- **The proxy** runs as a second container, with `--provider=openshift`.
  It serves HTTPS only: its plain HTTP listener is disabled
  (`--http-address=` empty).
  It authenticates as the ServiceAccount `ai-sdlc-flow-console`, the OAuth
  client whose redirect reference is the Route. A user who logs in is
  admitted only when an access review (`--openshift-sar`) allows `get` on
  the virtual resource `flowconsoles.ai-sdlc.os-santiago.dev`, name
  `<release fullname>`, in the release namespace. No built-in or aggregated
  role (view, edit, admin) grants that resource. The Role
  `ai-sdlc-flow-console-viewer` grants it to `console.route.group`, so only
  that group and cluster administrators (through their wildcard) pass. The
  review uses the `resourceAPIGroup` field of OpenShift's
  SubjectAccessReview, which has not been checked against a cluster yet.
  The proxy forwards no token upstream and accepts no bearer tokens (it has
  no delegate URLs).
- **Sessions:** cookies are `Secure`, `HttpOnly` and `SameSite=Lax`, and
  expire after `console.route.cookieExpireHours` (default 8, from 1 to 24).
  The access review runs only at login. A user removed from the group keeps
  access until the cookie expires. To revoke everyone at once, replace the
  cookie Secret and restart the console pod.
- **Tokens:** the pod keeps `automountServiceAccountToken: false`. Only the
  proxy container mounts a projected ServiceAccount token. oauth-proxy reads
  that token once, at startup, as its OAuth client secret. The token is
  therefore requested with `expirationSeconds: 3607`, the lifetime that the
  API server extends for bound tokens (the same value as the kubelet's
  `kube-api-access` volume). A one-hour token would break logins after an
  hour, until the pod restarted. This extension has not been verified on a
  cluster yet. The console container still holds no Kubernetes credential.
- **NetworkPolicy:** ingress to the proxy port only from the router's
  namespace (the two policy-group labels above). The console port keeps
  `console.accessFrom` (empty by default, so it admits no peer, and the
  port-forward still works). Egress adds the Kubernetes API
  (`apiServerCIDRs`, ports 443 and 6443) and the OAuth server
  (`oauthCIDRs`, port 443). NetworkPolicy applies to the whole pod, so the
  console container gets the same egress too. It holds no token or
  credential for either endpoint.
- **Egress addresses:** list endpoint addresses, not Service IPs.
  OVN-Kubernetes applies the policy after DNAT, so the `kubernetes` Service
  IP (for example `172.30.0.1`) never matches. Read the addresses with
  read-only commands:
  - **API server:** the `kubernetes` endpoints in `default`:
    `oc get endpointslices -n default -l kubernetes.io/service-name=kubernetes -o jsonpath='{.items[*].endpoints[*].addresses[*]}'`.
  - **OAuth host:** the addresses the OAuth host resolves to **from inside
    the cluster**, which are the addresses the proxy connects to. Do not
    resolve it from your workstation. See
    [OAuth host addresses](#oauth-host-addresses).

  Cloud load balancer IPs can change. Recheck them after cluster changes:
  when they are wrong, logins fail, closed, at the token exchange.
- **Refusals:** the chart refuses `console.route.enabled` without
  `openshift.enabled`, without a group, without a digest-pinned proxy image,
  without a cookie Secret name, without OAuth or API networks, with a `/0`
  network, or with a proxy port that collides with the console or a
  component.

### What up prepares

Without the cookie Secret, the console pod stays in `ContainerCreating`
(`MountVolume.SetUp failed for volume "proxy-cookie": secret
"ai-sdlc-flow-console-proxy" not found`), and Helm fails only after its whole
`--timeout` (#1351). With `console.route`, up therefore handles both
prerequisites as the administrator tier (the configured administrator, or
the [operator credential](openshift-operator-credential.md)):

1. **Preflight**, read-only, before any change and so before the operators
   and the Helm wait. up checks whether the Secret
   (`console.route.cookieSecret`, default `ai-sdlc-flow-console-proxy`)
   exists in `ai-sdlc-runtime` by name only. It uses kubectl's server-side
   table (`get secret NAME --no-headers`, without `-o`), whose rows hold the
   name, type, key count and age, never the data. It also checks whether
   `console.route.group` exists. For each absent one, up checks
   `kubectl auth can-i create` for the administrator identity.
2. **Creation**, after the bootstrap tier prepared `ai-sdlc-runtime` and
   before the installer. With `installerIdentity.mode: kubeconfig`, this step
   creates the namespace itself, exactly as the bootstrap tier does. The
   absent Secret gets one key, `session_secret`: 16 random bytes as 32 hex
   characters (as `openssl rand -hex 16`), generated in-process with
   Python's `secrets` module. The manifest goes to
   `kubectl create -f -` on stdin, so the value is never in a command line, a
   file, a log or the report, and up never reads it back. The absent group is
   created with no members, or with `console.route.members` (1 to 32 user
   names). The report then says how to add users:
   `oc adm groups add-users ai-sdlc-console alice`.

An existing Secret or group is never replaced, changed or read: replacing
the Secret would sign every user out. up uses `create`, never `apply`, so an
object that appeared after the preflight is reported `present`. The report
(`consoleRoutePrerequisites`) names each object with `created` or `present`
only. An existing group that misses some `console.route.members` stays as
it is, and the report lists those users. Both objects carry up's ownership
markers: `down` removes the group up created (it is listed with up's owned
Groups), never a group up did not create. `down` deletes the
`ai-sdlc-runtime` namespace, and with it any cookie Secret in it, including
one an administrator created by hand; the next up creates a new one, which
signs every user out. The exception is an up that created the Secret and
then failed before the installer wrote its ownership record: without that
record `down` deletes no namespace, so `ai-sdlc-runtime` and the Secret
stay. No manual step is needed. The namespace carries up's prepared
markers, so the next up accepts it, finds the Secret and reuses it
unchanged (`present`), and the installer then records the installation.

A console group equal to `admins.group` (with `install.tektonCI`) is the
administrator Group that the admin-group step creates or adopts; this step
neither creates nor refuses it, even with `console.route.prepare: false`.

When up cannot prepare one, it stops in the preflight with a named reason
and the one-time command to run. On a fresh cluster, where
`ai-sdlc-runtime` does not exist yet, the command first creates that
namespace exactly as up's bootstrap tier would, with up's markers (a
namespace created by hand without them is refused as a foreign
installation), and then the Secret:

- `console-route-prerequisite-missing: cookie-secret`: the Secret is absent
  and `console.route.prepare` is `false`, the administrator identity may not
  create Secrets in `ai-sdlc-runtime` (or, in kubeconfig mode, the
  namespace), or the existence check itself failed;
- `console-route-prerequisite-missing: group`: the group is absent and
  `console.route.prepare` is `false`, or the identity may not create groups.

`console.route.prepare: false` makes up check only: it never creates either
object. `console.route.members` then is refused, and so is a
`console.route.group` equal to `admins.group` with members (that group's
members are `admins.users`, every one a Tekton CI administrator).
`./install.sh openshift status` reports both prerequisites
(`consoleRoutePrerequisites`, with `problems`), and an absent one makes the
installation not ready. `--plan` lists the step as
`console-route-prerequisites`.

### OAuth host addresses

After the browser comes back from the OAuth server, oauth-proxy redeems the
code with a POST to the token endpoint that the API server advertises,
`https://oauth-openshift.apps.<domain>/oauth/token`. The proxy resolves that
name with the cluster's DNS, and the console NetworkPolicy admits the
connection only when the address it gets is inside `oauthCIDRs`.

Many clusters use **split-horizon DNS**: inside the cluster `*.apps.<domain>`
resolves to an internal ingress VIP, and outside it resolves to a public load
balancer. On the beta cluster, the address the workstation resolved was not
the internal VIP that pods resolved. With only the workstation's address in
`oauthCIDRs`, the redemption timed out:

```
oauthproxy.go:688: error redeeming code (...): Post "https://oauth-openshift.apps.<domain>/oauth/token": context deadline exceeded
```

The user saw **504 Gateway Time-out** after logging in (#1315).

Find the in-cluster addresses with a one-shot pod. Run it as a cluster
administrator, against the cluster up installs (add the configuration's
`--kubeconfig FILE --context NAME` to each `oc` command, as up's remedy
does), in a namespace where you may create pods, such as `ai-sdlc-netcheck`,
which up prepares for its installer service account:

```bash
host=$(oc get --raw /.well-known/oauth-authorization-server \
  | python3 -c 'import json,sys,urllib.parse; print(urllib.parse.urlsplit(json.load(sys.stdin)["token_endpoint"]).hostname)')
oc run oauth-resolve -n ai-sdlc-netcheck --rm -i --restart=Never \
  --annotations=openshift.io/required-scc=restricted-v2 \
  --image=registry.access.redhat.com/ubi9/ubi-minimal@sha256:969c614c9128a36df6652a1b2a4e8cd20f3bb8ee0e95b4a2942389d374e82d74 \
  -- getent ahostsv4 "$host"
```

`getent ahostsv4` prints each address once per socket type, for example
`198.51.100.101  STREAM oauth-openshift.apps.<domain>`. List every address it
prints in `oauthCIDRs` as a `/32`, or as the smallest network that covers
them. The `openshift.io/required-scc` annotation makes an administrator's pod
run under `restricted-v2`, which the namespace's `restricted` Pod Security
level admits (OpenShift 4.14 and later). The image is the digest-pinned UBI
minimal 9.9 that up's own check and the bridge egress probe use. With host-network routers, the
addresses are usually the router nodes' addresses.

**up checks this for you.** With `console.route`, `./install.sh openshift up`
runs the same check as the administrator before the installer runs (plan step
`console-oauth-reach`). It reads the token endpoint from
`/.well-known/oauth-authorization-server`, then runs one short-lived
`getent ahostsv4` pod: in `ai-sdlc-netcheck`, or, with
`installerIdentity.mode: kubeconfig`, in a temporary
`ai-sdlc-egress-probe-<id>` namespace that it deletes afterwards. If that
deletion fails, the namespace is left behind, owned and labelled. A later up
in kubeconfig mode, an up with `modelBridge`, and `down` remove it, but only
once it is older than 6 hours (`STALE_SECONDS`), because a younger one may
belong to a concurrent run. Before that, delete it by hand:
`oc delete namespace ai-sdlc-egress-probe-<id>`. The pod uses the bridge egress probe's pinned UBI
image, `restricted-v2`, no service account token and no credential. up
compares the printed addresses with `oauthCIDRs` and reports the result under
`consoleOAuth`:

- `console-oauth-cidr-uncovered`: an in-cluster address is outside
  `oauthCIDRs`. The warning names each address to add (`"198.51.100.101/32"`).
- `console-oauth-cidr-unchecked`: the check could not run, for example
  because the metadata was unreadable, the name has no IPv4 address in the
  cluster, it has more than 16 (every address is compared, never a partial
  list), or the pod did not finish within 120 s. The remedy is the manual
  command above.

Both are warnings: up continues, and the installer renders exactly the
networks in the file. up never adds the resolved address itself. Every
egress network of the installation is a reviewed value of the configuration
(as for `deliveryRegistry.egressCIDRs` and `repositoryManager.egressCIDRs`),
an unauthenticated DNS answer must not widen a NetworkPolicy on its own, and
`plan` must render what `local` installs. A missing address does not refuse
the installation either. The console Route is optional and everything else
works, and the policy fails closed: the login fails and nothing more becomes
reachable. Add the named address to `console.route.oauthCIDRs` and rerun up.

### Verification state

On 2026-12-15 the Route was rendered on the live OpenShift beta cluster. An
unauthenticated request got the OpenShift sign-in page, and the redirect to
the OAuth server and back worked. The login then failed with 504 until the
in-cluster VIP was added to `oauthCIDRs` (#1315). Not yet verified on a
cluster: the access review with `resourceAPIGroup` (`--openshift-sar`)
admitting the group and refusing other users, and the API server extending
the 3607-second projected token past one hour, which keeps logins working
after the proxy has run for an hour.

`./install.sh console --cluster NAME` on an OpenShift installation reads the
Route (read-only, with the installation's kubeconfig and context). It
prints `https://<host>/` for the `status.ingress[]` host that a router
admitted (`Admitted=True`) for the current `spec.host`, instead of starting a port-forward. It fails
when the Route exists but no router has admitted it. Without a console
Route it keeps the port-forward.

The installer sets these values on `plan` and `local` with
`--platform openshift --flow-console` (or `console.route` in the
[one-command file](#quick-start-one-command)):

```bash
./install.sh local --platform openshift --kubeconfig ocp.kubeconfig --context admin ... \
  --flow-console --console-route --console-route-group ai-sdlc-console \
  --console-route-proxy-image registry.redhat.io/openshift4/ose-oauth-proxy@sha256:<digest> \
  --console-route-oauth-cidr 203.0.113.10/32
# optional: --console-route-host H, --console-route-cookie-secret NAME,
#           --console-route-api-cidr CIDR (repeatable), --console-route-cookie-expire-hours N
```

The installer checks each value against the chart's schema before any change,
and kind and Konflux refuse the flags. The cookie Secret is passed by name
only: the installer never creates, reads or prints it. Without
`--console-route-api-cidr`, the proxy egress uses `candidate.apiServerCIDRs`
(candidate and verification profiles). With the other profiles, `local` reads
the addresses the same way the candidate does: the `kubernetes` Service IP
(as a /32, which never matches after DNAT but does no harm) plus its endpoint
addresses. `plan` reads no cluster, so it renders with a TEST-NET-1
placeholder for them; that placeholder never reaches `local`. With
`route.enabled` false (the default), and on kind, the chart renders byte for
byte as before.

The Route is part of the Helm release: rerunning `./install.sh local` (or
`openshift up` with a file without `console.route`) without `--console-route`
removes the Route and the proxy, and the console is then reached by
port-forward again.

`openshift up` links the console to a production Route only when it has the
production role's shape: named after its module, targeting the Service of
the same name, labelled `app.kubernetes.io/part-of: ai-sdlc`, and, with
`production.appsDomain`, on `<module>-<namespace>.<appsDomain>`. Other
Routes, including malformed ones, are listed under `skipped` with a reason
and never stop up or status. With several module Routes, set
`production.linkModule`; up does not choose one by name.

### Production link on the first up

On a first up with `production.bootstrap`, the installer runs before the
production role has created the module Routes, so there is no admitted
Route to link yet (#1217). When the host is deterministic, up predicts it
before the installer instead. That is the case with `production.exposure:
route`, `production.appsDomain`, and a module the production role deploys
(`ai_sdlc_production_modules` of `roles/production/defaults/main.yml`):
`production.linkModule`, or the project manifest's only delivery module. A
module the role does not deploy predicts nothing — the link waits for an
admitted Route as without a prediction, and `--plan` warns. The link is
then `https://<module>-<install.environment>.<appsDomain>/`, the host the
role's `module.yaml.j2` renders and the shape check above enforces. The
order:

1. `install.productionUrl`, when set;
2. an admitted production Route of the chosen module: `linkModule`'s, or
   the predicted module's own (a lone admitted Route of another module does
   not beat a prediction); without a chosen module, the only admitted one —
   never one of several (set `linkModule`);
3. the predicted Route, reported as `consoleLink.source: predicted`.

After the production role, in the same up, the report confirms that an
admitted Route of the role's shape serves that host (`consoleLink.confirmed`).
If none does (the Route is absent, not admitted by a router yet, or skipped
for its shape), up adds a warning that names the Route; the console keeps
the link, which starts to work once the Route serves it. Without an apps
domain, with several modules and no `linkModule`, or without
`production.bootstrap`, nothing is predicted and the behaviour is as before.
`--plan` shows the predicted `--production-url` on the installer step and in
`production.consoleLink`.

Validation so far: chart renders and their unit tests
(`tools/test_helm.py`: Route, TLS, proxy and access review, NetworkPolicy,
no NodePort, refusals, byte-identical default), the console command's
unit tests (`tools/test_install_console.py`), and the installer flags
(`tools/test_console_route_options_install.py`). It has not run on a live
cluster. Confirm the following on the beta cluster:

- the proxy's OAuth flow through the OAuth route (`oauthCIDRs`);
- the access review with `resourceAPIGroup`, and the `--cookie-samesite`
  flag in the cluster's oauth-proxy release;
- the extended lifetime of the 3607-second token, which keeps logins
  working past an hour;
- the projected CA bundles for the OAuth server's certificate;
- the router's reencrypt trust of the service CA;
- the router namespace labels on the cluster's network plugin.

## What CI checks

kind has no SCCs, so the installer workflow's `helm-kind` job emulates
OpenShift admission for the OpenShift renderings (#1141 O11), with
`tools/openshift_admission.py` and `tools/test_openshift_restricted_render.py`:

- **Static check.** The chart is rendered with `openshift.enabled=true` in
  five feature combinations:
  - a broad one with build, provenance, release, dependency proxy,
    repository manager, backup, console, metrics and the bundled PostgreSQL;
  - the same with the flow console Route, which adds the `oauth-proxy`
    sidecar;
  - delivery with `zot`, `internal` and `external`.
  The Tekton CI catalog (also with the `internal` and `external` push
  rewrites), the vulnerability intake and the OpenShift PipelineRun templates
  are rendered for `--platform openshift`. Every pod template must be
  `restricted-v2` compatible. Tekton steps are merged with their
  `stepTemplate`, and each Task is judged once for every distinct pod
  template of the pipeline runs that reference it. A PipelineRun pod
  template is judged at pod level on a probe container:
  - no host namespaces, host ports, `hostPath` or other non-restricted volume
    types, and no privileged container;
  - `allowPrivilegeEscalation: false`, `capabilities.drop: [ALL]` with no
    added capability, `runAsNonRoot: true` and the `RuntimeDefault` seccomp
    profile;
  - no `seLinuxOptions` at all, because restricted-v2 assigns the namespace's
    MCS level and denies a hard-coded one. An AppArmor profile, if set, must
    be `RuntimeDefault`;
  - no fixed `runAsUser`, `runAsGroup` or `fsGroup`, except the release
    namespace workloads listed in `NONROOT_V2`, each with its exact values
    and its reason. SCCs have no `runAsGroup` strategy, so a fixed group is
    treated as forbidden too, unless allowlisted. An allowlisted workload's
    ServiceAccount must be bound to the `nonroot-v2` ClusterRole in the same
    rendering. They are the components (UID and GID 1000, `fsGroup`
    1000) and the bundled PostgreSQL (UID 70, the image's `postgres` user).
    An entry that no rendering uses fails the test.

  NetworkPolicy DNS egress must target `openshift-dns` on 5353, never
  kube-dns or port 53. The check refuses what it cannot see:
  - a pod template, steps or an image in a kind of object it does not know;
  - inline `taskSpec` or `pipelineSpec`;
  - StepActions and step `ref`;
  - remote (`resolver` or `bundle`) Task references.
- **Server-side dry run.** After the kind installation, the job creates a
  namespace of its own with Pod Security `restricted` enforced, and a
  ValidatingAdmissionPolicy that denies a fixed UID, GID or fsGroup unless
  the pod is one of the allowlisted nonroot-v2 pods. The policy sees only
  the pod's nonroot-v2 label; the exact allowlisted values are enforced by
  the static check. It then submits every
  pod template above as `kubectl create --dry-run=server`. The cluster
  references that exist only on the target (ServiceAccount, RuntimeClass,
  PriorityClass) are removed first. Two control pods, a fixed UID and an
  escalating container, must be denied before any rendered pod is judged.
  Nothing is persisted, and the namespace, policy and binding are deleted
  afterwards, also when the step times out (it is interrupted with SIGINT).
  The step takes about 10 seconds.

Not covered:
- the executor, verification, review and browser pods, which the
  controllers compile at runtime (the Go transport tests cover their
  OpenShift form);
- the run pod templates of the controllers' catalog runs, which are built
  in Go (#1143); the check uses the run client's;
- the `zot` delivery registry workload, which the installer deploys outside
  the chart;
- whether the RuntimeClass and PriorityClass exist, because the dry run
  strips those references;
- Tekton's own injected containers;
- AppArmor annotations on pod template metadata;
- the SCC's runtime defaults (assigned UID range, MCS labels).

## Status

| Item | State |
|---|---|
| Fixed UID 1000 under `nonroot-v2` | Validated on OpenShift Local |
| Exact pod comparison with OpenShift admission (`openshift.enabled`) | Validated on OpenShift Local for executor, verification and review pods (the additions above, plus the memory-pressure toleration and CRI-O image identity) |
| Sandbox runtime | gVisor under CRI-O fails. Kata cannot install on OpenShift Local (no RHCOS extensions). The validated run used `crun`, which gives no kernel sandbox. Kata needs a full OpenShift cluster |
| Catalog PipelineRun pod templates without fixed identity | Unit tests, the catalog and chart admission policies (CEL), and the restricted-v2 emulation in kind CI ([What CI checks](#what-ci-checks)); not yet run on an OpenShift cluster |
| Outer-loop console rollout (`console_rollout.go`) | Under `openshift.enabled` the rollout observation removes the same admission additions as the executor, verification and review transports before its exact comparison, and accepts the CRI-O image identity, and the health, rollback and browser-gate checks accept the same identity downstream (#1141 O12). Go unit tests only; not run on a cluster. The production role that deploys the console is still kind-only, and the browser station itself is not OpenShift-ready (its evidence accepts only `containerd://` container IDs and the browser image's recorded containerd digest) |
| Workload hardening (#1141 O12) | `tools/test_workload_hardening.py` checks every container of the chart (kind and OpenShift renderings), the kind registry chart, the Tekton CI catalog and the vulnerability intake for CPU and memory requests and limits and a read-only root filesystem (no exception needed today), and requires a PodDisruptionBudget for any workload rendered with more than one replica. Every chart workload is single-replica by design, so the chart renders none; CloudNativePG manages its own budgets. The replica guard is static: it reads rendered `replicas`, and no HorizontalPodAutoscaler exists today. "Every container" means the containers in those manifests: Tekton's injected containers (step init, sidecars it adds) are not covered, and controller-compiled pods are covered by the Go transport tests |
| Installer path (`install.sh local --platform openshift`) | Shadow and full verification profiles installed on OpenShift Local |
| Tekton CI catalog and vulnerability intake | Applied by `./install.sh local --platform openshift --tekton-ci [--vulnerability-intake]` after the OpenShift Pipelines preflight (#1141 O9/O10). Covered by unit tests with a mocked `kubectl` only: preflight gaps, the TektonConfig patch, the applied catalog, and no upstream download. The rendered admission policy is checked with CEL. Not yet run against a cluster, and the OLM prerequisites and TektonConfig `options` patch are unverified there |
| Production exposure by Route (`ai_sdlc_production_exposure: route`) | Rendered and tested against stub tools; not applied to a cluster. The rest of the production role is still kind-only |
| Storage classes and access modes (`--storage-class`, `--shared-storage-class`, chart `storage.storageClass`) | Every platform-created claim can take a class, the shared caches can be ReadWriteMany, and the CI policy admits only the selected workspace class ([storage.md](storage.md), #1141 O8). Covered by chart renders, Python and Go unit tests (including CEL verdicts for the rewritten rule); kind defaults render byte-identically. The OpenShift preflight checks that the named classes exist (a named `--storage-class` replaces the default-class requirement). Not yet run on a cluster |
| Flow console Route behind oauth-proxy (`console.route`) | Chart rendering and unit tests; the installer sets the values (`--console-route`, `console.route` in `openshift up`), and `./install.sh console`, `openshift up` and `status` print the admitted Route URL. Not run on a cluster |
| End-to-end delivery on OpenShift | One issue went from label to merged pull request in 6.5 minutes on OpenShift Local ([evidence](../evidence/2026-11-22-evaluation-batteries-2-3-openshift.md)) |
